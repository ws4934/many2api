package register

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
)

func rscText(html string) string {
	return strings.ReplaceAll(html, `\"`, `"`)
}

// extractJSONObject returns text[start:] up to the matching closing brace,
// respecting JSON strings and escapes. start must point at '{'.
func extractJSONObject(text string, start int) string {
	if start < 0 || start >= len(text) || text[start] != '{' {
		return ""
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(text); i++ {
		ch := text[i]
		if inString {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return text[start : i+1]
			}
		}
	}
	return ""
}

// parseAccessStatus parses resolvedDestination and the nested status object
// from the /access RSC HTML.
func parseAccessStatus(html string) (string, map[string]any) {
	text := rscText(html)
	m := resolvedDestRe.FindStringSubmatchIndex(text)
	if len(m) < 4 {
		return "", map[string]any{}
	}
	dest := text[m[2]:m[3]]
	rest := text[m[1]:]
	statusIdx := regexp.MustCompile(`"status"\s*:\s*\{`).FindStringIndex(rest)
	if len(statusIdx) < 2 {
		return dest, map[string]any{}
	}
	start := m[1] + statusIdx[1] - 1
	obj := extractJSONObject(text, start)
	if obj == "" {
		return dest, map[string]any{}
	}
	var status map[string]any
	if err := json.Unmarshal([]byte(obj), &status); err != nil {
		return dest, map[string]any{}
	}
	return dest, status
}

// parseDisclosure extracts dynamic TOS disclosure text/version from RSC HTML.
func parseDisclosure(html string) (string, string) {
	text := rscText(html)
	var body, version string
	if m := disclosureTextRe.FindStringSubmatch(text); len(m) > 1 {
		_ = json.Unmarshal([]byte(`"`+m[1]+`"`), &body)
	}
	if m := disclosureVerRe.FindStringSubmatch(text); len(m) > 1 {
		version = m[1]
	}
	return body, version
}

func isGeoBlocked(dest string, status map[string]any) bool {
	if dest == "waitlist_joined" {
		return true
	}
	if v, ok := status["isGeoGated"].(bool); ok && v {
		return true
	}
	if v, ok := status["ccvStatus"].(string); ok && v == "ccv_required" {
		return true
	}
	return false
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, _ := m[key].(bool)
	return v
}

// Do not label an unspecified checkpoint as a face check.
func checkpointType(destination string, status map[string]any) string {
	dest := strings.ToLower(strings.TrimSpace(destination))
	challenge := strings.ToLower(strField(status, "checkpointType"))
	switch {
	case dest == "face_verification" || dest == "face_check" || challenge == "face" || challenge == "face_verification" || boolField(status, "isFaceVerificationRequired"):
		return "face"
	case dest == "age" || dest == "age_gate" || dest == "age_verification" || challenge == "age" || boolField(status, "isAgeGated"):
		return "age"
	case dest == "checkpoint" || dest == "ccv" || strings.EqualFold(strField(status, "ccvStatus"), "ccv_required") || strings.EqualFold(strField(status, "ccvStatus"), "required"):
		return "checkpoint"
	}
	return ""
}

// A cookie or a local account alone is not evidence of product access.
// Keep waitlist_joined distinct from the older shared geo_blocked error.
func accessOutcome(destination string, status map[string]any) account.MuseOutcome {
	dest := strings.ToLower(strings.TrimSpace(destination))

	waitlist := strings.ToLower(strField(status, "waitlistStatus"))
	switch {
	case checkpointType(dest, status) != "":
		return account.MuseCheckpoint
	case dest == "waitlist" || dest == "waitlist_joined" || waitlist == "waitlisted" || waitlist == "joined" || waitlist == "pending":
		return account.MuseWaitlist
	case boolField(status, "isGeoGated"):
		return account.MuseFail
	case dest == "product" || dest == "main_app":
		if access, known := status["hasHatchAccess"].(bool); known && !access {
			return account.MuseFail
		}
		return account.MuseProduct
	case boolField(status, "hasHatchAccess"):
		return account.MuseProduct
	default:
		return account.MuseFail
	}
}
