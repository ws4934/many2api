package register

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

// Kind is a local label. Field and Value are evidence, not a guess based on
// a generic checkpoint or an internal statistics bucket.
type Verification struct {
	Kind  string `json:"kind"`
	Field string `json:"field,omitempty"`
	Value string `json:"value,omitempty"`
}

func accessVerification(destination string, status map[string]any) Verification {
	dest := strings.ToLower(strings.TrimSpace(destination))
	subtype := strField(status, "checkpointType")
	check := strings.ToLower(strings.TrimSpace(subtype))
	ccvStatus := strField(status, "ccvStatus")
	ccv := strings.ToLower(strings.TrimSpace(ccvStatus))
	switch {
	case check == "face" || check == "face_verification" || check == "face_check":
		return Verification{"face", "status.checkpointType", subtype}
	case boolField(status, "isFaceVerificationRequired"):
		return Verification{"face", "status.isFaceVerificationRequired", "true"}
	case dest == "face_verification" || dest == "face_check":
		return Verification{"face", "resolvedDestination", destination}
	case check == "age" || check == "age_check" || check == "age_gate" || check == "age_verification":
		return Verification{"age", "status.checkpointType", subtype}
	case boolField(status, "isAgeGated"):
		return Verification{"age", "status.isAgeGated", "true"}
	case dest == "age" || dest == "age_gate" || dest == "age_verification":
		return Verification{"age", "resolvedDestination", destination}
	case ccv == "ccv_required" || ccv == "required":
		return Verification{"ccv", "status.ccvStatus", ccvStatus}
	case dest == "ccv":
		return Verification{"ccv", "resolvedDestination", destination}
	case check != "" && check != "none" && check != "not_required":
		return verificationCode("status.checkpointType", subtype)
	case dest == "checkpoint":
		return Verification{"unknown", "resolvedDestination", destination}
	}
	return Verification{}
}

var verificationToken = regexp.MustCompile(`(?i)^(?:2fa|[a-z][a-z0-9_.:-]{0,79})$`)

// Keep an unfamiliar provider enum visible in the detail, not in the
// unencrypted list column. Do not treat free-form challenge data as a type.
func verificationCode(field, value string) Verification {
	value = strings.TrimSpace(value)
	if !verificationToken.MatchString(value) {
		return Verification{Kind: "unknown"}
	}
	v := Verification{"other", field, value}
	switch strings.ToLower(value) {
	case "age", "age_check", "age_gate", "age_verification":
		v.Kind = "age"
	case "face", "face_check", "face_verification":
		v.Kind = "face"
	case "ccv", "ccv_required":
		v.Kind = "ccv"
	case "sms", "sms_otp", "sms_verification":
		v.Kind = "sms"
	case "phone", "phone_verification":
		v.Kind = "phone"
	case "email", "email_otp", "email_verification":
		v.Kind = "email"
	case "captcha", "recaptcha", "hcaptcha":
		v.Kind = "captcha"
	case "2fa", "two_factor", "two_factor_authentication":
		v.Kind = "twoFactor"
	case "device", "device_verification":
		v.Kind = "device"
	case "checkpoint", "verify", "challenge", "required", "true", "unknown", "none", "not_required":
		v.Kind = "unknown"
	}
	return v
}

// A Meta problem response can arrive after login, including on a terms
// submission. Only the typed decision identifies a web checkpoint; a 403,
// a link, or a message mentioning a checkpoint alone does not.
func webCheckpoint(status int, body []byte) bool {
	if status != http.StatusForbidden && (status < 200 || status >= 300 || !bytes.Contains(body, []byte(`"checkpointRequired"`))) {
		return false
	}
	var problem struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
	}
	return json.Unmarshal(unframeJSON(body), &problem) == nil && problem.Type == "checkpointRequired" &&
		(problem.Status == http.StatusForbidden || (status == http.StatusForbidden && problem.Status == 0))
}

// Even a normally optional request must stop the flow on a challenge.
func verificationStop(err error) bool {
	var problem *RegistrationError
	return errors.As(err, &problem) && problem.Code == "muse_confirm_challenge"
}

// Native challenge responses can predate the diagnostic metadata. Decode
// only explicit challenge fields from the stored, already formatted body.
func nativeVerification(body string) Verification {
	var data map[string]any
	if json.Unmarshal([]byte(body), &data) != nil {
		return Verification{Kind: "unknown"}
	}
	fallback := Verification{Kind: "unknown"}
	consider := func(field, value string) bool {
		if value == "" {
			return false
		}
		v := verificationCode(field, value)
		if v.Kind != "other" && v.Kind != "unknown" {
			fallback = v
			return true
		}
		if fallback.Field == "" || (v.Kind == "other" && fallback.Kind == "unknown") {
			fallback = v
		}
		return false
	}
	typeKeys := []string{"challenge_type", "checkpoint_type", "verification_type", "challengeType", "checkpointType", "verificationType"}
	for _, name := range []string{"challenge", "checkpoint"} {
		raw := data[name]
		if !hasVerificationStep(raw) {
			continue
		}
		switch x := raw.(type) {
		case map[string]any:
			for _, k := range append(typeKeys, "type", "method", "kind") {
				if consider(name+"."+k, strField(x, k)) {
					return fallback
				}
			}
		case string:
			if consider(name, x) {
				return fallback
			}
		case bool:
			consider(name, "true")
		}
	}
	for _, k := range typeKeys {
		if consider(k, strField(data, k)) {
			break
		}
	}
	return fallback
}
