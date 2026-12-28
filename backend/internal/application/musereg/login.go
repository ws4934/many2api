package musereg

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	settingsdomain "github.com/chenyme/grok2api/backend/internal/domain/settings"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

// Account reauthentication never calls registration-only operations.
func (s *Service) startAccountLogin(ctx context.Context, adminID uint64, input LoginInput, sessionID string) (SessionView, error) {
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
	typed, stored := strings.TrimSpace(input.Email), storedAddress(credential, state)
	if typed != "" {
		if err := validateEmailAddress(typed); err != nil {
			return SessionView{}, InputError(err.Error())
		}
		if stored != "" && !strings.EqualFold(stored, typed) {
			return SessionView{}, InputError("账号已有登录邮箱，不能改用其他邮箱登录")
		}
	}
	email := cmp.Or(stored, typed, accountAddress(credential, state))
	if email == "" {
		return SessionView{}, &StartFailure{code: "login_no_email"}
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
	if input.ProxyProfileID != 0 {
		if input.EgressNodeID != 0 {
			return SessionView{}, InputError("不能同时指定任务代理和出口节点")
		}
		route, err := s.taskProxy(ctx, input.ProxyProfileID)
		if err != nil {
			return SessionView{}, err
		}
		reg.TaskProxy = &route
	}
	if err := s.applyLoginRoute(ctx, reg, state); err != nil {
		return SessionView{}, err
	}
	reg.RetryProxySID = input.RetryProxySID
	if input.RetryProxySID && reg.TaskProxy != nil && reg.TaskProxy.Sticky {
		// Explicit opt-in for login; waitlist/geo decisions rotate SID on the
		// same proxy, while transport/HTTP/verification errors do not.
		reg.TaskProxy.AllowSIDRotation = true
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
	if reg.HasProxy() {
		if err := registrar.PreflightHome(ctx, reg, nil, nil); err != nil {
			return SessionView{}, classifyStartFailure(err, false)
		}
	}
	emailProv, err := s.loginProvider(ctx, cfg, mode, email, registrar, reg)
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
	expectedCredential := snapshotCredential(credential)
	payload := &sessionPayload{ExpectedCredential: &expectedCredential,
		Baseline: baseline, Since: since,
		Kind: "login", AccountID: input.AccountID, Reg: reg, EmailProvider: providerName,
		CreatedAt: s.now(), UpdatedAt: s.now(),
	}
	payload.waitForOTP(auto)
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
	s.activateSession(session, payload, emailProv)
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

func (s *Service) refreshAccount(ctx context.Context, session accountdomain.AuthSession, payload *sessionPayload, expected accountdomain.Credential, loginResult *museregister.RegistrationResult, state map[string]string, jar string) (SessionView, error) {
	var review *accountdomain.MuseLoginReview
	if payload.LoginApproved {
		review = &accountdomain.MuseLoginReview{
			TaskID: payload.RecordID, AdminID: session.AdminID, VMID: loginResult.VMID,
			UpstreamStatus: payload.Reg.AccessResponse.HTTPStatus(), EncryptedUpstream: s.sealUpstream(payload.Reg.AccessResponse),
		}
	} else {
		// Standalone re-login has no registration record. Store a receipt with
		// the credential so recovery never repeats OTP confirmation.
		state[loginReceipt] = session.ID
	}
	if err := s.accounts.UpdateLoggedInCredential(ctx, expected, jar, jar, loginResult.ExpiresAt, state, review); err != nil {
		return s.failSession(ctx, session, payload, "account_save_failed")
	}
	payload.Reservation, payload.RegistrationResult = "", "success"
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
