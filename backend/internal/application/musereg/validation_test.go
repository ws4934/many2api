package musereg

import (
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

func awaitRegistration(t *testing.T, s *Service, input StartInput) (SessionView, RecordView) {
	t.Helper()
	ctx := t.Context()
	view, err := s.Start(ctx, 1, input)
	if err != nil {
		t.Fatal(err)
	}
	id := view.SessionID
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		view, err = s.Get(ctx, id, 1)
		if err != nil {
			t.Fatal(err)
		}
		if terminal(view.State) {
			record, err := s.Record(ctx, 1, id)
			if err != nil {
				t.Fatal(err)
			}
			return view, record
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("registration did not settle")
	return SessionView{}, RecordView{}
}

func TestUnverifiedRegistrationStopsBeforeSavingOrChangingEmail(t *testing.T) {
	cases := []struct {
		name, path                string
		hit, status               int
		body, code, forbiddenStep string
	}{
		{"missing access", "/access", 1, 200, "<html>unknown</html>", "muse_access_failed", "terms"},
		{"unreadable final access", "/access", 2, 200, "{}", "muse_access_failed", "access_rechecked"},
		{"failed access read", "/access", 2, 503, "", "muse_access_failed", "access_rechecked"},
		{"contradictory access", "/access", 2, 200, `{"resolvedDestination":"product","status":{"hasHatchAccess":false}}`, "muse_access_failed", "access_rechecked"},
		{"rejected terms", "/api/hatch/accept-tos", 1, 200, `{"success":false,"message":"private-marker"}`, "muse_accept_tos_failed", "terms"},
		{"missing terms response", "/api/hatch/accept-tos", 1, 200, `{}`, "muse_accept_tos_failed", "terms"},
		{"terms not confirmed", "/access", 2, 200, `{"resolvedDestination":"main_app","status":{"isTosAccepted":false,"hasHatchAccess":true}}`, "muse_accept_tos_failed", "access_rechecked"},
		{"empty session", "/api/session", 1, 200, "{}", "muse_session_failed", "session_ready"},
		{"stale session", "/api/session", 2, 200, `{"status":"assigned","vm_id":"vm-test"}`, "muse_session_failed", "session_ready"},
		{"failed wake", "/api/hatch/vm/wake", 1, 503, "", "muse_session_failed", "session_ready"},
		{"token HTTP failure", "/api/hatch/token", 1, 503, "", "muse_session_failed", "session_ready"},
		{"empty token", "/api/hatch/token", 1, 200, `{"token":"  "}`, "muse_session_failed", "session_ready"},
		{"invite HTML", "/api/hatch/invite", 1, 200, "<html>private-marker</html>", "muse_invite_unavailable", "saved"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != tc.path || int(hits.Add(1)) != tc.hit {
					return false
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
				return true
			})
			view, row := awaitRegistration(t, s, StartInput{AutoRebind: &RebindInput{EmailProvider: "manual", NewEmail: "new@example.org"}})
			if view.State != "failed" || view.ErrorCode != tc.code || view.Result != nil || view.NextSessionID != "" || row.Status != "failed" || row.AccountID != 0 || row.ErrorMessage != errorMessages[tc.code] || row.ErrorMessage == "" || changes.Load() != 0 {
				t.Fatalf("state=%s code=%s result=%s account=%d changes=%d", view.State, view.ErrorCode, row.Status, row.AccountID, changes.Load())
			}
			for _, event := range row.Timeline {
				if slices.Contains([]string{tc.forbiddenStep, "saved", "saved_pending", "rebind_pending", "target_ready"}, event.Step) {
					t.Fatal("incorrect timeline", event.Step)
				}
			}
			report, err := s.RegistrationStats(t.Context())
			if err != nil || report.Totals.Total != 1 || report.Totals.Failures != 1 {
				t.Fatal(report.Totals, err)
			}
		})
	}
}

func TestRegistrationUsesLastConfirmedAccess(t *testing.T) {
	for _, tc := range []struct{ initial, final, want string }{
		{"waitlist", "product", "success"}, {"main_app", "waitlist", "waitlist"}, {"main_app", "age_verification", "age"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			var reads atomic.Int32
			s, changes := registrationFixtureWithOverride(t, tc.initial, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/access" || reads.Add(1) == 1 {
					return false
				}
				io.WriteString(w, `{"resolvedDestination":"`+tc.final+`","status":{"isTosAccepted":true,"hasHatchAccess":true}}`)
				return true
			})
			input := StartInput{}
			if tc.want != "success" {
				input.AutoRebind = &RebindInput{EmailProvider: "manual", NewEmail: "new@example.org"}
			}
			view, row := awaitRegistration(t, s, input)
			if reads.Load() != 2 || view.RegistrationResult != tc.want || row.Status != tc.want || view.NextSessionID != "" || changes.Load() != 0 {
				t.Fatal("lost final result", reads.Load(), view.RegistrationResult, row.Status, changes.Load())
			}
			if tc.want != "success" && row.LastStep != "rebind_skipped" {
				t.Fatal(row.LastStep)
			}
			report, err := s.RegistrationStats(t.Context())
			if err != nil || report.Totals.Total != 1 || (report.Totals.Successes == 1) != (tc.want == "success") {
				t.Fatal(report.Totals, err)
			}
		})
	}
}

func TestOldFollowUpCannotAssumeVerifiedAccess(t *testing.T) {
	ctx := t.Context()
	s := registrationTestService(t, "")
	now := s.now().Truncate(time.Microsecond)
	session := account.AuthSession{ID: "legacy", AdminID: 1, Provider: account.ProviderMuse, Kind: sessionKind, ExpiresAt: now.Add(time.Hour)}
	p := &sessionPayload{Kind: "register", Status: "rebind_pending", RegistrationResult: "success", AccountID: 7, NextSessionID: "child",
		Registered: &ResultView{AccountID: 7, AccountCreated: true}, FollowUp: &RebindInput{AccountID: 7},
		Reg: &register.RegistrationState{ID: session.ID, TaskProxy: &register.TaskProxy{GroupID: "direct"}}}
	if err := s.createSession(ctx, session, p); err != nil {
		t.Fatal(err)
	}
	s.continueRebind(session.ID, 1)
	view, err := s.Get(ctx, session.ID, 1)
	if err != nil || view.ErrorCode != "followup_unverified" || view.NextSessionID != "" {
		t.Fatal(view.State, view.ErrorCode, err)
	}
}
