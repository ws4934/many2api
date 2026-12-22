package musereg

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

type OmniMailDomainOptions struct {
	Domains       []string `json:"domains"`
	DefaultDomain string   `json:"defaultDomain"`
}

// Discover domains only when editing an OmniMail address. Gmail registration
// and manual verification must not depend on the OmniMail service.
func (s *Service) OmniMailDomains(ctx context.Context) (OmniMailDomainOptions, error) {
	cfg, _ := s.snapshot()
	mail := s.providerConfig(cfg, "omnimail", "")
	if !mail.OmniMailConfigured() {
		return OmniMailDomainOptions{}, InputError("请先在 Muse 设置中配置 OmniMail")
	}
	provider := emailprovider.NewOmniMailProvider(mail, "domain")
	defer provider.Close()
	domains, err := provider.ActiveDomains(ctx)
	if err != nil {
		return OmniMailDomainOptions{}, err
	}
	return OmniMailDomainOptions{Domains: domains, DefaultDomain: strings.ToLower(strings.TrimSpace(cfg.OmniMailDomain))}, nil
}

// StartRebind creates a rebind session for an existing Muse account: it adds
// the new email via Accounts Center and waits for the OTP.
func (s *Service) StartRebind(ctx context.Context, adminID uint64, input RebindInput) (SessionView, error) {
	return s.startRebind(ctx, adminID, input, uuid.NewString(), nil)
}

func (s *Service) startRebind(ctx context.Context, adminID uint64, input RebindInput, sessionID string, taskProxy *museregister.TaskProxy) (SessionView, error) {
	if adminID == 0 {
		return SessionView{}, ErrSessionForbidden
	}
	ctx, cancel := context.WithTimeout(ctx, registrationStartBudget)
	defer cancel()
	cfg, registrar := s.snapshot()
	if err := s.reserveStart(ctx); err != nil {
		return SessionView{}, err
	}
	defer s.releaseStart()
	if input.AccountID == 0 {
		return SessionView{}, InputError("缺少要换绑的账号 ID")
	}
	if input.ProxyProfileID != nil {
		if input.EgressNodeID != 0 {
			return SessionView{}, InputError("不能同时指定任务代理和出口节点")
		}
		proxy, err := s.taskProxy(ctx, *input.ProxyProfileID)
		if err != nil {
			return SessionView{}, err
		}
		taskProxy = &proxy
	}
	// Preserve the public validation contract for standalone requests, but
	// keep the fixed code when this is the second phase of a registration.
	invalid := func(code string) error {
		if input.recordID != "" {
			return &StartFailure{code: code}
		}
		return InputError(errorMessages[code])
	}
	credential, state, err := s.accounts.GetCredentialState(ctx, input.AccountID)
	if err != nil {
		return SessionView{}, &StartFailure{code: "account_state_failed"}
	}
	if credential.Provider != accountdomain.ProviderMuse {
		return SessionView{}, InputError("只能对 Muse 账号执行换绑")
	}
	frlToken := strings.TrimSpace(state["frl_access_token"])
	metaCookiesJSON := strings.TrimSpace(state["meta_cookies"])
	if frlToken == "" && metaCookiesJSON == "" {
		return SessionView{}, invalid("rebind_no_session")
	}
	oldEmail := strings.TrimSpace(state["bound_email"])
	if oldEmail == "" {
		oldEmail = strings.TrimSpace(credential.Email)
	}
	if oldEmail == "" {
		return SessionView{}, invalid("rebind_no_email")
	}
	providerName := cmp.Or(input.EmailProvider, cfg.EmailProvider)
	newEmailIn := strings.TrimSpace(input.NewEmail)
	mail := s.providerConfig(cfg, providerName, "")
	// The form can preselect a configured domain. An empty task selection
	// always means random, even when a default is configured.
	mail.OmniMailDomain = strings.TrimSpace(input.OmniMailDomain)
	if err := validateRebind(input, cfg); err != nil {
		return SessionView{}, err
	}
	// Check explicit addresses before the inventory reports the original
	// mailbox as occupied. Generated addresses are checked after preparation.
	if strings.EqualFold(newEmailIn, oldEmail) {
		return SessionView{}, invalid("rebind_same_email")
	}

	emailProv, err := emailprovider.New(mail)
	if err != nil {
		return SessionView{}, &StartFailure{code: "rebind_prepare_mailbox"}
	}
	prepared, err := emailProv.Prepare(ctx, newEmailIn, input.Mailbox, "rebind:"+sessionID)
	if err != nil {
		_ = emailProv.Close()
		if errors.Is(err, emailprovider.ErrDomainUnavailable) {
			return SessionView{}, invalid("rebind_domain_unavailable")
		}
		if errors.Is(err, emailprovider.ErrNoActiveDomains) {
			return SessionView{}, invalid("rebind_no_domains")
		}
		if providerName == "omnimail" && newEmailIn == "" {
			return SessionView{}, invalid("rebind_create_mailbox")
		}
		return SessionView{}, &StartFailure{code: "rebind_prepare_mailbox"}
	}
	var reg *museregister.RegistrationState
	owner := ""
	if s.pool != nil {
		owner = "rebind:" + sessionID
		if !emailProv.SupportsAutoOTP() {
			reserved, err := s.pool.ReserveIfPooled(ctx, prepared.Email, owner)
			if err != nil {
				_ = emailProv.Close()
				if errors.Is(err, repository.ErrConflict) {
					return SessionView{}, invalid("rebind_target_occupied")
				}
				return SessionView{}, &StartFailure{code: "muse_reservation_failed"}
			}
			if !reserved {
				owner = ""
			}
		}
	}
	started := false
	defer func() {
		if started || owner == "" {
			return
		}
		if reg != nil && reg.OTPSendAttempted {
			_ = s.settle(owner, emailpool.Review, 0, "delivery_uncertain")
		} else {
			_ = s.settle(owner, emailpool.Available, 0, "")
		}
	}()
	if strings.EqualFold(prepared.Email, oldEmail) {
		_ = emailProv.Close()
		return SessionView{}, invalid("rebind_same_email")
	}
	var baseline map[string]struct{}
	var since time.Time
	if emailProv.SupportsAutoOTP() {
		since = time.Now().Add(-5 * time.Second)
		baseline, err = emailProv.Baseline(ctx, prepared.Email, prepared.Mailbox)
		if err != nil {
			_ = emailProv.Close()
			return SessionView{}, &StartFailure{code: "rebind_read_mailbox"}
		}
	}
	lang := strings.TrimSpace(input.Lang)
	if lang == "" {
		lang = cfg.DefaultLang
	}
	region := strings.TrimSpace(input.Region)
	if region == "" {
		region = cfg.DefaultRegion
	}
	reg, err = registrar.NewRebindState(credential, s.cipher, frlToken, metaCookiesJSON, state["browser"], lang, region, input.EgressNodeID, sessionID)
	if err != nil {
		_ = emailProv.Close()
		return SessionView{}, &StartFailure{code: "rebind_no_session"}
	}
	if input.recordID != "" {
		target, err := s.cipher.Encrypt(prepared.Email)
		if err != nil {
			_ = emailProv.Close()
			return SessionView{}, err
		}
		s.trace(adminID, input.recordID, "target_ready", accountdomain.MuseRecordUpdate{EncryptedTarget: target})
	}
	if taskProxy != nil {
		route := *taskProxy
		reg.TaskProxy = &route
		if input.recordID != "" && input.registrationAffinity != "" {
			reg.EgressAffinity = input.registrationAffinity
		}
	}
	reg.Mailbox = prepared.Mailbox
	reg.Email = prepared.Email
	reg.EmailProvider = emailProv.Name()
	country := strings.TrimSpace(input.Country)
	if country == "" {
		country = cfg.DefaultRegion
	}
	payload := &sessionPayload{
		RecordID: input.recordID, Reservation: owner, Baseline: baseline, Since: since,
		Kind: "rebind", AccountID: input.AccountID, RebindOldEmail: oldEmail,
		Reg: reg, Status: "starting", EmailProvider: emailProv.Name(),
		CreatedAt: s.now(),
	}
	if owner != "" {
		if err := s.pool.ProtectReservation(ctx, owner, s.now().Add(cfg.SessionTTL+preflightTTLBuffer)); err != nil {
			_ = emailProv.Close()
			return SessionView{}, &StartFailure{code: "muse_reservation_failed"}
		}
	}
	progress := s.batchProgress(adminID, input.recordID)
	reg.Progress = progress.step
	err = registrar.StartRebind(ctx, reg, oldEmail, prepared.Email, country, discardProviderLog)
	progress.flush()
	if err != nil {
		_ = emailProv.Close()
		failure := classifyProviderFailure(err, "muse_rebind_failed")
		s.logger.Warn("muse_rebind_start_failed", "task_id", sessionID, "error_code", failure.code, "reason", failure.Error(), "phases", failure.phases)
		return SessionView{}, failure
	}
	reg.ACS.KeepOld = input.keepOld()
	expected := snapshotCredential(credential)
	payload.ExpectedCredential = &expected
	payload.Status = "awaiting_otp"
	if emailProv.SupportsAutoOTP() {
		payload.Status = "auto_waiting"
	}
	now := s.now()
	session := accountdomain.AuthSession{TaskType: "rebind",
		ID: sessionID, Provider: accountdomain.ProviderMuse, AdminID: adminID, Kind: sessionKind,
		Interval: 2 * time.Second, NextPollAt: now.Add(2 * time.Second), ExpiresAt: now.Add(cfg.SessionTTL).Truncate(time.Microsecond),
	}
	payload.Deadline = now.Add(min(cfg.OTPTimeout, cfg.SessionTTL))
	if err := s.createSession(ctx, session, payload); err != nil {
		_ = emailProv.Close()
		return SessionView{}, err
	}
	started = true
	s.trace(adminID, input.recordID, "rebind_waiting", accountdomain.MuseRecordUpdate{ExpiresAt: session.ExpiresAt})
	s.mu.Lock()
	s.active[sessionID] = struct{}{}
	s.mu.Unlock()
	if emailProv.SupportsAutoOTP() {
		s.mu.Lock()
		s.providers[sessionID] = emailProv
		s.mu.Unlock()
		s.startAutoWorker(sessionID, adminID, emailProv)
	} else {
		_ = emailProv.Close()
	}
	return s.view(session, payload), nil
}

func (input RebindInput) keepOld() bool {
	return input.DeleteOld != nil && !*input.DeleteOld || input.LegacyDeleteOld != nil && !*input.LegacyDeleteOld
}

func validateRebind(input RebindInput, cfg Config) error {
	if input.DeleteOld != nil && input.LegacyDeleteOld != nil && *input.DeleteOld != *input.LegacyDeleteOld {
		return InputError("原邮箱保留设置冲突")
	}
	providerName := cmp.Or(input.EmailProvider, cfg.EmailProvider)
	newEmailIn := strings.TrimSpace(input.NewEmail)
	if newEmailIn != "" && !batchEmailRe.MatchString(newEmailIn) {
		return InputError("请输入有效的新邮箱")
	}
	route := emailprovider.MailRoute(providerName)
	if route.Source == emailpool.KindDomain && (strings.HasSuffix(strings.ToLower(newEmailIn), "@gmail.com") || strings.HasSuffix(strings.ToLower(newEmailIn), "@googlemail.com")) {
		return InputError("Gmail 换绑请使用手动收码")
	}
	if route.Delivery == "omnimail" && (cfg.OmniMailBaseURL == "" || cfg.OmniMailEmail == "" || cfg.OmniMailPassword == "") {
		return InputError("请先配置 OmniMail")
	}
	if strings.TrimSpace(input.OmniMailDomain) != "" && (route.Source != emailpool.KindDomain || newEmailIn != "") {
		return InputError("仅自动创建自建域名邮箱时可以指定域名")
	}
	switch route.Source {
	case "custom":
		if newEmailIn == "" {
			return InputError("手动收码时请填写新邮箱")
		}
	case emailpool.KindICloud:
		if newEmailIn != "" && !strings.HasSuffix(strings.ToLower(newEmailIn), "@icloud.com") {
			return InputError("请填写转发到 OmniMail 的 iCloud 隐私地址")
		}
		if strings.TrimSpace(input.Mailbox) == "" && strings.TrimSpace(cfg.ICloudForward) == "" {
			return InputError("请填写接收 iCloud 转发邮件的 OmniMail 邮箱")
		}
	case emailpool.KindDomain:
		if strings.HasSuffix(strings.ToLower(newEmailIn), "@icloud.com") {
			return InputError("使用 iCloud 隐私地址时请选择 OmniMail 的 iCloud 转发类型")
		}
	default:
		return InputError("换绑仅支持手动收码或 OmniMail")
	}

	return nil
}
func (s *Service) confirmRebind(ctx context.Context, session accountdomain.AuthSession, payload *sessionPayload, registrar *museregister.Registrar, code string) (SessionView, error) {

	expected, state, stateErr := s.accounts.GetCredentialState(ctx, payload.AccountID)
	currentEmail := strings.TrimSpace(state["bound_email"])
	if currentEmail == "" {
		currentEmail = strings.TrimSpace(expected.Email)
	}
	if stateErr == nil && (expected.Provider != accountdomain.ProviderMuse || state == nil || !strings.EqualFold(currentEmail, payload.RebindOldEmail)) {
		stateErr = repository.ErrConflict
	}
	if stateErr != nil || (payload.ExpectedCredential != nil && *payload.ExpectedCredential != snapshotCredential(expected)) {
		payload.Status = "failed"
		payload.ErrorCode = "account_state_failed"
		return s.finishSession(ctx, session, payload)
	}
	if payload.Reg.ACS == nil || !strings.EqualFold(currentEmail, payload.Reg.ACS.OldEmail) {
		payload.Status, payload.ErrorCode = "failed", "contact_mismatch"
		return s.finishSession(ctx, session, payload)
	}
	rebindResult, rebindErr := registrar.CompleteRebind(ctx, payload.Reg, code, discardProviderLog)
	if rebindErr != nil {
		payload.failProvider(rebindErr, "muse_rebind_failed")
		return s.finishSession(ctx, session, payload)
	}
	if state == nil {
		state = map[string]string{}
	}
	state["bound_email"] = rebindResult.BoundEmail
	if state["frl_access_token"] == "" {
		state["frl_access_token"] = payload.Reg.FrlAccessToken
	}
	if metaJSON := museregister.MetaCookiesJSON(payload.Reg); metaJSON != "" && metaJSON != "[]" {
		state["meta_cookies"] = metaJSON
	}
	jar, expires, err := payload.Reg.MuseSession()
	if err != nil {
		payload.Status, payload.ErrorCode = "failed", "rebind_session_invalid"
		return s.finishSession(ctx, session, payload)
	}
	commit := accountdomain.MuseBindingCommit{OldEmail: rebindResult.OldEmail, NewEmail: rebindResult.BoundEmail, Owner: payload.Reservation, KeepOld: payload.Reg.ACS.KeepOld, ExpiresAt: expires}
	if err := s.accounts.CommitMuseBinding(ctx, expected, commit, state, jar); err != nil {
		payload.Status = "failed"
		payload.ErrorCode = "account_save_failed"
		return s.finishSession(ctx, session, payload)
	}
	payload.Reservation = ""
	payload.Result = &ResultView{
		AccountID: payload.AccountID, Email: rebindResult.BoundEmail, BoundEmail: rebindResult.BoundEmail,
		KeptOldEmail: commit.KeepOld, OldEmail: rebindResult.OldEmail, NewEmail: rebindResult.NewEmail,
	}
	payload.Status = "done"
	return s.finishSession(ctx, session, payload)

}

type BindingCheck struct {
	LocalEmail     string                      `json:"localEmail"`
	LocalConfirmed bool                        `json:"localConfirmed"`
	Emails         []museregister.EmailBinding `json:"emails"`
}

func (s *Service) CheckBinding(ctx context.Context, id uint64) (BindingCheck, error) {
	cfg, registrar := s.snapshot()
	c, state, err := s.accounts.GetCredentialState(ctx, id)
	if err != nil {
		return BindingCheck{}, err
	}
	if c.Provider != accountdomain.ProviderMuse {
		return BindingCheck{}, InputError("只能核对 Muse 账号")
	}
	reg, err := registrar.NewRebindState(c, s.cipher, state["frl_access_token"], state["meta_cookies"], state["browser"], cfg.DefaultLang, cfg.DefaultRegion, c.EgressNodeID, uuid.NewString())
	if err != nil {
		return BindingCheck{}, InputError("登录会话不可用，请重新登录后核对")
	}
	emails, err := registrar.CheckBindings(ctx, reg)
	if err != nil {
		return BindingCheck{}, classifyProviderFailure(err, "muse_rebind_failed")
	}
	result := BindingCheck{LocalEmail: cmp.Or(strings.TrimSpace(state["bound_email"]), strings.TrimSpace(c.Email)), Emails: emails}
	for _, v := range emails {
		if v.Confirmed && strings.EqualFold(result.LocalEmail, v.Email) {
			result.LocalConfirmed = true
		}
	}
	return result, nil
}
