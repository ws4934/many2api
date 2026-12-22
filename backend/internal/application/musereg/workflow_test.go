package musereg

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	reg "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
	"github.com/chenyme/grok2api/backend/internal/infra/runtime/memory"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

func TestLoginIdentityCheck(t *testing.T) {
	for _, tc := range []struct {
		vm, frl string
		ok      bool
	}{
		{"VM", "FRL", true}, {"other", "FRL", false}, {"VM", "other", false}, {"", "FRL", true}, {"", "", false},
	} {
		got := sameLoginIdentity("VM", "FRL", &reg.RegistrationResult{VMID: tc.vm, FrlAccountID: tc.frl})
		if got != tc.ok {
			t.Errorf("identity decision: %+v", tc)
		}
	}
}
func TestStaleSessionCannotUndoCancellation(t *testing.T) {
	for _, store := range []repository.DeviceSessionRepository{memory.NewDeviceSessionStore(), registrationTestService(t, "").sessions} {
		s, session, p := storageFixture(t, store)
		session.ExpiresAt = session.ExpiresAt.Truncate(time.Microsecond)
		ctx := t.Context()
		if err := s.createSession(ctx, session, p); err != nil {
			t.Fatal(err)
		}
		stale, before, err := s.loadSession(ctx, session.ID, session.AdminID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Cancel(ctx, session.ID, session.AdminID); err != nil {
			t.Fatal(err)
		}
		before.Status = "confirming"
		if err := s.saveSession(ctx, stale, before); err == nil {
			t.Fatal("stale update accepted")
		}
		if got, err := s.Get(ctx, session.ID, session.AdminID); err != nil || got.State != "cancelled" {
			t.Fatal(got.State, err)
		}
	}
}

func waitBatch(t *testing.T, s *Service, id string) BatchView {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		view, err := s.GetBatch(t.Context(), 1, id)
		if err != nil {
			t.Fatal(err)
		}
		if terminal(view.State) {
			return view
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("batch did not settle")
	return BatchView{}
}

var gmailLines = []string{"a@gmail.com----ya29.fixture-a", "b@gmail.com----ya29.fixture-b"}

func TestFailedBatchReleasesPreflightAndRedactsSecrets(t *testing.T) {
	ctx := t.Context()
	s := registrationTestService(t, "http://127.0.0.1:1")
	mockGmail(t, 401, false)
	b, err := s.StartBatch(ctx, 1, BatchInput{Lines: gmailLines, InviteMode: "custom", InviteCodes: []string{"do-not-retain"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetBatch(ctx, 2, b.ID); !errors.Is(err, ErrSessionForbidden) {
		t.Fatal("owner check", err)
	}
	b = waitBatch(t, s, b.ID)
	records, err := s.Records(ctx, 1, "failed", 1, 10)
	if err != nil || records.Total != 2 || records.Items[0].ErrorMessage == "" {
		t.Fatal("preflight records missing", records, err)
	}
	if b.State != "failed" || b.Failed != 2 {
		t.Fatal(b.State, b.Failed)
	}
	rows, err := s.ListEmailPool(ctx, "gmail")
	if err != nil || len(rows) != 2 {
		t.Fatal(err)
	}
	for _, v := range rows {
		if v.State != "invalid" || v.Status != "unused" || v.UsedFor != "" {
			t.Fatal("failed preflight left claimed entry", v.State)
		}
	}
	stored, err := s.sessions.Get(ctx, b.ID, s.now())
	if err != nil {
		t.Fatal(err)
	}
	plain, err := s.cipher.Decrypt(stored.EncryptedState)
	if err != nil || strings.Contains(plain, "ya29.") || strings.Contains(plain, "do-not-retain") {
		t.Fatal("credentials retained in summary")
	}
	refs, err := s.Recent(ctx, 1)
	if err != nil || len(refs) != 1 || !refs[0].Finished || refs[0].ID != b.ID {
		t.Fatal("task reference", refs, err)
	}
	if refs, err := s.Recent(ctx, 2); err != nil || len(refs) != 0 {
		t.Fatal("recent tasks exposed")
	}
}
func TestCancelInPreflightDoesNotConsumeRemainingMailboxes(t *testing.T) {
	ctx := t.Context()
	s := registrationTestService(t, "http://127.0.0.1:1")
	hit := make(chan struct{}, 1)
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = gmailTransport(func(r *http.Request) (*http.Response, error) {
		select {
		case hit <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	if _, err := s.ImportEmailPoolLines(ctx, gmailLines); err != nil {
		t.Fatal(err)
	}
	b, err := s.StartBatch(ctx, 1, BatchInput{UsePool: true})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-hit:
	case <-time.After(time.Second):
		t.Fatal("no mailbox read")
	}
	rows, err := s.ListEmailPool(ctx, "gmail")
	if err != nil || rows[0].State != "reserved" || rows[1].State != "available" {
		t.Fatal("batch must only reserve current item", err)
	}
	if err := s.ReleaseEmailPoolEntry(ctx, rows[0].ID); err == nil {
		t.Fatal("manual release during task")
	}
	for _, status := range []string{"queued", "running"} {
		page, err := s.Records(ctx, 1, status, 1, 1)
		if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Timeline != nil {
			t.Fatal("wrong active records", page, err)
		}
	}
	if _, err := s.CancelBatch(ctx, 1, b.ID); err != nil {
		t.Fatal(err)
	}
	b = waitBatch(t, s, b.ID)
	if b.State != "cancelled" || b.Completed != 2 || b.Failed != 0 {
		t.Fatal("wrong cancellation summary", b)
	}
	page, err := s.Records(ctx, 1, "cancelled", 2, 1)
	if err != nil || page.Total != 2 || len(page.Items) != 1 || page.Items[0].FinishedAt == nil {
		t.Fatal("cancelled records missing", page, err)
	}
	rows, err = s.ListEmailPool(ctx, "gmail")
	if err != nil || rows[0].State != "available" || rows[1].State != "available" {
		t.Fatal("unused addresses not returned", err)
	}
}

func TestUnhealthyHeadIsSkipped(t *testing.T) {
	ctx := t.Context()
	s := registrationTestService(t, "http://127.0.0.1:1")
	mockGmail(t, 401, false)
	if _, err := s.ImportEmailPoolLines(ctx, gmailLines); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(ctx, 1, StartInput{}); err == nil {
		t.Fatal("expected unauthorized")
	}
	entry, err := s.pool.ClaimRegistrationEmail(ctx, "gmail", 0, "register:new")
	if err != nil || entry.Email != "b@gmail.com" {
		t.Fatal("unhealthy head blocked next entry", err)
	}
}

func TestExistingAccountRequiresExplicitLoginOrCancel(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			io.WriteString(w, "ok")
		case "/api/auth/native/restart":
			w.WriteHeader(201)
			io.WriteString(w, `{"csrf_token":"csrf"}`)
		case "/api/auth/native/send-otp":
			w.WriteHeader(201)
			io.WriteString(w, `{"flow":"login","has_muse_account":true}`)
		default:
			t.Error("unexpected operation", r.URL.Path)
		}
	}))
	defer site.Close()
	ctx := t.Context()
	s := registrationTestService(t, site.URL)
	mockGmail(t, 200, false)
	if _, err := s.ImportEmailPoolLines(ctx, gmailLines); err != nil {
		t.Fatal(err)
	}
	v, err := s.Start(ctx, 1, StartInput{AutoRebind: &RebindInput{EmailProvider: "manual", NewEmail: "new@example.org"}})
	if err != nil || v.State != "awaiting_login" {
		t.Fatal(v, err)
	}
	if _, err := s.ContinueLogin(ctx, v.SessionID, 2); !errors.Is(err, ErrSessionForbidden) {
		t.Fatal("another administrator could approve", err)
	}
	if _, err := s.SubmitOTP(ctx, v.SessionID, 1, "123456"); !errors.Is(err, ErrSessionDone) {
		t.Fatal("OTP bypassed decision", err)
	}
	if _, err := s.ResendOTP(ctx, v.SessionID, 1); !errors.Is(err, ErrSessionDone) {
		t.Fatal("resend bypassed decision", err)
	}
	if v, err = s.Cancel(ctx, v.SessionID, 1); err != nil || v.State != "cancelled" {
		t.Fatal(v, err)
	}
	if _, err := s.ContinueLogin(ctx, v.SessionID, 1); !errors.Is(err, ErrSessionDone) {
		t.Fatal("cancelled login restarted", err)
	}
	rows, err := s.ListEmailPool(ctx, "gmail")
	if err != nil || rows[0].State != "review" {
		t.Fatal("existing address must not re-enter pool")
	}
}

func waitMuseState(t *testing.T, s *Service, id, state string) SessionView {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		v, err := s.Get(t.Context(), id, 1)
		if err != nil {
			t.Fatal(err)
		}
		if v.State == state {
			return v
		}
		if terminal(v.State) {
			t.Fatalf("wanted %s, got %+v", state, v)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for", state)
	return SessionView{}
}

func TestSingleRegistrationExistingLogin(t *testing.T) {
	for _, tc := range []struct {
		name, destination, result string
		late                      bool
	}{
		{"early", "main_app", "success", false},
		{"login receipt", "main_app", "success", false},
		{"late", "main_app", "success", true},
		{"pending", "waitlist", "waitlist", false},
		{"verification", "face_verification", "face", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var sent, confirmed, bootstrapped atomic.Int32
			s, changes := registrationFixtureWithOverride(t, tc.destination, func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					sent.Add(1)
					if tc.late {
						return false
					}
					if tc.name == "login receipt" {
						w.WriteHeader(http.StatusCreated)
						io.WriteString(w, loginDispatchWithoutMuse)
						return true
					}
					io.WriteString(w, `{"flow":"login"}`)
					return true
				case "/api/auth/native/confirm-otp":
					confirmed.Add(1)
					w.Header().Add("Set-Cookie", "hatch_sess=session; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"token","frl_account_id":"id"}}`)
					return true
				case "/bootstrap":
					bootstrapped.Add(1)
				case "/", "/api/auth/native/restart", "/access", "/api/session":
				default:
					t.Error("unexpected side effect", r.URL.Path)
				}
				return false
			})
			v, err := s.Start(ctx, 1, StartInput{InviteCodes: []string{"not-used"}, AutoRebind: &RebindInput{EmailProvider: "manual", NewEmail: "new@example.org"}})
			if err != nil {
				t.Fatal(err)
			}
			waitMuseState(t, s, v.SessionID, "awaiting_login")
			_, p, err := s.loadSession(ctx, v.SessionID, 1)
			if err != nil || p.FollowUp != nil || len(p.InviteCodes) != 0 || bootstrapped.Load() != 0 || (!tc.late && confirmed.Load() != 0) {
				t.Fatal("login or rebind before consent", err)
			}
			if _, err := s.ContinueLogin(ctx, v.SessionID, 1); err != nil {
				t.Fatal(err)
			}
			v = waitMuseState(t, s, v.SessionID, "done")
			if _, err := s.ContinueLogin(ctx, v.SessionID, 1); !errors.Is(err, ErrSessionDone) {
				t.Fatal("repeated login", err)
			}
			if sent.Load() != 1 || confirmed.Load() != 1 || bootstrapped.Load() != 1 || changes.Load() != 0 || v.NextSessionID != "" || v.RegistrationResult != tc.result {
				t.Fatal("wrong login result or replay", v, sent.Load(), confirmed.Load(), bootstrapped.Load())
			}
			report, err := s.RegistrationStats(ctx)
			if err != nil || report.Totals.Total != 0 {
				t.Fatal("login counted as registration", report.Totals, err)
			}
			record, err := s.Record(ctx, 1, v.SessionID)
			if err != nil || !record.LoginOnly || record.Status != tc.result {
				t.Fatal(record, err)
			}
			rows, err := s.ListEmailPool(ctx, "gmail")
			if err != nil || len(rows) != 1 {
				t.Fatal(err)
			}
			if tc.result == "success" {
				if v.Result == nil || !v.Result.Existing || v.AccountID == 0 || rows[0].AccountID != v.AccountID || rows[0].State != "bound" {
					t.Fatal("not saved", v)
				}
			} else if v.Result != nil || v.AccountID != 0 || rows[0].State != "review" {
				t.Fatal("saved without access", v)
			}
		})
	}
}

func TestWaitlistReviewAfterAccessGranted(t *testing.T) {
	ctx := t.Context()
	var granted atomic.Bool
	s, changes := registrationFixtureWithOverride(t, "waitlist", func(w http.ResponseWriter, r *http.Request) bool {
		if !granted.Load() {
			return false
		}
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			io.WriteString(w, `{"flow":"login"}`)
		case "/api/auth/native/confirm-otp":
			w.Header().Add("Set-Cookie", "hatch_sess=active; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"token","frl_account_id":"id"}}`)
		case "/access":
			// The admitted main_app pages in both captures retain isGeoGated.
			io.WriteString(w, `{"result":"success","resolvedDestination":"main_app","status":{"hasHatchAccess":true,"waitlistStatus":"admitted","hasCompletedActivation":true,"ccvStatus":"not_required","isTosAccepted":true,"isGeoGated":true,"hasProvisionedVm":true,"hasClearedAcquisition":true}}`)
		case "/", "/api/auth/native/restart", "/bootstrap", "/api/session":
			return false
		default:
			t.Error("unexpected login request", r.URL.Path)
		}
		return true
	})
	first, _ := awaitRegistration(t, s, StartInput{})
	rows, err := s.ListEmailPool(ctx, "gmail")
	if err != nil || first.RegistrationResult != "waitlist" || len(rows) != 1 || rows[0].LastError != "waitlist" {
		t.Fatal(first, err)
	}
	granted.Store(true)
	mockGmail(t, 200, true)
	review, record := awaitRegistration(t, s, StartInput{ReviewLogin: true, EmailPoolID: rows[0].ID})
	if !record.LoginOnly || review.AccountID == 0 || review.Email != first.Email || changes.Load() != 0 {
		t.Fatal("expected login without email change", review)
	}
	original, err := s.Record(ctx, 1, first.SessionID)
	if err != nil || original.Result != "waitlist" || original.AccountID != 0 {
		t.Fatal("overwrote original attempt", original, err)
	}
	stats, err := s.RegistrationStats(ctx)
	if err != nil || stats.Totals.Total != 1 || stats.Totals.Waitlisted != 1 {
		t.Fatal(stats.Totals, err)
	}
}

func TestReviewLoginDoesNotReleaseOrRegister(t *testing.T) {
	ctx := t.Context()
	var login atomic.Bool
	s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			io.WriteString(w, `{"flow":"login"}`)
			return true
		case "/api/auth/native/confirm-otp":
			if !login.Load() {
				t.Error("batch attempted login")
			}
			w.Header().Add("Set-Cookie", "hatch_sess=session; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"token","frl_account_id":"id"}}`)
			return true
		case "/api/auth/native/register-completion":
			t.Error("review created new account")
		}
		return false
	})
	rows, err := s.ListEmailPool(ctx, "gmail")
	if err != nil || len(rows) != 1 {
		t.Fatal(err)
	}
	input := StartInput{ReviewLogin: true, EmailPoolID: rows[0].ID}
	if _, err := s.Start(ctx, 1, input); err == nil {
		t.Fatal("claimed an available mailbox")
	}
	b, err := s.StartBatch(ctx, 1, BatchInput{UsePool: true})
	if err != nil {
		t.Fatal(err)
	}
	item := waitBatchChoice(t, s, b.ID, "approve_login")
	if _, err = s.Cancel(ctx, item.SessionID, 1); err != nil {
		t.Fatal(err)
	}
	b = waitBatch(t, s, b.ID)
	if b.Failed != 0 || b.Cancelled != 1 {
		t.Fatal(b)
	}
	login.Store(true)
	mockGmail(t, 401, false)
	if _, err := s.Start(ctx, 1, input); err == nil {
		t.Fatal("expected mailbox failure")
	}
	rows, err = s.ListEmailPool(ctx, "gmail")
	if err != nil || rows[0].State != "review" {
		t.Fatal("review address released", err)
	}
	mockGmail(t, 200, true)
	v, record := awaitRegistration(t, s, input)
	if v.AccountID == 0 || v.Result == nil || !v.Result.Existing || record.AccountID != v.AccountID {
		t.Fatal(v, record)
	}
	if _, err := s.Start(ctx, 1, input); err == nil {
		t.Fatal("claimed a bound mailbox")
	}
}

// Simulate a new process attached to the same SQL store. Recovery must inspect
// the original baseline and never send a second OTP or mutate another account.
func TestResumeWaitingFromDurableCheckpoint(t *testing.T) {
	ctx := t.Context()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/native/confirm-otp" {
			t.Errorf("unexpected replay %s", r.URL.Path)
		}
		w.WriteHeader(400)
		io.WriteString(w, `{"type":"invalidCode"}`)
	}))
	defer site.Close()
	s := registrationTestService(t, site.URL)
	mockGmail(t, 200, true)
	if _, err := s.ImportEmailPoolLines(ctx, []string{"selected@gmail.com----ya29.fixture"}); err != nil {
		t.Fatal(err)
	}
	owner := "register:resume"
	entry, err := s.pool.ClaimRegistrationEmail(ctx, "gmail", 0, owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.pool.ProtectReservation(ctx, owner, s.now().Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	state := s.registrar.NewRegistration("resume", "", "en", "SG", reg.TaskProxy{})
	state.Email = entry.Email
	session := account.AuthSession{ID: "resume", Kind: sessionKind, AdminID: 1, Provider: account.ProviderMuse, ExpiresAt: s.now().Add(5 * time.Minute).Truncate(time.Microsecond)}
	p := &sessionPayload{Kind: "register", Status: "auto_waiting", Reg: state, EmailProvider: emailpool.KindGmail, PoolID: entry.ID, Reservation: owner, Deadline: s.now().Add(4 * time.Minute), Since: s.now().Add(-time.Second)}
	if err := s.createSession(ctx, session, p); err != nil {
		t.Fatal(err)
	}
	other := NewService(s.registrar, s.pool, s.profiles, s.accounts, s.sessions, s.cipher, Config{})
	now := s.now().Add(75 * time.Second)
	other.now = func() time.Time { return now }
	if err := other.recoverTasks(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		view, err := other.Get(ctx, session.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if view.State == "failed" && view.ErrorCode == "otp_invalid" {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("recovery did not complete")
}

func registrationFlowFixture(t *testing.T, destination string) (*Service, *atomic.Int32) {
	t.Helper()
	return registrationFixtureWithOverride(t, destination, nil)
}

func registrationFixtureWithOverride(t *testing.T, destination string, override func(http.ResponseWriter, *http.Request) bool) (*Service, *atomic.Int32) {
	t.Helper()
	return accountFlowFixture(t, destination, override, true)
}

func accountFlowFixture(t *testing.T, destination string, override func(http.ResponseWriter, *http.Request) bool, guardRegistrationRoute bool) (*Service, *atomic.Int32) {
	t.Helper()
	ctx := t.Context()
	var verified, deleted atomic.Bool
	var additions atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if override != nil && override(w, r) {
			return
		}
		switch r.URL.Path {
		case "/":
			io.WriteString(w, "ok")
		case "/api/auth/native/restart":
			w.WriteHeader(201)
			io.WriteString(w, `{"csrf_token":"fixture"}`)
		case "/api/auth/native/send-otp":
			w.WriteHeader(201)
			io.WriteString(w, `{"flow":"register"}`)
		case "/api/auth/native/confirm-otp":
			io.WriteString(w, `{"registration_state":"completion_required"}`)
		case "/api/auth/native/register-completion":
			w.Header().Add("Set-Cookie", "hatch_sess=session; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"token","frl_account_id":"id"}}`)
		case "/bootstrap":
			w.Header().Add("Set-Cookie", "datr=meta-datr; Domain=.auth.meta.com; Path=/")
			io.WriteString(w, `<html>"disclosureText":"ok","disclosureVersion":"HATCH_ROW_v0"</html>`)
		case "/access":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resolvedDestination": destination,
				"status":              map[string]any{"ccvStatus": "not_required", "isGeoGated": false, "hasHatchAccess": destination == "main_app"},
			})
		case "/api/session":
			io.WriteString(w, `{"status":"assigned","vm_id":"vm-test","vm_name":"vm-test","endpoint_url":"wss://vm-test.example"}`)
		case "/api/hatch/token":
			io.WriteString(w, `{"token":"fixture"}`)
		case "/api/hatch/invite":
			io.WriteString(w, `{"invite_state":"ELIGIBLE"}`)
		case "/api/auth/save-account", "/api/hatch/stateful-sharing", "/api/hatch/accept-tos", "/api/hatch/vm/wake", "/access/disclosure":
			io.WriteString(w, `{"success":true}`)
		case "/ac/":
			io.WriteString(w, `<html>"LSD",[],{"token":"a"};"DTSGInitialData",[],{"token":"b"};"server_revision":123</html>`)
		case "/ac/api/graphql/":
			switch r.FormValue("fb_api_req_friendly_name") {
			case "FXAccountsCenterUnifiedContactPointRootQuery":
				names := []string{"other@example.com"}
				if !deleted.Load() {
					names = append(names, "selected@gmail.com")
				}
				if verified.Load() {
					names = append(names, "new@example.org")
				}
				var points []map[string]string
				for _, name := range names {
					points = append(points, map[string]string{"contact_point_type": "EMAIL", "contact_point_status": "CONFIRMED", "normalized_contact_point": name})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"fxcal_settings": map[string]any{"node": map[string]any{"all_contact_points": points}}}})
			case "useFXSettingsUpdateReviewTimesMutation":
				_, _ = io.WriteString(w, `{"data":{"xfb_meta_security_checkup_update_review_times":{"success":true}}}`)
			case "FXAccountsCenterUnifiedAddContactPointMutation":
				additions.Add(1)
				io.WriteString(w, `{"data":{"xfb_add_feta_contact_point":{"success":true}}}`)
			case "FXAccountsCenterUnifiedVerifyContactPointMutation":
				verified.Store(true)
				io.WriteString(w, `{"data":{"xfb_verify_feta_contact_point":{"success":true}}}`)
			case "FXAccountsCenterUnifiedDeleteContactPointMutation":
				if !verified.Load() || !strings.Contains(r.FormValue("variables"), base64.StdEncoding.EncodeToString([]byte("selected@gmail.com"))) {
					t.Error("unsafe delete")
				}
				deleted.Store(true)
				io.WriteString(w, `{"data":{"xfb_delete_feta_contact_point":{"success":true}}}`)
			default:
				io.WriteString(w, `{"data":{}}`)
			}
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(site.Close)
	mockGmail(t, 200, true)
	s := newMuseTestService(t, site.URL, guardRegistrationRoute)
	s.cfg.MaxConcurrent = 1
	if _, err := s.ImportEmailPoolLines(ctx, []string{"selected@gmail.com----ya29.fixture"}); err != nil {
		t.Fatal(err)
	}
	return s, &additions
}

func TestBatchReportsRegistrationResultInsteadOfSessionCompletion(t *testing.T) {
	for _, tc := range []struct {
		destination, result string
		successes           int
	}{
		{"main_app", "success", 1}, {"waitlist", "waitlist", 0}, {"face_verification", "face", 0}, {"checkpoint", "checkpoint", 0},
	} {
		t.Run(tc.destination, func(t *testing.T) {
			ctx := t.Context()
			s, _ := registrationFlowFixture(t, tc.destination)
			batch, err := s.StartBatch(ctx, 1, BatchInput{UsePool: true})
			if err != nil {
				t.Fatal(err)
			}
			batch = waitBatch(t, s, batch.ID)
			item := batch.Items[0]
			if batch.State != "done" || item.State != "done" || item.RegistrationResult != tc.result || batch.Succeeded != tc.successes || batch.Registered != tc.successes || batch.LoggedIn != 0 || batch.Failed != 0 || batch.WaitingAccess != 1-tc.successes || batch.Completed != 1 {
				t.Fatalf("state=%s result=%s succeeded=%d failed=%d", item.State, item.RegistrationResult, batch.Succeeded, batch.Failed)
			}
			record, err := s.Record(ctx, 1, item.SessionID)
			if err != nil || record.Status != tc.result || (record.AccountID != 0) != (tc.successes == 1) {
				t.Fatal(record.Status, err)
			}
			if tc.successes == 1 {
				stored, _, err := s.accounts.GetCredentialState(ctx, record.AccountID)
				if err != nil || !stored.Enabled {
					t.Fatal("active account not saved", err)
				}
			} else {
				if item.Result != nil {
					t.Fatal("pending batch result contains an account")
				}
				assertNoLocalAccount(t, s, record)
			}
			report, err := s.RegistrationStats(ctx)
			if err != nil || report.Totals.Total != 1 || report.Totals.Successes != int64(tc.successes) || report.Groups[0].Results[0].Outcome != account.MuseOutcomeForResult(tc.result) {
				t.Fatal(report, err)
			}
		})
	}
}

func assertNoLocalAccount(t *testing.T, s *Service, record RecordView) {
	t.Helper()
	summary, err := s.accounts.Summary(t.Context())
	if err != nil || summary.Total != 0 || record.AccountID != 0 {
		t.Fatal("unactivated account saved", summary.Total, record.AccountID, err)
	}
	for _, event := range record.Timeline {
		if slices.Contains([]string{"saved", "saved_pending", "rebind_pending"}, event.Step) {
			t.Fatal("unexpected account event", event.Step)
		}
	}
	entries, err := s.ListEmailPool(t.Context(), emailpool.KindGmail)
	if err != nil || len(entries) != 1 || entries[0].State != emailpool.Review || entries[0].AccountID != 0 {
		t.Fatal("pending Gmail must be held for review, not bound or recycled", err)
	}
}

func TestRegistrationContinuesToRebindWithoutBrowser(t *testing.T) {
	ctx := t.Context()
	s, additions := registrationFlowFixture(t, "main_app")
	first, err := s.Start(ctx, 1, StartInput{AutoRebind: &RebindInput{EmailProvider: "manual", NewEmail: "new@example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for additions.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	var parent SessionView
	for time.Now().Before(deadline) {
		parent, err = s.Get(ctx, first.SessionID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if terminal(parent.State) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if parent.NextSessionID == "" || parent.State != "done" || additions.Load() != 1 || !parent.Result.AccountCreated {
		t.Fatalf("missing follow-up: %s %s; adds=%d", parent.State, parent.ErrorCode, additions.Load())
	}
	s.continueRebind(first.SessionID, 1)
	if additions.Load() != 1 {
		t.Fatal("duplicate follow-up")
	}
	rows, err := s.ListEmailPool(ctx, "gmail")
	if err != nil || len(rows) != 1 || rows[0].AccountID != parent.Result.AccountID || rows[0].State != "bound" {
		t.Fatal("Gmail not bound", err)
	}
	done, err := s.SubmitOTP(ctx, parent.NextSessionID, 1, "123456")
	if err != nil || done.State != "done" || done.Result.BoundEmail != "new@example.org" {
		t.Fatal(err, done.State, done.ErrorCode)
	}
	rows, err = s.ListEmailPool(ctx, "gmail")
	if err != nil || rows[0].State != "available" || rows[0].AccountID != 0 {
		t.Fatal("Gmail not released", err)
	}
	page, err := s.Records(ctx, 1, "success", 1, 10)
	if err != nil || page.Total != 1 || page.Items[0].ID != first.SessionID {
		t.Fatal("missing combined record", page, err)
	}
	record, err := s.Record(ctx, 1, first.SessionID)
	if err != nil || record.Target != "new@example.org" || record.Email != "selected@gmail.com" || record.LastStep != "released" {
		t.Fatal("missing email change", record, err)
	}
	var steps []string
	for i, event := range record.Timeline {
		if i > 0 && event.At.Before(record.Timeline[i-1].At) {
			t.Fatal("non-monotonic timeline")
		}
		steps = append(steps, event.Step)
	}
	for _, step := range []string{"claimed", "otp_sent", "code_received", "otp_verified", "created", "saved", "target_ready", "target_verified", "original_removed", "binding_verified", "released"} {
		if !slices.Contains(steps, step) {
			t.Fatalf("missing %q in %v", step, steps)
		}
	}
	raw, _ := json.Marshal(record)
	for _, token := range []string{"ya29.", "123456", "654321", "frl_access", "hatch_sess", "meta-datr"} {
		if strings.Contains(string(raw), token) {
			t.Fatal("unredacted timeline")
		}
	}
	if _, err := s.Record(ctx, 2, first.SessionID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatal("cross-admin access", err)
	}
	if n, err := s.ClearFinishedRecords(ctx, 2); err != nil || n != 0 {
		t.Fatal("foreign clearance", err)
	}
	if n, err := s.ClearFinishedRecords(ctx, 1); err != nil || n != 1 {
		t.Fatal("unable to clear history", err)
	}
	if _, err := s.Record(ctx, 1, first.SessionID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatal("cleared record still available")
	}
	report, err := s.RegistrationStats(ctx)
	groups := report.Groups
	if err != nil || report.Totals.Total != 1 || report.Totals.Successes != 1 || len(groups) != 1 || groups[0].ID != "direct" || len(groups[0].Results) != 1 || groups[0].SuccessRate != 100 {
		t.Fatal("registration and rebind must be one product outcome", groups, err)
	}
}

func TestBatchRecoversResultsAfterChildExpiryAndHistoryClear(t *testing.T) {
	ctx := t.Context()
	s := registrationTestService(t, "")
	now := s.now().Truncate(time.Microsecond)
	proxy := reg.TaskProxy{GroupID: "direct"}
	task := &batchTask{ID: "before-upgrade", AdminID: 1, State: "running", CreatedAt: now, ExpiresAt: now.Add(time.Hour), Items: []*batchItem{
		{SessionID: "old-waitlist", State: "done", Email: "a@example.org"},
		{SessionID: "expired-success", State: "confirming", Email: "b@example.org"},
	}}
	session := account.AuthSession{Kind: batchKind, ID: task.ID, AdminID: 1, Provider: account.ProviderMuse, ExpiresAt: task.ExpiresAt}
	if err := s.storeBatch(ctx, session, task, true); err != nil {
		t.Fatal(err)
	}
	if err := s.openRecords(ctx, 1, proxy, task.Items, true, task.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	for i, item := range task.Items {
		s.trace(1, item.SessionID, "saved", account.MuseRecordUpdate{Result: []string{"waitlist", "success"}[i], Attempted: true, AccountID: uint64(i + 1)})
		s.trace(1, item.SessionID, "finished", account.MuseRecordUpdate{Finish: true})
	}
	if n, err := s.ClearFinishedRecords(ctx, 1); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	s.runBatch(task.ID, 1)
	batch := waitBatch(t, s, task.ID)
	if batch.Succeeded != 1 || batch.Registered != 1 || batch.Waitlisted != 1 || batch.Failed != 0 || batch.WaitingAccess != 1 || batch.Items[0].RegistrationResult != "waitlist" || batch.Items[1].RegistrationResult != "success" {
		t.Fatal("lost results", batch)
	}
	report, err := s.RegistrationStats(ctx)
	if err != nil || report.Totals.Total != 2 || report.Totals.Waitlisted != 1 || report.Totals.Successes != 1 {
		t.Fatal(report.Totals, err)
	}
}

func TestBatchRecoveryNeverRestartsUncertainChild(t *testing.T) {
	ctx := t.Context()
	s := registrationTestService(t, "http://127.0.0.1:1")
	mockGmail(t, 401, false)
	result, err := s.ImportEmailPoolLines(ctx, gmailLines)
	if err != nil {
		t.Fatal(err)
	}
	now := s.now().Truncate(time.Microsecond)
	task := &batchTask{ID: "checkpoint", AdminID: 1, State: "running", CreatedAt: now, ExpiresAt: now.Add(time.Hour), Items: []*batchItem{
		{PoolID: result.Entries[0].ID, Email: result.Entries[0].Email, Provider: "gmail", State: "starting", SessionID: "uncertain"},
		{PoolID: result.Entries[1].ID, Email: result.Entries[1].Email, Provider: "gmail", State: "pending"},
	}}
	session := account.AuthSession{Kind: batchKind, ID: task.ID, AdminID: 1, Provider: account.ProviderMuse, ExpiresAt: task.ExpiresAt}
	if err := s.storeBatch(ctx, session, task, true); err != nil {
		t.Fatal(err)
	}
	other := NewService(s.registrar, s.pool, nil, s.accounts, s.sessions, s.cipher, Config{})
	other.now = func() time.Time { return now.Add(3 * time.Minute) }
	if err := other.recoverTasks(ctx); err != nil {
		t.Fatal(err)
	}
	view := waitBatch(t, other, task.ID)
	if view.Items[0].ErrorCode != "session_expired" || view.Items[1].ErrorCode != "start_failed" {
		t.Fatal("unexpected replay", view)
	}
	rows, err := s.ListEmailPool(ctx, "gmail")
	if err != nil || rows[0].State != "available" || rows[1].State != "invalid" {
		t.Fatal("wrong child executed", err)
	}
}

func TestOmniMailPreflightRollsBackOnlyItsReservation(t *testing.T) {
	ctx := t.Context()
	inbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/token":
			io.WriteString(w, `{"accessToken":"fixture","expiresIn":900}`)
		case "/api/messages":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Error("unexpected request", r.URL.Path)
		}
	}))
	defer inbox.Close()
	s := registrationTestService(t, "http://127.0.0.1:1")
	s.cfg.OmniMailBaseURL, s.cfg.OmniMailEmail, s.cfg.OmniMailPassword = inbox.URL, "admin@example.org", "fixture"
	if _, err := s.ImportEmailPoolLines(ctx, gmailLines); err != nil {
		t.Fatal(err)
	}
	owner := "register:before"
	entry, err := s.pool.ClaimRegistrationEmail(ctx, "gmail", 0, owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.pool.ProtectReservation(ctx, owner, s.now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	id, err := s.accounts.CreateMuseRegistration(ctx, provider.CredentialSeed{
		Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Email: entry.Email, UserID: "vm", Name: "fixture", AccessToken: "[]", RefreshToken: "[]", State: map[string]string{"frl_access_token": "fixture", "bound_email": entry.Email},
	}, owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartRebind(ctx, 1, RebindInput{AccountID: id, EmailProvider: "omnimail", NewEmail: "new@example.org"}); err == nil {
		t.Fatal("preflight should fail")
	}
	rows, err := s.ListEmailPool(ctx, "domain")
	if err != nil || len(rows) != 1 || rows[0].State != "available" || rows[0].UsedFor != "" {
		t.Fatal("unusable new email was not released", err)
	}
	original, err := s.pool.GetPoolEntry(ctx, entry.ID)
	if err != nil || original.AccountID != id || original.State(s.now()) != "bound" {
		t.Fatal("original binding changed", err)
	}
}

func TestBoundWaitlistReview(t *testing.T) {
	ctx := t.Context()
	var granted atomic.Bool
	s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			io.WriteString(w, `{"flow":"login"}`)
		case "/api/auth/native/confirm-otp":
			w.Header().Add("Set-Cookie", "hatch_sess=fresh; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"token","frl_account_id":"id"}}`)
		case "/access":
			if granted.Load() {
				return false
			}
			io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false}}`)
		case "/", "/api/auth/native/restart", "/bootstrap", "/api/session":
			return false
		default:
			t.Error("unexpected request", r.URL.Path)
		}
		return true
	})
	const owner = "register:prior"
	entry, err := s.pool.ClaimRegistrationEmail(ctx, "gmail", 0, owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.pool.ProtectReservation(ctx, owner, s.now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	id, err := s.accounts.CreateMuseRegistration(ctx, provider.CredentialSeed{
		Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Email: entry.Email, Name: "fixture", AccessToken: "[]", RefreshToken: "[]",
		State: map[string]string{"frl_account_id": "id", "bound_email": entry.Email},
	}, owner)
	if err != nil {
		t.Fatal(err)
	}
	enabled := false
	if _, err := s.accounts.BatchUpdate(ctx, account.ProviderMuse, []uint64{id}, accountapp.UpdateInput{Enabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	if err := s.openRecords(ctx, 1, reg.TaskProxy{}, []*batchItem{{SessionID: "prior", Email: entry.Email}}, false, s.now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.trace(1, "prior", "rebind_skipped", account.MuseRecordUpdate{Result: "waitlist", AccountID: id, Finish: true})
	check := func(pending bool) {
		t.Helper()
		for _, filter := range []string{"", "bound", "waitlist", "reviewable", "available"} {
			page, err := s.EmailPoolPage(ctx, "gmail", "", filter, entry.ID, 1, 20)
			want := filter == "" || filter == "bound" || pending && filter != "available"
			if err != nil || (page.Total == 1) != want || want && (len(page.Items) != 1 || page.Items[0].CanReview != pending || (page.Items[0].LastError == "waitlist") != pending || page.Items[0].State != "bound" || page.Items[0].AccountID != id) {
				t.Fatal(filter, pending, page, err)
			}
		}
		if err := s.ReleaseEmailPoolEntry(ctx, entry.ID); err == nil {
			t.Fatal("released bound address")
		}
	}
	check(true)
	if _, err := s.ClearFinishedRecords(ctx, 1); err != nil {
		t.Fatal(err)
	}
	check(true)
	input := StartInput{ReviewLogin: true, EmailPoolID: entry.ID}
	before, _, err := s.accounts.GetCredentialState(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	mockGmail(t, 200, false)
	v, err := s.Start(ctx, 1, input)
	if err != nil || v.AccountID != id {
		t.Fatal(v, err)
	}
	if _, err = s.Cancel(ctx, v.SessionID, 1); err != nil {
		t.Fatal(err)
	}
	check(true)
	mockGmail(t, 200, true)
	v, r := awaitRegistration(t, s, input)
	if v.RegistrationResult != "waitlist" || v.AccountID != id || r.AccountID != id || r.Result != "waitlist" || v.Result != nil {
		t.Fatal(v, r)
	}
	check(true)
	after, _, err := s.accounts.GetCredentialState(ctx, id)
	if err != nil || after.MuseAccess != "waitlist" || snapshotCredential(before) != snapshotCredential(after) {
		t.Fatal("pending access / credentials", after.MuseAccess, err)
	}
	granted.Store(true)
	mockGmail(t, 200, true)
	v, r = awaitRegistration(t, s, input)
	if v.RegistrationResult != "success" || v.AccountID != id || r.AccountID != id || v.Result == nil || v.Result.AccountCreated || !v.Result.Existing || changes.Load() != 0 {
		t.Fatal(v, r)
	}
	check(false)
	after, _, err = s.accounts.GetCredentialState(ctx, id)
	if err != nil || after.MuseAccess != "success" || after.UserID != "vm-test" || snapshotCredential(before) == snapshotCredential(after) || before.Enabled != after.Enabled {
		t.Fatal("account not refreshed in place", err)
	}
	if _, err = s.Start(ctx, 1, input); err == nil {
		t.Fatal("accepted a normal bound account")
	}
}
