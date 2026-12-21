package relational

import (
	"context"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Kept independently of the short-lived, encrypted interactive sessions.
type museRegistrationSampleModel struct {
	ID         uint64              `gorm:"primaryKey;autoIncrement"`
	TaskID     string              `gorm:"size:64;not null;uniqueIndex"`
	GroupID    string              `gorm:"size:32;not null"`
	GroupName  string              `gorm:"size:160;not null"`
	Outcome    account.MuseOutcome `gorm:"size:24;not null"`
	FinishedAt time.Time           `gorm:"not null"`
}

func (museRegistrationSampleModel) TableName() string { return "muse_registration_samples" }

// Only the count survives after a sample leaves its proxy's 30-result window.
type museRegistrationArchiveModel struct {
	Outcome account.MuseOutcome `gorm:"primaryKey;size:24"`
	Count   int64               `gorm:"not null"`
}

func (museRegistrationArchiveModel) TableName() string { return "muse_registration_archives" }

func (r *MuseTaskStore) RecordRegistration(ctx context.Context, sample account.MuseRegistrationSample) error {
	if sample.GroupID == "" || sample.TaskID == "" {
		return nil
	}
	return r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row := museRegistrationSampleModel{TaskID: sample.TaskID, GroupID: sample.GroupID, GroupName: sample.GroupName, Outcome: sample.Outcome, FinishedAt: sample.FinishedAt}
		inserted := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "task_id"}}, DoNothing: true}).Create(&row)
		if inserted.Error != nil || inserted.RowsAffected == 0 {
			return inserted.Error
		}
		// A bounded history per route, with deterministic ordering even when
		// multiple registrations finish in the same clock tick.
		stale := tx.Model(&museRegistrationSampleModel{}).Select("id").Where("group_id=?", sample.GroupID).
			Order("finished_at DESC, id DESC").Offset(account.MuseOutcomeWindow).Limit(100)
		// Increment by rows actually deleted, not candidates: two writers may
		// observe the same tail. A rollback leaves both counters and samples intact.
		var retired []museRegistrationSampleModel
		if err := tx.Clauses(clause.Returning{Columns: []clause.Column{{Name: "outcome"}}}).Where("id IN (?)", stale).Delete(&retired).Error; err != nil {
			return err
		}
		for _, row := range retired {
			counter := museRegistrationArchiveModel{Outcome: row.Outcome, Count: 1}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "outcome"}},
				DoUpdates: clause.Assignments(map[string]any{"count": gorm.Expr("muse_registration_archives.count + 1")}),
			}).Create(&counter).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// Read the window and archived counts in one snapshot so concurrent rotation
// cannot make a result disappear or count twice during a refresh.
func (r *MuseTaskStore) RegistrationHistory(ctx context.Context) ([]account.MuseRegistrationSample, map[account.MuseOutcome]int64, error) {
	var rows []struct {
		account.MuseRegistrationSample
		Archived int64
	}
	err := r.db.db.WithContext(ctx).Raw(`
  SELECT group_id, group_name, outcome, finished_at, id, 0 AS archived
    FROM muse_registration_samples WHERE group_id <> ''
  UNION ALL
  SELECT '', '', outcome, NULL, 0, count FROM muse_registration_archives
  ORDER BY finished_at DESC, id DESC`).Scan(&rows).Error
	if err != nil {
		return nil, nil, err
	}
	counts := make(map[account.MuseOutcome]int64)
	samples := make([]account.MuseRegistrationSample, 0, len(rows))
	for _, row := range rows {
		if row.Archived > 0 {
			counts[row.Outcome] += row.Archived
			continue
		}
		counts[row.Outcome]++
		samples = append(samples, row.MuseRegistrationSample)
	}
	return samples, counts, nil
}
