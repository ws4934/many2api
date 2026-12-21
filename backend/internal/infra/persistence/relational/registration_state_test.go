package relational

import (
	"errors"
	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"testing"
)

func TestEmailPoolCannotOverwriteClaim(t *testing.T) {
	ctx := t.Context()
	pool := NewEmailPoolRepository(openTestDatabase(t))
	if err := pool.MarkEmailPoolUsed(ctx, emailpool.KindICloud, "test", "a@example.com", "", "first"); err != nil {
		t.Fatal(err)
	}
	if err := pool.MarkEmailPoolUsed(ctx, emailpool.KindICloud, "test", "A@example.com", "", "second"); !errors.Is(err, repository.ErrConflict) {
		t.Fatal("claim not rejected", err)
	}
	items, err := pool.ListEmailPool(ctx, emailpool.KindICloud)
	if err != nil || len(items) != 1 || items[0].UsedFor != "first" {
		t.Fatal("conflicting claim changed existing row", err)
	}
	if err := pool.ReleaseEmailPool(ctx, emailpool.KindICloud, "a@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := pool.MarkEmailPoolUsed(ctx, emailpool.KindICloud, "test", "a@example.com", "", "third"); err != nil {
		t.Fatal(err)
	}
}

func TestStaleAccountStateRollsBackEmail(t *testing.T) {
	ctx := t.Context()
	repo := NewAccountRepository(openTestDatabase(t))
	prev, _, err := repo.UpsertByIdentity(ctx, account.Credential{
		Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Email: "a@example.com", Name: "test", SourceKey: "test",
		EncryptedAccessToken: testEncryptedToken, Enabled: true, AuthStatus: account.AuthStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateEmailAndCredentialState(ctx, prev, prev.Email, "new-state"); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateEmailAndCredentialState(ctx, prev, "b@example.com", "stale"); !errors.Is(err, repository.ErrConflict) {
		t.Fatal("stale write not rejected", err)
	}
	after, err := repo.Get(ctx, prev.ID)
	if err != nil || after.Email != prev.Email || after.EncryptedState != "new-state" {
		t.Fatal("concurrent state overwritten", err)
	}
}
