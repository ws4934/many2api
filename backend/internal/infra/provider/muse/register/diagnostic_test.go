package register

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"

	"github.com/chenyme/grok2api/backend/internal/domain/egress"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
)

func TestTaskProxyFailureClassification(t *testing.T) {
	socks := func(msg string) error { return &net.OpError{Op: "socks connect", Err: errors.New(msg)} }
	for _, tc := range []struct {
		err  error
		code string
	}{
		{&infraegress.ProxyConnectError{StatusCode: 429}, "muse_proxy_connect_429"},
		{socks("username/password authentication failed"), "muse_proxy_socks_auth"},
		{socks("no acceptable authentication methods"), "muse_proxy_socks_method"},
		{socks("unexpected protocol version 72"), "muse_proxy_socks_protocol"},
		{socks("unknown error private-marker"), "muse_proxy_socks_failed"},
		{syscall.ECONNREFUSED, "muse_proxy_refused"},
		{syscall.ECONNRESET, "muse_proxy_reset"},
		{syscall.EHOSTUNREACH, "muse_proxy_unreachable"},
		{io.ErrUnexpectedEOF, "muse_proxy_eof"},
		{io.EOF, "muse_proxy_eof"},
		{errors.New("private-marker CONNECT 407"), "muse_proxy_failed"},
	} {
		err := &url.Error{Op: "Get", URL: "https://example.invalid/?code=private-marker", Err: tc.err}
		var cause *RegistrationError
		if !errors.As(taskProxyFailure(err), &cause) || cause.Code != tc.code || cause.Upstream != nil || strings.Contains(cause.Error(), "private-marker") {
			t.Errorf("wrong or unsafe classification: %s", tc.code)
		}
		if ConnectionErrorCode(err, false) != "" {
			t.Error("direct request was classified as a proxy failure")
		}
	}
	for _, raw := range []string{"407", "muse_proxy_connect_200", "muse_proxy_connect_099", "muse_proxy_connect_600", "muse_proxy_connect_407 private-marker"} {
		if ProxyConnectStatus(raw) != 0 {
			t.Fatal("invalid proxy status accepted")
		}
	}
}

func TestRequestFailuresDoNotChangeProxySession(t *testing.T) {
	for _, cause := range []error{
		context.Canceled, context.DeadlineExceeded, io.ErrUnexpectedEOF,
		&net.DNSError{Name: "example.invalid"}, &infraegress.ProxyConnectError{StatusCode: 407},
		&infraegress.ProxyConnectError{StatusCode: 502}, syscall.ECONNRESET,
	} {
		if retryableAccessError(cause) || retryableAccessError(&ConnectionFailure{error: taskProxyFailure(cause)}) {
			t.Errorf("unexpected retry for %T", cause)
		}
	}
	for _, code := range []string{"muse_access_failed", "muse_accept_tos_failed", "muse_tls_failed", "muse_proxy_tls_failed", "muse_proxy_socks_auth"} {
		if retryableAccessError(&RegistrationError{Code: code, Upstream: &UpstreamResponse{Status: 200}}) {
			t.Errorf("unexpected retry for %s", code)
		}
	}
}

func TestUpstreamProjection(t *testing.T) {
	for _, tc := range []struct{ body, format, code, message string }{
		{`{"type":"invalid_request","message":"Invalid input","token":"private-marker"}`, "json", "invalid_request", "Invalid input"},
		{`{"detail":"Something went wrong. Please try again later.","display_detail":"Something went wrong. Please try again later.","status":403,"title":"Registration Blocked","type":"registrationBlocked"}`, "json", "registrationBlocked", "Registration Blocked: Something went wrong. Please try again later."},
		{`{"error":{"code":"accessDenied","message":"Access denied."},"data":{"account":"private-marker"}}`, "json", "accessDenied", "Access denied."},
		{`for (;;);{"errors":[{"extensions":{"code":"NOT_ALLOWED"},"message":"Not allowed","path":["private-marker"]}]}`, "json", "NOT_ALLOWED", "Not allowed"},
		{`{"error":"invalidRequest","auth_meta_session":{"frl_access_token":"private-marker"}}`, "json", "invalidRequest", ""},
		{"Service temporarily unavailable", "text", "", "Service temporarily unavailable"},
		{"<html>private-marker</html>", "html", "", ""},
		{"", "empty", "", ""},
		{strings.Repeat("x", 33<<10), "text", "", ""},
	} {
		u := upstreamResponse(403, []byte(tc.body))
		if u == nil || u.Status != 403 || u.Format != tc.format || u.Code != tc.code || u.Message != tc.message || *u.Safe() != *u {
			t.Errorf("unexpected %s diagnostic", tc.format)
		}
	}
	for _, raw := range []string{"Cookie: hatch_sess=abcd", "OTP 1 2 3 4 5 6", "https://example.test/path?key=foo", "Email user@example.test", "Bearer abc.def", "bad\nresponse", "123456", "credential not valid", strings.Repeat("word ", 90), "请求被拒绝，验证码 １２３４５６", "<script>alert(1)</script>"} {
		data, _ := json.Marshal(map[string]any{"error": map[string]string{"code": raw, "message": raw}})
		u := upstreamResponse(429, data)
		if u.Code != "" || u.Message != "" {
			t.Error("unsafe field survived projection")
		}
	}
	if ConnectionErrorCode(&net.DNSError{Name: "example.test"}, true) != "muse_proxy_dns_failed" || ConnectionErrorCode(context.DeadlineExceeded, true) != "muse_proxy_timeout" {
		t.Fatal("proxy error lost its classification")
	}
}

func TestResponseViewerBodies(t *testing.T) {
	long := strings.Repeat("x", 50<<10) + "最后一行"
	for _, tc := range []struct{ name, media, input, format, want string }{
		{"no error fields", "application/json", `{"registration_state":"incomplete","nested":[null, false, {"id":1234567890123456789}]}`, "json", "1234567890123456789"},
		{"prefixed array", "application/json", `for (;;);[{"step":"confirm","additional":{"code":2345678}}]`, "json", "2345678"},
		{"empty object", "application/json", "{}", "json", "{}"},
		{"null", "application/json", "null", "json", "null"},
		{"large", "application/json", `{"msg":"` + long + `"}`, "json", long},
		{"text", "text/plain", "  分支.123456\n" + long + "\n", "text", "  分支.123456\n" + long + "\n"},
		{"xml", "application/xml", "<errors>1234</errors>", "text", "<errors>1234</errors>"},
		{"broken json", "application/json", `{"response":`, "text", `{"response":`},
		{"web page", "text/html; charset=utf-8", "private-marker", "html", ""},
		{"sniff", "text/plain", "\ufeff  <!doctype html><HTML>private-marker</HTML>", "html", ""},
		{"empty", "", "", "empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {tc.media}, "X-Request-Id": {"abc123"}, "Set-Cookie": {"private-marker"}}}
			u := regErr(502, "test", "", false).withResponse(resp, []byte(tc.input)).Upstream
			if u.Format != tc.format || !strings.Contains(u.Body, tc.want) || tc.want == "" && u.Body != "" || !strings.Contains(u.Headers, "abc123") || strings.Contains(u.Headers, "private-marker") || *u != *u.Safe() {
				t.Fatal(u.Format, len(u.Body))
			}
		})
	}
}

func TestProxyProbeRecovery(t *testing.T) {
	socks := func(msg string) error { return &net.OpError{Op: "socks connect", Err: errors.New(msg)} }
	for _, tt := range []struct {
		err   error
		stage string
		want  probeRecovery
	}{
		{context.DeadlineExceeded, "tunnel", tryNewSID},
		{io.EOF, "tls", tryNewSID},
		{syscall.ECONNRESET, "socks", tryNewSID},
		{&infraegress.ProxyConnectError{StatusCode: 503}, "tunnel", tryNewSID},
		{socks("unknown error host unreachable"), "socks", tryNewSID},
		{socks("TTL expired"), "socks", tryNewSID},
		{&net.DNSError{Name: "invalid.example"}, "dns", tryBackup},
		{syscall.ECONNREFUSED, "tcp", tryBackup},
		{context.DeadlineExceeded, "proxy_tls", tryBackup},
		{&infraegress.ProxyConnectError{StatusCode: 403}, "tunnel", stopProbe},
		{&infraegress.ProxyConnectError{StatusCode: 407}, "tunnel", stopProbe},
		{&infraegress.ProxyConnectError{StatusCode: 429}, "tunnel", stopProbe},
		{socks("username/password authentication failed"), "socks", stopProbe},
		{socks("unknown error connection not allowed by ruleset"), "socks", stopProbe},
		{socks("unknown private-marker"), "socks", stopProbe},
		{errors.New("private-marker EOF 502"), "connection", stopProbe},
	} {
		failure, got := probeFailure(tt.err, []egress.ConnectionPhase{{Stage: tt.stage}})
		var problem *RegistrationError
		if got != tt.want || !errors.As(failure, &problem) || problem.Upstream != nil || strings.Contains(failure.Error(), "private-marker") {
			t.Errorf("%T at %s: got %v, want %v", tt.err, tt.stage, got, tt.want)
		}
	}
}
