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
		return updateMuseRecord(tx, admin, id, patch)
	})
}

// updateMuseRecord commits the first registration result and its statistic
// in one transaction. Follow-up steps never change that result.
func updateMuseRecord(tx *gorm.DB, admin uint64, id string, patch account.MuseRecordUpdate) error {
	var row museRegistrationRecordModel
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("admin_id=? AND id=? AND finished_at IS NULL", admin, id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) && patch.AccountID == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if patch.Event.Step == "expired" {
		if row.ExpiresAt.After(patch.Event.At) {
			return nil
		}
		patch.Event.At = row.ExpiresAt
		if row.Result == "" {
			patch.Result = "failed"
		}
	}
	// A preflight may have used a backup. Freeze attribution with the first
	// durable result, so recovery and email changes cannot move a sample.
	if row.Result == "" && patch.GroupID != "" && patch.GroupID != row.GroupID {
		row.GroupID, row.GroupName = patch.GroupID, patch.GroupName
	}
	if patch.Attempted || patch.Event.Step == "connecting" || patch.Event.Step == "waiting" || patch.Event.Step == "otp_sent" {
		row.Attempted = true
	}
	if patch.AccountID != 0 && row.AccountID != 0 && row.AccountID != patch.AccountID {
		return repository.ErrConflict
	}
	if patch.Finish && row.AccountID != 0 && row.Result != "" && patch.Result != "" {
		patch.Result = ""
		patch.Event.Step = "finished"
		patch.ErrorCode = ""
	}
	// Repeated changes are separate events even when there is no intermediate step.
	appendStep := func(last, step string) bool {
		return step != last || step == "proxy_rotated" || step == "proxy_sid_rotated"
	}
	if len(patch.Earlier) != 0 || appendStep(row.LastStep, patch.Event.Step) {
		var events []account.MuseRecordEvent
		if err := json.Unmarshal([]byte(row.Timeline), &events); err != nil {
			return err
		}
		last := row.LastStep
		add := func(event account.MuseRecordEvent) {
			if appendStep(last, event.Step) {
				events = append(events, event)
				last = event.Step
			}
		}
		for _, event := range patch.Earlier {
			add(event)
		}
		add(patch.Event)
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
	if patch.Result != "" && row.Result == "" {
		row.Result = patch.Result
		if row.Attempted {
			sample := account.MuseRegistrationSample{
				TaskID: id, GroupID: row.GroupID, GroupName: row.GroupName,
				Outcome: account.MuseOutcomeForResult(row.Result), FinishedAt: patch.Event.At,
			}
			if err := recordRegistration(tx, sample); err != nil {
				return err
			}
		}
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
		row.FinishedAt = &patch.Event.At
		row.Status = row.Result
		if row.Status == "" {
			row.Status = "failed"
		}
		row.ErrorCode = patch.ErrorCode
		if patch.ErrorCode != "" {
			row.UpstreamStatus = patch.UpstreamStatus
			row.EncryptedUpstream = patch.EncryptedUpstream
		}
	}
	return tx.Model(&museRegistrationRecordModel{}).Where("admin_id=? AND id=? AND finished_at IS NULL", admin, id).Updates(&row).Error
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

// RegistrationResults is only used for IDs from a verified encrypted batch.
// Statistics outlive the private timeline and carry no mailbox information.
func (r *MuseTaskStore) RegistrationResults(ctx context.Context, admin uint64, ids []string) (map[string]string, error) {
	db := r.db.db.WithContext(ctx)
	var rows []museRegistrationRecordModel
	if err := db.Select("id,result").Where("admin_id=? AND id IN ? AND result<>''", admin, ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	results := make(map[string]string, len(rows))
	for _, row := range rows {
		results[row.ID] = row.Result
	}
	if len(results) < len(ids) {
		var samples []museRegistrationSampleModel
		if err := db.Select("task_id,outcome").Where("task_id IN ?", ids).Find(&samples).Error; err != nil {
			return nil, err
		}
		for _, sample := range samples {
			if results[sample.TaskID] == "" {
				results[sample.TaskID] = sample.Outcome.Result("")
			}
		}
	}
	return results, nil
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
	err := q.Omit("timeline", "encrypted_upstream").Order("created_at DESC,id DESC").Offset((page - 1) * size).Limit(size).Find(&rows).Error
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
