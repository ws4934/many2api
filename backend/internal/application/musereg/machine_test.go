package musereg

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

func TestAccessDecisionAndMailbox(t *testing.T) {
	ctx := t.Context()
	t.Run("manual-preflight", func(t *testing.T) {
		s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/" {
				w.WriteHeader(503)
				return true
			}
			return false
		})
		before, _ := s.ListEmailPool(ctx, "gmail")
		v, err := s.Start(ctx, 1, StartInput{AsyncStart: true, Email: before[0].Email, EmailProvider: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return terminal(v.State) })
		after, _ := s.ListEmailPool(ctx, "gmail")
		av, _ := s.AvailableAddresses(ctx, before[0].ID, "", 1, 20)
		if before[0].State != after[0].State || av.Total != 1 || v.Startup.SendingAt != 0 || v.State != "failed" {
			t.Fatal("preflight", before[0].State, "->", after[0].State, "hasCred", after[0].HasCredential, "available", av.Total, "sendAt", v.Startup.SendingAt, "code", v.ErrorCode)
		}
	})
	t.Run("login", func(t *testing.T) {
		for _, mode := range []string{"direct", "selection"} {
			var login atomic.Bool
			s, _ := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if !login.Load() {
					return false
				}
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					io.WriteString(w, `{"flow":"login"}`)
				case "/api/auth/native/confirm-otp", "/api/auth/native/select-account":
					if mode == "selection" && r.URL.Path == "/api/auth/native/confirm-otp" {
						io.WriteString(w, multipleSelectionReply)
						return true
					}
					w.Header().Add("Set-Cookie", "hatch_sess=fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
				case "/access":
					io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false,"isGeoGated":true,"ccvStatus":"ccv_required","isTosAccepted":false}}`)
				default:
					return false
				}
				return true
			}, false)
			_, r := awaitRegistration(t, s, StartInput{})
			before, _, err := s.accounts.GetCredentialState(ctx, r.AccountID)
			if err != nil || before.MuseAccess != "success" {
				t.Fatalf("initial grant: %q, %v", before.MuseAccess, err)
			}
			login.Store(true)
			v, err := s.StartLogin(ctx, 1, LoginInput{AccountID: r.AccountID, AsyncStart: true, EmailProvider: "manual"})
			if err != nil {
				t.Fatal(err)
			}
			v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return v.State == "awaiting_otp" })
			v, err = s.SubmitOTP(ctx, v.SessionID, 1, "123456")
			if err != nil {
				t.Fatal(err)
			}
			if mode == "selection" {
				v, err = s.SelectAccount(ctx, v.SessionID, 1, "0")
				if err != nil {
					t.Fatal(err)
				}
			}
			after, _, err := s.accounts.GetCredentialState(ctx, r.AccountID)
			if err != nil || after.MuseAccess != "waitlist" || after.AuthStatus != account.AuthStatusActive || snapshotCredential(after) != snapshotCredential(before) {
				t.Fatalf("%s: product=%q health=%q, %v", mode, after.MuseAccess, after.AuthStatus, err)
			}
			pool, _ := s.ListEmailPool(ctx, "gmail")
			if v.State != "done" || v.RegistrationResult != "waitlist" || v.Result != nil || pool[0].State != "bound" || pool[0].LastError != "waitlist" {
				t.Fatal(mode, "same access=waitlist", "state", v.State, "result", v.RegistrationResult, "errorCode", v.ErrorCode, "pool", pool[0].State, pool[0].LastError)
			}
		}
	})
}

type missedFinish struct {
	repository.DeviceSessionRepository
}

func (m missedFinish) Update(ctx context.Context, v account.AuthSession) error {
	if v.Finished {
		return errors.New("fixture write interrupted")
	}
	return m.DeviceSessionRepository.Update(ctx, v)
}
func TestRecoverCommittedRebind(t *testing.T) {
	ctx := t.Context()
	s, _ := accountFlowFixture(t, "main_app", nil, false)
	_, rec := awaitRegistration(t, s, StartInput{})
	del := true
	v, err := s.StartRebind(ctx, 1, RebindInput{AccountID: rec.AccountID, EmailProvider: "manual", NewEmail: "new@example.org", DeleteOld: &del, AsyncStart: true})
	if err != nil {
		t.Fatal(err)
	}
	id := v.SessionID
	waitStart(t, s, id, func(v SessionView) bool { return v.State == "awaiting_otp" })
	old := s.sessions
	s.sessions = missedFinish{old}
	_, err = s.SubmitOTP(ctx, id, 1, "123456")
	s.sessions = old
	if !errors.Is(err, ErrSessionStorage) {
		t.Fatal("expected write outage", err)
	}
	a, _, err := s.accounts.GetCredentialState(ctx, rec.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := s.ListEmailPool(ctx, "gmail")
	if err != nil {
		t.Fatal(err)
	}
	session, p, err := s.loadSession(ctx, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if a.Email != "new@example.org" || pool[0].State != "available" || p.Status != "confirming" {
		t.Fatal("local account changed", a.Email == "new@example.org", "old pool", pool[0].State, "session", p.Status)
	}
	if err := s.finishInterrupted(ctx, session, p); err != nil {
		t.Fatal(err)
	}
	view, err := s.Get(ctx, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if view.State != "done" || view.Result == nil || view.Result.BoundEmail != a.Email || view.Result.KeptOldEmail {
		t.Fatal("after recovery", view.State, view.ErrorCode, "binding review", view.BindingReview)
	}
}
func TestMachineRejectsInvalidCommands(t *testing.T) {
	for status, spec := range phases {
		p := sessionPayload{Kind: "register", Status: status, persistedStatus: status}
		if spec.final && (p.validTransition() || len(p.actions()) != 0) {
			t.Fatal(status)
		}
		for _, action := range p.actions() {
			p.Status = p.commandTarget(action)
			if !p.validTransition() {
				t.Fatal(status, action, p.Status)
			}
			p.Status = status
		}
		for _, next := range spec.results {
			if _, ok := phases[next]; !ok {
				t.Fatal(status, next)
			}
		}
	}
	p := sessionPayload{Kind: "rebind", Status: "awaiting_otp", persistedStatus: "awaiting_otp"}
	if p.commandTarget(resendCode) != "" || p.commandTarget(submitCode) != "confirming" {
		t.Fatal(p.actions())
	}
	for _, next := range []string{"done", "awaiting_login", "resending", "invalid"} {
		p.Status = next
		if p.validTransition() {
			t.Fatal(next)
		}
	}
}

func waitBatchChoice(t *testing.T, s *Service, id, action string) BatchItemView {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		b, err := s.GetBatch(t.Context(), 1, id)
		if err != nil || b.Completed != 0 || b.Failed != 0 || b.State != "running" {
			t.Fatal(b, err)
		}
		if slices.Contains(b.Items[0].Actions, action) {
			return b.Items[0]
		}
	}
	t.Fatal("batch never offered", action)
	return BatchItemView{}
}

func TestBatchDecisionsArePerChild(t *testing.T) {
	ctx := t.Context()
	for _, early := range []bool{true, false} {
		var confirmed, selected atomic.Int32
		s, _ := registrationFixtureWithOverride(t, "waitlist", func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case "/api/auth/native/send-otp":
				if !early {
					return false
				}
				io.WriteString(w, `{"flow":"login","has_muse_account":true}`)
			case "/api/auth/native/confirm-otp":
				confirmed.Add(1)
				if early {
					io.WriteString(w, multipleSelectionReply)
				} else {
					io.WriteString(w, selectionReply)
				}
			case "/api/auth/native/select-account":
				selected.Add(1)
				w.Header().Add("Set-Cookie", "hatch_sess=fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
				io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
			default:
				return false
			}
			return true
		})
		b, err := s.StartBatch(ctx, 1, BatchInput{UsePool: true})
		if err != nil {
			t.Fatal(err)
		}
		if early {
			item := waitBatchChoice(t, s, b.ID, "approve_login")
			if confirmed.Load() != 0 || !slices.Contains(item.Actions, "cancel") {
				t.Fatal(item)
			}
			if _, err := s.ContinueLogin(ctx, item.SessionID, 1); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ContinueLogin(ctx, item.SessionID, 1); !errors.Is(err, ErrSessionDone) {
				t.Fatal("duplicate consent accepted")
			}
		}
		item := waitBatchChoice(t, s, b.ID, "select_account")
		if len(item.MetaAccounts) == 0 || selected.Load() != 0 || confirmed.Load() != 1 {
			t.Fatal(item)
		}
		if _, err := s.SelectAccount(ctx, item.SessionID, 1, "0"); err != nil {
			t.Fatal(err)
		}
		b = waitBatch(t, s, b.ID)
		if b.WaitingAccess != 1 || b.Failed != 0 || selected.Load() != 1 || b.Items[0].RegistrationResult != "waitlist" || len(b.Items[0].MetaAccounts) > 0 {
			t.Fatal(b)
		}
		rec, err := s.Record(ctx, 1, item.SessionID)
		if err != nil || !rec.LoginOnly || rec.Result != "waitlist" {
			t.Fatal(rec, err)
		}
		stats, err := s.RegistrationStats(ctx)
		if err != nil || stats.Totals.Total != 0 {
			t.Fatal(stats, err)
		}
	}
}

func TestInterruptedStandaloneLogin(t *testing.T) {
	ctx := t.Context()
	var login atomic.Bool
	var calls atomic.Int32
	s, _ := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		if !login.Load() {
			return false
		}
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			io.WriteString(w, `{"flow":"login"}`)
		case "/api/auth/native/confirm-otp":
			calls.Add(1)
			w.Header().Add("Set-Cookie", "hatch_sess=renewed; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
		default:
			return false
		}
		return true
	}, false)
	_, row := awaitRegistration(t, s, StartInput{})
	login.Store(true)
	for _, committed := range []bool{true, false} {
		v, err := s.StartLogin(ctx, 1, LoginInput{AccountID: row.AccountID, EmailProvider: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		if committed {
			store := s.sessions
			s.sessions = missedFinish{store}
			_, err = s.SubmitOTP(ctx, v.SessionID, 1, "123456")
			s.sessions = store
			if !errors.Is(err, ErrSessionStorage) {
				t.Fatal(err)
			}
		} else {
			session, p, err := s.loadSession(ctx, v.SessionID, 1)
			if err != nil {
				t.Fatal(err)
			}
			p.Status = "confirming"
			if err = s.saveSession(ctx, session, p); err != nil {
				t.Fatal(err)
			}
		}
		session, p, err := s.loadSession(ctx, v.SessionID, 1)
		if err != nil || p.Status != "confirming" {
			t.Fatal(err)
		}
		if err := s.finishInterrupted(ctx, session, p); err != nil {
			t.Fatal(err)
		}
		got, err := s.Get(ctx, v.SessionID, 1)
		if err != nil || calls.Load() != 1 {
			t.Fatal(err, calls.Load())
		}
		if committed {
			if got.State != "done" || got.RegistrationResult != "success" || got.Result == nil || !got.Result.Existing || got.Result.AccountID != row.AccountID {
				t.Fatal("lost committed login", got.State, got.ErrorCode)
			}
		} else if got.State != "failed" || got.ErrorCode != "interrupted" || got.Result != nil {
			t.Fatal("used a different task's receipt", got.State, got.ErrorCode)
		}
	}
}

func TestBatchLoginIsNotRegistration(t *testing.T) {
	ctx := t.Context()
	s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			io.WriteString(w, `{"flow":"login"}`)
		case "/api/auth/native/confirm-otp":
			w.Header().Add("Set-Cookie", "hatch_sess=fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
		case "/api/auth/native/register-completion":
			t.Error("unexpected registration")
		default:
			return false
		}
		return true
	})
	b, err := s.StartBatch(ctx, 1, BatchInput{UsePool: true})
	if err != nil {
		t.Fatal(err)
	}
	item := waitBatchChoice(t, s, b.ID, "approve_login")
	if _, err := s.ContinueLogin(ctx, item.SessionID, 1); err != nil {
		t.Fatal(err)
	}
	b = waitBatch(t, s, b.ID)
	result := b.Items[0].Result
	if b.Succeeded != 1 || b.LoggedIn != 1 || b.Registered != 0 || result == nil || !result.Existing || !result.AccountCreated || changes.Load() != 0 {
		t.Fatal(b)
	}
	rec, err := s.Record(ctx, 1, item.SessionID)
	if err != nil || !rec.LoginOnly || rec.Result != "success" || rec.AccountID != result.AccountID {
		t.Fatal(rec, err)
	}
	stats, err := s.RegistrationStats(ctx)
	if err != nil || stats.Totals.Total != 0 {
		t.Fatal(stats.Totals, err)
	}
	if _, err = s.ClearFinishedRecords(ctx, 1); err != nil {
		t.Fatal(err)
	}
	b, err = s.GetBatch(ctx, 1, b.ID)
	if err != nil || b.LoggedIn != 1 || b.Registered != 0 {
		t.Fatal("history clear changed batch type", err)
	}
}
