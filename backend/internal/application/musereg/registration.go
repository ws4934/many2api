package musereg

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

// Start creates a registration session, resolves the email address and sends the OTP.
func (s *Service) Start(ctx context.Context, adminID uint64, input StartInput) (SessionView, error) {
	if adminID == 0 {
		return SessionView{}, ErrSessionForbidden
	}
	proxy, backups, err := s.registrationRoutes(ctx, input.ProxyProfileID, input.AutoRotateProxy, input.BackupProxyIDs)
	if err != nil {
		return SessionView{}, err
	}
	return s.startRegistration(ctx, adminID, input, proxy, backups, "")
}

func (s *Service) startRegistration(ctx context.Context, adminID uint64, input StartInput, proxy museregister.TaskProxy, backups []museregister.TaskProxy, sessionID string) (SessionView, error) {
	ctx, cancel := context.WithTimeout(ctx, registrationStartBudget)
	defer cancel()
	cfg, registrar := s.snapshot()
	if input.ReviewLogin {
		if sessionID != "" || (!input.domainLogin && input.EmailPoolID == 0) || input.AutoRebind != nil || input.AutoRotateProxy {
			return SessionView{}, InputError("登录复查仅支持指定待核对邮箱，不支持自动换绑或切换代理")
		}
		input.InviteMode, input.InviteCodes = "none", nil
	}
	inviteCodes, err := cfg.resolveInviteCodes(input.InviteMode, input.InviteCodes)
	if err != nil {
		return SessionView{}, err
	}
	kind := cmp.Or(input.EmailProvider, emailpool.KindGmail)
	input.Email = strings.ToLower(strings.TrimSpace(input.Email))
	if input.domainLogin {
		if !input.ReviewLogin {
			return SessionView{}, InputError("域名邮箱仅支持登录")
		}
	} else if kind == "manual" {
		if sessionID != "" || input.EmailPoolID != 0 || input.ReviewLogin {
			return SessionView{}, InputError("手动收码仅支持单个 Gmail 地址")
		}
		if err := validateGmailAddress(input.Email); err != nil {
			return SessionView{}, InputError(err.Error())
		}
	} else if kind != emailpool.KindGmail || input.Email != "" {
		return SessionView{}, InputError("请选择 Gmail 邮箱池或手动收码")
	}
	if input.LoginAccountID != 0 && !input.ReviewLogin {
		return SessionView{}, InputError("请确认登录已有账号")
	}
	// Guard against too many concurrent registration sessions on this instance.
	if err := s.reserveStart(ctx); err != nil {
		return SessionView{}, err
	}
	defer s.releaseStart()

	if input.AutoRebind != nil {
		follow := *input.AutoRebind
		follow.EmailProvider = cmp.Or(follow.EmailProvider, cfg.EmailProvider)
		if follow.AccountID != 0 || follow.EgressNodeID != 0 || follow.ProxyProfileID != nil {
			return SessionView{}, InputError("自动换绑使用本次注册的账号和代理")
		}
		if err := validateRebind(follow, cfg); err != nil {
			return SessionView{}, err
		}
		input.AutoRebind = &follow
	}
	if s.pool == nil {
		return SessionView{}, InputError("邮箱池未初始化")
	}
	taskType := ""
	if sessionID == "" {
		sessionID = uuid.NewString()
		taskType = "register"
	}
	usedFor := "register:" + sessionID
	var entry emailpool.Entry
	initialState := emailpool.Available
	if input.domainLogin {
		taskType, initialState = "login", emailpool.Review
		entry, err = s.pool.ClaimDomainLogin(ctx, input.Email, usedFor)
		if errors.Is(err, repository.ErrConflict) || errors.Is(err, repository.ErrNotFound) {
			return SessionView{}, InputError("邮箱正在使用、已停用或与已有账号不匹配")
		}
	} else if kind == "manual" || input.LoginAccountID != 0 {
		initialState = emailpool.Review
		entry, err = s.pool.ClaimSingleGmail(ctx, input.Email, input.EmailPoolID, input.LoginAccountID, usedFor)
	} else if input.ReviewLogin {
		initialState = emailpool.Review
		entry, err = s.pool.ClaimReviewLogin(ctx, input.EmailPoolID, usedFor)
	} else {
		entry, err = s.pool.ClaimRegistrationEmail(ctx, kind, input.EmailPoolID, usedFor)
	}
	if errors.Is(err, repository.ErrNotFound) {
		if input.EmailPoolID != 0 {
			return SessionView{}, InputError("所选邮箱已不可用，请重新选择")
		}
		return SessionView{}, InputError("没有可用的 Gmail 邮箱，请先导入或释放邮箱")
	}
	if err != nil {
		return SessionView{}, err
	}
	var reg *museregister.RegistrationState
	if taskType != "" {
		if err := s.openRecords(ctx, adminID, proxy, []*batchItem{{SessionID: sessionID, Email: entry.Email}}, false, s.now().Add(cfg.SessionTTL+preflightTTLBuffer)); err != nil {
			_ = s.settle(usedFor, initialState, 0, entry.LastError)
			return SessionView{}, err
		}
	}
	if input.ReviewLogin {
		s.progress(adminID, sessionID)("login_approved")
	}
	s.progress(adminID, sessionID)("claimed")
	started, attempted := false, false
	failure, reason := emailpool.Available, ""
	var upstream *museregister.UpstreamResponse
	var event accountdomain.MuseRecordEvent
	defer func() {
		if started {
			return
		}
		code := cmp.Or(reason, "start_failed")
		if reg != nil && reg.OTPSendAttempted {
			failure, reason = emailpool.Review, "delivery_uncertain"
		}
		if initialState == emailpool.Review {
			failure = emailpool.Review
		}
		_ = s.settle(usedFor, failure, 0, reason)
		step, result := "start_failed", "failed"
		if errors.Is(ctx.Err(), context.Canceled) {
			step, result = "cancelled", "cancelled"
			code, upstream = "", nil
			event.Phases = nil
		}
		s.trace(adminID, sessionID, step, accountdomain.MuseRecordUpdate{Event: event, Result: result, LoginOnly: input.ReviewLogin, Finish: true, ErrorCode: code, UpstreamStatus: upstream.HTTPStatus(), EncryptedUpstream: s.sealUpstream(upstream), Attempted: attempted, GroupID: proxy.GroupID, GroupName: proxy.GroupName})
	}()
	var expected *credentialSnapshot
	if entry.AccountID != 0 {
		account, state, err := s.accounts.GetCredentialState(ctx, entry.AccountID)
		if err != nil || account.Provider != accountdomain.ProviderMuse || !strings.EqualFold(account.Email, entry.Email) ||
			!strings.EqualFold(cmp.Or(state["bound_email"], account.Email), entry.Email) {
			reason = "account_state_failed"
			return SessionView{}, InputError(errorMessages[reason])
		}
		snapshot := snapshotCredential(account)
		expected = &snapshot
		input.IdentityKey = state["browser"]
	}
	lang := strings.TrimSpace(input.Lang)
	if lang == "" {
		lang = cfg.DefaultLang
	}
	region := strings.TrimSpace(input.Region)
	if region == "" {
		region = cfg.DefaultRegion
	}
	reg = registrar.NewRegistration(sessionID, input.IdentityKey, lang, region, proxy)
	reg.Email, reg.Mailbox = entry.Email, entry.Email
	payload := &sessionPayload{
		RecordID: sessionID, Reservation: usedFor, PoolID: entry.ID, FollowUp: input.AutoRebind,
		AccountID: entry.AccountID, ExpectedCredential: expected, LoginApproved: input.ReviewLogin,
		Kind: "register", Reg: reg, Status: "starting",
		Profile:     museregister.RegistrationProfile{FirstName: strings.TrimSpace(input.FirstName), LastName: strings.TrimSpace(input.LastName), DateOfBirth: strings.TrimSpace(input.DateOfBirth)},
		InviteCodes: inviteCodes, CreatedAt: s.now(),
	}
	if input.domainLogin {
		payload.Kind = "login"
	}
	var emailProv emailprovider.Provider
	prepared := emailprovider.Prepared{Email: entry.Email, Mailbox: entry.Email}
	if !input.domainLogin {
		if entry.Provider == "manual" {
			kind = "manual"
		}
		var credential string
		if kind != "manual" {
			credential, err = s.mailboxCredential(entry, cfg)
		}
		if err != nil {
			if msg, ok := err.(InputError); ok {
				failure, reason = emailpool.Cooldown, "oauth_config"
				return SessionView{}, msg
			}
			failure, reason = emailpool.Invalid, "invalid_credentials"
			return SessionView{}, InputError("邮箱凭据不可用，请重新导入")
		}
		email := entry.Email
		emailProv, err = emailprovider.New(s.providerConfig(cfg, kind, credential))
		if err != nil {
			failure, reason = emailpool.Invalid, "invalid_credentials"
			return SessionView{}, InputError("邮箱凭据无效，请在邮箱池中重新配置")
		}
		prepared, err = emailProv.Prepare(ctx, email, "", usedFor)
		if err != nil {
			_ = emailProv.Close()
			reason = "muse_mailbox_prepare_failed"
			return SessionView{}, &StartFailure{code: reason}
		}
	}
	if input.AsyncStart && taskType != "" {
		if err := s.pool.ProtectReservation(ctx, usedFor, s.now().Add(cfg.SessionTTL+preflightTTLBuffer)); err != nil {
			if emailProv != nil {
				_ = emailProv.Close()
			}
			reason = "muse_reservation_failed"
			return SessionView{}, &StartFailure{code: reason}
		}
		view, err := s.queueStartup(ctx, adminID, payload, startPlan{
			cfg: cfg, registrar: registrar, backups: backups, inbox: emailProv, mode: kind,
			login: input.ReviewLogin || entry.AccountID != 0, taskType: taskType, releaseBeforeSend: initialState == emailpool.Available,
		})
		started = err == nil
		if err != nil {
			reason = "muse_new_session_storage"
		}
		return view, err
	}
	progress := s.batchProgress(adminID, sessionID)
	reg.Progress = progress.step
	reg.Email, reg.Mailbox = prepared.Email, prepared.Mailbox
	if err := s.pool.ProtectReservation(ctx, usedFor, s.now().Add(cfg.SessionTTL+preflightTTLBuffer)); err != nil {
		if emailProv != nil {
			_ = emailProv.Close()
		}
		reason = "muse_reservation_failed"
		return SessionView{}, &StartFailure{code: reason}
	}
	switched := func(from, to museregister.TaskProxy, cause error) {
		progress.flush()
		proxy = to
		failure := classifyStartFailure(cause, false)
		s.trace(adminID, sessionID, "proxy_rotated", accountdomain.MuseRecordUpdate{
			GroupID: to.GroupID, GroupName: to.GroupName, Attempted: true,
			Event: accountdomain.MuseRecordEvent{FromProxy: from.GroupName, ToProxy: to.GroupName, Reason: failure.code, Phases: failure.phases},
		})
	}
	// Probe the actual route before reading mail. The provider consumes this
	// home navigation once rather than sending a second probe or home GET.
	if proxy.EncryptedProxyURL != "" {
		attempted = true
		progress.step("proxy_check")
		if err := registrar.PreflightHome(ctx, reg, backups, switched); err != nil {
			progress.flush()
			if emailProv != nil {
				_ = emailProv.Close()
			}
			cause := classifyStartFailure(err, false)
			event.Phases = cause.phases
			reason, upstream = cause.code, cause.upstream
			return SessionView{}, cause
		}
	}
	if input.domainLogin {
		// Existing address only: Prepare on OmniMail would create/claim a mailbox.
		emailProv, err = s.loginProvider(ctx, cfg, kind, entry.Email)
		if err != nil {
			progress.flush()
			return SessionView{}, err
		}
	}
	since := time.Now().Add(-5 * time.Second)
	baseline, err := emailProv.Baseline(ctx, prepared.Email, prepared.Mailbox)
	if err != nil && input.domainLogin && kind == "auto" && ctx.Err() == nil {
		_ = emailProv.Close()
		emailProv, baseline, err = &emailprovider.ManualProvider{}, nil, nil
	}
	if err != nil {
		progress.flush()
		_ = emailProv.Close()
		if input.domainLogin {
			return SessionView{}, InputError("无法读取域名邮箱，请改用手动收码")
		}
		if errors.Is(err, emailprovider.ErrAuthorization) {
			failure, reason = emailpool.Invalid, "authorization_failed"
		} else if ctx.Err() == nil {
			failure, reason = emailpool.Cooldown, "mailbox_unavailable"
		}
		return SessionView{}, InputError("无法读取 Gmail 收件箱，请检查授权是否有效")
	}
	if emailProv.SupportsAutoOTP() {
		progress.step("inbox_ready")
	}
	reg.EmailProvider, payload.EmailProvider = emailProv.Name(), emailProv.Name()
	payload.Baseline, payload.Since = baseline, since
	if !attempted {
		attempted = true
		progress.step("connecting")
	}
	if input.ReviewLogin || entry.AccountID != 0 {
		_, err = registrar.StartLogin(ctx, reg, prepared.Email, discardProviderLog)
	} else {
		_, err = registrar.StartWithFallback(ctx, reg, prepared.Email, discardProviderLog, backups, switched)
	}
	progress.flush()
	if err != nil {
		_ = emailProv.Close()
		cause := classifyStartFailure(err, reg.OTPSendAttempted)
		event.Phases = cause.phases
		reason, upstream = cause.code, cause.upstream
		return SessionView{}, cause
	}
	payload.Status = "auto_waiting"
	if !emailProv.SupportsAutoOTP() {
		payload.Status = "awaiting_otp"
	}
	if !payload.LoginApproved && (entry.AccountID != 0 || payload.existingAddress()) {
		if taskType != "register" {
			_ = emailProv.Close()
			reason = "already_registered"
			return SessionView{}, InputError(errorMessages[reason])
		}
		payload.awaitLogin()
	}
	now := s.now()
	session := accountdomain.AuthSession{TaskType: taskType,
		ID: sessionID, Provider: accountdomain.ProviderMuse, AdminID: adminID, Kind: sessionKind,
		Interval: 2 * time.Second, NextPollAt: now.Add(2 * time.Second), ExpiresAt: now.Add(cfg.SessionTTL).Truncate(time.Microsecond),
	}
	payload.Deadline = now.Add(min(cfg.OTPTimeout, cfg.SessionTTL))
	if err := s.createSession(ctx, session, payload); err != nil {
		reason = "muse_new_session_storage"
		_ = emailProv.Close()
		return SessionView{}, err
	}
	started = true
	s.mu.Lock()
	s.active[sessionID] = struct{}{}
	if payload.Status == "auto_waiting" {
		s.providers[sessionID] = emailProv
	}
	s.mu.Unlock()
	step := "waiting"
	if payload.Status == "awaiting_login" {
		step = payload.Status
	}
	s.trace(adminID, sessionID, step, accountdomain.MuseRecordUpdate{ExpiresAt: session.ExpiresAt})
	if payload.Status == "auto_waiting" {
		s.startAutoWorker(sessionID, adminID, emailProv)
	} else {
		_ = emailProv.Close()
	}
	return s.view(session, payload), nil
}

func (s *Service) confirmRegistration(ctx context.Context, session accountdomain.AuthSession, payload *sessionPayload, registrar *museregister.Registrar, input loginInput) (SessionView, error) {
	progress := s.batchProgress(session.AdminID, payload.RecordID)
	payload.Reg.Progress = progress.step
	payload.Reg.ProxySIDRotated = func(proxy museregister.TaskProxy, reason string) {
		progress.flush()
		s.trace(session.AdminID, payload.RecordID, "proxy_sid_rotated", accountdomain.MuseRecordUpdate{
			GroupID: proxy.GroupID, GroupName: proxy.GroupName, Attempted: true,
			Event: accountdomain.MuseRecordEvent{Reason: reason},
		})
	}
	var result *museregister.RegistrationResult
	var err error
	switch {
	case payload.LoginApproved && payload.Reg.Existing && input.metaID == "":
		result, err = registrar.FinishLogin(ctx, payload.Reg, discardProviderLog)
	case payload.LoginApproved:
		result, err = input.finish(ctx, registrar, payload.Reg)
	default:
		result, err = registrar.ConfirmAndComplete(ctx, payload.Reg, input.code, payload.Profile, payload.InviteCodes, discardProviderLog)
	}
	progress.flush()
	if err != nil {
		if len(payload.Reg.MetaAccounts) > 0 && (session.TaskType == "register" || session.TaskType == "login") {
			return s.awaitAccountSelection(ctx, session, payload, err)
		}
		if !payload.LoginApproved && payload.Reg.Existing && session.TaskType == "register" {
			payload.awaitLogin()
			if err := s.saveSession(ctx, session, payload); err != nil {
				return SessionView{}, err
			}
			s.progress(session.AdminID, session.ID)(payload.Status)
			return s.view(session, payload), nil
		}
		if payload.LoginApproved {
			payload.failProvider(err, "muse_login_failed")
			switch payload.ErrorCode {
			case "muse_login_access_failed":
				payload.ErrorCode = "muse_access_failed"
			case "muse_login_session_failed":
				payload.ErrorCode = "muse_session_failed"
			}
		} else {
			payload.failProvider(err, "muse_registration_failed")
		}
		if (payload.ErrorCode == "geo_blocked" || payload.ErrorCode == "muse_access_failed") && (payload.Reg.Outcome == accountdomain.MuseWaitlist || payload.Reg.Outcome == accountdomain.MuseCheckpoint) {
			// A specific access decision is more useful than the shared geo error.
			payload.Status = "done"
		} else if payload.ErrorCode == "geo_blocked" || payload.ErrorCode == "already_registered" {
			payload.Status = "blocked"
		}
		return s.finishSession(ctx, session, payload)
	}
	if result.Existing != payload.LoginApproved {
		payload.Status, payload.ErrorCode = "blocked", "already_registered"
		return s.finishSession(ctx, session, payload)
	}
	switch payload.Reg.Outcome {
	case accountdomain.MuseProduct:
		// Only a verified product account may enter the credential store.
	case accountdomain.MuseWaitlist, accountdomain.MuseCheckpoint:
		payload.Status = "done"
		return s.finishSession(ctx, session, payload)
	default:
		payload.Status, payload.ErrorCode = "failed", "muse_access_failed"
		return s.finishSession(ctx, session, payload)
	}
	// Persist the account using the same cookie-jar/credential path as import.
	encoded, err := json.Marshal(result.Cookies)
	if err != nil {
		payload.Status = "failed"
		payload.ErrorCode = "account_save_failed"
		return s.finishSession(ctx, session, payload)
	}
	hatchSess := strings.TrimSpace(result.HatchSess)
	if hatchSess == "" {
		payload.Status = "failed"
		payload.ErrorCode = "account_save_failed"
		return s.finishSession(ctx, session, payload)
	}
	state := map[string]string{"browser": result.IdentityKey, "bound_email": result.Email}
	rememberLoginRoute(state, payload.Reg)
	if result.FrlAccessToken != "" {
		state["frl_access_token"] = result.FrlAccessToken
		state["frl_account_id"] = result.FrlAccountID
	}
	if metaJSON := result.MetaCookiesJSON(); metaJSON != "" && metaJSON != "[]" {
		state["meta_cookies"] = metaJSON
	}
	seed := provider.CredentialSeed{
		Provider: accountdomain.ProviderMuse, AuthType: accountdomain.AuthTypeOAuth,
		Name: accountdomain.MuseEmailName(result.Email), Email: result.Email, UserID: result.VMID,
		SourceKey:   "muse:" + security.HashToken(hatchSess)[:24],
		AccessToken: string(encoded), RefreshToken: string(encoded),
		ExpiresAt: result.ExpiresAt, State: state,
	}
	commit := accountdomain.MuseRegistrationCommit{
		AdminID: session.AdminID, TaskID: payload.RecordID, LoginOnly: payload.LoginApproved, At: s.now(), Result: recordResult(payload.Reg, true),
	}
	if proxy := payload.Reg.TaskProxy; proxy != nil {
		commit.GroupID, commit.GroupName = proxy.GroupID, proxy.GroupName
	}
	id, err := s.accounts.CommitMuseRegistration(ctx, seed, payload.Reservation, commit)
	if err != nil {
		payload.Status, payload.ErrorCode = "failed", "account_save_failed"
		if errors.Is(err, repository.ErrConflict) {
			payload.Status, payload.ErrorCode = "blocked", "pool_conflict"
		}
		return s.finishSession(ctx, session, payload)
	}
	if payload.RecordID == "" {
		s.recordRegistration(session.ID, payload.Reg, true)
	}
	payload.RegistrationResult = commit.Result
	payload.Reservation = ""
	payload.AccountID = id
	payload.Result = &ResultView{
		Existing: result.Existing, Email: result.Email, FrlAccountID: result.FrlAccountID, VMID: result.VMID,
		InviteCode: result.InviteCode, OwnInviteCode: result.OwnInviteCode, OwnInviteMaxUses: result.OwnInviteMaxUses,
		OwnInviteUseCount: result.OwnInviteUseCount, OwnInviteRemaining: result.OwnInviteRemaining,
		AccountID: id, AccountCreated: true,
	}
	if !result.Existing && payload.FollowUp != nil {
		payload.AccessVerified = true
		payload.FollowUp.AccountID = id
		payload.NextSessionID = uuid.NewString()
		payload.Registered = payload.Result
		payload.Status = "rebind_pending"
		// Hand off only a value snapshot of the final route, never the backup list.
		follow := &museregister.RegistrationState{ID: session.ID, Email: result.Email, EgressAffinity: payload.Reg.EgressAffinity}
		if payload.Reg.TaskProxy != nil {
			route := *payload.Reg.TaskProxy
			route.AllowSIDRotation = false
			follow.TaskProxy = &route
		}
		payload.Reg = follow
		payload.InviteCodes, payload.Baseline = nil, nil
		payload.Profile = museregister.RegistrationProfile{}
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.saveSession(saveCtx, session, payload); err != nil {
			return SessionView{}, err
		}
		s.trace(session.AdminID, payload.RecordID, "rebind_pending", accountdomain.MuseRecordUpdate{ExpiresAt: s.now().Add(preflightTTLBuffer)})
		s.cleanupSessionRuntime(session.ID)
		go s.continueRebind(session.ID, session.AdminID)
		return s.view(session, payload), nil
	}
	payload.Status = "done"
	return s.finishSession(ctx, session, payload)
}
