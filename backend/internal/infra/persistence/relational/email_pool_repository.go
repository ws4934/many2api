package relational

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type emailPoolEntryModel struct {
	ID        uint64 `gorm:"primaryKey;autoIncrement"`
	Kind      string `gorm:"size:16;not null;uniqueIndex:uidx_registration_email_pools_kind_email,priority:1"`
	Provider  string `gorm:"size:32;not null;default:''"`
	Email     string `gorm:"size:320;not null;uniqueIndex:uidx_registration_email_pools_kind_email,priority:2"`
	Domain    string `gorm:"size:255;not null;default:''"`
	Status    string `gorm:"size:16;not null;default:'unused';check:chk_registration_email_pools_status,status IN ('unused','used')"`
	UsedAt    *time.Time
	UsedFor   string `gorm:"size:255;not null;default:''"`
	Metadata  string `gorm:"type:text;not null;default:''"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (emailPoolEntryModel) TableName() string { return "registration_email_pools" }

type EmailPoolRepository struct{ db *Database }

func NewEmailPoolRepository(db *Database) *EmailPoolRepository {
	return &EmailPoolRepository{db: db}
}

func normalizePoolEmail(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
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
		out = append(out, emailpool.Entry{
			ID: row.ID, Kind: row.Kind, Provider: row.Provider, Email: row.Email, Domain: row.Domain,
			Status: row.Status, UsedAt: row.UsedAt, UsedFor: row.UsedFor, Metadata: row.Metadata,
			CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		})
	}
	return out, nil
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
	row := emailPoolEntryModel{
		Kind: kind, Provider: provider, Email: email, Domain: domain,
		Status: emailpool.StatusUsed, UsedAt: &now, UsedFor: usedFor,
		CreatedAt: now, UpdatedAt: now,
	}
	result := r.db.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "kind"}, {Name: "email"}},
		DoUpdates: clause.Assignments(map[string]any{
			"status": emailpool.StatusUsed, "used_at": now, "used_for": usedFor,
			"provider": provider, "domain": domain, "updated_at": now,
		}),
		Where: clause.Where{Exprs: []clause.Expression{clause.Eq{
			Column: clause.Column{Table: clause.CurrentTable, Name: "status"}, Value: emailpool.StatusUnused,
		}}},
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
		Updates(map[string]any{"status": emailpool.StatusUnused, "used_at": nil, "used_for": "", "updated_at": now}).Error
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
