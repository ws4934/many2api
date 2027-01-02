// Package chatgptreg orchestrates protocol-only ChatGPT account registration.
package chatgptreg

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	egressdomain "github.com/chenyme/grok2api/backend/internal/domain/egress"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/provider/chatgpt/browserprofile"
	chatgptregister "github.com/chenyme/grok2api/backend/internal/infra/provider/chatgpt/register"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

var ErrSessionNotFound = errors.New("ChatGPT 注册会话不存在或已过期")

type Config struct {
	EmailProvider                     string
	OmniMailBaseURL                   string
	OmniMailEmail                     string
	OmniMailPassword                  string
	OmniMailDomain                    string
	ICloudForward                     string
	ICloudAccountID                   string
	OTPTimeout                        time.Duration
	SessionTTL                        time.Duration
	MaxConcurrent                     int
	AutoReplenish                     bool
	AutoReplenishTarget               int
	AutoReplenishBatchSize            int
	AutoReplenishInterval             time.Duration
	AutoReplenishEmailProvider        string
	AutoReplenishProxyProfileID       uint64
	AutoReplenishDomain               string
	AutoReplenishLoginExisting        bool
	AutoReplenishBasis                string
	AutoReplenishTargetImageQuota     int
	AutoReplenishImageQuotaPerAccount int
}

type StartInput struct {
	EmailProvider  string `json:"emailProvider"`
	Email          string `json:"email,omitempty"`
	Domain         string `json:"domain,omitempty"`
	Mailbox        string `json:"mailbox,omitempty"`
	ProxyProfileID uint64 `json:"proxyProfileId,string,omitempty"`
	FirstName      string `json:"firstName,omitempty"`
	LastName       string `json:"lastName,omitempty"`
	BirthDate      string `json:"birthDate,omitempty"`
	DeviceID       string `json:"deviceId,omitempty"`
	LoginExisting  bool   `json:"loginExisting,omitempty"`
	Count          int    `json:"count,omitempty"`
}

// ReloginInput asks the service to refresh an existing ChatGPT account's
// credentials through the email OTP login flow. No new account is created.
type ReloginInput struct {
	AccountID      uint64 `json:"accountId,string"`
	EmailProvider  string `json:"emailProvider"`
	ProxyProfileID uint64 `json:"proxyProfileId,string,omitempty"`
}

type reloginTarget struct {
	accountID uint64
	sourceKey string
	userID    string
}

type View struct {
	ID            string    `json:"id"`
	State         string    `json:"state"`
	Step          string    `json:"step"`
	Email         string    `json:"email,omitempty"`
	EmailProvider string    `json:"emailProvider,omitempty"`
	BatchID       string    `json:"batchId,omitempty"`
	BatchIndex    int       `json:"batchIndex,omitempty"`
	AccountID     uint64    `json:"accountId,omitempty"`
	UserID        string    `json:"userId,omitempty"`
	Plan          string    `json:"plan,omitempty"`
	Error         string    `json:"error,omitempty"`
	Logs          []string  `json:"logs"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

type session struct {
	mu            sync.Mutex
	id            string
	adminID       uint64
	state         string
	step          string
	email         string
	emailProvider string
	batchID       string
	batchIndex    int
	accountID     uint64
	userID        string
	plan          string
	errText       string
	logs          []string
	createdAt     time.Time
	updatedAt     time.Time
	cancel        context.CancelFunc
	otpCh         chan string
	password      string
	onChange      func()
	onCheckpoint  func()
}

type Service struct {
	registrar *chatgptregister.Registrar
	pool      repository.EmailPoolRepository
	profiles  repository.EgressProxyProfileRepository
	accounts  *accountapp.Service
	egress    *infraegress.Manager
	cfg       Config
	logger    *slog.Logger

	mu       sync.Mutex
	sessions map[string]*session
	batches  map[string]*batch
	active   int

	autoMu       sync.Mutex
	auto         AutoReplenishSettings
	autoStatus   AutoReplenishStatus
	settingsRepo repository.ChatGPTRegistrationSettingsRepository
	tasks        repository.ChatGPTTaskStore

	taskMu            sync.Mutex
	taskFlushMu       sync.Mutex
	taskPending       map[string]View
	taskWake          chan struct{}
	taskWriterRunning atomic.Bool
}

func NewService(registrar *chatgptregister.Registrar, pool repository.EmailPoolRepository, profiles repository.EgressProxyProfileRepository, accounts *accountapp.Service, egress *infraegress.Manager, cfg Config) *Service {
	cfg = normalizeConfig(cfg)
	svc := &Service{
		registrar: registrar, pool: pool, profiles: profiles, accounts: accounts, egress: egress, cfg: cfg,
		logger: slog.Default(), sessions: map[string]*session{}, batches: map[string]*batch{},
		taskPending: map[string]View{}, taskWake: make(chan struct{}, 1),
	}
	svc.auto = normalizeAutoReplenish(AutoReplenishSettings{
		Enabled: cfg.AutoReplenish, TargetAvailable: cfg.AutoReplenishTarget,
		BatchSize: cfg.AutoReplenishBatchSize, IntervalSeconds: int(cfg.AutoReplenishInterval.Seconds()),
		EmailProvider: cfg.AutoReplenishEmailProvider, ProxyProfileID: cfg.AutoReplenishProxyProfileID,
		Domain: cfg.AutoReplenishDomain, LoginExisting: cfg.AutoReplenishLoginExisting,
		Basis: cfg.AutoReplenishBasis, TargetImageQuota: cfg.AutoReplenishTargetImageQuota,
		ImageQuotaPerAccount: cfg.AutoReplenishImageQuotaPerAccount,
	}, cfg)
	return svc
}

func (s *Service) SetLogger(logger *slog.Logger) {
	if logger != nil {
		s.logger = logger
	}
}

// AttachSettingsRepository wires durable auto-replenish settings and loads the
// persisted snapshot when one exists. A nil repository keeps memory-only
// behavior for unit tests and standalone service construction.
func (s *Service) AttachSettingsRepository(ctx context.Context, repo repository.ChatGPTRegistrationSettingsRepository) error {
	s.autoMu.Lock()
	s.settingsRepo = repo
	s.autoMu.Unlock()
	if repo == nil {
		return nil
	}
	saved, found, err := repo.Get(ctx)
	if err != nil {
		return fmt.Errorf("读取 ChatGPT 自动补号设置失败: %w", err)
	}
	if !found {
		return nil
	}
	settings := normalizeAutoReplenish(AutoReplenishSettings{
		Enabled: saved.Enabled, TargetAvailable: saved.TargetAvailable, BatchSize: saved.BatchSize,
		IntervalSeconds: saved.IntervalSeconds, EmailProvider: saved.EmailProvider,
		ProxyProfileID: saved.ProxyProfileID, Domain: saved.Domain, LoginExisting: saved.LoginExisting,
		Basis: saved.Basis, TargetImageQuota: saved.TargetImageQuota, ImageQuotaPerAccount: saved.ImageQuotaPerAccount,
	}, s.cfg)
	s.autoMu.Lock()
	s.auto = settings
	s.autoMu.Unlock()
	return nil
}

func normalizeConfig(cfg Config) Config {
	if cfg.OTPTimeout <= 0 {
		cfg.OTPTimeout = 10 * time.Minute
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = time.Hour
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = 2
	}
	cfg.EmailProvider = strings.ToLower(strings.TrimSpace(cfg.EmailProvider))
	if cfg.EmailProvider == "" {
		if cfg.OmniMailBaseURL != "" && cfg.OmniMailEmail != "" && cfg.OmniMailPassword != "" {
			cfg.EmailProvider = "omnimail"
		} else {
			cfg.EmailProvider = "manual"
		}
	}
	return cfg
}

func (s *Service) Options() map[string]any {
	providers := []string{"omnimail", "icloud", "manual"}
	return map[string]any{
		"emailProviders":       providers,
		"defaultEmailProvider": s.cfg.EmailProvider,
		"omniMailConfigured":   s.cfg.OmniMailBaseURL != "" && s.cfg.OmniMailEmail != "" && s.cfg.OmniMailPassword != "",
		"iCloudConfigured":     s.cfg.ICloudForward != "" && s.cfg.OmniMailBaseURL != "" && s.cfg.OmniMailEmail != "" && s.cfg.OmniMailPassword != "",
		"otpTimeoutSeconds":    int(s.cfg.OTPTimeout.Seconds()),
		"sessionTTLSeconds":    int(s.cfg.SessionTTL.Seconds()),
		"maxConcurrent":        s.cfg.MaxConcurrent,
	}
}

func (s *Service) validateStart(ctx context.Context, input StartInput) (string, string, error) {
	selection := strings.ToLower(strings.TrimSpace(input.EmailProvider))
	if selection == "" {
		selection = s.cfg.EmailProvider
	}
	if selection != "omnimail" && selection != "icloud" && selection != "manual" {
		return "", "", fmt.Errorf("不支持的邮箱类型")
	}
	var encryptedProxy string
	if input.ProxyProfileID != 0 {
		if s.profiles == nil {
			return "", "", fmt.Errorf("代理地址库不可用")
		}
		profile, err := s.profiles.GetEgressProxyProfile(ctx, input.ProxyProfileID)
		if err != nil {
			return "", "", fmt.Errorf("所选代理不存在或无法读取")
		}
		encryptedProxy = profile.EncryptedProxyURL
	}
	if strings.TrimSpace(input.Email) == "" && selection == "manual" {
		return "", "", fmt.Errorf("手动邮箱需要填写邮箱地址")
	}
	return selection, encryptedProxy, nil
}

func (s *Service) Start(ctx context.Context, adminID uint64, input StartInput) (View, error) {
	return s.start(ctx, adminID, input, nil)
}

// StartRelogin refreshes an existing ChatGPT account with email OTP login.
func (s *Service) StartRelogin(ctx context.Context, adminID uint64, input ReloginInput) (View, error) {
	if input.AccountID == 0 {
		return View{}, errors.New("缺少账号 ID")
	}
	if s.accounts == nil {
		return View{}, errors.New("账号服务不可用")
	}
	view, err := s.accounts.Get(ctx, input.AccountID)
	if err != nil {
		return View{}, fmt.Errorf("读取账号失败: %w", err)
	}
	if view.Credential.Provider != accountdomain.ProviderChatGPT {
		return View{}, errors.New("只能重新登录 ChatGPT 账号")
	}
	email := strings.TrimSpace(view.Credential.Email)
	if email == "" {
		return View{}, errors.New("该账号没有邮箱地址，无法通过邮箱验证码重新登录")
	}
	selection := strings.ToLower(strings.TrimSpace(input.EmailProvider))
	if selection == "" {
		selection = s.defaultReloginEmailProvider(email)
	}
	target := &reloginTarget{
		accountID: input.AccountID, sourceKey: strings.TrimSpace(view.Credential.SourceKey),
		userID: strings.TrimSpace(view.Credential.UserID),
	}
	return s.start(ctx, adminID, StartInput{
		Email: email, EmailProvider: selection, ProxyProfileID: input.ProxyProfileID, LoginExisting: true,
	}, target)
}

func (s *Service) defaultReloginEmailProvider(email string) string {
	omniConfigured := strings.TrimSpace(s.cfg.OmniMailBaseURL) != "" && strings.TrimSpace(s.cfg.OmniMailEmail) != "" && strings.TrimSpace(s.cfg.OmniMailPassword) != ""
	lower := strings.ToLower(strings.TrimSpace(email))
	if strings.HasSuffix(lower, "@icloud.com") {
		if omniConfigured && strings.TrimSpace(s.cfg.ICloudForward) != "" {
			return "icloud"
		}
		return "manual"
	}
	if !omniConfigured {
		return "manual"
	}
	if at := strings.LastIndex(lower, "@"); at >= 0 && isPublicMailDomain(lower[at+1:]) {
		return "manual"
	}
	return "omnimail"
}

func isPublicMailDomain(domain string) bool {
	switch domain {
	case "gmail.com", "googlemail.com", "outlook.com", "hotmail.com", "live.com", "msn.com",
		"yahoo.com", "proton.me", "protonmail.com", "me.com", "mac.com",
		"qq.com", "163.com", "126.com", "foxmail.com":
		return true
	}
	return false
}

func (s *Service) start(ctx context.Context, adminID uint64, input StartInput, relogin *reloginTarget) (View, error) {
	selection, encryptedProxy, err := s.validateStart(ctx, input)
	if err != nil {
		return View{}, err
	}
	s.mu.Lock()
	s.pruneLocked(time.Now().UTC())
	if s.active >= s.cfg.MaxConcurrent {
		s.mu.Unlock()
		return View{}, fmt.Errorf("当前同时进行的注册任务已达到上限")
	}
	id := uuid.NewString()
	sess := &session{
		id: id, adminID: adminID, state: "starting", step: "准备任务", email: strings.TrimSpace(input.Email), emailProvider: selection,
		createdAt: time.Now().UTC(), updatedAt: time.Now().UTC(), otpCh: make(chan string, 1),
	}
	s.sessions[id] = sess
	s.active++
	s.mu.Unlock()
	sess.onChange = func() { s.persistSession(sess) }
	sess.onCheckpoint = func() { s.persistSessionSync(sess) }
	runCtx, cancel := context.WithTimeout(context.Background(), maxDuration(s.cfg.SessionTTL, 15*time.Minute))
	sess.mu.Lock()
	sess.cancel = cancel
	sess.mu.Unlock()
	s.persistSessionSync(sess)
	go s.run(runCtx, sess, selection, input, encryptedProxy, relogin)
	return sess.view(), nil
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

func (s *Service) Get(id string) (View, error) {
	s.mu.Lock()
	s.pruneLocked(time.Now().UTC())
	sess := s.sessions[id]
	store := s.tasks
	s.mu.Unlock()
	if sess == nil {
		if store != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			record, found, err := store.Get(ctx, id)
			cancel()
			if err != nil {
				return View{}, err
			}
			if found {
				return viewFromTaskRecord(record), nil
			}
		}
		return View{}, ErrSessionNotFound
	}
	return sess.view(), nil
}

func (s *Service) List() []View {
	s.mu.Lock()
	s.pruneLocked(time.Now().UTC())
	values := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		values = append(values, sess)
	}
	store := s.tasks
	s.mu.Unlock()
	out := make([]View, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, sess := range values {
		view := sess.view()
		seen[view.ID] = true
		out = append(out, view)
	}
	if store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		records, err := store.List(ctx, 200)
		cancel()
		if err == nil {
			for _, record := range records {
				if !seen[record.ID] {
					out = append(out, viewFromTaskRecord(record))
				}
			}
		}
	}
	// Keep newest first.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].CreatedAt.After(out[j-1].CreatedAt); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func (s *Service) pruneLocked(now time.Time) {
	ttl := maxDuration(s.cfg.SessionTTL, 15*time.Minute) + time.Hour
	for id, sess := range s.sessions {
		sess.mu.Lock()
		terminal := sess.state == "done" || sess.state == "failed" || sess.state == "cancelled"
		expired := now.Sub(sess.createdAt) > ttl
		sess.mu.Unlock()
		if terminal && expired {
			delete(s.sessions, id)
		}
	}
	for id, b := range s.batches {
		b.mu.Lock()
		finished := b.cancelled || len(b.sessionIDs) >= b.total
		updated := b.updatedAt
		b.mu.Unlock()
		if finished && now.Sub(updated) > ttl {
			delete(s.batches, id)
		}
	}
}

func (s *Service) Cancel(id string) error {
	s.mu.Lock()
	sess := s.sessions[id]
	s.mu.Unlock()
	if sess == nil {
		return ErrSessionNotFound
	}
	sess.mu.Lock()
	if sess.state == "done" || sess.state == "failed" || sess.state == "cancelled" {
		sess.mu.Unlock()
		return nil
	}
	sess.state = "cancelled"
	sess.errText = "任务已取消"
	sess.step = "已取消"
	sess.updatedAt = time.Now().UTC()
	if sess.cancel != nil {
		sess.cancel()
	}
	sess.mu.Unlock()
	sess.notifyCheckpoint()
	return nil
}

func (s *Service) SubmitOTP(id, code string) error {
	s.mu.Lock()
	sess := s.sessions[id]
	s.mu.Unlock()
	if sess == nil {
		return ErrSessionNotFound
	}
	select {
	case sess.otpCh <- strings.TrimSpace(code):
		return nil
	default:
		return errors.New("当前任务不需要手动验证码")
	}
}

func (sess *session) appendLogLocked(line string) {
	sess.logs = append(sess.logs, fmt.Sprintf("%s %s", time.Now().UTC().Format("15:04:05"), line))
	if len(sess.logs) > 200 {
		sess.logs = sess.logs[len(sess.logs)-200:]
	}
}

func (sess *session) notifyChange() {
	if sess.onChange != nil {
		sess.onChange()
	}
}

func (sess *session) notifyCheckpoint() {
	if sess.onCheckpoint != nil {
		sess.onCheckpoint()
	} else if sess.onChange != nil {
		sess.onChange()
	}
}

func (sess *session) appendLog(line string) {
	sess.mu.Lock()
	sess.appendLogLocked(line)
	sess.updatedAt = time.Now().UTC()
	sess.mu.Unlock()
	sess.notifyChange()
}

func (sess *session) setStep(step string) {
	sess.mu.Lock()
	sess.step = step
	sess.updatedAt = time.Now().UTC()
	sess.appendLogLocked(step)
	sess.mu.Unlock()
	sess.notifyCheckpoint()
}

func (sess *session) view() View {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return View{ID: sess.id, State: sess.state, Step: sess.step, Email: sess.email, EmailProvider: sess.emailProvider, BatchID: sess.batchID, BatchIndex: sess.batchIndex, AccountID: sess.accountID, UserID: sess.userID, Plan: sess.plan, Error: sess.errText, Logs: append([]string{}, sess.logs...), CreatedAt: sess.createdAt, UpdatedAt: sess.updatedAt}
}

func (sess *session) finish(state, errText string) {
	sess.mu.Lock()
	sess.state = state
	sess.errText = errText
	sess.updatedAt = time.Now().UTC()
	switch state {
	case "failed":
		sess.appendLogLocked("任务失败: " + errText)
	case "cancelled":
		sess.appendLogLocked("任务已取消")
	default:
		sess.appendLogLocked("任务完成")
	}
	sess.mu.Unlock()
	sess.notifyCheckpoint()
}

type leaseTransport struct{ lease *infraegress.Lease }

func (t leaseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.lease.Do(req)
}

func (s *Service) run(ctx context.Context, sess *session, selection string, input StartInput, encryptedProxy string, relogin *reloginTarget) {
	defer func() {
		s.mu.Lock()
		s.active--
		s.mu.Unlock()
	}()
	fail := func(err error) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			sess.finish("cancelled", "任务已取消或超时")
			return
		}
		sess.finish("failed", err.Error())
	}
	cfg := s.cfg
	if s.egress == nil {
		fail(errors.New("出口管理器不可用"))
		return
	}
	exitCountry := ""
	if strings.TrimSpace(encryptedProxy) != "" {
		sess.setStep("检测代理")
		probe := s.egress.ProbeProxyProfile(ctx, egressdomain.ProxyProfile{EncryptedProxyURL: encryptedProxy})
		if probe.ErrorCode != "" {
			sess.appendLog("代理检测失败: " + probe.ErrorCode)
			fail(fmt.Errorf("代理检测失败: %s", probe.ErrorCode))
			return
		}
		exitCountry = strings.ToUpper(strings.TrimSpace(probe.Country))
		detail := fmt.Sprintf("代理检测通过: 出口 %s", probe.ExitIP)
		if probe.Country != "" {
			detail += " (" + probe.Country + ")"
		}
		detail += fmt.Sprintf("，延迟 %dms", probe.LatencyMS)
		sess.appendLog(detail)
		sess.setStep("代理检测通过")
	} else {
		sess.appendLog("未配置代理，使用直连")
	}
	providerCfg := emailprovider.Config{
		Provider: selection, OmniMailBaseURL: cfg.OmniMailBaseURL, OmniMailEmail: cfg.OmniMailEmail,
		OmniMailPassword: cfg.OmniMailPassword, OmniMailDomain: cmp.Or(strings.TrimSpace(input.Domain), cfg.OmniMailDomain),
		ICloudForward: cfg.ICloudForward, ICloudAccountID: cfg.ICloudAccountID,
	}
	// Relogin reuses an address that is already marked used in the pool;
	// Prepare would try to mark it again and hit the unused-only conflict guard.
	if relogin == nil {
		settled, err := s.aliasSettled(ctx, input.Email)
		if err != nil {
			fail(fmt.Errorf("读取邮箱池失败: %w", err))
			return
		}
		if !settled {
			providerCfg.Pool = s.pool
		}
	}
	mail, err := emailprovider.New(providerCfg)
	if err != nil {
		fail(fmt.Errorf("邮箱服务不可用: %w", err))
		return
	}
	defer mail.Close()
	sess.setStep("准备邮箱")
	prepared, err := mail.Prepare(ctx, input.Email, input.Mailbox, "chatgpt-register-"+sess.id)
	if err != nil {
		fail(fmt.Errorf("创建邮箱失败: %w", err))
		return
	}
	committed, savedAccountID := false, uint64(0)
	if prepared.Reserved {
		owner := "chatgpt-register-" + sess.id
		defer func() { s.settleAlias(owner, committed, savedAccountID) }()
		if err := s.pool.ProtectReservation(ctx, owner, time.Now().UTC().Add(maxDuration(cfg.SessionTTL, 15*time.Minute)+time.Minute)); err != nil {
			fail(fmt.Errorf("占用邮箱失败: %w", err))
			return
		}
	}
	email := strings.TrimSpace(prepared.Email)
	if email == "" {
		fail(errors.New("邮箱服务未返回邮箱地址"))
		return
	}
	sess.mu.Lock()
	sess.email = email
	sess.mu.Unlock()
	if relogin == nil && s.accounts != nil {
		exists, existsErr := s.accountPoolHasEmail(ctx, email)
		if existsErr != nil {
			fail(fmt.Errorf("检查账号池失败: %w", existsErr))
			return
		}
		if exists {
			sess.appendLog("当前账号池已存在该邮箱，跳过")
			fail(errors.New("当前账号池已存在该邮箱，已跳过"))
			return
		}
	}
	baseline, err := mail.Baseline(ctx, email, prepared.Mailbox)
	if err != nil {
		fail(fmt.Errorf("读取邮箱基线失败: %w", err))
		return
	}
	since := time.Now().UTC().Add(-time.Second)

	lease, err := s.egress.AcquireStandalone(ctx, egressdomain.Scope(accountdomain.ProviderChatGPT), "chatgpt_register_"+sess.id, encryptedProxy)
	if err != nil {
		fail(fmt.Errorf("创建注册出口失败: %w", err))
		return
	}
	defer lease.Release()
	jar, err := cookiejar.New(nil)
	if err != nil {
		fail(err)
		return
	}
	client := &http.Client{Transport: leaseTransport{lease: lease}, Jar: jar, Timeout: 90 * time.Second}
	deviceID := cmp.Or(strings.TrimSpace(input.DeviceID), uuid.NewString())
	waitOTP := func(waitCtx context.Context, attempt int) (string, error) {
		sess.setStep("等待邮箱验证码")
		sess.mu.Lock()
		sess.state = "waiting_otp"
		sess.updatedAt = time.Now().UTC()
		sess.mu.Unlock()
		sess.notifyCheckpoint()
		if attempt > 0 {
			since = time.Now().UTC().Add(-time.Second)
		}
		if selection == "manual" {
			select {
			case code := <-sess.otpCh:
				return code, nil
			case <-waitCtx.Done():
				return "", waitCtx.Err()
			}
		}
		code, _, waitErr := mail.WaitOTP(waitCtx, email, prepared.Mailbox, baseline, since, cfg.OTPTimeout, 3*time.Second, "openai", "")
		return code, waitErr
	}
	result, err := s.registrar.Register(ctx, chatgptregister.Options{
		Email: email, DeviceID: deviceID, Client: client, LoginExisting: input.LoginExisting, LoginOnly: relogin != nil, ExitCountry: exitCountry, HumanPacing: true,
		FirstName: strings.TrimSpace(input.FirstName), LastName: strings.TrimSpace(input.LastName),
		BirthDate: strings.TrimSpace(input.BirthDate),
		OnStep: func(step string) {
			sess.mu.Lock()
			if sess.state == "starting" || sess.state == "waiting_otp" {
				sess.state = "running"
			}
			sess.mu.Unlock()
			sess.setStep(step)
		},
		WaitOTP:          waitOTP,
		OnEmailCommitted: func() { committed = true },
	})
	if err != nil {
		if relogin != nil {
			fail(fmt.Errorf("重新登录失败: %w", err))
		} else {
			fail(fmt.Errorf("注册失败: %w", err))
		}
		return
	}
	if result.PlatformOAuthError != "" {
		s.logger.Warn("chatgpt_registration_platform_oauth_failed", "task_id", sess.id, "error", result.PlatformOAuthError)
		sess.appendLog("Platform OAuth 授权失败，已回退网页 Session 保存: " + result.PlatformOAuthError)
	} else if result.PlatformOAuth != nil {
		sess.appendLog("Platform OAuth 授权成功，账号将以 Platform OAuth 凭据保存")
	}
	sess.mu.Lock()
	sess.password = result.Password
	sess.mu.Unlock()
	if err := ctx.Err(); err != nil {
		fail(err)
		return
	}
	sess.setStep("保存账号")
	seed, err := s.buildSeed(result, deviceID)
	if err != nil {
		fail(fmt.Errorf("生成账号凭据失败: %w", err))
		return
	}
	if relogin != nil {
		if relogin.userID != "" && result.UserID != "" && relogin.userID != result.UserID {
			fail(errors.New("重新登录返回的账号身份与当前账号不一致，已停止更新"))
			return
		}
		if result.UserID == "" && relogin.userID != "" {
			seed.UserID = relogin.userID
		}
		if relogin.sourceKey != "" {
			seed.SourceKey = relogin.sourceKey
		} else if relogin.userID == "" {
			// Imported accounts without a user id can only be matched by email.
			seed.UserID = ""
		}
	}
	if s.accounts == nil {
		fail(errors.New("账号服务不可用"))
		return
	}
	stored, _, err := s.accounts.SaveCredentialSeed(ctx, seed)
	if err != nil {
		if relogin != nil {
			fail(fmt.Errorf("更新账号凭据失败: %w", err))
		} else {
			fail(fmt.Errorf("保存账号失败: %w", err))
		}
		return
	}
	if relogin != nil && stored.ID != relogin.accountID {
		fail(fmt.Errorf("重新登录凭据未匹配到目标账号（返回账号 ID %d）", stored.ID))
		return
	}
	savedAccountID = stored.ID
	sess.mu.Lock()
	sess.accountID = stored.ID
	sess.userID = result.UserID
	sess.plan = result.Plan
	sess.mu.Unlock()
	if relogin == nil && !result.LoggedInExisting {
		// New accounts sync their quota once right after creation. Later image
		// usage decrements the stored window directly, so auto-replenish checks
		// do not need to hit every account's quota endpoint.
		sess.setStep("同步账号额度")
		syncCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, syncErr := s.accounts.RefreshQuota(syncCtx, stored.ID)
		cancel()
		if syncErr != nil {
			s.logger.Warn("chatgpt_registration_quota_sync_failed", "task_id", sess.id, "account_id", stored.ID, "error", syncErr)
			sess.appendLog("账号额度同步失败: " + syncErr.Error())
		} else {
			sess.appendLog("账号额度已同步")
		}
	}
	sess.mu.Lock()
	sess.state = "done"
	if relogin != nil {
		sess.step = "重新登录完成"
		sess.appendLogLocked(fmt.Sprintf("重新登录成功，账号 ID %d", stored.ID))
	} else if result.LoggedInExisting {
		sess.step = "登录完成"
		sess.appendLogLocked(fmt.Sprintf("已有账号登录成功，账号 ID %d", stored.ID))
	} else {
		sess.step = "注册完成"
		sess.appendLogLocked(fmt.Sprintf("注册完成，账号 ID %d", stored.ID))
	}
	sess.updatedAt = time.Now().UTC()
	sess.mu.Unlock()
	sess.notifyCheckpoint()
}

func recordFromView(view View) repository.ChatGPTTaskRecord {
	logs := view.Logs
	if logs == nil {
		logs = []string{}
	}
	return repository.ChatGPTTaskRecord{
		ID: view.ID, State: view.State, Step: view.Step, Email: view.Email, EmailProvider: view.EmailProvider,
		BatchID: view.BatchID, BatchIndex: view.BatchIndex, AccountID: view.AccountID, UserID: view.UserID,
		Plan: view.Plan, Error: view.Error, Logs: append([]string{}, logs...), CreatedAt: view.CreatedAt, UpdatedAt: view.UpdatedAt,
	}
}

func viewFromTaskRecord(record repository.ChatGPTTaskRecord) View {
	logs := record.Logs
	if logs == nil {
		logs = []string{}
	}
	return View{
		ID: record.ID, State: record.State, Step: record.Step, Email: record.Email, EmailProvider: record.EmailProvider,
		BatchID: record.BatchID, BatchIndex: record.BatchIndex, AccountID: record.AccountID, UserID: record.UserID,
		Plan: record.Plan, Error: record.Error, Logs: append([]string{}, logs...), CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
	}
}

func (s *Service) writeTaskRecord(store repository.ChatGPTTaskStore, view View) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := store.Upsert(ctx, recordFromView(view)); err != nil {
		s.logger.Warn("chatgpt_registration_record_save_failed", "task_id", view.ID, "error", err)
	}
}

func (s *Service) persistSession(sess *session) {
	view := sess.view()
	s.mu.Lock()
	store := s.tasks
	s.mu.Unlock()
	if store == nil {
		return
	}
	// When the background writer is not running (unit tests or early startup),
	// fall back to a direct write so no record is lost.
	if !s.taskWriterRunning.Load() {
		s.writeTaskRecord(store, view)
		return
	}
	s.taskMu.Lock()
	s.mu.Lock()
	current := s.sessions[view.ID] == sess
	store = s.tasks
	s.mu.Unlock()
	if !current || store == nil {
		s.taskMu.Unlock()
		return
	}
	s.taskPending[view.ID] = view
	s.taskMu.Unlock()
	select {
	case s.taskWake <- struct{}{}:
	default:
	}
}

// persistSessionSync writes critical state (task creation, step transitions,
// terminal outcomes) before returning, mirroring Muse's checkpoint semantics.
// It also removes any queued older snapshot for the same task so the async
// writer cannot overwrite the newer checkpoint.
func (s *Service) persistSessionSync(sess *session) {
	view := sess.view()
	s.mu.Lock()
	store := s.tasks
	s.mu.Unlock()
	if store == nil {
		return
	}
	s.taskFlushMu.Lock()
	defer s.taskFlushMu.Unlock()
	s.taskMu.Lock()
	delete(s.taskPending, view.ID)
	s.taskMu.Unlock()
	s.writeTaskRecord(store, view)
}

// flushTaskPendingLocked coalesces pending task snapshots and writes the latest
// state per task. Caller must hold taskFlushMu.
func (s *Service) flushTaskPendingLocked(ctx context.Context) {
	for {
		s.taskMu.Lock()
		if len(s.taskPending) == 0 {
			s.taskMu.Unlock()
			return
		}
		pending := s.taskPending
		s.taskPending = map[string]View{}
		s.taskMu.Unlock()
		s.mu.Lock()
		store := s.tasks
		s.mu.Unlock()
		if store == nil {
			return
		}
		for id, view := range pending {
			writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := store.Upsert(writeCtx, recordFromView(view))
			cancel()
			if err != nil {
				s.logger.Warn("chatgpt_registration_record_save_failed", "task_id", id, "error", err)
			}
		}
	}
}

func (s *Service) flushTaskPending(ctx context.Context) {
	s.taskFlushMu.Lock()
	defer s.taskFlushMu.Unlock()
	s.flushTaskPendingLocked(ctx)
}

func (s *Service) runTaskWriter(ctx context.Context) {
	defer s.taskWriterRunning.Store(false)
	for {
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			s.flushTaskPending(flushCtx)
			cancel()
			return
		case <-s.taskWake:
			flushCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			s.flushTaskPending(flushCtx)
			cancel()
		}
	}
}

// AttachTaskStore wires durable task history and restores records on startup.
// Tasks that were still running when the previous process stopped are marked
// failed/interrupted so they do not look active forever.
func (s *Service) AttachTaskStore(ctx context.Context, store repository.ChatGPTTaskStore) error {
	s.mu.Lock()
	s.tasks = store
	s.mu.Unlock()
	if store == nil {
		return nil
	}
	records, err := store.List(ctx, 0)
	if err != nil {
		return fmt.Errorf("读取 ChatGPT 任务记录失败: %w", err)
	}
	for _, record := range records {
		sess := &session{
			id: record.ID, state: record.State, step: record.Step, email: record.Email, emailProvider: record.EmailProvider,
			batchID: record.BatchID, batchIndex: record.BatchIndex, accountID: record.AccountID, userID: record.UserID,
			plan: record.Plan, errText: record.Error, logs: append([]string{}, record.Logs...),
			createdAt: record.CreatedAt, updatedAt: record.UpdatedAt, otpCh: make(chan string, 1),
		}
		if sess.logs == nil {
			sess.logs = []string{}
		}
		interrupted := sess.state != "done" && sess.state != "failed" && sess.state != "cancelled"
		if interrupted {
			now := time.Now().UTC()
			sess.state = "failed"
			sess.step = "已中断"
			sess.errText = "服务重启，任务中断"
			sess.updatedAt = now
			sess.logs = append(sess.logs, fmt.Sprintf("%s 任务失败: 服务重启，任务中断", now.Format("15:04:05")))
		}
		s.mu.Lock()
		s.sessions[sess.id] = sess
		s.mu.Unlock()
		if interrupted {
			s.persistSessionSync(sess)
		}
	}
	return nil
}

// ClearFinished deletes finished task records from memory and durable storage.
// Running tasks are kept untouched.
func (s *Service) ClearFinished(ctx context.Context) (int64, error) {
	s.taskFlushMu.Lock()
	defer s.taskFlushMu.Unlock()
	// Flush queued snapshots before deleting so an in-flight terminal write
	// cannot reinsert a cleared record.
	s.flushTaskPendingLocked(ctx)
	s.mu.Lock()
	for id, sess := range s.sessions {
		sess.mu.Lock()
		finished := sess.state == "done" || sess.state == "failed" || sess.state == "cancelled"
		sess.mu.Unlock()
		if finished {
			delete(s.sessions, id)
		}
	}
	store := s.tasks
	// Remove finished batch views too; otherwise GetBatch would derive
	// "pending" from deleted sessions and look like a new running batch.
	for id, b := range s.batches {
		b.mu.Lock()
		live := false
		for _, sid := range b.sessionIDs {
			if sess := s.sessions[sid]; sess != nil {
				sess.mu.Lock()
				if sess.state != "done" && sess.state != "failed" && sess.state != "cancelled" {
					live = true
				}
				sess.mu.Unlock()
			}
		}
		finished := !live && (b.cancelled || len(b.sessionIDs) >= b.total)
		b.mu.Unlock()
		if finished {
			delete(s.batches, id)
		}
	}
	s.mu.Unlock()
	if store != nil {
		deleted, err := store.DeleteFinished(ctx)
		if err != nil {
			return 0, err
		}
		s.taskMu.Lock()
		for id, view := range s.taskPending {
			if view.State == "done" || view.State == "failed" || view.State == "cancelled" {
				delete(s.taskPending, id)
			}
		}
		s.taskMu.Unlock()
		return deleted, nil
	}
	return 0, nil
}

// aliasSettled reports whether an iCloud address typed by the admin was already
// used by a finished task. It stays used and is not reserved again.
func (s *Service) aliasSettled(ctx context.Context, email string) (bool, error) {
	email = strings.TrimSpace(email)
	if s.pool == nil || !strings.HasSuffix(strings.ToLower(email), "@icloud.com") {
		return false, nil
	}
	entries, err := s.pool.ListEmailPool(ctx, emailpool.KindICloud)
	if err != nil {
		return false, err
	}
	now := time.Now()
	for _, entry := range entries {
		if strings.EqualFold(entry.Email, email) {
			return entry.Status == emailpool.StatusUsed && entry.State(now) != emailpool.Reserved, nil
		}
	}
	return false, nil
}

// settleAlias ends the task's iCloud lease: bound to the saved account, kept
// for review when the address reached upstream, otherwise available again.
func (s *Service) settleAlias(owner string, committed bool, accountID uint64) {
	state, reason := emailpool.Available, ""
	if accountID != 0 {
		state = emailpool.Bound
	} else if committed {
		state, reason = emailpool.Review, "registration_incomplete"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.pool.SettleReservation(ctx, owner, state, accountID, reason); err != nil {
		s.logger.Error("chatgpt_registration_alias_settlement_failed", "owner", owner, "state", state, "error", err)
	}
}

func (s *Service) accountPoolHasEmail(ctx context.Context, email string) (bool, error) {
	email = strings.TrimSpace(email)
	if email == "" || s.accounts == nil {
		return false, nil
	}
	items, _, err := s.accounts.List(ctx, 1, 100, email, accountapp.ListFilter{Provider: string(accountdomain.ProviderChatGPT)})
	if err != nil {
		return false, err
	}
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item.Credential.Email), email) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) buildSeed(result chatgptregister.Result, deviceID string) (provider.CredentialSeed, error) {
	if result.PlatformOAuth != nil {
		oauth := result.PlatformOAuth
		state := map[string]string{
			"client_profile": "platform_pkce_v1", "device_id": deviceID, "session_id": cmp.Or(result.SessionID, uuid.NewString()),
		}
		if result.BrowserProfile != "" {
			state["browser_profile"] = result.BrowserProfile
		}
		if result.ClientVersion != "" {
			state["client_version"] = result.ClientVersion
		}
		if result.ClientBuild != "" {
			state["client_build_number"] = result.ClientBuild
		}
		if oauth.IDToken != "" {
			state["id_token"] = oauth.IDToken
		}
		key := "chatgpt-register|" + cmp.Or(strings.TrimSpace(result.UserID), strings.ToLower(strings.TrimSpace(result.Email)))
		return provider.CredentialSeed{
			Provider: accountdomain.ProviderChatGPT, AuthType: accountdomain.AuthTypeOAuth,
			Name: result.Email, Email: result.Email, UserID: result.UserID, TeamID: result.TeamID, Plan: result.Plan,
			SourceKey: "import:" + security.HashToken(key), AccessToken: oauth.AccessToken, RefreshToken: oauth.RefreshToken,
			ExpiresAt: oauth.ExpiresAt, State: state,
		}, nil
	}
	cookies := make([]browserprofile.Cookie, 0, len(result.Cookies))
	hasSession := false
	for _, c := range result.Cookies {
		if c == nil || c.Name == "" || c.Value == "" {
			continue
		}
		if strings.Contains(strings.ToLower(c.Name), "session-token") {
			hasSession = true
		}
		cookies = append(cookies, browserprofile.Cookie{
			Name: c.Name, Value: c.Value, Domain: c.Domain, Path: cmp.Or(c.Path, "/"), Expires: c.Expires,
			Secure: c.Secure, HTTPOnly: c.HttpOnly,
		})
	}
	if !hasSession {
		if token := strings.TrimSpace(fmt.Sprint(result.SessionJSON["sessionToken"])); token != "" && token != "<nil>" {
			cookies = append(cookies, browserprofile.Cookie{Name: "__Secure-next-auth.session-token", Value: token, Path: "/", Secure: true, HTTPOnly: true})
			hasSession = true
		}
	}
	if !hasSession {
		return provider.CredentialSeed{}, errors.New("ChatGPT 注册未返回网页会话 Cookie")
	}
	raw, err := json.Marshal(cookies)
	if err != nil {
		return provider.CredentialSeed{}, err
	}
	state := map[string]string{
		"auth_kind": "web_session", "device_id": deviceID, "session_id": cmp.Or(result.SessionID, uuid.NewString()),
	}
	if result.BrowserProfile != "" {
		state["browser_profile"] = result.BrowserProfile
	}
	if result.ClientVersion != "" {
		state["client_version"] = result.ClientVersion
	}
	if result.ClientBuild != "" {
		state["client_build_number"] = result.ClientBuild
	}
	if expires, ok := result.SessionJSON["expires"].(string); ok && strings.TrimSpace(expires) != "" {
		state["session_expires_at"] = expires
	}
	key := "chatgpt-register|" + cmp.Or(strings.TrimSpace(result.UserID), strings.ToLower(strings.TrimSpace(result.Email)))
	return provider.CredentialSeed{
		Provider: accountdomain.ProviderChatGPT, AuthType: accountdomain.AuthTypeOAuth,
		Name: result.Email, Email: result.Email, UserID: result.UserID, TeamID: result.TeamID, Plan: result.Plan,
		SourceKey: "import:" + security.HashToken(key), AccessToken: result.AccessToken, RefreshToken: string(raw),
		ExpiresAt: result.ExpiresAt, State: state,
	}, nil
}
