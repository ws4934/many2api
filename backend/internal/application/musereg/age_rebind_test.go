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
			_, _ = io.WriteString(w, `{"resolvedDestination":"age_verification","status":{"isAgeGated":true,"hasHatchAccess":false}}`)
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
