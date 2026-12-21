package register

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
)

// UpstreamResponse is a projection of the failing response. Status is the
// observed status, not our gateway's. Location contains only public URL parts.
type UpstreamResponse struct {
	Status   int    `json:"status"`
	Format   string `json:"format"`
	Location string `json:"location,omitempty"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message,omitempty"`
}

var (
	diagnosticCode = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{1,47}$`)
	diagnosticText = regexp.MustCompile(`^[\p{L}\p{M}0-9 .,!?'’():，。！？、：；“”\-]+$`)
	privateText    = regexp.MustCompile(`(?i)token|secret|private|cookie|password|passcode|bearer|authorization|session[_-]?id|csrf|hatch_|api[_ -]?key|credential|验证码.{0,5}[0-9]|[0-9]{4}|[a-z0-9]{28}|[a-z0-9]\.[a-z0-9]|[a-z]+[0-9]+[a-z]+`)
)

// Reject suspicious fields in their entirety: truncating an opaque value or
// attempting to remove just one credential can leave another one readable.
func (u *UpstreamResponse) Safe() *UpstreamResponse {
	if u == nil || u.Status < 100 || u.Status > 599 {
		return nil
	}
	out := &UpstreamResponse{Status: u.Status, Format: u.Format}
	if pageRedirect(u.Status) {
		out.Location = diagnosticLocation(u.Location)
	}
	switch out.Format {
	case "empty", "html", "other", "large":
		return out
	case "json", "text":
	default:
		return nil
	}
	if diagnosticCode.MatchString(u.Code) && !privateText.MatchString(u.Code) {
		out.Code = u.Code
	}
	msg := strings.TrimSpace(u.Message)
	if utf8.RuneCountInString(msg) > 240 || !diagnosticText.MatchString(msg) || privateText.MatchString(msg) {
		return out
	}
	digits := 0
	for _, r := range msg {
		if unicode.IsDigit(r) {
			digits++
		}
	}
	if digits < 4 && (strings.Contains(msg, " ") || strings.ContainsFunc(msg, func(r rune) bool { return unicode.Is(unicode.Han, r) }) || strings.EqualFold(msg, http.StatusText(u.Status))) {
		out.Message = msg
	}
	return out
}

func (u *UpstreamResponse) HTTPStatus() int {
	if u == nil {
		return 0
	}
	return u.Status
}

func responseFields(status int, data map[string]any) *UpstreamResponse {
	u := &UpstreamResponse{Status: status, Format: "json"}
	item := asMap(data["error"])
	if list := asList(data["errors"]); item == nil && len(list) > 0 {
		item = asMap(list[0])
	}
	for _, fields := range []map[string]any{item, data} {
		for _, key := range []string{"error_code", "code", "type"} {
			if u.Code == "" {
				u.Code = strField(fields, key)
			}
		}
		if u.Code == "" {
			u.Code = strField(asMap(fields["extensions"]), "code")
		}
		if value := strField(fields, "error"); u.Code == "" && diagnosticCode.MatchString(value) {
			u.Code = value
		}
		for _, key := range []string{"error_message", "error_text", "error_description", "message", "error_user_msg", "error"} {
			if u.Message == "" {
				u.Message = strField(fields, key)
			}
		}
	}
	return u.Safe()
}

func upstreamResponse(status int, body []byte) *UpstreamResponse {
	u := &UpstreamResponse{Status: status}
	body = bytes.TrimSpace(body)
	switch {
	case len(body) == 0:
		u.Format = "empty"
	case body[0] == '<':
		u.Format = "html"
	case len(body) > 32<<10:
		u.Format = "large"
	default:
		var fields map[string]any
		if json.Unmarshal(bytes.TrimPrefix(body, []byte("for (;;);")), &fields) == nil && fields != nil {
			return responseFields(status, fields)
		}
		u.Format = "other"
		if (status >= 400 || pageRedirect(status)) && len(body) <= 960 && utf8.Valid(body) {
			u.Format, u.Message = "text", string(body)
		}
	}
	return u.Safe()
}

// Attach only at the point that rejects a response. A later transport or
// local storage failure must not inherit the last successful response.
func (e RegistrationError) withResponse(resp *http.Response, body []byte) *RegistrationError {
	e.Upstream = upstreamResponse(resp.StatusCode, body)
	if pageRedirect(resp.StatusCode) && len(resp.Header.Values("Location")) == 1 {
		e.Upstream.Location = diagnosticLocation(resp.Header.Get("Location"))
	}
	return &e
}

var (
	publicPathPart  = regexp.MustCompile(`^[a-zA-Z0-9._~-]{0,48}$`)
	publicLocale    = regexp.MustCompile(`^[a-zA-Z]{2,3}([-_][a-zA-Z]{2,4}){0,2}$`)
	privatePathPart = regexp.MustCompile(`(?i)^(token|code|otp|reset|verify|magic-link|session|auth-token|invite|user|users)$`)
	opaquePathPart  = regexp.MustCompile(`(?i)secret|private-|bearer|eyJ[a-z0-9_-]+\.|[0-9]{4}|[a-z0-9]{25}|[0-9a-f]{8}-[0-9a-f]{4}-`)
)

// Preserve normal routes and locale selections. A Location can also carry
// credentials in userinfo, path segments, callback parameters or fragments.
func diagnosticLocation(raw string) string {
	if raw == "" || len(raw) > 8192 || strings.Contains(raw, "\\") {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Opaque != "" || (u.Scheme != "" && u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	parts := strings.Split(u.EscapedPath(), "/")
	hideNext := false
	for i, part := range parts {
		if part == "" {
			continue
		}
		decoded, err := url.PathUnescape(part)
		label := privatePathPart.MatchString(decoded)
		if err != nil || hideNext || !publicPathPart.MatchString(decoded) || opaquePathPart.MatchString(decoded) {
			parts[i] = "..."
		} else {
			parts[i] = decoded
		}
		hideNext = label && !hideNext
	}
	query := url.Values{}
	for key, values := range u.Query() {
		switch strings.ToLower(key) {
		case "lang", "hl", "locale", "country", "region":
			if len(values) == 1 && publicLocale.MatchString(values[0]) {
				query.Set(key, values[0])
			}
		}
	}
	safe := &url.URL{Scheme: u.Scheme, Host: u.Host, Path: strings.Join(parts, "/"), RawQuery: query.Encode()}
	if result := safe.String(); len(result) <= 512 {
		return result
	}
	return ""
}

func (e RegistrationError) withJSON(data map[string]any) *RegistrationError {
	// The caller already checked for HTTP 200 before validating its JSON.
	e.Upstream = responseFields(http.StatusOK, data)
	return &e
}

func (e RegistrationError) withCause(err error) *RegistrationError {
	var cause *RegistrationError
	if errors.As(err, &cause) {
		e.Upstream = cause.Upstream
	}
	return &e
}

func taskProxyFailure(err error) error {
	if code := ConnectionErrorCode(err, true); code != "" {
		return regErr(http.StatusBadGateway, code, ErrTaskProxy.Message, false)
	}
	return ErrTaskProxy
}

// Return only fixed classifications. Network errors can embed proxy URLs,
// certificates, addresses, request parameters and credentials.
func ConnectionErrorCode(err error, proxy bool) string {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var network net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout():
		if proxy {
			return "muse_proxy_timeout"
		}
		return "muse_connection_timeout"
	case errors.As(err, &dns):
		if proxy {
			return "muse_proxy_dns_failed"
		}
		return "muse_dns_failed"
	case errors.As(err, &cert):
		if proxy {
			return "muse_proxy_tls_failed"
		}
		return "muse_tls_failed"
	}
	if !proxy {
		return ""
	}
	var connect *infraegress.ProxyConnectError
	var op *net.OpError
	var record tls.RecordHeaderError
	switch {
	case errors.As(err, &connect):
		return proxyConnectPrefix + strconv.Itoa(connect.StatusCode)
	case errors.Is(err, syscall.ECONNREFUSED):
		return "muse_proxy_refused"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "muse_proxy_unreachable"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "muse_proxy_reset"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "muse_proxy_eof"
	case errors.As(err, &record):
		return "muse_proxy_tls_protocol"
	case errors.As(err, &op) && op.Op == "socks connect" && op.Err != nil:
		// x/net/socks exposes these as plain errors inside net.OpError.
		switch op.Err.Error() {
		case "username/password authentication failed", "invalid username/password":
			return "muse_proxy_socks_auth"
		case "no acceptable authentication methods":
			return "muse_proxy_socks_method"
		}
		if strings.HasPrefix(op.Err.Error(), "unexpected protocol version ") {
			return "muse_proxy_socks_protocol"
		}
		return "muse_proxy_socks_failed"
	}
	return ""
}

// Keep the proxy status in the local code. Upstream is reserved for a
// response from Muse, which does not exist when CONNECT was refused.
const proxyConnectPrefix = "muse_proxy_connect_"

func ProxyConnectStatus(code string) int {
	raw, ok := strings.CutPrefix(code, proxyConnectPrefix)
	if !ok || len(raw) != 3 {
		return 0
	}
	status, err := strconv.Atoi(raw)
	if err != nil || status < 100 || status > 599 || status == http.StatusOK {
		return 0
	}
	return status
}
