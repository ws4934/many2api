package musereg

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitStart(t *testing.T, s *Service, id string, ready func(SessionView) bool) SessionView {
	t.Helper()
	var v SessionView
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		var err error
		v, err = s.Get(t.Context(), id, 1)
		if err != nil {
			t.Fatal(err)
		}
		if ready(v) {
			return v
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("unexpected state", v.State, v.ErrorCode, v.Startup)
	return v
}

func TestAsyncStartOverlapsAndGatesDelivery(t *testing.T) {
	home, mail, sending := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unlockHome, unlockMail, unlockSend := make(chan struct{}), make(chan struct{}), make(chan struct{})
	wait := func(c chan struct{}) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(2 * time.Second):
			t.Fatal("did not start concurrently")
		}
	}
	var count atomic.Int32
	s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/":
			close(home)
			select {
			case <-unlockHome:
			case <-r.Context().Done():
			}
		case "/api/auth/native/send-otp":
			count.Add(1)
			close(sending)
			select {
			case <-unlockSend:
			case <-r.Context().Done():
			}
			io.WriteString(w, `{"flow":"login"}`)
			return true
		}
		return false
	})
	inbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/token":
			io.WriteString(w, `{"accessToken":"fixture"}`)
		case "/api/messages":
			select {
			case <-mail:
			default:
				close(mail)
			}
			select {
			case <-unlockMail:
			case <-r.Context().Done():
			}
			io.WriteString(w, `{"messages":[]}`)
		default:
			t.Error("unexpected request")
		}
	}))
	defer inbox.Close()
	s.cfg.OmniMailBaseURL, s.cfg.OmniMailEmail, s.cfg.OmniMailPassword, s.cfg.OmniMailDomain = inbox.URL, "admin@example.org", "fixture", "example.org"
	request, cancel := context.WithTimeout(t.Context(), time.Second)
	start, err := s.StartLogin(request, 1, LoginInput{Email: "login@example.org", EmailProvider: "auto", AsyncStart: true})
	cancel()
	if err != nil || start.State != "starting" || start.SessionID == "" || start.Startup == nil {
		t.Fatal(start.State, err)
	}
	defer func() { _, _ = s.Cancel(t.Context(), start.SessionID, 1) }()
	wait(home)
	wait(mail)
	if _, err := s.Get(t.Context(), start.SessionID, 2); !errors.Is(err, ErrSessionForbidden) {
		t.Fatal("not owner scoped")
	}
	if _, err := s.Start(t.Context(), 1, StartInput{AsyncStart: true}); err == nil {
		t.Fatal("capacity lost")
	}
	close(unlockHome)
	timing := waitStart(t, s, start.SessionID, func(v SessionView) bool { return v.Startup.AuthReadyAt != 0 }).Startup
	if timing.HomeAt == 0 || timing.InboxReadyAt != 0 || count.Load() != 0 {
		t.Fatal("sent too early", timing)
	}
	close(unlockMail)
	wait(sending)
	if _, err := s.Cancel(t.Context(), start.SessionID, 1); !errors.Is(err, ErrSessionDone) {
		t.Fatal("cancel during dispatch", err)
	}
	close(unlockSend)
	v := waitStart(t, s, start.SessionID, func(v SessionView) bool { return v.State == "auto_waiting" })
	tm := v.Startup
	if tm.SendingAt < tm.InboxReadyAt || tm.SendingAt < tm.AuthReadyAt || tm.FinishedAt < tm.SendingAt || count.Load() != 1 || start.Startup.AuthReadyAt != 0 {
		t.Fatal("bad start timing", tm)
	}
}

func TestCancelAsyncBeforeOTP(t *testing.T) {
	var once sync.Once
	hit := make(chan struct{})
	stopped := make(chan struct{})
	release := make(chan struct{})
	s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/":
			once.Do(func() { close(hit) })
			select {
			case <-r.Context().Done():
			case <-release:
			}
			close(stopped)
		case "/api/auth/native/send-otp":
			t.Error("cancelled task sent OTP")
		}
		return false
	})
	defer close(release)
	ctx := t.Context()
	v, err := s.Start(ctx, 1, StartInput{AsyncStart: true})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-hit:
	case <-time.After(time.Second * 2):
		t.Fatal("missing home")
	}
	v, err = s.Cancel(ctx, v.SessionID, 1)
	if err != nil || v.State != "cancelled" {
		t.Fatal(v.State, err)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second * 2):
		t.Fatal("cancel did not reach HTTP")
	}
	available, err := s.AvailableAddresses(ctx, 0, "", 1, 20)
	if err != nil || available.Total != 1 {
		t.Fatal("did not restore reservation", err)
	}
}

func TestAsyncRegistrationAndAccountLogin(t *testing.T) {
	var existing atomic.Bool
	s, _ := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		if existing.Load() {
			switch r.URL.Path {
			case "/api/auth/native/send-otp":
				io.WriteString(w, `{"flow":"login"}`)
				return true
			case "/api/auth/native/confirm-otp":
				w.Header().Add("Set-Cookie", "hatch_sess=fresh; Domain=.muse.ai; Path=/; HttpOnly; Secure")
				io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
				return true
			}
		}
		return false
	}, false)
	ctx := t.Context()
	v, err := s.Start(ctx, 1, StartInput{AsyncStart: true})
	if err != nil || v.State != "starting" {
		t.Fatal(err, v.State)
	}
	v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return terminal(v.State) })
	if v.State != "done" || v.AccountID == 0 || v.Startup.FinishedAt == 0 {
		t.Fatal(v.State, v.ErrorCode)
	}
	c, _, err := s.accounts.GetCredentialState(ctx, v.AccountID)
	if err != nil || c.Name != c.Email || c.Name != "selected@gmail.com" {
		t.Fatal("not named by email", err)
	}
	existing.Store(true)
	v, err = s.StartLogin(ctx, 1, LoginInput{AccountID: c.ID, AsyncStart: true, EmailProvider: "manual"})
	if err != nil || v.State != "starting" {
		t.Fatal(v.State, err)
	}
	waitStart(t, s, v.SessionID, func(v SessionView) bool { return v.State == "awaiting_otp" })
	v, err = s.SubmitOTP(ctx, v.SessionID, 1, "123456")
	if err != nil || v.State != "done" || v.AccountID != c.ID {
		t.Fatal(v.State, v.ErrorCode, err)
	}
}

func TestAsyncStartFailureStopsBeforeOTP(t *testing.T) {
	s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/" {
			w.WriteHeader(503)
			return true
		}
		t.Error("unexpected continuation")
		return false
	})
	v, err := s.Start(t.Context(), 1, StartInput{AsyncStart: true})
	if err != nil {
		t.Fatal(err)
	}
	v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return terminal(v.State) })
	if v.ErrorCode != "muse_home_failed" || v.Upstream.HTTPStatus() != 503 || v.Startup.FinishedAt == 0 {
		t.Fatal(v.State, v.ErrorCode)
	}
	available, err := s.AvailableAddresses(t.Context(), 0, "", 1, 20)
	if err != nil || available.Total != 1 {
		t.Fatal("preflight held address", err)
	}
}

func TestAsyncExistingStillRequiresLoginChoice(t *testing.T) {
	ctx := t.Context()
	var confirms atomic.Int32
	s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			io.WriteString(w, `{"flow":"login","has_muse_account":true}`)
		case "/api/auth/native/confirm-otp":
			confirms.Add(1)
			w.Header().Add("Set-Cookie", "hatch_sess=example; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
		case "/api/auth/native/register-completion":
			t.Error("existing login attempted registration")
		default:
			return false
		}
		return true
	})
	v, err := s.Start(ctx, 1, StartInput{AsyncStart: true, AutoRebind: &RebindInput{EmailProvider: "manual", NewEmail: "other@example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return v.State == "awaiting_login" })
	if confirms.Load() != 0 || v.Startup == nil || !v.Startup.Sent {
		t.Fatal("bypassed consent")
	}
	if _, err = s.ContinueLogin(ctx, v.SessionID, 1); err != nil {
		t.Fatal(err)
	}
	v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return terminal(v.State) })
	if v.State != "done" || v.Result == nil || !v.Result.Existing || changes.Load() != 0 || confirms.Load() != 1 {
		t.Fatal(v.State, v.ErrorCode)
	}
}

// Muse's login flow may be available independently of Muse membership.
// Only the result after OTP confirmation can authorize a login or release.
const loginDispatchWithoutMuse = `{"registration_state":"otp_sent","flow":"login","has_muse_account":false,"password_login_available":false}`

func TestGmailReviewWithLoginDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, confirmation, want string
	}{
		{"selection", multipleSelectionReply, "awaiting_account_selection"},
		{"not registered", `{"registration_state":"completion_required","has_muse_account":false}`, "failed"},
		{"waitlist", `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`, "done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var sends, confirms atomic.Int32
			s, changes := registrationFixtureWithOverride(t, "waitlist", func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					sends.Add(1)
					w.WriteHeader(http.StatusCreated)
					io.WriteString(w, loginDispatchWithoutMuse)
				case "/api/auth/native/confirm-otp":
					confirms.Add(1)
					if tc.name == "waitlist" {
						w.Header().Set("Set-Cookie", "hatch_sess=fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					}
					io.WriteString(w, tc.confirmation)
				case "/", "/api/auth/native/restart", "/bootstrap", "/access":
					return false
				default:
					t.Error("unexpected operation during a review", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
				return true
			})
			entry, err := s.pool.ClaimRegistrationEmail(ctx, "gmail", 0, "prior")
			if err != nil {
				t.Fatal(err)
			}
			if err = s.pool.SettleReservation(ctx, "prior", "review", 0, "waitlist"); err != nil {
				t.Fatal(err)
			}
			v, err := s.Start(ctx, 1, StartInput{AsyncStart: true, ReviewLogin: true, EmailPoolID: entry.ID})
			if err != nil {
				t.Fatal(err)
			}
			v = waitStart(t, s, v.SessionID, func(v SessionView) bool {
				return terminal(v.State) || v.State == "awaiting_account_selection" || v.State == "awaiting_login"
			})
			if v.State != tc.want || v.Startup == nil || !v.Startup.Sent || v.Startup.DispatchPending ||
				sends.Load() != 1 || confirms.Load() != 1 || v.AccountID != 0 || changes.Load() != 0 {
				t.Fatal("incorrect review outcome", v.State, v.ErrorCode, v.Startup, sends.Load(), confirms.Load())
			}
			row, err := s.Record(ctx, 1, v.SessionID)
			if err != nil || !row.LoginOnly {
				t.Fatal("lost login-only record", err)
			}
			var events []string
			for _, e := range row.Timeline {
				switch e.Step {
				case "otp_sent", "otp_pending", "waiting", "code_received", "confirming", "awaiting_login", "created", "saved":
					events = append(events, e.Step)
				}
			}
			if !slices.Equal(events, []string{"otp_sent", "waiting", "code_received", "confirming"}) {
				t.Fatal("incorrect receipt or confirmation sequence", events)
			}
			available, err := s.AvailableAddresses(ctx, entry.ID, "", 1, 20)
			if err != nil || (available.Total == 1) != (tc.name == "not registered") {
				t.Fatal("mailbox availability must follow confirmation, not the send response", available.Total, err)
			}
			switch tc.name {
			case "selection":
				if len(v.MetaAccounts) != 2 || !slices.Contains(v.Actions, "select_account") {
					t.Fatal("missing selection")
				}
				if _, err := s.Cancel(ctx, v.SessionID, 1); err != nil {
					t.Fatal(err)
				}
			case "not registered":
				if v.ErrorCode != "account_not_found" {
					t.Fatal(v.ErrorCode)
				}
			case "waitlist":
				if v.RegistrationResult != "waitlist" || v.Result != nil {
					t.Fatal(v.RegistrationResult)
				}
			}
		})
	}
}

func TestManualDispatchReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, reply, want string
		pending           bool
	}{
		{"login without Muse", loginDispatchWithoutMuse, "awaiting_login", false},
		{"missing hints", `{"flow":null,"password_login_available":false}`, "awaiting_otp", true},
		{"empty object", `{}`, "awaiting_otp", true},
		{"existing", `{"flow":null,"has_muse_account":true}`, "awaiting_login", true},
		{"prefixed", `for (;;);{"registration_state":"otp_sent","flow":null}`, "awaiting_otp", false},
		{"refused", `{"success":false}`, "blocked", false},
		{"negative", `{"flow":"register","otp_sent":false}`, "blocked", false},
		{"error code", `{"flow":"register","error_code":42}`, "failed", false},
		{"blocked", `{"registration_state":"blocked"}`, "blocked", false},
		{"error", `{"error":{"code":"DENIED"}}`, "blocked", false},
		{"malformed", `{"flow":`, "failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var sends, confirms atomic.Int32
			s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					sends.Add(1)
					w.WriteHeader(http.StatusCreated)
					io.WriteString(w, tc.reply)
					return true
				case "/api/auth/native/confirm-otp":
					confirms.Add(1)
				}
				return false
			})
			v, err := s.Start(ctx, 1, StartInput{AsyncStart: true, EmailProvider: "manual", Email: "manual@gmail.com"})
			if err != nil {
				t.Fatal(err)
			}
			v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return v.Startup != nil && v.Startup.FinishedAt != 0 })
			if v.State != tc.want || v.Startup.DispatchPending != tc.pending || v.Startup.Sent != (!terminal(tc.want) && !tc.pending) || sends.Load() != 1 || confirms.Load() != 0 || v.AccountID != 0 {
				t.Fatal(v.State, v.Startup, v.ErrorCode, sends.Load(), confirms.Load())
			}
			if terminal(tc.want) {
				if v.RegistrationResult != tc.want {
					t.Fatal(v.RegistrationResult)
				}
				return
			}
			if tc.pending {
				row, err := s.Record(ctx, 1, v.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, e := range row.Timeline {
					if e.Step == "otp_sent" {
						t.Fatal("incorrect dispatch confirmation")
					}
					if e.Step == "otp_pending" {
						found = true
					}
				}
				if !found {
					t.Fatal("missing pending event")
				}
			}
			if tc.want == "awaiting_login" {
				if _, err := s.SubmitOTP(ctx, v.SessionID, 1, "123456"); !errors.Is(err, ErrSessionDone) || confirms.Load() != 0 {
					t.Fatal("skipped login choice")
				}
				if _, err := s.Cancel(ctx, v.SessionID, 1); err != nil {
					t.Fatal(err)
				}
				return
			}
			done, err := s.SubmitOTP(ctx, v.SessionID, 1, "123456")
			if err != nil || done.State != "done" || done.AccountID == 0 || sends.Load() != 1 || confirms.Load() != 1 {
				t.Fatal(done.State, done.ErrorCode, err, sends.Load(), confirms.Load())
			}
		})
	}
}

func TestManualPendingResendAndRejectInvalidCode(t *testing.T) {
	ctx := t.Context()
	var sends atomic.Int32
	s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			w.WriteHeader(http.StatusCreated)
			if sends.Add(1) == 1 {
				io.WriteString(w, `{"flow":null}`)
			} else {
				io.WriteString(w, `{"registration_state":"otp_sent"}`)
			}
		case "/api/auth/native/confirm-otp":
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"type":"invalidCode"}`)
		case "/api/auth/native/register-completion":
			t.Error("attempted registration with an invalid code")
		default:
			return false
		}
		return true
	})
	v, err := s.Start(ctx, 1, StartInput{AsyncStart: true, EmailProvider: "manual", Email: "test@gmail.com"})
	if err != nil {
		t.Fatal(err)
	}
	waitStart(t, s, v.SessionID, func(v SessionView) bool { return v.State == "awaiting_otp" })
	resent, err := s.ResendOTP(ctx, v.SessionID, 1)
	if err != nil || resent.Startup == nil || resent.Startup.DispatchPending || !resent.Startup.Sent || sends.Load() != 2 {
		t.Fatal("resend", err, resent.Startup)
	}
	done, err := s.SubmitOTP(ctx, v.SessionID, 1, "000000")
	if err != nil || done.State != "failed" || done.AccountID != 0 || done.Result != nil || sends.Load() != 2 {
		t.Fatal("invalid code", err, done.State)
	}
}

func TestManualDispatchApprovedLogin(t *testing.T) {
	for _, tc := range []struct{ name, reply, errorCode string }{
		{"session", `{"redirect_to":"/","auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`, ""},
		{"prefixed", `for (;;);{"redirect_to":"/","auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`, ""},
		{"invalid code", `{"type":"invalidCode"}`, "otp_invalid"},
		{"redirect alone", `{"redirect_to":"/"}`, "muse_confirm_redirect"},
		{"checkpoint", `{"checkpoint":{"type":"verify"}}`, "muse_confirm_challenge"},
		{"missing session", `{"success":true}`, "muse_confirm_incomplete"},
		{"no token", `{"auth_meta_session":{"frl_account_id":"id"}}`, "muse_login_no_frl"},
		{"session conflict", `{"registration_state":"completion_required","auth_meta_session":{"frl_access_token":"fixture"}}`, "muse_confirm_conflict"},
		{"conflicting status", `{"registration_state":"completion_required","has_muse_account":true}`, "muse_confirm_unexpected"},
		{"registration required", `{"registration_state":"completion_required"}`, "account_not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var sends, confirms, boots atomic.Int32
			s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					sends.Add(1)
					w.WriteHeader(http.StatusCreated)
					io.WriteString(w, `{"flow":null,"has_muse_account":true}`)
					return true
				case "/api/auth/native/confirm-otp":
					confirms.Add(1)
					if tc.errorCode == "" {
						w.Header().Add("Set-Cookie", "hatch_sess=fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					}
					io.WriteString(w, tc.reply)
					return true
				case "/bootstrap":
					boots.Add(1)
				case "/", "/api/auth/native/restart", "/access", "/api/session":
				default:
					t.Error("unexpected operation in login-only flow", r.URL.Path)
				}
				return false
			})
			v, err := s.Start(ctx, 1, StartInput{AsyncStart: true, EmailProvider: "manual", Email: "test@gmail.com", InviteCodes: []string{"not-used"}})
			if err != nil {
				t.Fatal(err)
			}
			id := v.SessionID
			v = waitStart(t, s, id, func(v SessionView) bool { return v.State == "awaiting_login" })
			if !v.Startup.DispatchPending || confirms.Load() != 0 {
				t.Fatal("skipped choice")
			}
			v, err = s.ContinueLogin(ctx, id, 1)
			if err != nil || v.State != "awaiting_otp" || confirms.Load() != 0 {
				t.Fatal(v.State, err)
			}
			_, p, err := s.loadSession(ctx, id, 1)
			if err != nil || !p.LoginApproved || p.FollowUp != nil || len(p.InviteCodes) != 0 {
				t.Fatal("lost login decision")
			}
			v, err = s.SubmitOTP(ctx, id, 1, "123456")
			if err != nil || v.ErrorCode != tc.errorCode || sends.Load() != 1 || confirms.Load() != 1 || changes.Load() != 0 {
				t.Fatal(v.State, v.ErrorCode, err)
			}
			row, err := s.Record(ctx, 1, id)
			if err != nil || !row.LoginOnly {
				t.Fatal("not recorded as login", err)
			}
			if tc.errorCode != "" {
				wantState, wantResult := "failed", "failed"
				if tc.errorCode == "muse_confirm_challenge" {
					wantState, wantResult = "blocked", "checkpoint"
				}
				if v.State != wantState || v.RegistrationResult != wantResult || row.Result != wantResult || v.Result != nil || v.AccountID != 0 || boots.Load() != 0 || v.Upstream.HTTPStatus() != 200 {
					t.Fatal("unverified login", v.State)
				}
				return
			}
			if v.State != "done" || v.Result == nil || !v.Result.Existing || v.AccountID == 0 || boots.Load() != 1 {
				t.Fatal("login not saved", v.State)
			}
		})
	}
}
