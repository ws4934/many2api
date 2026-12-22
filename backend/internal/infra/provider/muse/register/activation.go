package register

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
)

func (r *Registrar) isDisclosurePage(req *http.Request) bool {
	site, err := url.Parse(r.siteURL)
	if err != nil || req.Method != http.MethodGet || !samePageOrigin(site, req.URL) {
		return false
	}
	path := strings.TrimSuffix(req.URL.Path, "/")
	return path == site.Path+"/access/disclosure" || path == site.Path+"/access/terms"
}

func (reg *RegistrationState) hasDisclosure() bool {
	return strings.TrimSpace(reg.DisclosureText) != "" && strings.TrimSpace(reg.DisclosureVersion) != ""
}

func (r *Registrar) accessDocument(reg *RegistrationState, resp *http.Response, body []byte) accessDocument {
	page := decodeAccessDocument(resp, body)
	if r.isDisclosurePage(resp.Request) {
		page.disclosure = true
		page.receipt.Source = "GET " + strings.TrimSuffix(resp.Request.URL.Path, "/")
	}
	if text, version := parseDisclosure(string(body)); text != "" && version != "" {
		reg.DisclosureText, reg.DisclosureVersion = text, version
	} else if page.disclosure || disclosureField.Match(body) {
		// Do not carry an earlier offer past a different or incomplete one.
		reg.DisclosureText, reg.DisclosureVersion = "", ""
	}
	return page
}

func (page accessDocument) emptyPage() bool {
	return page.missing && (page.receipt.Format == "html" || page.receipt.Format == "empty")
}

// A consent form reached by a server redirect or an explicit, eligible
// activation decision can request terms. A waitlist never does.
func (page accessDocument) needsTerms() bool {
	if page.disclosure && page.missing {
		return true
	}
	dest := strings.ToLower(strings.TrimSpace(page.destination))
	status := page.status
	return (dest == "activation" || productDestination(dest)) && validAccessSnapshot(dest, status) &&
		status["isTosAccepted"] == false && status["hasHatchAccess"] == true &&
		!boolField(status, "isNdaRequired") && !boolField(status, "requiresName") &&
		!isGeoBlocked(dest, status) && checkpointType(dest, status) == "" && accessOutcome(dest, status) != account.MuseWaitlist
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

// fetchDisclosure is the best-effort counterpart of the web client's
// fetch_disclosure(): it only enriches the current first-party offer and
// never turns an unrelated landing page into a decision.
func (r *Registrar) fetchDisclosure(ctx context.Context, reg *RegistrationState) error {
	resp, body, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/access/disclosure", "html_same", nil, nil)
	if err != nil {
		if verificationStop(err) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	site, err := url.Parse(r.siteURL)
	if err != nil || !samePageOrigin(site, resp.Request.URL) {
		return nil
	}
	text, version := parseDisclosure(string(body))
	if text != "" && version != "" {
		reg.DisclosureText, reg.DisclosureVersion = text, version
	}
	return nil
}

// The disclosure endpoint can redirect an authenticated user to an
// access decision instead of presenting a form. Keep that exact document.
func (r *Registrar) setupPage(ctx context.Context, reg *RegistrationState) (accessDocument, error) {
	reg.step("loading_terms")
	resp, body, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/access/disclosure", "html_same", nil, nil)
	if err != nil {
		return accessDocument{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return accessDocument{}, regErr(http.StatusBadGateway, "muse_disclosure_http", "读取服务条款失败", false).withResponse(resp, body)
	}
	if !r.isDisclosurePage(resp.Request) && !r.isAccessPage(resp.Request) {
		return accessDocument{}, regErr(http.StatusBadGateway, "muse_disclosure_redirect", "未到达服务条款页", false).withResponse(resp, body)
	}
	// Only a new registration or an explicit first-use decision invokes
	// setupPage. The static ROW text may supply the requested copy, but
	// must never be the reason an ordinary login enters setup.
	previousText, previousVersion := reg.DisclosureText, reg.DisclosureVersion
	reg.DisclosureText, reg.DisclosureVersion = "", ""
	page := r.accessDocument(reg, resp, body)
	if !reg.hasDisclosure() && page.permitsROW(body, previousVersion) {
		if previousText != "" && previousVersion != "" {
			reg.DisclosureText, reg.DisclosureVersion = previousText, previousVersion
		} else {
			reg.DisclosureText, reg.DisclosureVersion = rowDisclosureText, rowDisclosureVersion
			reg.step("terms_row_v0")
		}
	}
	if page.verification || (strings.EqualFold(strings.TrimSpace(page.destination), "waitlist") && validAccessSnapshot("waitlist", page.status)) {
		return page, nil
	}
	if page.needsTerms() && reg.hasDisclosure() {
		return page, nil
	}
	if reg.Existing && !page.needsTerms() && validAccessSnapshot(strings.ToLower(strings.TrimSpace(page.destination)), page.status) {
		return page, nil
	}
	return accessDocument{}, regErr(http.StatusBadGateway, "muse_disclosure_missing", "未能确认当前条款内容和版本", false).withReceipt(page.receipt)
}

// stabilizeAccess applies the same SID policy to login as registration:
// only waitlist and geo-blocked decisions rotate the sticky SID; verification
// cards and transport errors never do. Re-reading /access is read-only.
func (r *Registrar) stabilizeAccess(ctx context.Context, reg *RegistrationState, afterTerms bool, cause error) error {
	if cause != nil {
		if err := r.retryAccessWithSID(ctx, reg, afterTerms, cause, "geo_blocked"); err != nil {
			return err
		}
	}
	for reg.Outcome == account.MuseWaitlist {
		if !r.rotateSID(reg, "waitlist") {
			break
		}
		if !waitForProxyRotation(ctx) {
			return ctx.Err()
		}
		if err := r.checkRegistrationAccess(ctx, reg, afterTerms); err != nil {
			if err := r.retryAccessWithSID(ctx, reg, afterTerms, err, "geo_blocked"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Registrar) resolveLogin(ctx context.Context, reg *RegistrationState, page accessDocument, log func(string)) error {
	// A missing access snapshot permits a read-only workspace check.
	// None, unavailable and retryable say nothing about acceptance.
	if (!page.disclosure && page.emptyPage()) || (page.disclosure && page.missing && !reg.hasDisclosure()) {
		reg.step("access_unavailable")
		receipt, err := r.verifiedWorkspace(ctx, reg, "")
		if err != nil {
			return err
		}
		reg.Outcome, reg.AccessResponse = account.MuseProduct, receipt
		reg.step("session_ready")
		return nil
	}

	readTerms := page.needsTerms() && !reg.hasDisclosure()
	if readTerms {
		setup, err := r.setupPage(ctx, reg)
		if err != nil && !disclosureUnavailable(err) {
			return err
		}
		if err == nil {
			page = setup
		}
	}
	if page.needsTerms() || page.pendingWorkspace() {
		return r.initializeLogin(ctx, reg, page, log)
	}
	if err := page.apply(reg, true); err != nil {
		if err := r.stabilizeAccess(ctx, reg, true, err); err != nil {
			return err
		}
	} else if err := r.stabilizeAccess(ctx, reg, true, nil); err != nil {
		return err
	}
	if reg.Outcome != account.MuseProduct {
		// FinishLogin turns waitlist/checkpoint into a saved pending result;
		// only a real provider error is returned here.
		return nil
	}
	if readTerms {
		reg.step("access_rechecked")
	}
	_, err := r.verifiedWorkspace(ctx, reg, "")
	return err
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
func (r *Registrar) initializeLogin(ctx context.Context, reg *RegistrationState, page accessDocument, log func(string)) error {
	if err := reg.verifySetupIdentity(); err != nil {
		return err
	}
	if page.needsTerms() {
		if err := r.acceptTOS(ctx, reg, log); err != nil {
			return err
		}
		verifyWorkspace, err := r.accessAfterTerms(ctx, reg)
		if err != nil {
			if err := r.stabilizeAccess(ctx, reg, true, err); err != nil {
				return err
			}
		} else if reg.Outcome == account.MuseWaitlist {
			if err := r.stabilizeAccess(ctx, reg, true, nil); err != nil {
				return err
			}
		}
		if !verifyWorkspace && reg.Outcome != account.MuseProduct {
			return nil
		}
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
		if verificationStop(err) {
			return err
		}
		log("stateful-sharing 未确认")
	}
	if err := r.wakeAndReadSession(ctx, reg, log); err != nil {
		return err
	}
	reg.Outcome = account.MuseProduct
	return nil
}
