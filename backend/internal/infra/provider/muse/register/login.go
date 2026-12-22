package register

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
)

// NewLoginState prepares a fresh email-OTP login session for an existing local
// account, reusing its browser identity and egress affinity.
func (r *Registrar) NewLoginState(accountID uint64, identityKey, lang, region string, egressNodeID uint64, sessionID string) *RegistrationState {
	state := r.newState(sessionID, identityKey, lang, region, egressNodeID)
	state.RebindAccountID = accountID
	return state
}

// NewSavedLoginState starts with this local account's remembered-device
// cookies, never a caller-supplied remote ID or a prior authenticated session.
func (r *Registrar) NewSavedLoginState(credential accountdomain.Credential, cipher *security.Cipher, identityKey, lang, region string, egressNodeID uint64, sessionID, accountID string) (*RegistrationState, error) {
	reg, err := r.NewAccountState(credential, cipher, identityKey, lang, region, egressNodeID, sessionID)
	if err != nil {
		return nil, err
	}
	reg.Cookies = slices.DeleteFunc(museCookies(reg.Cookies), func(c cookie) bool { return registrationSessionCookie(c.Name) })
	reg.savedLogin = true
	reg.FrlAccountID = accountID
	return reg, nil
}

// A missing, ambiguous or contradictory binding cannot select an account.
// A masked email on its own is not proof of identity.
func savedLoginMatch(items []any, email, accountID string) string {
	var match string
	for _, item := range items {
		data := asMap(item)
		id := strings.TrimSpace(strField(data, "account_cuid"))
		address := strings.TrimSpace(strField(data, "email"))
		// Some saved accounts use contact instead of email. The captured
		// contact and masked_contact can both be masked; neither is a match.
		contact := strings.TrimSpace(strField(data, "contact"))
		if strings.Contains(contact, "@") && !strings.Contains(contact, "*") {
			if address != "" && !strings.EqualFold(address, contact) {
				continue
			}
			address = contact
		}
		frl := strings.TrimSpace(strField(data, "frl_account_id"))
		if id == "" || !validResponse(data) {
			continue
		}
		if address != "" && !strings.EqualFold(address, email) {
			continue
		}
		if frl != "" && accountID != "" && frl != accountID {
			continue
		}
		if address == "" && (frl == "" || frl != accountID) {
			continue
		}
		if match != "" && match != id {
			return ""
		}
		match = id
	}
	return match
}

// StartLogin opens the Muse auth flow and sends an OTP to an existing email.
// It deliberately does not emit registration funnel telemetry.
func (r *Registrar) StartLogin(ctx context.Context, reg *RegistrationState, email string, log func(string)) (*RegisterStartResult, error) {
	count, err := r.PrepareLogin(ctx, reg, email, log)
	if err != nil {
		return nil, err
	}
	return r.SendOTP(ctx, reg, count, log)
}

// PrepareLogin never submits an OTP request or starts a registration.
func (r *Registrar) PrepareLogin(ctx context.Context, reg *RegistrationState, email string, log func(string)) (int, error) {
	reg.Email = strings.TrimSpace(email)
	if log == nil {
		log = func(string) {}
	}
	if err := r.openHome(ctx, reg, nil, nil); err != nil {
		return 0, err
	}
	log("open_home OK")

	return r.restartAuth(ctx, reg, log)
}

func hasVerificationStep(value any) bool {
	switch value {
	case nil, false, "", float64(0):
		return false
	default:
		return true
	}
}

// Decode business decisions the same way at every native step. A
// gateway or server failure is not a verdict on the code or account.
func (r *Registrar) nativeReply(resp *http.Response, data []byte) (map[string]any, error) {
	out := r.jsonBody(data)
	if resp.StatusCode < http.StatusInternalServerError {
		if decision := nativeDecision(out); decision != nil {
			return nil, decision.withResponse(resp, data)
		}
	}
	return out, nil
}

// Interpret only explicit native decisions. A malformed response or a generic
// HTTP error isn't proof that an account was refused or needs verification.
func nativeDecision(out map[string]any) *RegistrationError {
	if hasVerificationStep(out["challenge"]) || hasVerificationStep(out["checkpoint"]) {
		return regErr(http.StatusConflict, "muse_confirm_challenge", "需要额外验证", false)
	}
	switch strings.ToLower(strings.TrimSpace(strField(out, "registration_state"))) {
	case "checkpoint_required", "challenge_required", "verification_required":
		return regErr(http.StatusConflict, "muse_confirm_challenge", "需要额外验证", false)
	case "blocked", "denied", "rejected":
		return regErr(http.StatusForbidden, "muse_request_blocked", "Muse 拒绝了请求", false)
	}
	switch strings.ToUpper(strField(asMap(out["error"]), "code")) {
	case "DENIED", "ACCESS_DENIED", "BLOCKED":
		return regErr(http.StatusForbidden, "muse_request_blocked", "Muse 拒绝了请求", false)
	}
	return nil
}

// confirmOTP submits the code once, without creating an account or starting
// a login. Callers must honor the user's selected action on the result.
func (r *Registrar) confirmOTP(ctx context.Context, reg *RegistrationState, code string) (map[string]any, error) {
	confirmBody, _ := json.Marshal(map[string]any{
		"otp_code": strings.TrimSpace(code), "remember_device": true,
		"supports_muse_link_transparency": true, "security_key_related_origins": true,
	})
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/native/confirm-otp", "json", confirmBody, r.authHeaders(reg))
	if err != nil {
		return nil, err
	}
	out, err := r.nativeReply(resp, data)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 500 && out["type"] == "invalidCode" {
		return nil, regErr(http.StatusBadRequest, "otp_invalid", "验证码无效或已过期", false).withResponse(resp, data)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, startHTTPError(resp, data, "muse_confirm_otp_failed")
	}
	if !validResponse(out) {
		return nil, regErr(http.StatusBadGateway, "muse_confirm_unexpected", "验证码确认响应无效", false).withResponse(resp, data)
	}
	if out["registration_state"] == "account_selection_required" {
		if out["auth_meta_session"] != nil {
			return nil, regErr(http.StatusConflict, "muse_confirm_conflict", "账号选择与登录会话冲突", false).withResponse(resp, data)
		}
		reg.MetaAccounts = metaAccounts(out)
		return nil, regErr(http.StatusConflict, "muse_account_selection_required", "Muse 要求选择账号", false).withResponse(resp, data)
	}
	if out["auth_meta_session"] != nil {
		if err := reg.captureLogin(out); err != nil {
			return nil, err.withResponse(resp, data)
		}
		return out, nil
	}
	if out["registration_state"] == "completion_required" {
		// A login-only check may release a mailbox on this classification.
		// Never infer it from contradictory confirmation fields.
		if (out["has_muse_account"] != nil && out["has_muse_account"] != false) ||
			(out["flow"] != nil && out["flow"] != "register") {
			return nil, regErr(http.StatusBadGateway, "muse_confirm_unexpected", "验证码确认结果冲突", false).withResponse(resp, data)
		}
		return out, nil
	}
	if strField(out, "redirect_to") != "" {
		return nil, regErr(http.StatusBadGateway, "muse_confirm_redirect", "验证码确认仅返回跳转，未取得登录会话", false).withResponse(resp, data)
	}
	return nil, regErr(http.StatusBadGateway, "muse_confirm_incomplete", "未返回登录会话或注册确认状态", false).withResponse(resp, data)
}

// ConfirmLogin verifies the OTP for an existing account and refreshes its
// session cookies. It never calls register-completion, accept-tos, invite
// redemption or VM wake — those belong to the registration flow.
func (r *Registrar) ConfirmLogin(ctx context.Context, reg *RegistrationState, code string, log func(string)) (*RegistrationResult, error) {
	if log == nil {
		log = func(string) {}
	}
	confirmData, err := r.confirmOTP(ctx, reg, code)
	if err != nil {
		return nil, err
	}
	if confirmData["registration_state"] == "completion_required" {
		return nil, regErr(http.StatusConflict, "muse_account_not_found", "该邮箱尚未注册 Muse 账号，请使用注册功能", true).withJSON(confirmData)
	}
	log("confirm-otp OK（登录已有账号）")
	return r.FinishLogin(ctx, reg, log)
}

// A pending step and a completed authenticated session cannot both be
// authoritative. Do not infer account ownership from either in that case.
func sessionConflict(out map[string]any) bool {
	if out["auth_meta_session"] == nil {
		return false
	}
	switch out["registration_state"] {
	case "completion_required", "account_selection_required", "otp_sent":
		return true
	}
	return false
}

// A registration may first learn that the address already exists at OTP
// confirmation. Keep the verified session without bootstrapping it yet.
func (reg *RegistrationState) captureLogin(confirmData map[string]any) *RegistrationError {
	session := asMap(confirmData["auth_meta_session"])
	if !validResponse(session) {
		return regErr(http.StatusBadGateway, "muse_confirm_unexpected", "登录确认结果无效", false)
	}
	if sessionConflict(confirmData) {
		return regErr(http.StatusConflict, "muse_confirm_conflict", "登录会话与注册状态冲突", false)
	}
	token := strings.TrimSpace(strField(session, "frl_access_token"))
	if token == "" {
		return regErr(http.StatusBadGateway, "muse_login_no_frl", "登录响应缺少 frl_access_token", false)
	}
	reg.Existing = true
	reg.FrlAccessToken = token
	reg.FrlAccountID = strField(session, "frl_account_id")
	return nil
}

// Only a Muse GET landing on the home or access page can supply the
// login decision. Callback pages and incomplete shells still need /access.
func (r *Registrar) loginAccessPage(ctx context.Context, reg *RegistrationState, log func(string)) (accessDocument, error) {
	if reg.SavedLoginID == "" {
		resp, body, err := r.bootstrapLanding(ctx, reg, log)
		if err != nil {
			return accessDocument{}, err
		}
		if r.isAccessPage(resp.Request) {
			page := decodeAccessDocument(resp, body)
			if !page.missing {
				return page, nil
			}
		}
	}
	return r.fetchAccess(ctx, reg)
}

// FinishLogin resumes a verified OTP without submitting it a second time.
func (r *Registrar) FinishLogin(ctx context.Context, reg *RegistrationState, log func(string)) (*RegistrationResult, error) {
	if !reg.Existing || reg.FrlAccessToken == "" {
		return nil, regErr(http.StatusConflict, "muse_login_no_frl", "缺少已验证的登录会话", false)
	}
	reg.resetAccess()
	page, err := r.loginAccessPage(ctx, reg, log)
	// An empty page isn't a refusal. Only the normal workspace check can
	// confirm access in that case. Never reinterpret an explicit decision.
	useWorkspace := err == nil && page.missing && (page.receipt.Format == "html" || page.receipt.Format == "empty")
	if useWorkspace {
		reg.step("access_unavailable")
	} else if err == nil {
		err = page.apply(reg, true)
	}
	if err != nil || (!useWorkspace && reg.Outcome != accountdomain.MuseProduct) {
		var cause *RegistrationError
		if err != nil && (!errors.As(err, &cause) || cause.Code != "muse_access_failed") {
			return nil, err
		}
		return nil, regErr(http.StatusBadGateway, "muse_login_access_failed", "无法确认账号访问权限，保留原凭据", false).withCause(err)
	}
	reply, err := r.verifiedWorkspace(ctx, reg, "")
	if err != nil {
		reg.Outcome = accountdomain.MuseFail
		var problem *RegistrationError
		if errors.As(err, &problem) && strings.HasPrefix(problem.Code, "muse_workspace_") {
			return nil, err
		}
		return nil, regErr(http.StatusBadGateway, "muse_login_session_failed", "无法验证登录会话，保留原凭据", false).withCause(err)
	}
	if useWorkspace {
		reg.Outcome, reg.AccessResponse = accountdomain.MuseProduct, reply
		reg.step("session_ready")
	}
	finalCookies := museCookies(reg.Cookies)
	result := &RegistrationResult{
		Existing: true, Email: reg.Email, FrlAccountID: reg.FrlAccountID,
		VMID: reg.VMID, VMName: reg.VMName, VMEndpoint: reg.VMEndpoint,
		Cookies: finalCookies, IdentityKey: reg.IdentityKey, ExpiresAt: jarExpiry(finalCookies),
		HatchSess: cookieValue(finalCookies, cookieSession), FrlAccessToken: reg.FrlAccessToken,
		EgressNodeID: reg.EgressNodeID, MetaCookies: metaCookies(reg.Cookies),
	}
	return result, nil
}

// NewAccountState builds a lightweight state from a stored account's Muse
// cookie jar for account-level operations such as invite management.
func (r *Registrar) NewAccountState(credential accountdomain.Credential, cipher *security.Cipher, identityKey, lang, region string, egressNodeID uint64, sessionID string) (*RegistrationState, error) {
	if cipher == nil {
		return nil, fmt.Errorf("缺少凭据解密器")
	}
	encrypted := credential.EncryptedAccessToken
	if strings.TrimSpace(encrypted) == "" {
		encrypted = credential.EncryptedRefreshToken
	}
	plain, err := cipher.Decrypt(encrypted)
	if err != nil {
		return nil, fmt.Errorf("解密 Muse cookie jar: %w", err)
	}
	var jar []cookie
	if err := json.Unmarshal([]byte(plain), &jar); err != nil {
		return nil, fmt.Errorf("解析 Muse cookie jar: %w", err)
	}
	if sessionID == "" {
		sessionID = fmt.Sprintf("account-%d", credential.ID)
	}
	state := r.newState(sessionID, identityKey, lang, region, egressNodeID)
	if egressNodeID == 0 && credential.EgressNodeID != 0 {
		state.EgressNodeID = credential.EgressNodeID
	}
	state.Cookies = jar
	state.Existing = true
	state.Email = credential.Email
	state.RebindAccountID = credential.ID
	return state, nil
}

// InviteInfo never creates an invite. The account dialog and the registration
// status check both use this read-only endpoint.
func (r *Registrar) InviteInfo(ctx context.Context, reg *RegistrationState, _ func(string)) (map[string]any, error) {
	resp, data, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/api/hatch/invite", "get_json", nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, regErr(resp.StatusCode, "muse_invite_unavailable", "无法读取邀请状态", false).withResponse(resp, data)
	}
	info := r.jsonBody(data)
	if !validInviteStatus(info) {
		return nil, regErr(http.StatusBadGateway, "muse_invite_unavailable", "邀请状态响应无效", false).withResponse(resp, data)
	}
	return info, nil
}

func validInviteStatus(info map[string]any) bool {
	return validResponse(info) && strings.TrimSpace(strField(info, "invite_state")) != ""
}

type InviteRedeemResult struct {
	Tried      []InviteAttempt `json:"tried"`
	InviteCode string          `json:"inviteCode,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	OwnInvite  map[string]any  `json:"ownInvite,omitempty"`
}

// RedeemInvites tries invite codes in order and scratches the account's own
// invite code after a successful redemption.
func (r *Registrar) RedeemInvites(ctx context.Context, reg *RegistrationState, codes []string, log func(string)) (*InviteRedeemResult, error) {
	ok, used, reason, tried := r.redeemMany(ctx, reg, codes, log)
	out := &InviteRedeemResult{Tried: tried, InviteCode: used, Reason: reason}
	if ok {
		out.OwnInvite = r.scratchInvite(ctx, reg, log)
	}
	return out, nil
}
