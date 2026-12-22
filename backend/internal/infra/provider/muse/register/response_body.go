package register

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/pkg/diagnostic"
)

func htmlMediaType(media string) bool {
	switch strings.ToLower(strings.TrimSpace(media)) {
	case "text/html", "application/xhtml+xml":
		return true
	}
	return false
}

func isHTML(body []byte) bool {
	if len(body) == 0 || body[0] != '<' {
		return false
	}
	return strings.HasPrefix(http.DetectContentType(body), "text/html") || htmlFragment.Match(body)
}

var htmlFragment = regexp.MustCompile(`(?i)^<(?:html|head|body|div|span|p|form|main|pre|script|style|section|article|meta|title|link|h[1-6])(?:[\s/>]|$)`)
var credentialValue = regexp.MustCompile(`(?i)(\bbearer\s+|\b(?:access_token|refresh_token|frl_access_token|csrf_token|password|otp_code|hatch_sess|token|api_key|client_secret)\s*[:=]\s*["']?|[?&](?:code|id_token|access_token|token|signature)=)[^&\s"'#,;}]+`)

func responseText(value string) string {
	return credentialValue.ReplaceAllString(value, "${1}[REDACTED]")
}

func credentialName(name string) bool {
	switch strings.ToLower(name) {
	case "otp", "otp_code", "pin_code", "csrf_token", "fb_dtsg", "lsd", "x-fb-lsd", "x-hatch-csrf-token":
		return true
	}
	return diagnostic.SensitiveKey(name)
}

// Do not change the provider's map: callers may still inspect the response.
func responseValue(key string, value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = responseValue(k, item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = responseValue(key, item)
		}
		return out
	case string:
		if v != "" && credentialName(key) {
			return "[REDACTED]"
		}
		if isHTML(bytes.TrimSpace([]byte(v))) {
			return "[HTML]"
		}
		return responseText(v)
	case json.Number, float64:
		if credentialName(key) {
			return "[REDACTED]"
		}
	}
	return value
}

// Format here rather than parsing again in JavaScript: IDs may exceed 2^53.
func jsonResponseBody(value any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if enc.Encode(responseValue("", value)) != nil {
		return ""
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func responseHeaders(headers http.Header) string {
	h := headers.Clone()
	for key, vs := range h {
		for i, v := range vs {
			switch {
			case credentialName(key):
				vs[i] = "[REDACTED]"
			case strings.EqualFold(key, "Location"):
				vs[i] = diagnosticLocation(v)
			default:
				vs[i] = responseText(v)
			}
		}
	}
	var buf strings.Builder
	_ = h.Write(&buf)
	return strings.TrimSpace(buf.String())
}
