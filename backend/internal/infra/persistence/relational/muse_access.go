package relational

import (
	"slices"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"gorm.io/gorm"
)

// Auth status, quota and secondary contacts cannot establish product access.
// Older releases stored explicit decisions on the primary mailbox or the
// registration owning it. Do not infer anything from an unrelated task.
func backfillMuseAccess(tx *gorm.DB) error {
	return tx.Exec(`WITH observations AS (
        SELECT p.account_id, p.email, CASE
            WHEN p.last_error IN ('waitlist','age','face','checkpoint') THEN p.last_error
            WHEN p.last_error='' AND p.used_for='login' THEN 'success'
            WHEN p.last_error='' AND r.result IN ('success','waitlist','age','face','checkpoint') THEN r.result
        END AS decision
        FROM registration_email_pools p
        LEFT JOIN muse_registration_records r ON r.id=substr(p.used_for,10)
            AND p.used_for LIKE 'register:%' AND r.account_id=p.account_id
        WHERE p.account_id<>0 AND p.health='bound' AND p.status='used' AND p.reserved_until IS NULL
    ), confirmed AS (
        SELECT account_id,email,MIN(decision) AS decision FROM observations
        GROUP BY account_id,email HAVING COUNT(DISTINCT decision)=1
    ) UPDATE provider_accounts AS a SET muse_access=o.decision FROM confirmed o
    WHERE a.provider='muse' AND a.muse_access='' AND a.id=o.account_id
        AND LOWER(a.email)=o.email`).Error
}

// The enclosing transaction has already verified and saved the workspace.
func grantMuseAccess(tx *gorm.DB, id uint64) error {
	return changedOne(tx.Table("provider_accounts").Where("provider=? AND id=?", account.ProviderMuse, id).UpdateColumn("muse_access", "success"))
}

func recordMuseAccess(tx *gorm.DB, d account.MuseAccessDecision, mailboxID uint64, taskID string) error {
	c := d.Expected
	if c.ID == 0 || c.Email == "" || !slices.Contains([]string{"waitlist", "age", "face", "checkpoint", "blocked"}, d.Result) {
		return repository.ErrConflict
	}
	unchanged := tx.Model(&accountCredentialModel{}).Select("1").
		Where("account_id=? AND encrypted_state=? AND encrypted_primary=? AND encrypted_refresh=?", c.ID, c.EncryptedState, c.EncryptedAccessToken, c.EncryptedRefreshToken)
	if mailboxID != 0 {
		claim := tx.Model(&emailPoolEntryModel{}).Select("1").
			Where("id=? AND account_id=? AND used_for=? AND health='reserved' AND reserved_until IS NOT NULL", mailboxID, c.ID, "register:"+taskID)
		unchanged = unchanged.Where("EXISTS (?)", claim)
	}
	update := tx.Table("provider_accounts").
		Where("provider=? AND id=? AND LOWER(email)=?", account.ProviderMuse, c.ID, normalizePoolEmail(c.Email)).
		Where("EXISTS (?)", unchanged).UpdateColumn("muse_access", d.Result)
	if update.Error != nil || update.RowsAffected == 0 || mailboxID != 0 {
		// A newer login or a changed primary address supersedes this observation.
		// Reserved mailboxes are settled by exact task ID in finishMuseRecord.
		return update.Error
	}
	return tx.Model(&emailPoolEntryModel{}).
		Where("account_id=? AND email=? AND health='bound' AND reserved_until IS NULL", c.ID, normalizePoolEmail(c.Email)).
		Updates(map[string]any{"last_error": d.Result, "updated_at": time.Now().UTC()}).Error
}
