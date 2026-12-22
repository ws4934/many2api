package musereg

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDomainLogin(t *testing.T) {
	for _, tc := range []string{"review", "waitlist", "unregistered", "omnimail", "manual", "cancel"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			const email = "domain-user@example.org"
			dest := "main_app"
			if tc == "waitlist" {
				dest = tc
			}
			var dispatch atomic.Int32
			s, changes := registrationFixtureWithOverride(t, dest, func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					dispatch.Add(1)
					io.WriteString(w, `{"flow":"login"}`)
				case "/api/auth/native/confirm-otp":
					if tc == "unregistered" {
						io.WriteString(w, `{"registration_state":"completion_required"}`)
						return true
					}
					w.Header().Add("Set-Cookie", "hatch_sess=fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
					io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"test","frl_account_id":"id"}}`)
				case "/api/auth/native/register-completion", "/api/hatch/accept-tos", "/api/hatch/vm/wake":
					t.Error("unexpected registration step")
				default:
					return false
				}
				return true
			})
			if tc != "manual" {
				if err := s.pool.MarkEmailPoolUsed(ctx, "domain", "omnimail", email, "example.org", "rebind:old"); err != nil {
					t.Fatal(err)
				}
				if err := s.pool.SettleReservation(ctx, "rebind:old", "review", 0, "accountscenter_incomplete"); err != nil {
					t.Fatal(err)
				}
				page, err := s.EmailPoolPage(ctx, "domain", "user", "domain-login", 0, 1, 20)
				if err != nil || len(page.Items) != 1 || page.Items[0].Email != email || !page.Items[0].CanLogin {
					t.Fatal("missing prior address", err)
				}
			}
			if tc == "omnimail" {
				inbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/auth/token":
						io.WriteString(w, `{"accessToken":"fixture","expiresIn":900}`)
					case "/api/messages":
						if r.URL.Query().Get("mailbox") != email || r.URL.Query().Get("recipient") != email {
							t.Error("wrong mailbox")
						}
						if dispatch.Load() == 0 {
							io.WriteString(w, `{"messages":[]}`)
							return
						}
						fmt.Fprintf(w, `{"messages":[{"id":"new","date":%d,"recipients":["%s"],"senderAddress":"noreply@muse.ai","subject":"Muse verification code","preview":"Your verification code is 123456"}]}`, time.Now().UnixMilli(), email)
					default:
						t.Error("must not create mailboxes", r.URL.Path)
					}
				}))
				defer inbox.Close()
				s.cfg.OmniMailBaseURL, s.cfg.OmniMailEmail, s.cfg.OmniMailPassword, s.cfg.OmniMailDomain = inbox.URL, "demo@example.org", "fixture", "example.org"
			}
			for _, bad := range []LoginInput{{Email: "a@gmail.com"}, {Email: "not-email"}, {Email: email, AccountID: 3}, {Email: email, Mailbox: "another@example.org"}} {
				if _, err := s.StartLogin(ctx, 1, bad); err == nil {
					t.Error("accepted invalid login")
				}
			}
			input := LoginInput{Email: " DOMAIN-user@example.org ", EmailProvider: "auto"}
			if tc == "manual" {
				input.EmailProvider = "manual"
			}
			v, err := s.StartLogin(ctx, 1, input)
			if err != nil || v.Kind != "login" || v.Email != email {
				t.Fatal(v.Kind, err)
			}
			if tc == "omnimail" {
				if v.State != "auto_waiting" {
					t.Fatal(v.State)
				}
				for end := time.Now().Add(4 * time.Second); !terminal(v.State) && time.Now().Before(end); {
					time.Sleep(15 * time.Millisecond)
					v, err = s.Get(ctx, v.SessionID, 1)
					if err != nil {
						t.Fatal(err)
					}
				}
			} else {
				if v.State != "awaiting_otp" {
					t.Fatal(v.State)
				}
				if tc == "cancel" {
					if p, err := s.EmailPoolPage(ctx, "domain", "", "domain-login", 0, 1, 20); err != nil || p.Total != 0 {
						t.Fatal("active login must not be selectable")
					}
					if _, err := s.pool.ClaimDomainLogin(ctx, email, "register:other"); err == nil {
						t.Fatal("duplicate login claim")
					}
					v, err = s.Cancel(ctx, v.SessionID, 1)
				} else {
					v, err = s.SubmitOTP(ctx, v.SessionID, 1, "123456")
				}
			}
			if err != nil || changes.Load() != 0 || dispatch.Load() != 1 {
				t.Fatal(v.State, err)
			}
			recent, err := s.Recent(ctx, 1)
			if err != nil || len(recent) != 1 || recent[0].TaskType != "login" || !recent[0].Finished {
				t.Fatal("invalid recent login", err)
			}
			rec, err := s.Record(ctx, 1, v.SessionID)
			if err != nil || !rec.LoginOnly {
				t.Fatal("not a login", err)
			}
			rows, err := s.ListEmailPool(ctx, "domain")
			if err != nil || len(rows) != 1 || rows[0].ReservedUntil != nil {
				t.Fatal("invalid pool state", err)
			}
			switch tc {
			case "unregistered":
				if v.ErrorCode != "account_not_found" || v.AccountID != 0 || rows[0].State != "available" {
					t.Fatal(v.State, v.ErrorCode, rows[0].State)
				}
			case "waitlist":
				if v.RegistrationResult != "waitlist" || v.AccountID != 0 || rows[0].LastError != "waitlist" {
					t.Fatal(v.State, v.ErrorCode, rows[0].LastError)
				}
			case "cancel":
				if v.State != "cancelled" || rows[0].State != "review" {
					t.Fatal(v.State)
				}
			default:
				if v.State != "done" || v.AccountID == 0 || v.Result == nil || !v.Result.Existing || rows[0].AccountID != v.AccountID {
					t.Fatal(v.State, v.ErrorCode, rows[0].State)
				}
				if tc == "review" {
					again, err := s.StartLogin(ctx, 1, LoginInput{Email: email, EmailProvider: "manual"})
					if err != nil {
						t.Fatal(err)
					}
					done, err := s.SubmitOTP(ctx, again.SessionID, 1, "123456")
					if err != nil || done.AccountID != v.AccountID || done.State != "done" || done.Result == nil || done.Result.AccountCreated {
						t.Fatal("must refresh in place", done.ErrorCode, err)
					}
				}
			}
		})
	}
}
