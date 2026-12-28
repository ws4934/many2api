package relational

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"gorm.io/gorm"
)

// GetRegistrationCredential reads both halves of the snapshot in one query.
// Disabled accounts must still be accessible for administrator re-login.
func (r *AccountRepository) GetRegistrationCredential(ctx context.Context, id uint64) (account.Credential, error) {
	var row accountModel
	if err := r.db.db.WithContext(ctx).Joins("Credential").Where("provider_accounts.id = ?", id).Take(&row).Error; err != nil {
		return account.Credential{}, mapError(err)
	}
	return toAccountDomain(row), nil
}

// UpdateEmailAndCredentialState updates the account email and provider state
// together; quota, billing and request history rows stay attached to the same account ID.
func (r *AccountRepository) UpdateEmailAndCredentialState(ctx context.Context, expected account.Credential, email, encryptedState string) error {
	return r.CommitRebind(ctx, expected, "", email, encryptedState, "")
}

func (r *AccountRepository) CommitRebind(ctx context.Context, expected account.Credential, oldEmail, email, encryptedState, owner string) error {
	return r.CommitMuseBinding(ctx, expected, account.MuseBindingCommit{OldEmail: oldEmail, NewEmail: email, Owner: owner, EncryptedState: encryptedState})
}

func (r *AccountRepository) CommitMuseBinding(ctx context.Context, expected account.Credential, commit account.MuseBindingCommit) error {
	id := expected.ID
	email, oldEmail, owner := strings.TrimSpace(commit.NewEmail), strings.TrimSpace(commit.OldEmail), commit.Owner
	if (commit.EncryptedPrimary == "") != (commit.EncryptedRefresh == "") {
		return repository.ErrConflict
	}
	if id == 0 || email == "" {
		return repository.ErrNotFound
	}
	now := time.Now().UTC()
	var provider string
	err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row accountModel
		if err := tx.First(&row, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return repository.ErrNotFound
			}
			return err
		}
		if row.Provider != string(account.ProviderMuse) || expected.Provider != account.ProviderMuse ||
			row.Email != expected.Email || row.UserID != expected.UserID {
			return repository.ErrConflict
		}
		provider = row.Provider
		identityKey := accountIdentity(account.Credential{Provider: account.Provider(row.Provider), UserID: row.UserID, TeamID: row.TeamID, Email: email, SourceKey: row.SourceKey})
		accountUpdates := map[string]any{
			"email": email, "identity_key": identityKey, "updated_at": now,
		}
		if row.Name == account.MuseEmailName(row.Email) || strings.EqualFold(row.Name, oldEmail) || (row.UserID != "" && row.Name == "muse-"+row.UserID) {
			accountUpdates["name"] = account.MuseEmailName(email)
		}
		result := tx.Model(&accountModel{}).Where("id = ? AND updated_at = ?", id, row.UpdatedAt).Updates(accountUpdates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return repository.ErrConflict
		}
		updates := map[string]any{"encrypted_state": commit.EncryptedState, "updated_at": now}
		creds := tx.Model(&accountCredentialModel{}).Where("account_id=? AND encrypted_state=?", id, expected.EncryptedState)
		if commit.EncryptedPrimary != "" {
			creds = creds.Where("encrypted_primary=? AND encrypted_refresh=?", expected.EncryptedAccessToken, expected.EncryptedRefreshToken)
			updates["encrypted_primary"], updates["encrypted_refresh"] = commit.EncryptedPrimary, commit.EncryptedRefresh
			if !commit.ExpiresAt.IsZero() {
				updates["expires_at"] = commit.ExpiresAt.UTC()
				updates["refresh_due_at"] = account.CredentialRefreshDueAt(account.ProviderMuse, id, commit.ExpiresAt, now)
			}
		}
		result = creds.Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return repository.ErrConflict
		}
		if oldEmail != "" {
			if strings.EqualFold(oldEmail, email) {
				return repository.ErrConflict
			}
			if commit.Recovery && owner != "" {
				// Recovery may finish a lease after its deadline, but must never
				// take over a mailbox subsequently claimed by a different task.
				if err := changedOne(tx.Model(&emailPoolEntryModel{}).
					Where("used_for=? AND email=? AND account_id=0 AND status='used' AND health IN ('reserved','review') AND disabled=false", owner, normalizePoolEmail(email)).
					Updates(map[string]any{"account_id": id, "health": "bound", "reserved_until": nil, "last_error": "", "updated_at": now})); err != nil {
					return err
				}
			} else if commit.SyncConfirmed || commit.Recovery {
				// Recover only an unclaimed address or the target of an
				// interrupted rebind. Never take over another account or lease.
				var matches []emailPoolEntryModel
				if err := tx.Select("id").Where("email=?", normalizePoolEmail(email)).Limit(2).Find(&matches).Error; err != nil {
					return err
				}
				if len(matches) > 1 {
					return repository.ErrConflict
				}
				if len(matches) == 1 {
					claim := tx.Model(&emailPoolEntryModel{})
					if commit.Recovery {
						claim = claim.Where("account_id=? OR status='unused'", id)
					}
					if err := changedOne(claim.
						Where("id=? AND disabled=false AND reserved_until IS NULL", matches[0].ID).
						Where("account_id=? OR (account_id=0 AND (status='unused' OR (health='review' AND used_for LIKE 'rebind:%')))", id).
						Updates(map[string]any{"account_id": id, "status": "used", "health": "bound", "last_error": "", "used_at": now})); err != nil {
						return err
					}
				}
			} else if owner != "" {
				if err := changedOne(tx.Model(&emailPoolEntryModel{}).Where("used_for=? AND email=? AND reserved_until>? AND account_id=0 AND status='used' AND health='reserved'", owner, normalizePoolEmail(email), now).
					Updates(map[string]any{"account_id": id, "health": "bound", "reserved_until": nil})); err != nil {
					return err
				}
			} else {
				// A manually verified address might itself be in inventory.
				if err := tx.Model(&emailPoolEntryModel{}).Where("email=? AND status='unused'", normalizePoolEmail(email)).Updates(map[string]any{"account_id": id, "status": "used", "used_at": now, "health": "bound"}).Error; err != nil {
					return err
				}
			}
			if commit.KeepOld {
				// Protect retained contacts even when the original address came from
				// an import and was never associated with an account in the pool.
				return tx.Model(&emailPoolEntryModel{}).Where("email=? AND reserved_until IS NULL AND account_id=0", normalizePoolEmail(oldEmail)).
					Updates(map[string]any{"status": "used", "health": "bound", "account_id": id, "used_at": now}).Error
			}
			if err := tx.Model(&emailPoolEntryModel{}).Where("email=? AND status='used' AND reserved_until IS NULL AND (account_id=? OR (account_id=0 AND health=''))", normalizePoolEmail(oldEmail), id).
				Where("NOT EXISTS (?)", tx.Model(&accountModel{}).Select("1").Where("provider=? AND LOWER(email)=? AND id<>?", account.ProviderMuse, normalizePoolEmail(oldEmail), id)).Updates(freeMailbox(now)).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	kind := repository.InvalidationAccountStateChanged
	if commit.EncryptedPrimary != "" {
		kind = repository.InvalidationAccountCredentialChanged
	}
	r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: kind, Provider: account.Provider(provider), AccountID: id})
	return nil
}

// UpdateCredentialSession refreshes the stored session tokens/state of an
// existing Muse account after re-login, keeping the same account ID and quota rows.
func (r *AccountRepository) UpdateCredentialSession(ctx context.Context, expected account.Credential, encryptedAccess, encryptedRefresh string, expiresAt time.Time, encryptedState string) error {
	return r.CommitMuseLogin(ctx, expected, "", encryptedAccess, encryptedRefresh, expiresAt, encryptedState, nil)
}

// CommitMuseLogin refreshes an existing account without changing its enabled
// flag. A pool review must commit the binding, result and credentials together.
// The verified login email only fills in a missing account address.
func (r *AccountRepository) CommitMuseLogin(ctx context.Context, expected account.Credential, email, encryptedAccess, encryptedRefresh string, expiresAt time.Time, encryptedState string, review *account.MuseLoginReview) error {
	id := expected.ID
	if id == 0 {
		return repository.ErrNotFound
	}
	now := time.Now().UTC()
	var provider string
	err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row accountModel
		if err := tx.First(&row, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return repository.ErrNotFound
			}
			return err
		}
		if row.Provider != string(account.ProviderMuse) || expected.Provider != account.ProviderMuse ||
			row.Email != expected.Email || row.UserID != expected.UserID {
			return repository.ErrConflict
		}
		provider = row.Provider
		updates := map[string]any{
			"auth_status": "active", "reauth_marked_at": nil, "last_error": "", "failure_count": 0,
			"cooldown_until": nil, "updated_at": now,
		}
		if email = strings.TrimSpace(email); row.Email == "" && email != "" {
			row.Email, expected.Email = email, email
			updates["email"], updates["identity_key"] = email, accountIdentity(expected)
		}
		if row.UserID != "" && row.Name == "muse-"+row.UserID && row.Email != "" {
			updates["name"] = account.MuseEmailName(row.Email)
		}
		if review != nil && row.UserID == "" && review.VMID != "" {
			expected.UserID = review.VMID
			updates["user_id"], updates["identity_key"] = review.VMID, accountIdentity(expected)
		}
		if err := changedOne(tx.Model(&accountModel{}).Where("id=? AND updated_at=?", id, row.UpdatedAt).Updates(updates)); err != nil {
			return err
		}
		var expiresPtr *time.Time
		var refreshDuePtr *time.Time
		if !expiresAt.IsZero() {
			copy := expiresAt.UTC()
			expiresPtr = &copy
			due := account.CredentialRefreshDueAt(account.ProviderMuse, id, copy, now)
			refreshDuePtr = &due
		}
		result := tx.Model(&accountCredentialModel{}).
			Where("account_id = ? AND encrypted_state = ? AND encrypted_primary = ? AND encrypted_refresh = ?", id, expected.EncryptedState, expected.EncryptedAccessToken, expected.EncryptedRefreshToken).
			Updates(map[string]any{
				"encrypted_primary": encryptedAccess, "encrypted_refresh": encryptedRefresh,
				"encrypted_state": encryptedState, "expires_at": expiresPtr, "refresh_due_at": refreshDuePtr,
				"refresh_failures": 0, "refresh_unclassified_auth_failures": 0,
				"last_refresh_error_status": 0, "last_refresh_error": "", "last_refresh_error_message": "",
				"last_refresh_error_response": "", "refresh_permanent": false, "updated_at": now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return repository.ErrConflict
		}
		if err := grantMuseAccess(tx, id); err != nil {
			return err
		}
		if review == nil {
			return tx.Model(&emailPoolEntryModel{}).
				Where("account_id=? AND email=? AND health='bound' AND reserved_until IS NULL", id, normalizePoolEmail(expected.Email)).
				Updates(map[string]any{"last_error": "", "used_for": "login", "updated_at": now}).Error
		}
		if review.TaskID == "" || review.AdminID == 0 {
			return repository.ErrConflict
		}
		if err := changedOne(tx.Model(&emailPoolEntryModel{}).
			Where("kind IN ('gmail','domain') AND email=? AND account_id=? AND used_for=? AND status='used' AND health='reserved' AND reserved_until>?",
				normalizePoolEmail(expected.Email), id, "register:"+review.TaskID, now).
			Updates(map[string]any{"health": "bound", "reserved_until": nil, "last_error": ""})); err != nil {
			return err
		}
		return updateMuseRecord(tx, review.AdminID, review.TaskID, account.MuseRecordUpdate{
			UpstreamStatus: review.UpstreamStatus, EncryptedUpstream: review.EncryptedUpstream,
			Event: account.MuseRecordEvent{Step: "login_refreshed", At: now}, LoginOnly: true, Result: "success", AccountID: id,
		})
	})
	if err != nil {
		return err
	}
	r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationAccountCredentialChanged, Provider: account.Provider(provider), AccountID: id})
	return nil
}

// CreateMuseRegistration is insert-only: a collision must not refresh or
// mutate an existing account. Bind the reserved email in the same transaction.
func (r *AccountRepository) CreateMuseRegistration(ctx context.Context, value account.Credential, owner string) (uint64, error) {
	return r.CommitMuseRegistration(ctx, value, owner, account.MuseRegistrationCommit{})
}

// CommitMuseRegistration persists the account, pool binding and immutable
// result together. The interactive session can be reconstructed after a crash.
func (r *AccountRepository) CommitMuseRegistration(ctx context.Context, value account.Credential, owner string, commit account.MuseRegistrationCommit) (uint64, error) {
	if commit.TaskID != "" && (owner != "register:"+commit.TaskID || commit.AdminID == 0) {
		return 0, repository.ErrConflict
	}
	pendingAge := commit.AllowVerification && commit.LoginOnly && commit.Result == "age"
	if (commit.TaskID != "" || commit.Result != "") && commit.Result != "success" && !pendingAge {
		return 0, repository.ErrConflict
	}
	if value.Provider != account.ProviderMuse || owner == "" || value.Email == "" {
		return 0, repository.ErrConflict
	}
	var id uint64
	err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Separate probes let SQLite use all three indexes instead of scanning
		// every account for the provider. Keep all checks inside the transaction.
		var duplicate bool
		if err := tx.Raw(`SELECT
			EXISTS (SELECT 1 FROM provider_accounts WHERE provider=? AND identity_key=?) OR
			EXISTS (SELECT 1 FROM provider_accounts WHERE provider=? AND source_key=?) OR
			EXISTS (SELECT 1 FROM provider_accounts WHERE provider=? AND LOWER(email)=?)`,
			value.Provider, accountIdentity(value), value.Provider, value.SourceKey,
			value.Provider, normalizePoolEmail(value.Email)).Scan(&duplicate).Error; err != nil {
			return err
		}
		if duplicate {
			return repository.ErrConflict
		}
		result, _, err := upsertKnownAccountByIdentity(tx, value, nil)
		if err != nil {
			return err
		}
		id = result.ID
		switch {
		case commit.Result == "success":
			if err := grantMuseAccess(tx, id); err != nil {
				return err
			}
		case pendingAge:
			// Keep the verified login credentials for Accounts Center rebind,
			// but do not expose an age-gated account to product routing.
			if err := changedOne(tx.Table("provider_accounts").Where("provider=? AND id=?", account.ProviderMuse, id).
				Updates(map[string]any{"muse_access": "age", "enabled": false, "updated_at": time.Now().UTC()})); err != nil {
				return err
			}
		}
		if err := changedOne(tx.Model(&emailPoolEntryModel{}).
			Where("(kind='gmail' OR (kind='domain' AND ?)) AND email=? AND account_id=0 AND used_for=? AND status='used' AND health='reserved' AND reserved_until>?", commit.LoginOnly, normalizePoolEmail(value.Email), owner, time.Now().UTC()).
			Updates(map[string]any{"account_id": id, "health": "bound", "reserved_until": nil, "last_error": ""})); err != nil || commit.TaskID == "" {
			return err
		}
		return updateMuseRecord(tx, commit.AdminID, commit.TaskID, account.MuseRecordUpdate{
			UpstreamStatus: commit.UpstreamStatus, EncryptedUpstream: commit.EncryptedUpstream,
			Event: account.MuseRecordEvent{Step: "saved", At: commit.At}, LoginOnly: commit.LoginOnly, AccountID: id, Result: commit.Result, GroupID: commit.GroupID, GroupName: commit.GroupName, Attempted: true,
		})
	})
	if err != nil {
		return 0, mapError(err)
	}
	r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationAccountStateChanged, Provider: account.ProviderMuse, AccountID: id})
	return id, nil
}
