package account

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

type quotaHTTPError int

func (e quotaHTTPError) HTTPStatusCode() int { return int(e) }
func (e quotaHTTPError) Error() string       { return http.StatusText(int(e)) }

type reauthQuotaError struct{}

func (reauthQuotaError) Error() string { return "Muse 账号需要完成网页安全验证" }
func (reauthQuotaError) PublicErrorMessage() string {
	return "Muse 账号需要完成网页安全验证"
}
func (reauthQuotaError) ReauthRequired() bool { return true }

type rejectedQuotaAdapter struct {
	snapshotQuotaAdapter
	refresh  credentialRefreshAdapter
	provider account.Provider
	reauth   bool
	status   int
	reads    int
	onRead   func()
}

func (a *rejectedQuotaAdapter) Provider() account.Provider {
	if a.provider != "" {
		return a.provider
	}
	return account.ProviderChatGPT
}

func (a *rejectedQuotaAdapter) Definition() provider.Definition {
	d := a.snapshotQuotaAdapter.Definition()
	if a.provider != "" {
		d.Provider = a.provider
		d.ModelNamespace = a.provider.ModelNamespace()
	}
	d.Credential.Refresh = true
	return d
}
func (a *rejectedQuotaAdapter) RefreshCredential(ctx context.Context, c account.Credential) (provider.RefreshedCredential, error) {
	return a.refresh.RefreshCredential(ctx, c)
}
func (a *rejectedQuotaAdapter) SyncQuota(ctx context.Context, c account.Credential) (provider.QuotaSnapshot, error) {
	a.reads++
	if a.onRead != nil {
		a.onRead()
	}
	if a.reauth {
		return provider.QuotaSnapshot{}, reauthQuotaError{}
	}
	if c.EncryptedAccessToken == "old" {
		return provider.QuotaSnapshot{}, quotaHTTPError(a.status)
	}
	return a.snapshotQuotaAdapter.SyncQuota(ctx, c)
}

func TestChatGPTQuotaRejectsOnlyConfirmedCredentialPair(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		status                 int
		permanent, rotated     bool
		refreshErr             error
		wantRefresh, wantReads int
		wantReauth             bool
	}{
		{name: "access and refresh already rejected", status: 401, permanent: true, wantReads: 1, wantReauth: true},
		{name: "403 is not an access rejection", status: 403, permanent: true, wantReads: 1},
		{name: "new import wins", status: 401, permanent: true, rotated: true, wantReads: 1},
		{name: "renew and retry once", status: 401, wantRefresh: 1, wantReads: 2},
		{name: "temporary renewal failure", status: 401, refreshErr: context.DeadlineExceeded, wantRefresh: 1, wantReads: 1},
		{name: "permanent renewal failure", status: 401, refreshErr: &provider.CredentialRefreshError{Code: "refresh_token_invalidated", Status: 401, Permanent: true}, wantRefresh: 1, wantReads: 1, wantReauth: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			base, _, _ := newCredentialRefreshTestService(t, time.Now())
			c, _, err := base.accounts.UpsertByIdentity(ctx, account.Credential{Provider: account.ProviderChatGPT, AuthType: account.AuthTypeOAuth, Enabled: true, AuthStatus: account.AuthStatusActive, Name: "quota", SourceKey: "quota", EncryptedAccessToken: "old", EncryptedRefreshToken: "old-refresh", ExpiresAt: time.Now().Add(10 * time.Hour)})
			if err != nil {
				t.Fatal(err)
			}
			if tc.permanent {
				if err := base.accounts.UpdateCredentialRefreshFailure(ctx, c.ID, repository.CredentialRefreshFailure{Code: "refresh_token_invalidated", Status: 401, Permanent: true, Count: 1, RetryAt: c.ExpiresAt}); err != nil {
					t.Fatal(err)
				}
			}
			a := &rejectedQuotaAdapter{status: tc.status}
			a.refresh.refreshErr = tc.refreshErr
			if tc.rotated {
				a.onRead = func() {
					// A replacement can keep the refresh token while replacing access.
					if _, err := base.accounts.UpdateTokens(ctx, c.ID, "new", "", "", c.ExpiresAt, 0); err != nil {
						t.Fatal(err)
					}
				}
			}
			s := NewService(base.accounts, nil, nil, nil, provider.NewRegistry(a), nil, nil)
			windows, syncErr := s.RefreshQuota(ctx, c.ID)
			stored, err := s.accounts.Get(ctx, c.ID)
			if err != nil || (stored.AuthStatus == account.AuthStatusReauthRequired) != tc.wantReauth || errors.Is(syncErr, account.ErrReauthRequired) != tc.wantReauth || int(a.refresh.refreshCount.Load()) != tc.wantRefresh || a.reads != tc.wantReads {
				t.Fatalf("auth=%s reads=%d renewals=%d sync=%v err=%v", stored.AuthStatus, a.reads, a.refresh.refreshCount.Load(), syncErr, err)
			}
			if tc.wantReauth {
				if !stored.RefreshPermanent || stored.LastRefreshErrorStatus != 401 || stored.RefreshFailureCount != 1 {
					t.Fatal("failed renewal diagnosis changed")
				}
				if _, err := s.RefreshQuota(ctx, c.ID); !errors.Is(err, account.ErrReauthRequired) || a.reads != 1 {
					t.Fatal("second quota call reached upstream", err)
				}
			}
			if tc.rotated && (stored.EncryptedAccessToken != "new" || stored.RefreshPermanent) {
				t.Fatal("overwrote replacement credential")
			}
			if tc.wantReads == 2 && (syncErr != nil || len(windows) != 2) {
				t.Fatal("renewed read not stored", syncErr)
			}
		})
	}
}

func TestMuseCheckpointQuotaMarksAccountReauthRequired(t *testing.T) {
	ctx := t.Context()
	base, _, _ := newCredentialRefreshTestService(t, time.Now())
	c, _, err := base.accounts.UpsertByIdentity(ctx, account.Credential{Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Enabled: true, AuthStatus: account.AuthStatusActive, Name: "muse-quota", SourceKey: "muse-quota", EncryptedAccessToken: "cookie", EncryptedRefreshToken: "cookie"})
	if err != nil {
		t.Fatal(err)
	}
	a := &rejectedQuotaAdapter{provider: account.ProviderMuse, reauth: true}
	s := NewService(base.accounts, nil, nil, nil, provider.NewRegistry(a), nil, nil)
	if _, err := s.RefreshQuota(ctx, c.ID); err == nil {
		t.Fatal("checkpoint quota error was ignored")
	}
	stored, err := s.accounts.Get(ctx, c.ID)
	if err != nil || stored.AuthStatus != account.AuthStatusReauthRequired || stored.LastError != "Muse 账号需要完成网页安全验证" {
		t.Fatalf("account not marked reauth: %#v err=%v", stored, err)
	}
	if _, err := s.RefreshQuota(ctx, c.ID); !errors.Is(err, account.ErrReauthRequired) || a.reads != 1 {
		t.Fatalf("checkpoint account retried upstream: reads=%d err=%v", a.reads, err)
	}
}

func TestQuotaTransportFailureSpreadsRetriesAndStopsOnReauth(t *testing.T) {
	ctx := t.Context()
	repo, c := quotaDiscardConsoleAccount(t)
	s := NewService(repo, nil, nil, nil, nil, nil, nil)
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	q := &s.quotaRefresh
	q.syncMode = func(context.Context, uint64, string) error {
		return &url.Error{Op: "Get", URL: "https://example.com/usage", Err: io.EOF}
	}
	q.enqueue(c.ID, "console")
	req := takeQuotaRefreshRequest(t, q)
	q.refresh(ctx, req)
	until := q.states[req.key].nextAttemptAt
	if delay := until.Sub(now); delay < 15*time.Second || delay > 30*time.Second {
		t.Fatalf("unexpected retry delay %v", delay)
	}
	q.enqueue(c.ID, "console")
	if len(q.requests) != 0 {
		t.Fatal("a new request bypassed backoff")
	}
	now = until.Add(time.Second)
	q.requeue()
	q.syncMode = func(context.Context, uint64, string) error { return account.ErrReauthRequired }
	q.refresh(ctx, takeQuotaRefreshRequest(t, q))
	assertQuotaRefreshDiscarded(t, q)
}
