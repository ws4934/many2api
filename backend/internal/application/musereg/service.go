// Package musereg orchestrates muse.ai account registration sessions.
package musereg

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	settingsdomain "github.com/chenyme/grok2api/backend/internal/domain/settings"
	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

const sessionKind = "muse_register"

var (
	ErrSessionNotFound   = errors.New("Muse 注册会话不存在或已过期")
	ErrSessionForbidden  = errors.New("Muse 注册会话不属于当前管理员")
	ErrSessionDone       = errors.New("Muse 注册会话已结束")
	ErrSessionStorage    = errors.New("无法读写 Muse 会话，请先核对当前状态")
	ErrNewSessionStorage = errors.New("未能保存新会话。验证码可能已发送，请先核对邮箱和账号状态，不要重复提交。")
)

// InputError is only for locally defined, safe validation messages.
type InputError string

func (e InputError) Error() string { return string(e) }

type Config struct {
	EmailProvider    string
	OmniMailBaseURL  string
	OmniMailEmail    string
	OmniMailPassword string
	OmniMailDomain   string
	ICloudForward    string
	ICloudAccountID  string
	InviteCodes      []string
	DefaultLang      string
	DefaultRegion    string
	OTPTimeout       time.Duration
	SessionTTL       time.Duration
	MaxConcurrent    int
}

type StartInput struct {
	Email         string   `json:"email"`
	EmailProvider string   `json:"emailProvider"`
	Mailbox       string   `json:"mailbox"`
	InviteCodes   []string `json:"inviteCodes"`
	FirstName     string   `json:"firstName"`
	LastName      string   `json:"lastName"`
	DateOfBirth   string   `json:"dateOfBirth"`
	EgressNodeID  uint64   `json:"egressNodeId"`
	IdentityKey   string   `json:"identityKey"`
	Lang          string   `json:"lang"`
	Region        string   `json:"region"`
}

type RebindInput struct {
	AccountID     uint64 `json:"accountId"`
	NewEmail      string `json:"newEmail"`
	EmailProvider string `json:"emailProvider"`
	Mailbox       string `json:"mailbox"`
	Country       string `json:"country"`
	Lang          string `json:"lang"`
	Region        string `json:"region"`
	EgressNodeID  uint64 `json:"egressNodeId"`
}

type ResultView struct {
	Existing           bool   `json:"existing"`
	Email              string `json:"email"`
	FrlAccountID       string `json:"frlAccountId,omitempty"`
	VMID               string `json:"vmId,omitempty"`
	InviteCode         string `json:"inviteCode,omitempty"`
	OwnInviteCode      string `json:"ownInviteCode,omitempty"`
	OwnInviteMaxUses   int    `json:"ownInviteMaxUses,omitempty"`
	OwnInviteUseCount  int    `json:"ownInviteUseCount,omitempty"`
	OwnInviteRemaining int    `json:"ownInviteRemaining,omitempty"`
	AccountID          uint64 `json:"accountId,omitempty"`
	AccountCreated     bool   `json:"accountCreated,omitempty"`
	OldEmail           string `json:"oldEmail,omitempty"`
	NewEmail           string `json:"newEmail,omitempty"`
	BoundEmail         string `json:"boundEmail,omitempty"`
}

type SessionView struct {
	SessionID     string      `json:"sessionId"`
	Kind          string      `json:"kind,omitempty"`
	AccountID     uint64      `json:"accountId,omitempty"`
	State         string      `json:"state"`
	Email         string      `json:"email,omitempty"`
	Mailbox       string      `json:"mailbox,omitempty"`
	EmailProvider string      `json:"emailProvider,omitempty"`
	ExpiresAt     time.Time   `json:"expiresAt"`
	Logs          []string    `json:"logs"`
	Result        *ResultView `json:"result,omitempty"`
	ErrorCode     string      `json:"errorCode,omitempty"`
	ErrorMessage  string      `json:"errorMessage,omitempty"`
}

type sessionPayload struct {
	Binding        *sessionBinding                  `json:"binding,omitempty"`
	Kind           string                           `json:"kind,omitempty"`
	AccountID      uint64                           `json:"accountId,omitempty"`
	RebindOldEmail string                           `json:"rebindOldEmail,omitempty"`
	RebindResult   *ResultView                      `json:"rebindResult,omitempty"` // Legacy sessions only.
	Reg            *museregister.RegistrationState  `json:"reg"`
	Status         string                           `json:"status"`
	Events         []sessionEvent                   `json:"events,omitempty"`
	EmailProvider  string                           `json:"emailProvider"`
	Profile        museregister.RegistrationProfile `json:"profile"`
	InviteCodes    []string                         `json:"inviteCodes,omitempty"`
	Result         *ResultView                      `json:"result,omitempty"`
	AccountCreated bool                             `json:"accountCreated,omitempty"` // Legacy sessions only.
	ErrorCode      string                           `json:"errorCode,omitempty"`
	CreatedAt      time.Time                        `json:"createdAt"`
	UpdatedAt      time.Time                        `json:"updatedAt"`
}

type sessionMutex struct {
	mu    sync.Mutex
	users int
}

type Service struct {
	registrar *museregister.Registrar
	pool      repository.EmailPoolRepository
	accounts  *accountapp.Service
	sessions  repository.DeviceSessionRepository
	cipher    *security.Cipher
	cfg       Config
	logger    *slog.Logger

	mu        sync.Mutex
	locks     map[string]*sessionMutex
	providers map[string]emailprovider.Provider
	cancels   map[string]context.CancelFunc
	starting  int
	active    map[string]struct{}
	now       func() time.Time
}

func NewService(registrar *museregister.Registrar, pool repository.EmailPoolRepository, accounts *accountapp.Service, sessions repository.DeviceSessionRepository, cipher *security.Cipher, cfg Config) *Service {
	return &Service{
		registrar: registrar, pool: pool, accounts: accounts, sessions: sessions, cipher: cipher, cfg: normalizedConfig(cfg),
		logger: slog.Default(), locks: map[string]*sessionMutex{}, providers: map[string]emailprovider.Provider{},
		cancels: map[string]context.CancelFunc{}, active: map[string]struct{}{}, now: func() time.Time { return time.Now().UTC() },
	}
}

func (s *Service) SetLogger(logger *slog.Logger) {
	if logger != nil {
		s.logger = logger
	}
}

func normalizedConfig(cfg Config) Config {
	cfg.EmailProvider = cmp.Or(settingsdomain.NormalizeMuseEmailProvider(cfg.EmailProvider), "manual")
	if cfg.OTPTimeout <= 0 {
		cfg.OTPTimeout = settingsdomain.DefaultMuseOTPTimeout
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = settingsdomain.DefaultMuseSessionTTL
	}
	if cfg.DefaultLang == "" {
		cfg.DefaultLang = "en-SG"
	}
	if cfg.DefaultRegion == "" {
		cfg.DefaultRegion = "SG"
	}
	cfg.InviteCodes = slices.Clone(cfg.InviteCodes)
	return cfg
}

// Publish the immutable registrar and its settings together. No network call
// holds the configuration lock, and a reload never mutates an in-flight client.
func (s *Service) UpdateRuntime(cfg Config, registrar *museregister.Registrar) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg, s.registrar = normalizedConfig(cfg), registrar
}

func (s *Service) snapshot() (Config, *museregister.Registrar) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg, s.registrar
}

func (s *Service) sessionLock(id string) func() {
	s.mu.Lock()
	mu := s.locks[id]
	if mu == nil {
		mu = &sessionMutex{}
		s.locks[id] = mu
	}
	mu.users++
	s.mu.Unlock()
	mu.mu.Lock()
	return func() {
		mu.mu.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		mu.users--
		if mu.users == 0 {
			delete(s.locks, id)
		}
	}
}

func (s *Service) cleanupSessionRuntime(sessionID string) {
	s.mu.Lock()
	provider := s.providers[sessionID]
	delete(s.providers, sessionID)
	cancel := s.cancels[sessionID]
	delete(s.cancels, sessionID)
	delete(s.active, sessionID)
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if provider != nil {
		_ = provider.Close()
	}
}

func (s *Service) providerConfig(cfg Config, name string) emailprovider.Config {
	return emailprovider.Config{
		Provider: name, OmniMailBaseURL: cfg.OmniMailBaseURL, OmniMailEmail: cfg.OmniMailEmail,
		OmniMailPassword: cfg.OmniMailPassword, OmniMailDomain: cfg.OmniMailDomain,
		ICloudForward: cfg.ICloudForward, ICloudAccountID: cfg.ICloudAccountID,
		Pool: s.pool,
	}
}

// Start creates a registration session, resolves the email address and sends the OTP.
func (s *Service) Start(ctx context.Context, adminID uint64, input StartInput) (SessionView, error) {
	if adminID == 0 {
		return SessionView{}, ErrSessionForbidden
	}
	cfg, registrar := s.snapshot()
	providerName := cmp.Or(settingsdomain.NormalizeMuseEmailProvider(input.EmailProvider), cfg.EmailProvider)
	email := strings.TrimSpace(input.Email)
	if providerName == "manual" && email == "" {
		return SessionView{}, InputError("手动邮箱渠道需要填写邮箱地址")
	}
	// Guard against too many concurrent registration sessions on this instance.
	if err := s.reserveStart(ctx); err != nil {
		return SessionView{}, err
	}
	defer s.releaseStart()

	sessionID := uuid.NewString()
	emailProv, err := emailprovider.New(s.providerConfig(cfg, providerName))
	if err != nil {
		return SessionView{}, err
	}
	prepared, err := emailProv.Prepare(ctx, email, input.Mailbox, "register:"+sessionID)
	if err != nil {
		_ = emailProv.Close()
		return SessionView{}, err
	}
	var baseline map[string]struct{}
	var since time.Time
	if emailProv.SupportsAutoOTP() {
		since = time.Now().Add(-5 * time.Second)
		baseline, err = emailProv.Baseline(ctx, prepared.Email, prepared.Mailbox)
		if err != nil {
			_ = emailProv.Close()
			return SessionView{}, err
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
	reg := registrar.NewRegistration(sessionID, input.IdentityKey, lang, region, input.EgressNodeID)
	reg.Email = prepared.Email
	reg.Mailbox = prepared.Mailbox
	reg.EmailProvider = emailProv.Name()
	payload := &sessionPayload{
		Kind: "register", Reg: reg, Status: "starting", EmailProvider: emailProv.Name(),
		Profile:     museregister.RegistrationProfile{FirstName: strings.TrimSpace(input.FirstName), LastName: strings.TrimSpace(input.LastName), DateOfBirth: strings.TrimSpace(input.DateOfBirth)},
		InviteCodes: input.InviteCodes, CreatedAt: s.now(),
	}
	if len(payload.InviteCodes) == 0 {
		payload.InviteCodes = append([]string(nil), cfg.InviteCodes...)
	}
	startResult, err := registrar.Start(ctx, reg, prepared.Email, discardProviderLog)
	if err != nil {
		_ = emailProv.Close()
		return SessionView{}, err
	}
	payload.Status = "awaiting_otp"
	if emailProv.SupportsAutoOTP() {
		payload.Status = "auto_waiting"
	}
	if startResult != nil {
		reg.Flow = startResult.Flow
		reg.HasMuseAccount = startResult.HasMuseAccount
	}
	now := s.now()
	session := accountdomain.AuthSession{
		ID: sessionID, Provider: accountdomain.ProviderMuse, AdminID: adminID, Kind: sessionKind,
		Interval: 2 * time.Second, NextPollAt: now.Add(2 * time.Second), ExpiresAt: now.Add(cfg.SessionTTL),
	}
	if err := s.createSession(ctx, session, payload); err != nil {
		_ = emailProv.Close()
		return SessionView{}, err
	}
	s.mu.Lock()
	s.active[sessionID] = struct{}{}
	s.mu.Unlock()
	if emailProv.SupportsAutoOTP() {
		s.mu.Lock()
		s.providers[sessionID] = emailProv
		s.mu.Unlock()
		s.startAutoWorker(sessionID, adminID, emailProv, baseline, since, cfg.OTPTimeout)
	} else {
		_ = emailProv.Close()
	}
	return s.view(session, payload), nil
}

// StartRebind creates a rebind session for an existing Muse account: it adds
// the new email via Accounts Center and waits for the OTP.
func (s *Service) StartRebind(ctx context.Context, adminID uint64, input RebindInput) (SessionView, error) {
	if adminID == 0 {
		return SessionView{}, ErrSessionForbidden
	}
	cfg, registrar := s.snapshot()
	if err := s.reserveStart(ctx); err != nil {
		return SessionView{}, err
	}
	defer s.releaseStart()
	if input.AccountID == 0 {
		return SessionView{}, InputError("缺少要换绑的账号 ID")
	}
	credential, state, err := s.accounts.GetCredentialState(ctx, input.AccountID)
	if err != nil {
		return SessionView{}, err
	}
	if credential.Provider != accountdomain.ProviderMuse {
		return SessionView{}, InputError("只能对 Muse 账号执行换绑")
	}
	frlToken := strings.TrimSpace(state["frl_access_token"])
	metaCookiesJSON := strings.TrimSpace(state["meta_cookies"])
	if frlToken == "" && metaCookiesJSON == "" {
		return SessionView{}, InputError("账号登录信息不完整，请核对账号状态")
	}
	oldEmail := strings.TrimSpace(state["bound_email"])
	if oldEmail == "" {
		oldEmail = strings.TrimSpace(credential.Email)
	}
	if oldEmail == "" {
		return SessionView{}, InputError("账号缺少当前绑定邮箱")
	}
	providerName := cmp.Or(settingsdomain.NormalizeMuseEmailProvider(input.EmailProvider), cfg.EmailProvider)
	newEmailIn := strings.TrimSpace(input.NewEmail)
	if providerName == "manual" && newEmailIn == "" {
		return SessionView{}, InputError("手动邮箱渠道需要填写新邮箱")
	}
	sessionID := uuid.NewString()
	emailProv, err := emailprovider.New(s.providerConfig(cfg, providerName))
	if err != nil {
		return SessionView{}, err
	}
	prepared, err := emailProv.Prepare(ctx, newEmailIn, input.Mailbox, "rebind:"+sessionID)
	if err != nil {
		_ = emailProv.Close()
		return SessionView{}, err
	}
	var baseline map[string]struct{}
	var since time.Time
	if emailProv.SupportsAutoOTP() {
		since = time.Now().Add(-5 * time.Second)
		baseline, err = emailProv.Baseline(ctx, prepared.Email, prepared.Mailbox)
		if err != nil {
			_ = emailProv.Close()
			return SessionView{}, err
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
	reg, err := registrar.NewRebindState(credential, s.cipher, frlToken, metaCookiesJSON, state["browser"], lang, region, input.EgressNodeID, sessionID)
	if err != nil {
		_ = emailProv.Close()
		return SessionView{}, err
	}
	reg.Mailbox = prepared.Mailbox
	reg.Email = prepared.Email
	reg.EmailProvider = emailProv.Name()
	country := strings.TrimSpace(input.Country)
	if country == "" {
		country = cfg.DefaultRegion
	}
	payload := &sessionPayload{
		Kind: "rebind", AccountID: input.AccountID, RebindOldEmail: oldEmail,
		Reg: reg, Status: "starting", EmailProvider: emailProv.Name(),
		CreatedAt: s.now(),
	}
	if err := registrar.StartRebind(ctx, reg, oldEmail, prepared.Email, country, discardProviderLog); err != nil {
		_ = emailProv.Close()
		return SessionView{}, err
	}
	payload.Status = "awaiting_otp"
	if emailProv.SupportsAutoOTP() {
		payload.Status = "auto_waiting"
	}
	now := s.now()
	session := accountdomain.AuthSession{
		ID: sessionID, Provider: accountdomain.ProviderMuse, AdminID: adminID, Kind: sessionKind,
		Interval: 2 * time.Second, NextPollAt: now.Add(2 * time.Second), ExpiresAt: now.Add(cfg.SessionTTL),
	}
	if err := s.createSession(ctx, session, payload); err != nil {
		_ = emailProv.Close()
		return SessionView{}, err
	}
	s.mu.Lock()
	s.active[sessionID] = struct{}{}
	s.mu.Unlock()
	if emailProv.SupportsAutoOTP() {
		s.mu.Lock()
		s.providers[sessionID] = emailProv
		s.mu.Unlock()
		s.startAutoWorker(sessionID, adminID, emailProv, baseline, since, cfg.OTPTimeout)
	} else {
		_ = emailProv.Close()
	}
	return s.view(session, payload), nil
}

// Count starts before any external work. Concurrent callers may prune the
// same expired IDs, but the capacity check and reservation are atomic.
func (s *Service) reserveStart(ctx context.Context) error {
	s.mu.Lock()
	ids := make([]string, 0, len(s.active))
	for id := range s.active {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		// Checking local capacity must not decrypt another administrator's session.
		if _, err := s.sessions.Get(ctx, id, s.now()); errors.Is(err, repository.ErrNotFound) {
			s.mu.Lock()
			delete(s.active, id)
			s.mu.Unlock()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if limit := s.cfg.MaxConcurrent; limit > 0 && len(s.active)+s.starting >= limit {
		return InputError(fmt.Sprintf("同时进行的 Muse 注册会话已达上限（%d）", limit))
	}
	s.starting++
	return nil
}

func (s *Service) releaseStart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starting--
}

func (s *Service) startAutoWorker(sessionID string, adminID uint64, emailProv emailprovider.Provider, baseline map[string]struct{}, since time.Time, otpTimeout time.Duration) {
	timeout := otpTimeout + 2*time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	s.mu.Lock()
	s.cancels[sessionID] = cancel
	s.mu.Unlock()
	go func() {
		defer s.cleanupSessionRuntime(sessionID)
		_, payload, err := s.loadSession(ctx, sessionID, adminID)
		if err != nil {
			return
		}
		code, _, err := emailProv.WaitOTP(ctx, payload.Reg.Email, payload.Reg.Mailbox, baseline, since, otpTimeout, 3*time.Second, "", "")
		if err != nil {
			s.failSession(sessionID, adminID, "otp_timeout")
			return
		}
		// Never write the snapshot captured before waiting: cancellation
		// and a terminal result must win over a late worker.
		if ctx.Err() == nil {
			if _, err := s.completeSession(ctx, sessionID, adminID, code); err != nil && !errors.Is(err, ErrSessionDone) {
				s.logger.Error("muse_registration_state_update_failed")
			}
		}
	}()
}

func (s *Service) failSession(sessionID string, adminID uint64, code string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock := s.sessionLock(sessionID)
	defer unlock()
	session, payload, err := s.loadSession(ctx, sessionID, adminID)
	if err != nil {
		return
	}
	if payload.Status != "auto_waiting" {
		return
	}
	payload.Status = "failed"
	payload.ErrorCode = code
	if err := s.saveSession(ctx, session, payload); err != nil {
		s.logger.Error("muse_registration_state_update_failed")
	}
}

// SubmitOTP confirms the OTP and completes registration synchronously.
func (s *Service) SubmitOTP(ctx context.Context, sessionID string, adminID uint64, code string) (SessionView, error) {
	session, payload, err := s.loadSession(ctx, sessionID, adminID)
	if err != nil {
		return SessionView{}, err
	}
	if payload.Status != "awaiting_otp" && payload.Status != "auto_waiting" {
		return s.view(session, payload), ErrSessionDone
	}
	if strings.TrimSpace(code) == "" {
		return s.view(session, payload), InputError("缺少验证码")
	}
	return s.completeSession(ctx, sessionID, adminID, strings.TrimSpace(code))
}

func (s *Service) completeSession(ctx context.Context, sessionID string, adminID uint64, code string) (SessionView, error) {
	_, registrar := s.snapshot()
	unlock := s.sessionLock(sessionID)
	defer unlock()
	session, payload, err := s.loadSession(ctx, sessionID, adminID)
	if err != nil {
		return SessionView{}, err
	}
	if payload.Status != "awaiting_otp" && payload.Status != "auto_waiting" {
		return s.view(session, payload), ErrSessionDone
	}
	payload.Status = "confirming"
	payload.ErrorCode = ""
	if payload.Kind == "rebind" {
		if err := s.saveSession(ctx, session, payload); err != nil {
			return SessionView{}, err
		}
		expected, state, stateErr := s.accounts.GetCredentialState(ctx, payload.AccountID)
		currentEmail := strings.TrimSpace(state["bound_email"])
		if currentEmail == "" {
			currentEmail = strings.TrimSpace(expected.Email)
		}
		if stateErr == nil && (expected.Provider != accountdomain.ProviderMuse || state == nil || !strings.EqualFold(currentEmail, payload.RebindOldEmail)) {
			stateErr = repository.ErrConflict
		}
		if stateErr != nil {
			payload.Status = "failed"
			payload.ErrorCode = "account_state_failed"
			return s.finishSession(ctx, session, payload)
		}
		rebindResult, rebindErr := registrar.CompleteRebind(ctx, payload.Reg, code, discardProviderLog)
		if rebindErr != nil {
			var regError *museregister.RegistrationError
			if errors.As(rebindErr, &regError) {
				payload.ErrorCode = regError.Code
			} else {
				payload.ErrorCode = "muse_rebind_failed"
			}
			payload.Status = "failed"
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
		if err := s.accounts.UpdateRegisteredEmailAndState(context.Background(), expected, rebindResult.BoundEmail, state); err != nil {
			payload.Status = "failed"
			payload.ErrorCode = "account_save_failed"
			return s.finishSession(ctx, session, payload)
		}
		payload.Result = &ResultView{
			AccountID: payload.AccountID, Email: rebindResult.BoundEmail, BoundEmail: rebindResult.BoundEmail,
			OldEmail: rebindResult.OldEmail, NewEmail: rebindResult.NewEmail,
		}
		payload.Status = "done"
		return s.finishSession(ctx, session, payload)
	}
	if err := s.saveSession(ctx, session, payload); err != nil {
		return SessionView{}, err
	}
	result, err := registrar.ConfirmAndComplete(ctx, payload.Reg, code, payload.Profile, payload.InviteCodes, discardProviderLog)
	if err != nil {
		var regError *museregister.RegistrationError
		if errors.As(err, &regError) {
			payload.ErrorCode = regError.Code
			if regError.Code == "geo_blocked" {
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
		ExpiresAt: result.ExpiresAt, EgressNodeID: result.EgressNodeID, State: state,
	}
	credential, created, err := s.accounts.SaveRegisteredCredential(context.Background(), seed)
	if err != nil {
		payload.Status = "failed"
		payload.ErrorCode = "account_save_failed"
		return s.finishSession(ctx, session, payload)
	}
	payload.AccountID = credential.ID
	payload.Result = &ResultView{
		Existing: result.Existing, Email: result.Email, FrlAccountID: result.FrlAccountID, VMID: result.VMID,
		InviteCode: result.InviteCode, OwnInviteCode: result.OwnInviteCode, OwnInviteMaxUses: result.OwnInviteMaxUses,
		OwnInviteUseCount: result.OwnInviteUseCount, OwnInviteRemaining: result.OwnInviteRemaining,
		AccountID: credential.ID, AccountCreated: created,
	}
	payload.Status = "done"
	return s.finishSession(ctx, session, payload)
}

func (s *Service) finishSession(ctx context.Context, session accountdomain.AuthSession, payload *sessionPayload) (SessionView, error) {
	defer s.cleanupSessionRuntime(session.ID)
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.saveSession(saveCtx, session, payload); err != nil {
		return SessionView{}, err
	}
	return s.view(session, payload), nil
}

func (s *Service) Get(ctx context.Context, sessionID string, adminID uint64) (SessionView, error) {
	session, payload, err := s.loadSession(ctx, sessionID, adminID)
	if err != nil {
		return SessionView{}, err
	}
	return s.view(session, payload), nil
}

func (s *Service) Cancel(ctx context.Context, sessionID string, adminID uint64) (SessionView, error) {
	unlock := s.sessionLock(sessionID)
	defer unlock()
	session, payload, err := s.loadSession(ctx, sessionID, adminID)
	if err != nil {
		return SessionView{}, err
	}
	if payload.Status == "confirming" {
		return s.view(session, payload), ErrSessionDone
	}
	if !terminal(payload.Status) {
		payload.Status = "cancelled"
		if err := s.saveSession(ctx, session, payload); err != nil {
			return SessionView{}, err
		}
	}
	s.cleanupSessionRuntime(sessionID)
	return s.view(session, payload), nil
}

// ResendOTP sends the OTP again for a manual session (or before auto timeout).
func (s *Service) ResendOTP(ctx context.Context, sessionID string, adminID uint64) (SessionView, error) {
	_, registrar := s.snapshot()
	unlock := s.sessionLock(sessionID)
	defer unlock()
	session, payload, err := s.loadSession(ctx, sessionID, adminID)
	if err != nil {
		return SessionView{}, err
	}
	if payload.Status != "awaiting_otp" && payload.Status != "auto_waiting" {
		return s.view(session, payload), ErrSessionDone
	}
	if payload.Kind == "rebind" {
		return s.view(session, payload), InputError("换绑会话不支持重发验证码，请重新发起换绑")
	}
	if _, err := registrar.ResendOTP(ctx, payload.Reg, discardProviderLog); err != nil {
		payload.ErrorCode = "muse_resend_failed"
	} else {
		payload.ErrorCode = ""
	}
	if err := s.saveSession(ctx, session, payload); err != nil {
		return SessionView{}, err
	}
	return s.view(session, payload), nil
}

// Options returns non-secret registration defaults for the admin UI.
func (s *Service) Options() map[string]any {
	cfg, _ := s.snapshot()
	return map[string]any{
		"emailProviders": []string{"manual", "omnimail", "icloud"}, "defaultEmailProvider": cfg.EmailProvider,
		"defaultLang": cfg.DefaultLang, "defaultRegion": cfg.DefaultRegion,
		"inviteCodeCount":   len(cfg.InviteCodes),
		"otpTimeoutSeconds": int(cfg.OTPTimeout.Seconds()),
		"sessionTTLSeconds": int(cfg.SessionTTL.Seconds()),
	}
}
