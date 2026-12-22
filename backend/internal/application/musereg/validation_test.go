package musereg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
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
		{"contradictory confirmation", "/api/auth/native/confirm-otp", 1, 200, `{"success":false,"registration_state":"completion_required"}`, "muse_confirm_unexpected", "otp_verified"},
		{"contradictory creation", "/api/auth/native/register-completion", 1, 200, `{"success":false,"auth_meta_session":{"frl_access_token":"fixture"}}`, "muse_register_completion_failed", "created"},
		{"still pending", "/api/auth/native/register-completion", 1, 200, `{"registration_state":"completion_required","auth_meta_session":{"frl_access_token":"fixture"}}`, "muse_confirm_conflict", "created"},
		{"business rejection", "/api/auth/native/register-completion", 1, 200, `{"error_code":1,"auth_meta_session":{"frl_access_token":"fixture"}}`, "muse_register_completion_failed", "created"},
		{"missing access and disclosure", "/access", 1, 200, "<html>unknown</html>", "muse_disclosure_missing", "terms"},
		{"unreadable final access", "/access", 2, 200, "{}", "muse_access_failed", "access_rechecked"},
		{"failed access read", "/access", 2, 503, "", "muse_access_failed", "access_rechecked"},
		{"contradictory access", "/access", 2, 200, `{"resolvedDestination":"product","status":{"hasHatchAccess":false}}`, "muse_access_failed", "access_rechecked"},
		{"rejected terms", "/api/hatch/accept-tos", 1, 200, `{"success":false,"message":"private-marker"}`, "muse_accept_tos_failed", "terms"},
		{"missing terms response", "/api/hatch/accept-tos", 1, 200, `{}`, "muse_accept_tos_failed", "terms"},
		{"terms not confirmed", "/access", 2, 200, `{"resolvedDestination":"main_app","status":{"isTosAccepted":false,"hasHatchAccess":true}}`, "muse_accept_tos_failed", "access_rechecked"},
		{"terms error code", "/api/hatch/accept-tos", 1, 200, `{"success":true,"error_code":17}`, "muse_accept_tos_failed", "terms"},
		{"empty session", "/api/session", 1, 200, "{}", "muse_session_failed", "session_ready"},
		{"stale session", "/api/session", 2, 200, `{"status":"assigned","vm_id":"vm-test"}`, "muse_session_failed", "session_ready"},
		{"refused wake", "/api/hatch/vm/wake", 1, 200, `{"status":"failed"}`, "muse_session_failed", "session_ready"},
		{"failed wake", "/api/hatch/vm/wake", 1, 503, "", "muse_session_failed", "session_ready"},
		{"token HTTP failure", "/api/hatch/token", 1, 503, "", "muse_session_failed", "session_ready"},
		{"empty token", "/api/hatch/token", 1, 200, `{"token":"  "}`, "muse_session_failed", "session_ready"},
		{"rejected workspace", "/api/hatch/token", 1, 200, `{"token":"fixture","status":403}`, "muse_session_failed", "session_ready"},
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
			if view.State != "failed" || view.ErrorCode != tc.code || view.Result != nil || view.NextSessionID != "" || row.Status != "failed" || row.AccountID != 0 || row.ErrorMessage != failureMessage(tc.code, tc.status) || row.ErrorMessage == "" || changes.Load() != 0 {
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
		{"main_app", "waitlist_joined", "waitlist"},
	} {
		t.Run(tc.final, func(t *testing.T) {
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
			wantReads := int32(2)
			if tc.final == "waitlist" {
				wantReads++
			}
			if reads.Load() != wantReads || view.RegistrationResult != tc.want || row.Status != tc.want || view.NextSessionID != "" || changes.Load() != 0 {
				t.Fatal("lost final result", reads.Load(), view.RegistrationResult, row.Status, changes.Load())
			}
			if tc.want != "success" {
				if row.LastStep != "rebind_skipped" || view.AccountID != 0 || view.Result != nil || view.State != "done" {
					t.Fatal(row.LastStep, view.AccountID, view.State)
				}
				assertNoLocalAccount(t, s, row)
			}
			report, err := s.RegistrationStats(t.Context())
			if err != nil || report.Totals.Total != 1 || (report.Totals.Successes == 1) != (tc.want == "success") {
				t.Fatal(report.Totals, err)
			}
		})
	}
}

func TestWaitlistRecheckOnlyReadsAccess(t *testing.T) {
	var reads, sends, confirms, creates, terms atomic.Int32
	s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			sends.Add(1)
		case "/api/auth/native/confirm-otp":
			confirms.Add(1)
		case "/api/auth/native/register-completion":
			creates.Add(1)
		case "/api/hatch/accept-tos":
			terms.Add(1)
		case "/access":
			switch reads.Add(1) {
			case 2:
				w.Header().Add("Set-Cookie", "review=fixture; Path=/")
				io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"isTosAccepted":true}}`)
				return true
			case 3:
				if r.Method != http.MethodGet || !strings.Contains(r.Header.Get("Cookie"), "review=fixture") {
					t.Error("recheck did not keep the session")
				}
			}
		}
		return false
	})
	view, row := awaitRegistration(t, s, StartInput{})
	if view.RegistrationResult != "success" || row.AccountID == 0 || reads.Load() != 3 ||
		sends.Load() != 1 || confirms.Load() != 1 || creates.Load() != 1 || terms.Load() != 1 {
		t.Fatal("registration was replayed or access was not rechecked", view.RegistrationResult, reads.Load())
	}
	report, err := s.RegistrationStats(t.Context())
	if err != nil || report.Totals.Total != 1 || report.Totals.Successes != 1 {
		t.Fatal(report.Totals, err)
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

func TestStartFailureDetailsStaySafe(t *testing.T) {
	for _, tc := range []struct {
		path, code, statusText string
		status                 int
		batch                  bool
	}{
		{"/", "muse_home_failed", "HTTP 403", 403, false},
		{"/api/auth/native/restart", "muse_restart_failed", "HTTP 503", 503, true},
		{"/api/auth/native/restart", "muse_restart_invalid", "", 201, false},
		{"/api/auth/native/send-otp", "muse_send_otp_failed", "HTTP 429", 429, false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != tc.path {
					return false
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, `{"error":"upstream_error_4099","cookie":"private-marker"}`)
				return true
			})
			var output bytes.Buffer
			s.logger = slog.New(slog.NewTextHandler(&output, nil))
			ctx := t.Context()
			var message string
			if tc.batch {
				batch, err := s.StartBatch(ctx, 1, BatchInput{UsePool: true})
				if err != nil {
					t.Fatal(err)
				}
				item := waitBatch(t, s, batch.ID).Items[0]
				if item.ErrorCode != tc.code || item.Upstream == nil || item.Upstream.Status != tc.status {
					t.Fatal(item.ErrorCode)
				}
				message = item.ErrorMessage
			} else {
				_, err := s.Start(ctx, 1, StartInput{})
				var failure *StartFailure
				if !errors.As(err, &failure) || failure.code != tc.code {
					t.Fatal("missing classified startup error")
				}
				if reply := failure.Details().Upstream; reply.HTTPStatus() != tc.status || !strings.Contains(reply.Body, "upstream_error_4099") || strings.Contains(reply.Body, "private-marker") {
					t.Fatal("missing status or unsafe startup diagnostic")
				}
				message = err.Error()
			}
			if !strings.Contains(message, errorMessages[tc.code]) || !strings.Contains(message, tc.statusText) || tc.statusText == "" && strings.Contains(message, "HTTP") {
				t.Fatal("missing or synthetic HTTP status")
			}
			page, err := s.Records(ctx, 1, "failed", 1, 10)
			if err != nil || len(page.Items) != 1 || page.Items[0].ErrorMessage != message {
				t.Fatal("list lost the cause", err)
			}
			row, err := s.Record(ctx, 1, page.Items[0].ID)
			if err != nil || row.LastStep != "start_failed" || row.ErrorCode != tc.code || row.ErrorMessage != message || row.Upstream.HTTPStatus() != tc.status {
				t.Fatal("detail lost the cause", err)
			}
			raw, _ := json.Marshal(row)
			if !strings.Contains(output.String(), tc.code) || !strings.Contains(output.String(), row.ID) ||
				strings.Contains(output.String(), "private-marker") || strings.Contains(output.String(), "@gmail.com") || bytes.Contains(raw, []byte("private-marker")) {
				t.Fatal("unsafe startup diagnostics")
			}
		})
	}
}

func TestSafeStartClassificationAndLegacyFailure(t *testing.T) {
	for err, code := range map[error]string{
		&net.DNSError{Name: "private-marker"}: "muse_dns_failed",
		context.DeadlineExceeded:              "muse_connection_timeout",
		errors.New("private-marker"):          "muse_connection_failed",
	} {
		got := classifyStartFailure(err, false)
		if got.code != code || strings.Contains(got.Error(), "private-marker") || got.upstream != nil {
			t.Fatal("unexpected network diagnostic")
		}
	}
	s := registrationTestService(t, "")
	email, err := s.cipher.Encrypt("fixture@example.test")
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"", "private-marker"} {
		row, err := s.recordView(account.MuseRegistrationRecord{EncryptedEmail: email, Status: "failed", LastStep: "start_failed", ErrorCode: code})
		if err != nil || row.ErrorCode != "" || !strings.Contains(row.ErrorMessage, "未保存") {
			t.Fatal("unexpected legacy cause", err)
		}
	}
}

func TestNoSentEventWithoutConfirmedDelivery(t *testing.T) {
	for i, raw := range []string{"<html>error</html>", `{}`, `{"success":false,"flow":"register"}`, `{"registration_state":"error","flow":"register"}`, `{"flow":"login","has_muse_account":false}`} {
		s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/api/auth/native/send-otp" {
				return false
			}
			io.WriteString(w, raw)
			return true
		})
		ctx := t.Context()
		if _, err := s.Start(ctx, 1, StartInput{}); err == nil {
			t.Fatal("accepted invalid response", i)
		}
		status, code := "failed", "muse_send_otp_failed"
		if i == 2 {
			status, code = "blocked", "muse_dispatch_rejected"
		}
		page, err := s.Records(ctx, 1, status, 1, 1)
		if err != nil || page.Total != 1 {
			t.Fatal("failed record missing", i, err)
		}
		row, err := s.Record(ctx, 1, page.Items[0].ID)
		if err != nil || row.ErrorMessage != errorMessages[code] {
			t.Fatal("missing failure", i, err)
		}
		for _, ev := range row.Timeline {
			if ev.Step == "otp_sent" || ev.Step == "waiting" {
				t.Fatal("invalid progress", i)
			}
		}
	}
}

func TestLoginRejectsUnconfirmedCredentialReplacement(t *testing.T) {
	for _, tc := range []struct {
		name, path  string
		status      int
		reply, want string
	}{
		{"control", "", 0, "", ""},
		{"saved account", "", 0, "", ""},
		{"malformed confirmation", "/api/auth/native/confirm-otp", 200, "<html>error</html>", "muse_confirm_unexpected"},
		{"invalid response", "/api/auth/native/confirm-otp", 200, `{"success":false,"auth_meta_session":{"frl_access_token":"fixture"}}`, "muse_confirm_unexpected"},
		{"unknown account", "/api/auth/native/confirm-otp", 200, `{"registration_state":"completion_required"}`, "account_not_found"},
		{"unknown access", "/access", 503, "", "muse_login_access_failed"},
		{"no page decision", "/access", 200, "<html>loading</html>", ""},
		{"empty access page", "/access", 200, "", ""},
		{"workspace mismatch", "/api/session", 200, `{"status":"assigned","vm_id":"other","vm_name":"other","endpoint_url":"wss://other.example"}`, "identity_mismatch"},
		{"workspace disabled", "/api/session", 200, `{"status":"assigned","vm_id":"vm-test","vm_name":"vm-test","endpoint_url":"wss://vm-test.example","vm_state":"disabled"}`, "muse_login_session_failed"},
		{"no page or workspace", "/api/session", 403, `{"reason":"activation"}`, "muse_login_session_failed"},
		{"access denied", "/access", 403, "<html>denied</html>", "muse_login_access_failed"},
		{"partial decision", "/access", 200, `<html>{"status":{"hasHatchAccess":false}}</html>`, "muse_login_access_failed"},
		{"conflicting decision", "/access", 200, `<html>{"resolvedDestination":"main_app","status":{"hasHatchAccess":true}} {"resolvedDestination":"waitlist","status":{"hasHatchAccess":false}}</html>`, "muse_login_access_failed"},
		{"waiting", "/access", 200, `{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false}}`, ""},
		{"empty workspace", "/api/session", 200, "{}", "muse_login_session_failed"},
		{"rejected workspace", "/api/session", 401, "", "muse_login_session_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var login atomic.Bool
			s, _ := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if !login.Load() {
					return false
				}
				if tc.name == "saved account" {
					switch r.URL.Path {
					case "/api/auth/native/restart":
						w.WriteHeader(201)
						io.WriteString(w, `{"csrf_token":"fixture","saved_accounts":[{"account_cuid":"other","email":"unrelated@example.org"},{"account_cuid":"selected-fixture","email":"selected@gmail.com","frl_account_id":"id"}]}`)
						return true
					case "/api/auth/native/saved-account-otp":
						var body map[string]string
						if json.NewDecoder(r.Body).Decode(&body) != nil || body["account_cuid"] != "selected-fixture" {
							t.Error("incorrect saved account")
						}
						io.WriteString(w, `{"registration_state":"otp_sent","flow":null}`)
						return true
					case "/api/auth/native/send-otp", "/bootstrap":
						t.Error("unexpected login route")
					}
				}
				if (tc.name == "no page or workspace" || tc.name == "workspace mismatch" || tc.name == "workspace disabled") && r.URL.Path == "/access" {
					io.WriteString(w, "<html>loading</html>")
					return true
				}
				if r.URL.Path == tc.path {
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.reply)
					return true
				}
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					io.WriteString(w, `{"flow":"login","has_muse_account":true}`)
				case "/api/auth/native/confirm-otp":
					w.Header().Add("Set-Cookie", "hatch_sess=fixture-2; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
				case "/api/hatch/vm/wake", "/api/hatch/accept-tos", "/api/auth/native/register-completion":
					t.Error("unexpected login side effect")
				default:
					return false
				}
				return true
			}, false)
			ctx := t.Context()
			_, row := awaitRegistration(t, s, StartInput{})
			before, _, err := s.accounts.GetCredentialState(ctx, row.AccountID)
			if err != nil {
				t.Fatal(err)
			}
			login.Store(true)
			start, err := s.StartLogin(ctx, 1, LoginInput{AccountID: row.AccountID, EmailProvider: "manual", SavedAccount: tc.name == "saved account"})
			if err != nil {
				t.Fatal(err)
			}
			v, err := s.SubmitOTP(ctx, start.SessionID, 1, "123456")
			if err != nil || v.ErrorCode != tc.want || (v.State == "done") != (tc.want == "") {
				t.Fatal(v.State, v.ErrorCode, err)
			}
			after, _, err := s.accounts.GetCredentialState(ctx, row.AccountID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "no page or workspace" && (v.Upstream == nil || v.Upstream.Status != 403 || v.Upstream.Source != "GET /api/session") {
				t.Fatal("lost workspace rejection")
			}
			if tc.name == "waiting" && (v.RegistrationResult != "waitlist" || v.Result != nil) {
				t.Fatal(v)
			}
			if (tc.want != "" || tc.name == "waiting") && (before.EncryptedAccessToken != after.EncryptedAccessToken || before.EncryptedRefreshToken != after.EncryptedRefreshToken || before.EncryptedState != after.EncryptedState) {
				t.Fatal("replaced unverified credentials")
			}
			if tc.want == "" && tc.name != "waiting" && before.EncryptedAccessToken == after.EncryptedAccessToken {
				t.Fatal("verified login not saved")
			}
		})
	}
}

func TestManualHandoffAfterMailboxFailure(t *testing.T) {
	for _, batch := range []bool{false, true} {
		name := "single"
		if batch {
			name = "batch"
		}
		t.Run(name, func(t *testing.T) {
			s, _ := registrationFlowFixture(t, "main_app")
			original := http.DefaultTransport
			var reads atomic.Int32
			http.DefaultTransport = gmailTransport(func(req *http.Request) (*http.Response, error) {
				if reads.Add(1) == 1 {
					return original.RoundTrip(req)
				}
				return &http.Response{StatusCode: 401, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})
			t.Cleanup(func() { http.DefaultTransport = original })
			ctx := t.Context()
			var id, batchID string
			if batch {
				b, err := s.StartBatch(ctx, 1, BatchInput{UsePool: true})
				if err != nil {
					t.Fatal(err)
				}
				id, batchID = b.Items[0].SessionID, b.ID
			} else {
				first, err := s.Start(ctx, 1, StartInput{})
				if err != nil {
					t.Fatal(err)
				}
				id = first.SessionID
			}
			deadline := time.Now().Add(4 * time.Second)
			var manual bool
			for time.Now().Before(deadline) {
				v, err := s.Get(ctx, id, 1)
				if err == nil && v.State == "awaiting_otp" && v.ManualFallback {
					if v.ManualReason != manualReasons["authorization_failed"] || v.Upstream != nil {
						t.Fatal("mailbox handoff lost reason or showed an unrelated response")
					}
					if batch {
						b, e := s.GetBatch(ctx, 1, batchID)
						if e != nil {
							t.Fatal(e)
						}
						if b.Items[0].State != "awaiting_otp" {
							time.Sleep(10 * time.Millisecond)
							continue
						}
					}
					manual = true
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !manual {
				t.Fatal("failed to hand off")
			}
			report, err := s.RegistrationStats(ctx)
			if err != nil || report.Totals.Total != 0 {
				t.Fatal("manual handoff was counted as a failure")
			}
			if _, err := s.executeCommand(ctx, id, 1, sessionCommand{action: submitCode, value: "000000", automatic: true}); !errors.Is(err, ErrSessionDone) {
				t.Fatal("stale worker won")
			}
			if _, err := s.SubmitOTP(ctx, id, 2, "000000"); !errors.Is(err, ErrSessionForbidden) {
				t.Fatal("foreign submit")
			}
			if err := s.reserveStart(ctx); err == nil {
				t.Fatal("manual handoff lost capacity slot")
			}
			done, err := s.SubmitOTP(ctx, id, 1, "123456")
			if err != nil || done.State != "done" || done.ManualFallback {
				t.Fatal(done.State, done.ErrorCode, err)
			}
			if batch && waitBatch(t, s, batchID).Succeeded != 1 {
				t.Fatal("batch did not finish")
			}
			row, err := s.Record(ctx, 1, id)
			if err != nil || row.Status != "success" || !slices.ContainsFunc(row.Timeline, func(ev account.MuseRecordEvent) bool {
				return ev.Step == "manual_required" && ev.Reason == manualReasons["authorization_failed"]
			}) {
				t.Fatal("invalid timeline", err)
			}
		})
	}
}

func TestOldDispatchReceiptIsExplainedWithoutReopening(t *testing.T) {
	s := registrationTestService(t, "")
	const old = "muse_send_otp_failed"
	reply := &register.UpstreamResponse{Status: 201, Format: "json", Source: "POST /api/auth/native/send-otp", Body: loginDispatchWithoutMuse}
	p := &sessionPayload{Kind: "register", Status: "failed", Reg: &register.RegistrationState{}, ErrorCode: old, Upstream: reply, Startup: &StartupTiming{StartedAt: 100, FinishedAt: 200}}
	v := s.view(account.AuthSession{}, p)
	if v.State != "failed" || len(v.Actions) != 0 || v.ErrorCode != interruptedDispatch || !v.Startup.Sent || v.Startup.DispatchPending || v.AccountID != 0 {
		t.Fatal("history should show the receipt and leave the session closed", v.State, v.ErrorCode, v.Startup)
	}
	email, err := s.cipher.Encrypt("fixture@example.test")
	if err != nil {
		t.Fatal(err)
	}
	row := account.MuseRegistrationRecord{Status: "failed", Result: "failed", EncryptedEmail: email, UpstreamStatus: 201, ErrorCode: old, EncryptedUpstream: s.sealUpstream(reply)}
	detail, err := s.recordView(row)
	if err != nil || detail.Status != "failed" || detail.Result != "failed" || detail.ErrorCode != v.ErrorCode || detail.ErrorMessage != v.ErrorMessage || detail.Upstream == nil || detail.Upstream.Body != reply.Body {
		t.Fatal("history detail did not match the saved receipt", err, detail.ErrorCode)
	}
	item := &batchItem{State: "failed", RegistrationResult: "failed", ErrorCode: old, Upstream: reply}
	batch := s.batchView(&batchTask{Items: []*batchItem{item}})
	if batch.Failed != 1 || batch.Items[0].ErrorCode != v.ErrorCode || item.ErrorCode != old || p.ErrorCode != old || p.Startup.Sent {
		t.Fatal("read projection changed a saved result")
	}
	for _, other := range []*register.UpstreamResponse{
		nil,
		{Status: 201, Format: "json", Body: `{"flow":"login"}`},
		{Status: 201, Format: "json", Body: `{"registration_state":"otp_sent","otp_sent":false}`},
		{Status: 201, Format: "json", Body: `{"registration_state":"otp_sent","error":{"code":"DENIED"}}`},
		{Status: 201, Format: "json", Source: "POST /api/auth/native/confirm-otp", Body: loginDispatchWithoutMuse},
		{Status: 429, Format: "json", Body: loginDispatchWithoutMuse},
	} {
		if receiptCode(old, other) != old {
			t.Fatal("reclassified unconfirmed delivery")
		}
	}
}

func TestLegacySetupFailureIdentifiesStoredStep(t *testing.T) {
	s := registrationTestService(t, "")
	reply := &register.UpstreamResponse{Status: 200, Format: "json", Source: "GET /api/session", Body: `{"status":"unavailable","vm_resolution_issue":{"kind":"retryable"}}`}
	p := &sessionPayload{Kind: "register", Status: "failed", Reg: &register.RegistrationState{}, ErrorCode: "muse_workspace_retryable", Upstream: reply,
		Events: []sessionEvent{{State: "workspace_rechecking"}, {State: "loading_terms"}, {State: "failed"}}}
	v := s.view(account.AuthSession{}, p)
	email, err := s.cipher.Encrypt("fixture@example.test")
	if err != nil {
		t.Fatal(err)
	}
	row := account.MuseRegistrationRecord{Status: "failed", Result: "failed", EncryptedEmail: email, UpstreamStatus: 200, ErrorCode: p.ErrorCode, EncryptedUpstream: s.sealUpstream(reply), Timeline: `[{"step":"workspace_rechecking"},{"step":"loading_terms"},{"step":"failed"}]`}
	detail, err := s.recordView(row)
	if err != nil || detail.ErrorMessage != v.ErrorMessage || !strings.Contains(v.ErrorMessage, "未保存条款页回执") ||
		detail.Status != "failed" || detail.Upstream == nil || *detail.Upstream != *reply || len(v.Actions) != 0 || v.ErrorCode != p.ErrorCode {
		t.Fatal("incorrect historical attribution", err, detail.ErrorMessage, v.ErrorMessage)
	}
	p.Events[1].State = "workspace_initializing"
	if v = s.view(account.AuthSession{}, p); v.ErrorMessage != failureMessage(p.ErrorCode, 200) {
		t.Error("rewrote a real workspace failure")
	}
}
