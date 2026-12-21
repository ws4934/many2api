package relational

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type emailPoolEntryModel struct {
	ID             uint64 `gorm:"primaryKey;autoIncrement"`
	Kind           string `gorm:"size:16;not null;uniqueIndex:uidx_registration_email_pools_kind_email,priority:1"`
	Provider       string `gorm:"size:32;not null;default:''"`
	Email          string `gorm:"size:320;not null;uniqueIndex:uidx_registration_email_pools_kind_email,priority:2"`
	Domain         string `gorm:"size:255;not null;default:''"`
	Status         string `gorm:"size:16;not null;default:'unused';check:chk_registration_email_pools_status,status IN ('unused','used')"`
	UsedAt         *time.Time
	UsedFor        string     `gorm:"size:255;not null;default:''"`
	Metadata       string     `gorm:"type:text;not null;default:''"`
	AccountID      uint64     `gorm:"not null;default:0"`
	Disabled       bool       `gorm:"not null;default:false"`
	Health         string     `gorm:"size:16;not null;default:''"`
	ReservedUntil  *time.Time `gorm:"index"`
	RetryAt        *time.Time
	LastVerifiedAt *time.Time
	LastError      string `gorm:"size:96;not null;default:''"`
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (emailPoolEntryModel) TableName() string { return "registration_email_pools" }

type EmailPoolRepository struct{ db *Database }

func NewEmailPoolRepository(db *Database) *EmailPoolRepository {
	return &EmailPoolRepository{db: db}
}

func normalizePoolEmail(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// EmailInventory avoids loading any mailbox addresses or encrypted payloads.
func (r *EmailPoolRepository) EmailInventory(ctx context.Context) ([]emailpool.Inventory, error) {
	var rows []emailpool.Inventory
	err := r.db.db.WithContext(ctx).Model(&emailPoolEntryModel{}).
		Select(`kind, COUNT(*) AS total,
			SUM(CASE WHEN status = ? THEN 1 ELSE 0 END) AS used,
			SUM(CASE WHEN metadata LIKE ? THEN 1 ELSE 0 END) AS stored`,
			emailpool.StatusUsed, emailpool.CredentialPrefix+"_%").
		Group("kind").Order("kind").Scan(&rows).Error
	return rows, err
}

// The management list projects only the presence flag. The address picker
// uses exactly the same eligibility criteria as the atomic claim.
func (r *EmailPoolRepository) QueryEmailPool(ctx context.Context, q repository.EmailPoolQuery) ([]repository.EmailPoolSummary, int64, error) {
	db := r.db.db.WithContext(ctx).Model(&emailPoolEntryModel{}).Where("kind<>?", emailpool.KindICloudRelay)
	if q.AvailableOnly {
		db = availableMail(db, emailpool.KindGmail, time.Now().UTC())
	} else if q.Kind != "" {
		db = db.Where("kind=?", q.Kind)
	}
	if q.ID != 0 {
		db = db.Where("id=?", q.ID)
	}
	if q.ExactEmail != "" {
		db = db.Where("email=?", normalizePoolEmail(q.ExactEmail))
	}
	if q.Search != "" {
		term := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(normalizePoolEmail(q.Search))
		db = db.Where("LOWER(email) LIKE ? ESCAPE '!'", "%"+term+"%")
	}
	var total int64
	if q.Limit > 0 {
		if err := db.Count(&total).Error; err != nil {
			return nil, 0, err
		}
		db = db.Limit(q.Limit).Offset(q.Offset)
	}
	if q.AvailableOnly {
		db = db.Select("id,email")
	} else {
		db = db.Select(`id,kind,provider,email,domain,status,used_at,used_for,account_id,disabled,health,
			reserved_until,retry_at,last_verified_at,last_error,created_at,updated_at,
			(substr(metadata,1,?)=? AND length(metadata)>?) AS has_credential`,
			len(emailpool.CredentialPrefix), emailpool.CredentialPrefix, len(emailpool.CredentialPrefix))
	}
	var rows []repository.EmailPoolSummary
	if err := db.Order("id ASC").Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	if q.Limit == 0 {
		total = int64(len(rows))
	}
	return rows, total, nil
}

func (r *EmailPoolRepository) ListEmailPool(ctx context.Context, kind string) ([]emailpool.Entry, error) {
	var rows []emailPoolEntryModel
	query := r.db.db.WithContext(ctx)
	if strings.TrimSpace(kind) != "" {
		query = query.Where("kind = ?", strings.TrimSpace(kind))
	}
	if err := query.Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]emailpool.Entry, 0, len(rows))
	for _, row := range rows {
		out = append(out, emailpool.Entry(row))
	}
	return out, nil
}

func availableMail(db *gorm.DB, kind string, now time.Time) *gorm.DB {
	return db.Where("kind = ? AND status = ? AND metadata LIKE ?", kind, emailpool.StatusUnused, emailpool.CredentialPrefix+"_%").
		Where("disabled=false AND health<>? AND (retry_at IS NULL OR retry_at <= ?)", emailpool.Invalid, now)
}

func (r *EmailPoolRepository) ClaimRegistrationEmail(ctx context.Context, kind string, id uint64, usedFor string) (emailpool.Entry, error) {
	db := r.db.db.WithContext(ctx)
	now := time.Now().UTC()
	candidate := availableMail(db.Model(&emailPoolEntryModel{}), kind, now).Select("id").Order("id ASC").Limit(1)
	if id != 0 {
		candidate = candidate.Where("id = ?", id)
	}
	if r.db.dialect == "postgres" {
		candidate = candidate.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
	}
	// Select and claim in one statement. A concurrent batch must see the same
	// used flag, and a deleted selection must never be inserted again.
	var row emailPoolEntryModel
	result := db.Model(&row).Clauses(clause.Returning{}).
		Where("id = (?) AND status = ? AND disabled=false AND health<>? AND (retry_at IS NULL OR retry_at <= ?)", candidate, emailpool.StatusUnused, emailpool.Invalid, now).
		Updates(map[string]any{"status": emailpool.StatusUsed, "used_at": now, "used_for": usedFor, "reserved_until": now.Add(preflightTTL), "last_error": "", "health": "", "retry_at": nil, "updated_at": now})
	if result.Error != nil {
		return emailpool.Entry{}, result.Error
	}
	if result.RowsAffected != 1 {
		return emailpool.Entry{}, repository.ErrNotFound
	}
	return emailpool.Entry(row), nil
}

func (r *EmailPoolRepository) ReleaseRegistrationEmail(ctx context.Context, id uint64, usedFor string) error {
	return r.db.db.WithContext(ctx).Model(&emailPoolEntryModel{}).
		Where("id = ? AND used_for = ? AND status = ?", id, usedFor, emailpool.StatusUsed).
		Updates(freeMailbox(time.Now().UTC())).Error
}

func (r *EmailPoolRepository) AddEmailPoolEntry(ctx context.Context, value emailpool.Entry) error {
	email := normalizePoolEmail(value.Email)
	if email == "" {
		return errors.New("email pool entry requires email")
	}
	now := time.Now().UTC()
	row := emailPoolEntryModel{
		Kind: value.Kind, Provider: value.Provider, Email: email, Domain: value.Domain,
		Status: emailpool.StatusUnused, UsedFor: value.UsedFor, Metadata: value.Metadata,
		CreatedAt: now, UpdatedAt: now,
	}
	if value.Status == emailpool.StatusUsed {
		row.Status = emailpool.StatusUsed
		row.UsedAt = value.UsedAt
	}
	return r.db.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "kind"}, {Name: "email"}},
		DoNothing: true,
	}).Create(&row).Error
}

func (r *EmailPoolRepository) MarkEmailPoolUsed(ctx context.Context, kind, provider, email, domain, usedFor string) error {
	email = normalizePoolEmail(email)
	if email == "" {
		return errors.New("email pool entry requires email")
	}
	now := time.Now().UTC()
	until := now.Add(preflightTTL)
	row := emailPoolEntryModel{
		ReservedUntil: &until, Kind: kind, Provider: provider, Email: email, Domain: domain,
		Status: emailpool.StatusUsed, UsedAt: &now, UsedFor: usedFor,
		CreatedAt: now, UpdatedAt: now,
	}
	result := r.db.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "kind"}, {Name: "email"}},
		DoUpdates: clause.Assignments(map[string]any{
			"status": emailpool.StatusUsed, "used_at": now, "used_for": usedFor,
			"provider": provider, "domain": domain, "reserved_until": until, "updated_at": now,
		}),
		Where: clause.Where{Exprs: []clause.Expression{clause.Eq{
			Column: clause.Column{Table: clause.CurrentTable, Name: "status"}, Value: emailpool.StatusUnused,
		}, clause.Eq{Column: clause.Column{Table: clause.CurrentTable, Name: "disabled"}, Value: false}}},
	}).Create(&row)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return repository.ErrConflict
	}
	return nil
}

func (r *EmailPoolRepository) ReleaseEmailPool(ctx context.Context, kind, email string) error {
	email = normalizePoolEmail(email)
	now := time.Now().UTC()
	return r.db.db.WithContext(ctx).Model(&emailPoolEntryModel{}).
		Where("kind = ? AND email = ?", kind, email).
		Updates(freeMailbox(now)).Error
}

func (r *EmailPoolRepository) IsEmailPoolUsed(ctx context.Context, kind, email string) (bool, error) {
	email = normalizePoolEmail(email)
	var count int64
	err := r.db.db.WithContext(ctx).Model(&emailPoolEntryModel{}).
		Where("kind = ? AND email = ? AND status = ?", kind, email, emailpool.StatusUsed).
		Count(&count).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return count > 0, err
}

func (r *EmailPoolRepository) ReleaseEmailPoolByID(ctx context.Context, id uint64) error {
	if id == 0 {
		return errors.New("email pool entry id required")
	}
	now := time.Now().UTC()
	result := r.db.db.WithContext(ctx).Model(&emailPoolEntryModel{}).Where("id = ? AND status = ? AND reserved_until IS NULL AND account_id=0", id, emailpool.StatusUsed).
		Updates(freeMailbox(now))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return repository.ErrNotFound
	}
	return nil
}

func (r *EmailPoolRepository) ReleaseEmailPoolByEmail(ctx context.Context, email string) error {
	email = normalizePoolEmail(email)
	if email == "" {
		return nil
	}
	now := time.Now().UTC()
	return r.db.db.WithContext(ctx).Model(&emailPoolEntryModel{}).
		Where("email = ? AND status = ?", email, emailpool.StatusUsed).
		Updates(freeMailbox(now)).Error
}

func (r *EmailPoolRepository) DeleteEmailPoolEntry(ctx context.Context, id uint64) error {
	if id == 0 {
		return errors.New("email pool entry id required")
	}
	result := r.db.db.WithContext(ctx).Where("id = ? AND status=? AND reserved_until IS NULL AND account_id=0", id, emailpool.StatusUnused).Delete(&emailPoolEntryModel{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return repository.ErrNotFound
	}
	return nil
}

// SaveEmailPoolCredential inserts a pooled credential or refreshes its
// encrypted metadata without changing its used/unused status.
func (r *EmailPoolRepository) SaveEmailPoolCredential(ctx context.Context, value emailpool.Entry) error {
	email := normalizePoolEmail(value.Email)
	if email == "" {
		return errors.New("email pool entry requires email")
	}
	now := time.Now().UTC()
	row := emailPoolEntryModel{
		Kind: value.Kind, Provider: value.Provider, Email: email, Domain: value.Domain,
		Status: emailpool.StatusUnused, Metadata: value.Metadata, CreatedAt: now, UpdatedAt: now,
	}
	return r.db.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "kind"}, {Name: "email"}},
		DoUpdates: clause.Assignments(map[string]any{
			"provider": value.Provider, "domain": value.Domain, "metadata": value.Metadata, "updated_at": now,
			"retry_at": nil, "last_error": "", "health": gorm.Expr("CASE WHEN registration_email_pools.status='used' THEN registration_email_pools.health ELSE '' END"),
		}),
	}).Create(&row).Error
}

const preflightTTL = 3 * time.Minute

func freeMailbox(now time.Time) map[string]any {
	return map[string]any{"status": emailpool.StatusUnused, "used_at": nil, "used_for": "", "reserved_until": nil, "account_id": 0, "last_error": "", "retry_at": nil, "health": "", "updated_at": now}
}

func (r *EmailPoolRepository) GetPoolEntry(ctx context.Context, id uint64) (emailpool.Entry, error) {
	var row emailPoolEntryModel
	err := r.db.db.WithContext(ctx).Where("id=?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = repository.ErrNotFound
	}
	return emailpool.Entry(row), err
}

func (r *EmailPoolRepository) SetPoolDisabled(ctx context.Context, id uint64, disabled bool) error {
	return changedOne(r.db.db.WithContext(ctx).Model(&emailPoolEntryModel{}).Where("id=? AND status=?", id, emailpool.StatusUnused).Update("disabled", disabled))
}

func changedOne(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return repository.ErrConflict
	}
	return nil
}

// Select only IDs and addresses. Credentials are fetched by the atomic claim,
// never materialized while assembling a batch.
func (r *EmailPoolRepository) AvailableGmail(ctx context.Context, limit int) ([]emailpool.Entry, error) {
	var rows []emailpool.Entry
	err := availableMail(r.db.db.WithContext(ctx).Model(&emailPoolEntryModel{}), emailpool.KindGmail, time.Now().UTC()).Select("id,email").
		Order("id").Limit(limit).Find(&rows).Error
	return rows, err
}

// Manual verification does not create inventory, but cannot bypass an
// existing task or account that owns the destination address.
func (r *EmailPoolRepository) ReserveIfPooled(ctx context.Context, email, owner string) (bool, error) {
	db := r.db.db.WithContext(ctx)
	var rows []emailPoolEntryModel
	if err := db.Select("id").Where("email=?", normalizePoolEmail(email)).Limit(2).Find(&rows).Error; err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return false, nil
	}
	if len(rows) != 1 {
		return false, repository.ErrConflict
	}
	now := time.Now().UTC()
	err := changedOne(db.Model(&emailPoolEntryModel{}).Where("id=? AND status=? AND disabled=false", rows[0].ID, emailpool.StatusUnused).
		Updates(map[string]any{"status": emailpool.StatusUsed, "used_for": owner, "used_at": now, "reserved_until": now.Add(preflightTTL)}))
	return err == nil, err
}

// A preflight lease may expire automatically. Once delivery can have started,
// expiry must leave the mailbox unavailable until the outcome is reconciled.
func (r *EmailPoolRepository) ProtectReservation(ctx context.Context, owner string, until time.Time) error {
	now := time.Now().UTC()
	return changedOne(r.db.db.WithContext(ctx).Model(&emailPoolEntryModel{}).
		Where("status=? AND used_for=? AND reserved_until > ?", emailpool.StatusUsed, owner, now).
		Updates(map[string]any{"health": emailpool.Reserved, "reserved_until": until, "last_verified_at": now}))
}

func (r *EmailPoolRepository) ExpireReservations(ctx context.Context, now time.Time) error {
	db := r.db.db.WithContext(ctx)
	if err := db.Model(&emailPoolEntryModel{}).Where("reserved_until <= ? AND health <> ?", now, emailpool.Reserved).Updates(freeMailbox(now)).Error; err != nil {
		return err
	}
	return db.Model(&emailPoolEntryModel{}).Where("reserved_until <= ? AND health = ?", now, emailpool.Reserved).Updates(map[string]any{"reserved_until": nil, "health": emailpool.Review, "last_error": "interrupted"}).Error
}

func (r *EmailPoolRepository) SettleReservation(ctx context.Context, owner, state string, accountID uint64, reason string) error {
	now := time.Now().UTC()
	values := freeMailbox(now)
	switch state {
	case emailpool.Bound, emailpool.Review:
		if state == emailpool.Bound && accountID == 0 {
			return repository.ErrConflict
		}
		values = map[string]any{"account_id": accountID, "health": state, "reserved_until": nil, "updated_at": now}
	case emailpool.Invalid:
		values["health"] = state
	case emailpool.Cooldown:
		values["health"] = state
		values["retry_at"] = now.Add(2 * time.Minute)
	case emailpool.Available:
	default:
		return repository.ErrConflict
	}
	values["last_error"] = reason
	return changedOne(r.db.db.WithContext(ctx).Model(&emailPoolEntryModel{}).Where("used_for=? AND status=? AND reserved_until IS NOT NULL AND account_id=0", owner, emailpool.StatusUsed).Updates(values))
}

func (r *EmailPoolRepository) ImportGmail(ctx context.Context, values []emailpool.Entry, replace bool) ([]emailpool.Entry, int, error) {
	var rows []emailPoolEntryModel
	addresses := make([]string, 0, len(values))
	for _, entry := range values {
		addresses = append(addresses, entry.Email)
		rows = append(rows, emailPoolEntryModel{Email: entry.Email, Kind: emailpool.KindGmail, Domain: entry.Domain, Provider: entry.Provider, Metadata: entry.Metadata, Status: emailpool.StatusUnused})
	}
	var result []emailpool.Entry
	var count int
	err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		conflict := clause.OnConflict{Columns: []clause.Column{{Name: "kind"}, {Name: "email"}},
			DoUpdates: clause.AssignmentColumns([]string{"metadata", "provider", "health", "last_error", "retry_at", "updated_at"}),
			Where:     clause.Where{Exprs: []clause.Expression{gorm.Expr("registration_email_pools.status=? AND registration_email_pools.health=?", emailpool.StatusUnused, emailpool.Invalid)}},
		}
		if replace {
			conflict.Where = clause.Where{Exprs: []clause.Expression{gorm.Expr("registration_email_pools.status=? AND registration_email_pools.disabled=false", emailpool.StatusUnused)}}
		}
		op := tx.Clauses(conflict).CreateInBatches(rows, 50)
		if op.Error != nil {
			return op.Error
		}
		count = int(op.RowsAffected)
		if replace && count != len(rows) {
			return repository.ErrConflict
		}
		if !replace {
			return nil
		}
		for chunk := range slices.Chunk(addresses, 500) {
			var items []emailpool.Entry
			if err := tx.Model(&emailPoolEntryModel{}).Select("id,kind,email,provider").Where("kind=? AND email IN ?", emailpool.KindGmail, chunk).Find(&items).Error; err != nil {
				return err
			}
			result = append(result, items...)
		}
		return nil
	})
	return result, count, err
}
