package relational

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (r *AccountRepository) UpsertByIdentity(ctx context.Context, value account.Credential) (account.Credential, bool, error) {
	results, err := r.upsertIdentities(ctx, []account.Credential{value}, nil)
	if err != nil {
		return account.Credential{}, false, err
	}
	result := results[0]
	r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationAccountStateChanged, Provider: value.Provider, AccountID: result.ID})
	stored, err := r.Get(ctx, result.ID)
	return stored, result.Created, err
}

func (r *AccountRepository) UpsertManyByIdentity(ctx context.Context, values []account.Credential) ([]repository.AccountUpsertResult, error) {
	if len(values) == 0 {
		return []repository.AccountUpsertResult{}, nil
	}
	results, err := r.upsertIdentities(ctx, values, nil)
	if err != nil {
		return nil, err
	}
	providers := make(map[account.Provider]struct{})
	for _, value := range values {
		providers[value.Provider] = struct{}{}
	}
	for providerValue := range providers {
		r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationAccountStateChanged, Provider: providerValue})
	}
	return results, nil
}

func (r *AccountRepository) UpsertMuseImport(ctx context.Context, value account.Credential, merge repository.MuseImportMerge) (repository.AccountUpsertResult, error) {
	if value.Provider != account.ProviderMuse || merge == nil {
		return repository.AccountUpsertResult{}, repository.ErrConflict
	}
	results, err := r.upsertIdentities(ctx, []account.Credential{value}, merge)
	if err != nil {
		return repository.AccountUpsertResult{}, err
	}
	r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationAccountStateChanged, Provider: value.Provider, AccountID: results[0].ID})
	return results[0], nil
}

func (r *AccountRepository) upsertIdentities(ctx context.Context, values []account.Credential, merge repository.MuseImportMerge) ([]repository.AccountUpsertResult, error) {
	results := make([]repository.AccountUpsertResult, len(values))
	err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		identityKeys := make([]string, len(values))
		requested := make(map[string]bool, len(values))
		var users, emails []string
		sourceKeysByProvider := make(map[account.Provider][]string)
		requestedSources := make(map[string]bool, len(values))
		for i, value := range values {
			identityKeys[i] = accountIdentity(value)
			requested[identityKeys[i]] = true
			if value.Provider == account.ProviderChatGPT {
				if uid := strings.TrimSpace(value.UserID); uid != "" {
					users = append(users, uid)
				} else if email := strings.TrimSpace(value.Email); email != "" {
					emails = append(emails, strings.ToLower(email))
				}
			}
			if strings.TrimSpace(value.SourceKey) != "" {
				requestedSources[providerSourceLookupKey(string(value.Provider), value.SourceKey)] = true
				sourceKeysByProvider[value.Provider] = append(sourceKeysByProvider[value.Provider], value.SourceKey)
			}
		}
		var existingRows []accountModel
		// Prior versions filled workspace metadata without refreshing identity_key.
		// Match the actual tuple and repair the key on the next successful import.
		q := tx.Where("identity_key IN ?", identityKeys)
		if len(users) > 0 {
			q = q.Or("provider = ? AND user_id IN ?", account.ProviderChatGPT, users)
		}
		if len(emails) > 0 {
			q = q.Or("provider = ? AND COALESCE(user_id,'') = '' AND LOWER(email) IN ?", account.ProviderChatGPT, emails)
		}
		for providerValue, sourceKeys := range sourceKeysByProvider {
			q = q.Or("provider = ? AND source_key IN ?", providerValue, sourceKeys)
		}
		// Lock each candidate once, in a consistent order for overlapping batches.
		if err := q.Order("id").Clauses(clause.Locking{Strength: "UPDATE"}).Find(&existingRows).Error; err != nil {
			return err
		}
		existingByIdentity := make(map[string]accountModel, len(values))
		existingBySource := make(map[string]accountModel, len(values))
		for _, row := range existingRows {
			key := storedAccountIdentity(row)
			if requested[key] {
				if _, exists := existingByIdentity[key]; exists {
					return fmt.Errorf("%w: 账号身份匹配多个账号", repository.ErrConflict)
				}
				existingByIdentity[key] = row
			}
			source := providerSourceLookupKey(row.Provider, row.SourceKey)
			if requestedSources[source] {
				if _, exists := existingBySource[source]; exists {
					return fmt.Errorf("%w: Provider %s 的来源凭据匹配多个账号", repository.ErrConflict, row.Provider)
				}
				existingBySource[source] = row
			}
		}
		for index, value := range values {
			identityKey := identityKeys[index]
			existing, foundByIdentity := existingByIdentity[identityKey]
			bySource, foundBySource := existingBySource[providerSourceLookupKey(string(value.Provider), value.SourceKey)]
			foundBySource = foundBySource && strings.TrimSpace(value.SourceKey) != ""
			if foundByIdentity && foundBySource && existing.ID != bySource.ID {
				return fmt.Errorf("%w: 账号身份与来源凭据指向不同账号", repository.ErrConflict)
			}
			if !foundByIdentity && foundBySource {
				existing = bySource
			}
			var current *accountModel
			if foundByIdentity || foundBySource {
				current = &existing
			}
			if merge != nil && current != nil {
				if err := mergeMuseImport(tx, &value, current, merge); err != nil {
					return err
				}
			}
			result, stored, err := upsertKnownAccountByIdentity(tx, value, current)
			if err != nil {
				return err
			}
			results[index] = result
			if current != nil {
				delete(existingBySource, providerSourceLookupKey(current.Provider, current.SourceKey))
				delete(existingByIdentity, storedAccountIdentity(*current))
			}
			existingByIdentity[stored.IdentityKey] = stored
			existingBySource[providerSourceLookupKey(stored.Provider, stored.SourceKey)] = stored
		}
		return nil
	})
	if err != nil {
		return nil, mapError(err)
	}
	return results, nil
}

func providerSourceLookupKey(providerValue, sourceKey string) string {
	return providerValue + "\x00" + sourceKey
}

func storedAccountIdentity(row accountModel) string {
	if row.Provider != string(account.ProviderChatGPT) {
		return row.IdentityKey
	}
	return accountIdentity(account.Credential{Provider: account.ProviderChatGPT, UserID: row.UserID, TeamID: row.TeamID, Email: row.Email, SourceKey: row.SourceKey})
}

// A source match can fill missing fields but must never move a credential to
// another user or workspace, including when the stored key is stale.
func mergeChatGPTIdentity(value *account.Credential, stored accountModel) error {
	if value.UserID != "" && stored.UserID != "" && value.UserID != stored.UserID || value.TeamID != "" && stored.TeamID != "" && value.TeamID != stored.TeamID {
		return fmt.Errorf("%w: ChatGPT 用户或工作区不匹配", repository.ErrConflict)
	}
	if value.UserID == "" {
		value.UserID = stored.UserID
	}
	if value.TeamID == "" {
		value.TeamID = stored.TeamID
	}
	if value.Email == "" {
		value.Email = stored.Email
	}
	return nil
}

// The account row is already locked by upsertIdentities. Read the matching
// credential under that lock too, not from the earlier preflight snapshot.
func mergeMuseImport(tx *gorm.DB, value *account.Credential, existing *accountModel, merge repository.MuseImportMerge) error {
	oldID, newID := strings.TrimSpace(existing.UserID), strings.TrimSpace(value.UserID)
	if oldID != "" && newID != "" {
		if oldID != newID {
			return repository.ErrConflict
		}
	} else if value.SourceKey == "" || value.SourceKey != existing.SourceKey {
		// An email address alone is not proof of account identity.
		return repository.ErrConflict
	}
	if newID == "" {
		value.UserID = existing.UserID
	}
	stored := &accountCredentialModel{}
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("account_id = ?", existing.ID).First(stored).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	existing.Credential = stored
	value.Email, value.EncryptedState, err = merge(existing.Email, stored.EncryptedState)
	return err
}

func upsertKnownAccountByIdentity(tx *gorm.DB, value account.Credential, existing *accountModel) (repository.AccountUpsertResult, accountModel, error) {
	if existing != nil && value.Provider == account.ProviderChatGPT {
		if err := mergeChatGPTIdentity(&value, *existing); err != nil {
			return repository.AccountUpsertResult{}, accountModel{}, err
		}
	}
	row := fromAccountDomain(value)
	// An import without a name keeps the stored one, or names a new account.
	if strings.TrimSpace(row.Name) == "" {
		row.Name = value.DefaultName()
		if existing != nil {
			row.Name = existing.Name
		}
	}
	if existing != nil {
		if value.EncryptedCloudflareCookie == "" || value.EncryptedState == "" || value.ConsoleAPIKeyID == "" || value.EncryptedConsoleWorkOSSession == "" {
			storedCredential := existing.Credential
			if storedCredential == nil {
				storedCredential = &accountCredentialModel{}
				if err := tx.Where("account_id = ?", existing.ID).First(storedCredential).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					return repository.AccountUpsertResult{}, accountModel{}, err
				}
			}
			if value.EncryptedCloudflareCookie == "" {
				value.EncryptedCloudflareCookie = storedCredential.EncryptedCloudflareCookie
			}
			// Re-imports without provider state keep the stored state.
			if value.EncryptedState == "" {
				value.EncryptedState = storedCredential.EncryptedState
			}
			// Imports never carry the Console caches; keep the derived values
			// so a re-import does not force another key read and WorkOS login.
			if value.ConsoleAPIKeyID == "" {
				value.ConsoleAPIKeyID = storedCredential.ConsoleAPIKeyID
			}
			if value.EncryptedConsoleWorkOSSession == "" {
				value.EncryptedConsoleWorkOSSession = storedCredential.EncryptedConsoleWorkOSSession
			}
		}

		if row.AuthStatus == "" {
			row.AuthStatus = existing.AuthStatus
		}
		if row.Plan == "" {
			row.Plan = existing.Plan
		}
		row.ID = existing.ID
		row.CreatedAt = existing.CreatedAt
		row.Enabled = existing.Enabled
		row.Priority = existing.Priority
		row.MaxConcurrent = existing.MaxConcurrent
		row.MinimumRemaining = existing.MinimumRemaining
		row.FailureCount = existing.FailureCount
		row.CooldownUntil = existing.CooldownUntil
		row.LastError = existing.LastError
		row.LastUsedAt = existing.LastUsedAt
		row.ObservedModel = existing.ObservedModel
		row.ObservedModelAt = existing.ObservedModelAt
		// 账号级 Build 路由、XAI 回退记录与 Super entitlement 在 upsert/转换/刷新路径中保留。
		row.BuildAPIFallback = existing.BuildAPIFallback
		row.BuildRouteMode = existing.BuildRouteMode
		row.BuildSuperEntitled = existing.BuildSuperEntitled
		row.EgressNodeID = existing.EgressNodeID
		row.EgressAssignmentMode = existing.EgressAssignmentMode
		row.EgressAssignedAt = existing.EgressAssignedAt
		// reauth_marked_at 与 Update 路径一致：保持 reauth 时永不被普通 upsert 改写。
		applyReauthMarkedAtTransition(&row, *existing)
		if err := tx.Save(&row).Error; err != nil {
			return repository.AccountUpsertResult{}, accountModel{}, err
		}
		if _, err := deleteInvalidEgressLeaseBlocksForAccount(tx, row); err != nil {
			return repository.AccountUpsertResult{}, accountModel{}, err
		}
		if err := saveAccountRelations(tx, value, row.ID); err != nil {
			return repository.AccountUpsertResult{}, accountModel{}, err
		}
		return repository.AccountUpsertResult{ID: row.ID}, row, nil
	}
	if row.AuthStatus == "" {
		row.AuthStatus = string(account.AuthStatusActive)
	}
	if row.AuthStatus == string(account.AuthStatusReauthRequired) && row.ReauthMarkedAt == nil {
		now := time.Now().UTC()
		row.ReauthMarkedAt = &now
	}
	if row.AuthStatus != string(account.AuthStatusReauthRequired) {
		row.ReauthMarkedAt = nil
	}
	if row.Priority == 0 {
		row.Priority = account.DefaultPriority
	}
	if row.MaxConcurrent == 0 {
		row.MaxConcurrent = account.DefaultMaxConcurrent
	}
	row.Enabled = true
	if err := tx.Create(&row).Error; err != nil {
		return repository.AccountUpsertResult{}, accountModel{}, err
	}
	if err := saveAccountRelations(tx, value, row.ID); err != nil {
		return repository.AccountUpsertResult{}, accountModel{}, err
	}
	return repository.AccountUpsertResult{ID: row.ID, Created: true}, row, nil
}

// Update writes only the settings an administrator edits. Tokens, auth state,
// health, usage, egress and synced provider data have their own writers, and a
// save based on an earlier read must not roll them back.
func (r *AccountRepository) Update(ctx context.Context, value account.Credential) (account.Credential, error) {
	var row accountModel
	if err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing accountModel
		if err := tx.Select("id", "provider", "auth_status", "egress_node_id").First(&existing, value.ID).Error; err != nil {
			return err
		}
		value.Provider = account.Provider(existing.Provider)
		row = fromAccountDomain(value)
		row.ID, row.AuthStatus, row.EgressNodeID = existing.ID, existing.AuthStatus, existing.EgressNodeID
		if err := tx.Model(&row).Select("name", "enabled", "priority", "max_concurrent", "minimum_remaining", "build_super_entitled", "build_route_mode", "updated_at").Updates(&row).Error; err != nil {
			return err
		}
		if err := tx.Model(&accountCredentialModel{}).Where("account_id = ?", row.ID).Update("encrypted_cloudflare_cookie", value.EncryptedCloudflareCookie).Error; err != nil {
			return err
		}
		_, err := deleteInvalidEgressLeaseBlocksForAccount(tx, row)
		return err
	}); err != nil {
		return account.Credential{}, mapError(err)
	}
	r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationAccountStateChanged, Provider: account.Provider(row.Provider), AccountID: row.ID})
	return r.Get(ctx, row.ID)
}

// MarkReauthRequired records a rejected credential; the reauth anchor keeps
// the time the account first entered reauthRequired.
func (r *AccountRepository) MarkReauthRequired(ctx context.Context, id uint64, reason string) error {
	var row accountModel
	if err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return markReauthRequiredTx(tx, id, reason, &row)
	}); err != nil {
		return mapError(err)
	}
	r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationAccountStateChanged, Provider: account.Provider(row.Provider), AccountID: id})
	return nil
}

func markReauthRequiredTx(tx *gorm.DB, id uint64, reason string, row *accountModel) error {
	var existing accountModel
	if err := tx.Select("id", "provider", "enabled", "auth_status", "reauth_marked_at", "egress_node_id").First(&existing, id).Error; err != nil {
		return err
	}
	*row = existing
	row.AuthStatus, row.ReauthMarkedAt, row.LastError = string(account.AuthStatusReauthRequired), nil, truncate(reason, 512)
	applyReauthMarkedAtTransition(row, existing)
	if err := tx.Model(row).Select("auth_status", "reauth_marked_at", "last_error", "updated_at").Updates(row).Error; err != nil {
		return err
	}
	_, err := deleteInvalidEgressLeaseBlocksForAccount(tx, *row)
	return err
}

// applyReauthMarkedAtTransition 仅在状态切入 reauthRequired 时打锚点；保持 reauth 时保留原锚点；离开 reauth 时清空。
func applyReauthMarkedAtTransition(row *accountModel, existing accountModel) {
	if row.AuthStatus == string(account.AuthStatusReauthRequired) {
		if existing.AuthStatus == string(account.AuthStatusReauthRequired) && existing.ReauthMarkedAt != nil {
			row.ReauthMarkedAt = existing.ReauthMarkedAt
			return
		}
		if row.ReauthMarkedAt == nil {
			now := time.Now().UTC()
			row.ReauthMarkedAt = &now
		}
		return
	}
	row.ReauthMarkedAt = nil
}

func saveAccountRelations(tx *gorm.DB, value account.Credential, accountID uint64) error {
	value.ID = accountID
	credential := fromAccountCredentialDomain(value)
	if err := tx.Save(&credential).Error; err != nil {
		return err
	}
	if profile := fromWebProfileDomain(value); profile != nil {
		updates := []string{"tier", "synced_at"}
		if profile.NSFWEnabledAt != nil {
			updates = append(updates, "nsfw_enabled_at")
		}
		if profile.TermsAcceptedAt != nil {
			updates = append(updates, "terms_accepted_at")
		}
		if profile.TermsAcceptedVersion > 0 {
			updates = append(updates, "terms_accepted_version")
		}
		if profile.BirthDateSetAt != nil {
			updates = append(updates, "birth_date_set_at")
		}
		if strings.TrimSpace(profile.EgressIdentity) != "" {
			updates = append(updates, "egress_identity")
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "account_id"}},
			DoUpdates: clause.AssignmentColumns(updates),
		}).Create(profile).Error
	}
	return tx.Where("account_id = ?", accountID).Delete(&webAccountProfileModel{}).Error
}

func (r *AccountRepository) UpdateMany(ctx context.Context, providerValue account.Provider, ids []uint64, updates repository.AccountUpdates) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	values := make(map[string]any, 4)
	if updates.Enabled != nil {
		values["enabled"] = *updates.Enabled
	}
	if updates.Priority != nil {
		values["priority"] = *updates.Priority
	}
	if updates.MaxConcurrent != nil {
		values["max_concurrent"] = *updates.MaxConcurrent
	}
	if updates.MinimumRemaining != nil {
		values["minimum_remaining"] = *updates.MinimumRemaining
	}
	if len(values) == 0 {
		return 0, nil
	}
	var updated int64
	err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for start := 0; start < len(ids); start += accountUpdateBatchSize {
			end := min(start+accountUpdateBatchSize, len(ids))
			var rows []accountModel
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "provider").Where("id IN ?", ids[start:end]).Order("id ASC").Find(&rows).Error; err != nil {
				return err
			}
			if len(rows) != end-start {
				return repository.ErrAccountPoolMismatch
			}
			for _, row := range rows {
				if account.Provider(row.Provider) != providerValue {
					return repository.ErrAccountPoolMismatch
				}
			}
		}
		for start := 0; start < len(ids); start += accountUpdateBatchSize {
			end := min(start+accountUpdateBatchSize, len(ids))
			result := tx.Model(&accountModel{}).Where("provider = ? AND id IN ?", providerValue, ids[start:end]).Updates(values)
			if result.Error != nil {
				return result.Error
			}
			updated += result.RowsAffected
		}
		if providerValue == account.ProviderBuild && updates.Enabled != nil && !*updates.Enabled {
			if err := tx.Where("account_id IN ?", ids).Delete(&accountEgressLeaseBlockModel{}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if updated > 0 {
		r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationAccountStateChanged})
	}
	return updated, nil
}
