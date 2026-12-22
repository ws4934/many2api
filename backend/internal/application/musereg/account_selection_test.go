package musereg

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

const selectionReply = `{"accounts":[{"account_id":"0","account_status":"active","profiles":[{"display_name":"Demo User","platform":"abra"}]},{"account_id":"1","account_status":"disabled","profiles":[]}],"registration_state":"account_selection_required","show_muse_transparency":true,"muse_link_transparency":true}`

const multipleSelectionReply = `{"accounts":[{"account_id":"0","account_status":"active","profiles":[{"display_name":"Demo User","platform":"abra"}]},{"account_id":"1","account_status":"disabled"},{"account_id":"2","account_status":"active","profiles":[]}],"registration_state":"account_selection_required"}`

func TestMetaAccountSelection(t *testing.T) {
	for _, scenario := range []string{"waitlist", "checkpoint", "phone", "active", "cancel", "late", "rejected"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			// Even a sole choice needs consent if it first appears after
			// confirming a registration code. Approved logins with multiple
			// candidates must still wait for a specific choice.
			reply, choices, choice := multipleSelectionReply, 2, "0"
			if scenario == "active" {
				choice = "2" // Explicitly pick the second of two active accounts.
			}
			if scenario == "late" {
				reply, choices = selectionReply, 1
			}
			dest := "main_app"
			if scenario == "waitlist" {
				dest = "waitlist"
			}
			var sends, confirms, selects, boots atomic.Int32
			var waterfall string
			s, changes := registrationFixtureWithOverride(t, dest, func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					sends.Add(1)
					waterfall = r.Header.Get("X-Hatch-Waterfall-Id")
					if scenario == "late" {
						return false
					}
					w.WriteHeader(201)
					io.WriteString(w, `{"flow":null,"has_muse_account":true}`)
					return true
				case "/api/auth/native/confirm-otp":
					confirms.Add(1)
					io.WriteString(w, reply)
					return true
				case "/api/auth/native/select-account":
					selects.Add(1)
					var body map[string]any
					if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 3 || body["account_id"] != choice || body["remember_device"] != true || body["security_key_related_origins"] != true || waterfall == "" || r.Header.Get("X-Hatch-Waterfall-Id") != waterfall || r.Header.Get("X-Hatch-CSRF-Token") != "fixture" {
						t.Error("invalid selection or lost original session")
					}
					if scenario == "rejected" {
						io.WriteString(w, `{"success":false}`)
						return true
					}
					w.Header().Add("Set-Cookie", "hatch_sess=fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					io.WriteString(w, `{"redirect_to":"/","auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
					return true
				case "/bootstrap":
					boots.Add(1)
				case "/access":
					if scenario == "phone" {
						io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false,"checkpointType":"phone_verification","isTosAccepted":false}}`)
						return true
					}
					if scenario == "checkpoint" {
						w.Header().Set("Content-Type", "text/html")
						w.Header().Set("X-Request-Id", "access-request")
						io.WriteString(w, `<!doctype html><html><p>not-saved</p><script>self.__next_f.push([1,"q:{\"resolvedDestination\":\"checkpoint\",\"status\":{\"hasHatchAccess\":false,\"ccvStatus\":\"ccv_required\"}}"])</script></html>`)
						return true
					}
					if scenario == "waitlist" {
						io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false,"isGeoGated":true,"ccvStatus":"ccv_required","isTosAccepted":false,"waitlistStatus":null}}`)
						return true
					}
				case "/", "/api/auth/native/restart", "/api/session":
				default:
					t.Error("unexpected login side effect", r.URL.Path)
				}
				return false
			})
			v, err := s.Start(ctx, 1, StartInput{AsyncStart: true, EmailProvider: "manual", Email: "manual@gmail.com", InviteCodes: []string{"not-used"}})
			if err != nil {
				t.Fatal(err)
			}
			id := v.SessionID
			v = waitStart(t, s, id, func(v SessionView) bool { return v.State == "awaiting_login" || v.State == "awaiting_otp" })
			if scenario != "late" {
				if v.State != "awaiting_login" {
					t.Fatal(v.State)
				}
				v, err = s.ContinueLogin(ctx, id, 1)
			}
			if err != nil || v.State != "awaiting_otp" {
				t.Fatal(err, v.State)
			}
			v, err = s.SubmitOTP(ctx, id, 1, "123456")
			if err != nil || v.State != "awaiting_account_selection" || len(v.MetaAccounts) != choices || v.MetaAccounts[0].ID != "0" || v.MetaAccounts[0].Profiles[0].Name != "Demo User" || v.ErrorCode != "" || v.Upstream.HTTPStatus() != 200 || selects.Load() != 0 || boots.Load() != 0 {
				t.Fatal(v.State, v.ErrorCode, err)
			}
			v, err = s.Get(ctx, id, 1)
			if err != nil || len(v.MetaAccounts) != choices || v.State != "awaiting_account_selection" {
				t.Fatal("selection lost")
			}
			if _, err = s.SelectAccount(ctx, id, 2, "0"); !errors.Is(err, ErrSessionForbidden) {
				t.Fatal("foreign admin", err)
			}
			for _, bad := range []string{"", "1", "unlisted"} {
				if _, err = s.SelectAccount(ctx, id, 1, bad); err == nil {
					t.Fatal("invalid choice accepted")
				}
			}
			if _, err = s.SubmitOTP(ctx, id, 1, "123456"); !errors.Is(err, ErrSessionDone) {
				t.Fatal("OTP replayed")
			}
			if _, err = s.ResendOTP(ctx, id, 1); !errors.Is(err, ErrSessionDone) {
				t.Fatal("OTP resent")
			}
			if scenario == "cancel" {
				v, err = s.Cancel(ctx, id, 1)
				if err != nil || v.State != "cancelled" || selects.Load() != 0 || len(v.MetaAccounts) != 0 {
					t.Fatal("cancel failed")
				}
				return
			}
			v, err = s.SelectAccount(ctx, id, 1, choice)
			if err != nil || sends.Load() != 1 || confirms.Load() != 1 || selects.Load() != 1 || changes.Load() != 0 || len(v.MetaAccounts) != 0 {
				t.Fatal("selection", v.State, v.ErrorCode, err)
			}
			if _, err = s.SelectAccount(ctx, id, 1, "0"); !errors.Is(err, ErrSessionDone) || selects.Load() != 1 {
				t.Fatal("selection replayed")
			}
			row, err := s.Record(ctx, 1, id)
			if err != nil || !row.LoginOnly {
				t.Fatal("lost login record", err)
			}
			if scenario != "rejected" && (v.Upstream == nil || row.Upstream == nil || *v.Upstream != *row.Upstream || row.Upstream.Source != "GET /access" || row.ErrorCode != "" || row.ErrorMessage != "") {
				t.Fatal("access response missing or reported as an error", v.State, row.Status, row.ErrorCode)
			}
			switch scenario {
			case "checkpoint":
				if row.Status != "checkpoint" || row.VerificationKind != "ccv" || v.State != "done" || v.AccountID != 0 || v.Result != nil || !row.Upstream.Extracted || row.Upstream.Verification.Field != "status.ccvStatus" || row.Upstream.Verification.Value != "ccv_required" {
					t.Fatal("lost checkpoint after selecting the Meta account", v.State, row.Status, row.VerificationKind)
				}
				if !strings.Contains(strings.Join(v.Logs, " "), "CCV") || !strings.Contains(row.Upstream.Headers, "access-request") || !strings.Contains(row.Upstream.Body, "ccv_required") || strings.Contains(row.Upstream.Body, "not-saved") {
					t.Fatal("wrong access response")
				}
				page, err := s.Records(ctx, 1, "checkpoint", 1, 20)
				if err != nil || len(page.Items) != 1 || page.Items[0].VerificationKind != "ccv" || page.Items[0].Upstream != nil {
					t.Fatal("list must carry the subtype but no raw response", err)
				}
				again, err := s.Get(ctx, id, 1)
				if err != nil || again.Upstream == nil || *again.Upstream != *row.Upstream {
					t.Fatal("lost receipt on reload", err)
				}
				if _, err := s.Record(ctx, 2, id); err == nil {
					t.Fatal("another admin read the receipt")
				}
				stored, err := s.sessions.(recordStore).GetRecord(ctx, 1, id)
				raw, _ := json.Marshal(stored)
				if err != nil || stored.EncryptedUpstream == "" || strings.Contains(string(raw), "ccv_required") || strings.Contains(string(raw), "access-request") {
					t.Fatal("receipt not isolated from list fields", err)
				}
			case "phone":
				if v.State != "done" || row.Status != "checkpoint" || row.VerificationKind != "phone" || v.AccountID != 0 || v.Result != nil || strings.Contains(strings.Join(v.Logs, " "), "CCV") {
					t.Fatal("misclassified phone verification", v.State, row.Status, row.VerificationKind)
				}
			case "waitlist":
				if row.VerificationKind != "ccv" || row.Upstream.Verification.Kind != "ccv" {
					t.Fatal("lost CCV on waitlist")
				}
				if v.State != "done" || v.RegistrationResult != "waitlist" || v.Result != nil || v.AccountID != 0 || row.Status != "waitlist" || boots.Load() != 1 {
					t.Fatal(v.State, v.RegistrationResult, row.Status, v.ErrorCode)
				}
				if !strings.Contains(strings.Join(v.Logs, " "), "CCV") {
					t.Fatal("lost secondary verification requirement")
				}
				page, err := s.EmailPoolPage(ctx, "gmail", "manual", "waitlist", 0, 1, 10)
				if err != nil || len(page.Items) != 1 || page.Items[0].AccountID != 0 {
					t.Fatal("missing waitlist", err)
				}
			case "rejected":
				if v.State != "failed" || v.AccountID != 0 || v.ErrorCode != "muse_account_select_failed" || boots.Load() != 0 || v.Upstream == nil || strings.Contains(v.Upstream.Body, "Demo User") {
					t.Fatal("incorrect error", v.State, v.ErrorCode)
				}
			default:
				if v.State != "done" || v.AccountID == 0 || v.Result == nil || !v.Result.Existing || v.NextSessionID != "" || boots.Load() != 1 {
					t.Fatal(v.State, v.ErrorCode)
				}
			}
		})
	}
}

func TestSelectExistingLocalAccount(t *testing.T) {
	for _, scenario := range []string{"refresh", "waitlist", "mismatch", "mismatch_waitlist", "mismatch_setup", "domain"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			var login atomic.Bool
			var selected atomic.Int32
			s, _ := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if !login.Load() {
					return false
				}
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					io.WriteString(w, `{"flow":"login"}`)
				case "/api/auth/native/confirm-otp":
					io.WriteString(w, selectionReply)
				case "/api/auth/native/select-account":
					selected.Add(1)
					w.Header().Add("Set-Cookie", "hatch_sess=new-fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					frl := "id"
					if strings.HasPrefix(scenario, "mismatch") || scenario == "domain" {
						frl = "different"
					}
					io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"`+frl+`"}}`)
				case "/api/session":
					if scenario != "domain" {
						return false
					}
					io.WriteString(w, `{"status":"assigned","vm_id":"vm-domain","vm_name":"domain","endpoint_url":"wss://domain.example"}`)
				case "/access":
					if scenario == "mismatch_setup" {
						io.WriteString(w, `{"resolvedDestination":"activation","status":{"hasHatchAccess":true,"isTosAccepted":false}}`)
						return true
					}
					if scenario != "waitlist" && scenario != "mismatch_waitlist" {
						return false
					}
					io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false,"isTosAccepted":false}}`)
				case "/api/auth/native/register-completion", "/api/hatch/accept-tos", "/api/hatch/vm/wake":
					t.Error("registration side effect")
				default:
					return false
				}
				return true
			}, false)
			_, row := awaitRegistration(t, s, StartInput{})
			before, _, err := s.accounts.GetCredentialState(ctx, row.AccountID)
			if err != nil {
				t.Fatal(err)
			}
			login.Store(true)
			input := LoginInput{AccountID: row.AccountID, EmailProvider: "manual"}
			if scenario == "domain" {
				input = LoginInput{Email: "support@example.org", EmailProvider: "manual"}
			}
			v, err := s.StartLogin(ctx, 1, input)
			if err != nil {
				t.Fatal(err)
			}
			v, err = s.SubmitOTP(ctx, v.SessionID, 1, "123456")
			if err != nil || !terminal(v.State) || selected.Load() != 1 || len(v.MetaAccounts) != 0 {
				t.Fatal("single eligible account requires no further prompt", v.State, v.ErrorCode, err, selected.Load())
			}
			after, _, err := s.accounts.GetCredentialState(ctx, row.AccountID)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "waitlist":
				if v.State != "done" || v.RegistrationResult != "waitlist" || v.Result != nil || snapshotCredential(before) != snapshotCredential(after) {
					t.Fatal("waitlist overwrote account", v.State, v.RegistrationResult)
				}
			case "mismatch", "mismatch_waitlist", "mismatch_setup":
				rows, err := s.ListEmailPool(ctx, "gmail")
				if err != nil || len(rows) != 1 || rows[0].LastError == "waitlist" {
					t.Fatal("annotated a different account", err)
				}
				if v.ErrorCode != "identity_mismatch" || snapshotCredential(before) != snapshotCredential(after) {
					t.Fatal("identity check", v.ErrorCode)
				}
			case "refresh":
				if v.State != "done" || v.AccountID != row.AccountID || snapshotCredential(before) == snapshotCredential(after) {
					t.Fatal(v.State, v.ErrorCode)
				}
			case "domain":
				if v.State != "done" || v.Result == nil || !v.Result.Existing {
					t.Fatal(v.State, v.ErrorCode)
				}
			}
		})
	}
}

// Consent to register isn't consent to sign in. Once sign-in is approved,
// a single active choice can continue within the same confirmation command.
func TestApprovedSingleAccount(t *testing.T) {
	const single = `{"registration_state":"account_selection_required","accounts":[{"account_id":"0","account_status":"disabled"},{"account_id":"other-id","account_status":"active"}]}`
	for _, tc := range []struct {
		name, reply, code string
		selections        int32
	}{
		{"approved", single, "", 1},
		{"refused", single, "muse_account_select_failed", 1},
		{"repeat prompt", single, "muse_account_select_failed", 1},
		{"none active", `{"registration_state":"account_selection_required","accounts":[{"account_id":"0","account_status":"disabled"}]}`, "muse_account_selection_required", 0},
		{"duplicate", `{"registration_state":"account_selection_required","accounts":[{"account_id":"0","account_status":"active"},{"account_id":"0","account_status":"active"}]}`, "muse_account_selection_required", 0},
		{"incomplete active", `{"registration_state":"account_selection_required","accounts":[{"account_id":"other-id","account_status":"active"},{"account_status":"active"}]}`, "muse_account_selection_required", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var sends, confirms, picks atomic.Int32
			s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					sends.Add(1)
					w.WriteHeader(201)
					io.WriteString(w, loginDispatchWithoutMuse)
				case "/api/auth/native/confirm-otp":
					confirms.Add(1)
					io.WriteString(w, tc.reply)
				case "/api/auth/native/select-account":
					var body struct {
						ID string `json:"account_id"`
					}
					if picks.Add(1) != 1 || json.NewDecoder(r.Body).Decode(&body) != nil || body.ID != "other-id" {
						t.Error("invalid or duplicate choice")
					}
					switch tc.name {
					case "refused":
						io.WriteString(w, `{"success":false}`)
					case "repeat prompt":
						io.WriteString(w, single)
					default:
						w.Header().Set("Set-Cookie", "hatch_sess=fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
						io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
					}
				case "/", "/api/auth/native/restart":
					return false
				case "/bootstrap", "/access", "/api/session":
					if tc.code != "" {
						t.Error("continued after rejection")
					}
					return false
				default:
					t.Error("unexpected action on existing account", r.URL.Path)
					w.WriteHeader(400)
				}
				return true
			})
			v, err := s.Start(ctx, 1, StartInput{EmailProvider: "manual", Email: "manual@gmail.com", AutoRebind: &RebindInput{EmailProvider: "manual", NewEmail: "new@example.org"}})
			if err != nil || v.State != "awaiting_login" || confirms.Load() != 0 || picks.Load() != 0 {
				t.Fatal("must first choose login", v.State, err)
			}
			id := v.SessionID
			v, err = s.ContinueLogin(ctx, id, 1)
			if err != nil || v.State != "awaiting_otp" {
				t.Fatal("consent lost", v.State, err)
			}
			v, err = s.SubmitOTP(ctx, id, 1, "123456")
			if err != nil || !terminal(v.State) || v.ErrorCode != tc.code || v.NextSessionID != "" || len(v.MetaAccounts) > 0 || len(v.Actions) > 0 || (v.AccountID != 0) != (tc.code == "") {
				t.Fatal("wrong terminal state", v.State, v.ErrorCode, err)
			}
			if _, err = s.SelectAccount(ctx, id, 1, "other-id"); !errors.Is(err, ErrSessionDone) {
				t.Fatal("selection replayed")
			}
			if _, err = s.SubmitOTP(ctx, id, 1, "123456"); !errors.Is(err, ErrSessionDone) {
				t.Fatal("OTP replayed")
			}
			if picks.Load() != tc.selections || sends.Load() != 1 || confirms.Load() != 1 || changes.Load() != 0 {
				t.Fatal("wrong effects", picks.Load(), sends.Load(), confirms.Load(), changes.Load())
			}
			row, err := s.Record(ctx, 1, id)
			if err != nil || !row.LoginOnly || row.Upstream == nil {
				t.Fatal("missing login record", err)
			}
			if tc.code == "muse_account_select_failed" && row.Upstream.Source != "POST /api/auth/native/select-account" {
				t.Fatal("lost failure receipt")
			}
			for _, step := range row.Timeline {
				if step.Step == "awaiting_account_selection" {
					t.Fatal("unnecessary prompt")
				}
			}
		})
	}
}
