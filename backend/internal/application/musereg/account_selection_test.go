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

func TestMetaAccountSelection(t *testing.T) {
	for _, scenario := range []string{"waitlist", "checkpoint", "phone", "active", "cancel", "late", "rejected"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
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
					io.WriteString(w, selectionReply)
					return true
				case "/api/auth/native/select-account":
					selects.Add(1)
					var body map[string]any
					if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 3 || body["account_id"] != "0" || body["remember_device"] != true || body["security_key_related_origins"] != true || waterfall == "" || r.Header.Get("X-Hatch-Waterfall-Id") != waterfall || r.Header.Get("X-Hatch-CSRF-Token") != "fixture" {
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
			if err != nil || v.State != "awaiting_account_selection" || len(v.MetaAccounts) != 1 || v.MetaAccounts[0].ID != "0" || v.MetaAccounts[0].Profiles[0].Name != "Demo User" || v.ErrorCode != "" || v.Upstream.HTTPStatus() != 200 || selects.Load() != 0 || boots.Load() != 0 {
				t.Fatal(v.State, v.ErrorCode, err)
			}
			v, err = s.Get(ctx, id, 1)
			if err != nil || len(v.MetaAccounts) != 1 || v.State != "awaiting_account_selection" {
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
			v, err = s.SelectAccount(ctx, id, 1, "0")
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
	for _, scenario := range []string{"refresh", "waitlist", "mismatch", "mismatch_waitlist", "domain"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			var login atomic.Bool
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
					w.Header().Add("Set-Cookie", "hatch_sess=new-fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					frl := "id"
					if scenario == "mismatch" || scenario == "mismatch_waitlist" || scenario == "domain" {
						frl = "different"
					}
					io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"`+frl+`"}}`)
				case "/api/session":
					if scenario != "domain" {
						return false
					}
					io.WriteString(w, `{"status":"assigned","vm_id":"vm-domain","vm_name":"domain","endpoint_url":"wss://domain.example"}`)
				case "/access":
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
			if err != nil || v.State != "awaiting_account_selection" {
				t.Fatal(v.State, v.ErrorCode, err)
			}
			v, err = s.SelectAccount(ctx, v.SessionID, 1, "0")
			if err != nil {
				t.Fatal(err)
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
			case "mismatch", "mismatch_waitlist":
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
