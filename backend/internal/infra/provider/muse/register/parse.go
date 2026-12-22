package register

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/html"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
)

func rscText(html string) string {
	return strings.ReplaceAll(html, `\"`, `"`)
}

// Next streams a single RSC payload in ordered JSON string fragments.
// Decode each frame once before joining: blindly replacing \" corrupts
// escaped quotes and cannot recover a field split across script tags.
func pagePayload(html string) string {
	const marker = "self.__next_f.push("
	var stream strings.Builder
	for rest := html; ; {
		_, tail, ok := strings.Cut(rest, marker)
		if !ok {
			break
		}
		rest = tail
		var frame []json.RawMessage
		if json.NewDecoder(strings.NewReader(tail)).Decode(&frame) != nil || len(frame) != 2 || string(frame[0]) != "1" {
			continue
		}
		var piece string
		if json.Unmarshal(frame[1], &piece) == nil {
			stream.WriteString(piece)
		}
	}
	if stream.Len() > 0 {
		return stream.String()
	}
	// Legacy pages can contain one unframed, escaped object.
	return rscText(html)
}

// Include self-contained JSON alongside Next frames. Each decision still
// has to be a complete object, and conflicting decisions invalidate the page.
func accessPayload(page string) string {
	stream := page
	if strings.Contains(page, "self.__next_f.push(") {
		stream = pagePayload(page)
	} else if !resolvedDestRe.MatchString(page) {
		return rscText(page)
	}
	if !strings.Contains(page, "application/json") || !accessSignal.MatchString(page) {
		return stream
	}
	tokens := html.NewTokenizer(strings.NewReader(page))
	var sources []string
	if stream != page {
		sources = append(sources, stream)
	}
	for token := tokens.Next(); token != html.ErrorToken; token = tokens.Next() {
		if token != html.StartTagToken {
			continue
		}
		tag := tokens.Token()
		if tag.Data != "script" || !slices.Contains(tag.Attr, html.Attribute{Key: "type", Val: "application/json"}) || tokens.Next() != html.TextToken {
			continue
		}
		text := tokens.Text()
		if !accessSignal.Match(text) {
			continue
		}
		var envelope map[string]any
		if json.Unmarshal(text, &envelope) != nil || !validResponse(envelope) {
			return ""
		}
		sources = append(sources, string(text))
	}
	if len(sources) == 0 {
		return stream
	}
	return strings.Join(sources, "\n")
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
	dest, status, _ := parseAccessSnapshot(html)
	return dest, status
}

// A missing decision is distinct from a malformed or conflicting one.
// Do not use the workspace to reinterpret a partial permission response.
var accessSignal = regexp.MustCompile(`"(?:resolvedDestination|hasHatchAccess|waitlistStatus|isGeoGated|isTosAccepted|isAgeGated|isFaceVerificationRequired|checkpointType|ccvStatus|hasCompletedActivation)"\s*:`)

func accessText(page string) string {
	text := string(unframeJSON([]byte(page)))
	if strings.HasPrefix(text, "{") && !strings.HasPrefix(text, `{\"`) {
		var envelope map[string]any
		if json.Unmarshal([]byte(text), &envelope) != nil || !validResponse(envelope) {
			return ""
		}
		return text
	}
	return accessPayload(text)
}

func parseAccessSnapshot(page string) (string, map[string]any, string) {
	return accessObject(accessText(page))
}

// Keep the exact object that supplied the decision. A second status object
// on a different component of the page is not evidence for this account.
func accessObject(text string) (string, map[string]any, string) {
	// Never use the first of several contradictory decisions, or pair a
	// destination with an unrelated status elsewhere on the page.
	var raw string
	// Duplicate renders of the same object are harmless. Reject duplicate
	// keys in one object rather than letting the JSON decoder pick the last.
	end := 0
	for _, m := range resolvedDestRe.FindAllStringIndex(text, -1) {
		if m[0] < end {
			return "", nil, ""
		}
		start := enclosingObjectStart(text, m[0])
		if start < 0 {
			continue
		}
		object := extractJSONObject(text, start)
		if object == "" || (raw != "" && raw != object) {
			return "", nil, ""
		}
		raw = object
		end = start + len(object)
	}
	var snapshot map[string]any
	if raw == "" || json.Unmarshal([]byte(raw), &snapshot) != nil {
		return "", nil, ""
	}
	dest := strField(snapshot, "resolvedDestination")
	if !validResponse(snapshot) || (productDestination(dest) && snapshot["result"] != nil && snapshot["result"] != "success") {
		return "", nil, raw
	}
	return dest, asMap(snapshot["status"]), raw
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

// A disclosure is one versioned offer, not two independent page fields.
// Decode Next fragments before matching, and reject conflicting versions.
func parseDisclosure(page string) (string, string) {
	text := string(unframeJSON([]byte(page)))
	if strings.Contains(text, "self.__next_f.push(") {
		text = pagePayload(text)
	} else if strings.HasPrefix(text, "{") && !strings.HasPrefix(text, `{\"`) {
		var envelope map[string]any
		if json.Unmarshal([]byte(text), &envelope) != nil || !validResponse(envelope) {
			return "", ""
		}
	} else if !disclosureTextRe.MatchString(text) {
		text = rscText(text)
	}
	bodies, versions := disclosureTextRe.FindAllStringIndex(text, -1), disclosureVerRe.FindAllStringIndex(text, -1)
	if len(bodies) == 0 || len(bodies) != len(versions) {
		return "", ""
	}
	var body, version string
	for i, field := range bodies {
		start := enclosingObjectStart(text, field[0])
		if start != enclosingObjectStart(text, versions[i][0]) {
			return "", ""
		}
		var raw string
		if start >= 0 {
			raw = extractJSONObject(text, start)
		} else {
			// Legacy unwrapped fragments must contain two adjacent fields.
			if len(bodies) != 1 {
				return "", ""
			}
			raw = "{" + text[min(field[0], versions[i][0]):max(field[1], versions[i][1])] + "}"
		}
		var offer map[string]any
		if json.Unmarshal([]byte(raw), &offer) != nil || !validResponse(offer) || nativeDecision(offer) != nil {
			return "", ""
		}
		b, v := strField(offer, "disclosureText"), strField(offer, "disclosureVersion")
		if strings.TrimSpace(b) == "" || strings.TrimSpace(v) == "" || (i > 0 && (body != b || version != v)) {
			return "", ""
		}
		body, version = b, v
	}
	return body, version
}

func productDestination(dest string) bool {
	switch strings.ToLower(strings.TrimSpace(dest)) {
	case "main_app", "product":
		return true
	}
	return false
}

// The main_app captures have isGeoGated=true even after admission.
// Only the completed, explicitly admitted product state disambiguates it.
// This is still followed by the normal session and identity checks.
func admittedProduct(dest string, status map[string]any) bool {
	return productDestination(dest) && status["waitlistStatus"] == "admitted" &&
		status["hasHatchAccess"] == true && status["hasCompletedActivation"] == true &&
		status["isTosAccepted"] == true && status["ccvStatus"] == "not_required" &&
		status["hasClearedAcquisition"] != false && status["hasProvisionedVm"] != false &&
		checkpointType(dest, status) == ""
}

func isGeoBlocked(dest string, status map[string]any) bool {
	if strings.EqualFold(strings.TrimSpace(dest), "waitlist_joined") {
		return true
	}
	if boolField(status, "isGeoGated") {
		return !admittedProduct(dest, status)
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

// Keep the established result buckets independent of diagnostic subtypes.
func checkpointType(destination string, status map[string]any) string {
	switch kind := accessVerification(destination, status).Kind; kind {
	case "age", "face", "":
		return kind
	default:
		return "checkpoint"
	}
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
	case isGeoBlocked(dest, status):
		return account.MuseFail
	case productDestination(dest):
		if access, present := status["hasHatchAccess"]; present && access != true {
			return account.MuseFail
		}
		return account.MuseProduct
	default:
		return account.MuseFail
	}
}
