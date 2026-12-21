package register

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// UpstreamResponse is a projection of the failing response, never a body,
// request, URL or header dump. Status is the observed status, not our gateway's.
type UpstreamResponse struct {
	Status  int    `json:"status"`
	Format  string `json:"format"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

var (
	diagnosticCode = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{1,47}$`)
	diagnosticText = regexp.MustCompile(`^[\p{L}\p{M}0-9 .,!?'’()，。！？、：；“”\-]+$`)
	privateText    = regexp.MustCompile(`(?i)token|secret|private|cookie|password|passcode|bearer|authorization|session[_-]?id|csrf|hatch_|api[_ -]?key|credential|验证码.{0,5}[0-9]|[0-9]{4}|[a-z0-9]{28}|[a-z0-9]\.[a-z0-9]|[a-z]+[0-9]+[a-z]+`)
)

// Reject suspicious fields in their entirety: truncating an opaque value or
// attempting to remove just one credential can leave another one readable.
func (u *UpstreamResponse) Safe() *UpstreamResponse {
	if u == nil || u.Status < 100 || u.Status > 599 {
		return nil
	}
	out := &UpstreamResponse{Status: u.Status, Format: u.Format}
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
		if status >= 400 && len(body) <= 960 && utf8.Valid(body) {
			u.Format, u.Message = "text", string(body)
		}
	}
	return u.Safe()
}

// Attach only at the point that rejects a response. A later transport or
// local storage failure must not inherit the last successful response.
func (e RegistrationError) withResponse(resp *http.Response, body []byte) *RegistrationError {
	e.Upstream = upstreamResponse(resp.StatusCode, body)
	return &e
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
	default:
		return ""
	}
}
