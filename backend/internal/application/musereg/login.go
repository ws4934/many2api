package musereg

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	settingsdomain "github.com/chenyme/grok2api/backend/internal/domain/settings"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

// StartLogin accepts either one domain address or an existing local account.
// It never runs registration-completion, accept-tos or invite redemption.
func (s *Service) StartLogin(ctx context.Context, adminID uint64, input LoginInput) (SessionView, error) {
	if adminID == 0 {
		return SessionView{}, ErrSessionForbidden
	}
	if input.Email != "" {
		return s.startDomainLogin(ctx, adminID, input)
	}
	ctx, cancel := context.WithTimeout(ctx, registrationStartBudget)
	defer cancel()
	cfg, registrar := s.snapshot()
	if err := s.reserveStart(ctx); err != nil {
		return SessionView{}, err
	}
	defer s.releaseStart()
	if input.AccountID == 0 {
		return SessionView{}, InputError("缺少要登录的账号 ID")
	}
	credential, state, err := s.accounts.GetCredentialState(ctx, input.AccountID)
	if err != nil {
		return SessionView{}, err
	}
	if credential.Provider != accountdomain.ProviderMuse {
		return SessionView{}, InputError("只能对 Muse 账号执行重新登录")
	}
	email := strings.TrimSpace(state["bound_email"])
	if email == "" {
		email = strings.TrimSpace(credential.Email)
	}
	if email == "" {
		return SessionView{}, InputError("账号缺少邮箱地址，无法重新登录")
	}
	mode := settingsdomain.NormalizeMuseEmailProvider(input.EmailProvider)
	if input.SavedAccount {
		mode = "manual"
	}
	lang := strings.TrimSpace(input.Lang)
	if lang == "" {
		lang = cfg.DefaultLang
	}
	region := strings.TrimSpace(input.Region)
	if region == "" {
		region = cfg.DefaultRegion
	}
	sessionID := uuid.NewString()
	egressNodeID := input.EgressNodeID
	if egressNodeID == 0 {
		egressNodeID = credential.EgressNodeID
	}
	var reg *museregister.RegistrationState
	if input.SavedAccount {
		reg, err = registrar.NewSavedLoginState(credential, s.cipher, state["browser"], lang, region, egressNodeID, sessionID, state["frl_account_id"])
		if err != nil {
			return SessionView{}, InputError("读取已保存账号失败，请改用邮箱登录")
		}
	} else {
		reg = registrar.NewLoginState(credential.ID, state["browser"], lang, region, egressNodeID, sessionID)
	}
	if input.AsyncStart {
		if mode != "" && mode != "manual" && mode != "auto" && mode != "omnimail" && mode != "icloud" {
			return SessionView{}, InputError("不支持的登录验证码渠道")
		}
		reg.Email, reg.Mailbox = email, strings.TrimSpace(input.Mailbox)
		snapshot := snapshotCredential(credential)
		payload := &sessionPayload{ExpectedCredential: &snapshot, Kind: "login", AccountID: input.AccountID, Reg: reg, Status: "starting", CreatedAt: s.now()}
		return s.queueStartup(ctx, adminID, payload, startPlan{cfg: cfg, registrar: registrar, mode: mode, login: true, taskType: "login"})
	}
	emailProv, err := s.loginProvider(ctx, cfg, mode, email)
	if err != nil {
		return SessionView{}, err
	}
	providerName := emailProv.Name()
	mailbox := strings.TrimSpace(input.Mailbox)
	if mailbox == "" {
		if providerName == "icloud" || strings.HasSuffix(strings.ToLower(email), "@icloud.com") && providerName != "manual" {
			mailbox = cfg.ICloudForward
		} else {
			mailbox = email
		}
	}
	auto := emailProv.SupportsAutoOTP()
	var baseline map[string]struct{}
	var since time.Time
	if auto {
		since = time.Now().Add(-5 * time.Second)
		baseline, err = emailProv.Baseline(ctx, email, mailbox)
		if err != nil {
			_ = emailProv.Close()
			return SessionView{}, err
		}
	}
	reg.Email = email
	reg.Mailbox = mailbox
	reg.EmailProvider = providerName
	if _, err := registrar.StartLogin(ctx, reg, email, discardProviderLog); err != nil {
		_ = emailProv.Close()
		var upstream *museregister.RegistrationError
		if errors.As(err, &upstream) && upstream.Code == "saved_account_unavailable" {
			return SessionView{}, InputError("未能唯一匹配已保存账号，请改用邮箱登录")
		}
		failure := classifyStartFailure(err, reg.OTPSendAttempted)
		s.logger.Warn("muse_login_start_failed", "task_id", sessionID, "error_code", failure.code, "reason", failure.Error(), "phases", failure.phases)
		return SessionView{}, failure
	}
	status := "awaiting_otp"
	if auto {
		status = "auto_waiting"
	}
	expectedCredential := snapshotCredential(credential)
	payload := &sessionPayload{ExpectedCredential: &expectedCredential,
		Baseline: baseline, Since: since,
		Kind: "login", AccountID: input.AccountID, Reg: reg, Status: status, EmailProvider: providerName,
		CreatedAt: s.now(), UpdatedAt: s.now(),
	}
	now := s.now()
	session := accountdomain.AuthSession{
		ID: sessionID, Provider: accountdomain.ProviderMuse, AdminID: adminID, Kind: sessionKind, TaskType: "login",
		Interval: 2 * time.Second, NextPollAt: now.Add(2 * time.Second), ExpiresAt: now.Add(cfg.SessionTTL).Truncate(time.Microsecond),
	}
	payload.Deadline = now.Add(min(cfg.OTPTimeout, cfg.SessionTTL))
	if err := s.createSession(ctx, session, payload); err != nil {
		_ = emailProv.Close()
		return SessionView{}, ErrNewSessionStorage
	}
	s.mu.Lock()
	s.active[sessionID] = struct{}{}
	s.mu.Unlock()
	if auto {
		s.mu.Lock()
		s.providers[sessionID] = emailProv
		s.mu.Unlock()
		s.startAutoWorker(sessionID, adminID, emailProv)
	} else {
		_ = emailProv.Close()
	}
	return s.view(session, payload), nil
}

// If the account has a stable identity, require at least one independent match.
// A missing VM is acceptable when the FRL ID matches, never when either differs.
func sameLoginIdentity(vm, frl string, result *museregister.RegistrationResult) bool {
	matched := false
	for _, pair := range [][2]string{{vm, result.VMID}, {frl, result.FrlAccountID}} {
		if pair[0] != "" && pair[1] != "" {
			if pair[0] != pair[1] {
				return false
			}
			matched = true
		}
	}
	return matched || (vm == "" && frl == "")
}

func (s *Service) confirmLogin(ctx context.Context, session accountdomain.AuthSession, payload *sessionPayload, registrar *museregister.Registrar, input loginInput) (SessionView, error) {

	expected, state, stateErr := s.accounts.GetCredentialState(ctx, payload.AccountID)
	currentEmail := strings.TrimSpace(state["bound_email"])
	if currentEmail == "" {
		currentEmail = strings.TrimSpace(expected.Email)
	}
	if stateErr == nil && (expected.Provider != accountdomain.ProviderMuse || state == nil || !strings.EqualFold(currentEmail, payload.Reg.Email)) {
		stateErr = repository.ErrConflict
	}
	if stateErr != nil || (payload.ExpectedCredential != nil && *payload.ExpectedCredential != snapshotCredential(expected)) {
		payload.Status = "failed"
		payload.ErrorCode = "account_state_failed"
		return s.finishSession(ctx, session, payload)
	}
	loginResult, loginErr := input.finish(ctx, registrar, payload.Reg)
	if loginErr != nil {
		if len(payload.Reg.MetaAccounts) > 0 {
			return s.awaitAccountSelection(ctx, session, payload, loginErr)
		}
		payload.failProvider(loginErr, "muse_login_failed")
		if (payload.LoginApproved || input.metaID != "") && payload.ErrorCode == "muse_login_access_failed" &&
			(payload.Reg.Outcome == accountdomain.MuseWaitlist || payload.Reg.Outcome == accountdomain.MuseCheckpoint) {
			payload.Status = "done"
			payload.RegistrationResult = recordResult(payload.Reg, false)
		}
		return s.finishSession(ctx, session, payload)
	}
	if !sameLoginIdentity(expected.UserID, state["frl_account_id"], loginResult) {
		payload.Status, payload.ErrorCode = "failed", "identity_mismatch"
		return s.finishSession(ctx, session, payload)
	}
	encoded, err := json.Marshal(loginResult.Cookies)
	if err != nil || strings.TrimSpace(loginResult.HatchSess) == "" {
		payload.Status = "failed"
		payload.ErrorCode = "account_save_failed"
		return s.finishSession(ctx, session, payload)
	}
	if state == nil {
		state = map[string]string{}
	}
	rememberLoginRoute(state, payload.Reg)
	state["browser"] = loginResult.IdentityKey
	state["bound_email"] = loginResult.Email
	if loginResult.FrlAccessToken != "" {
		// Never pair a fresh login with an older Meta session.
		delete(state, "meta_cookies")
		state["frl_access_token"] = loginResult.FrlAccessToken
		if loginResult.FrlAccountID != "" {
			state["frl_account_id"] = loginResult.FrlAccountID
		}
	}
	if metaJSON := loginResult.MetaCookiesJSON(); metaJSON != "" && metaJSON != "[]" {
		state["meta_cookies"] = metaJSON
	}
	var review *accountdomain.MuseLoginReview
	if payload.LoginApproved {
		review = &accountdomain.MuseLoginReview{TaskID: payload.RecordID, AdminID: session.AdminID, VMID: loginResult.VMID}
	}
	if err := s.accounts.UpdateLoggedInCredential(ctx, expected, string(encoded), string(encoded), loginResult.ExpiresAt, state, review); err != nil {
		payload.Status = "failed"
		payload.ErrorCode = "account_save_failed"
		return s.finishSession(ctx, session, payload)
	}
	if review != nil {
		payload.Reservation, payload.RegistrationResult = "", "success"
	}
	vmid := strings.TrimSpace(loginResult.VMID)
	if vmid == "" {
		vmid = expected.UserID
	}
	payload.Result = &ResultView{
		Existing: true, Email: loginResult.Email, FrlAccountID: loginResult.FrlAccountID, VMID: vmid,
		AccountID: expected.ID, AccountCreated: false,
	}
	payload.Status = "done"
	return s.finishSession(ctx, session, payload)

}
