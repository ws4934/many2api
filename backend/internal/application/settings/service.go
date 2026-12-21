package settings

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	settingsdomain "github.com/chenyme/grok2api/backend/internal/domain/settings"
	"github.com/chenyme/grok2api/backend/internal/infra/config"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

var (
	ErrInvalidInput = errors.New("运行设置参数无效")
	ErrConflict     = errors.New("运行设置已被其他会话更新")
)

// ProviderBuildConfig 是管理接口使用的 Provider 可编辑输入。
type ProviderBuildConfig struct {
	BaseURL               string
	FallbackBaseURL       string
	ClientVersion         string
	ClientIdentifier      string
	TokenAuth             string
	UserAgent             string
	ResponseHeaderTimeout string
	StreamIdleTimeout     string
}

// ProviderBuildRecommendation 表示当前网关已完成兼容回归的 Grok Build 协议基线。
type ProviderBuildRecommendation struct {
	ClientVersion string
	UserAgent     string
}

type ProviderWebConfig struct {
	BaseURL              string
	ClearanceMode        string
	FlareSolverrURL      string
	ClearanceTimeout     string
	ClearanceRefresh     string
	QuotaTimeout         string
	ChatTimeout          string
	StreamIdleTimeout    string
	ImageTimeout         string
	VideoTimeout         string
	MediaConcurrency     int
	AllowNSFW            bool
	FreeVideoDurationCap int
	RecoveryBackoffBase  string
	RecoveryBackoffMax   string
}

type ProviderConsoleConfig struct {
	BaseURL           string
	ChatTimeout       string
	StreamIdleTimeout string
}

// ProviderAdobeConfig 是管理接口使用的 Adobe Provider 可编辑输入。
type ProviderAdobeConfig struct {
	SherlockMintAPI string
	Timeout         string
}

// ProviderMuseRegistrationConfig 是管理接口使用的 Muse 注册配置输入。
type ProviderMuseRegistrationConfig struct {
	EmailProvider                    string
	OmniMailBaseURL                  string
	OmniMailEmail                    string
	OmniMailPassword                 string
	OmniMailPasswordConfigured       bool
	ClearOmniMailPassword            bool
	OmniMailDomain                   string
	ICloudForwardMailbox             string
	ICloudAccountID                  string
	InviteCodes                      string
	DefaultLang                      string
	DefaultRegion                    string
	OTPTimeout                       string
	SessionTTL                       string
	MaxConcurrent                    int
	BatchMaxEmails                   int
	GmailOAuthClientID               string
	GmailOAuthClientSecret           string
	GmailOAuthClientSecretConfigured bool
	ClearGmailOAuthClientSecret      bool
	GmailOAuthRedirectURI            string
	FalcoEnabled                     bool
	CaaEnabled                       bool
}

// ProviderMuseConfig 是管理接口使用的 Muse Provider 可编辑输入。
type ProviderMuseConfig struct {
	UseBrowser   bool
	BrowserURL   string
	MaxPages     int
	Registration ProviderMuseRegistrationConfig
}

// ProviderChatGPTConfig 是管理接口使用的 ChatGPT Provider 可编辑输入。
type ProviderChatGPTConfig struct {
	ImageConversationModel string
	OutputTokenLimit       int
	VisionTokens           int
	DefaultImageModel      string
	CloudflareClearance    bool
}

// ServerConfig 是管理接口使用的推理入口容量输入。
type ServerConfig struct {
	MaxConcurrentRequests int
}

// BatchConfig 是管理接口使用的批量任务并发输入。
type BatchConfig struct {
	ImportConcurrency     int
	ConversionConcurrency int
	SyncConcurrency       int
	RefreshConcurrency    int
	RandomDelay           string
}

type MediaConfig struct {
	MaxImageCount           int
	MaxImageBytes           int64
	MaxTotalBytes           int64
	CleanupThresholdPercent int
	CleanupInterval         string
}

// FrontendConfig 是管理接口使用的公开 API 地址输入。
type FrontendConfig struct {
	PublicAPIBaseURL string
}

// RoutingConfig 是管理接口使用的路由可编辑输入。
type RoutingConfig struct {
	StickyTTL                   string
	CooldownBase                string
	CooldownMax                 string
	CapacityWait                string
	ImageCapacityWait           string
	MaxAttempts                 int
	VideoMaxAttempts            int
	PreferFreeBuild             bool
	MarkBuildChatDeniedAsReauth bool
	AccountIsolatedConnections  bool
	SegmentedSelector           SegmentedSelectorConfig
}

type SegmentedSelectorConfig struct {
	Enabled       bool
	MinCandidates int
	WindowSize    int
}

// AuditConfig 是管理接口使用的审计可编辑输入。
type AuditConfig struct {
	BufferSize    int
	BatchSize     int
	CommitDelayMS int
	RetentionDays int
}

// ClientKeyDefaultsConfig 是管理接口使用的密钥默认限制输入。
type ClientKeyDefaultsConfig struct {
	RPMLimit      int
	MaxConcurrent int
}

// AccountsConfig 是管理接口使用的账号池维护策略输入。
type AccountsConfig struct {
	AutoDisableDegradedAccounts bool
	MarkBuildForbiddenReauth    bool
	BuildForbiddenReauthCodes   []string
	// ExcludeBuildBotFlaggedFromScheduling drops bot-risk Build accounts from scheduling only.
	ExcludeBuildBotFlaggedFromScheduling bool
	AutoDeleteConsoleUnlinked            bool
	AutoCleanReauthEnabled               bool
	AutoCleanReauthInterval              string
	AutoCleanReauthMinAge                string
	AutoCleanIncludeDisabled             bool
}

// EditableConfig 聚合管理端允许修改的运行参数。
type EditableConfig struct {
	Server            ServerConfig
	ProviderBuild     ProviderBuildConfig
	ProviderWeb       ProviderWebConfig
	ProviderConsole   ProviderConsoleConfig
	ProviderChatGPT   ProviderChatGPTConfig
	ProviderAdobe     ProviderAdobeConfig
	ProviderMuse      ProviderMuseConfig
	Batch             BatchConfig
	Media             MediaConfig
	Frontend          FrontendConfig
	Routing           RoutingConfig
	Audit             AuditConfig
	ClientKeyDefaults ClientKeyDefaultsConfig
	Accounts          AccountsConfig
}

// MuseRuntime 只描述本实例对新请求生效的连接方式，不包含连接地址或注册配置。
type MuseRuntime struct {
	Mode     string
	MaxPages int
}

// Snapshot 表示当前运行设置和需要重启才能生效的字段。
type Snapshot struct {
	Config                   EditableConfig
	MuseRuntime              MuseRuntime
	RecommendedProviderBuild ProviderBuildRecommendation
	UpdatedAt                time.Time
	Revision                 uint64
	RestartRequired          []string
}

// Service 管理允许在线修改的配置，并向后台任务广播配置变更。
type Service struct {
	mu                     sync.RWMutex
	updateMu               sync.Mutex
	cfg                    config.Config
	updatedAt              time.Time
	revision               uint64
	activeBufferSize       int
	activeMediaConcurrency int
	repository             repository.RuntimeSettingsRepository
	notify                 func(context.Context)
	apply                  func(config.Config)
	testAdobeMint          func(context.Context, string) error
	testMuseBrowser        func(context.Context, string) error
	readEmailInventory     func(context.Context) ([]emailpool.Inventory, error)
}

func NewService(cfg config.Config, updatedAt time.Time, revision uint64, repository repository.RuntimeSettingsRepository, notify func(context.Context), apply func(config.Config)) *Service {
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	return &Service{cfg: cfg, updatedAt: updatedAt, revision: revision, activeBufferSize: cfg.Audit.BufferSize, activeMediaConcurrency: cfg.Provider.Web.MediaConcurrency, repository: repository, notify: notify, apply: apply}
}

// SetAdobeMintTester 注入 Adobe mint 服务测试：按提交时的方式向给定地址要一枚 token。
func (s *Service) SetAdobeMintTester(test func(context.Context, string) error) {
	s.testAdobeMint = test
}

// TestAdobeMint 按保存时的规则校验一个尚未保存的 mint 地址，再实际测试它，返回耗时。
func (s *Service) TestAdobeMint(ctx context.Context, base string) (time.Duration, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		return 0, fmt.Errorf("%w: mint 服务地址不能为空", ErrInvalidInput)
	}
	if err := config.ValidateServiceURL(base); err != nil {
		return 0, fmt.Errorf("%w: mint 服务地址无效: %v", ErrInvalidInput, err)
	}
	started := time.Now()
	if err := s.testAdobeMint(ctx, base); err != nil {
		return 0, err
	}
	return time.Since(started), nil
}

func (s *Service) SetEmailInventoryReader(read func(context.Context) ([]emailpool.Inventory, error)) {
	s.readEmailInventory = read
}

func (s *Service) EmailInventory(ctx context.Context) ([]emailpool.Inventory, error) {
	if s.readEmailInventory == nil {
		return nil, errors.New("邮箱资源统计未配置")
	}
	return s.readEmailInventory(ctx)
}

// SetMuseBrowserTester 注入 Muse 浏览器测试：连接给定的 DevTools 地址。
func (s *Service) SetMuseBrowserTester(test func(context.Context, string) error) {
	s.testMuseBrowser = test
}

// TestMuseBrowser 按保存时的规则校验一个尚未保存的浏览器地址，再实际连接它，返回耗时。
func (s *Service) TestMuseBrowser(ctx context.Context, base string) (time.Duration, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		return 0, fmt.Errorf("%w: 浏览器地址不能为空", ErrInvalidInput)
	}
	if err := config.ValidateServiceURL(base); err != nil {
		return 0, fmt.Errorf("%w: 浏览器地址无效: %v", ErrInvalidInput, err)
	}
	started := time.Now()
	if err := s.testMuseBrowser(ctx, base); err != nil {
		return 0, err
	}
	return time.Since(started), nil
}

// LoadPersisted 将数据库运行设置覆盖到代码默认配置，并执行完整边界校验。
func LoadPersisted(ctx context.Context, base config.Config, repository repository.RuntimeSettingsRepository) (config.Config, time.Time, uint64, error) {
	value, updatedAt, revision, found, err := repository.Get(ctx)
	if err != nil {
		return config.Config{}, time.Time{}, 0, err
	}
	if !found {
		return base, time.Time{}, 0, nil
	}
	// 持久化层使用强类型时长，避免数据库格式受 HTTP DTO 字符串影响。
	loaded := applyDomainConfig(base, value)
	if err := loaded.Validate(); err != nil {
		return config.Config{}, time.Time{}, 0, fmt.Errorf("校验运行设置: %w", err)
	}
	return loaded, updatedAt, revision, nil
}

// Get 返回当前生效的可编辑设置快照。
func (s *Service) Get() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshotLocked()
}

func (s *Service) MuseRuntime() MuseRuntime {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.museRuntimeLocked()
}

func (s *Service) museRuntimeLocked() MuseRuntime {
	muse := s.cfg.Provider.Muse
	if !muse.UseBrowser {
		return MuseRuntime{Mode: "protocol"}
	}
	return MuseRuntime{Mode: "browser", MaxPages: settingsdomain.NormalizeMuseMaxPages(muse.MaxPages)}
}

// PublicAPIBaseURL 返回运行设置、配置文件或内置默认值解析后的公开 API 根地址。
func (s *Service) PublicAPIBaseURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Frontend.EffectivePublicAPIBaseURL()
}

// Update 校验并持久化运行设置，再原子替换进程内配置。
func (s *Service) Update(ctx context.Context, expectedRevision uint64, input EditableConfig) (Snapshot, error) {
	return s.update(ctx, expectedRevision, func(current config.Config) (config.Config, error) {
		return mergeEditable(current, input)
	})
}

func (s *Service) update(ctx context.Context, expectedRevision uint64, change func(config.Config) (config.Config, error)) (Snapshot, error) {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()

	s.mu.RLock()
	current := s.cfg
	currentRevision := s.revision
	s.mu.RUnlock()
	if expectedRevision != currentRevision {
		return Snapshot{}, ErrConflict
	}
	next, err := change(current)
	if err != nil {
		return Snapshot{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	updatedAt, revision, err := s.repository.Save(ctx, toDomainConfig(next), currentRevision)
	if err != nil {
		if errors.Is(err, repository.ErrConflict) {
			return Snapshot{}, ErrConflict
		}
		return Snapshot{}, err
	}

	s.applyAndPublish(next, updatedAt, revision)
	result := s.Get()
	if s.notify != nil {
		s.notify(ctx)
	}
	return result, nil
}

// ReloadPersisted 在收到其他实例的变更通知后，从主数据库重载并应用运行设置。
func (s *Service) ReloadPersisted(ctx context.Context) error {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	value, updatedAt, revision, found, err := s.repository.Get(ctx)
	if err != nil || !found {
		return err
	}
	s.mu.RLock()
	current := s.cfg
	currentRevision := s.revision
	s.mu.RUnlock()
	if revision <= currentRevision {
		return nil
	}
	next := applyDomainConfig(current, value)
	if err := next.Validate(); err != nil {
		return fmt.Errorf("校验重载运行设置: %w", err)
	}
	s.applyAndPublish(next, updatedAt, revision)
	return nil
}

// 调用方已持有 updateMu。同步热更新完成后再发布新快照，回调期间允许读取旧版本。
func (s *Service) applyAndPublish(next config.Config, updatedAt time.Time, revision uint64) {
	if s.apply != nil {
		s.apply(next)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = next
	s.updatedAt = updatedAt
	s.revision = revision
}

func applyDomainConfig(base config.Config, value settingsdomain.Config) config.Config {
	base.Server.MaxConcurrentRequests = value.Server.MaxConcurrentRequests
	base.Provider.Build = config.BuildProviderConfig{
		BaseURL: value.ProviderBuild.BaseURL, FallbackBaseURL: config.NormalizeBuildFallbackBaseURL(value.ProviderBuild.FallbackBaseURL),
		ClientVersion: value.ProviderBuild.ClientVersion, ClientIdentifier: value.ProviderBuild.ClientIdentifier,
		TokenAuth: value.ProviderBuild.TokenAuth, UserAgent: value.ProviderBuild.UserAgent,
		ResponseHeaderTimeout: config.Duration(value.ProviderBuild.ResponseHeaderTimeout),
		StreamIdleTimeout:     config.Duration(value.ProviderBuild.StreamIdleTimeout),
	}
	base.Provider.Web = config.WebProviderConfig{
		BaseURL: value.ProviderWeb.BaseURL, QuotaTimeout: config.Duration(value.ProviderWeb.QuotaTimeout),
		ClearanceMode: value.ProviderWeb.ClearanceMode, FlareSolverrURL: value.ProviderWeb.FlareSolverrURL,
		ClearanceTimeout: config.Duration(value.ProviderWeb.ClearanceTimeout), ClearanceRefresh: config.Duration(value.ProviderWeb.ClearanceRefresh),
		ChatTimeout: config.Duration(value.ProviderWeb.ChatTimeout), StreamIdleTimeout: config.Duration(value.ProviderWeb.StreamIdleTimeout),
		ImageTimeout:     config.Duration(value.ProviderWeb.ImageTimeout),
		VideoTimeout:     config.Duration(value.ProviderWeb.VideoTimeout),
		MediaConcurrency: value.ProviderWeb.MediaConcurrency, AllowNSFW: value.ProviderWeb.AllowNSFW,
		FreeVideoDurationCap: settingsdomain.NormalizeWebFreeVideoDurationCap(value.ProviderWeb.FreeVideoDurationCap),
		RecoveryBackoffBase:  config.Duration(value.ProviderWeb.RecoveryBackoffBase), RecoveryBackoffMax: config.Duration(value.ProviderWeb.RecoveryBackoffMax),
	}
	base.Provider.Console = config.ConsoleProviderConfig{
		BaseURL: value.ProviderConsole.BaseURL, ChatTimeout: config.Duration(value.ProviderConsole.ChatTimeout),
		StreamIdleTimeout: config.Duration(value.ProviderConsole.StreamIdleTimeout),
	}
	base.Provider.ChatGPT = config.ChatGPTProviderConfig(value.ProviderChatGPT)
	base.Provider.Adobe = config.AdobeProviderConfig{SherlockMintAPI: value.ProviderAdobe.SherlockMintAPI, Timeout: config.Duration(value.ProviderAdobe.Timeout)}
	base.Provider.Muse.UseBrowser = value.ProviderMuse.UseBrowser
	base.Provider.Muse.BrowserURL = value.ProviderMuse.BrowserURL
	base.Provider.Muse.MaxPages = value.ProviderMuse.MaxPages
	// An absent section predates registration. Keep the deployment defaults,
	// including its limits; an explicit zero concurrency limit is meaningful.
	if reg := value.ProviderMuse.Registration; reg != nil {
		base.Provider.Muse.Registration = config.MuseRegistrationConfig{
			EmailProvider: reg.EmailProvider, OmniMailBaseURL: reg.OmniMailBaseURL,
			OmniMailEmail: reg.OmniMailEmail, OmniMailPassword: reg.OmniMailPassword,
			OmniMailDomain: reg.OmniMailDomain, ICloudForwardMailbox: reg.ICloudForwardMailbox,
			ICloudAccountID: reg.ICloudAccountID, InviteCodes: slices.Clone(reg.InviteCodes),
			DefaultLang: reg.DefaultLang, DefaultRegion: reg.DefaultRegion,
			OTPTimeout: config.Duration(reg.OTPTimeout), SessionTTL: config.Duration(reg.SessionTTL),
			MaxConcurrent: reg.MaxConcurrent, BatchMaxEmails: reg.BatchMaxEmails,
			GmailOAuthClientID: reg.GmailOAuthClientID, GmailOAuthClientSecret: reg.GmailOAuthClientSecret, GmailOAuthRedirectURI: reg.GmailOAuthRedirectURI,
			FalcoEnabled: reg.FalcoEnabled, CaaEnabled: reg.CaaEnabled,
		}
	}
	randomDelay := time.Duration(-1)
	if value.Batch.RandomDelay != nil {
		randomDelay = *value.Batch.RandomDelay
	}
	base.Batch = config.BatchConfig{
		ImportConcurrency: value.Batch.ImportConcurrency, ConversionConcurrency: value.Batch.ConversionConcurrency,
		SyncConcurrency: value.Batch.SyncConcurrency, RefreshConcurrency: value.Batch.RefreshConcurrency,
		RandomDelay: config.Duration(randomDelay),
	}
	if value.Media.MaxImageCount != 0 {
		base.Media.MaxImageCount = value.Media.MaxImageCount
	}
	base.Media.MaxImageBytes = value.Media.MaxImageBytes
	base.Media.MaxTotalBytes = value.Media.MaxTotalBytes
	base.Media.CleanupThresholdPercent = value.Media.CleanupThresholdPercent
	base.Media.CleanupInterval = config.Duration(value.Media.CleanupInterval)
	base.Frontend.PublicAPIBaseURLOverride = strings.TrimSpace(value.Frontend.PublicAPIBaseURL)
	// Routing and audit also hold settings only the YAML file sets; assign the
	// editable fields so those keep their values.
	routing := &base.Routing
	routing.StickyTTL, routing.CooldownBase = config.Duration(value.Routing.StickyTTL), config.Duration(value.Routing.CooldownBase)
	routing.CooldownMax, routing.CapacityWait = config.Duration(value.Routing.CooldownMax), config.Duration(value.Routing.CapacityWait)
	// Older snapshots have no image-specific waiting policy.
	if value.Routing.ImageCapacityWait != 0 {
		routing.ImageCapacityWait = config.Duration(value.Routing.ImageCapacityWait)
	}
	routing.MaxAttempts, routing.VideoMaxAttempts = value.Routing.MaxAttempts, value.Routing.VideoMaxAttempts
	// Old snapshots predate the image wait budget. Migrate only the legacy
	// default pair; explicit overrides and unlimited mode remain authoritative.
	if value.Routing.ImageCapacityWait == 0 && routing.MaxAttempts == 999 && routing.VideoMaxAttempts == 999 {
		routing.MaxAttempts, routing.VideoMaxAttempts = 5, 3
	}
	routing.MarkBuildChatDeniedAsReauth = value.Routing.MarkBuildChatDeniedAsReauth
	routing.PreferFreeBuild = value.Routing.PreferFreeBuild
	routing.AccountIsolatedConnections = value.Routing.AccountIsolatedConnections
	routing.SegmentedSelectorEnabled = value.Routing.SegmentedSelector.ActiveEnabled
	routing.SegmentedMinCandidates = value.Routing.SegmentedSelector.MinCandidates
	routing.SegmentedWindowSize = value.Routing.SegmentedSelector.WindowSize
	audit := &base.Audit
	audit.BufferSize, audit.BatchSize = value.Audit.BufferSize, value.Audit.BatchSize
	audit.CommitDelay = config.Duration(value.Audit.CommitDelay)
	audit.RetentionDays = value.Audit.RetentionDays
	base.ClientKeyDefaults = config.ClientKeyDefaultsConfig{
		RPMLimit: value.ClientKeyDefaults.RPMLimit, MaxConcurrent: value.ClientKeyDefaults.MaxConcurrent,
	}
	base.Accounts.AutoCleanReauthInterval = config.Duration(value.Accounts.AutoCleanReauthInterval)
	base.Accounts.AutoCleanReauthMinAge = config.Duration(value.Accounts.AutoCleanReauthMinAge)
	base.Accounts.AutoCleanReauthEnabled = value.Accounts.AutoCleanReauthEnabled
	base.Accounts.AutoCleanIncludeDisabled = value.Accounts.AutoCleanIncludeDisabled
	base.Accounts.MarkBuildForbiddenReauth = value.Accounts.MarkBuildForbiddenReauth
	base.Accounts.BuildForbiddenReauthCodes = append([]string(nil), value.Accounts.BuildForbiddenReauthCodes...)
	base.Accounts.ExcludeBuildBotFlaggedFromScheduling = value.Accounts.ExcludeBuildBotFlaggedFromScheduling
	base.QualityGuard.RequestRetry.AutoDisable = value.Accounts.AutoDisableDegradedAccounts
	base.Accounts.AutoDeleteConsoleUnlinked = value.Accounts.AutoDeleteConsoleUnlinked
	return base
}

func toDomainConfig(value config.Config) settingsdomain.Config {
	randomDelay := value.Batch.RandomDelay.Value()
	reg := value.Provider.Muse.Registration
	return settingsdomain.Config{
		Server: settingsdomain.ServerConfig{MaxConcurrentRequests: value.Server.MaxConcurrentRequests},
		ProviderBuild: settingsdomain.ProviderBuildConfig{
			BaseURL: value.Provider.Build.BaseURL, FallbackBaseURL: config.NormalizeBuildFallbackBaseURL(value.Provider.Build.FallbackBaseURL),
			ClientVersion: value.Provider.Build.ClientVersion, ClientIdentifier: value.Provider.Build.ClientIdentifier,
			TokenAuth: value.Provider.Build.TokenAuth, UserAgent: value.Provider.Build.UserAgent,
			ResponseHeaderTimeout: value.Provider.Build.ResponseHeaderTimeout.Value(),
			StreamIdleTimeout:     value.Provider.Build.StreamIdleTimeout.Value(),
		},
		ProviderWeb: settingsdomain.ProviderWebConfig{
			BaseURL: value.Provider.Web.BaseURL, QuotaTimeout: value.Provider.Web.QuotaTimeout.Value(),
			ClearanceMode: value.Provider.Web.ClearanceMode, FlareSolverrURL: value.Provider.Web.FlareSolverrURL,
			ClearanceTimeout: value.Provider.Web.ClearanceTimeout.Value(), ClearanceRefresh: value.Provider.Web.ClearanceRefresh.Value(),
			ChatTimeout: value.Provider.Web.ChatTimeout.Value(), StreamIdleTimeout: value.Provider.Web.StreamIdleTimeout.Value(),
			ImageTimeout:     value.Provider.Web.ImageTimeout.Value(),
			VideoTimeout:     value.Provider.Web.VideoTimeout.Value(),
			MediaConcurrency: value.Provider.Web.MediaConcurrency, AllowNSFW: value.Provider.Web.AllowNSFW,
			FreeVideoDurationCap: settingsdomain.NormalizeWebFreeVideoDurationCap(value.Provider.Web.FreeVideoDurationCap),
			RecoveryBackoffBase:  value.Provider.Web.RecoveryBackoffBase.Value(), RecoveryBackoffMax: value.Provider.Web.RecoveryBackoffMax.Value(),
		},
		ProviderConsole: settingsdomain.ProviderConsoleConfig{
			BaseURL: value.Provider.Console.BaseURL, ChatTimeout: value.Provider.Console.ChatTimeout.Value(),
			StreamIdleTimeout: value.Provider.Console.StreamIdleTimeout.Value(),
		},
		ProviderChatGPT: settingsdomain.ProviderChatGPTConfig(value.Provider.ChatGPT),
		ProviderAdobe:   settingsdomain.ProviderAdobeConfig{SherlockMintAPI: value.Provider.Adobe.SherlockMintAPI, Timeout: value.Provider.Adobe.Timeout.Value()},
		ProviderMuse: settingsdomain.ProviderMuseConfig{
			UseBrowser: value.Provider.Muse.UseBrowser, BrowserURL: value.Provider.Muse.BrowserURL, MaxPages: value.Provider.Muse.MaxPages,
			Registration: &settingsdomain.ProviderMuseRegistrationConfig{
				EmailProvider: reg.EmailProvider, OmniMailBaseURL: reg.OmniMailBaseURL,
				OmniMailEmail: reg.OmniMailEmail, OmniMailPassword: reg.OmniMailPassword,
				OmniMailDomain: reg.OmniMailDomain, ICloudForwardMailbox: reg.ICloudForwardMailbox,
				ICloudAccountID: reg.ICloudAccountID, InviteCodes: slices.Clone(reg.InviteCodes),
				DefaultLang: reg.DefaultLang, DefaultRegion: reg.DefaultRegion,
				OTPTimeout: reg.OTPTimeout.Value(), SessionTTL: reg.SessionTTL.Value(),
				MaxConcurrent: reg.MaxConcurrent, BatchMaxEmails: reg.BatchMaxEmails,
				GmailOAuthClientID: reg.GmailOAuthClientID, GmailOAuthClientSecret: reg.GmailOAuthClientSecret, GmailOAuthRedirectURI: reg.GmailOAuthRedirectURI,
				FalcoEnabled: reg.FalcoEnabled, CaaEnabled: reg.CaaEnabled,
			},
		},
		Batch: settingsdomain.BatchConfig{
			ImportConcurrency: value.Batch.ImportConcurrency, ConversionConcurrency: value.Batch.ConversionConcurrency,
			SyncConcurrency: value.Batch.SyncConcurrency, RefreshConcurrency: value.Batch.RefreshConcurrency,
			RandomDelay: &randomDelay,
		},
		Media: settingsdomain.MediaConfig{
			MaxImageCount: value.Media.MaxImageCount, MaxImageBytes: value.Media.MaxImageBytes, MaxTotalBytes: value.Media.MaxTotalBytes,
			CleanupThresholdPercent: value.Media.CleanupThresholdPercent, CleanupInterval: value.Media.CleanupInterval.Value(),
		},
		Frontend: settingsdomain.FrontendConfig{
			PublicAPIBaseURL: value.Frontend.PublicAPIBaseURLOverride,
		},
		Routing: settingsdomain.RoutingConfig{
			StickyTTL: value.Routing.StickyTTL.Value(), CooldownBase: value.Routing.CooldownBase.Value(),
			CooldownMax: value.Routing.CooldownMax.Value(), CapacityWait: value.Routing.CapacityWait.Value(), ImageCapacityWait: value.Routing.ImageCapacityWait.Value(), MaxAttempts: value.Routing.MaxAttempts, VideoMaxAttempts: value.Routing.VideoMaxAttempts,
			MarkBuildChatDeniedAsReauth: value.Routing.MarkBuildChatDeniedAsReauth,
			PreferFreeBuild:             value.Routing.PreferFreeBuild,
			AccountIsolatedConnections:  value.Routing.AccountIsolatedConnections,
			SegmentedSelector: settingsdomain.SegmentedSelectorConfig{
				ActiveEnabled: value.Routing.SegmentedSelectorEnabled,
				MinCandidates: value.Routing.SegmentedMinCandidates, WindowSize: value.Routing.SegmentedWindowSize,
			},
		},
		Audit: settingsdomain.AuditConfig{
			BufferSize: value.Audit.BufferSize, BatchSize: value.Audit.BatchSize, CommitDelay: value.Audit.CommitDelay.Value(),
			RetentionDays: value.Audit.RetentionDays,
		},
		ClientKeyDefaults: settingsdomain.ClientKeyDefaultsConfig{
			RPMLimit: value.ClientKeyDefaults.RPMLimit, MaxConcurrent: value.ClientKeyDefaults.MaxConcurrent,
		},
		Accounts: settingsdomain.AccountsConfig{
			AutoDisableDegradedAccounts:          value.QualityGuard.RequestRetry.AutoDisable,
			MarkBuildForbiddenReauth:             value.Accounts.MarkBuildForbiddenReauth,
			BuildForbiddenReauthCodes:            append([]string(nil), value.Accounts.BuildForbiddenReauthCodes...),
			ExcludeBuildBotFlaggedFromScheduling: value.Accounts.ExcludeBuildBotFlaggedFromScheduling,
			AutoDeleteConsoleUnlinked:            value.Accounts.AutoDeleteConsoleUnlinked,
			AutoCleanReauthEnabled:               value.Accounts.AutoCleanReauthEnabled,
			AutoCleanReauthInterval:              value.Accounts.AutoCleanReauthInterval.Value(),
			AutoCleanReauthMinAge:                value.Accounts.AutoCleanReauthMinAge.Value(),
			AutoCleanIncludeDisabled:             value.Accounts.AutoCleanIncludeDisabled,
		},
	}
}

func (s *Service) snapshotLocked() Snapshot {
	restartRequired := []string{}
	if s.cfg.Audit.BufferSize != s.activeBufferSize {
		restartRequired = append(restartRequired, "audit.bufferSize")
	}
	if s.cfg.Provider.Web.MediaConcurrency != s.activeMediaConcurrency {
		restartRequired = append(restartRequired, "providerWeb.mediaConcurrency")
	}
	return Snapshot{
		Config:      toEditable(s.cfg),
		MuseRuntime: s.museRuntimeLocked(),
		RecommendedProviderBuild: ProviderBuildRecommendation{
			ClientVersion: config.RecommendedBuildClientVersion,
			UserAgent:     config.RecommendedBuildUserAgent,
		},
		UpdatedAt: s.updatedAt, Revision: s.revision, RestartRequired: restartRequired,
	}
}

func mergeEditable(current config.Config, input EditableConfig) (config.Config, error) {
	if input.Audit.CommitDelayMS < 0 {
		return config.Config{}, errors.New("audit.commitDelayMS 不能为负数")
	}
	next := current
	next.Server.MaxConcurrentRequests = input.Server.MaxConcurrentRequests
	next.Provider.Build.BaseURL = strings.TrimSpace(input.ProviderBuild.BaseURL)
	next.Provider.Build.FallbackBaseURL = config.NormalizeBuildFallbackBaseURL(input.ProviderBuild.FallbackBaseURL)
	next.Provider.Build.ClientVersion = strings.TrimSpace(input.ProviderBuild.ClientVersion)
	next.Provider.Build.ClientIdentifier = strings.TrimSpace(input.ProviderBuild.ClientIdentifier)
	if tokenAuth := strings.TrimSpace(input.ProviderBuild.TokenAuth); tokenAuth != "" {
		next.Provider.Build.TokenAuth = tokenAuth
	}
	next.Provider.Build.UserAgent = strings.TrimSpace(input.ProviderBuild.UserAgent)
	next.Provider.Web.BaseURL = strings.TrimSpace(input.ProviderWeb.BaseURL)
	next.Provider.Web.ClearanceMode = strings.TrimSpace(input.ProviderWeb.ClearanceMode)
	next.Provider.Web.FlareSolverrURL = strings.TrimSpace(input.ProviderWeb.FlareSolverrURL)
	next.Provider.Web.MediaConcurrency = input.ProviderWeb.MediaConcurrency
	next.Provider.Web.AllowNSFW = input.ProviderWeb.AllowNSFW
	next.Provider.Web.FreeVideoDurationCap = settingsdomain.NormalizeWebFreeVideoDurationCap(input.ProviderWeb.FreeVideoDurationCap)
	next.Provider.Console.BaseURL = strings.TrimSpace(input.ProviderConsole.BaseURL)
	chatGPT := input.ProviderChatGPT
	chatGPT.ImageConversationModel = strings.TrimSpace(chatGPT.ImageConversationModel)
	chatGPT.DefaultImageModel = strings.TrimSpace(chatGPT.DefaultImageModel)
	next.Provider.ChatGPT = config.ChatGPTProviderConfig(chatGPT)
	next.Provider.Adobe.SherlockMintAPI = strings.TrimSpace(input.ProviderAdobe.SherlockMintAPI)
	next.Provider.Muse.UseBrowser = input.ProviderMuse.UseBrowser
	next.Provider.Muse.BrowserURL = strings.TrimSpace(input.ProviderMuse.BrowserURL)
	next.Provider.Muse.MaxPages = input.ProviderMuse.MaxPages
	if in := input.ProviderMuse.Registration; in != (ProviderMuseRegistrationConfig{}) {
		reg := config.MuseRegistrationConfig{
			EmailProvider:  strings.ToLower(strings.TrimSpace(in.EmailProvider)),
			OmniMailDomain: strings.TrimSpace(in.OmniMailDomain), ICloudForwardMailbox: strings.TrimSpace(in.ICloudForwardMailbox),
			ICloudAccountID: strings.TrimSpace(in.ICloudAccountID), DefaultLang: strings.TrimSpace(in.DefaultLang),
			DefaultRegion: strings.TrimSpace(in.DefaultRegion), MaxConcurrent: in.MaxConcurrent,
			BatchMaxEmails: in.BatchMaxEmails,
			FalcoEnabled:   in.FalcoEnabled, CaaEnabled: in.CaaEnabled,
		}
		previous := current.Provider.Muse.Registration
		if err := setOmniMail(&reg, previous, MuseCredentialEdit{Identity: in.OmniMailEmail, Endpoint: in.OmniMailBaseURL, Secret: in.OmniMailPassword, ClearSecret: in.ClearOmniMailPassword}); err != nil {
			return config.Config{}, err
		}
		if err := setGmailClient(&reg, previous, MuseCredentialEdit{Identity: in.GmailOAuthClientID, Endpoint: in.GmailOAuthRedirectURI, Secret: in.GmailOAuthClientSecret, ClearSecret: in.ClearGmailOAuthClientSecret}); err != nil {
			return config.Config{}, err
		}
		seen := map[string]bool{}
		for _, line := range strings.FieldsFunc(in.InviteCodes, func(r rune) bool { return r == '\n' || r == '\r' || r == ',' || r == ';' || r == ' ' || r == '\t' }) {
			code := strings.TrimSpace(line)
			if code != "" && !seen[code] {
				seen[code] = true
				reg.InviteCodes = append(reg.InviteCodes, code)
			}
		}
		next.Provider.Muse.Registration = reg
	}
	next.Batch = config.BatchConfig{
		ImportConcurrency: input.Batch.ImportConcurrency, ConversionConcurrency: input.Batch.ConversionConcurrency,
		SyncConcurrency: input.Batch.SyncConcurrency, RefreshConcurrency: input.Batch.RefreshConcurrency,
	}
	if input.Media.MaxImageCount != 0 {
		next.Media.MaxImageCount = input.Media.MaxImageCount
	}
	next.Media.MaxImageBytes = input.Media.MaxImageBytes
	next.Media.MaxTotalBytes = input.Media.MaxTotalBytes
	next.Media.CleanupThresholdPercent = input.Media.CleanupThresholdPercent
	next.Frontend.PublicAPIBaseURLOverride = strings.TrimSpace(input.Frontend.PublicAPIBaseURL)
	next.Routing.MaxAttempts = input.Routing.MaxAttempts
	next.Routing.VideoMaxAttempts = input.Routing.VideoMaxAttempts
	next.Routing.PreferFreeBuild = input.Routing.PreferFreeBuild
	next.Routing.AccountIsolatedConnections = input.Routing.AccountIsolatedConnections
	next.Routing.SegmentedSelectorEnabled = input.Routing.SegmentedSelector.Enabled
	next.Routing.SegmentedMinCandidates = input.Routing.SegmentedSelector.MinCandidates
	next.Routing.SegmentedWindowSize = input.Routing.SegmentedSelector.WindowSize
	next.Routing.MarkBuildChatDeniedAsReauth = input.Routing.MarkBuildChatDeniedAsReauth
	next.Audit.BufferSize = input.Audit.BufferSize
	next.Audit.BatchSize = input.Audit.BatchSize
	next.Audit.CommitDelay = config.Duration(time.Duration(input.Audit.CommitDelayMS) * time.Millisecond)
	next.Audit.RetentionDays = input.Audit.RetentionDays
	next.ClientKeyDefaults.RPMLimit = input.ClientKeyDefaults.RPMLimit
	next.ClientKeyDefaults.MaxConcurrent = input.ClientKeyDefaults.MaxConcurrent
	next.QualityGuard.RequestRetry.AutoDisable = input.Accounts.AutoDisableDegradedAccounts
	next.Accounts.MarkBuildForbiddenReauth = input.Accounts.MarkBuildForbiddenReauth
	next.Accounts.BuildForbiddenReauthCodes = normalizeForbiddenCodes(input.Accounts.BuildForbiddenReauthCodes)
	next.Accounts.ExcludeBuildBotFlaggedFromScheduling = input.Accounts.ExcludeBuildBotFlaggedFromScheduling
	next.Accounts.AutoDeleteConsoleUnlinked = input.Accounts.AutoDeleteConsoleUnlinked
	next.Accounts.AutoCleanReauthEnabled = input.Accounts.AutoCleanReauthEnabled
	next.Accounts.AutoCleanIncludeDisabled = input.Accounts.AutoCleanIncludeDisabled

	type durationInput struct {
		path   string
		value  string
		target *config.Duration
	}
	durations := []durationInput{
		{"routing.stickyTTL", input.Routing.StickyTTL, &next.Routing.StickyTTL},
		{"routing.cooldownBase", input.Routing.CooldownBase, &next.Routing.CooldownBase},
		{"routing.cooldownMax", input.Routing.CooldownMax, &next.Routing.CooldownMax},
		{"routing.capacityWait", input.Routing.CapacityWait, &next.Routing.CapacityWait},
		{"providerWeb.quotaTimeout", input.ProviderWeb.QuotaTimeout, &next.Provider.Web.QuotaTimeout},
		{"providerWeb.chatTimeout", input.ProviderWeb.ChatTimeout, &next.Provider.Web.ChatTimeout},
		{"providerWeb.imageTimeout", input.ProviderWeb.ImageTimeout, &next.Provider.Web.ImageTimeout},
		{"providerWeb.videoTimeout", input.ProviderWeb.VideoTimeout, &next.Provider.Web.VideoTimeout},
		{"providerWeb.recoveryBackoffBase", input.ProviderWeb.RecoveryBackoffBase, &next.Provider.Web.RecoveryBackoffBase},
		{"providerWeb.recoveryBackoffMax", input.ProviderWeb.RecoveryBackoffMax, &next.Provider.Web.RecoveryBackoffMax},
		{"providerConsole.chatTimeout", input.ProviderConsole.ChatTimeout, &next.Provider.Console.ChatTimeout},
		{"providerAdobe.timeout", input.ProviderAdobe.Timeout, &next.Provider.Adobe.Timeout},
		{"media.cleanupInterval", input.Media.CleanupInterval, &next.Media.CleanupInterval},
		{"batch.randomDelay", input.Batch.RandomDelay, &next.Batch.RandomDelay},
		{"providerBuild.responseHeaderTimeout", input.ProviderBuild.ResponseHeaderTimeout, &next.Provider.Build.ResponseHeaderTimeout},
		{"providerBuild.streamIdleTimeout", input.ProviderBuild.StreamIdleTimeout, &next.Provider.Build.StreamIdleTimeout},
		{"providerWeb.streamIdleTimeout", input.ProviderWeb.StreamIdleTimeout, &next.Provider.Web.StreamIdleTimeout},
		{"providerConsole.streamIdleTimeout", input.ProviderConsole.StreamIdleTimeout, &next.Provider.Console.StreamIdleTimeout},
		{"providerWeb.clearanceTimeout", input.ProviderWeb.ClearanceTimeout, &next.Provider.Web.ClearanceTimeout},
		{"providerWeb.clearanceRefresh", input.ProviderWeb.ClearanceRefresh, &next.Provider.Web.ClearanceRefresh},
		{"accounts.autoCleanReauthInterval", input.Accounts.AutoCleanReauthInterval, &next.Accounts.AutoCleanReauthInterval},
		{"accounts.autoCleanReauthMinAge", input.Accounts.AutoCleanReauthMinAge, &next.Accounts.AutoCleanReauthMinAge},
	}
	if input.Routing.ImageCapacityWait != "" {
		durations = append(durations, durationInput{"routing.imageCapacityWait", input.Routing.ImageCapacityWait, &next.Routing.ImageCapacityWait})
	}
	if v := strings.TrimSpace(input.ProviderMuse.Registration.OTPTimeout); v != "" {
		durations = append(durations, durationInput{"providerMuse.registration.otpTimeout", v, &next.Provider.Muse.Registration.OTPTimeout})
	}
	if v := strings.TrimSpace(input.ProviderMuse.Registration.SessionTTL); v != "" {
		durations = append(durations, durationInput{"providerMuse.registration.sessionTTL", v, &next.Provider.Muse.Registration.SessionTTL})
	}
	for _, item := range durations {
		value, err := time.ParseDuration(strings.TrimSpace(item.value))
		if err != nil {
			return config.Config{}, fmt.Errorf("%s 必须是有效时长", item.path)
		}
		*item.target = config.Duration(value)
	}
	// Enforce the relationship only for new writes. Persisted settings from an
	// older version remain loadable during rolling upgrades, while an admin can
	// no longer save an idle deadline shadowed by a shorter absolute timeout.
	if next.Provider.Web.StreamIdleTimeout.Value() > next.Provider.Web.ChatTimeout.Value() {
		return config.Config{}, errors.New("providerWeb.streamIdleTimeout 不能超过 providerWeb.chatTimeout")
	}
	if next.Provider.Console.StreamIdleTimeout.Value() > next.Provider.Console.ChatTimeout.Value() {
		return config.Config{}, errors.New("providerConsole.streamIdleTimeout 不能超过 providerConsole.chatTimeout")
	}
	if err := next.Validate(); err != nil {
		return config.Config{}, err
	}
	return next, nil
}

func toEditable(cfg config.Config) EditableConfig {
	reg := cfg.Provider.Muse.Registration
	if reg.OTPTimeout == 0 {
		reg.OTPTimeout = config.Duration(settingsdomain.DefaultMuseOTPTimeout)
	}
	if reg.SessionTTL == 0 {
		reg.SessionTTL = config.Duration(settingsdomain.DefaultMuseSessionTTL)
	}
	reg.EmailProvider = settingsdomain.NormalizeMuseEmailProvider(reg.EmailProvider)
	if reg.EmailProvider == "" {
		reg.EmailProvider = "manual"
	}
	return EditableConfig{
		Server: ServerConfig{MaxConcurrentRequests: cfg.Server.MaxConcurrentRequests},
		ProviderBuild: ProviderBuildConfig{
			BaseURL: cfg.Provider.Build.BaseURL, FallbackBaseURL: config.NormalizeBuildFallbackBaseURL(cfg.Provider.Build.FallbackBaseURL),
			ClientVersion: cfg.Provider.Build.ClientVersion, ClientIdentifier: cfg.Provider.Build.ClientIdentifier,
			TokenAuth: cfg.Provider.Build.TokenAuth, UserAgent: cfg.Provider.Build.UserAgent,
			ResponseHeaderTimeout: cfg.Provider.Build.ResponseHeaderTimeout.String(),
			StreamIdleTimeout:     cfg.Provider.Build.StreamIdleTimeout.String(),
		},
		ProviderWeb: ProviderWebConfig{
			BaseURL: cfg.Provider.Web.BaseURL, QuotaTimeout: cfg.Provider.Web.QuotaTimeout.String(),
			ClearanceMode: cfg.Provider.Web.ClearanceMode, FlareSolverrURL: cfg.Provider.Web.FlareSolverrURL,
			ClearanceTimeout: cfg.Provider.Web.ClearanceTimeout.String(), ClearanceRefresh: cfg.Provider.Web.ClearanceRefresh.String(),
			ChatTimeout: cfg.Provider.Web.ChatTimeout.String(), StreamIdleTimeout: cfg.Provider.Web.StreamIdleTimeout.String(),
			ImageTimeout:     cfg.Provider.Web.ImageTimeout.String(),
			VideoTimeout:     cfg.Provider.Web.VideoTimeout.String(),
			MediaConcurrency: cfg.Provider.Web.MediaConcurrency, AllowNSFW: cfg.Provider.Web.AllowNSFW,
			FreeVideoDurationCap: settingsdomain.NormalizeWebFreeVideoDurationCap(cfg.Provider.Web.FreeVideoDurationCap),
			RecoveryBackoffBase:  cfg.Provider.Web.RecoveryBackoffBase.String(), RecoveryBackoffMax: cfg.Provider.Web.RecoveryBackoffMax.String(),
		},
		ProviderConsole: ProviderConsoleConfig{
			BaseURL: cfg.Provider.Console.BaseURL, ChatTimeout: cfg.Provider.Console.ChatTimeout.String(),
			StreamIdleTimeout: cfg.Provider.Console.StreamIdleTimeout.String(),
		},
		ProviderChatGPT: ProviderChatGPTConfig(cfg.Provider.ChatGPT),
		ProviderAdobe:   ProviderAdobeConfig{SherlockMintAPI: cfg.Provider.Adobe.SherlockMintAPI, Timeout: cfg.Provider.Adobe.Timeout.String()},
		ProviderMuse: ProviderMuseConfig{
			UseBrowser: cfg.Provider.Muse.UseBrowser, BrowserURL: cfg.Provider.Muse.BrowserURL, MaxPages: cfg.Provider.Muse.MaxPages,
			Registration: ProviderMuseRegistrationConfig{
				EmailProvider: reg.EmailProvider, OmniMailBaseURL: reg.OmniMailBaseURL,
				OmniMailEmail: reg.OmniMailEmail, OmniMailPasswordConfigured: reg.OmniMailPassword != "",
				OmniMailDomain: reg.OmniMailDomain, ICloudForwardMailbox: reg.ICloudForwardMailbox,
				ICloudAccountID: reg.ICloudAccountID, InviteCodes: strings.Join(reg.InviteCodes, "\n"),
				DefaultLang: reg.DefaultLang, DefaultRegion: reg.DefaultRegion,
				OTPTimeout: reg.OTPTimeout.String(), SessionTTL: reg.SessionTTL.String(),
				MaxConcurrent: reg.MaxConcurrent, BatchMaxEmails: reg.BatchMaxEmails,
				GmailOAuthClientID: reg.GmailOAuthClientID, GmailOAuthClientSecretConfigured: reg.GmailOAuthClientSecret != "", GmailOAuthRedirectURI: reg.GmailOAuthRedirectURI,
				FalcoEnabled: reg.FalcoEnabled, CaaEnabled: reg.CaaEnabled,
			},
		},
		Batch: BatchConfig{
			ImportConcurrency: cfg.Batch.ImportConcurrency, ConversionConcurrency: cfg.Batch.ConversionConcurrency,
			SyncConcurrency: cfg.Batch.SyncConcurrency, RefreshConcurrency: cfg.Batch.RefreshConcurrency,
			RandomDelay: cfg.Batch.RandomDelay.String(),
		},
		Media: MediaConfig{
			MaxImageCount: cfg.Media.MaxImageCount, MaxImageBytes: cfg.Media.MaxImageBytes, MaxTotalBytes: cfg.Media.MaxTotalBytes,
			CleanupThresholdPercent: cfg.Media.CleanupThresholdPercent, CleanupInterval: cfg.Media.CleanupInterval.String(),
		},
		Frontend: FrontendConfig{
			PublicAPIBaseURL: cfg.Frontend.PublicAPIBaseURLOverride,
		},
		Routing: RoutingConfig{
			StickyTTL: cfg.Routing.StickyTTL.String(), CooldownBase: cfg.Routing.CooldownBase.String(),
			CooldownMax: cfg.Routing.CooldownMax.String(), CapacityWait: cfg.Routing.CapacityWait.String(), ImageCapacityWait: cfg.Routing.ImageCapacityWait.String(), MaxAttempts: cfg.Routing.MaxAttempts, VideoMaxAttempts: cfg.Routing.VideoMaxAttempts,
			MarkBuildChatDeniedAsReauth: cfg.Routing.MarkBuildChatDeniedAsReauth,
			PreferFreeBuild:             cfg.Routing.PreferFreeBuild,
			AccountIsolatedConnections:  cfg.Routing.AccountIsolatedConnections,
			SegmentedSelector: SegmentedSelectorConfig{
				Enabled: cfg.Routing.SegmentedSelectorEnabled, MinCandidates: cfg.Routing.SegmentedMinCandidates,
				WindowSize: cfg.Routing.SegmentedWindowSize,
			},
		},
		Audit: AuditConfig{
			BufferSize: cfg.Audit.BufferSize, BatchSize: cfg.Audit.BatchSize, CommitDelayMS: int(cfg.Audit.CommitDelay.Value() / time.Millisecond),
			RetentionDays: cfg.Audit.RetentionDays,
		},
		ClientKeyDefaults: ClientKeyDefaultsConfig{RPMLimit: cfg.ClientKeyDefaults.RPMLimit, MaxConcurrent: cfg.ClientKeyDefaults.MaxConcurrent},
		Accounts: AccountsConfig{
			AutoDisableDegradedAccounts:          cfg.QualityGuard.RequestRetry.AutoDisable,
			MarkBuildForbiddenReauth:             cfg.Accounts.MarkBuildForbiddenReauth,
			BuildForbiddenReauthCodes:            append([]string(nil), cfg.Accounts.BuildForbiddenReauthCodes...),
			ExcludeBuildBotFlaggedFromScheduling: cfg.Accounts.ExcludeBuildBotFlaggedFromScheduling,
			AutoDeleteConsoleUnlinked:            cfg.Accounts.AutoDeleteConsoleUnlinked,
			AutoCleanReauthEnabled:               cfg.Accounts.AutoCleanReauthEnabled,
			AutoCleanReauthInterval:              cfg.Accounts.AutoCleanReauthInterval.String(),
			AutoCleanReauthMinAge:                cfg.Accounts.AutoCleanReauthMinAge.String(),
			AutoCleanIncludeDisabled:             cfg.Accounts.AutoCleanIncludeDisabled,
		},
	}
}

func normalizeForbiddenCodes(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		code := strings.ToLower(strings.TrimSpace(value))
		if code == "" {
			continue
		}
		if _, exists := seen[code]; exists {
			continue
		}
		seen[code] = struct{}{}
		result = append(result, code)
	}
	return result
}
