package account

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

type museSessionAdapter struct {
	credentialRefreshAdapter
	reads         int
	alwaysLogin   bool
	duringRefresh func()
}

func (*museSessionAdapter) Provider() account.Provider { return account.ProviderMuse }
func (*museSessionAdapter) Definition() provider.Definition {
	return provider.Definition{Provider: account.ProviderMuse, Quota: provider.QuotaRemoteWindow, Credential: provider.CredentialSurface{AuthType: account.AuthTypeOAuth, Refresh: true}}
}
func (a *museSessionAdapter) RefreshCredential(ctx context.Context, c account.Credential) (provider.RefreshedCredential, error) {
	if a.duringRefresh != nil {
		a.duringRefresh()
	}
	return a.credentialRefreshAdapter.RefreshCredential(ctx, c)
}
func (*museSessionAdapter) QuotaModeSyncReadsSnapshot() {}
func (*museSessionAdapter) SyncQuotaMode(context.Context, account.Credential, string) (account.QuotaWindow, error) {
	panic("Muse reads a snapshot")
}
func (a *museSessionAdapter) SyncQuota(_ context.Context, c account.Credential) (provider.QuotaSnapshot, error) {
	a.reads++
	if a.alwaysLogin || c.EncryptedAccessToken == "original" {
		return provider.QuotaSnapshot{}, provider.ErrUnauthorized
	}
	return provider.QuotaSnapshot{SyncedAt: time.Now().UTC(), Windows: []account.QuotaWindow{{Mode: "weekly", Total: 100, Remaining: 75}}}, nil
}

func newMuseSessionService(t *testing.T) (*Service, account.Credential, *museSessionAdapter) {
	t.Helper()
	base, _, _ := newCredentialRefreshTestService(t, time.Now().UTC())
	value, _, err := base.accounts.UpsertByIdentity(t.Context(), account.Credential{
		Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Name: "muse-test", SourceKey: "muse-test",
		EncryptedAccessToken: "original", EncryptedRefreshToken: "original", ExpiresAt: time.Now().UTC().Add(47 * time.Hour),
		Enabled: true, AuthStatus: account.AuthStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	adapter := &museSessionAdapter{}
	service := NewService(base.accounts, nil, nil, nil, provider.NewRegistry(adapter), nil, nil)
	return service, value, adapter
}

func TestMuseQuotaLoginVerifiesAndRetiresRejectedJarImmediately(t *testing.T) {
	s, c, a := newMuseSessionService(t)
	ctx := t.Context()
	a.refreshErr = &provider.CredentialRefreshError{Status: 401, Code: "refresh_token_invalidated", Permanent: true}
	if _, err := s.RefreshQuota(ctx, c.ID); !errors.Is(err, a.refreshErr) {
		t.Fatal(err)
	}
	stored, err := s.accounts.Get(ctx, c.ID)
	if err != nil || stored.AuthStatus != account.AuthStatusReauthRequired || stored.ReauthMarkedAt == nil || !stored.RefreshPermanent || stored.LastRefreshErrorStatus != 401 || stored.LastRefreshErrorCode != "refresh_token_invalidated" || stored.RefreshFailureCount != 1 || !stored.ExpiresAt.After(time.Now()) {
		t.Fatal("401 was not persisted together with immediate reauth", err)
	}
	if _, err := s.RefreshQuota(ctx, c.ID); !errors.Is(err, account.ErrReauthRequired) {
		t.Fatal(err)
	}
	if _, err := s.RefreshToken(ctx, c.ID); !errors.Is(err, account.ErrReauthRequired) {
		t.Fatal(err)
	}
	ids, err := s.accounts.ListStaleQuotaAccountIDs(ctx, []account.Provider{account.ProviderMuse}, time.Now(), 10)
	if err != nil || len(ids) != 0 || a.reads != 1 || a.refreshCount.Load() != 1 {
		t.Fatal("invalid account scheduled again", ids, err)
	}
}

func TestMuseLoginPageAloneCannotInvalidateAccount(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failed     error
		stillLogin bool
		reads      int
	}{
		{"restored", nil, false, 2},
		{"still login", nil, true, 2},
		{"forbidden", &provider.CredentialRefreshError{Status: 403, Code: "muse_session_forbidden"}, false, 1},
		{"vm unavailable", &provider.CredentialRefreshError{Status: 200, Code: "muse_session_unassigned"}, false, 1},
		{"upstream error", &provider.CredentialRefreshError{Status: 503, Code: "muse_session_failed"}, false, 1},
		{"timeout", context.DeadlineExceeded, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, a := newMuseSessionService(t)
			a.refreshErr, a.alwaysLogin = tc.failed, tc.stillLogin
			result, err := s.refreshQuotaMode(t.Context(), c.ID, "weekly")
			if (err != nil) != (tc.failed != nil || tc.stillLogin) || (err == nil && (len(result.Windows) != 1 || result.Windows[0].Remaining != 75)) || a.reads != tc.reads || a.refreshCount.Load() != 1 {
				t.Fatalf("reads=%d refreshes=%d err=%v", a.reads, a.refreshCount.Load(), err)
			}
			stored, err := s.accounts.Get(t.Context(), c.ID)
			if err != nil || stored.AuthStatus != account.AuthStatusActive || stored.RefreshPermanent {
				t.Fatal("login page retired a valid account", err)
			}
		})
	}
}

func TestMuseRejectedOldJarDoesNotRetireReimport(t *testing.T) {
	s, c, a := newMuseSessionService(t)
	ctx := t.Context()
	a.refreshErr = &provider.CredentialRefreshError{Status: 401, Code: "refresh_token_invalidated", Permanent: true}
	a.duringRefresh = func() {
		if _, err := s.accounts.UpdateTokens(ctx, c.ID, "new", "new", "", c.ExpiresAt, 0); err != nil {
			t.Errorf("reimport: %v", err)
		}
	}
	current, err := s.RenewRejectedCredential(ctx, c)
	if err != nil || current.EncryptedRefreshToken != "new" || current.AuthStatus != account.AuthStatusActive || current.RefreshFailureCount != 0 || current.LastRefreshErrorCode != "" {
		t.Fatal("old response affected replacement", err)
	}
}

func TestMuseStartupRetiresHistoricalRejectionWithoutRenewing(t *testing.T) {
	s, c, a := newMuseSessionService(t)
	ctx := t.Context()
	if err := s.accounts.UpdateCredentialRefreshFailure(ctx, c.ID, repository.CredentialRefreshFailure{Count: 1, Status: 401, Code: "refresh_token_invalidated", Permanent: true, RetryAt: c.ExpiresAt}); err != nil {
		t.Fatal(err)
	}
	report, err := s.RecoverCriticalCredentials(ctx, 2*time.Minute, 10)
	if err != nil || report.CriticalFound != 1 || a.refreshCount.Load() != 0 {
		t.Fatal(report, err)
	}
	stored, err := s.accounts.Get(ctx, c.ID)
	if err != nil || stored.AuthStatus != account.AuthStatusReauthRequired || stored.RefreshFailureCount != 1 {
		t.Fatal("historical 401 still active", err)
	}
}

func TestMuseLateRenewalDoesNotChangeNewCredentials(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
	}{
		{"success", nil},
		{"temporary", &provider.CredentialRefreshError{Code: "muse_session_failed", Status: 503}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, a := newMuseSessionService(t)
			ctx := t.Context()
			a.refreshErr = tc.failure
			a.duringRefresh = func() {
				if _, err := s.accounts.UpdateTokens(ctx, c.ID, "replacement", "", "", c.ExpiresAt, 0); err != nil {
					t.Error(err)
				}
			}
			_, _ = s.EnsureCredential(ctx, c, true)
			got, err := s.accounts.Get(ctx, c.ID)
			if err != nil || got.EncryptedAccessToken != "replacement" || got.RefreshFailureCount != 0 || got.AuthStatus != account.AuthStatusActive {
				t.Fatalf("late renewal affected replacement: changed=%t failures=%d status=%s err=%v", got.EncryptedAccessToken != "replacement", got.RefreshFailureCount, got.AuthStatus, err)
			}
		})
	}
}
