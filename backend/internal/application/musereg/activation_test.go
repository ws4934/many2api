package musereg

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// A newly created Meta account can reach its first Muse setup on a later,
// explicitly approved login. Nothing here should repeat the registration.
func TestLoginInitialization(t *testing.T) {
	const disclosure = `<html><script>self.__next_f.push([1,"p:{\"disclosureText\":\"fixture terms\",\"disclosureVersion\":\"current_v2\"}"])</script></html>`
	const pending = `{"resolvedDestination":"activation","status":{"isTosAccepted":false,"hasHatchAccess":true,"ccvStatus":"not_required"}}`
	const granted = `{"resolvedDestination":"main_app","status":{"isTosAccepted":true,"hasHatchAccess":true}}`
	const unavailable = `{"status":"unavailable","vm_resolution_issue":{"kind":"retryable"}}`
	for _, tc := range []struct {
		name, result, code string
		terms, wakes       int32
	}{
		{"pending", "success", "", 1, 1},
		{"pre-activation waitlist", "waitlist", "", 0, 0},
		{"onboarding redirect", "success", "", 1, 1},
		{"initial disclosure waitlisted", "waitlist", "", 0, 0},
		{"initial disclosure verification", "checkpoint", "", 0, 0},
		{"empty access then retryable", "failed", "muse_workspace_retryable", 0, 0},
		{"required ROW disclosure", "success", "", 1, 1},
		{"missing workspace", "failed", "muse_workspace_missing", 0, 0},
		{"empty after terms", "success", "", 1, 1},
		{"ordinary disclosure shell", "success", "", 0, 0},
		{"retry recovered", "success", "", 0, 0},
		{"disclosure shows waitlist", "waitlist", "", 0, 0},
		{"disclosure shows verification", "checkpoint", "", 0, 0},
		{"disclosure redirects to active", "success", "", 0, 0},
		{"disclosure redirects to setup", "success", "", 0, 1},
		{"disclosure redirects to terms", "success", "", 1, 1},
		{"explicit unavailable", "failed", "muse_workspace_unavailable", 0, 0},
		{"already active", "success", "", 0, 0},
		{"accepted needs setup", "success", "", 0, 1},
		{"setup after terms", "success", "", 1, 1},
		{"gated", "waitlist", "", 0, 0},
		{"verification", "checkpoint", "", 0, 0},
		{"incomplete disclosure", "success", "", 1, 1},
		{"terms query HTTP error", "success", "", 1, 1},
		{"terms query unexpected redirect", "success", "", 1, 1},
		{"terms query incomplete", "success", "", 1, 1},
		{"rejected terms", "failed", "muse_accept_tos_failed", 1, 0},
		{"unchanged terms", "failed", "muse_accept_tos_failed", 1, 0},
		{"waitlisted after terms", "waitlist", "", 1, 0},
		{"denied after terms", "failed", "muse_access_failed", 1, 0},
		{"failed wake", "failed", "muse_session_failed", 1, 1},
		{"still unavailable", "failed", "muse_workspace_retryable", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var confirms, picks, disclosures, terms, shares, wakes, tokens, lookups atomic.Int32
			s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					w.WriteHeader(201)
					io.WriteString(w, loginDispatchWithoutMuse)
				case "/api/auth/native/confirm-otp":
					confirms.Add(1)
					io.WriteString(w, selectionReply)
				case "/api/auth/native/select-account":
					picks.Add(1)
					w.Header().Set("Set-Cookie", "hatch_sess=fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
				case "/bootstrap":
					if tc.name == "onboarding redirect" || strings.HasPrefix(tc.name, "initial disclosure ") {
						http.Redirect(w, r, "/access/disclosure", 302)
					} else {
						io.WriteString(w, "<html>login</html>")
					}
				case "/access/disclosure":
					disclosures.Add(1)
					switch tc.name {
					case "initial disclosure waitlisted":
						io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false,"isTosAccepted":false}}`)
						return true
					case "initial disclosure verification":
						io.WriteString(w, `{"resolvedDestination":"checkpoint","status":{"checkpointType":"phone_verification"}}`)
						return true
					case "required ROW disclosure", "ordinary disclosure shell":
						io.WriteString(w, `<html><script>self.__next_f.push([1,"0:{\"pageCategory\":\"onboarding\",\"pagePath\":\"/access/disclosure\"}"])</script></html>`)
						return true
					case "terms query HTTP error":
						w.WriteHeader(503)
						io.WriteString(w, `{"error":{"code":"TEMPORARY","message":"Unavailable"}}`)
						return true
					case "terms query unexpected redirect":
						http.Redirect(w, r, "/access/connections-agreement", 302)
						return true
					case "terms query incomplete":
						io.WriteString(w, `{"disclosureVersion":"different_version"}`)
						return true
					}
					if strings.HasPrefix(tc.name, "disclosure ") {
						http.Redirect(w, r, "/access", http.StatusFound)
					} else if tc.name == "incomplete disclosure" {
						io.WriteString(w, `{"disclosureVersion":"current_v2"}`)
					} else {
						io.WriteString(w, disclosure)
					}
				case "/access/connections-agreement":
					io.WriteString(w, "<html>separate agreement</html>")
				case "/access":
					if tc.name == "ordinary disclosure shell" {
						http.Redirect(w, r, "/access/disclosure", 302)
						return true
					}
					if strings.HasPrefix(tc.name, "disclosure ") {
						switch {
						case disclosures.Load() == 0:
							io.WriteString(w, pending)
						case tc.name == "disclosure shows waitlist":
							io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false,"isTosAccepted":false}}`)
						case tc.name == "disclosure shows verification":
							io.WriteString(w, `{"resolvedDestination":"checkpoint","status":{"checkpointType":"phone_verification"}}`)
						case tc.name == "disclosure redirects to terms" && terms.Load() == 0:
							io.WriteString(w, `{"resolvedDestination":"activation","status":{"hasHatchAccess":true,"isTosAccepted":false},"disclosureVersion":"current_v2","disclosureText":"fixture terms"}`)
						case tc.name == "disclosure redirects to setup":
							io.WriteString(w, `{"resolvedDestination":"activation","status":{"hasHatchAccess":true,"isTosAccepted":true,"hasCompletedActivation":false}}`)
						default:
							io.WriteString(w, granted)
						}
						return true
					}
					if terms.Load() > 0 {
						switch tc.name {
						case "setup after terms":
							io.WriteString(w, `{"resolvedDestination":"activation","status":{"hasHatchAccess":true,"isTosAccepted":true,"hasCompletedActivation":false}}`)
						case "unchanged terms":
							io.WriteString(w, pending)
						case "waitlisted after terms":
							io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false,"isTosAccepted":true}}`)
						case "denied after terms":
							w.WriteHeader(403)
						case "empty after terms":
							io.WriteString(w, "<html>loading</html>")
						default:
							io.WriteString(w, granted)
						}
						return true
					}
					switch tc.name {
					case "empty access then retryable", "retry recovered", "missing workspace", "explicit unavailable":
						io.WriteString(w, "<html>loading</html>")
					case "pre-activation waitlist":
						io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"waitlistStatus":"waitlisted","hasHatchAccess":true,"isTosAccepted":false,"ccvStatus":"not_required"}}`)
					case "accepted needs setup":
						io.WriteString(w, `{"resolvedDestination":"activation","status":{"hasHatchAccess":true,"isTosAccepted":true,"hasCompletedActivation":false}}`)
					case "already active":
						io.WriteString(w, granted)
					case "gated":
						io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false,"isTosAccepted":false,"isGeoGated":true,"ccvStatus":"ccv_required"}}`)
					case "verification":
						io.WriteString(w, `{"resolvedDestination":"activation","status":{"checkpointType":"phone_verification","isTosAccepted":false}}`)
					default:
						io.WriteString(w, pending)
					}
				case "/api/hatch/accept-tos":
					var submitted map[string]any
					if terms.Add(1) != 1 || r.Method != "POST" || json.NewDecoder(r.Body).Decode(&submitted) != nil {
						t.Error("invalid or repeated confirmation")
					}
					if tc.name == "required ROW disclosure" {
						if submitted["disclosure_version"] != "HATCH_ROW_v0" || submitted["nux_type"] != "ROW" || submitted["entry_point"] != "web_onboarding_flow" || submitted["saw_meta_ai_tos"] != false || submitted["disclosure_text"] != "继续即表示你同意 Muse 条款和 Meta 的 AI 条款，其中包含与你的权利和责任相关的重要信息。请阅读 Muse 隐私政策，详细了解 Muse 如何保护用户隐私。" {
							t.Error("not the captured ROW offer")
						}
					} else if tc.name == "incomplete disclosure" || tc.name == "terms query incomplete" || tc.name == "terms query HTTP error" || tc.name == "terms query unexpected redirect" {
						if submitted["disclosure_version"] != "HATCH_ROW_v0" || submitted["disclosure_text"] == "" {
							t.Error("did not use static ROW fallback")
						}
					} else if submitted["disclosure_version"] != "current_v2" || submitted["disclosure_text"] != "fixture terms" {
						t.Error("did not use current terms")
					}
					if tc.name == "rejected terms" {
						io.WriteString(w, `{"success":false}`)
					} else {
						io.WriteString(w, `{"success":true}`)
					}
				case "/api/hatch/stateful-sharing":
					if terms.Load() != 1 && tc.name != "accepted needs setup" && tc.name != "disclosure redirects to setup" {
						t.Error("initialized before acceptance")
					}
					shares.Add(1)
					return false
				case "/api/session":
					read := lookups.Add(1)
					if tc.name == "explicit unavailable" {
						io.WriteString(w, `{"status":"unavailable","vm_resolution_issue":{"kind":"explicit_unavailable"}}`)
						return true
					}
					if tc.name == "empty access then retryable" || (tc.name == "retry recovered" && read == 1) || tc.name == "still unavailable" {
						io.WriteString(w, unavailable)
						return true
					}
					if tc.name == "missing workspace" {
						io.WriteString(w, `{"status":"none"}`)
						return true
					}
					return false
				case "/api/hatch/vm/wake":
					wakes.Add(1)
					if tc.name == "failed wake" {
						w.WriteHeader(503)
						return true
					}
					return false
				case "/api/hatch/token":
					tokens.Add(1)
					return false
				case "/", "/api/auth/native/restart":
					return false
				default:
					t.Error("unexpected request", r.URL.Path)
					w.WriteHeader(400)
				}
				return true
			})
			v, err := s.StartLogin(ctx, 1, LoginInput{Email: "demo@example.org", EmailProvider: "manual"})
			if err != nil {
				t.Fatal(err)
			}
			v, err = s.SubmitOTP(ctx, v.SessionID, 1, "123456")
			if err != nil {
				t.Fatal(err)
			}
			row, err := s.Record(ctx, 1, v.SessionID)
			if err != nil || row.Status != tc.result || v.ErrorCode != tc.code || v.RegistrationResult != tc.result || (v.AccountID != 0) != (tc.result == "success") {
				t.Fatal("unexpected login result", v.State, row.Status, v.ErrorCode, err)
			}
			if confirms.Load() != 1 || picks.Load() != 1 || terms.Load() != tc.terms || disclosures.Load() > 1 || wakes.Load() != tc.wakes || changes.Load() != 0 || v.NextSessionID != "" {
				t.Fatal("unexpected side effects", confirms.Load(), picks.Load(), terms.Load(), disclosures.Load(), wakes.Load(), changes.Load())
			}
			if tc.result == "success" && (shares.Load() != tc.wakes || tokens.Load() != tc.wakes) {
				t.Fatal("incomplete initialization")
			}
			if tc.name == "required ROW disclosure" && (lookups.Load() != 2 || !strings.Contains(strings.Join(v.Logs, " "), "HATCH_ROW_v0")) {
				t.Error("missing recovery or version event")
			}
			if tc.name == "empty access then retryable" || tc.name == "missing workspace" || tc.name == "retry recovered" {
				if disclosures.Load() != 0 || terms.Load() != 0 || shares.Load() != 0 || wakes.Load() != 0 || tokens.Load() != 0 || row.Upstream == nil || row.Upstream.Source != "GET /api/session" {
					t.Fatal("workspace lookup triggered setup or lost the workspace response")
				}
			}
			if tc.terms == 1 && tc.result == "success" && !strings.Contains(strings.Join(v.Logs, " "), "已确认服务条款") {
				t.Error("missing terms receipt in session progress")
			}
			if strings.HasPrefix(tc.name, "initial disclosure ") && (v.Upstream == nil || row.Upstream == nil || v.Upstream.Source != "GET /access/disclosure" || *row.Upstream != *v.Upstream) {
				t.Fatal("lost onboarding access decision")
			}
			if tc.name == "empty after terms" && (row.Upstream == nil || row.Upstream.Source != "GET /api/session") {
				t.Error("missing final session receipt")
			}
			if strings.HasPrefix(tc.name, "terms query ") && tc.result == "failed" {
				if row.Upstream == nil || v.Upstream == nil || *row.Upstream != *v.Upstream {
					t.Fatal("missing setup response in task or history")
				}
				switch tc.name {
				case "terms query HTTP error":
					if row.Upstream.Source != "GET /access/disclosure" || row.Upstream.Status != 503 || !strings.Contains(row.Upstream.Body, "TEMPORARY") || !strings.Contains(v.ErrorMessage, "503") {
						t.Error("returned an earlier VM lookup instead of the HTTP error")
					}
				case "terms query unexpected redirect":
					if row.Upstream.Source != "GET /access/connections-agreement" || row.Upstream.Format != "html" || row.Upstream.Body != "" {
						t.Error("expected the final document route without the HTML body")
					}
				}
			}
			if tc.name == "rejected terms" && (row.Upstream == nil || row.Upstream.Source != "POST /api/hatch/accept-tos") {
				t.Error("missing failed terms response")
			}
		})
	}
}

func TestFreshRegistrationInitialization(t *testing.T) {
	for _, tc := range []struct {
		name               string
		first, final, code string
		terms, wakes       int32
	}{
		{"empty before", "shell", "granted", "", 1, 1},
		{"empty after", "activation", "shell", "", 1, 1},
		{"empty both", "shell", "shell", "", 1, 1},
		{"disclosure redirect", "disclosure", "granted", "", 1, 1},
		{"terms already accepted", "granted", "granted", "", 0, 1},
		{"no disclosure", "shell", "granted", "", 1, 1},
		{"unconfirmed after terms", "activation", "shell", "muse_workspace_unavailable", 1, 0},
		{"missing after wake", "activation", "shell", "muse_session_failed", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads, terms, wakes, work atomic.Int32
			s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/bootstrap":
					io.WriteString(w, "<html>boot</html>")
				case "/access":
					label := tc.first
					if reads.Add(1) > 1 {
						label = tc.final
					}
					switch label {
					case "shell":
						io.WriteString(w, "<html>loading</html>")
					case "granted":
						io.WriteString(w, `{"resolvedDestination":"main_app","status":{"hasHatchAccess":true,"isTosAccepted":true}}`)
					case "activation":
						io.WriteString(w, `{"resolvedDestination":"activation","status":{"hasHatchAccess":true,"isTosAccepted":false}}`)
					case "disclosure":
						http.Redirect(w, r, "/access/disclosure", 307)
					}
				case "/access/disclosure":
					if tc.name == "no disclosure" {
						io.WriteString(w, "<html>loading</html>")
					} else {
						io.WriteString(w, `{"disclosureText":"current terms","disclosureVersion":"web_2"}`)
					}
				case "/api/hatch/accept-tos":
					terms.Add(1)
					return false
				case "/api/session":
					n := work.Add(1)
					if tc.name == "unconfirmed after terms" {
						io.WriteString(w, `{"status":"unavailable","vm_resolution_issue":{"kind":"explicit_unavailable"}}`)
						return true
					}
					if tc.name == "missing after wake" && n > 1 {
						io.WriteString(w, `{}`)
						return true
					}
					return false
				case "/api/hatch/vm/wake":
					wakes.Add(1)
					return false
				default:
					return false
				}
				return true
			})
			v, row := awaitRegistration(t, s, StartInput{})
			if v.ErrorCode != tc.code || (row.Status == "success") != (tc.code == "") || (v.AccountID > 0) != (tc.code == "") || terms.Load() != tc.terms || wakes.Load() != tc.wakes || changes.Load() != 0 {
				t.Fatal("unexpected setup", v.ErrorCode, row.Status, terms.Load(), wakes.Load())
			}
			if tc.code == "" && tc.final == "shell" && (v.Upstream == nil || v.Upstream.Source != "GET /api/session" || row.Upstream == nil || *v.Upstream != *row.Upstream) {
				t.Fatal("missing final workspace proof")
			}
		})
	}
}

// Reproduce the two-task sequence: account creation completed upstream,
// the first page was missing, and a later review explicitly requested setup.
func TestGmailReviewResumesInterruptedSetup(t *testing.T) {
	ctx := t.Context()
	var review atomic.Bool
	var creates, confirms, picks, terms, wakes atomic.Int32
	s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/auth/native/register-completion":
			creates.Add(1)
		case "/api/auth/native/send-otp":
			if review.Load() {
				w.WriteHeader(201)
				io.WriteString(w, loginDispatchWithoutMuse)
				return true
			}
		case "/api/auth/native/confirm-otp":
			confirms.Add(1)
			if review.Load() {
				io.WriteString(w, selectionReply)
				return true
			}
		case "/api/auth/native/select-account":
			picks.Add(1)
			w.Header().Set("Set-Cookie", "hatch_sess=fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
			return true
		case "/bootstrap", "/access":
			if terms.Load() == 0 {
				if review.Load() && r.URL.Path == "/access" {
					io.WriteString(w, `{"resolvedDestination":"activation","status":{"isTosAccepted":false,"hasHatchAccess":true}}`)
				} else {
					io.WriteString(w, "<html>loading</html>")
				}
				return true
			}
		case "/access/disclosure":
			if review.Load() {
				io.WriteString(w, `{"disclosureText":"current terms","disclosureVersion":"new_v2"}`)
			} else {
				io.WriteString(w, "<html>loading</html>")
			}
			return true
		case "/api/hatch/accept-tos":
			terms.Add(1)
			if !review.Load() {
				w.WriteHeader(http.StatusForbidden)
				io.WriteString(w, `{"error":"blocked"}`)
				return true
			}
		case "/api/hatch/vm/wake":
			wakes.Add(1)
		}
		return false
	})
	first, _ := awaitRegistration(t, s, StartInput{})
	pool, err := s.ListEmailPool(ctx, "gmail")
	if err != nil || len(pool) != 1 || first.ErrorCode != "muse_accept_tos_failed" || creates.Load() != 1 || terms.Load() != 1 {
		t.Fatal("lost setup precondition", first.ErrorCode, err)
	}
	review.Store(true)
	terms.Store(0)
	mockGmail(t, 200, true)
	done, record := awaitRegistration(t, s, StartInput{ReviewLogin: true, EmailPoolID: pool[0].ID})
	if done.AccountID == 0 || record.Status != "success" || !record.LoginOnly || done.NextSessionID != "" || changes.Load() != 0 || terms.Load() != 1 || wakes.Load() != 1 || creates.Load() != 1 || picks.Load() != 1 || confirms.Load() != 2 {
		t.Fatal("incorrect review", done.State, done.ErrorCode, record.Status, terms.Load(), wakes.Load(), picks.Load())
	}
	var steps []string
	for _, e := range record.Timeline {
		steps = append(steps, e.Step)
	}
	if !strings.Contains(strings.Join(steps, " "), "auto_selecting_account loading_terms accepting_terms terms access_rechecked workspace_initializing session_ready") {
		t.Fatal("missing activation timeline", steps)
	}
	original, err := s.Record(ctx, 1, first.SessionID)
	if err != nil || original.Status != "failed" || original.AccountID != 0 {
		t.Fatal("rewrote the interrupted task", err)
	}
}

// Regression: a successful OTP and an empty access page followed by two
// retryable session reads used to trigger a disclosure GET and terms POST.
func TestGmailReviewDoesNotInferTermsFromWorkspace(t *testing.T) {
	ctx := t.Context()
	var lookups, other atomic.Int32
	s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/", "/api/auth/native/restart":
			return false
		case "/api/auth/native/send-otp":
			w.WriteHeader(201)
			io.WriteString(w, loginDispatchWithoutMuse)
		case "/api/auth/native/confirm-otp":
			io.WriteString(w, selectionReply)
		case "/api/auth/native/select-account":
			w.Header().Set("Set-Cookie", "hatch_sess=fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
		case "/bootstrap", "/access":
			io.WriteString(w, "<html>loading</html>")
		case "/api/session":
			lookups.Add(1)
			io.WriteString(w, `{"status":"unavailable","vm_resolution_issue":{"kind":"retryable"}}`)
		default:
			other.Add(1)
			t.Error("unexpected setup request", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
		return true
	})
	entry, err := s.pool.ClaimRegistrationEmail(ctx, "gmail", 0, "prior")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.pool.SettleReservation(ctx, "prior", "review", 0, "checkpoint"); err != nil {
		t.Fatal(err)
	}
	v, row := awaitRegistration(t, s, StartInput{ReviewLogin: true, EmailPoolID: entry.ID})
	if lookups.Load() != 2 || other.Load() != 0 || changes.Load() != 0 || !row.LoginOnly || v.ErrorCode != "muse_workspace_retryable" ||
		row.Upstream == nil || row.Upstream.Source != "GET /api/session" || v.Result != nil || strings.Contains(strings.Join(v.Logs, " "), "条款") {
		t.Fatal("did not preserve the workspace decision", v.State, v.ErrorCode, lookups.Load(), other.Load())
	}
	assertNoLocalAccount(t, s, row)
}
