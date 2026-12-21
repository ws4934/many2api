package register

import (
	"encoding/json"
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
	text := html
	m := resolvedDestRe.FindStringSubmatchIndex(text)
	if m == nil {
		text = rscText(html)
		m = resolvedDestRe.FindStringSubmatchIndex(text)
	}
	if len(m) < 4 {
		return "", nil
	}
	// Only pair a destination with the status of the same object. A later
	// component in the HTML can have an unrelated "status" object.
	start := enclosingObjectStart(text, m[0])
	if start < 0 {
		return "", nil
	}
	var snapshot struct {
		Destination string         `json:"resolvedDestination"`
		Status      map[string]any `json:"status"`
	}
	if json.Unmarshal([]byte(extractJSONObject(text, start)), &snapshot) != nil || snapshot.Destination != text[m[2]:m[3]] {
		return "", nil
	}
	return snapshot.Destination, snapshot.Status
}

// Walk backwards across complete nested siblings (including status itself
// when it precedes resolvedDestination), skipping braces inside strings.
func enclosingObjectStart(text string, end int) int {
	depth := 0
	quoted := false
	for i := end - 1; i >= 0; i-- {
		if text[i] == '"' {
			j := i - 1
			for j >= 0 && text[j] == '\\' {
				j--
			}
			if (i-j)%2 == 1 {
				quoted = !quoted
			}
			i = j + 1
			continue
		}
		if quoted {
			continue
		}
		switch text[i] {
		case '}':
			depth++
		case '{':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return -1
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
	if strings.EqualFold(strings.TrimSpace(dest), "waitlist_joined") {
		return true
	}
	if v, ok := status["isGeoGated"].(bool); ok && v {
		return true
	}
	if v, ok := status["ccvStatus"].(string); ok && strings.EqualFold(strings.TrimSpace(v), "ccv_required") {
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
	challenge := strings.ToLower(strings.TrimSpace(strField(status, "checkpointType")))
	switch {
	case dest == "face_verification" || dest == "face_check" || challenge == "face" || challenge == "face_verification" || boolField(status, "isFaceVerificationRequired"):
		return "face"
	case dest == "age" || dest == "age_gate" || dest == "age_verification" || challenge == "age" || boolField(status, "isAgeGated"):
		return "age"
	case dest == "checkpoint" || dest == "ccv" || strings.EqualFold(strings.TrimSpace(strField(status, "ccvStatus")), "ccv_required") || strings.EqualFold(strings.TrimSpace(strField(status, "ccvStatus")), "required"):
		return "checkpoint"
	}
	return ""
}

// A cookie or a local account alone is not evidence of product access.
// Keep waitlist_joined distinct from the older shared geo_blocked error.
func accessOutcome(destination string, status map[string]any) account.MuseOutcome {
	dest := strings.ToLower(strings.TrimSpace(destination))

	waitlist := strings.ToLower(strings.TrimSpace(strField(status, "waitlistStatus")))
	switch {
	case checkpointType(dest, status) != "":
		return account.MuseCheckpoint
	case dest == "waitlist" || dest == "waitlist_joined" || waitlist == "waitlisted" || waitlist == "joined" || waitlist == "pending":
		return account.MuseWaitlist
	case boolField(status, "isGeoGated"):
		return account.MuseFail
	case dest == "product" || dest == "main_app":
		if access, present := status["hasHatchAccess"]; present && access != true {
			return account.MuseFail
		}
		return account.MuseProduct
	default:
		return account.MuseFail
	}
}
