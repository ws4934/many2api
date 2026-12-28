package register

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
)

// Body and Headers are for the owning administrator's response viewer.
// Code and Message are the legacy summary, not the source for the viewer.
type UpstreamResponse struct {
	Source       string       `json:"source,omitempty"`
	Extracted    bool         `json:"extracted,omitempty"`
	Verification Verification `json:"verification,omitzero"`
	Body         string       `json:"body,omitempty"`
	Headers      string       `json:"headers,omitempty"`
	Status       int          `json:"status"`
	Format       string       `json:"format"`
	Location     string       `json:"location,omitempty"`
	Code         string       `json:"code,omitempty"`
	Message      string       `json:"message,omitempty"`
}

var (
	diagnosticCode = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{1,47}$`)
	diagnosticText = regexp.MustCompile(`^[\p{L}\p{M}0-9 .,!?'’():，。！？、：；“”\-]+$`)
	privateText    = regexp.MustCompile(`(?i)token|secret|private|cookie|password|passcode|bearer|authorization|session[_-]?id|csrf|hatch_|api[_ -]?key|credential|验证码.{0,5}[0-9]|[0-9]{4}|[a-z0-9]{28}|[a-z0-9]\.[a-z0-9]|[a-z]+[0-9]+[a-z]+`)
)

// Keep the short summary compatible with old records. The diagnostic body
// is prepared once, before entering the encrypted task/record store.
func (u *UpstreamResponse) Safe() *UpstreamResponse {
	if u == nil || u.Status < 100 || u.Status > 599 {
		return nil
	}
	out := &UpstreamResponse{Status: u.Status, Format: u.Format, Headers: u.Headers, Source: u.Source, Verification: u.Verification}
	if u.Format == "json" {
		out.Extracted = u.Extracted
	}
	if pageRedirect(u.Status) {
		out.Location = diagnosticLocation(u.Location)
	}
	switch out.Format {
	case "empty", "html", "large":
		return out
	case "json", "text", "other":
		out.Body = u.Body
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
		for _, key := range []string{"error_message", "error_text", "error_description", "message", "error_user_msg", "error", "display_detail", "detail"} {
			if u.Message == "" {
				u.Message = strField(fields, key)
			}
		}
	}
	if title := strField(data, "title"); title != "" {
		if u.Message == "" {
			u.Message = title
		} else if !strings.Contains(strings.ToLower(u.Message), strings.ToLower(title)) {
			u.Message = title + ": " + u.Message
		}
	}
	return u.Safe()
}

func upstreamResponse(status int, body []byte) *UpstreamResponse {
	u := &UpstreamResponse{Status: status}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(body), []byte("\xef\xbb\xbf")))
	data := unframeJSON(trimmed)
	switch {
	case len(body) == 0:
		u.Format = "empty"
	case isHTML(trimmed):
		u.Format = "html"
	case !utf8.Valid(body):
		u.Format, u.Body = "other", base64.StdEncoding.EncodeToString(body)
	case json.Valid(data):
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		var value any
		if dec.Decode(&value) == nil {
			u = responseFields(status, asMap(value))
			u.Body = jsonResponseBody(value)
		}
	default:
		u.Format, u.Body = "text", responseText(string(body))
		if status >= 400 || pageRedirect(status) {
			u.Message = u.Body
		}
	}
	return u.Safe()
}

// A receipt belongs to the request that made the decision, never the
// last arbitrary HTTP exchange or a later local storage failure.
func (e RegistrationError) withResponse(resp *http.Response, body []byte) *RegistrationError {
	return e.withReceipt(responseReceipt(resp, body))
}

func (e RegistrationError) withReceipt(u *UpstreamResponse) *RegistrationError {
	e.Upstream = u
	u.RecoverVerification(e.Code)
	return &e
}

func responseReceipt(resp *http.Response, body []byte) *UpstreamResponse {
	contentType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	var u *UpstreamResponse
	if len(body) > 0 && htmlMediaType(contentType) {
		u = &UpstreamResponse{Status: resp.StatusCode, Format: "html"}
	} else {
		u = upstreamResponse(resp.StatusCode, body)
	}
	if u == nil {
		return nil
	}
	u.Headers = responseHeaders(resp.Header)
	if pageRedirect(resp.StatusCode) && len(resp.Header.Values("Location")) == 1 {
		u.Location = diagnosticLocation(resp.Header.Get("Location"))
	}
	if req := resp.Request; req != nil && req.URL != nil {
		switch req.URL.Path {
		case "/api/auth/native/restart", "/api/auth/native/send-otp", "/api/auth/native/saved-account-otp", "/api/auth/native/confirm-otp",
			"/api/auth/native/saved-accounts", "/api/auth/native/one-tap-login",
			"/api/auth/native/select-account", "/api/auth/native/register-completion", "/api/auth/save-account", "/access", "/access/disclosure", "/access/terms",
			"/access/verification", "/access/waitlist", "/access/connections-agreement", "/api/hatch/accept-tos",
			"/api/session", "/api/hatch/stateful-sharing", "/api/hatch/vm/wake", "/api/hatch/token", "/api/hatch/invite", "/api/hatch/invite-code/redeem":
			u.Source = req.Method + " " + req.URL.Path
		}
	}
	return u
}

// /access may be a direct JSON response or an HTML page containing an RSC
// object. Keep the matching object (including unknown fields) but not the page.
func accessReceipt(resp *http.Response, body []byte, raw string) *UpstreamResponse {
	var u *UpstreamResponse
	if raw == "" {
		u = responseReceipt(resp, body)
	} else {
		extracted := !json.Valid(unframeJSON(body))
		if extracted {
			body = []byte(raw)
		}
		u = upstreamResponse(resp.StatusCode, body)
		u.Headers = responseHeaders(resp.Header)
		u.Extracted = extracted
	}
	if req := resp.Request; req != nil && req.URL != nil {
		switch path := strings.TrimSuffix(req.URL.Path, "/"); path {
		case "/access", "/access/verification", "/access/waitlist", "/access/disclosure", "/access/terms":
			u.Source = "GET " + path
		default:
			u.Source = "GET /access"
		}
	} else {
		u.Source = "GET /access"
	}
	return u
}

// RequiresWebCheckpoint checks the original typed decision, independently
// of any verification label attached to an older record.
func (u *UpstreamResponse) RequiresWebCheckpoint() bool {
	return u != nil && u.Format == "json" && webCheckpoint(u.Status, []byte(u.Body))
}

// Older saved native challenges may still have a body without a subtype.
func (u *UpstreamResponse) RecoverVerification(code string) {
	if u == nil || u.Format != "json" || u.Verification.Kind != "" {
		return
	}
	if u.RequiresWebCheckpoint() {
		u.Verification = Verification{Kind: "web", Field: "type", Value: "checkpointRequired"}
	} else if code == "muse_confirm_challenge" {
		u.Verification = nativeVerification(u.Body)
	}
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
	e.Upstream.Body = jsonResponseBody(data)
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

func ConnectionErrorCode(err error, proxy bool) string {
	code := infraegress.ConnectionErrorCode(err)
	if proxy && code != "" {
		return "muse_proxy_" + code
	}
	switch code {
	case "timeout":
		return "muse_connection_timeout"
	case "dns_failed", "tls_failed":
		return "muse_" + code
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
