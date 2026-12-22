package register

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
)

func (r *Registrar) isDisclosurePage(req *http.Request) bool {
	site, err := url.Parse(r.siteURL)
	return err == nil && req.Method == http.MethodGet && samePageOrigin(site, req.URL) &&
		strings.TrimSuffix(req.URL.Path, "/") == site.Path+"/access/disclosure"
}

func (reg *RegistrationState) hasDisclosure() bool {
	return strings.TrimSpace(reg.DisclosureText) != "" && strings.TrimSpace(reg.DisclosureVersion) != ""
}

func (r *Registrar) accessDocument(reg *RegistrationState, resp *http.Response, body []byte) accessDocument {
	page := decodeAccessDocument(resp, body)
	if r.isDisclosurePage(resp.Request) {
		page.disclosure = true
		page.receipt.Source = "GET /access/disclosure"
	}
	if text, version := parseDisclosure(string(body)); text != "" && version != "" {
		reg.DisclosureText, reg.DisclosureVersion = text, version
	}
	return page
}

func (page accessDocument) emptyPage() bool {
	return page.missing && (page.receipt.Format == "html" || page.receipt.Format == "empty")
}

// The normal onboarding landing can be named "waitlist" before acceptance,
// but the actual waitlist and verification pages must not trigger setup.
func (page accessDocument) needsTerms() bool {
	if page.disclosure && page.missing {
		return true
	}
	dest := strings.ToLower(strings.TrimSpace(page.destination))
	status := page.status
	if !validAccessSnapshot(dest, status) || status["isTosAccepted"] != false ||
		status["hasHatchAccess"] == false || isGeoBlocked(dest, status) || checkpointType(dest, status) != "" {
		return false
	}
	return dest == "activation" || productDestination(dest) || (dest == "waitlist" && status["hasHatchAccess"] == true)
}

// Activation can be interrupted after terms were accepted. Resume the
// workspace only when access is granted and no other action is pending.
func (page accessDocument) pendingWorkspace() bool {
	status := page.status
	dest := strings.ToLower(strings.TrimSpace(page.destination))
	return dest == "activation" && validAccessSnapshot(dest, status) &&
		status["isTosAccepted"] == true && status["hasHatchAccess"] == true &&
		status["hasCompletedActivation"] == false && !boolField(status, "isVmTypeSelectionRequired") &&
		!boolField(status, "isNdaRequired") && !boolField(status, "requiresName") &&
		!isGeoBlocked(dest, status) && checkpointType(dest, status) == "" && accessOutcome(dest, status) != account.MuseWaitlist
}

// The disclosure is tied to this session. Never invent a version, combine
// two partial pages or submit a landing from a different site.
func (r *Registrar) loadDisclosure(ctx context.Context, reg *RegistrationState) error {
	reg.DisclosureText, reg.DisclosureVersion = "", ""
	reg.step("loading_terms")
	resp, body, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/access/disclosure", "html_same", nil, nil)
	if err != nil {
		return err
	}
	missing := regErr(http.StatusBadGateway, "muse_disclosure_missing", "未能确认当前条款内容和版本", false)
	if resp.StatusCode != http.StatusOK || !r.isDisclosurePage(resp.Request) {
		return missing.withResponse(resp, body)
	}
	page := r.accessDocument(reg, resp, body)
	if !reg.hasDisclosure() || !page.needsTerms() {
		return missing.withReceipt(page.receipt)
	}
	return nil
}

func (r *Registrar) resolveLogin(ctx context.Context, reg *RegistrationState, page accessDocument, log func(string)) error {
	if page.pendingWorkspace() {
		if err := reg.verifySetupIdentity(); err != nil {
			return err
		}
		return r.initializeWorkspace(ctx, reg, log)
	}
	if page.needsTerms() {
		return r.initializeLogin(ctx, reg, log, nil)
	}
	// An authenticated workspace is sufficient when the page is only a
	// shell. A transient lookup alone is not evidence of unaccepted terms.
	if page.emptyPage() {
		reg.step("access_unavailable")
	} else if err := page.apply(reg, true); err != nil || reg.Outcome != account.MuseProduct {
		return err
	}
	receipt, err := r.verifiedWorkspace(ctx, reg, "")
	if err != nil {
		var problem *RegistrationError
		if page.emptyPage() && errors.As(err, &problem) &&
			(problem.Code == "muse_workspace_retryable" || problem.Code == "muse_workspace_missing") {
			return r.initializeLogin(ctx, reg, log, problem)
		}
		return err
	}
	if page.emptyPage() {
		reg.Outcome, reg.AccessResponse = account.MuseProduct, receipt
		reg.step("session_ready")
	}
	return nil
}

func (reg *RegistrationState) verifySetupIdentity() error {
	if reg.BoundLoginID != nil && (*reg.BoundLoginID == "" || *reg.BoundLoginID != reg.FrlAccountID) {
		return regErr(http.StatusConflict, "identity_mismatch", "账号身份不一致，未提交条款", false)
	}
	if strings.TrimSpace(reg.FrlAccountID) == "" || strings.TrimSpace(cookieValue(museCookies(reg.Cookies), cookieSession)) == "" {
		return regErr(http.StatusBadGateway, "muse_session_failed", "登录会话不完整，未提交条款", false)
	}
	return nil
}

// Called only by a confirmed login. The caller's in-flight checkpoint covers
// acceptance too: a failed or ambiguous POST is never replayed.
func (r *Registrar) initializeLogin(ctx context.Context, reg *RegistrationState, log func(string), unresolved *RegistrationError) error {
	if err := reg.verifySetupIdentity(); err != nil {
		return err
	}
	if unresolved != nil || !reg.hasDisclosure() {
		if err := r.loadDisclosure(ctx, reg); err != nil {
			// A workspace recovery may discover no pending onboarding at all.
			// Preserve the workspace diagnosis if there is no terms form.
			var cause *RegistrationError
			if unresolved != nil && errors.As(err, &cause) && cause.Code == "muse_disclosure_missing" {
				return unresolved
			}
			return err
		}
	}
	if err := r.acceptTOS(ctx, reg, log); err != nil {
		return err
	}
	verifyWorkspace, err := r.accessAfterTerms(ctx, reg)
	if err != nil || (!verifyWorkspace && reg.Outcome != account.MuseProduct) {
		return err
	}
	return r.initializeWorkspace(ctx, reg, log)
}

// Returns true if workspace verification must establish the final decision.
// A terms receipt or an intermediate activation page is not sufficient.
func (r *Registrar) accessAfterTerms(ctx context.Context, reg *RegistrationState) (bool, error) {
	reg.resetAccess()
	page, err := r.fetchAccess(ctx, reg)
	if err != nil {
		return false, err
	}
	if page.needsTerms() {
		return false, regErr(http.StatusBadGateway, "muse_accept_tos_failed", "服务条款状态未确认", false).withReceipt(page.receipt)
	}
	if page.pendingWorkspace() {
		return true, nil
	}
	if page.emptyPage() {
		reg.step("access_unavailable")
		return true, nil
	}
	if err := page.apply(reg, true); err != nil {
		return false, err
	}
	if reg.Existing {
		reg.step("access_rechecked")
	}
	return false, nil
}

func (r *Registrar) initializeWorkspace(ctx context.Context, reg *RegistrationState, log func(string)) error {
	reg.step("workspace_initializing")
	if _, _, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/hatch/stateful-sharing", "json", nil, nil); err != nil {
		log("stateful-sharing 未确认")
	}
	if err := r.wakeAndReadSession(ctx, reg, log); err != nil {
		return err
	}
	reg.Outcome = account.MuseProduct
	return nil
}
