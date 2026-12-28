package musereg

import (
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

// Accounts imported from Cookies may have their address only as the label, or
// not at all. Signing in must work and must save the verified address.
func TestLoginWithoutSavedEmail(t *testing.T) {
	const address = "owner@example.org"
	for _, tc := range []struct {
		name, label, vm, typed, wantCode string
		async                            bool
	}{
		{name: "label", label: address, vm: "vm-test"},
		{name: "label async", label: address, vm: "vm-test", async: true},
		{name: "typed", label: "muse-b01d86f3", vm: "vm-test", typed: address},
		{name: "typed over label", label: "stale@example.org", vm: "vm-test", typed: address},
		{name: "other account", label: "muse-b01d86f3", vm: "another-vm", typed: address, wantCode: "identity_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, _ := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					w.WriteHeader(http.StatusCreated)
					_, _ = io.WriteString(w, `{"flow":"login"}`)
				case "/api/auth/native/confirm-otp":
					w.Header().Add("Set-Cookie", "hatch_sess=fresh; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					_, _ = io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"token","frl_account_id":"id"}}`)
				default:
					return false
				}
				return true
			}, false)
			const jar = `[{"name":"hatch_sess","value":"old","domain":".muse.ai","path":"/"}]`
			saved, _, err := s.accounts.SaveCredentialSeed(ctx, provider.CredentialSeed{
				Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Name: tc.label, UserID: tc.vm,
				SourceKey: "import", AccessToken: jar, RefreshToken: jar, State: map[string]string{"browser": "macos-intel"},
			})
			if err != nil {
				t.Fatal(err)
			}
			v, err := s.StartLogin(ctx, 1, LoginInput{AccountID: saved.ID, Email: tc.typed, EmailProvider: "manual", AsyncStart: tc.async})
			if err != nil || v.Email != address {
				t.Fatal("login did not start", v.Email, err)
			}
			if tc.async {
				waitStart(t, s, v.SessionID, func(v SessionView) bool { return terminal(v.State) || v.State == "awaiting_otp" })
			}
			v, err = s.SubmitOTP(ctx, v.SessionID, 1, "123456")
			if err != nil {
				t.Fatal(err)
			}
			after, state, err := s.accounts.GetCredentialState(ctx, saved.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantCode != "" {
				if v.ErrorCode != tc.wantCode || after.Email != "" || snapshotCredential(after) != snapshotCredential(saved) {
					t.Fatal("different account was saved", v.State, v.ErrorCode, after.Email)
				}
				return
			}
			if v.State != "done" || after.Email != address || state["bound_email"] != address || after.UserID != tc.vm {
				t.Fatal("verified address was not saved", v.State, v.ErrorCode, after.Email)
			}
			// Once saved, the address can only change through a rebind.
			var input InputError
			if _, err = s.StartLogin(ctx, 1, LoginInput{AccountID: saved.ID, Email: "else@example.org", EmailProvider: "manual"}); !errors.As(err, &input) {
				t.Fatal("saved address was overridden", err)
			}
		})
	}
}

func TestLoginAsksForMissingEmail(t *testing.T) {
	s, _ := accountFlowFixture(t, "main_app", nil, true)
	saved, _, err := s.accounts.SaveCredentialSeed(t.Context(), provider.CredentialSeed{
		Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, UserID: "b01d86f3-vm", SourceKey: "import",
		AccessToken: "[]", RefreshToken: "[]", State: map[string]string{"browser": "macos-intel"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var failure *StartFailure
	if _, err = s.StartLogin(t.Context(), 1, LoginInput{AccountID: saved.ID, EmailProvider: "manual"}); !errors.As(err, &failure) || failure.Details().ErrorCode != "login_no_email" {
		t.Fatal("missing address not reported", err)
	}
	var input InputError
	if _, err = s.StartLogin(t.Context(), 1, LoginInput{AccountID: saved.ID, Email: "not-email", EmailProvider: "manual"}); !errors.As(err, &input) {
		t.Fatal("invalid address accepted", err)
	}
}
