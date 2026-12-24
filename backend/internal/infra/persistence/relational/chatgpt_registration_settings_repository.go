package relational

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	settingsdomain "github.com/chenyme/grok2api/backend/internal/domain/settings"
	"gorm.io/gorm"
)

const chatGPTRegistrationSettingsKey = "chatgpt_registration"

type ChatGPTRegistrationSettingsRepository struct {
	database *Database
}

func NewChatGPTRegistrationSettingsRepository(database *Database) *ChatGPTRegistrationSettingsRepository {
	return &ChatGPTRegistrationSettingsRepository{database: database}
}

func (r *ChatGPTRegistrationSettingsRepository) Get(ctx context.Context) (settingsdomain.ChatGPTRegistrationSettings, bool, error) {
	var row runtimeSettingsModel
	err := r.database.db.WithContext(ctx).Where("key = ?", chatGPTRegistrationSettingsKey).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return settingsdomain.ChatGPTRegistrationSettings{}, false, nil
	}
	if err != nil {
		return settingsdomain.ChatGPTRegistrationSettings{}, false, err
	}
	var value settingsdomain.ChatGPTRegistrationSettings
	if err := json.Unmarshal([]byte(row.ValueJSON), &value); err != nil {
		return settingsdomain.ChatGPTRegistrationSettings{}, false, fmt.Errorf("解析 ChatGPT 自动补号设置: %w", err)
	}
	return value, true, nil
}

func (r *ChatGPTRegistrationSettingsRepository) Save(ctx context.Context, value settingsdomain.ChatGPTRegistrationSettings) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	return r.database.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row runtimeSettingsModel
		err := tx.Where("key = ?", chatGPTRegistrationSettingsKey).First(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return tx.Create(&runtimeSettingsModel{
				Key: chatGPTRegistrationSettingsKey, ValueJSON: string(payload), Revision: 1, UpdatedAt: now,
			}).Error
		}
		if err != nil {
			return err
		}
		return tx.Model(&runtimeSettingsModel{}).
			Where("key = ?", chatGPTRegistrationSettingsKey).
			Updates(map[string]any{"value_json": string(payload), "revision": row.Revision + 1, "updated_at": now}).Error
	})
}
