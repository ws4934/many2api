package register

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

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

// StartLogin opens the Muse auth flow and sends an OTP to an existing email.
// It deliberately does not emit registration funnel telemetry.
func (r *Registrar) StartLogin(ctx context.Context, reg *RegistrationState, email string, log func(string)) (*RegisterStartResult, error) {
	reg.Email = strings.TrimSpace(email)
	if log == nil {
		log = func(string) {}
	}
	homeResp, _, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/", "html", nil, nil)
	if err != nil {
		return nil, err
	}
	if homeResp.StatusCode != http.StatusOK {
		return nil, regErr(homeResp.StatusCode, "muse_home_failed", fmt.Sprintf("muse.ai 首页返回 HTTP %d", homeResp.StatusCode), false)
	}
	reg.Cookies = seedRegistrationCookies(reg.Cookies)
	log("open_home OK")

	reg.WaterfallID = uuid.NewString()
	restartResp, restartBody, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/native/restart", "json", []byte("{}"), map[string]string{
		"X-Hatch-Waterfall-Id": reg.WaterfallID,
	})
	if err != nil {
		return nil, err
	}
	if restartResp.StatusCode != http.StatusCreated {
		return nil, regErr(restartResp.StatusCode, "muse_restart_failed", fmt.Sprintf("restart 返回 HTTP %d: %s", restartResp.StatusCode, truncate(string(restartBody), 160)), false)
	}
	restartData := r.jsonBody(restartBody)
	reg.CSRFToken = strField(restartData, "csrf_token")
	if !validResponse(restartData) || strings.TrimSpace(reg.CSRFToken) == "" {
		return nil, regErr(http.StatusBadGateway, "muse_restart_invalid", "restart 未返回 csrf_token", false)
	}
	savedCount := len(asList(restartData["saved_accounts"]))
	log(fmt.Sprintf("restart OK（saved_accounts=%d）", savedCount))

	startResult, err := r.sendOTP(ctx, reg, log)
	if err != nil {
		return nil, err
	}
	startResult.SavedAccountsCount = savedCount
	return startResult, nil
}

// ConfirmLogin verifies the OTP for an existing account and refreshes its
// session cookies. It never calls register-completion, accept-tos, invite
// redemption or VM wake — those belong to the registration flow.
func (r *Registrar) ConfirmLogin(ctx context.Context, reg *RegistrationState, code string, log func(string)) (*RegistrationResult, error) {
	if log == nil {
		log = func(string) {}
	}
	confirmBody, _ := json.Marshal(map[string]any{
		"otp_code": strings.TrimSpace(code), "remember_device": true,
		"supports_muse_link_transparency": true, "security_key_related_origins": true,
	})
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/native/confirm-otp", "json", confirmBody, r.authHeaders(reg))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		confirmData := r.jsonBody(data)
		codeName := strField(confirmData, "type")
		if codeName == "invalidCode" {
			return nil, regErr(resp.StatusCode, "otp_invalid", "验证码无效或已过期", false)
		}
		return nil, regErr(resp.StatusCode, "muse_confirm_otp_failed", fmt.Sprintf("confirm-otp 返回 HTTP %d: %s", resp.StatusCode, truncate(string(data), 160)), false)
	}
	confirmData := r.jsonBody(data)
	if !validResponse(confirmData) {
		return nil, regErr(http.StatusBadGateway, "muse_confirm_unexpected", "验证码确认响应无效", false)
	}
	session := asMap(confirmData["auth_meta_session"])
	if confirmData["registration_state"] == "completion_required" && confirmData["auth_meta_session"] == nil {
		return nil, regErr(http.StatusConflict, "muse_account_not_found", "该邮箱尚未注册 Muse 账号，请使用注册功能", true)
	}
	if !validResponse(session) || confirmData["registration_state"] == "completion_required" {
		return nil, regErr(http.StatusBadGateway, "muse_confirm_unexpected", "登录确认结果无效", false)
	}
	reg.Existing = true
	reg.FrlAccessToken = strings.TrimSpace(strField(session, "frl_access_token"))
	reg.FrlAccountID = strField(session, "frl_account_id")
	if reg.FrlAccessToken == "" {
		return nil, regErr(http.StatusBadGateway, "muse_login_no_frl", "登录响应缺少 frl_access_token", false)
	}
	log(fmt.Sprintf("confirm-otp OK（登录已有账号 frl_account_id=%s）", reg.FrlAccountID))
	if err := r.bootstrapSession(ctx, reg, log); err != nil {
		return nil, err
	}
	// A refreshed cookie is not enough: confirm product access and the
	// assigned workspace, without accepting terms or waking a VM on login.
	if err := r.checkRegistrationAccess(ctx, reg, true); err != nil || reg.Outcome != accountdomain.MuseProduct {
		return nil, regErr(http.StatusBadGateway, "muse_login_access_failed", "无法确认账号访问权限，保留原凭据", false)
	}
	if err := r.verifiedWorkspace(ctx, reg, ""); err != nil {
		return nil, regErr(http.StatusBadGateway, "muse_login_session_failed", "无法验证登录会话，保留原凭据", false)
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
		return nil, regErr(resp.StatusCode, "muse_invite_unavailable", "无法读取邀请状态", false)
	}
	info := r.jsonBody(data)
	if !validInviteStatus(info) {
		return nil, regErr(http.StatusBadGateway, "muse_invite_unavailable", "邀请状态响应无效", false)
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
