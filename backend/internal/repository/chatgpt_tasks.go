package repository

import (
	"context"
	"time"
)

// ChatGPTTaskRecord is the durable form of a ChatGPT registration task.
type ChatGPTTaskRecord struct {
	ID            string
	State         string
	Step          string
	Email         string
	EmailProvider string
	BatchID       string
	BatchIndex    int
	AccountID     uint64
	UserID        string
	Plan          string
	Error         string
	Logs          []string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// ChatGPTTaskStore persists ChatGPT registration task history across restarts.
type ChatGPTTaskStore interface {
	Upsert(ctx context.Context, record ChatGPTTaskRecord) error
	List(ctx context.Context, limit int) ([]ChatGPTTaskRecord, error)
	Get(ctx context.Context, id string) (ChatGPTTaskRecord, bool, error)
	DeleteFinished(ctx context.Context) (int64, error)
}
