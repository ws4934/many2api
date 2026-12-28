package account

import (
	"errors"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

func TestRecoverMuseLogin(t *testing.T) {
	s, c, a := newMuseSessionService(t)
	ctx := t.Context()
	if err := s.RecoverMuseLogin(ctx, c.ID); !errors.Is(err, repository.ErrConflict) || a.refreshCount.Load() != 0 {
		t.Fatal("active account was signed in again", err)
	}
	rejected := &provider.CredentialRefreshError{Status: 401, Code: "refresh_token_invalidated", Permanent: true}
	a.refreshErr = rejected
	if _, err := s.RenewRejectedCredential(ctx, c); !errors.Is(err, account.ErrReauthRequired) {
		t.Fatal(err)
	}
	ids, err := s.RejectedMuseAccounts(ctx)
	if err != nil || len(ids) != 1 || ids[0] != c.ID {
		t.Fatal("rejected account not listed", ids, err)
	}
	if err := s.RecoverMuseLogin(ctx, c.ID); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	stored, err := s.accounts.Get(ctx, c.ID)
	if err != nil || stored.AuthStatus != account.AuthStatusReauthRequired || stored.EncryptedRefreshToken != "original" {
		t.Fatal("failed recovery changed the account", err)
	}
	a.refreshErr = nil
	if err := s.RecoverMuseLogin(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	stored, err = s.accounts.Get(ctx, c.ID)
	if err != nil || stored.AuthStatus != account.AuthStatusActive || stored.ReauthMarkedAt != nil || stored.RefreshPermanent || stored.EncryptedRefreshToken == "original" || !stored.ExpiresAt.After(time.Now()) {
		t.Fatalf("not restored: %+v %v", stored, err)
	}
	if ids, _ = s.RejectedMuseAccounts(ctx); len(ids) != 0 {
		t.Fatal("restored account still listed")
	}
}
