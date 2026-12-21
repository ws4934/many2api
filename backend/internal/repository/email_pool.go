package repository

import (
	"context"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
)

// EmailPoolRepository manages mailbox inventory and task-owned reservations.
type EmailPoolRepository interface {
	// ImportGmail stores a validated set atomically. The returned rows omit secrets.
	ImportGmail(ctx context.Context, values []emailpool.Entry, replace bool) ([]emailpool.Entry, int, error)
	AvailableGmail(ctx context.Context, limit int) ([]emailpool.Entry, error)
	ReserveIfPooled(ctx context.Context, email, owner string) (bool, error)
	GetPoolEntry(ctx context.Context, id uint64) (emailpool.Entry, error)
	SetPoolDisabled(ctx context.Context, id uint64, disabled bool) error
	ExpireReservations(ctx context.Context, now time.Time) error
	ProtectReservation(ctx context.Context, owner string, until time.Time) error
	SettleReservation(ctx context.Context, owner, state string, accountID uint64, reason string) error
	ListEmailPool(ctx context.Context, kind string) ([]emailpool.Entry, error)
	// ClaimRegistrationEmail reserves an existing credential; id=0 picks the first available entry of this kind.
	ClaimRegistrationEmail(ctx context.Context, kind string, id uint64, usedFor string) (emailpool.Entry, error)
	ReleaseRegistrationEmail(ctx context.Context, id uint64, usedFor string) error
	// MarkEmailPoolUsed inserts the entry when missing and marks it used.
	MarkEmailPoolUsed(ctx context.Context, kind, provider, email, domain, usedFor string) error
	// AddEmailPoolEntry inserts an unused entry when missing; existing rows are kept.
	AddEmailPoolEntry(ctx context.Context, value emailpool.Entry) error
	SaveEmailPoolCredential(ctx context.Context, value emailpool.Entry) error
	ReleaseEmailPool(ctx context.Context, kind, email string) error
	ReleaseEmailPoolByID(ctx context.Context, id uint64) error
	ReleaseEmailPoolByEmail(ctx context.Context, email string) error
	DeleteEmailPoolEntry(ctx context.Context, id uint64) error
	IsEmailPoolUsed(ctx context.Context, kind, email string) (bool, error)
}
