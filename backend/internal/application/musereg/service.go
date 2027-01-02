// Package musereg orchestrates muse.ai account registration sessions.
package musereg

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
	egressapp "github.com/chenyme/grok2api/backend/internal/application/egress"
	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/egress"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	settingsdomain "github.com/chenyme/grok2api/backend/internal/domain/settings"
	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

const sessionKind = "muse_register"
const preflightTTLBuffer = 3 * time.Minute
const registrationStartBudget = 2 * time.Minute
const confirmationBudget = 2 * time.Minute

var (
	ErrTaskProxy         = museregister.ErrTaskProxy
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
	EmailProvider          string
	OmniMailBaseURL        string
	OmniMailEmail          string
	OmniMailPassword       string
	OmniMailDomain         string
	ICloudForward          string
	ICloudAccountID        string
	InviteCodes            []string
	DefaultLang            string
	DefaultRegion          string
	OTPTimeout             time.Duration
	SessionTTL             time.Duration
	MaxConcurrent          int
	BatchMaxEmails         int
	GmailOAuthClientID     string
	GmailOAuthClientSecret string
	GmailOAuthRedirectURI  string
}

type StartInput struct {
	RequestID       string `json:"-"`
	taskID          string
	AsyncStart      bool         `json:"asyncStart,omitempty"`
	domainLogin     bool         // Only the single-address login endpoint sets this.
	Email           string       `json:"email,omitempty"`
	LoginAccountID  uint64       `json:"loginAccountId,omitempty"`
	ReviewLogin     bool         `json:"reviewLogin,omitempty"`
	AutoRebind      *RebindInput `json:"autoRebind,omitempty"`
	EmailProvider   string       `json:"emailProvider"`
	EmailPoolID     uint64       `json:"emailPoolId,omitempty"`
	InviteMode      string       `json:"inviteMode,omitempty"`
	InviteCodes     []string     `json:"inviteCodes"`
	FirstName       string       `json:"firstName"`
	LastName        string       `json:"lastName"`
	DateOfBirth     string       `json:"dateOfBirth"`
	ProxyProfileID  uint64       `json:"proxyProfileId,string,omitempty"`
	AutoRotateProxy bool         `json:"autoRotateProxy,omitempty"`
	RetryProxySID   bool         `json:"retryProxySid,omitempty"`
	BackupProxyIDs  []string     `json:"backupProxyIds,omitempty"`
	IdentityKey     string       `json:"identityKey"`
	Lang            string       `json:"lang"`
	Region          string       `json:"region"`
}

type LoginInput struct {
	RequestID      string `json:"-"`
	AsyncStart     bool   `json:"asyncStart,omitempty"`
	Email          string `json:"email,omitempty"`
	ProxyProfileID uint64 `json:"proxyProfileId,string,omitempty"`
	RetryProxySID  bool   `json:"retryProxySid,omitempty"`
	SavedAccount   bool   `json:"savedAccount,omitempty"`
	AccountID      uint64 `json:"accountId"`
	EmailProvider  string `json:"emailProvider"` // auto / manual / omnimail / icloud
	Mailbox        string `json:"mailbox"`
	Lang           string `json:"lang"`
	Region         string `json:"region"`
	EgressNodeID   uint64 `json:"egressNodeId"`
}

type InviteOwnView struct {
	Code      string `json:"code"`
	MaxUses   int    `json:"maxUses"`
	UseCount  int    `json:"useCount"`
	Remaining int    `json:"remaining"`
}

type InviteView struct {
	AccountID   uint64         `json:"accountId"`
	Email       string         `json:"email"`
	InviteState string         `json:"inviteState,omitempty"`
	OwnInvite   *InviteOwnView `json:"ownInvite,omitempty"`
}

type InviteRedeemView struct {
	AccountID  uint64                       `json:"accountId"`
	Email      string                       `json:"email"`
	Tried      []museregister.InviteAttempt `json:"tried,omitempty"`
	InviteCode string                       `json:"inviteCode,omitempty"`
	Reason     string                       `json:"reason,omitempty"`
	OwnInvite  *InviteOwnView               `json:"ownInvite,omitempty"`
}

type RebindInput struct {
	RequestID            string `json:"-"`
	AsyncStart           bool   `json:"asyncStart,omitempty"`
	DeleteOld            *bool  `json:"deleteOld,omitempty"`
	LegacyDeleteOld      *bool  `json:"delete_old,omitempty"`
	recordID             string
	registrationAffinity string
	AccountID            uint64 `json:"accountId"`
	NewEmail             string `json:"newEmail"`
	EmailProvider        string `json:"emailProvider"`
	OmniMailDomain       string `json:"omnimailDomain,omitempty"`
	Mailbox              string `json:"mailbox"`
	Country              string `json:"country"`
	Lang                 string `json:"lang"`
	Region               string `json:"region"`
	EgressNodeID         uint64 `json:"egressNodeId"`
	// A registration follow-up explicitly supplies the task route, including
	// "0" for direct. Standalone rebinds retain the account's routing.
	ProxyProfileID *uint64 `json:"proxyProfileId,string,omitempty"`
}

type ResultView struct {
	KeptOldEmail       bool   `json:"keptOldEmail,omitempty"`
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
	AccountCreated     bool   `json:"accountCreated"`
	OldEmail           string `json:"oldEmail,omitempty"`
	NewEmail           string `json:"newEmail,omitempty"`
	BoundEmail         string `json:"boundEmail,omitempty"`
}

type SessionView struct {
	EgressNodeID       uint64                         `json:"egressNodeId,omitempty"`
	Actions            []string                       `json:"actions"`
	MetaAccounts       []museregister.MetaAccount     `json:"metaAccounts,omitempty"`
	BindingReview      bool                           `json:"bindingReview,omitempty"`
	Startup            *StartupTiming                 `json:"startup,omitempty"`
	Upstream           *museregister.UpstreamResponse `json:"upstream,omitempty"`
	ManualReason       string                         `json:"manualReason,omitempty"`
	ManualFallback     bool                           `json:"manualFallback,omitempty"`
	RegistrationResult string                         `json:"registrationResult,omitempty"`
	VerificationKind   string                         `json:"verificationKind,omitempty"`
	MailRoute          emailprovider.Route            `json:"mailRoute"`
	NextSessionID      string                         `json:"nextSessionId,omitempty"`
	SessionID          string                         `json:"sessionId"`
	Kind               string                         `json:"kind,omitempty"`
	AccountID          uint64                         `json:"accountId,omitempty"`
	State              string                         `json:"state"`
	Email              string                         `json:"email,omitempty"`
	Mailbox            string                         `json:"mailbox,omitempty"`
	EmailProvider      string                         `json:"emailProvider,omitempty"`
	ExpiresAt          time.Time                      `json:"expiresAt"`
	Logs               []string                       `json:"logs"`
	Result             *ResultView                    `json:"result,omitempty"`
	ErrorCode          string                         `json:"errorCode,omitempty"`
	ErrorMessage       string                         `json:"errorMessage,omitempty"`
}

// Compared again before any contact mutation. This snapshot never leaves
// the encrypted, non-terminal session.
type credentialSnapshot struct{ Primary, Refresh, State string }

func snapshotCredential(c accountdomain.Credential) credentialSnapshot {
	return credentialSnapshot{Primary: c.EncryptedAccessToken, Refresh: c.EncryptedRefreshToken, State: c.EncryptedState}
}

type sessionPayload struct {
	BindingChecks      int                            `json:"bindingChecks,omitempty"`
	ReleaseBeforeSend  bool                           `json:"releaseBeforeSend,omitempty"`
	Startup            *StartupTiming                 `json:"startup,omitempty"`
	LoginApproved      bool                           `json:"loginApproved,omitempty"`
	failedPhases       []egress.ConnectionPhase       // copied into the terminal timeline before redaction
	Upstream           *museregister.UpstreamResponse `json:"upstream,omitempty"`
	ManualReason       string                         `json:"manualReason,omitempty"`
	ManualFallback     bool                           `json:"manualFallback,omitempty"`
	ExpectedCredential *credentialSnapshot            `json:"expectedCredential,omitempty"`
	AccessVerified     bool                           `json:"accessVerified,omitempty"`
	RegistrationResult string                         `json:"registrationResult,omitempty"`
	RecordID           string                         `json:"recordId,omitempty"`
	Reservation        string                         `json:"reservation,omitempty"`
	PoolID             uint64                         `json:"poolId,omitempty"`
	Since              time.Time                      `json:"since,omitempty"`
	Deadline           time.Time                      `json:"deadline,omitempty"`
	Baseline           map[string]struct{}            `json:"baseline,omitempty"`
	FollowUp           *RebindInput                   `json:"followUp,omitempty"`
	NextSessionID      string                         `json:"nextSessionId,omitempty"`
	Registered         *ResultView                    `json:"registered,omitempty"`
	revision           uint64
	persistedStatus    string
	Binding            *sessionBinding                  `json:"binding,omitempty"`
	Kind               string                           `json:"kind,omitempty"`
	AccountID          uint64                           `json:"accountId,omitempty"`
	RebindOldEmail     string                           `json:"rebindOldEmail,omitempty"`
	RebindResult       *ResultView                      `json:"rebindResult,omitempty"` // Legacy sessions only.
	Reg                *museregister.RegistrationState  `json:"reg"`
	Status             string                           `json:"status"`
	Events             []sessionEvent                   `json:"events,omitempty"`
	EmailProvider      string                           `json:"emailProvider"`
	Profile            museregister.RegistrationProfile `json:"profile"`
	InviteCodes        []string                         `json:"inviteCodes,omitempty"`
	Result             *ResultView                      `json:"result,omitempty"`
	AccountCreated     bool                             `json:"accountCreated,omitempty"` // Legacy sessions only.
	ErrorCode          string                           `json:"errorCode,omitempty"`
	CreatedAt          time.Time                        `json:"createdAt"`
	UpdatedAt          time.Time                        `json:"updatedAt"`
}

type sessionMutex struct {
	mu    sync.Mutex
	users int
}

type Service struct {
	newMailbox func(emailprovider.Config) (emailprovider.Provider, error)
	registrar  *museregister.Registrar
	pool       repository.EmailPoolRepository
	profiles   repository.EgressProxyProfileRepository
	accounts   *accountapp.Service
	sessions   repository.DeviceSessionRepository
	cipher     *security.Cipher
	cfg        Config
	logger     *slog.Logger

	mu           sync.Mutex
	locks        map[string]*sessionMutex
	providers    map[string]emailprovider.Provider
	cancels      map[string]context.CancelFunc
	starting     int
	active       map[string]struct{}
	background   context.Context
	batchCancels map[string]context.CancelFunc
	now          func() time.Time
}

func NewService(registrar *museregister.Registrar, pool repository.EmailPoolRepository, profiles repository.EgressProxyProfileRepository, accounts *accountapp.Service, sessions repository.DeviceSessionRepository, cipher *security.Cipher, cfg Config) *Service {
	return &Service{
		registrar: registrar, newMailbox: emailprovider.New, pool: pool, profiles: profiles, accounts: accounts, sessions: sessions, cipher: cipher, cfg: normalizedConfig(cfg),
		logger: slog.Default(), locks: map[string]*sessionMutex{}, providers: map[string]emailprovider.Provider{},
		cancels: map[string]context.CancelFunc{}, active: map[string]struct{}{}, batchCancels: map[string]context.CancelFunc{}, now: func() time.Time { return time.Now().UTC() },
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
	delete(s.active, sessionID)
	s.mu.Unlock()
	s.stopPolling(sessionID, nil)
}

// A manual hand-off closes the inbox but keeps the session's capacity slot.
func (s *Service) stopPolling(sessionID string, expected emailprovider.Provider) {
	s.mu.Lock()
	provider := s.providers[sessionID]
	// A re-send may have paused polling and started a new login worker.
	if expected != nil && provider != expected {
		s.mu.Unlock()
		return
	}
	delete(s.providers, sessionID)
	cancel := s.cancels[sessionID]
	delete(s.cancels, sessionID)
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if provider != nil {
		_ = provider.Close()
	}
}

func (cfg Config) mailConfig() emailprovider.Config {
	return emailprovider.Config{
		OmniMailBaseURL: cfg.OmniMailBaseURL, OmniMailEmail: cfg.OmniMailEmail,
		OmniMailPassword: cfg.OmniMailPassword, OmniMailDomain: cfg.OmniMailDomain,
		ICloudForward: cfg.ICloudForward, ICloudAccountID: cfg.ICloudAccountID,
		MuseOTP: true,
	}
}

func (s *Service) providerConfig(cfg Config, name, credential string) emailprovider.Config {
	mail := cfg.mailConfig()
	mail.Provider, mail.EmailCredential, mail.Pool = name, credential, s.pool
	return mail
}

// Older clients omit the mode and use an empty list to inherit the defaults.
func (cfg Config) resolveInviteCodes(mode string, codes []string) ([]string, error) {
	switch mode {
	case "":
		if len(codes) == 0 {
			codes = cfg.InviteCodes
		}
	case "global":
		codes = cfg.InviteCodes
	case "none":
		return nil, nil
	case "custom":
		if !slices.ContainsFunc(codes, func(code string) bool { return strings.TrimSpace(code) != "" }) {
			return nil, InputError("请填写本次任务的邀请码")
		}
	default:
		return nil, InputError("邀请码选项无效")
	}
	return slices.Clone(codes), nil
}

const maxBackupProxies = 5

// Resolve only the profiles explicitly selected for this task. The encrypted
// snapshots are immutable, even if the library is edited while a batch runs.
func (s *Service) taskProxy(ctx context.Context, id uint64) (museregister.TaskProxy, error) {
	if id == 0 {
		return museregister.TaskProxy{GroupID: "direct"}, nil
	}
	if s.profiles == nil || s.cipher == nil {
		return museregister.TaskProxy{}, InputError("代理地址库不可用")
	}
	profile, err := s.profiles.GetEgressProxyProfile(ctx, id)
	if errors.Is(err, repository.ErrNotFound) {
		return museregister.TaskProxy{}, InputError("所选代理已不存在，请重新选择")
	}
	if err != nil {
		return museregister.TaskProxy{}, err
	}
	raw, err := s.cipher.Decrypt(profile.EncryptedProxyURL)
	if err != nil {
		return museregister.TaskProxy{}, InputError("所选代理无法解密，请重新配置")
	}
	address, err := egressapp.NormalizeProxyURL(raw)
	if err != nil || address == "" {
		return museregister.TaskProxy{}, InputError("所选代理地址无效，请重新配置")
	}
	return museregister.TaskProxy{
		GroupID: strconv.FormatUint(profile.ID, 10), GroupName: profile.Name,
		EncryptedProxyURL: profile.EncryptedProxyURL, Sticky: strings.Contains(address, egressapp.ProxyAccountPlaceholder),
	}, nil
}

func (s *Service) registrationRoutes(ctx context.Context, id uint64, enabled bool, backupIDs []string) (museregister.TaskProxy, []museregister.TaskProxy, error) {
	primary, err := s.taskProxy(ctx, id)
	if err != nil || id == 0 || !enabled {
		return primary, nil, err
	}
	if len(backupIDs) > maxBackupProxies {
		return primary, nil, InputError("最多选择 5 个备用代理")
	}
	// Keep the task's opt-in in the encrypted route snapshot across OTP and
	// batch checkpoints. A template in the library is not itself permission.
	primary.AllowSIDRotation = primary.Sticky
	if len(backupIDs) == 0 && !primary.Sticky {
		return primary, nil, InputError("请选择 1 至 5 个备用代理")
	}
	seen := map[uint64]bool{id: true}
	backups := make([]museregister.TaskProxy, 0, len(backupIDs))
	for _, raw := range backupIDs {
		next, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || next == 0 || seen[next] {
			return primary, nil, InputError("备用代理无效或与已选代理重复")
		}
		seen[next] = true
		route, err := s.taskProxy(ctx, next)
		if err != nil {
			return primary, nil, err
		}
		route.AllowSIDRotation = primary.AllowSIDRotation && route.Sticky
		backups = append(backups, route)
	}
	return primary, backups, nil
}

// Options returns non-secret registration defaults for the admin UI.
func (s *Service) Options() map[string]any {
	cfg, _ := s.snapshot()
	return map[string]any{
		"emailProviders":             []string{emailpool.KindGmail, "manual"},
		"defaultRebindEmailProvider": cfg.EmailProvider,
		"defaultLang":                cfg.DefaultLang, "defaultRegion": cfg.DefaultRegion,
		"inviteCodeCount":   len(cfg.InviteCodes),
		"otpTimeoutSeconds": int(cfg.OTPTimeout.Seconds()),
		"sessionTTLSeconds": int(cfg.SessionTTL.Seconds()),
		"batchMaxEmails":    batchLimit(cfg),
	}
}
