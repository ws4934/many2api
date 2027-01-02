package chatgptreg

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	settingsdomain "github.com/chenyme/grok2api/backend/internal/domain/settings"
)

var ErrBatchNotFound = errors.New("ChatGPT 注册批次不存在或已过期")

const (
	maxBatchSize         = 50
	defaultAutoBatchSize = 5
	defaultAutoInterval  = 60
	minAutoInterval      = 10
	maxAutoInterval      = 3600
)

type batch struct {
	mu         sync.Mutex
	id         string
	adminID    uint64
	auto       bool
	total      int
	sessionIDs []string
	createdAt  time.Time
	updatedAt  time.Time
	cancelled  bool
	cancel     context.CancelFunc
}

type BatchView struct {
	ID        string    `json:"id"`
	State     string    `json:"state"`
	Total     int       `json:"total"`
	Pending   int       `json:"pending"`
	Running   int       `json:"running"`
	Succeeded int       `json:"succeeded"`
	Failed    int       `json:"failed"`
	Cancelled int       `json:"cancelled"`
	Auto      bool      `json:"auto"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	Items     []View    `json:"items"`
}

// AutoReplenishSettings controls automatic ChatGPT account replenishment. The
// loop counts schedulable ChatGPT accounts and starts a batch only while the
// previous registration work is idle, avoiding duplicate refill bursts.
type AutoReplenishSettings struct {
	Enabled              bool   `json:"enabled"`
	TargetAvailable      int    `json:"targetAvailable"`
	BatchSize            int    `json:"batchSize"`
	IntervalSeconds      int    `json:"intervalSeconds"`
	EmailProvider        string `json:"emailProvider"`
	ProxyProfileID       uint64 `json:"proxyProfileId,string,omitempty"`
	Domain               string `json:"domain,omitempty"`
	LoginExisting        bool   `json:"loginExisting,omitempty"`
	Basis                string `json:"basis,omitempty"`
	TargetImageQuota     int    `json:"targetImageQuota,omitempty"`
	ImageQuotaPerAccount int    `json:"imageQuotaPerAccount,omitempty"`
}

type AutoReplenishStatus struct {
	Settings            AutoReplenishSettings `json:"settings"`
	Available           int64                 `json:"available"`
	Total               int64                 `json:"total"`
	Active              int                   `json:"active"`
	LastCheckAt         *time.Time            `json:"lastCheckAt,omitempty"`
	LastAction          string                `json:"lastAction,omitempty"`
	LastError           string                `json:"lastError,omitempty"`
	ImageQuotaRemaining int64                 `json:"imageQuotaRemaining,omitempty"`
	ImageQuotaAccounts  int64                 `json:"imageQuotaAccounts,omitempty"`
	ImageQuotaWithQuota int64                 `json:"imageQuotaWithQuota,omitempty"`
}

func normalizeAutoReplenish(settings AutoReplenishSettings, cfg Config) AutoReplenishSettings {
	settings.EmailProvider = strings.ToLower(strings.TrimSpace(settings.EmailProvider))
	if settings.EmailProvider == "" {
		settings.EmailProvider = cfg.EmailProvider
	}
	if settings.EmailProvider != "omnimail" && settings.EmailProvider != "icloud" && settings.EmailProvider != "manual" {
		settings.EmailProvider = cfg.EmailProvider
	}
	if settings.TargetAvailable < 0 {
		settings.TargetAvailable = 0
	}
	if settings.BatchSize <= 0 {
		settings.BatchSize = defaultAutoBatchSize
	}
	if settings.BatchSize > maxBatchSize {
		settings.BatchSize = maxBatchSize
	}
	if settings.IntervalSeconds <= 0 {
		settings.IntervalSeconds = defaultAutoInterval
	}
	if settings.IntervalSeconds < minAutoInterval {
		settings.IntervalSeconds = minAutoInterval
	}
	if settings.IntervalSeconds > maxAutoInterval {
		settings.IntervalSeconds = maxAutoInterval
	}
	settings.Domain = strings.TrimSpace(settings.Domain)
	settings.Basis = strings.ToLower(strings.TrimSpace(settings.Basis))
	if settings.Basis != "image_quota" {
		settings.Basis = "accounts"
	}
	if settings.TargetImageQuota <= 0 {
		settings.TargetImageQuota = 10
	}
	if settings.ImageQuotaPerAccount <= 0 {
		settings.ImageQuotaPerAccount = 2
	}
	if settings.ImageQuotaPerAccount > 1000 {
		settings.ImageQuotaPerAccount = 1000
	}
	return settings
}

func (s *Service) UpdateAutoReplenish(ctx context.Context, settings AutoReplenishSettings) (AutoReplenishStatus, error) {
	settings = normalizeAutoReplenish(settings, s.cfg)
	if settings.Enabled && settings.Basis == "accounts" && settings.TargetAvailable <= 0 {
		return AutoReplenishStatus{}, errors.New("自动补号目标数量必须大于 0")
	}
	if settings.Enabled && settings.Basis == "image_quota" && settings.TargetImageQuota <= 0 {
		return AutoReplenishStatus{}, errors.New("目标生图额度必须大于 0")
	}
	if settings.TargetImageQuota > 1000000 {
		return AutoReplenishStatus{}, errors.New("目标生图额度过大")
	}
	if settings.ImageQuotaPerAccount < 1 || settings.ImageQuotaPerAccount > 1000 {
		return AutoReplenishStatus{}, errors.New("每个账号预估生图额度必须在 1 到 1000 之间")
	}
	if settings.Enabled && settings.EmailProvider == "manual" {
		return AutoReplenishStatus{}, errors.New("自动补号需要使用 OmniMail 或 iCloud 邮箱渠道")
	}
	if settings.TargetAvailable > 100000 {
		return AutoReplenishStatus{}, errors.New("自动补号目标数量过大")
	}
	if settings.BatchSize < 1 || settings.BatchSize > maxBatchSize {
		return AutoReplenishStatus{}, fmt.Errorf("单次补号数量必须在 1 到 %d 之间", maxBatchSize)
	}
	if settings.IntervalSeconds < minAutoInterval || settings.IntervalSeconds > maxAutoInterval {
		return AutoReplenishStatus{}, fmt.Errorf("检查间隔必须在 %d 到 %d 秒之间", minAutoInterval, maxAutoInterval)
	}
	if settings.ProxyProfileID != 0 {
		if s.profiles == nil {
			return AutoReplenishStatus{}, errors.New("代理地址库不可用")
		}
		if _, err := s.profiles.GetEgressProxyProfile(ctx, settings.ProxyProfileID); err != nil {
			return AutoReplenishStatus{}, errors.New("所选代理不存在或无法读取")
		}
	}
	s.autoMu.Lock()
	repo := s.settingsRepo
	s.autoMu.Unlock()
	if repo != nil {
		if err := repo.Save(ctx, settingsdomain.ChatGPTRegistrationSettings{
			Enabled: settings.Enabled, TargetAvailable: settings.TargetAvailable, BatchSize: settings.BatchSize,
			IntervalSeconds: settings.IntervalSeconds, EmailProvider: settings.EmailProvider,
			ProxyProfileID: settings.ProxyProfileID, Domain: settings.Domain, LoginExisting: settings.LoginExisting,
			Basis: settings.Basis, TargetImageQuota: settings.TargetImageQuota, ImageQuotaPerAccount: settings.ImageQuotaPerAccount,
		}); err != nil {
			return AutoReplenishStatus{}, fmt.Errorf("保存自动补号设置失败: %w", err)
		}
	}
	s.autoMu.Lock()
	s.auto = settings
	s.autoMu.Unlock()
	return s.AutoReplenishState(ctx)
}

func (s *Service) AutoReplenishState(ctx context.Context) (AutoReplenishStatus, error) {
	s.autoMu.Lock()
	status := s.autoStatus
	status.Settings = s.auto
	s.autoMu.Unlock()
	s.mu.Lock()
	status.Active = s.active
	s.mu.Unlock()
	if s.accounts != nil {
		summary, err := s.accounts.Summary(ctx)
		if err != nil {
			return AutoReplenishStatus{}, err
		}
		if provider, ok := summary.Providers[string(accountdomain.ProviderChatGPT)]; ok {
			status.Available, status.Total = provider.Available, provider.Total
		}
		if status.Settings.Basis == "image_quota" {
			remaining, accounts, withQuota, err := s.accounts.ChatGPTImageQuotaSummary(ctx)
			if err != nil {
				return AutoReplenishStatus{}, err
			}
			status.ImageQuotaRemaining, status.ImageQuotaAccounts, status.ImageQuotaWithQuota = remaining, accounts, withQuota
		}
	}
	return status, nil
}

// Run is the background auto-replenish loop. It is intentionally independent
// from any HTTP request context so a closed admin page cannot stop refill work.
func (s *Service) Run(ctx context.Context) {
	if s.taskWriterRunning.CompareAndSwap(false, true) {
		go s.runTaskWriter(ctx)
	}
	if s.pool != nil {
		if count, err := s.pool.ReconcileICloudAliases(ctx); err != nil {
			s.logger.Error("chatgpt_registration_alias_reconciliation_failed", "error", err)
		} else if count > 0 {
			s.logger.Info("chatgpt_registration_aliases_marked_used", "count", count)
		}
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.checkAutoReplenish(ctx)
		}
	}
}

func (s *Service) checkAutoReplenish(ctx context.Context) {
	s.autoMu.Lock()
	settings := s.auto
	lastCheck := s.autoStatus.LastCheckAt
	s.autoMu.Unlock()
	if !settings.Enabled {
		return
	}
	if settings.EmailProvider == "manual" {
		s.setAutoError(errors.New("自动补号需要使用 OmniMail 或 iCloud 邮箱渠道"))
		return
	}
	interval := time.Duration(settings.IntervalSeconds) * time.Second
	if lastCheck != nil && time.Since(*lastCheck) < interval {
		return
	}
	now := time.Now().UTC()
	s.autoMu.Lock()
	s.autoStatus.LastCheckAt = &now
	s.autoMu.Unlock()
	if s.accounts == nil {
		s.setAutoError(errors.New("账号服务不可用"))
		return
	}
	if settings.Basis == "image_quota" {
		s.checkAutoReplenishImageQuota(ctx, settings)
		return
	}
	summary, err := s.accounts.Summary(ctx)
	if err != nil {
		s.setAutoError(fmt.Errorf("读取 ChatGPT 账号数量失败: %w", err))
		return
	}
	provider := summary.Providers[string(accountdomain.ProviderChatGPT)]
	s.autoMu.Lock()
	s.autoStatus.Available, s.autoStatus.Total = provider.Available, provider.Total
	s.autoStatus.LastError = ""
	s.autoMu.Unlock()
	if provider.Available >= int64(settings.TargetAvailable) {
		s.setAutoAction("账号数量已达到目标，无需补号")
		return
	}
	s.mu.Lock()
	active := s.active
	s.mu.Unlock()
	if active > 0 {
		s.setAutoAction("已有注册任务进行中，等待下一轮检查")
		return
	}
	need := int(int64(settings.TargetAvailable) - provider.Available)
	if need > settings.BatchSize {
		need = settings.BatchSize
	}
	if need <= 0 {
		return
	}
	input := StartInput{
		EmailProvider: settings.EmailProvider, Domain: settings.Domain,
		ProxyProfileID: settings.ProxyProfileID, LoginExisting: settings.LoginExisting, Count: need,
	}
	view, err := s.StartBatch(ctx, 0, input, true)
	if err != nil {
		s.setAutoError(fmt.Errorf("启动自动补号失败: %w", err))
		return
	}
	s.setAutoAction(fmt.Sprintf("已自动启动 %d 个补号任务（批次 %s）", need, view.ID))
}

func (s *Service) checkAutoReplenishImageQuota(ctx context.Context, settings AutoReplenishSettings) {
	// Quota is synced once after a new account is registered, and usage
	// decrements it automatically. The periodic check only reads the same
	// aggregated windows the dashboard displays.
	remaining, accounts, withQuota, err := s.accounts.ChatGPTImageQuotaSummary(ctx)
	if err != nil {
		s.setAutoError(fmt.Errorf("计算 ChatGPT 生图额度失败: %w", err))
		return
	}
	summary, err := s.accounts.Summary(ctx)
	if err != nil {
		s.setAutoError(fmt.Errorf("读取 ChatGPT 账号数量失败: %w", err))
		return
	}
	provider := summary.Providers[string(accountdomain.ProviderChatGPT)]
	s.autoMu.Lock()
	s.autoStatus.Available, s.autoStatus.Total = provider.Available, provider.Total
	s.autoStatus.ImageQuotaRemaining, s.autoStatus.ImageQuotaAccounts, s.autoStatus.ImageQuotaWithQuota = remaining, accounts, withQuota
	s.autoStatus.LastError = ""
	s.autoMu.Unlock()
	target := int64(settings.TargetImageQuota)
	if remaining >= target {
		s.setAutoAction(fmt.Sprintf("生图额度已达到目标（剩余 %d / 目标 %d）", remaining, target))
		return
	}
	s.mu.Lock()
	active := s.active
	s.mu.Unlock()
	if active > 0 {
		s.setAutoAction("已有注册任务进行中，等待下一轮检查")
		return
	}
	perAccount := settings.ImageQuotaPerAccount
	if perAccount <= 0 {
		perAccount = 2
	}
	need := imageQuotaAccountNeed(target-remaining, perAccount, settings.BatchSize)
	if need <= 0 {
		return
	}
	input := StartInput{
		EmailProvider: settings.EmailProvider, Domain: settings.Domain,
		ProxyProfileID: settings.ProxyProfileID, LoginExisting: settings.LoginExisting, Count: need,
	}
	view, err := s.StartBatch(ctx, 0, input, true)
	if err != nil {
		s.setAutoError(fmt.Errorf("启动自动补号失败: %w", err))
		return
	}
	s.setAutoAction(fmt.Sprintf("已自动启动 %d 个补号任务（生图额度 %d/%d，批次 %s）", need, remaining, target, view.ID))
}

func imageQuotaAccountNeed(deficit int64, perAccount, maxBatch int) int {
	if deficit <= 0 {
		return 0
	}
	if perAccount <= 0 {
		perAccount = 2
	}
	need := int((deficit + int64(perAccount) - 1) / int64(perAccount))
	if maxBatch > 0 && need > maxBatch {
		need = maxBatch
	}
	if need < 1 {
		need = 1
	}
	return need
}

func (s *Service) setAutoError(err error) {
	s.autoMu.Lock()
	if err != nil {
		s.autoStatus.LastError = err.Error()
	}
	s.autoMu.Unlock()
}

func (s *Service) setAutoAction(action string) {
	s.autoMu.Lock()
	s.autoStatus.LastAction = action
	s.autoMu.Unlock()
}

// StartBatch starts a bounded batch of registration sessions. The scheduler
// acquires the shared active-slot counter one task at a time, so batch work
// never bypasses MaxConcurrent and coexists safely with single registrations.
func (s *Service) StartBatch(ctx context.Context, adminID uint64, input StartInput, auto bool) (BatchView, error) {
	selection, encryptedProxy, err := s.validateStart(ctx, input)
	if err != nil {
		return BatchView{}, err
	}
	count := input.Count
	if count <= 0 {
		count = 1
	}
	if count > maxBatchSize {
		return BatchView{}, fmt.Errorf("单批注册数量不能超过 %d", maxBatchSize)
	}
	if count > 1 {
		if selection == "manual" {
			return BatchView{}, errors.New("手动邮箱不支持批量注册，请使用 OmniMail 或 iCloud 渠道")
		}
		if strings.TrimSpace(input.Email) != "" {
			return BatchView{}, errors.New("批量注册请留空邮箱地址，由邮箱渠道自动生成")
		}
	}
	batchCtx, cancel := context.WithCancel(context.Background())
	now := time.Now().UTC()
	b := &batch{
		id: uuid.NewString(), adminID: adminID, auto: auto, total: count,
		createdAt: now, updatedAt: now, cancel: cancel,
	}
	s.mu.Lock()
	s.batches[b.id] = b
	s.mu.Unlock()
	go s.runBatch(batchCtx, b, selection, input, encryptedProxy)
	return s.batchView(b), nil
}

func (s *Service) runBatch(ctx context.Context, b *batch, selection string, input StartInput, encryptedProxy string) {
	for index := 0; index < b.total; index++ {
		if ctx.Err() != nil {
			return
		}
		for {
			s.mu.Lock()
			if s.active < s.cfg.MaxConcurrent {
				s.active++
				now := time.Now().UTC()
				sess := &session{
					id: uuid.NewString(), adminID: b.adminID, state: "starting", step: "准备任务",
					email: strings.TrimSpace(input.Email), emailProvider: selection,
					batchID: b.id, batchIndex: index + 1, createdAt: now, updatedAt: now,
					otpCh: make(chan string, 1),
				}
				s.sessions[sess.id] = sess
				b.mu.Lock()
				b.sessionIDs = append(b.sessionIDs, sess.id)
				b.updatedAt = now
				b.mu.Unlock()
				s.mu.Unlock()
				sess.onChange = func() { s.persistSession(sess) }
				sess.onCheckpoint = func() { s.persistSessionSync(sess) }
				sessCtx, cancel := context.WithTimeout(ctx, maxDuration(s.cfg.SessionTTL, 15*time.Minute))
				sess.mu.Lock()
				sess.cancel = cancel
				sess.mu.Unlock()
				s.persistSessionSync(sess)
				go func(sess *session, sessCtx context.Context, cancel context.CancelFunc) {
					defer cancel()
					s.run(sessCtx, sess, selection, input, encryptedProxy, nil)
				}(sess, sessCtx, cancel)
				break
			}
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
}

func (s *Service) batchView(b *batch) BatchView {
	b.mu.Lock()
	ids := append([]string(nil), b.sessionIDs...)
	view := BatchView{
		ID: b.id, Total: b.total, Auto: b.auto, CreatedAt: b.createdAt, UpdatedAt: b.updatedAt,
	}
	cancelled := b.cancelled
	b.mu.Unlock()
	s.mu.Lock()
	items := make([]View, 0, len(ids))
	for _, id := range ids {
		if sess := s.sessions[id]; sess != nil {
			items = append(items, sess.view())
		}
	}
	s.mu.Unlock()
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j].BatchIndex < items[j-1].BatchIndex; j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
	for _, item := range items {
		switch item.State {
		case "done":
			view.Succeeded++
		case "failed":
			view.Failed++
		case "cancelled":
			view.Cancelled++
		default:
			view.Running++
		}
	}
	view.Pending = view.Total - len(items)
	if view.Pending < 0 {
		view.Pending = 0
	}
	view.Items = items
	switch {
	case cancelled:
		view.State = "cancelled"
	case view.Running == 0 && view.Pending == 0:
		view.State = "done"
	default:
		view.State = "running"
	}
	return view
}

func (s *Service) GetBatch(id string) (BatchView, error) {
	s.mu.Lock()
	b := s.batches[id]
	s.mu.Unlock()
	if b == nil {
		return BatchView{}, ErrBatchNotFound
	}
	return s.batchView(b), nil
}

func (s *Service) ListBatches() []BatchView {
	s.mu.Lock()
	values := make([]*batch, 0, len(s.batches))
	for _, b := range s.batches {
		values = append(values, b)
	}
	s.mu.Unlock()
	out := make([]BatchView, 0, len(values))
	for _, b := range values {
		out = append(out, s.batchView(b))
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].CreatedAt.After(out[j-1].CreatedAt); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func (s *Service) CancelBatch(id string) error {
	s.mu.Lock()
	b := s.batches[id]
	s.mu.Unlock()
	if b == nil {
		return ErrBatchNotFound
	}
	b.mu.Lock()
	if b.cancelled {
		b.mu.Unlock()
		return nil
	}
	b.cancelled = true
	b.updatedAt = time.Now().UTC()
	if b.cancel != nil {
		b.cancel()
	}
	b.mu.Unlock()
	return nil
}
