package relational

import (
	"context"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/audit"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"gorm.io/gorm"
)

// The durable audit already has one row per delivery (including each
// account's share of a batch). Never count queued work, attempts or errors.
func (r *AccountRepository) museCounts(ctx context.Context, ids []uint64, now time.Time, failures bool) (map[uint64]account.MuseMediaUsage, error) {
	out := make(map[uint64]account.MuseMediaUsage)
	day := now.Add(-24 * time.Hour)
	finished := "status_code BETWEEN 200 AND 299 AND error_code = ''"
	if failures {
		// No file, or none in time. Refusals before a submission don't count.
		finished = "((" + finished + ") OR status_code IN (422,502,504))"
	}
	q := r.db.db.WithContext(ctx).Model(&requestAuditModel{}).
		Where("provider = 'muse' AND account_id IS NOT NULL AND "+finished).
		Where("created_at > ? AND created_at <= ?", now.Add(-account.MuseWeek), now).
		Where("operation = 'video' OR (operation IN ('image','image_edit') AND created_at > ?)", day)
	if ids != nil {
		q = q.Where("account_id IN ?", ids)
	}
	var rows []struct {
		AccountID                  uint64
		Images, Videos, WeekVideos int64
	}
	err := q.Select(`account_id,
  SUM(CASE WHEN operation = 'video' THEN 0 WHEN error_code = '' THEN media_output_images ELSE 1 END) AS images,
  SUM(CASE WHEN operation = 'video' AND created_at > ? THEN 1 ELSE 0 END) AS videos,
  SUM(CASE WHEN operation = 'video' THEN 1 ELSE 0 END) AS week_videos`, day).Group("account_id").Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.AccountID] = account.MuseMediaUsage{Images24h: row.Images, Videos24h: row.Videos, Videos7d: row.WeekVideos}
	}
	return out, nil
}

func (r *AccountRepository) MuseMediaUsage(ctx context.Context, ids []uint64, now time.Time) (map[uint64]account.MuseMediaUsage, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out, err := r.museCounts(ctx, ids, now, false)
	if err != nil {
		return nil, err
	}
	var blocks []accountModelQuotaBlockModel
	if err := r.db.db.WithContext(ctx).Where("account_id IN ? AND cooldown_until > ?", ids, now).Find(&blocks).Error; err != nil {
		return nil, err
	}
	for _, row := range blocks {
		stats := out[row.AccountID]
		var slot **account.ModelQuotaBlock
		switch row.UpstreamModel {
		case account.MuseImage, account.MuseImage2:
			slot = &stats.ImageCooldown
		case account.MuseVideo, account.MuseVideo2:
			slot = &stats.VideoCooldown
		default:
			continue
		}
		if *slot == nil || row.CooldownUntil.After((*slot).CooldownUntil) {
			*slot = &account.ModelQuotaBlock{Reason: row.Reason, CooldownUntil: row.CooldownUntil.UTC()}
		}
		out[row.AccountID] = stats
	}
	return out, nil
}

func (r *AccountRepository) museRoutingCounts(ctx context.Context, source account.Provider, model string) (map[uint64]account.MuseMediaUsage, error) {
	if source != account.ProviderMuse {
		return nil, nil
	}
	switch model {
	case account.MuseVideo, account.MuseVideo2, account.MuseImage, account.MuseImage2:
		// An account that keeps failing must not look like the least used one.
		return r.museCounts(ctx, nil, time.Now().UTC(), true)
	}
	return nil, nil
}

// Resolve the next probe from this account's actual deliveries, not a
// presumed universal daily cap. Update both generations in one transaction.
func (r *AccountRepository) BlockMuseMedia(ctx context.Context, id uint64, reason string, now time.Time) (time.Time, error) {
	models := []string{account.MuseImage, account.MuseImage2}
	ops := []audit.Operation{audit.OperationImage, audit.OperationImageEdit}
	window := 24 * time.Hour
	switch reason {
	case account.MuseVideoLimit, account.MuseVideoWeekLimit:
		if reason == account.MuseVideoWeekLimit {
			window = account.MuseWeek
		}
		models = []string{account.MuseVideo, account.MuseVideo2}
		ops = []audit.Operation{audit.OperationVideo}
	case account.MuseImageLimit:
	default:
		return time.Time{}, repository.ErrConflict
	}
	var records []struct {
		CreatedAt time.Time
		ErrorCode string
	}
	err := r.db.db.WithContext(ctx).Model(&requestAuditModel{}).Select("created_at,error_code").
		Where("provider = ? AND account_id = ? AND operation IN ? AND created_at > ? AND created_at <= ?", account.ProviderMuse, id, ops, now.Add(-window), now).
		Where("(status_code BETWEEN 200 AND 299 AND error_code = '' AND (operation = 'video' OR media_output_images > 0)) OR error_code = ?", reason).
		Order("created_at ASC").Scan(&records).Error
	if err != nil {
		return time.Time{}, err
	}
	var oldest time.Time
	failures := 0
	for _, record := range records {
		if record.ErrorCode == reason {
			failures++
			continue
		}
		failures = 0
		if oldest.IsZero() {
			oldest = record.CreatedAt
		}
	}
	until := now.Add(account.MuseCooldown(now, oldest, failures, window))
	err = r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, model := range models {
			if err := upsertModelBlock(tx, accountModelQuotaBlockModel{AccountID: id, UpstreamModel: model, Reason: reason, CooldownUntil: until, UpdatedAt: now}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return time.Time{}, err
	}
	for _, model := range models {
		r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationAccountModelQuotaChanged, Provider: account.ProviderMuse, AccountID: id, UpstreamModel: model})
	}
	return until, nil
}
