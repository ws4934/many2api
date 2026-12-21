package musereg

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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

// StartFailure deliberately contains no provider text, URL or response body.
type StartFailure struct {
	code   string
	status int
}

func (e *StartFailure) Error() string {
	return failureMessage(e.code, e.status)
}

func failureMessage(code string, status int) string {
	message := errorMessages[code]
	if message != "" && status >= 100 && status <= 599 {
		return fmt.Sprintf("%s（HTTP %d）", message, status)
	}
	return message
}

func classifyStartFailure(err error, sendAttempted bool) *StartFailure {
	var upstream *museregister.RegistrationError
	if errors.As(err, &upstream) && upstream != nil && errorMessages[upstream.Code] != "" {
		return &StartFailure{code: upstream.Code, status: upstream.UpstreamStatus}
	}
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var network net.Error
	switch {
	case sendAttempted:
		return &StartFailure{code: "muse_send_otp_failed"}
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout():
		return &StartFailure{code: "muse_connection_timeout"}
	case errors.As(err, &dns):
		return &StartFailure{code: "muse_dns_failed"}
	case errors.As(err, &cert):
		return &StartFailure{code: "muse_tls_failed"}
	default:
		return &StartFailure{code: "muse_connection_failed"}
	}
}

// Start creates a registration session, resolves the email address and sends the OTP.
func (s *Service) Start(ctx context.Context, adminID uint64, input StartInput) (SessionView, error) {
	if adminID == 0 {
		return SessionView{}, ErrSessionForbidden
	}
	proxy, err := s.taskProxy(ctx, input.ProxyProfileID)
	if err != nil {
		return SessionView{}, err
	}
	return s.startRegistration(ctx, adminID, input, proxy, "")
}

func (s *Service) startRegistration(ctx context.Context, adminID uint64, input StartInput, proxy museregister.TaskProxy, sessionID string) (SessionView, error) {
	cfg, registrar := s.snapshot()
	inviteCodes, err := cfg.resolveInviteCodes(input.InviteMode, input.InviteCodes)
	if err != nil {
		return SessionView{}, err
	}
	kind := cmp.Or(input.EmailProvider, emailpool.KindGmail)
	if kind != emailpool.KindGmail {
		return SessionView{}, InputError("注册仅支持 Gmail 邮箱池")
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
	entry, err := s.pool.ClaimRegistrationEmail(ctx, kind, input.EmailPoolID, usedFor)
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
	if taskType == "register" {
		if err := s.openRecords(ctx, adminID, proxy, []*batchItem{{SessionID: sessionID, Email: entry.Email}}, false, s.now().Add(cfg.SessionTTL+preflightTTLBuffer)); err != nil {
			_ = s.settle(usedFor, emailpool.Available, 0, "")
			return SessionView{}, err
		}
	}
	s.progress(adminID, sessionID)("claimed")
	started, attempted := false, false
	failure, reason := emailpool.Available, ""
	var upstreamStatus int
	defer func() {
		if started {
			return
		}
		code := cmp.Or(reason, "start_failed")
		if reg != nil && reg.OTPSendAttempted {
			failure, reason = emailpool.Review, "delivery_uncertain"
		}
		_ = s.settle(usedFor, failure, 0, reason)
		step, result := "start_failed", "failed"
		if errors.Is(ctx.Err(), context.Canceled) {
			step, result = "cancelled", "cancelled"
			code, upstreamStatus = "", 0
		}
		s.trace(adminID, sessionID, step, accountdomain.MuseRecordUpdate{Result: result, Finish: true, ErrorCode: code, UpstreamStatus: upstreamStatus, Attempted: attempted, GroupID: proxy.GroupID})
	}()
	credential, err := s.mailboxCredential(entry, cfg)
	if err != nil {
		if msg, ok := err.(InputError); ok {
			failure, reason = emailpool.Cooldown, "oauth_config"
			return SessionView{}, msg
		}
		failure, reason = emailpool.Invalid, "invalid_credentials"
		return SessionView{}, InputError("邮箱凭据不可用，请重新导入")
	}
	email := entry.Email
	emailProv, err := emailprovider.New(s.providerConfig(cfg, kind, credential))
	if err != nil {
		failure, reason = emailpool.Invalid, "invalid_credentials"
		return SessionView{}, InputError("邮箱凭据无效，请在邮箱池中重新配置")
	}
	prepared, err := emailProv.Prepare(ctx, email, "", usedFor)
	if err != nil {
		_ = emailProv.Close()
		reason = "muse_mailbox_prepare_failed"
		return SessionView{}, &StartFailure{code: reason}
	}
	since := time.Now().Add(-5 * time.Second)
	baseline, err := emailProv.Baseline(ctx, prepared.Email, prepared.Mailbox)
	if err != nil {
		_ = emailProv.Close()
		if errors.Is(err, emailprovider.ErrAuthorization) {
			failure, reason = emailpool.Invalid, "authorization_failed"
		} else if ctx.Err() == nil {
			failure, reason = emailpool.Cooldown, "mailbox_unavailable"
		}
		return SessionView{}, InputError("无法读取 Gmail 收件箱，请检查授权是否有效")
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
	progress := s.batchProgress(adminID, sessionID)
	progress.step("inbox_ready")
	reg.Progress = progress.step
	reg.Email = prepared.Email
	reg.Mailbox = prepared.Mailbox
	reg.EmailProvider = emailProv.Name()
	payload := &sessionPayload{
		RecordID: sessionID, Reservation: usedFor, PoolID: entry.ID, FollowUp: input.AutoRebind,
		Baseline: baseline, Since: since, Deadline: s.now().Add(cfg.OTPTimeout),
		Kind: "register", Reg: reg, Status: "starting", EmailProvider: emailProv.Name(),
		Profile:     museregister.RegistrationProfile{FirstName: strings.TrimSpace(input.FirstName), LastName: strings.TrimSpace(input.LastName), DateOfBirth: strings.TrimSpace(input.DateOfBirth)},
		InviteCodes: inviteCodes, CreatedAt: s.now(),
	}
	if err := s.pool.ProtectReservation(ctx, usedFor, s.now().Add(cfg.SessionTTL+preflightTTLBuffer)); err != nil {
		progress.flush()
		_ = emailProv.Close()
		reason = "muse_reservation_failed"
		return SessionView{}, &StartFailure{code: reason}
	}
	// From here on the selected route is actually being used. Include
	// connection/start failures even if no interactive session can be created.
	attempted = true
	progress.step("connecting")
	startResult, err := registrar.Start(ctx, reg, prepared.Email, discardProviderLog)
	progress.flush()
	if err != nil {
		_ = emailProv.Close()
		if errors.Is(err, ErrTaskProxy) {
			reason = ErrTaskProxy.Code
			return SessionView{}, ErrTaskProxy
		}
		cause := classifyStartFailure(err, reg.OTPSendAttempted)
		reason, upstreamStatus = cause.code, cause.status
		return SessionView{}, cause
	}
	payload.Status = "auto_waiting"
	if startResult != nil && (startResult.HasMuseAccount || strings.EqualFold(startResult.Flow, "login")) {
		_ = emailProv.Close()
		reason = "already_registered"
		return SessionView{}, InputError(errorMessages["already_registered"])
	}
	if startResult != nil {
		reg.Flow = startResult.Flow
		reg.HasMuseAccount = startResult.HasMuseAccount
	}
	now := s.now()
	session := accountdomain.AuthSession{TaskType: taskType,
		ID: sessionID, Provider: accountdomain.ProviderMuse, AdminID: adminID, Kind: sessionKind,
		Interval: 2 * time.Second, NextPollAt: now.Add(2 * time.Second), ExpiresAt: now.Add(cfg.SessionTTL).Truncate(time.Microsecond),
	}
	if err := s.createSession(ctx, session, payload); err != nil {
		reason = "muse_new_session_storage"
		_ = emailProv.Close()
		return SessionView{}, err
	}
	started = true
	s.trace(adminID, sessionID, "waiting", accountdomain.MuseRecordUpdate{ExpiresAt: session.ExpiresAt})
	s.mu.Lock()
	s.active[sessionID] = struct{}{}
	s.providers[sessionID] = emailProv
	s.mu.Unlock()
	s.startAutoWorker(sessionID, adminID, emailProv, baseline, since, cfg.OTPTimeout)
	return s.view(session, payload), nil
}

func (s *Service) confirmRegistration(ctx context.Context, session accountdomain.AuthSession, payload *sessionPayload, registrar *museregister.Registrar, code string) (SessionView, error) {
	progress := s.batchProgress(session.AdminID, payload.RecordID)
	payload.Reg.Progress = progress.step
	result, err := registrar.ConfirmAndComplete(ctx, payload.Reg, code, payload.Profile, payload.InviteCodes, discardProviderLog)
	progress.flush()
	if err != nil {
		var regError *museregister.RegistrationError
		if errors.As(err, &regError) {
			payload.ErrorCode = regError.Code
			if regError.Code == "geo_blocked" || regError.Code == "already_registered" {
				payload.Status = "blocked"
			} else {
				payload.Status = "failed"
			}
		} else {
			payload.Status = "failed"
			payload.ErrorCode = "muse_registration_failed"
		}
		return s.finishSession(ctx, session, payload)
	}
	switch payload.Reg.Outcome {
	case accountdomain.MuseProduct, accountdomain.MuseWaitlist, accountdomain.MuseCheckpoint:
	default:
		payload.Status, payload.ErrorCode = "failed", "muse_access_failed"
		return s.finishSession(ctx, session, payload)
	}
	if result.Existing {
		payload.Status, payload.ErrorCode = "blocked", "already_registered"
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
	name := "muse-" + result.VMID
	if strings.TrimSpace(result.VMID) == "" {
		name = "muse-" + strings.SplitN(result.Email, "@", 2)[0]
	}
	if len(name) > 160 {
		name = name[:160]
	}
	state := map[string]string{"browser": result.IdentityKey, "bound_email": result.Email}
	if result.FrlAccessToken != "" {
		state["frl_access_token"] = result.FrlAccessToken
		state["frl_account_id"] = result.FrlAccountID
	}
	if metaJSON := result.MetaCookiesJSON(); metaJSON != "" && metaJSON != "[]" {
		state["meta_cookies"] = metaJSON
	}
	seed := provider.CredentialSeed{
		Provider: accountdomain.ProviderMuse, AuthType: accountdomain.AuthTypeOAuth,
		Name: name, Email: result.Email, UserID: result.VMID,
		SourceKey:   "muse:" + security.HashToken(hatchSess)[:24],
		AccessToken: string(encoded), RefreshToken: string(encoded),
		ExpiresAt: result.ExpiresAt, State: state,
	}
	commit := accountdomain.MuseRegistrationCommit{
		AdminID: session.AdminID, TaskID: payload.RecordID, At: s.now(), Result: recordResult(payload.Reg, true),
	}
	if proxy := payload.Reg.TaskProxy; proxy != nil {
		commit.GroupID = proxy.GroupID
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
	if payload.FollowUp != nil && commit.Result == "success" {
		payload.AccessVerified = true
		payload.FollowUp.AccountID = id
		payload.NextSessionID = uuid.NewString()
		payload.Registered = payload.Result
		payload.Status = "rebind_pending"
		payload.Reg = &museregister.RegistrationState{ID: session.ID, Email: result.Email, TaskProxy: payload.Reg.TaskProxy}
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
