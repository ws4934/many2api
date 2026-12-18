package relational

import (
	"context"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/egress"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"gorm.io/gorm"
)

func resetQualityHold() map[string]any {
	return map[string]any{"quality_version": gorm.Expr("quality_version + 1"), "quality_fail_closed": false, "quality_until": nil, "quality_reason": ""}
}

// Count only usable Build primaries. Fixed fallback capacity must remain in reserve.
func buildPrimaries(tx *gorm.DB, now time.Time) *gorm.DB {
	return tx.Model(&egressNodeModel{}).
		Where("scope = ? AND enabled = ? AND encrypted_proxy_url <> ''", egress.ScopeBuild, true).
		Where("(cooldown_until IS NULL OR cooldown_until <= ?) AND (quality_until IS NULL OR (quality_fail_closed = FALSE AND quality_until <= ?))", now, now.Add(-egress.QualityRecoveryGrace)).
		Where("id NOT IN (?)", tx.Model(&egressFallbackModel{}).Select("node_id").Where("mode = ?", egress.FallbackModeFixed))
}

func (r *EgressRepository) BuildCapacity(ctx context.Context) (egress.BuildCapacity, error) {
	var counts egress.BuildCapacity
	db := r.db.db.WithContext(ctx)
	now := time.Now().UTC()
	err := db.Model(&egressNodeModel{}).Where("scope = ?", egress.ScopeBuild).
		Select("COUNT(*) AS total, COUNT(CASE WHEN enabled = ? AND quality_until IS NOT NULL AND (quality_fail_closed = TRUE OR quality_until > ?) THEN 1 END) AS isolated, (?) AS available", true, now.Add(-egress.QualityRecoveryGrace), buildPrimaries(db, now).Select("COUNT(*)")).Scan(&counts).Error
	return counts, err
}

// The same lock serializes fallback policy changes, administrative batch
// disables and competing guard decisions. Never write the operator's switch.
func (r *EgressRepository) ChangeQualityHold(ctx context.Context, node egress.Node, hold egress.QualityHold, minimum int) error {
	return mapError(r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := lockEgressOperationsConfig(tx); err != nil {
			return err
		}
		now := time.Now().UTC()
		if hold.QualityUntil != nil {
			if fixed, err := egressFallbackReferencesAny(tx, []uint64{node.ID}); err != nil {
				return err
			} else if fixed {
				return repository.ErrEgressFallbackInUse
			}
			if minimum > 0 && !node.Isolated(now) {
				var remaining int64
				if err := buildPrimaries(tx, now).Where("id <> ?", node.ID).Count(&remaining).Error; err != nil {
					return err
				}
				if remaining < int64(minimum) {
					return repository.ErrConflict
				}
			}
		}
		res := tx.Table("egress_nodes").Where("id = ? AND scope = ? AND enabled = ? AND encrypted_proxy_url = ? AND quality_version = ?", node.ID, egress.ScopeBuild, true, node.EncryptedProxyURL, hold.QualityVersion).
			Updates(map[string]any{"quality_version": gorm.Expr("quality_version + 1"), "quality_fail_closed": hold.QualityFailClosed, "quality_until": hold.QualityUntil, "quality_reason": hold.QualityReason, "updated_at": now})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return repository.ErrConflict
		}
		return nil
	}))
}
