package relational

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/chenyme/grok2api/backend/internal/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type chatgptTaskModel struct {
	ID            string    `gorm:"size:64;primaryKey"`
	State         string    `gorm:"size:32;not null;index"`
	Step          string    `gorm:"size:255;not null;default:''"`
	Email         string    `gorm:"size:320;not null;default:''"`
	EmailProvider string    `gorm:"size:32;not null;default:''"`
	BatchID       string    `gorm:"size:64;not null;default:'';index"`
	BatchIndex    int       `gorm:"not null;default:0"`
	AccountID     uint64    `gorm:"not null;default:0"`
	UserID        string    `gorm:"size:255;not null;default:''"`
	Plan          string    `gorm:"size:64;not null;default:''"`
	ErrorText     string    `gorm:"type:text;not null;default:''"`
	LogsJSON      string    `gorm:"type:text;not null;default:''"`
	CreatedAt     time.Time `gorm:"not null;index"`
	UpdatedAt     time.Time `gorm:"not null;index"`
}

func (chatgptTaskModel) TableName() string { return "chatgpt_registration_tasks" }

type ChatGPTTaskStore struct {
	database *Database
}

func NewChatGPTTaskStore(database *Database) *ChatGPTTaskStore {
	return &ChatGPTTaskStore{database: database}
}

func (s *ChatGPTTaskStore) Upsert(ctx context.Context, record repository.ChatGPTTaskRecord) error {
	logs, err := json.Marshal(record.Logs)
	if err != nil {
		return err
	}
	if record.Logs == nil {
		logs = []byte("[]")
	}
	model := chatgptTaskModel{
		ID: record.ID, State: record.State, Step: record.Step, Email: record.Email,
		EmailProvider: record.EmailProvider, BatchID: record.BatchID, BatchIndex: record.BatchIndex,
		AccountID: record.AccountID, UserID: record.UserID, Plan: record.Plan, ErrorText: record.Error,
		LogsJSON: string(logs), CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
	}
	return s.database.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"state", "step", "email", "email_provider", "batch_id", "batch_index", "account_id",
			"user_id", "plan", "error_text", "logs_json", "updated_at",
		}),
	}).Create(&model).Error
}

func (s *ChatGPTTaskStore) List(ctx context.Context, limit int) ([]repository.ChatGPTTaskRecord, error) {
	query := s.database.db.WithContext(ctx).Order("created_at DESC, id DESC")
	if limit > 0 {
		query = query.Limit(limit)
	}
	var rows []chatgptTaskModel
	if err := query.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]repository.ChatGPTTaskRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, taskRecordFromModel(row))
	}
	return out, nil
}

func (s *ChatGPTTaskStore) Get(ctx context.Context, id string) (repository.ChatGPTTaskRecord, bool, error) {
	var row chatgptTaskModel
	err := s.database.db.WithContext(ctx).Where("id = ?", id).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return repository.ChatGPTTaskRecord{}, false, nil
	}
	if err != nil {
		return repository.ChatGPTTaskRecord{}, false, err
	}
	return taskRecordFromModel(row), true, nil
}

func (s *ChatGPTTaskStore) DeleteFinished(ctx context.Context) (int64, error) {
	result := s.database.db.WithContext(ctx).
		Where("state IN ?", []string{"done", "failed", "cancelled"}).
		Delete(&chatgptTaskModel{})
	return result.RowsAffected, result.Error
}

func taskRecordFromModel(row chatgptTaskModel) repository.ChatGPTTaskRecord {
	logs := []string{}
	if row.LogsJSON != "" {
		_ = json.Unmarshal([]byte(row.LogsJSON), &logs)
		if logs == nil {
			logs = []string{}
		}
	}
	return repository.ChatGPTTaskRecord{
		ID: row.ID, State: row.State, Step: row.Step, Email: row.Email, EmailProvider: row.EmailProvider,
		BatchID: row.BatchID, BatchIndex: row.BatchIndex, AccountID: row.AccountID, UserID: row.UserID,
		Plan: row.Plan, Error: row.ErrorText, Logs: logs, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}
