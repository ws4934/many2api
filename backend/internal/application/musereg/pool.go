package musereg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

var repositoryErrNotFound = repository.ErrNotFound

const poolCredentialPrefix = emailpool.CredentialPrefix

type PoolEntryView struct {
	CanLogin       bool       `json:"canLogin,omitempty"`
	CanReview      bool       `json:"canReview,omitempty"`
	ID             uint64     `json:"id"`
	Kind           string     `json:"kind"`
	Provider       string     `json:"provider"`
	Email          string     `json:"email"`
	Domain         string     `json:"domain,omitempty"`
	Status         string     `json:"status"`
	UsedAt         *time.Time `json:"usedAt,omitempty"`
	UsedFor        string     `json:"usedFor,omitempty"`
	State          string     `json:"state"`
	AccountID      uint64     `json:"accountId,omitempty"`
	ReservedUntil  *time.Time `json:"reservedUntil,omitempty"`
	RetryAt        *time.Time `json:"retryAt,omitempty"`
	LastVerifiedAt *time.Time `json:"lastVerifiedAt,omitempty"`
	LastError      string     `json:"lastError,omitempty"`
	HasCredential  bool       `json:"hasCredential"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

type PoolImportResult struct {
	Imported int             `json:"imported"`
	Skipped  int             `json:"skipped"`
	Entries  []PoolEntryView `json:"entries"`
}

func (s *Service) encryptPoolCredential(credential string) (string, error) {
	if s.cipher == nil {
		return "", errors.New("缺少凭据加密器")
	}
	encrypted, err := s.cipher.Encrypt(credential)
	if err != nil {
		return "", err
	}
	return poolCredentialPrefix + encrypted, nil
}

func (s *Service) decryptPoolCredential(metadata string) (string, error) {
	if !strings.HasPrefix(metadata, poolCredentialPrefix) {
		return "", errors.New("邮箱池条目缺少可用凭据")
	}
	if s.cipher == nil {
		return "", errors.New("缺少凭据解密器")
	}
	return s.cipher.Decrypt(strings.TrimPrefix(metadata, poolCredentialPrefix))
}

func hasPoolCredential(metadata string) bool {
	return strings.HasPrefix(metadata, poolCredentialPrefix) && len(metadata) > len(poolCredentialPrefix)
}

func poolEntryView(entry emailpool.Entry) PoolEntryView {
	return PoolEntryView{
		ID: entry.ID, Kind: entry.Kind, Provider: entry.Provider, Email: entry.Email, Domain: entry.Domain,
		Status: entry.Status, UsedAt: entry.UsedAt, UsedFor: entry.UsedFor,
		State: entry.State(time.Now()), AccountID: entry.AccountID, ReservedUntil: entry.ReservedUntil, RetryAt: entry.RetryAt, LastVerifiedAt: entry.LastVerifiedAt, LastError: entry.LastError,
		HasCredential: hasPoolCredential(entry.Metadata),
		CreatedAt:     entry.CreatedAt, UpdatedAt: entry.UpdatedAt,
	}
}

type PoolPage[T any] struct {
	Items    []T   `json:"items"`
	Page     int   `json:"page"`
	PageSize int   `json:"pageSize"`
	Total    int64 `json:"total"`
}

type AvailableAddress struct {
	ID    uint64 `json:"id"`
	Email string `json:"email"`
}

func (s *Service) poolRows(ctx context.Context, q repository.EmailPoolQuery, page, size int) ([]repository.EmailPoolSummary, int64, error) {
	if s.pool == nil {
		return nil, 0, errors.New("邮箱池未初始化")
	}
	if page < 1 || page > 10000000 || size < 1 || size > 100 || len(q.Search) > 320 {
		return nil, 0, InputError("无效的筛选或分页参数")
	}
	q.Offset, q.Limit = (page-1)*size, size
	return s.pool.QueryEmailPool(ctx, q)
}

func poolViews(rows []repository.EmailPoolSummary) []PoolEntryView {
	items := make([]PoolEntryView, 0, len(rows))
	for _, row := range rows {
		item := poolEntryView(row.Entry)
		item.HasCredential = row.HasCredential
		pendingBound := row.PrimaryBinding && item.State == emailpool.Bound && row.Health == emailpool.Bound &&
			slices.Contains([]string{"waitlist", "age", "face", "checkpoint"}, row.LastError)
		item.CanReview = row.Kind == emailpool.KindGmail && (row.HasCredential || row.Provider == "manual") && !row.Disabled && row.ReservedUntil == nil &&
			(pendingBound || item.State == emailpool.Review && row.Health == emailpool.Review)
		item.CanLogin = item.CanReview || (row.PrimaryBinding && item.State == emailpool.Bound && row.Health == emailpool.Bound &&
			!row.Disabled && row.ReservedUntil == nil && (row.HasCredential || row.Provider == "manual"))
		if row.Kind == emailpool.KindDomain {
			item.CanLogin = !row.Disabled && row.ReservedUntil == nil &&
				((item.State == emailpool.Review && row.Health == emailpool.Review) ||
					(row.PrimaryBinding && item.State == emailpool.Bound && row.Health == emailpool.Bound))
		}
		items = append(items, item)
	}
	return items
}

func (s *Service) EmailPoolPage(ctx context.Context, kind, search, filter string, id uint64, page, size int) (PoolPage[PoolEntryView], error) {
	switch filter {
	case "", "available", "domain-login", "login", "reviewable", "waitlist", "verification", "review", "bound", "reserved", "unavailable":
	default:
		return PoolPage[PoolEntryView]{}, InputError("无效的邮箱状态")
	}
	rows, total, err := s.poolRows(ctx, repository.EmailPoolQuery{Kind: strings.TrimSpace(kind), Search: strings.TrimSpace(search), Filter: filter, ID: id}, page, size)
	return PoolPage[PoolEntryView]{Items: poolViews(rows), Total: total, Page: page, PageSize: size}, err
}

func (s *Service) AvailableAddresses(ctx context.Context, id uint64, search string, page, size int) (PoolPage[AvailableAddress], error) {
	rows, total, err := s.poolRows(ctx, repository.EmailPoolQuery{AvailableOnly: true, ID: id, Search: strings.TrimSpace(search)}, page, size)
	items := make([]AvailableAddress, 0, len(rows))
	for _, row := range rows {
		items = append(items, AvailableAddress{ID: row.ID, Email: row.Email})
	}
	return PoolPage[AvailableAddress]{Items: items, Total: total, Page: page, PageSize: size}, err
}

// Keep unpaged clients compatible without materializing mailbox credentials.
func (s *Service) ListEmailPool(ctx context.Context, kind string) ([]PoolEntryView, error) {
	if s.pool == nil {
		return nil, errors.New("邮箱池未初始化")
	}
	rows, _, err := s.pool.QueryEmailPool(ctx, repository.EmailPoolQuery{Kind: strings.TrimSpace(kind)})
	return poolViews(rows), err
}

// ImportEmailPoolLines validates Gmail credential lines
// and stores them as unused pool entries. Credentials are encrypted at rest.
func (s *Service) ImportEmailPoolLines(ctx context.Context, lines []string) (PoolImportResult, error) {
	return s.ImportPool(ctx, lines, true)
}

func (s *Service) ImportPool(ctx context.Context, lines []string, includeEntries bool) (PoolImportResult, error) {
	if s.pool == nil {
		return PoolImportResult{}, errors.New("邮箱池未初始化")
	}
	parsed := make([]mailInput, 0, len(lines))
	seenInput := map[string]bool{}
	for index, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		item, err := parseBatchLine(line)
		if err != nil {
			return PoolImportResult{}, InputError(fmt.Sprintf("第 %d 行：%v", index+1, err))
		}
		key := item.Email
		if seenInput[key] {
			continue
		}
		seenInput[key] = true
		parsed = append(parsed, item)
	}
	if len(parsed) == 0 {
		return PoolImportResult{}, InputError("请输入至少一行 Gmail 凭据")
	}
	_, count, err := s.importGmail(ctx, parsed, false)
	if err != nil {
		return PoolImportResult{}, err
	}
	result := PoolImportResult{Imported: count, Skipped: len(parsed) - count, Entries: []PoolEntryView{}}
	if includeEntries {
		result.Entries, _ = s.ListEmailPool(ctx, emailpool.KindGmail)
	}
	return result, nil
}

// ICloudAliasCounts and SyncICloudAliases cover the alias inventory shared by
// Muse rebinding and ChatGPT registration.
func (s *Service) ICloudAliasCounts(ctx context.Context) (emailpool.AliasCounts, error) {
	if s.pool == nil {
		return emailpool.AliasCounts{}, errors.New("邮箱池未初始化")
	}
	return s.pool.ICloudAliasCounts(ctx)
}

func (s *Service) SyncICloudAliases(ctx context.Context) (emailpool.AliasSync, error) {
	if s.pool == nil {
		return emailpool.AliasSync{}, errors.New("邮箱池未初始化")
	}
	cfg, _ := s.snapshot()
	mail := s.providerConfig(cfg, "icloud", "")
	if !mail.OmniMailConfigured() {
		return emailpool.AliasSync{}, InputError("请先在 Muse 设置中配置 OmniMail")
	}
	provider := emailprovider.NewOmniMailProvider(mail, emailpool.KindICloud)
	defer provider.Close()
	return provider.SyncAliases(ctx)
}

func (s *Service) ReleaseEmailPoolEntry(ctx context.Context, id uint64) error {
	if s.pool == nil {
		return errors.New("邮箱池未初始化")
	}
	if id == 0 {
		return InputError("邮箱池条目 ID 无效")
	}
	if err := s.pool.ReleaseEmailPoolByID(ctx, id); err != nil {
		if errors.Is(err, repositoryErrNotFound) {
			return InputError("邮箱不存在、正在使用或仍绑定账号")
		}
		return err
	}
	return nil
}

func (s *Service) DeleteEmailPoolEntry(ctx context.Context, id uint64) error {
	if s.pool == nil {
		return errors.New("邮箱池未初始化")
	}
	if id == 0 {
		return InputError("邮箱池条目 ID 无效")
	}
	if err := s.pool.DeleteEmailPoolEntry(ctx, id); err != nil {
		if errors.Is(err, repositoryErrNotFound) {
			return InputError("邮箱不存在、正在使用或仍绑定账号")
		}
		return err
	}
	return nil
}

func (s *Service) importGmail(ctx context.Context, parsed []mailInput, replace bool) ([]emailpool.Entry, int, error) {
	values := make([]emailpool.Entry, 0, len(parsed))
	for _, entry := range parsed {
		metadata, err := s.encryptPoolCredential(entry.Credential)
		if err != nil {
			return nil, 0, err
		}
		_, domain, _ := strings.Cut(entry.Email, "@")
		values = append(values, emailpool.Entry{Email: entry.Email, Domain: domain, Provider: entry.Provider, Metadata: metadata})
	}
	entries, count, err := s.pool.ImportGmail(ctx, values, replace)
	if errors.Is(err, repository.ErrConflict) {
		err = InputError("邮箱正在使用或已停用，未更新本批凭据")
	}
	return entries, count, err
}

func (s *Service) SetPoolDisabled(ctx context.Context, id uint64, disabled bool) error {
	if id == 0 || s.pool == nil {
		return InputError("邮箱不可用")
	}
	err := s.pool.SetPoolDisabled(ctx, id, disabled)
	if errors.Is(err, repository.ErrConflict) {
		return InputError("只能修改未占用的邮箱")
	}
	return err
}

type managedGmail struct {
	ClientID     string `json:"clientId"`
	RefreshToken string `json:"refreshToken"`
}

func (s *Service) mailboxCredential(entry emailpool.Entry, cfg Config) (string, error) {
	raw, err := s.decryptPoolCredential(entry.Metadata)
	if err != nil || entry.Provider != "gmail_oauth" {
		return raw, err
	}
	var value managedGmail
	if json.Unmarshal([]byte(raw), &value) != nil {
		// Earlier OAuth entries bundled a secret. Never use this copy.
		parts := strings.Split(raw, "----")
		if len(parts) != 3 {
			return "", emailprovider.ErrAuthorization
		}
		value = managedGmail{parts[0], parts[2]}
	}
	if value.ClientID == "" || value.ClientID != strings.TrimSpace(cfg.GmailOAuthClientID) || value.RefreshToken == "" || strings.TrimSpace(cfg.GmailOAuthClientSecret) == "" {
		return "", InputError("Gmail 授权应用配置已变更，请检查设置或重新授权")
	}
	return strings.Join([]string{value.ClientID, cfg.GmailOAuthClientSecret, value.RefreshToken}, "----"), nil
}

func (s *Service) settle(owner, state string, accountID uint64, reason string) error {
	if owner == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := s.pool.SettleReservation(ctx, owner, state, accountID, reason)
	if err != nil {
		s.logger.Error("muse_mailbox_settlement_failed", "state", state)
	}
	return err
}
