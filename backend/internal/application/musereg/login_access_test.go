package musereg

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// The browser can already reach /access via the account-selection
// redirect. Hitting it again may return only a shell, losing the decision.
func TestLoginLandingAccess(t *testing.T) {
	const waiting = `<html><script>self.__next_f.push([1,"q:{\"resolvedDestination\":\"waitlist\",\"status\":{\"hasHatchAccess\":false,\"isTosAccepted\":false,\"ccvStatus\":\"ccv_required\"}}"])</script></html>`
	const shell = `<html><script>self.__next_f.push([1,"q:{}"])</script></html>`
	const active = `<script type="application/json">{"resolvedDestination":"main_app","status":{"hasHatchAccess":true}}</script>`
	const phone = `<script type="application/json">{"resolvedDestination":"checkpoint","status":{"checkpointType":"phone_verification"}}</script>`
	for _, tc := range []struct {
		name, landing, first, followup, result, kind, source string
		access, workspace                                    int32
	}{
		{"already at access", "/access", waiting, shell, "waitlist", "ccv", "GET /access", 1, 0},
		{"home decision", "/", active, shell, "success", "", "GET /", 0, 1},
		{"standalone JSON alongside RSC", "/access", shell + phone, active, "checkpoint", "phone", "GET /access", 1, 0},
		{"initial shell", "/access", shell, waiting, "waitlist", "ccv", "GET /access", 2, 0},
		{"no page decision", "/access", shell, shell, "success", "", "GET /api/session", 2, 1},
		{"unrelated callback", "/other", active, waiting, "waitlist", "ccv", "GET /access", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var boot, picks, access, work atomic.Int32
			s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					w.WriteHeader(201)
					io.WriteString(w, loginDispatchWithoutMuse)
				case "/api/auth/native/confirm-otp":
					io.WriteString(w, selectionReply)
				case "/api/auth/native/select-account":
					picks.Add(1)
					w.Header().Set("Set-Cookie", "hatch_sess=fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
				case "/bootstrap":
					boot.Add(1)
					http.Redirect(w, r, "/callback", 302)
				case "/callback":
					http.Redirect(w, r, "/", 302)
				case "/":
					if boot.Load() == 0 {
						return false
					}
					if tc.landing != "/" {
						http.Redirect(w, r, tc.landing, 307)
						return true
					}
					w.Header().Set("Content-Type", "text/html")
					io.WriteString(w, tc.first)
				case "/other":
					io.WriteString(w, tc.first)
				case "/access":
					w.Header().Set("Content-Type", "text/html")
					if access.Add(1) == 1 && tc.landing == "/access" {
						io.WriteString(w, tc.first)
					} else {
						io.WriteString(w, tc.followup)
					}
				case "/api/session":
					work.Add(1)
					return false
				case "/api/auth/native/restart":
					return false
				default:
					t.Error("unexpected operation during review", r.URL.Path)
					w.WriteHeader(400)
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
			v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return terminal(v.State) || v.State == "awaiting_account_selection" })
			if !terminal(v.State) || len(v.MetaAccounts) != 0 || !strings.Contains(strings.Join(v.Logs, " "), "唯一可用的 Meta 账号") {
				t.Fatal("expected automatic selection in an approved review", v.State, v.ErrorCode)
			}
			row, err := s.Record(ctx, 1, v.SessionID)
			if err != nil || v.State != "done" || row.Status != tc.result || row.VerificationKind != tc.kind || v.RegistrationResult != tc.result {
				t.Fatal(err, v.State, v.ErrorCode, row.Status, row.VerificationKind)
			}
			if picks.Load() != 1 || boot.Load() != 1 || access.Load() != tc.access || work.Load() != tc.workspace || changes.Load() != 0 || v.NextSessionID != "" || (v.AccountID != 0) != (tc.result == "success") {
				t.Fatal("incorrect request count or account change", picks.Load(), boot.Load(), access.Load(), work.Load(), changes.Load())
			}
			again, err := s.Get(ctx, v.SessionID, 1)
			if err != nil || row.Upstream == nil || row.Upstream.Source != tc.source || row.Upstream.Extracted != (tc.source != "GET /api/session") || v.Upstream == nil || again.Upstream == nil || *v.Upstream != *row.Upstream || *again.Upstream != *row.Upstream {
				t.Fatal("incorrect decision receipt", err)
			}
			if tc.source == "GET /api/session" {
				if !strings.Contains(row.Upstream.Body, "assigned") || !strings.Contains(strings.Join(again.Logs, " "), "已验证工作区会话") {
					t.Fatal("missing workspace evidence")
				}
				var steps []string
				for _, e := range row.Timeline {
					steps = append(steps, e.Step)
				}
				if !strings.Contains(strings.Join(steps, " "), "auto_selecting_account access_unavailable session_ready") {
					t.Fatal("missing fallback in history", steps)
				}
			}
		})
	}
}
