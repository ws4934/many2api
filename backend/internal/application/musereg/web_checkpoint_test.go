package musereg

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

const webCheckpointReply = `{"checkpoint_url":"https://auth.meta.com/checkpoints/12345/?source_app_id=67890","detail":"This account must complete a security checkpoint on the web.","status":403,"title":"Checkpoint required","type":"checkpointRequired"}`

// A checkpoint returned by the terms POST is not a failed OTP or an
// invitation to retry. Test both login and a new registration with follow-up.
func TestMetaWebCheckpointStopsSetup(t *testing.T) {
	for _, tc := range []struct {
		path  string
		login bool
	}{
		{"/api/hatch/accept-tos", true},
		{"/api/hatch/accept-tos", false},
		{"/api/auth/save-account", false},
		{"/api/hatch/stateful-sharing", true},
		{"/api/session", true},
		{"/api/hatch/vm/wake", false},
		{"/api/hatch/token", true},
		{"/access", true},
	} {
		t.Run(map[bool]string{true: "login", false: "register"}[tc.login]+tc.path, func(t *testing.T) {
			var blocked, continues, reads atomic.Int32
			s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if blocked.Load() > 0 {
					continues.Add(1)
					w.WriteHeader(http.StatusForbidden)
					return true
				}
				if r.URL.Path == tc.path {
					blocked.Add(1)
					w.Header().Set("Content-Type", "application/problem+json")
					w.WriteHeader(http.StatusForbidden)
					io.WriteString(w, webCheckpointReply)
					return true
				}
				if !tc.login {
					return false
				}
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					w.WriteHeader(201)
					io.WriteString(w, loginDispatchWithoutMuse)
				case "/api/auth/native/confirm-otp":
					io.WriteString(w, selectionReply)
				case "/api/auth/native/select-account":
					w.Header().Set("Set-Cookie", "hatch_sess=fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
				case "/access":
					if tc.path == "/api/session" || tc.path == "/api/hatch/accept-tos" {
						io.WriteString(w, "<html>loading</html>")
						return true
					}
					if reads.Add(1) > 1 {
						return false
					}
					io.WriteString(w, `{"resolvedDestination":"activation","status":{"hasHatchAccess":true,"isTosAccepted":false}}`)
				case "/api/session":
					if tc.path != "/api/hatch/accept-tos" {
						return false
					}
					io.WriteString(w, `{"status":"unavailable","vm_resolution_issue":{"kind":"retryable"}}`)
				case "/access/disclosure":
					io.WriteString(w, `<html><script>self.__next_f.push([1,"0:{\"pageCategory\":\"onboarding\",\"pagePath\":\"/access/disclosure\"}"])</script></html>`)
				default:
					return false
				}
				return true
			})
			ctx := t.Context()
			input := StartInput{AutoRebind: &RebindInput{EmailProvider: "manual", NewEmail: "new@example.org"}}
			if tc.login {
				entry, err := s.pool.ClaimRegistrationEmail(ctx, "gmail", 0, "prior")
				if err != nil {
					t.Fatal(err)
				}
				if err = s.pool.SettleReservation(ctx, "prior", "review", 0, "waitlist"); err != nil {
					t.Fatal(err)
				}
				input = StartInput{ReviewLogin: true, EmailPoolID: entry.ID}
			}
			v, rec := awaitRegistration(t, s, input)
			if v.State != "blocked" || v.RegistrationResult != "checkpoint" || v.ErrorCode != "muse_confirm_challenge" || rec.Status != "checkpoint" || rec.VerificationKind != "web" {
				t.Fatal("wrong checkpoint decision", v.State, v.RegistrationResult, v.ErrorCode, rec.Status, rec.VerificationKind)
			}
			if v.Result != nil || v.AccountID != 0 || rec.AccountID != 0 || len(v.Actions) != 0 || v.NextSessionID != "" || blocked.Load() != 1 || continues.Load() != 0 || changes.Load() != 0 {
				t.Fatal("unexpected follow-up after security check", blocked.Load(), continues.Load(), changes.Load())
			}
			if v.Upstream == nil || rec.Upstream == nil || *v.Upstream != *rec.Upstream || v.Upstream.Status != 403 || !strings.Contains(v.Upstream.Body, "checkpoint_url") ||
				v.Upstream.Verification.Field != "type" || v.Upstream.Verification.Value != "checkpointRequired" || !strings.Contains(strings.Join(v.Logs, " "), "网页安全验证") {
				t.Fatal("missing checkpoint details")
			}
			for _, event := range rec.Timeline {
				if event.Step == "saved" || event.Step == "rebind_pending" || (tc.path == "/api/hatch/accept-tos" && event.Step == "terms") {
					t.Error("reported unconfirmed completion", event.Step)
				}
			}
			page, err := s.Records(ctx, 1, "checkpoint", 1, 10)
			if err != nil || len(page.Items) != 1 || page.Items[0].Upstream != nil || page.Items[0].VerificationKind != "web" {
				t.Fatal("incorrect private record list", err)
			}
			rows, err := s.ListEmailPool(ctx, "gmail")
			if err != nil || len(rows) != 1 || rows[0].LastError != "checkpoint" || !rows[0].CanReview {
				t.Fatal("Gmail review state", err)
			}
			assertNoLocalAccount(t, s, rec)
		})
	}
}

func TestLegacyTermsCheckpointIsReadable(t *testing.T) {
	s := registrationTestService(t, "")
	reply := &register.UpstreamResponse{Source: "POST /api/hatch/accept-tos", Status: 403, Format: "json", Body: webCheckpointReply}
	p := &sessionPayload{Kind: "register", Status: "failed", ErrorCode: "muse_accept_tos_failed", RegistrationResult: "failed", Reg: &register.RegistrationState{}, Upstream: reply, Events: []sessionEvent{{State: "accepting_terms"}, {State: "failed"}}}
	v := s.view(account.AuthSession{}, p)
	if v.State != "blocked" || v.RegistrationResult != "checkpoint" || v.ErrorCode != "muse_confirm_challenge" || v.Upstream.Verification.Kind != "web" || len(v.Actions) > 0 || !strings.Contains(strings.Join(v.Logs, " "), "网页安全验证") {
		t.Fatal("missed stored 403", v.State, v.RegistrationResult, v.ErrorCode)
	}
	email, err := s.cipher.Encrypt("fixture@example.org")
	if err != nil {
		t.Fatal(err)
	}
	row := account.MuseRegistrationRecord{EncryptedEmail: email, Status: "failed", Result: "failed", LoginOnly: true, ErrorCode: "muse_accept_tos_failed", LastStep: "failed", EncryptedUpstream: s.sealUpstream(reply), UpstreamStatus: 403, Timeline: `[{"step":"accepting_terms"},{"step":"failed"}]`}
	if !s.isWebCheckpointReceipt(row.EncryptedUpstream) || s.isWebCheckpointReceipt("") ||
		s.isWebCheckpointReceipt(s.sealUpstream(&register.UpstreamResponse{Status: 403, Format: "json", Source: reply.Source, Verification: register.Verification{Kind: "web"}, Body: `{"type":"permissionDenied"}`})) {
		t.Fatal("incorrect legacy receipt classification")
	}
	rec, err := s.recordView(row)
	if err != nil || rec.Status != "checkpoint" || rec.Result != "checkpoint" || rec.LastStep != "checkpoint" || rec.Timeline[1].Step != "checkpoint" || rec.VerificationKind != "web" || rec.Upstream == nil || rec.Upstream.Body != webCheckpointReply {
		t.Fatal("missed legacy detail", err, rec.Status, rec.VerificationKind)
	}
	if p.ErrorCode != "muse_accept_tos_failed" || p.Status != "failed" || p.RegistrationResult != "failed" {
		t.Error("changed original terminal task")
	}
}
