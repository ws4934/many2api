package relational

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type museRegistrationRecordModel account.MuseRegistrationRecord

func (museRegistrationRecordModel) TableName() string { return "muse_registration_records" }

func (r *MuseTaskStore) CreateRecords(ctx context.Context, rows []account.MuseRegistrationRecord) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.db.WithContext(ctx).Model(&museRegistrationRecordModel{}).Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(rows, 40).Error
}

func (r *MuseTaskStore) UpdateRecord(ctx context.Context, admin uint64, id string, patch account.MuseRecordUpdate) error {
	return r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row museRegistrationRecordModel
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("admin_id=? AND id=? AND finished_at IS NULL", admin, id).Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if patch.Event.Step == "expired" && row.ExpiresAt.After(patch.Event.At) {
			return nil
		}
		var events []account.MuseRecordEvent
		if err := json.Unmarshal([]byte(row.Timeline), &events); err != nil {
			return err
		}
		if row.LastStep != patch.Event.Step {
			events = append(events, patch.Event)
			if len(events) > 256 {
				events = append(events[:1], events[len(events)-255:]...)
			}
			encoded, err := json.Marshal(events)
			if err != nil {
				return err
			}
			row.Timeline = string(encoded)
		}
		row.Status = "running"
		row.LastStep, row.UpdatedAt = patch.Event.Step, patch.Event.At
		if patch.Result != "" {
			row.Result = patch.Result
		}
		if patch.AccountID != 0 {
			row.AccountID = patch.AccountID
		}
		if patch.EncryptedTarget != "" {
			row.EncryptedTarget = patch.EncryptedTarget
		}
		if !patch.ExpiresAt.IsZero() {
			row.ExpiresAt = patch.ExpiresAt
		}
		if patch.Finish {
			row.FinishedAt = &row.UpdatedAt
			row.Status = row.Result
			if row.Status == "" {
				row.Status = "failed"
			}
			row.ErrorCode = patch.ErrorCode
		}
		return tx.Model(&museRegistrationRecordModel{}).Where("admin_id=? AND id=? AND finished_at IS NULL", admin, id).Updates(&row).Error
	})
}

func (r *MuseTaskStore) ExpireRecords(ctx context.Context, now time.Time) error {
	var rows []museRegistrationRecordModel
	err := r.db.db.WithContext(ctx).Select("id,admin_id").Where("finished_at IS NULL AND expires_at<=?", now).Limit(100).Find(&rows).Error
	if err != nil {
		return err
	}
	for _, row := range rows {
		err = r.UpdateRecord(ctx, row.AdminID, row.ID, account.MuseRecordUpdate{Event: account.MuseRecordEvent{At: now, Step: "expired"}, Finish: true, ErrorCode: "interrupted"})
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *MuseTaskStore) ListRecords(ctx context.Context, admin uint64, status string, page, size int) ([]account.MuseRegistrationRecord, int64, error) {
	q := r.db.db.WithContext(ctx).Model(&museRegistrationRecordModel{}).Where("admin_id=?", admin)
	if status != "" {
		q = q.Where("status=?", status)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []account.MuseRegistrationRecord
	err := q.Omit("timeline").Order("created_at DESC,id DESC").Offset((page - 1) * size).Limit(size).Find(&rows).Error
	return rows, total, err
}

func (r *MuseTaskStore) GetRecord(ctx context.Context, admin uint64, id string) (account.MuseRegistrationRecord, error) {
	var row museRegistrationRecordModel
	err := r.db.db.WithContext(ctx).Where("admin_id=? AND id=?", admin, id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = repository.ErrNotFound
	}
	return account.MuseRegistrationRecord(row), err
}

func (r *MuseTaskStore) ClearFinishedRecords(ctx context.Context, admin uint64) (int64, error) {
	result := r.db.db.WithContext(ctx).Where("admin_id=? AND finished_at IS NOT NULL", admin).Delete(&museRegistrationRecordModel{})
	return result.RowsAffected, result.Error
}
