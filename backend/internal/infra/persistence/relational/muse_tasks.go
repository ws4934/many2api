package relational

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Keep only routing metadata outside the encrypted task envelope. Auth
// sessions for other providers continue to use the configured runtime store.
type museTaskModel struct {
	SummaryUntil   *time.Time
	TaskType       string `gorm:"size:16"`
	CreatedAt      time.Time
	ID             string `gorm:"primaryKey;size:64"`
	Kind           string `gorm:"size:32;not null"`
	AdminID        uint64 `gorm:"not null;index"`
	Revision       uint64
	EncryptedState string `gorm:"type:text;not null"`
	Finished       bool
	ExpiresAt      time.Time `gorm:"index"`
	ReadyAt        time.Time `gorm:"index"`
}

func (museTaskModel) TableName() string { return "muse_tasks" }

type MuseTaskStore struct{ db *Database }

func NewMuseTaskStore(db *Database) *MuseTaskStore { return &MuseTaskStore{db: db} }
func (r *MuseTaskStore) Create(ctx context.Context, v account.AuthSession) error {
	if v.ID == "" || v.Provider != account.ProviderMuse || v.AdminID == 0 || v.EncryptedState == "" || !v.ExpiresAt.After(time.Now()) {
		return repository.ErrConflict
	}
	row := museTaskModel{TaskType: v.TaskType, ID: v.ID, Kind: v.Kind, AdminID: v.AdminID, EncryptedState: v.EncryptedState, Finished: v.Finished, ExpiresAt: v.ExpiresAt, ReadyAt: time.Now().Add(time.Minute)}
	return changedOne(r.db.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row))
}

// ActiveTaskIDs is used only for local capacity accounting, not session access.
func (r *MuseTaskStore) ActiveTaskIDs(ctx context.Context, ids []string, now time.Time) ([]string, error) {
	var active []string
	for chunk := range slices.Chunk(ids, 500) {
		var found []string
		if err := r.db.db.WithContext(ctx).Model(&museTaskModel{}).
			Where("id IN ? AND finished=false AND expires_at>?", chunk, now).Pluck("id", &found).Error; err != nil {
			return nil, err
		}
		active = append(active, found...)
	}
	return active, nil
}

func (r *MuseTaskStore) Get(ctx context.Context, id string, now time.Time) (account.AuthSession, error) {
	var row museTaskModel
	err := r.db.db.WithContext(ctx).Where("id=? AND (expires_at>? OR (finished=true AND summary_until>?))", id, now, now).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = repository.ErrNotFound
	}
	if err != nil {
		return account.AuthSession{}, err
	}
	return row.session(), nil
}

func (r *MuseTaskStore) Update(ctx context.Context, v account.AuthSession) error {
	return updateMuseTask(r.db.db.WithContext(ctx), v)
}

// Standalone re-login has no registration record or mailbox reservation.
// Only annotate the same primary binding if the credential is still current.
func (r *MuseTaskStore) FinishLoginDecision(ctx context.Context, v account.AuthSession, c account.Credential, decision string) error {
	if !v.Finished || !slices.Contains([]string{"waitlist", "age", "face", "checkpoint"}, decision) {
		return repository.ErrConflict
	}
	return r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := updateMuseTask(tx, v); err != nil {
			return err
		}
		unchanged := tx.Model(&accountCredentialModel{}).Select("1").Where("account_id=? AND encrypted_state=? AND encrypted_primary=? AND encrypted_refresh=?", c.ID, c.EncryptedState, c.EncryptedAccessToken, c.EncryptedRefreshToken)
		return tx.Model(&emailPoolEntryModel{}).
			Where("account_id=? AND email=? AND health='bound' AND reserved_until IS NULL AND "+primaryMailboxSQL, c.ID, normalizePoolEmail(c.Email)).
			Where("EXISTS (?)", unchanged).
			Updates(map[string]any{"last_error": decision, "updated_at": time.Now().UTC()}).Error
	})
}

func (r *MuseTaskStore) FinishWithRecord(ctx context.Context, v account.AuthSession, recordID string, change account.MuseRecordUpdate) error {
	return r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := updateMuseTask(tx, v); err != nil {
			return err
		}
		return finishMuseRecord(tx, v, recordID, change)
	})
}

// Match the exact reservation, not just the email. A late completion
// cannot take an address away from a newer task or a live account.
func settleRegistrationMailbox(tx *gorm.DB, id string, change account.MuseRecordUpdate) error {
	now := time.Now().UTC()
	claim := tx.Model(&emailPoolEntryModel{}).
		Where("id=? AND kind IN ('gmail','domain') AND status='used' AND used_for=? AND health='reserved' AND reserved_until IS NOT NULL", change.MailboxID, "register:"+id)
	if change.ReleaseMailbox {
		values := freeMailbox(now)
		switch change.ErrorCode {
		case "authorization_failed":
			values["health"], values["last_error"] = "invalid", change.ErrorCode
		case "mailbox_unavailable":
			values["health"], values["last_error"], values["retry_at"] = "cooldown", change.ErrorCode, now.Add(2*time.Minute)
		}
		result := unboundMailbox(claim.Session(&gorm.Session{})).Updates(values)
		if result.Error != nil || result.RowsAffected != 0 {
			return result.Error
		}
	}
	reason := cmp.Or(change.ErrorCode, change.Result, "interrupted")
	if change.Result == "checkpoint" || change.Result == "blocked" {
		reason = change.Result
	}
	return claim.Updates(endReview(now, reason)).Error
}

func updateMuseTask(tx *gorm.DB, v account.AuthSession) error {
	if v.Provider != account.ProviderMuse || v.EncryptedState == "" {
		return repository.ErrConflict
	}
	now := time.Now().UTC()
	ready := now.Add(time.Minute)
	if v.NextPollAt.After(now) {
		ready = v.NextPollAt
	}
	return changedOne(tx.Model(&museTaskModel{}).
		Where("id=? AND kind=? AND admin_id=? AND revision=? AND finished=false AND expires_at=? AND expires_at>?", v.ID, v.Kind, v.AdminID, v.Revision, v.ExpiresAt, now).
		Updates(map[string]any{"revision": v.Revision + 1, "encrypted_state": v.EncryptedState, "finished": v.Finished, "ready_at": ready}))
}
func (r *MuseTaskStore) Delete(ctx context.Context, id string) error {
	return r.db.db.WithContext(ctx).Where("id=?", id).Delete(&museTaskModel{}).Error
}

// Only recover stale checkpoints. The service renews running work; a
// compare-and-swap still precedes every non-repeatable external operation.
func (r *MuseTaskStore) Due(ctx context.Context, now time.Time, running []string) ([]account.AuthSession, error) {
	db := r.db.db.WithContext(ctx)
	if err := db.Where("expires_at<=? AND NOT EXISTS (SELECT 1 FROM muse_tasks t WHERE t.id=muse_task_starts.task_id AND t.finished=false)", now).Delete(&museStartModel{}).Error; err != nil {
		return nil, err
	}
	if err := db.Where("finished=true AND expires_at<=? AND (summary_until IS NULL OR summary_until<=?)", now, now).Delete(&museTaskModel{}).Error; err != nil {
		return nil, err
	}
	for ids := range slices.Chunk(running, 500) {
		if err := db.Model(&museTaskModel{}).Where("id IN ? AND finished=false", ids).Update("ready_at", now.Add(time.Minute)).Error; err != nil {
			return nil, err
		}
	}
	var rows []museTaskModel
	err := db.Model(&museTaskModel{}).Select("id,kind,admin_id").Where("kind IN ? AND finished=false AND ready_at<=? AND expires_at>?", []string{"muse_batch", "muse_register"}, now, now).Order("ready_at").Limit(100).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	var due []account.AuthSession
	for _, row := range rows {
		res := db.Model(&museTaskModel{}).Where("id=? AND ready_at<=? AND finished=false", row.ID, now).Update("ready_at", now.Add(time.Minute))
		if res.Error != nil {
			return nil, res.Error
		}
		if res.RowsAffected == 1 {
			due = append(due, account.AuthSession{ID: row.ID, Kind: row.Kind, AdminID: row.AdminID})
		}
	}
	return due, nil
}

func (r *MuseTaskStore) Recent(ctx context.Context, adminID uint64, now time.Time) ([]account.MuseTaskRef, error) {
	var rows []account.MuseTaskRef
	err := r.db.db.WithContext(ctx).Model(&museTaskModel{}).Select("id,task_type,created_at,finished").
		Where("admin_id=? AND task_type<>'' AND (expires_at>? OR (finished=true AND summary_until>?))", adminID, now, now).Order("finished ASC, created_at DESC").Limit(32).Find(&rows).Error
	return rows, err
}

func finishMuseRecord(tx *gorm.DB, v account.AuthSession, recordID string, change account.MuseRecordUpdate) error {
	if !change.Finish {
		if change.MailboxID != 0 {
			return repository.ErrConflict
		}
		return nil
	}
	if change.MailboxID != 0 {
		if !v.Finished || recordID != v.ID {
			return repository.ErrConflict
		}
		if err := settleRegistrationMailbox(tx, v.ID, change); err != nil {
			return err
		}
	}
	return updateMuseRecord(tx, v.AdminID, recordID, change)
}

func (row museTaskModel) session() account.AuthSession {
	return account.AuthSession{TaskType: row.TaskType, ID: row.ID, AdminID: row.AdminID, Provider: account.ProviderMuse, Kind: row.Kind, Revision: row.Revision, Finished: row.Finished, EncryptedState: row.EncryptedState, ExpiresAt: row.ExpiresAt}
}

// Return expired work to the internal finalizer, never the interactive API.
// Finalize children before their parent so a committed outcome wins over TTL.
func (r *MuseTaskStore) ExpiredWork(ctx context.Context, now time.Time) ([]account.AuthSession, error) {
	var rows []museTaskModel
	err := r.db.db.WithContext(ctx).Where("finished=false AND expires_at<=? AND kind IN ?", now, []string{"muse_register", "muse_batch"}).Order("CASE WHEN task_type='rebind' THEN 0 WHEN kind='muse_batch' THEN 2 ELSE 1 END, expires_at, id").Limit(64).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]account.AuthSession, len(rows))
	for i := range rows {
		out[i] = rows[i].session()
	}
	return out, nil
}

// Never extend an interactive deadline. Replace the encrypted work with a
// redacted, terminal-only receipt for one day and settle the exact claim
// in the same transaction. A duplicate sweeper loses the revision check.
func (r *MuseTaskStore) FinishExpired(ctx context.Context, v account.AuthSession, now time.Time, recordID string, change account.MuseRecordUpdate) error {
	if !v.Finished || v.ExpiresAt.After(now) || v.Provider != account.ProviderMuse || v.EncryptedState == "" {
		return repository.ErrConflict
	}
	return r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := changedOne(expiredRow(tx, v, now).Updates(map[string]any{
			"finished": true, "encrypted_state": v.EncryptedState, "summary_until": now.Add(24 * time.Hour), "revision": v.Revision + 1,
		})); err != nil {
			return err
		}
		return finishMuseRecord(tx, v, recordID, change)
	})
}

func expiredRow(tx *gorm.DB, v account.AuthSession, now time.Time) *gorm.DB {
	return tx.Model(&museTaskModel{}).Where("id=? AND kind=? AND admin_id=? AND revision=? AND finished=false AND expires_at=? AND expires_at<=?", v.ID, v.Kind, v.AdminID, v.Revision, v.ExpiresAt, now)
}

// An unreadable expired envelope cannot authorize any account operation.
func (r *MuseTaskStore) DiscardExpired(ctx context.Context, v account.AuthSession, now time.Time) error {
	return expiredRow(r.db.db.WithContext(ctx), v, now).Delete(&museTaskModel{}).Error
}
