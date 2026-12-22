package register

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Matched as one pair against the successful ROW request in muse.ai.har.
// This is the product disclosure, not the registration content version.
const (
	rowDisclosureVersion = "HATCH_ROW_v0"
	rowDisclosureText    = "继续即表示你同意 Muse 条款和 Meta 的 AI 条款，其中包含与你的权利和责任相关的重要信息。请阅读 Muse 隐私政策，详细了解 Muse 如何保护用户隐私。"
)

var (
	disclosureField    = regexp.MustCompile(`"disclosure(?:Text|Version)"\s*:`)
	disclosureRoute    = regexp.MustCompile(`"pagePath"\s*:\s*"/access/disclosure/?"|"c"\s*:\s*\[\s*""\s*,\s*"access"\s*,\s*"disclosure"\s*\]|\bHatchOnboardingDisclosureRoute\b`)
	disclosureFlow     = regexp.MustCompile(`"(?:nuxType|nux_type)"\s*:\s*"([^"]*)"`)
	disclosureProblem  = regexp.MustCompile(`(?i)"(?:isNdaRequired|requiresName)"\s*:\s*true|"(?:success|ok)"\s*:\s*false|"(?:status|result)"\s*:\s*"(?:error|failed|denied|blocked|rejected)"|NEXT_(?:REDIRECT|NOT_FOUND|HTTP_ERROR_FALLBACK)`)
	disclosureBoundary = regexp.MustCompile(`"(error|checkpoint|challenge)"\s*:\s*(true|\{|"[^"]*")`)
	flightID           = regexp.MustCompile(`^[0-9a-f]{1,8}$`)
)

func disclosurePayload(page string) string {
	text := string(unframeJSON([]byte(page)))
	if strings.HasPrefix(text, "{") && !strings.HasPrefix(text, `{\"`) {
		var envelope map[string]any
		if json.Unmarshal([]byte(text), &envelope) != nil || !validResponse(envelope) || nativeDecision(envelope) != nil {
			return ""
		}
		return text
	}
	return documentPayload(text, disclosureTextRe, disclosureField)
}

// Next also writes "error":"$1c" for its error boundary component and
// "checkpoint":"$@11d" for an asynchronous result. Only a module import
// or an explicitly cleared check is benign, not an arbitrary reference.
func blocksDisclosure(text string) bool {
	if disclosureProblem.MatchString(text) {
		return true
	}
	for _, m := range disclosureFlow.FindAllStringSubmatch(text, -1) {
		if m[1] != "ROW" {
			return true
		}
	}
	var rows map[string]string
	for _, m := range disclosureBoundary.FindAllStringSubmatch(text, -1) {
		if m[2] == `"$undefined"` || m[2] == `""` {
			continue
		}
		ref, ok := strings.CutPrefix(strings.Trim(m[2], `"`), "$")
		id := strings.TrimPrefix(ref, "@")
		if !ok || !flightID.MatchString(id) {
			return true
		}
		if rows == nil {
			rows = make(map[string]string)
			for line := range strings.SplitSeq(text, "\n") {
				if key, value, found := strings.Cut(line, ":"); found && flightID.MatchString(key) {
					rows[key] = value
				}
			}
		}
		row := rows[id]
		if m[1] == "error" && strings.HasPrefix(row, "I[") {
			continue
		}
		var check map[string]any
		if m[1] != "checkpoint" || json.Unmarshal([]byte(row), &check) != nil || !validResponse(check) || check["outcome"] != "ok" {
			return true
		}
	}
	return false
}

// Only the dedicated, first-party disclosure document can request the
// static ROW offer. A blank page, a redirect elsewhere or a failed lookup
// is not a request for consent. Never fill in half of another version.
func (page accessDocument) permitsROW(body []byte, previousVersion string) bool {
	if !page.disclosure || page.receipt.Source != "GET /access/disclosure" || !page.needsTerms() {
		return false
	}
	text := disclosurePayload(string(body))
	if text == "" || blocksDisclosure(text) {
		return false
	}
	if fields := disclosureField.FindAllStringIndex(text, 2); len(fields) > 0 {
		version := disclosureVerRe.FindStringSubmatch(text)
		return len(fields) == 1 && len(version) == 2 && version[1] == rowDisclosureVersion &&
			(previousVersion == "" || previousVersion == rowDisclosureVersion)
	}
	return page.receipt.Format == "html" && disclosureRoute.MatchString(text)
}

// A disclosure is one versioned offer, not two independent page fields.
// Decode Next fragments before matching, and reject conflicting versions.
func parseDisclosure(page string) (string, string) {
	text := disclosurePayload(page)
	bodies, versions := disclosureTextRe.FindAllStringIndex(text, -1), disclosureVerRe.FindAllStringIndex(text, -1)
	if len(bodies) == 0 || len(bodies) != len(versions) || blocksDisclosure(text) {
		return "", ""
	}
	var body, version string
	end := 0
	for i, field := range bodies {
		if field[0] < end || versions[i][0] < end {
			return "", ""
		}
		start := enclosingObjectStart(text, field[0])
		if start != enclosingObjectStart(text, versions[i][0]) {
			return "", ""
		}
		var raw string
		if start >= 0 {
			raw = extractJSONObject(text, start)
			end = start + len(raw)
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
		if strings.TrimSpace(b) == "" || strings.TrimSpace(v) == "" || strings.HasPrefix(b, "$") || strings.HasPrefix(v, "$") ||
			(i > 0 && (body != b || version != v)) {
			return "", ""
		}
		body, version = b, v
	}
	return body, version
}
