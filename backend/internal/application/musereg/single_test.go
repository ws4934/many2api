package musereg

import (
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestManualSingleRegistrationAndLogin(t *testing.T) {
	for _, name := range []string{"new", "existing", "cancel", "waitlist"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			var confirms atomic.Int32
			destination := "main_app"
			if name == "waitlist" {
				destination = "waitlist"
			}
			s, changes := registrationFixtureWithOverride(t, destination, func(w http.ResponseWriter, r *http.Request) bool {
				if name == "new" {
					return false
				}
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					io.WriteString(w, `{"flow":"login"}`)
				case "/api/auth/native/confirm-otp":
					confirms.Add(1)
					w.Header().Add("Set-Cookie", "hatch_sess=active; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"token","frl_account_id":"id"}}`)
				case "/api/auth/native/register-completion":
					t.Error("unexpected registration")
				default:
					return false
				}
				return true
			})
			for _, bad := range []string{"", "invalid", "a@gmail.com----other"} {
				if _, err := s.Start(ctx, 1, StartInput{EmailProvider: "manual", Email: bad}); err == nil {
					t.Fatal("accepted invalid address")
				}
			}
			v, err := s.Start(ctx, 1, StartInput{EmailProvider: "manual", Email: " Manual+test@Gmail.com "})
			if err != nil || v.Email != "manual+test@gmail.com" || v.EmailProvider != "manual" {
				t.Fatal(v, err)
			}
			if name != "new" {
				if v.State != "awaiting_login" || confirms.Load() != 0 {
					t.Fatal(v)
				}
				if _, err := s.SubmitOTP(ctx, v.SessionID, 1, "123456"); !errors.Is(err, ErrSessionDone) {
					t.Fatal("skipped decision", err)
				}
				if name == "cancel" {
					v, err = s.Cancel(ctx, v.SessionID, 1)
					if err != nil || v.State != "cancelled" || confirms.Load() != 0 {
						t.Fatal(v, err)
					}
					return
				}
				v, err = s.ContinueLogin(ctx, v.SessionID, 1)
			}
			if err != nil || v.State != "awaiting_otp" {
				t.Fatal(v, err)
			}
			v, err = s.SubmitOTP(ctx, v.SessionID, 1, "123456")
			if err != nil || v.State != "done" || changes.Load() != 0 {
				t.Fatal(v, err)
			}
			if name == "waitlist" {
				if v.RegistrationResult != "waitlist" || v.AccountID != 0 || v.Result != nil {
					t.Fatal(v)
				}
				page, err := s.EmailPoolPage(ctx, "gmail", "", "login", 0, 1, 20)
				if err != nil || len(page.Items) != 1 || !page.Items[0].CanLogin || page.Items[0].HasCredential {
					t.Fatal(page, err)
				}
			} else if v.AccountID == 0 || v.Result == nil || v.Result.Existing != (name != "new") {
				t.Fatal(v)
			}
		})
	}
}

func TestBoundLoginRequiresMatchingSelection(t *testing.T) {
	ctx := t.Context()
	var login atomic.Bool
	s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		if !login.Load() {
			return false
		}
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			io.WriteString(w, `{"flow":"login"}`)
		case "/api/auth/native/confirm-otp":
			w.Header().Add("Set-Cookie", "hatch_sess=rotated; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fresh","frl_account_id":"id"}}`)
		default:
			return false
		}
		return true
	})
	v, _ := awaitRegistration(t, s, StartInput{})
	page, err := s.EmailPoolPage(ctx, "gmail", "", "login", 0, 1, 20)
	if err != nil || len(page.Items) != 1 || !page.Items[0].CanLogin || page.Items[0].CanReview {
		t.Fatal(page, err)
	}
	login.Store(true)
	input := StartInput{EmailPoolID: page.Items[0].ID, LoginAccountID: v.AccountID + 1, ReviewLogin: true}
	if _, err := s.Start(ctx, 1, input); err == nil {
		t.Fatal("wrong binding accepted")
	}
	input.LoginAccountID = v.AccountID
	mockGmail(t, 200, true)
	next, _ := awaitRegistration(t, s, input)
	if next.State != "done" || next.AccountID != v.AccountID || next.Result == nil || next.Result.AccountCreated {
		t.Fatal(next)
	}
}

func TestPostLoginRebindKeepsVerifiedRoute(t *testing.T) {
	ctx := t.Context()
	s, _ := registrationFlowFixture(t, "main_app")
	var requests atomic.Int32
	profile := addTestProxy(t, s, "saved", startTestForwardProxy(t, &requests).URL)
	v, _ := awaitRegistration(t, s, StartInput{ProxyProfileID: profile.ID})
	if v.AccountID == 0 {
		t.Fatal(v.ErrorCode)
	}
	before := requests.Load()
	if _, err := s.CheckBinding(ctx, v.AccountID); err != nil || requests.Load() <= before {
		t.Fatal("binding check lost login route", err)
	}
	rebind, err := s.StartRebind(ctx, 1, RebindInput{AccountID: v.AccountID, EmailProvider: "manual", NewEmail: "new@example.org"})
	if err != nil {
		t.Fatal(err)
	}
	_, p, err := s.loadSession(ctx, rebind.SessionID, 1)
	if err != nil || p.Reg.TaskProxy == nil || p.Reg.TaskProxy.GroupName != "saved" || p.Reg.EgressAffinity != "muse_register_"+v.SessionID {
		t.Fatal("wrong follow-up route", err)
	}
}

func TestDeletedLocalAccountGmailCanOnlyBeRechecked(t *testing.T) {
	for _, mode := range []string{"pool", "manual", "waiting"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			var login atomic.Bool
			s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if !login.Load() {
					return false
				}
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					io.WriteString(w, `{"flow":"login"}`)
				case "/api/auth/native/confirm-otp":
					w.Header().Add("Set-Cookie", "hatch_sess=fresh; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
				case "/access":
					if mode != "waiting" {
						return false
					}
					io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false}}`)
				case "/api/auth/native/register-completion":
					t.Error("should only log in")
				default:
					return false
				}
				return true
			})
			_, first := awaitRegistration(t, s, StartInput{})
			if first.AccountID == 0 {
				t.Fatal("no fixture account")
			}
			if err := s.accounts.Delete(ctx, first.AccountID); err != nil {
				t.Fatal(err)
			}
			var id uint64
			for _, filter := range []string{"", "login", "review", "reviewable", "bound", "available"} {
				page, err := s.EmailPoolPage(ctx, "gmail", "selected", filter, id, 1, 20)
				if err != nil {
					t.Fatal(err)
				}
				if filter == "bound" || filter == "available" {
					if page.Total != 0 {
						t.Fatal(filter, page.Total)
					}
					continue
				}
				if page.Total != 1 || len(page.Items) != 1 {
					t.Fatal(filter, page.Total)
				}
				row := page.Items[0]
				if !row.CanLogin || row.State != "review" || row.AccountID != 0 || !row.HasCredential {
					t.Fatal(filter, row.State, row.AccountID)
				}
				id = row.ID
			}
			if _, err := s.Start(ctx, 1, StartInput{EmailPoolID: id}); err == nil {
				t.Fatal("reused for registration")
			}
			if _, err := s.Start(ctx, 1, StartInput{EmailPoolID: id, LoginAccountID: first.AccountID, ReviewLogin: true}); err == nil {
				t.Fatal("accepted stale saved-account selection")
			}
			login.Store(true)
			mockGmail(t, 200, true)
			var done SessionView
			if mode == "manual" {
				v, err := s.Start(ctx, 1, StartInput{EmailProvider: "manual", Email: "selected@gmail.com"})
				if err != nil || v.State != "awaiting_login" {
					t.Fatal(v.State, err)
				}
				if _, err = s.ContinueLogin(ctx, v.SessionID, 1); err != nil {
					t.Fatal(err)
				}
				done, err = s.SubmitOTP(ctx, v.SessionID, 1, "123456")
				if err != nil {
					t.Fatal(err)
				}
			} else {
				done, _ = awaitRegistration(t, s, StartInput{EmailPoolID: id, ReviewLogin: true})
			}
			if done.State != "done" || changes.Load() != 0 {
				t.Fatal(done.State, done.ErrorCode)
			}
			if mode == "waiting" {
				page, err := s.EmailPoolPage(ctx, "gmail", "", "waitlist", id, 1, 20)
				if err != nil || done.AccountID != 0 || done.Result != nil || len(page.Items) != 1 || !page.Items[0].CanLogin {
					t.Fatal(done.RegistrationResult, err)
				}
			} else if done.AccountID == 0 || done.Result == nil || !done.Result.Existing {
				t.Fatal("missing verified account")
			}
		})
	}
}

func TestReviewSettlesFromConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, reply, code string
		free              bool
	}{
		{"registration required", `{"registration_state":"completion_required","auth_meta_session":null}`, "account_not_found", true},
		{"rejected", `{"success":false,"registration_state":"completion_required"}`, "muse_confirm_unexpected", false},
		{"business error", `{"error_code":11,"registration_state":"completion_required"}`, "muse_confirm_unexpected", false},
		{"conflicting status", `{"status":"failed","registration_state":"completion_required"}`, "muse_confirm_unexpected", false},
		{"existing", `{"has_muse_account":true,"registration_state":"completion_required"}`, "muse_confirm_unexpected", false},
		{"partial", `{"registration_state":"completion_required","auth_meta_session":{}}`, "muse_confirm_unexpected", false},
		{"malformed", `{}`, "muse_confirm_unexpected", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/auth/native/confirm-otp":
					io.WriteString(w, tc.reply)
					return true
				case "/api/auth/native/register-completion", "/bootstrap":
					t.Error("login check must not submit a new registration")
				}
				return false
			})
			row, err := s.pool.ClaimRegistrationEmail(ctx, "gmail", 0, "prior")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.pool.SettleReservation(ctx, "prior", "review", 0, "waitlist"); err != nil {
				t.Fatal(err)
			}
			done, record := awaitRegistration(t, s, StartInput{EmailPoolID: row.ID, ReviewLogin: true})
			if done.ErrorCode != tc.code || record.ErrorCode != tc.code || !record.LoginOnly || done.AccountID != 0 || changes.Load() != 0 {
				t.Fatal(done.State, done.ErrorCode, record.ErrorCode)
			}
			stored, err := s.pool.GetPoolEntry(ctx, row.ID)
			if err != nil || stored.Metadata != row.Metadata || stored.ReservedUntil != nil {
				t.Fatal("invalid pool state", err)
			}
			available, err := s.AvailableAddresses(ctx, row.ID, "", 1, 20)
			if err != nil || (available.Total == 1) != tc.free {
				t.Fatal(available.Total, err)
			}
			if tc.free {
				if stored.State(s.now()) != "available" || stored.LastError != "" || stored.UsedFor != "" || stored.UsedAt != nil {
					t.Fatal("stale review")
				}
				if _, err := s.pool.ClaimRegistrationEmail(ctx, "gmail", row.ID, "next"); err != nil {
					t.Fatal("cannot register", err)
				}
			} else if stored.State(s.now()) != "review" || stored.LastError != "waitlist" {
				t.Fatal("ambiguous response erased pending state")
			}
		})
	}
}

func TestManualRegistrationAcceptsNonGmailEmail(t *testing.T) {
	s, _ := registrationFixtureWithOverride(t, "main_app", nil)
	v, err := s.Start(t.Context(), 1, StartInput{EmailProvider: "manual", Email: "user@example.com"})
	if err != nil || v.Email != "user@example.com" || v.EmailProvider != "manual" {
		t.Fatalf("non-gmail manual registration rejected: %#v err=%v", v, err)
	}
}
