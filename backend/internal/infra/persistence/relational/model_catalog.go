package relational

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/model"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type catalogRouteKey struct {
	value      string
	capability model.Capability
}

func (r *ModelRepository) UpsertDiscovered(ctx context.Context, provider account.Provider, upstreamModels []string) error {
	changed := false
	err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing []modelRouteModel
		if err := tx.Where("provider = ?", provider).Find(&existing).Error; err != nil {
			return err
		}
		publicIDs := make(map[catalogRouteKey]bool, len(existing))
		upstreams := make(map[catalogRouteKey]bool, len(existing))
		for _, row := range existing {
			if row.Origin != string(model.OriginManual) {
				capability := model.Capability(row.Capability)
				publicIDs[catalogRouteKey{row.PublicID, capability}] = true
				upstreams[catalogRouteKey{row.UpstreamModel, capability}] = true
			}
		}
		rows := make([]modelRouteModel, 0, len(upstreamModels))
		for _, upstreamModel := range upstreamModels {
			localID, capability := discoveredRouteDefaults(provider, upstreamModel)
			publicID, ok := model.NormalizePublicID(provider, localID)
			if !ok {
				return fmt.Errorf("Provider %s 发现了无效模型 ID %q", provider, localID)
			}
			// Renaming one capability of a shared name leaves no compatibility
			// alias. Its managed upstream is still present; never recreate it.
			key := catalogRouteKey{publicID, capability}
			if publicIDs[key] || upstreams[catalogRouteKey{upstreamModel, capability}] {
				continue
			}
			// A discovered model whose canonical public ID is already reserved as
			// another route compatibility alias cannot be inserted. Skip it and
			// keep the rest of the batch: aborting here lets one historical rename
			// permanently hide every future model of this provider.
			if err := ensureModelPublicIDNotAlias(tx, publicID, 0); err != nil {
				if errors.Is(err, repository.ErrConflict) {
					continue
				}
				return err
			}
			publicIDs[key] = true
			rows = append(rows, modelRouteModel{PublicID: publicID, CatalogPublicID: publicID, Provider: string(provider), UpstreamModel: upstreamModel, Capability: string(capability), Origin: string(model.OriginDiscovered), Enabled: true})
		}
		if len(rows) > 0 {
			// Concurrent discovery is guarded by the managed-route partial unique index.
			result := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(rows, 200)
			changed = result.Error == nil && result.RowsAffected > 0
			return result.Error
		}
		return nil
	})
	if err == nil && changed {
		r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationRouteChanged, Provider: provider})
	}
	return err
}

func discoveredRouteDefaults(provider account.Provider, upstreamModel string) (string, model.Capability) {
	switch provider {
	case account.ProviderWeb:
		switch upstreamModel {
		case "grok-imagine-image":
			return "grok-imagine-image-lite", model.CapabilityImage
		case "grok-imagine-image-quality":
			return "grok-imagine-image", model.CapabilityImage
		case "grok-imagine-image-2.0":
			return upstreamModel, model.CapabilityImage
		case "imagine-image-edit":
			return "grok-imagine-image-edit", model.CapabilityImageEdit
		case "grok-imagine-video":
			return upstreamModel, model.CapabilityVideo
		default:
			return upstreamModel, model.CapabilityChat
		}
	case account.ProviderBuild:
		if upstreamModel == "grok-imagine-video-1.5" {
			return upstreamModel, model.CapabilityVideo
		}
		return upstreamModel, model.CapabilityResponses
	case account.ProviderChatGPT:
		// The image routes come from the ChatGPT catalog; discovery only sees
		// their upstream IDs (gpt-image-2, gpt-image-2.6*, codex-gpt-image-*)
		// through the account capability overlay and must never turn them into
		// chat routes.
		switch {
		case strings.HasPrefix(strings.TrimPrefix(upstreamModel, "codex-"), "gpt-image-"):
			return upstreamModel, model.CapabilityImage
		case upstreamModel == "chatgpt-tts":
			return upstreamModel, model.CapabilityTTS
		case upstreamModel == "chatgpt-transcribe":
			return upstreamModel, model.CapabilitySTT
		}
		return upstreamModel, model.CapabilityResponses
	case account.ProviderConsole:
		switch upstreamModel {
		case "grok-imagine-image", "grok-imagine-image-quality", "grok-imagine-image-2.0":
			// The catalog also registers image_edit for the same public model.
			// Discovery only needs one existing managed capability to remain
			// idempotent and must never synthesize a Responses route.
			return upstreamModel, model.CapabilityImage
		case "grok-imagine-video", "grok-imagine-video-1.5":
			return upstreamModel, model.CapabilityVideo
		case "grok-voice-latest", "grok-voice-think-fast-2.0", "grok-voice-think-fast-1.0":
			return upstreamModel, model.CapabilityRealtime
		case "grok-stt":
			return upstreamModel, model.CapabilitySTT
		default:
			return upstreamModel, model.CapabilityResponses
		}
	default:
		return upstreamModel, model.CapabilityResponses
	}
}

func (r *ModelRepository) UpsertRoutes(ctx context.Context, values []model.Route) error {
	providers := make(map[account.Provider]struct{}, len(values))
	for _, value := range values {
		providers[value.Provider] = struct{}{}
	}
	changedProviders := make(map[account.Provider]struct{}, len(providers))
	err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, original := range values {
			value := original
			publicID, ok := model.NormalizePublicID(value.Provider, value.PublicID)
			if !ok {
				return fmt.Errorf("模型路由目录包含无效公开 ID %q", value.PublicID)
			}
			value.PublicID = publicID
			if strings.TrimSpace(value.PublicID) == "" || strings.TrimSpace(value.UpstreamModel) == "" || value.Provider == "" || value.Capability == "" {
				return fmt.Errorf("模型路由目录包含无效条目")
			}
			var existing modelRouteModel
			err := tx.Where("provider = ? AND capability = ? AND origin <> ?", value.Provider, value.Capability, model.OriginManual).
				Where("public_id = ? OR catalog_public_id = ? OR (catalog_public_id = '' AND upstream_model = ?)", value.PublicID, value.PublicID, value.UpstreamModel).
				First(&existing).Error
			if err == nil {
				if existing.CatalogPublicID == "" {
					if err := tx.Model(&existing).UpdateColumn("catalog_public_id", value.PublicID).Error; err != nil {
						return err
					}
				}
				continue
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if err := ensureModelPublicIDNotAlias(tx, value.PublicID, 0); err != nil {
				return err
			}
			fallbackOrigin := model.OriginDiscovered
			if value.Provider == account.ProviderWeb {
				fallbackOrigin = model.OriginCatalog
			}
			row := modelRouteModel{PublicID: value.PublicID, CatalogPublicID: value.PublicID, Provider: string(value.Provider), UpstreamModel: value.UpstreamModel, Capability: string(value.Capability), Origin: string(normalizeRouteOrigin(value.Origin, fallbackOrigin)), Enabled: value.Enabled}
			if err := tx.Create(&row).Error; err != nil {
				return mapError(err)
			}
			changedProviders[value.Provider] = struct{}{}
		}
		return nil
	})
	if err == nil {
		for provider := range changedProviders {
			r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationRouteChanged, Provider: provider})
		}
	}
	return err
}

// Before catalog_public_id existed, renaming retained the old name as an
// alias, or left it on a sibling capability. Use that evidence only for rows
// without a baseline; arbitrary historical aliases are not naming preferences.
func inferLegacyCatalogNames(tx *gorm.DB, rows []modelRouteModel, catalog []model.Route) error {
	legacy := make(map[uint64]string)
	type nameOwner struct{ publicID, upstream string }
	owners := make(map[nameOwner]bool)
	for _, row := range rows {
		owners[nameOwner{row.PublicID, row.UpstreamModel}] = true
		if row.CatalogPublicID == "" && row.Origin != string(model.OriginManual) {
			legacy[row.ID] = row.UpstreamModel
		}
	}
	if len(legacy) == 0 {
		return nil
	}
	var aliases []modelRouteAliasModel
	if err := tx.Where("model_route_id IN (?)", tx.Model(&modelRouteModel{}).
		Select("id").Where("provider = ? AND catalog_public_id = ''", rows[0].Provider)).Find(&aliases).Error; err != nil {
		return err
	}
	for _, alias := range aliases {
		if upstream, ok := legacy[alias.ModelRouteID]; ok {
			owners[nameOwner{alias.Alias, upstream}] = true
		}
	}
	defaults := make(map[catalogRouteKey]string)
	for _, value := range catalog {
		if owners[nameOwner{value.PublicID, value.UpstreamModel}] {
			defaults[catalogRouteKey{value.UpstreamModel, value.Capability}] = value.PublicID
		}
	}
	for i, row := range rows {
		if _, ok := legacy[row.ID]; ok {
			rows[i].CatalogPublicID = row.PublicID
			if name := defaults[catalogRouteKey{row.UpstreamModel, model.Capability(row.Capability)}]; name != "" {
				rows[i].CatalogPublicID = name
			}
		}
	}
	return nil
}

func (r *ModelRepository) DeleteRetiredRoutes(ctx context.Context, provider account.Provider, catalog []model.Route) error {
	current := make(map[model.Capability][]string)
	for _, value := range catalog {
		current[value.Capability] = append(current[value.Capability], value.UpstreamModel)
	}
	var deleted int64
	err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for capability, upstream := range current {
			result := tx.Where("provider = ? AND origin <> ? AND capability = ? AND upstream_model NOT IN ?", provider, model.OriginManual, capability, upstream).
				Delete(&modelRouteModel{})
			if result.Error != nil {
				return result.Error
			}
			deleted += result.RowsAffected
		}
		return nil
	})
	if err == nil && deleted > 0 {
		r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationRouteChanged, Provider: provider})
	}
	return err
}

func (r *ModelRepository) ReplaceProviderRoutes(ctx context.Context, provider account.Provider, values []model.Route) error {
	err := r.db.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		normalizedValues := make([]model.Route, len(values))
		for index, value := range values {
			publicID, ok := model.NormalizePublicID(provider, value.PublicID)
			if !ok {
				return fmt.Errorf("模型路由目录包含无效公开 ID %q", value.PublicID)
			}
			value.PublicID = publicID
			if strings.TrimSpace(value.PublicID) == "" || strings.TrimSpace(value.UpstreamModel) == "" || value.Provider != provider || value.Capability == "" {
				return fmt.Errorf("模型路由目录包含无效条目")
			}
			normalizedValues[index] = value
		}
		values = normalizedValues
		var existing []modelRouteModel
		if err := tx.Where("provider = ?", provider).Find(&existing).Error; err != nil {
			return err
		}

		if err := inferLegacyCatalogNames(tx, existing, values); err != nil {
			return err
		}
		byCatalogID := make(map[catalogRouteKey]modelRouteModel, len(existing))
		byUpstreamNonManual := make(map[catalogRouteKey][]modelRouteModel, len(existing))
		for _, row := range existing {
			if row.Origin == string(model.OriginManual) {
				continue
			}
			publicKey := catalogRouteKey{value: row.CatalogPublicID, capability: model.Capability(row.Capability)}
			if current, exists := byCatalogID[publicKey]; !exists || row.ID < current.ID {
				byCatalogID[publicKey] = row
			}
			upstreamKey := catalogRouteKey{value: row.UpstreamModel, capability: model.Capability(row.Capability)}
			byUpstreamNonManual[upstreamKey] = append(byUpstreamNonManual[upstreamKey], row)
		}
		matched := make(map[int]modelRouteModel, len(values))
		usedIDs := make(map[uint64]bool, len(values))
		for index, value := range values {
			publicKey := catalogRouteKey{value: value.PublicID, capability: value.Capability}
			if row, ok := byCatalogID[publicKey]; ok && !usedIDs[row.ID] {
				matched[index] = row
				usedIDs[row.ID] = true
				continue
			}
			// 仅回退匹配非手动路由，避免把手动别名路由改写成目录项。
			candidates := byUpstreamNonManual[catalogRouteKey{value: value.UpstreamModel, capability: value.Capability}]
			var chosen modelRouteModel
			found := false
			for _, candidate := range candidates {
				if usedIDs[candidate.ID] {
					continue
				}
				if !found || candidate.ID < chosen.ID {
					chosen = candidate
					found = true
				}
			}
			if found {
				matched[index] = chosen
				usedIDs[chosen.ID] = true
			}
		}
		for _, row := range existing {
			if usedIDs[row.ID] || row.Origin == string(model.OriginManual) {
				continue
			}
			if err := tx.Delete(&modelRouteModel{}, row.ID).Error; err != nil {
				return err
			}
		}
		// Match on catalog identity first. Only untouched names follow a
		// provider rename. Alias promotion below must use the effective names.
		catalogIDs := make([]string, len(values))
		overrides := make(map[catalogRouteKey]bool)
		for index, value := range values {
			catalogIDs[index] = value.PublicID
			if row, ok := matched[index]; ok && row.PublicID != row.CatalogPublicID {
				values[index].PublicID = row.PublicID
				overrides[catalogRouteKey{row.PublicID, value.Capability}] = true
			}
		}
		// A catalog name may have multiple capability rows. When a previous
		// catalog rename preserved that name as an alias to one member, restoring
		// it must promote the alias back to the formal group name before every
		// matched capability row is validated. A catalog rename may also move a
		// historical alias from one reconciled route to another (for example when
		// an upstream protocol gains distinct public products). This is safe only
		// when the current owner is itself retained by this same catalog update;
		// aliases owned by manual or unrelated routes remain conflicts.
		matchedIDsByPublicID := make(map[string]map[uint64]struct{}, len(values))
		for index, value := range values {
			ids := matchedIDsByPublicID[value.PublicID]
			if ids == nil {
				ids = make(map[uint64]struct{})
				matchedIDsByPublicID[value.PublicID] = ids
			}
			if row, ok := matched[index]; ok {
				ids[row.ID] = struct{}{}
			}
		}
		for publicID, routeIDs := range matchedIDsByPublicID {
			var alias modelRouteAliasModel
			err := tx.Where("alias = ?", publicID).First(&alias).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if _, owned := routeIDs[alias.ModelRouteID]; !owned && !usedIDs[alias.ModelRouteID] {
				return fmt.Errorf("%w: 模型公开 ID %q 已被路由 %d 保留为兼容名称", repository.ErrConflict, publicID, alias.ModelRouteID)
			}
			if err := tx.Delete(&modelRouteAliasModel{}, "alias = ?", publicID).Error; err != nil {
				return err
			}
		}
		for index, value := range values {
			routeID := uint64(0)
			if row, ok := matched[index]; ok {
				routeID = row.ID
			}
			if err := ensureModelPublicIDNotAlias(tx, value.PublicID, routeID); err != nil {
				return err
			}
		}
		// Temporary values allow public IDs or upstream identifiers to be swapped while
		// stable route IDs and key permissions survive.
		for index, row := range matched {
			if row.PublicID != values[index].PublicID {
				if err := preserveModelRouteAlias(tx, row.PublicID, row.ID); err != nil {
					return err
				}
			}
		}
		for _, row := range matched {
			updates := map[string]any{
				"public_id":      fmt.Sprintf("__grok2api_reconcile_%d", row.ID),
				"upstream_model": fmt.Sprintf("__grok2api_upstream_reconcile_%d", row.ID),
			}
			if err := tx.Model(&modelRouteModel{}).Where("id = ?", row.ID).Updates(updates).Error; err != nil {
				return mapError(err)
			}
		}
		for index, value := range values {
			updates := map[string]any{
				"catalog_public_id": catalogIDs[index],
				"public_id":         value.PublicID,
				"upstream_model":    value.UpstreamModel,
				"capability":        value.Capability,
				"origin":            model.OriginCatalog,
			}
			if row, ok := matched[index]; ok {
				if err := tx.Model(&modelRouteModel{}).Where("id = ?", row.ID).Updates(updates).Error; err != nil {
					return mapError(err)
				}
				if row.UpstreamModel != value.UpstreamModel {
					if err := renameAccountModelCapability(tx, provider, row.UpstreamModel, value.UpstreamModel); err != nil {
						return err
					}
				}
				continue
			}
			// A newly introduced product may use an administrator's chosen name.
			// Leave it pending until the name is free rather than hijacking that route.
			if overrides[catalogRouteKey{value.PublicID, value.Capability}] {
				continue
			}
			row := modelRouteModel{PublicID: value.PublicID, CatalogPublicID: catalogIDs[index], Provider: string(provider), UpstreamModel: value.UpstreamModel, Capability: string(value.Capability), Origin: string(model.OriginCatalog), Enabled: value.Enabled}
			if err := tx.Create(&row).Error; err != nil {
				return mapError(err)
			}
		}
		return nil
	})
	if err == nil {
		r.notifyInvalidation(ctx, repository.InvalidationEvent{Kind: repository.InvalidationRouteChanged, Provider: provider})
	}
	return err
}

func renameAccountModelCapability(tx *gorm.DB, provider account.Provider, oldModel, newModel string) error {
	providerAccounts := tx.Model(&accountModel{}).Select("id").Where("provider = ?", provider)
	duplicates := tx.Model(&accountModelCapabilityModel{}).
		Select("account_id").
		Where("upstream_model = ? AND account_id IN (?)", newModel, providerAccounts)
	if err := tx.Where("upstream_model = ? AND account_id IN (?) AND account_id IN (?)", oldModel, providerAccounts, duplicates).
		Delete(&accountModelCapabilityModel{}).Error; err != nil {
		return err
	}
	return tx.Model(&accountModelCapabilityModel{}).
		Where("upstream_model = ? AND account_id IN (?)", oldModel, providerAccounts).
		Update("upstream_model", newModel).Error
}

func normalizeRouteOrigin(value, fallback model.Origin) model.Origin {
	if value == model.OriginCatalog || value == model.OriginDiscovered || value == model.OriginManual {
		return value
	}
	return fallback
}
