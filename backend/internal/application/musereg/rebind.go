package musereg

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

type OmniMailDomainOptions struct {
	Domains       []string `json:"domains"`
	DefaultDomain string   `json:"defaultDomain"`
}

// Discover domains only when editing an OmniMail address. Gmail registration
// and manual verification must not depend on the OmniMail service.
func (s *Service) OmniMailDomains(ctx context.Context) (OmniMailDomainOptions, error) {
	return s.OmniMailDomainsFor(ctx, 0, 0, 0)
}

func (s *Service) OmniMailDomainsFor(ctx context.Context, profileID, accountID, nodeID uint64) (OmniMailDomainOptions, error) {
	cfg, registrar := s.snapshot()
	mail := s.providerConfig(cfg, "omnimail", "")
	if !mail.OmniMailConfigured() {
		return OmniMailDomainOptions{}, InputError("请先在 Muse 设置中配置 OmniMail")
	}
	if profileID != 0 && (accountID != 0 || nodeID != 0) {
		return OmniMailDomainOptions{}, InputError("不能同时指定任务代理和账号出口")
	}
	reg := &museregister.RegistrationState{RebindAccountID: accountID, EgressNodeID: nodeID, EgressAffinity: "muse_domains"}
	if profileID != 0 {
		route, err := s.taskProxy(ctx, profileID)
		if err != nil {
			return OmniMailDomainOptions{}, err
		}
		reg.TaskProxy = &route
	} else if accountID != 0 {
		c, state, err := s.accounts.GetCredentialState(ctx, accountID)
		if err != nil || c.Provider != accountdomain.ProviderMuse {
			return OmniMailDomainOptions{}, InputError("无法读取 Muse 账号出口")
		}
		reg.EgressNodeID = cmp.Or(nodeID, c.EgressNodeID)
		if err = s.applyLoginRoute(ctx, reg, state); err != nil {
			return OmniMailDomainOptions{}, err
		}
	}
	mail.DialContext = registrar.MailboxDialer(reg)
	provider := emailprovider.NewOmniMailProvider(mail, "domain")
	defer provider.Close()
	domains, err := provider.ActiveDomains(ctx)
	if err != nil {
		return OmniMailDomainOptions{}, err
	}
	return OmniMailDomainOptions{Domains: domains, DefaultDomain: strings.ToLower(strings.TrimSpace(cfg.OmniMailDomain))}, nil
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

	lang := cmp.Or(strings.TrimSpace(input.Lang), state["muse_login_lang"], cfg.DefaultLang)
	region := cmp.Or(strings.TrimSpace(input.Region), state["muse_login_region"], cfg.DefaultRegion)
	reg, err := registrar.NewRebindState(credential, s.cipher, frlToken, metaCookiesJSON, state["browser"], lang, region, input.EgressNodeID, sessionID)
	if err != nil {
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
		return SessionView{}, err
	}
	mail.DialContext = registrar.MailboxDialer(reg)
	emailProv, err := s.newMailbox(mail)
	if err != nil {
		return SessionView{}, &StartFailure{code: "rebind_prepare_mailbox"}
	}
	// A registration follow-up already has a durable parent worker. Only
	// standalone starts need their own early task and cancellation handle.
	now := s.now()
	plan := &rebindStart{
		session: accountdomain.AuthSession{TaskType: "rebind", ID: sessionID, Provider: accountdomain.ProviderMuse,
			AdminID: adminID, Kind: sessionKind, Interval: 2 * time.Second, NextPollAt: now.Add(2 * time.Second),
			ExpiresAt: now.Add(cfg.SessionTTL).Truncate(time.Microsecond)},
		payload: &sessionPayload{Kind: "rebind", RecordID: input.recordID, AccountID: input.AccountID, RebindOldEmail: oldEmail,
			Reg: &museregister.RegistrationState{ID: sessionID, Email: newEmailIn, EgressNodeID: reg.EgressNodeID}, Status: "starting", EmailProvider: emailProv.Name(), CreatedAt: now},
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

	expected, state, ok := s.boundAccount(ctx, payload, payload.RebindOldEmail)
	if !ok {
		return s.failSession(ctx, session, payload, "account_state_failed")
	}
	if payload.Reg.ACS == nil || !strings.EqualFold(payload.RebindOldEmail, payload.Reg.ACS.OldEmail) {
		return s.failSession(ctx, session, payload, "contact_mismatch")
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
		if payload.uncertainBinding() {
			return s.scheduleBindingCheck(ctx, session, payload)
		}
		return s.finishSession(ctx, session, payload)
	}
	// Re-bootstrap the Muse session after the email mutation. The old
	// hatch_sess can be invalidated server-side even when the Accounts Center
	// rebind itself succeeded.
	if strings.TrimSpace(payload.Reg.FrlAccessToken) != "" {
		if refreshErr := registrar.RefreshMuseSession(ctx, payload.Reg, discardProviderLog); refreshErr != nil {
			s.logger.Warn("muse_rebind_session_refresh_failed", "task_id", session.ID, "error", refreshErr.Error())
		}
	}
	commit := accountdomain.MuseBindingCommit{OldEmail: rebindResult.OldEmail, NewEmail: rebindResult.BoundEmail, Owner: payload.Reservation, KeepOld: payload.Reg.ACS.KeepOld}
	// Persist a receipt in the same transaction as account and pool changes.
	state[rebindReceipt] = session.ID
	if err := s.saveBinding(ctx, expected, state, payload.Reg, commit); err != nil {
		payload.failProvider(err, "account_save_failed")
		return s.scheduleBindingCheck(ctx, session, payload)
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

func (s *Service) readBinding(ctx context.Context, c accountdomain.Credential, state map[string]string, original *museregister.RegistrationState) (*museregister.RegistrationState, []museregister.EmailBinding, error) {
	cfg, registrar := s.snapshot()
	reg, err := registrar.NewRebindState(c, s.cipher, state["frl_access_token"], state["meta_cookies"], state["browser"],
		cmp.Or(state["muse_login_lang"], cfg.DefaultLang), cmp.Or(state["muse_login_region"], cfg.DefaultRegion), c.EgressNodeID, uuid.NewString())
	if err != nil {
		return nil, nil, InputError(errorMessages["rebind_no_session"])
	}
	if original != nil && (original.TaskProxy != nil || original.EgressNodeID != 0) {
		// The credentials are fresh, but recovery must keep the task's
		// chosen network path, even if the account has another default.
		reg.TaskProxy, reg.EgressNodeID, reg.EgressAffinity = original.TaskProxy, original.EgressNodeID, original.EgressAffinity
	} else if err := s.applyLoginRoute(ctx, reg, state); err != nil {
		return nil, nil, err
	}
	if reg.HasProxy() {
		if err := registrar.CheckAccountProxy(ctx, reg, nil); err != nil {
			return nil, nil, classifyProviderFailure(err, "muse_proxy_failed")
		}
	}
	emails, err := registrar.CheckBindings(ctx, reg)
	if err != nil {
		return nil, nil, classifyProviderFailure(err, "muse_rebind_failed")
	}
	return reg, emails, nil
}

func (s *Service) CheckBinding(ctx context.Context, id uint64) (BindingCheck, error) {
	return s.CheckBindingOnNode(ctx, id, 0)
}

func (s *Service) CheckBindingOnNode(ctx context.Context, id, nodeID uint64) (BindingCheck, error) {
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
	_, emails, err := s.readBinding(ctx, c, state, &museregister.RegistrationState{EgressNodeID: nodeID})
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
	return s.SyncBindingOnNode(ctx, id, 0, oldEmail, newEmail)
}

func (s *Service) SyncBindingOnNode(ctx context.Context, id, nodeID uint64, oldEmail, newEmail string) (BindingCheck, error) {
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
	reg, emails, err := s.readBinding(ctx, c, state, &museregister.RegistrationState{EgressNodeID: nodeID})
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
	if reg != nil && strings.TrimSpace(reg.IdentityKey) != "" {
		state["browser"] = reg.IdentityKey
	}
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
