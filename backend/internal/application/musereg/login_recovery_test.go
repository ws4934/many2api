package musereg

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

func TestLoginRecoveryTriesOnceAndNeverRequestsCode(t *testing.T) {
	ctx := t.Context()
	var codes atomic.Int32
	s, _ := accountFlowFixture(t, "main_app", func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/api/auth/native/send-otp" || r.URL.Path == "/api/auth/native/saved-account-otp" {
			codes.Add(1)
		}
		return false
	}, false)
	saved, _, err := s.accounts.SaveCredentialSeed(ctx, provider.CredentialSeed{
		Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Name: "owner@example.org", UserID: "vm-test", SourceKey: "import",
		AccessToken: "[]", RefreshToken: "[]", State: map[string]string{"browser": "macos-intel"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.accounts.MarkReauthRequired(ctx, saved.ID, account.LastErrorMuseSessionRejected); err != nil {
		t.Fatal(err)
	}
	tried := map[uint64]time.Time{}
	s.recoverNextLogin(ctx, tried)
	first, ok := tried[saved.ID]
	if !ok {
		t.Fatal("refused account was not tried")
	}
	s.recoverNextLogin(ctx, tried)
	if !tried[saved.ID].Equal(first) || codes.Load() != 0 {
		t.Fatal("repeated or requested an email code", codes.Load())
	}
	after, _, err := s.accounts.GetCredentialState(ctx, saved.ID)
	if err != nil || after.AuthStatus != account.AuthStatusReauthRequired {
		t.Fatal("failed recovery reactivated the account", err)
	}
}
