package relational

import (
	"context"
	"errors"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Two complementary keys: one for a submitted request (including lost
// responses), one for an active resource. Never store the request body.
type museStartModel struct {
	Slot      string    `gorm:"primaryKey;size:160"`
	TaskID    string    `gorm:"size:64;not null;index"`
	AdminID   uint64    `gorm:"not null"`
	Intent    string    `gorm:"size:64;not null"`
	ExpiresAt time.Time `gorm:"not null;index"`
}

func (museStartModel) TableName() string { return "muse_task_starts" }

// Claim before mailbox allocation, provider calls or task creation. The
// transaction never spans network work. A concurrent caller joins the
// winner (same owner and request only), even across server restarts.
func (r *MuseTaskStore) ClaimStart(ctx context.Context, c account.MuseStartClaim) (string, error) {
	id := c.TaskID
	err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if c.Key != "" {
			key := museStartModel{Slot: c.Key, TaskID: id, AdminID: c.AdminID, Intent: c.Intent, ExpiresAt: c.Now.Add(24 * time.Hour)}
			current, err := claimStartSlot(tx, key, c.Now, false)
			if err != nil {
				return err
			}
			if current != id {
				// Request keys outlive short interactive sessions. A key is
				// still replayable while its task exists, or the creator
				// still holds a live reservation. Never dispatch it again.
				var live bool
				err := tx.Raw(`SELECT COALESCE(
                    (SELECT finished=false OR expires_at>? OR COALESCE(summary_until>?,false)
                        FROM muse_tasks WHERE id=?),
                    EXISTS (SELECT 1 FROM muse_task_starts WHERE slot=? AND task_id=? AND expires_at>?))`,
					c.Now, c.Now, current, c.Scope, current, c.Now).Scan(&live).Error
				if err != nil {
					return err
				}
				if !live {
					return repository.ErrNotFound
				}
				id = current
				return nil
			}
		}
		if c.Scope == "" {
			return nil
		}
		active := museStartModel{Slot: c.Scope, TaskID: id, AdminID: c.AdminID, Intent: c.Intent, ExpiresAt: c.HoldUntil}
		current, err := claimStartSlot(tx, active, c.Now, true)
		if err != nil {
			return err
		}
		if current != id {
			if c.Key != "" {
				if err := changedOne(tx.Model(&museStartModel{}).Where("slot=? AND task_id=?", c.Key, id).Update("task_id", current)); err != nil {
					return err
				}
			}
			id = current
		}
		return nil
	})
	return id, err
}

func claimStartSlot(tx *gorm.DB, slot museStartModel, now time.Time, active bool) (string, error) {
	for attempt := 0; attempt < 3; attempt++ {
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&slot)
		if result.Error != nil {
			return "", result.Error
		}
		if result.RowsAffected == 1 {
			return slot.TaskID, nil
		}
		var prior museStartModel
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("slot=?", slot.Slot).Take(&prior).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return "", err
		}
		replace := !now.Before(prior.ExpiresAt)
		if active || replace {
			var task museTaskModel
			err = tx.Select("id,finished,expires_at").Where("id=?", prior.TaskID).Take(&task).Error
			if err == nil {
				replace = (active || replace) && task.Finished
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return "", err
			}
		}
		if replace {
			if err := tx.Where("slot=? AND task_id=?", slot.Slot, prior.TaskID).Delete(&museStartModel{}).Error; err != nil {
				return "", err
			}
			continue
		}
		if prior.AdminID != slot.AdminID || prior.Intent != slot.Intent {
			return "", repository.ErrConflict
		}
		return prior.TaskID, nil
	}
	return "", repository.ErrConflict
}

func (r *MuseTaskStore) ReleaseFailedStart(ctx context.Context, id string) error {
	// If the create acknowledgement was lost the task itself is authoritative.
	return r.db.db.WithContext(ctx).Where("task_id=? AND NOT EXISTS (SELECT 1 FROM muse_tasks WHERE id=?)", id, id).Delete(&museStartModel{}).Error
}
