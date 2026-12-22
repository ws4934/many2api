package relational

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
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
			if patch.ErrorCode != "session_expired" {
				return nil
			}
		} else {
			patch.Event.At = row.ExpiresAt
		}
		if row.Result == "" {
			patch.Result = "failed"
		}
	}
	// A preflight may have used a backup. Freeze attribution with the first
	// durable result, so recovery and email changes cannot move a sample.
	if row.Result == "" && patch.GroupID != "" && patch.GroupID != row.GroupID {
		row.GroupID, row.GroupName = patch.GroupID, patch.GroupName
	}
	if patch.Attempted || patch.Event.Step == "proxy_check" || patch.Event.Step == "connecting" || patch.Event.Step == "waiting" || patch.Event.Step == "otp_sent" {
		row.Attempted = true
	}
	// Existing accounts share the private timeline, not new-registration statistics.
	if patch.LoginOnly || patch.Event.Step == "awaiting_login" || patch.Event.Step == "login_approved" {
		row.LoginOnly = true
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
		if row.Attempted && !row.LoginOnly {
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
	}
	update := tx.Model(&museRegistrationRecordModel{}).Where("admin_id=? AND id=? AND finished_at IS NULL", admin, id)
	if patch.EncryptedUpstream != "" || patch.VerificationKind != "" || (patch.Finish && patch.ErrorCode != "") {
		row.VerificationKind = patch.VerificationKind
		row.UpstreamStatus = patch.UpstreamStatus
		row.EncryptedUpstream = patch.EncryptedUpstream
		// A later local failure must clear, not inherit, a saved grant.
		// GORM normally skips empty fields in struct updates.
		update = update.Select("*").Omit("id", "admin_id", "created_at")
	}
	return update.Updates(&row).Error
}

// Do not release an address associated with another local Muse account,
// even if an old pool row no longer carries that account's ID.
func unboundMailbox(db *gorm.DB) *gorm.DB {
	return db.Where("account_id=0 AND NOT EXISTS (SELECT 1 FROM provider_accounts a WHERE a.provider='muse' AND LOWER(a.email)=registration_email_pools.email)")
}

// Reconcile only the exact completed login that still owns the review row.
// An older failure, a registration attempt, or a live lease is not evidence.
func (r *MuseTaskStore) ReconcileUnregisteredGmail(ctx context.Context) error {
	db := r.db.db.WithContext(ctx)
	owners := db.Model(&museRegistrationRecordModel{}).Select("'register:' || id").
		Where("finished_at IS NOT NULL AND login_only=true AND batch=false AND account_id=0").
		Where("result='failed' AND error_code='account_not_found' AND upstream_status=200")
	return unboundMailbox(db.Model(&emailPoolEntryModel{})).
		Where("kind='gmail' AND status='used' AND health='review' AND reserved_until IS NULL AND used_for IN (?)", owners).
		Updates(freeMailbox(time.Now().UTC())).Error
}

// Older unbound login reviews mislabelled an explicit web checkpoint as
// a failed terms POST. Only correct the derived labels, never the encrypted
// receipt, original timeline, account credentials or mailbox ownership.
func (r *MuseTaskStore) ReconcileLoginCheckpoints(ctx context.Context, matches func(string) bool) error {
	const candidate = `finished_at IS NOT NULL AND login_only=true AND batch=false AND account_id=0
		AND status='failed' AND result='failed' AND last_step='failed' AND error_code='muse_accept_tos_failed'
		AND upstream_status=403 AND encrypted_upstream<>'' AND COALESCE(verification_kind,'')=''`
	var rows []museRegistrationRecordModel
	db := r.db.db.WithContext(ctx)
	return db.Select("id,admin_id,encrypted_upstream").Where(candidate).FindInBatches(&rows, 32, func(_ *gorm.DB, _ int) error {
		for _, row := range rows {
			if !matches(row.EncryptedUpstream) {
				continue
			}
			err := db.Transaction(func(tx *gorm.DB) error {
				result := tx.Model(&museRegistrationRecordModel{}).Where(candidate).
					Where("id=? AND admin_id=? AND encrypted_upstream=?", row.ID, row.AdminID, row.EncryptedUpstream).
					UpdateColumns(map[string]any{"status": "checkpoint", "result": "checkpoint", "last_step": "checkpoint", "verification_kind": "web", "error_code": "muse_confirm_challenge"})
				if result.Error != nil || result.RowsAffected == 0 {
					return result.Error
				}
				return unboundMailbox(tx.Model(&emailPoolEntryModel{})).
					Where("kind='gmail' AND status='used' AND health='review' AND reserved_until IS NULL AND last_error='muse_accept_tos_failed' AND used_for=?", "register:"+row.ID).
					UpdateColumn("last_error", "checkpoint").Error
			})
			if err != nil {
				return err
			}
		}
		return nil
	}).Error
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
func (r *MuseTaskStore) RegistrationResults(ctx context.Context, admin uint64, ids []string) (map[string]account.MuseRegistrationReceipt, error) {
	db := r.db.db.WithContext(ctx)
	var rows []museRegistrationRecordModel
	if err := db.Select("id,result,login_only,account_id").Where("admin_id=? AND id IN ? AND result<>''", admin, ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	results := make(map[string]account.MuseRegistrationReceipt, len(rows))
	for _, row := range rows {
		results[row.ID] = account.MuseRegistrationReceipt{Result: row.Result, LoginOnly: row.LoginOnly, AccountID: row.AccountID}
	}
	if len(results) < len(ids) {
		var samples []museRegistrationSampleModel
		if err := db.Select("task_id,outcome").Where("task_id IN ?", ids).Find(&samples).Error; err != nil {
			return nil, err
		}
		for _, sample := range samples {
			if _, ok := results[sample.TaskID]; !ok {
				// Samples are created only for new registrations, not logins.
				results[sample.TaskID] = account.MuseRegistrationReceipt{Result: sample.Outcome.Result("")}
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
	var count int64
	err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Clearing a timeline must not remove the only pending access decision
		// for an existing mailbox/account binding.
		owners := tx.Model(&museRegistrationRecordModel{}).Select("'register:' || id").
			Where("admin_id=? AND finished_at IS NOT NULL AND account_id<>0 AND result IN ?", admin, []string{"waitlist", "age", "face", "checkpoint"})
		if err := tx.Model(&emailPoolEntryModel{}).Where("account_id<>0 AND last_error='' AND used_for IN (?)", owners).
			UpdateColumn("last_error", gorm.Expr(poolAccessSQL)).Error; err != nil {
			return err
		}
		result := tx.Where("admin_id=? AND finished_at IS NOT NULL", admin).Delete(&museRegistrationRecordModel{})
		count = result.RowsAffected
		return result.Error
	})
	return count, err
}

// CurrentMuseLoginRoute resolves the completed task that issued the current
// credentials. A later login, account change or retired profile invalidates it.
func (r *MuseTaskStore) CurrentMuseLoginRoute(ctx context.Context, accountID uint64) (string, string, error) {
	var result struct{ ID, GroupID, Timeline string }
	err := r.db.db.WithContext(ctx).Table("muse_registration_records AS r").
		Select("r.id,r.group_id,r.timeline").
		Joins("JOIN account_credentials c ON c.account_id=r.account_id AND c.updated_at<=r.finished_at").
		Joins("JOIN egress_proxy_profiles p ON CAST(p.id AS TEXT)=r.group_id AND p.updated_at<=r.created_at").
		Where("r.account_id=? AND r.result='success' AND r.finished_at IS NOT NULL", accountID).
		Order("r.finished_at DESC").Limit(1).Scan(&result).Error
	if err != nil || result.ID == "" {
		return "", "", err
	}
	var timeline []account.MuseRecordEvent
	if err := json.Unmarshal([]byte(result.Timeline), &timeline); err != nil {
		return "", "", err
	}
	attempt := 0
	for _, step := range timeline {
		if step.Step == "proxy_rotated" || step.Step == "proxy_sid_rotated" {
			attempt++
		}
	}
	affinity := "muse_register_" + result.ID
	if attempt > 0 {
		affinity += "_" + strconv.Itoa(attempt)
	}
	return result.GroupID, affinity, nil
}
