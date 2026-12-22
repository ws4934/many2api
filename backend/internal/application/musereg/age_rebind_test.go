package musereg

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestExistingAccountAgeVerificationExposesReasonAndAllowsRebind(t *testing.T) {
	ctx := t.Context()
	var age atomic.Bool
	s, _ := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		if !age.Load() {
			return false
		}
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"flow":"login"}`)
		case "/api/auth/native/confirm-otp":
			w.Header().Add("Set-Cookie", "hatch_sess=age-fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			_, _ = io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"token","frl_account_id":"id"}}`)
		case "/access":
			http.Redirect(w, r, "/access/verification", http.StatusFound)
		case "/access/verification":
			_, _ = io.WriteString(w, `<html><body>verification required</body></html>`)
		default:
			return false
		}
		return true
	}, true)
	first, _ := awaitRegistration(t, s, StartInput{})
	if first.Result == nil || first.Result.AccountID == 0 {
		t.Fatalf("missing account: %#v", first)
	}
	accountID := first.Result.AccountID
	age.Store(true)
	login, err := s.StartLogin(ctx, 1, LoginInput{AccountID: accountID, EmailProvider: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	done, err := s.SubmitOTP(ctx, login.SessionID, 1, "654321")
	if err != nil || done.State != "done" || done.RegistrationResult != "age" || done.VerificationKind != "age" || done.AccountID != accountID {
		t.Fatalf("wrong age result: %#v err=%v", done, err)
	}
	if done.Result != nil {
		t.Fatal("pending age result must not invent a saved result")
	}
	rebind, err := s.StartRebind(ctx, 1, RebindInput{AccountID: accountID, EmailProvider: "manual", NewEmail: "new@example.org"})
	if err != nil || rebind.Kind != "rebind" {
		t.Fatalf("rebind after age verification failed: %#v err=%v", rebind, err)
	}
}

func TestDomainLoginAgeCheckpointPersistsExistingAccountForRebind(t *testing.T) {
	ctx := t.Context()
	const email = "other@example.com"
	s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"flow":"login"}`)
		case "/api/auth/native/confirm-otp":
			w.Header().Add("Set-Cookie", "hatch_sess=age-fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			_, _ = io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"token","frl_account_id":"id"}}`)
		case "/access":
			http.Redirect(w, r, "/access/verification", http.StatusFound)
		case "/access/verification":
			_, _ = io.WriteString(w, `<html><body>age verification required</body></html>`)
		default:
			return false
		}
		return true
	})
	if err := s.pool.MarkEmailPoolUsed(ctx, "domain", "omnimail", email, "example.org", "rebind:old"); err != nil {
		t.Fatal(err)
	}
	if err := s.pool.SettleReservation(ctx, "rebind:old", "review", 0, "accountscenter_incomplete"); err != nil {
		t.Fatal(err)
	}
	login, err := s.StartLogin(ctx, 1, LoginInput{Email: email, EmailProvider: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	done, err := s.SubmitOTP(ctx, login.SessionID, 1, "123456")
	if err != nil || done.State != "done" || done.RegistrationResult != "age" || done.VerificationKind != "age" || done.AccountID == 0 || done.Result != nil || done.Upstream == nil || done.Upstream.Verification.Kind != "age" {
		t.Fatalf("wrong pending login: %#v err=%v", done, err)
	}
	rec, err := s.Record(ctx, 1, done.SessionID)
	if err != nil || rec.Status != "age" || rec.Result != "age" || rec.AccountID != done.AccountID || !rec.LoginOnly || rec.VerificationKind != "age" {
		t.Fatalf("record not linked: %#v err=%v", rec, err)
	}
	cred, state, err := s.accounts.GetCredentialState(ctx, done.AccountID)
	if err != nil || cred.MuseAccess != "age" || cred.Enabled || state["frl_access_token"] == "" || state["meta_cookies"] == "" {
		t.Fatalf("pending account not persisted safely: %#v state=%v err=%v", cred, state, err)
	}
	rebind, err := s.StartRebind(ctx, 1, RebindInput{AccountID: done.AccountID, EmailProvider: "manual", NewEmail: "new@example.org"})
	if err != nil || rebind.Kind != "rebind" {
		t.Fatalf("rebind after age login failed: %#v err=%v", rebind, err)
	}
}
