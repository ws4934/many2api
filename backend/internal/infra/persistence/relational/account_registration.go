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

// UpdateEmailAndCredentialState updates the account email and provider state
// together; quota, billing and request history rows stay attached to the same account ID.
func (r *AccountRepository) UpdateEmailAndCredentialState(ctx context.Context, expected account.Credential, email, encryptedState string) error {
	id := expected.ID
	email = strings.TrimSpace(email)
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
		result := tx.Model(&accountModel{}).Where("id = ? AND updated_at = ?", id, row.UpdatedAt).Updates(map[string]any{
			"email": email, "identity_key": identityKey, "updated_at": now,
		})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return repository.ErrConflict
		}
		result = tx.Model(&accountCredentialModel{}).
			Where("account_id = ? AND encrypted_state = ?", id, expected.EncryptedState).
			Updates(map[string]any{"encrypted_state": encryptedState, "updated_at": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return repository.ErrConflict
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationAccountStateChanged, Provider: account.Provider(provider), AccountID: id})
	return nil
}
