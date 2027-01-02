package repository

import (
	"context"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
)

type EmailPoolQuery struct {
	Kind, Search, ExactEmail string
	Filter                   string
	AvailableOnly            bool
	ID                       uint64
	Offset, Limit            int
}

// EmailPoolSummary never contains credential material (Metadata stays empty).
type EmailPoolSummary struct {
	emailpool.Entry
	HasCredential  bool
	PrimaryBinding bool
}

// EmailPoolRepository manages mailbox inventory and task-owned reservations.
type EmailPoolRepository interface {
	QueryEmailPool(ctx context.Context, query EmailPoolQuery) ([]EmailPoolSummary, int64, error)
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
	ClaimDomainLogin(ctx context.Context, email, owner string) (emailpool.Entry, error)
	ClaimSingleGmail(ctx context.Context, email string, poolID, accountID uint64, owner string) (emailpool.Entry, bool, error)
	ClaimReviewLogin(ctx context.Context, id uint64, usedFor string) (emailpool.Entry, error)
	ReleaseRegistrationEmail(ctx context.Context, id uint64, usedFor string) error
	// MarkEmailPoolUsed inserts the entry when missing and marks it used.
	MarkEmailPoolUsed(ctx context.Context, kind, provider, email, domain, usedFor string) error
	// ClaimICloudAlias atomically reserves an unused local alias, or returns ErrNotFound.
	ClaimICloudAlias(ctx context.Context, usedFor string) (string, error)
	// SyncICloudAliases mirrors the active OmniMail aliases; used rows are never touched.
	SyncICloudAliases(ctx context.Context, emails []string) (emailpool.AliasSync, error)
	// ReconcileICloudAliases marks unused aliases that already have an account as used.
	ReconcileICloudAliases(ctx context.Context) (int64, error)
	ICloudAliasCounts(ctx context.Context) (emailpool.AliasCounts, error)
	// AddEmailPoolEntry inserts an unused entry when missing; existing rows are kept.
	AddEmailPoolEntry(ctx context.Context, value emailpool.Entry) error
	SaveEmailPoolCredential(ctx context.Context, value emailpool.Entry) error
	ReleaseEmailPool(ctx context.Context, kind, email string) error
	ReleaseEmailPoolByID(ctx context.Context, id uint64) error
	ReleaseEmailPoolByEmail(ctx context.Context, email string) error
	DeleteEmailPoolEntry(ctx context.Context, id uint64) error
	IsEmailPoolUsed(ctx context.Context, kind, email string) (bool, error)
}
