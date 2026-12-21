package register

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
)

func TestUpstreamProjection(t *testing.T) {
	for _, tc := range []struct{ body, format, code, message string }{
		{`{"type":"invalid_request","message":"Invalid input","token":"private-marker"}`, "json", "invalid_request", "Invalid input"},
		{`{"error":{"code":"accessDenied","message":"Access denied."},"data":{"account":"private-marker"}}`, "json", "accessDenied", "Access denied."},
		{`for (;;);{"errors":[{"extensions":{"code":"NOT_ALLOWED"},"message":"Not allowed","path":["private-marker"]}]}`, "json", "NOT_ALLOWED", "Not allowed"},
		{`{"error":"invalidRequest","auth_meta_session":{"frl_access_token":"private-marker"}}`, "json", "invalidRequest", ""},
		{"Service temporarily unavailable", "text", "", "Service temporarily unavailable"},
		{"<html>private-marker</html>", "html", "", ""},
		{"", "empty", "", ""},
		{strings.Repeat("x", 33<<10), "large", "", ""},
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
