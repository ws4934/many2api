package musereg

import (
	"cmp"
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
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
	if errors.Is(err, accountapp.ErrNotFound) {
		return SessionView{}, &StartFailure{code: "rebind_account_missing"}
	}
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
	lang := cmp.Or(strings.TrimSpace(input.Lang), state["muse_login_lang"], cfg.DefaultLang)
	region := cmp.Or(strings.TrimSpace(input.Region), state["muse_login_region"], cfg.DefaultRegion)
	reg, err := registrar.NewRebindState(credential, s.cipher, frlToken, metaCookiesJSON, state["browser"], lang, region, input.EgressNodeID, sessionID)
	if err != nil {
		_ = emailProv.Close()
		return SessionView{}, &StartFailure{code: "rebind_no_session"}
	}
	if taskProxy != nil {
		route := *taskProxy
		reg.TaskProxy = &route
		if input.recordID != "" && input.registrationAffinity != "" {
			reg.EgressAffinity = input.registrationAffinity
		}
	}
	if err := s.applyLoginRoute(ctx, reg, state); err != nil {
		_ = emailProv.Close()
		return SessionView{}, err
	}
	// A registration follow-up already has a durable parent worker. Only
	// standalone starts need their own early task and cancellation handle.
	now := s.now()
	plan := &rebindStart{
		session: accountdomain.AuthSession{TaskType: "rebind", ID: sessionID, Provider: accountdomain.ProviderMuse,
			AdminID: adminID, Kind: sessionKind, Interval: 2 * time.Second, NextPollAt: now.Add(2 * time.Second),
			ExpiresAt: now.Add(cfg.SessionTTL).Truncate(time.Microsecond)},
		payload: &sessionPayload{Kind: "rebind", RecordID: input.recordID, AccountID: input.AccountID, RebindOldEmail: oldEmail,
			Reg: &museregister.RegistrationState{ID: sessionID, Email: newEmailIn}, Status: "starting", EmailProvider: emailProv.Name(), CreatedAt: now},
		cfg: cfg, registrar: registrar, reg: reg, inbox: emailProv, expected: snapshotCredential(credential),
		keepOld: input.keepOld(), country: cmp.Or(strings.TrimSpace(input.Country), region), mailbox: input.Mailbox,
		async: input.AsyncStart && input.recordID == "",
	}
	if plan.async {
		return s.queueRebind(ctx, plan)
	}
	return s.dispatchRebind(ctx, plan)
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
	payload.Reg.Progress = func(step string) {
		if eventLabels[step] != "" {
			payload.Events = append(payload.Events, sessionEvent{State: step, At: s.now()})
		}
		s.progress(session.AdminID, payload.RecordID)(step)
	}
	rebindResult, rebindErr := registrar.CompleteRebind(ctx, payload.Reg, code, discardProviderLog)
	if rebindErr != nil {
		payload.failProvider(rebindErr, "muse_rebind_failed")
		return s.finishSession(ctx, session, payload)
	}
	commit := accountdomain.MuseBindingCommit{OldEmail: rebindResult.OldEmail, NewEmail: rebindResult.BoundEmail, Owner: payload.Reservation, KeepOld: payload.Reg.ACS.KeepOld}
	// Persist a receipt in the same transaction as account and pool changes.
	state["muse_last_rebind_task"] = session.ID
	if err := s.saveBinding(ctx, expected, state, payload.Reg, commit); err != nil {
		payload.failProvider(err, "account_save_failed")
		return s.finishSession(ctx, session, payload)
	}
	payload.bindingCommitted(commit.OldEmail, commit.NewEmail, commit.KeepOld)
	return s.finishSession(ctx, session, payload)
}

func (p *sessionPayload) bindingCommitted(oldEmail, newEmail string, keep bool) {
	p.Status, p.Reservation, p.ErrorCode = "done", "", ""
	p.Result = &ResultView{AccountID: p.AccountID, Email: newEmail, BoundEmail: newEmail, NewEmail: newEmail, OldEmail: oldEmail, KeptOldEmail: keep}
}

type BindingCheck struct {
	LocalEmail     string                      `json:"localEmail"`
	LocalConfirmed bool                        `json:"localConfirmed"`
	Emails         []museregister.EmailBinding `json:"emails"`
}

func (s *Service) readBinding(ctx context.Context, c accountdomain.Credential, state map[string]string) (*museregister.RegistrationState, []museregister.EmailBinding, error) {
	cfg, registrar := s.snapshot()
	reg, err := registrar.NewRebindState(c, s.cipher, state["frl_access_token"], state["meta_cookies"], state["browser"],
		cmp.Or(state["muse_login_lang"], cfg.DefaultLang), cmp.Or(state["muse_login_region"], cfg.DefaultRegion), c.EgressNodeID, uuid.NewString())
	if err != nil {
		return nil, nil, InputError(errorMessages["rebind_no_session"])
	}
	if err := s.applyLoginRoute(ctx, reg, state); err != nil {
		return nil, nil, err
	}
	emails, err := registrar.CheckBindings(ctx, reg)
	if err != nil {
		return nil, nil, classifyProviderFailure(err, "muse_rebind_failed")
	}
	return reg, emails, nil
}

func (s *Service) CheckBinding(ctx context.Context, id uint64) (BindingCheck, error) {
	ctx, cancel := context.WithTimeout(ctx, confirmationBudget)
	defer cancel()
	c, state, err := s.accounts.GetCredentialState(ctx, id)
	if errors.Is(err, accountapp.ErrNotFound) {
		return BindingCheck{}, &StartFailure{code: "rebind_account_missing"}
	}
	if err != nil {
		return BindingCheck{}, err
	}
	if c.Provider != accountdomain.ProviderMuse {
		return BindingCheck{}, InputError("只能核对 Muse 账号")
	}
	_, emails, err := s.readBinding(ctx, c, state)
	if err != nil {
		return BindingCheck{}, err
	}
	result := BindingCheck{LocalEmail: cmp.Or(strings.TrimSpace(state["bound_email"]), strings.TrimSpace(c.Email)), Emails: emails}
	for _, v := range emails {
		if v.Confirmed && strings.EqualFold(result.LocalEmail, v.Email) {
			result.LocalConfirmed = true
		}
	}
	return result, nil
}

// SyncBinding is a local repair, never an upstream add, verification or
// deletion. A stale dialog or an incomplete remote list cannot change state.
func (s *Service) SyncBinding(ctx context.Context, id uint64, oldEmail, newEmail string) (BindingCheck, error) {
	ctx, cancel := context.WithTimeout(ctx, confirmationBudget)
	defer cancel()
	oldEmail, newEmail = strings.TrimSpace(oldEmail), strings.TrimSpace(newEmail)
	if id == 0 || oldEmail == "" || !batchEmailRe.MatchString(newEmail) || strings.EqualFold(oldEmail, newEmail) {
		return BindingCheck{}, InputError("请选择另一个已验证邮箱")
	}
	c, state, err := s.accounts.GetCredentialState(ctx, id)
	if err != nil || c.Provider != accountdomain.ProviderMuse || !strings.EqualFold(cmp.Or(state["bound_email"], c.Email), oldEmail) {
		return BindingCheck{}, InputError(errorMessages["account_state_failed"])
	}
	reg, emails, err := s.readBinding(ctx, c, state)
	if err != nil {
		return BindingCheck{}, err
	}
	var target string
	keep := false
	for _, v := range emails {
		if strings.EqualFold(v.Email, newEmail) && v.Confirmed {
			target = v.Email
		}
		if strings.EqualFold(v.Email, oldEmail) {
			keep = true
		}
	}
	if target == "" {
		return BindingCheck{}, InputError("目标邮箱尚未确认，未修改本地绑定")
	}
	commit := accountdomain.MuseBindingCommit{OldEmail: oldEmail, NewEmail: target, KeepOld: keep, SyncConfirmed: true}
	if err := s.saveBinding(ctx, c, state, reg, commit); err != nil {
		return BindingCheck{}, InputError("账号或邮箱占用已变化，未同步绑定，请重新核对")
	}
	return BindingCheck{LocalEmail: target, LocalConfirmed: true, Emails: emails}, nil
}

func (s *Service) saveBinding(ctx context.Context, expected accountdomain.Credential, state map[string]string, reg *museregister.RegistrationState, commit accountdomain.MuseBindingCommit) error {
	if state == nil {
		state = map[string]string{}
	}
	rememberLoginRoute(state, reg)
	state["bound_email"] = commit.NewEmail
	if state["frl_access_token"] == "" {
		state["frl_access_token"] = reg.FrlAccessToken
	}
	if metaJSON := museregister.MetaCookiesJSON(reg); metaJSON != "" && metaJSON != "[]" {
		state["meta_cookies"] = metaJSON
	} else if reg.ACS != nil && reg.ACS.Cookies != nil {
		delete(state, "meta_cookies")
	}
	jar, expires, err := reg.MuseSession()
	if err != nil {
		return &StartFailure{code: "rebind_session_invalid"}
	}
	commit.ExpiresAt = expires
	return s.accounts.CommitMuseBinding(ctx, expected, commit, state, jar)
}

// Retain only the route reference and affinity with the encrypted login,
// never copy proxy credentials or rotation permissions into the account.
func rememberLoginRoute(state map[string]string, reg *museregister.RegistrationState) {
	state["muse_login_lang"] = reg.Lang
	state["muse_login_region"] = reg.Region
	delete(state, "muse_login_proxy")
	delete(state, "muse_login_affinity")
	if reg.TaskProxy != nil && reg.TaskProxy.GroupID != "" {
		state["muse_login_proxy"] = reg.TaskProxy.GroupID
		state["muse_login_affinity"] = reg.EgressAffinity
	}
}

func (s *Service) applyLoginRoute(ctx context.Context, reg *museregister.RegistrationState, state map[string]string) error {
	if reg.TaskProxy == nil && reg.EgressNodeID != 0 {
		return nil
	}
	group, affinity := state["muse_login_proxy"], state["muse_login_affinity"]
	if group == "" {
		if routes, ok := s.sessions.(interface {
			CurrentMuseLoginRoute(context.Context, uint64) (string, string, error)
		}); ok {
			var err error
			group, affinity, err = routes.CurrentMuseLoginRoute(ctx, reg.RebindAccountID)
			if err != nil {
				return InputError("无法读取登录出口")
			}
		}
	}
	if group == "" || affinity == "" {
		return nil
	}
	if group == "direct" && reg.TaskProxy == nil {
		reg.TaskProxy = &museregister.TaskProxy{GroupID: "direct"}
	}
	if reg.TaskProxy == nil {
		id, err := strconv.ParseUint(group, 10, 64)
		if err != nil || id == 0 {
			return InputError("登录代理编号无效")
		}
		route, err := s.taskProxy(ctx, id)
		if err != nil {
			return err
		}
		reg.TaskProxy = &route
	}
	if reg.TaskProxy.GroupID == group {
		reg.EgressAffinity = affinity
	}
	return nil
}
