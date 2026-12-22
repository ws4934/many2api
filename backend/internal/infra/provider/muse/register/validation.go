package register

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
)

// A decision and its receipt must come from one document.
type accessDocument struct {
	destination  string
	status       map[string]any
	receipt      *UpstreamResponse
	missing      bool
	disclosure   bool
	verification bool
}

func accessRoutePage(path string) (destination string, verification bool) {
	path = strings.TrimSuffix(path, "/")
	switch {
	case strings.HasSuffix(path, "/access/verification"):
		return "age_verification", true
	case strings.HasSuffix(path, "/access/waitlist"):
		return "waitlist", false
	default:
		return "", false
	}
}

func decodeAccessDocument(resp *http.Response, body []byte) accessDocument {
	text := accessText(string(body))
	dest, status, raw := accessObject(text)
	reply := accessReceipt(resp, body, raw)
	if resp.Request.URL.Path == "/" {
		reply.Source = "GET /"
	}
	routeDest, verification := accessRoutePage(resp.Request.URL.Path)
	routeFallback := dest == "" && len(status) == 0 && routeDest != "" && raw == "" && !resolvedDestRe.MatchString(text)
	if routeFallback {
		dest = routeDest
		if verification {
			status = map[string]any{"isAgeGated": true}
		} else {
			status = map[string]any{"waitlistStatus": "waitlisted"}
		}
	}
	missing := reply.Format == "empty" || (text != "" && raw == "" && !accessSignal.MatchString(text))
	if routeFallback {
		missing = false
	}
	return accessDocument{destination: dest, status: status, receipt: reply, missing: missing, verification: verification}
}

func (r *Registrar) isAccessPage(req *http.Request) bool {
	site, err := url.Parse(r.siteURL)
	if err != nil || req.Method != http.MethodGet || !samePageOrigin(site, req.URL) {
		return false
	}
	path := strings.TrimSuffix(req.URL.Path, "/")
	if path == site.Path || path == site.Path+"/access" {
		return true
	}
	_, verification := accessRoutePage(path)
	return verification || path == site.Path+"/access/waitlist"
}

func (r *Registrar) fetchAccess(ctx context.Context, reg *RegistrationState) (accessDocument, error) {
	resp, body, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/access", "html_same", nil, nil)
	if err != nil {
		return accessDocument{}, err
	}
	if resp.StatusCode != http.StatusOK || !(r.isAccessPage(resp.Request) || r.isDisclosurePage(resp.Request)) {
		return accessDocument{}, regErr(http.StatusBadGateway, "muse_access_failed", "无法读取产品访问状态", false).withResponse(resp, body)
	}
	return r.accessDocument(reg, resp, body), nil
}

// A failed refresh must not leave an earlier PRODUCT or waitlist decision
// available to the terminal record.
func (reg *RegistrationState) resetAccess() {
	reg.Outcome, reg.Checkpoint, reg.AccessResponse = account.MuseFail, "", nil
}

func (r *Registrar) checkRegistrationAccess(ctx context.Context, reg *RegistrationState, afterTerms bool) error {
	reg.resetAccess()
	page, err := r.fetchAccess(ctx, reg)
	if err != nil {
		return err
	}
	if !afterTerms && !reg.Existing && reg.FrlAccessToken != "" && (page.emptyPage() || (page.disclosure && page.missing)) {
		// A missing status may be the onboarding screen, but only a
		// current first-party disclosure authorizes the terms step.
		if !page.disclosure || !reg.hasDisclosure() {
			setup, err := r.setupPage(ctx, reg)
			if err != nil && !disclosureUnavailable(err) {
				return err
			}
			if err == nil && (setup.verification || (strings.EqualFold(strings.TrimSpace(setup.destination), "waitlist") && validAccessSnapshot("waitlist", setup.status))) {
				return setup.apply(reg, afterTerms)
			}
		}
		reg.termsAccepted = false
		return nil
	}
	return page.apply(reg, afterTerms)
}

func (page accessDocument) apply(reg *RegistrationState, afterTerms bool) error {
	status, reply := page.status, page.receipt
	reg.AccessResponse = reply
	dest := strings.ToLower(strings.TrimSpace(page.destination))
	if !validAccessSnapshot(dest, status) {
		if page.verification {
			// Muse's dedicated verification route can render a partial
			// snapshot while the challenge is active. Treat the route itself
			// as the checkpoint instead of rejecting it as an access failure.
			reg.Outcome, reg.Checkpoint = account.MuseCheckpoint, "age"
			reg.AccessResponse = reply
			if reply.Verification.Kind == "" || reply.Verification.Kind == "ccv" || reply.Verification.Kind == "unknown" {
				value := dest
				if value == "" {
					value = "age_verification"
				}
				reply.Verification = Verification{Kind: "age", Field: "resolvedDestination", Value: value}
			}
			return nil
		}
		return regErr(http.StatusBadGateway, "muse_access_failed", "无法确认产品访问状态", false).withReceipt(reply)
	}
	reply.Verification = accessVerification(page.destination, status)
	outcome := accessOutcome(dest, status)
	if page.verification && outcome != account.MuseProduct {
		// The first-party verification route is stronger evidence than a
		// generic geo/waitlist flag on the same page; do not rotate SID.
		outcome = account.MuseCheckpoint
	}
	// A real waitlist can coexist with unaccepted terms. In the captured
	// account-selection flow CCV was secondary to that waitlist.
	waitingWithCCV := (dest == "waitlist" || dest == "waitlist_joined") &&
		status["hasHatchAccess"] == false && reply.Verification.Kind == "ccv"
	if reg.Existing && !page.verification && (outcome == account.MuseWaitlist || waitingWithCCV) {
		reg.Outcome, reg.Checkpoint = account.MuseWaitlist, checkpointType(dest, status)
		return nil
	}
	// Other verification steps are not region failures. Report the actual
	// verification instead of guessing CCV from a generic checkpoint.
	if outcome == account.MuseCheckpoint {
		reg.Outcome, reg.Checkpoint = outcome, checkpointType(dest, status)
		if page.verification && (reg.Checkpoint == "" || reg.Checkpoint == "checkpoint") &&
			(reply.Verification.Kind == "" || reply.Verification.Kind == "ccv" || reply.Verification.Kind == "unknown") {
			// /access/verification is Muse's age-confirmation route. A shell
			// without an explicit snapshot still proves that verification is
			// required; do not turn it into a generic access failure. Preserve
			// explicit phone/web/email challenges if Muse returned one.
			reg.Checkpoint = "age"
			reply.Verification = Verification{Kind: "age", Field: "resolvedDestination", Value: dest}
		}
		return nil
	}
	if isGeoBlocked(dest, status) {
		reg.Outcome, reg.Checkpoint = outcome, checkpointType(dest, status)
		return regErr(http.StatusForbidden, "geo_blocked", "账号访问受限", true).withReceipt(reply)
	}
	if !afterTerms {
		reg.termsAccepted = status["isTosAccepted"] == true
		// Activation and waitlist may still change. Neither grants product access.
		return nil
	}
	if accepted, present := status["isTosAccepted"]; present && accepted != true {
		return regErr(http.StatusBadGateway, "muse_accept_tos_failed", "服务条款状态未确认", false).withReceipt(reply)
	}
	if outcome == account.MuseFail {
		return regErr(http.StatusBadGateway, "muse_access_failed", "未能确认最终产品访问状态", false).withReceipt(reply)
	}
	reg.Outcome = outcome
	return nil
}

func disclosureUnavailable(err error) bool {
	var problem *RegistrationError
	if !errors.As(err, &problem) {
		return false
	}
	switch problem.Code {
	case "muse_disclosure_missing", "muse_disclosure_http", "muse_disclosure_redirect":
		return true
	default:
		return false
	}
}

func validAccessSnapshot(dest string, status map[string]any) bool {
	if !validResponse(status) || dest == "" {
		return false
	}
	for _, key := range []string{"hasHatchAccess", "isGeoGated", "isTosAccepted", "isAgeGated", "isFaceVerificationRequired",
		"hasCompletedActivation", "hasProvisionedVm", "hasClearedAcquisition"} {
		if v, present := status[key]; present {
			if _, ok := v.(bool); !ok {
				return false
			}
		}
	}
	for _, key := range []string{"waitlistStatus", "ccvStatus", "checkpointType"} {
		if v := status[key]; v != nil {
			if _, ok := v.(string); !ok {
				return false
			}
		}
	}
	switch dest {
	case "product", "main_app":
		// Some snapshots omit hasHatchAccess while still providing other
		// recognized access fields. An explicit false (without a verification
		// or geo gate) is contradictory; an unrelated status object is not
		// evidence of a product decision.
		if access, present := status["hasHatchAccess"]; present {
			return access == true || boolField(status, "isGeoGated") || checkpointType(dest, status) != ""
		}
		for _, key := range []string{"waitlistStatus", "ccvStatus", "checkpointType", "isGeoGated", "isTosAccepted",
			"isAgeGated", "isFaceVerificationRequired", "hasCompletedActivation", "hasProvisionedVm", "hasClearedAcquisition"} {
			if _, ok := status[key]; ok {
				return true
			}
		}
		return false
	case "activation", "waitlist", "waitlist_joined":
		return true
	default:
		return checkpointType(dest, status) != ""
	}
}

func (r *Registrar) verifiedWorkspace(ctx context.Context, reg *RegistrationState, expectedID string) (*UpstreamResponse, error) {
	w, err := r.readWorkspace(ctx, reg)
	if err != nil {
		return nil, err
	}
	address, err := url.Parse(w.endpoint)
	if err != nil || address.Scheme != "wss" || address.Hostname() == "" || address.User != nil ||
		(expectedID != "" && expectedID != w.id) || strings.TrimSpace(cookieValue(museCookies(reg.Cookies), cookieSession)) == "" {
		return nil, regErr(http.StatusBadGateway, "muse_session_failed", "工作区会话不完整或不一致", false).withReceipt(w.receipt)
	}
	// The reference client falls back to vm_id when the session omits vm_name.
	name := strings.TrimSpace(w.name)
	if name == "" {
		name = w.id
	}
	reg.VMID, reg.VMName, reg.VMEndpoint = w.id, name, w.endpoint
	return w.receipt, nil
}

var homeVMIDRe = regexp.MustCompile(`(?i)vmId["\\]*\s*:\s*["\\]*([0-9a-fA-F-]{36})`)

// The web client falls back to the onboarding homepage when /api/session has
// not exposed a VM id yet. Keep this read-only and never invent an identity
// from an unrelated page.
func (r *Registrar) readHomeVMID(ctx context.Context, reg *RegistrationState) (string, error) {
	resp, body, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/?aymh_complete=1", "html", nil, nil)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", regErr(http.StatusBadGateway, "muse_session_failed", "无法读取工作区标识", false).withResponse(resp, body)
	}
	match := homeVMIDRe.FindSubmatch(body)
	if len(match) != 2 {
		return "", nil
	}
	id, err := uuid.Parse(string(match[1]))
	if err != nil {
		return "", nil
	}
	return id.String(), nil
}

func (r *Registrar) wakeAndReadSession(ctx context.Context, reg *RegistrationState, log func(string)) error {
	invalid := regErr(http.StatusBadGateway, "muse_session_failed", "未能确认工作区会话", false)
	initial, err := r.readWorkspace(ctx, reg)
	id := ""
	if err == nil {
		id = initial.id
	} else {
		var problem *RegistrationError
		if errors.As(err, &problem) && (problem.Code == "muse_workspace_missing" || problem.Code == "muse_session_failed") {
			if fallback, fallbackErr := r.readHomeVMID(ctx, reg); fallbackErr == nil && fallback != "" {
				id = fallback
			} else if verificationStop(fallbackErr) {
				return fallbackErr
			} else if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		if id == "" {
			return err
		}
	}
	wakeBody, _ := json.Marshal(map[string]any{
		"vm_id": id, "retry_count": 0, "connect_attempt_id": uuid.NewString(),
		"wake_trigger": "mount", "open_id": uuid.NewString(), "away_ms": 0,
	})
	resp, body, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/hatch/vm/wake", "json", wakeBody, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || (len(body) > 0 && !validResponse(r.jsonBody(body))) {
		return invalid.withResponse(resp, body)
	}
	// Take all fields from one fresh response. Never fill a missing field
	// from a stale snapshot, or accept an identity change during confirmation.
	receipt, err := r.verifiedWorkspace(ctx, reg, id)
	if err != nil {
		return err
	}
	if reg.AccessResponse == nil {
		reg.AccessResponse = receipt
	}
	tokenBody, _ := json.Marshal(map[string]any{"vmAddress": reg.VMEndpoint, "vmName": reg.VMName, "force_refresh": true})
	resp, body, err = r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/hatch/token", "json", tokenBody, nil)
	if err != nil {
		return err
	}
	token := r.jsonBody(body)
	if resp.StatusCode != http.StatusOK || !validResponse(token) || strings.TrimSpace(strField(token, "token")) == "" {
		return regErr(http.StatusBadGateway, "muse_session_failed", "工作区会话不可用", false).withResponse(resp, body)
	}
	if strings.TrimSpace(cookieValue(museCookies(reg.Cookies), cookieSession)) == "" {
		return invalid.withResponse(resp, body)
	}
	reg.step("session_ready")
	log("session OK")
	return nil
}

// Business failures may be embedded in an HTTP 200 reply. A zero
// error_code or an empty error_text is part of a successful response.
func responseHasError(data map[string]any) bool {
	if errs := data["errors"]; errs != nil {
		if list, ok := errs.([]any); !ok || len(list) > 0 {
			return true
		}
	}
	return responseErrorFields(data)
}

// GraphQL interprets its own errors array (e.g. partial reads).
func responseErrorFields(data map[string]any) bool {
	for _, key := range []string{"status", "registration_state"} {
		switch value := data[key].(type) {
		case string:
			switch strings.ToLower(strings.TrimSpace(value)) {
			case "error", "failed", "blocked", "denied", "rejected":
				return true
			}
		case float64:
			if value >= 400 && value < 600 {
				return true
			}
		}
	}
	switch data["error_code"] {
	case nil, "", "0", float64(0):
	default:
		return true
	}
	for _, key := range []string{"error", "error_type", "error_message", "error_text"} {
		switch data[key] {
		case nil, false, "", float64(0):
		default:
			return true
		}
	}
	return false
}

func validResponse(data map[string]any) bool {
	if len(data) == 0 || responseHasError(data) {
		return false
	}
	success, present := data["success"]
	return !present || success == true
}

// A 201 may create a challenge without routing hints. Negative flags
// have priority over otp_sent; false challenge markers are not errors.
func rejectedOTPDispatch(out map[string]any) bool {
	return out == nil || (len(out) > 0 && !validResponse(out)) || out["otp_sent"] == false ||
		hasVerificationStep(out["redirect"]) || hasVerificationStep(out["challenge"]) || hasVerificationStep(out["checkpoint"])
}

// Dispatch, the login flow and Muse membership are separate facts. In
// particular, send-otp can return otp_sent + login + has_muse_account=false.
// The OTP confirmation, not this hint, decides whether a login is available.
func validOTPDispatch(out map[string]any) bool {
	if rejectedOTPDispatch(out) {
		return false
	}
	flow := out["flow"]
	if flow != nil && flow != "register" && flow != "login" {
		return false
	}
	existing, present := out["has_muse_account"]
	hasAccount, valid := existing.(bool)
	if present && existing != nil && !valid {
		return false
	}
	switch out["registration_state"] {
	case "otp_sent":
		return true
	case nil:
		// Older replies only supplied routing hints. Without a receipt
		// they still need to agree before we report a successful send.
		return flow != nil && (!present || (valid && hasAccount == (flow == "login")))
	default:
		return false
	}
}

// ConfirmsOTPDispatch reuses the live parser when displaying a historical
// send-otp failure. A 2xx status or a routing hint alone is not evidence.
func (u *UpstreamResponse) ConfirmsOTPDispatch() bool {
	if u == nil || (u.Status != http.StatusOK && u.Status != http.StatusCreated) || u.Format != "json" ||
		(u.Source != "" && u.Source != "POST /api/auth/native/send-otp") {
		return false
	}
	var out map[string]any
	return json.Unmarshal(unframeJSON([]byte(u.Body)), &out) == nil &&
		out["registration_state"] == "otp_sent" && validOTPDispatch(out)
}

// Routing hints are not proof of verification or delivery. When missing,
// preserve the manual input and rely on the existing OTP confirmation.
func manualOTPReceipt(out map[string]any) bool {
	if rejectedOTPDispatch(out) || (out["type"] != nil && out["type"] != "") {
		return false
	}
	switch out["registration_state"] {
	case nil, "", "otp_sent":
	default:
		return false
	}
	switch out["flow"] {
	case nil, "", "login", "register", "registration", "signup":
	default:
		return false
	}
	_, flag := out["has_muse_account"].(bool)
	return out["has_muse_account"] == nil || flag
}
