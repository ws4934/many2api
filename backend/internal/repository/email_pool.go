package repository

import (
	"context"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
)

// EmailPoolRepository persists used/unused registration email addresses.
type EmailPoolRepository interface {
	ListEmailPool(ctx context.Context, kind string) ([]emailpool.Entry, error)
	// MarkEmailPoolUsed inserts the entry when missing and marks it used.
	MarkEmailPoolUsed(ctx context.Context, kind, provider, email, domain, usedFor string) error
	// AddEmailPoolEntry inserts an unused entry when missing; existing rows are kept.
	AddEmailPoolEntry(ctx context.Context, value emailpool.Entry) error
	ReleaseEmailPool(ctx context.Context, kind, email string) error
	IsEmailPoolUsed(ctx context.Context, kind, email string) (bool, error)
}
