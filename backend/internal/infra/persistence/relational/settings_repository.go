package relational

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	settingsdomain "github.com/chenyme/grok2api/backend/internal/domain/settings"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"gorm.io/gorm"
)

const runtimeSettingsKey = "gateway"

type runtimeSettingsPayload struct {
	Config                    settingsdomain.Config `json:"config"`
	EncryptedOmniMailPassword string                `json:"encryptedOmniMailPassword,omitempty"`
}

type RuntimeSettingsRepository struct {
	database *Database
	cipher   *security.Cipher
}

func NewRuntimeSettingsRepository(database *Database) *RuntimeSettingsRepository {
	return &RuntimeSettingsRepository{database: database}
}

func NewEncryptedRuntimeSettingsRepository(database *Database, cipher *security.Cipher) *RuntimeSettingsRepository {
	return &RuntimeSettingsRepository{database: database, cipher: cipher}
}

func (r *RuntimeSettingsRepository) encryptPassword(password string) (string, error) {
	if r.cipher == nil {
		return "", errors.New("运行设置未配置凭据加密器")
	}
	return r.cipher.Encrypt(password)
}

func (r *RuntimeSettingsRepository) encode(value settingsdomain.Config) ([]byte, error) {
	payload := runtimeSettingsPayload{Config: value}
	if reg := value.ProviderMuse.Registration; reg != nil && reg.OmniMailPassword != "" {
		encrypted, err := r.encryptPassword(reg.OmniMailPassword)
		if err != nil {
			return nil, err
		}
		copy := *reg
		copy.OmniMailPassword = ""
		payload.Config.ProviderMuse.Registration = &copy
		payload.EncryptedOmniMailPassword = encrypted
	}
	return json.Marshal(payload)
}

// Migrate only the secret. Re-encoding Config here would silently discard
// settings written by newer instances during a rolling upgrade.
func (r *RuntimeSettingsRepository) migratePassword(ctx context.Context, row runtimeSettingsModel, password string) error {
	encrypted, err := r.encryptPassword(password)
	if err != nil {
		return err
	}
	var root map[string]any
	decoder := json.NewDecoder(strings.NewReader(row.ValueJSON))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil {
		return err
	}
	reg := root
	for _, name := range []string{"config", "ProviderMuse", "Registration"} {
		var child map[string]any
		for key, value := range reg {
			if strings.EqualFold(key, name) {
				if child != nil {
					return errors.New("重复的 Muse 设置字段")
				}
				child, _ = value.(map[string]any)
			}
		}
		if child == nil {
			return errors.New("无法定位 Muse 注册设置")
		}
		reg = child
	}
	for key := range reg {
		if strings.EqualFold(key, "OmniMailPassword") {
			delete(reg, key)
		}
	}
	root["encryptedOmniMailPassword"] = encrypted
	encoded, err := json.Marshal(root)
	if err != nil {
		return err
	}
	result := r.database.db.WithContext(ctx).Model(&runtimeSettingsModel{}).
		Where("key = ? AND revision = ?", runtimeSettingsKey, row.Revision).
		UpdateColumn("value_json", string(encoded))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return repository.ErrConflict
	}
	return nil
}

func (r *RuntimeSettingsRepository) Get(ctx context.Context) (settingsdomain.Config, time.Time, uint64, bool, error) {
	value, updatedAt, revision, found, err := r.read(ctx)
	if errors.Is(err, repository.ErrConflict) {
		// The concurrent editor may have cleared the password. Never return
		// the stale plaintext to the runtime, even briefly.
		return r.read(ctx)
	}
	return value, updatedAt, revision, found, err
}

func (r *RuntimeSettingsRepository) read(ctx context.Context) (settingsdomain.Config, time.Time, uint64, bool, error) {
	var row runtimeSettingsModel
	err := r.database.db.WithContext(ctx).Where("key = ?", runtimeSettingsKey).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return settingsdomain.Config{}, time.Time{}, 0, false, nil
	}
	if err != nil {
		return settingsdomain.Config{}, time.Time{}, 0, false, err
	}
	var payload runtimeSettingsPayload
	if err := json.Unmarshal([]byte(row.ValueJSON), &payload); err != nil {
		return settingsdomain.Config{}, time.Time{}, 0, false, fmt.Errorf("解析运行设置: %w", err)
	}
	reg := payload.Config.ProviderMuse.Registration
	if payload.EncryptedOmniMailPassword != "" {
		if reg == nil || r.cipher == nil || reg.OmniMailPassword != "" {
			return settingsdomain.Config{}, time.Time{}, 0, false, errors.New("OmniMail 密码配置无效或缺少加密器")
		}
		reg.OmniMailPassword, err = r.cipher.Decrypt(payload.EncryptedOmniMailPassword)
		if err != nil {
			return settingsdomain.Config{}, time.Time{}, 0, false, fmt.Errorf("解密 OmniMail 密码: %w", err)
		}
	} else if reg != nil && reg.OmniMailPassword != "" {
		if err := r.migratePassword(ctx, row, reg.OmniMailPassword); err != nil {
			return settingsdomain.Config{}, time.Time{}, 0, false, fmt.Errorf("迁移 OmniMail 密码: %w", err)
		}
	}
	return payload.Config, row.UpdatedAt, row.Revision, true, nil
}

func (r *RuntimeSettingsRepository) Save(ctx context.Context, value settingsdomain.Config, expectedRevision uint64) (time.Time, uint64, error) {
	payload, err := r.encode(value)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("编码运行设置: %w", err)
	}
	now := time.Now().UTC()
	nextRevision := expectedRevision + 1
	if expectedRevision == 0 {
		row := runtimeSettingsModel{Key: runtimeSettingsKey, ValueJSON: string(payload), Revision: nextRevision, UpdatedAt: now}
		if err := r.database.db.WithContext(ctx).Create(&row).Error; err != nil {
			if errors.Is(mapError(err), repository.ErrConflict) {
				return time.Time{}, 0, repository.ErrConflict
			}
			return time.Time{}, 0, err
		}
		return now, nextRevision, nil
	}
	result := r.database.db.WithContext(ctx).Model(&runtimeSettingsModel{}).
		Where("key = ? AND revision = ?", runtimeSettingsKey, expectedRevision).
		Updates(map[string]any{"value_json": string(payload), "revision": nextRevision, "updated_at": now})
	if result.Error != nil {
		return time.Time{}, 0, result.Error
	}
	if result.RowsAffected != 1 {
		return time.Time{}, 0, repository.ErrConflict
	}
	return now, nextRevision, nil
}
