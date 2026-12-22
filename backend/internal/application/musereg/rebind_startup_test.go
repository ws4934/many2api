package musereg

import (
	"context"
	"errors"
	"fmt"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAsyncRebindStart(t *testing.T) {
	for _, scenario := range []string{"manual", "cancel", "callback", "auto"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			entered, ready := make(chan struct{}), make(chan struct{})
			dispatch, sent := make(chan struct{}), make(chan struct{})
			var first, second sync.Once
			defer func() { first.Do(func() { close(ready) }); second.Do(func() { close(sent) }) }()
			s, adds := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/ac/":
					close(entered)
					select {
					case <-ready:
					case <-r.Context().Done():
						return true
					}
					if scenario == "callback" {
						http.Redirect(w, r, "/oidc/callback/?code=private-marker", 302)
						return true
					}
				case "/oidc/callback/":
					w.WriteHeader(404)
					io.WriteString(w, "<html>private-marker</html>")
					return true
				case "/ac/api/graphql/":
					if r.FormValue("fb_api_req_friendly_name") == "FXAccountsCenterUnifiedAddContactPointMutation" {
						close(dispatch)
						select {
						case <-sent:
						case <-r.Context().Done():
							return true
						}
					}
				}
				return false
			}, false)
			_, row := awaitRegistration(t, s, StartInput{})
			in := RebindInput{AccountID: row.AccountID, EmailProvider: "manual", NewEmail: "new@example.org", AsyncStart: true}
			if scenario == "auto" {
				inbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/auth/token":
						io.WriteString(w, `{"accessToken":"fixture","expiresIn":900}`)
					case "/api/messages":
						if adds.Load() == 0 {
							io.WriteString(w, `{"messages":[]}`)
							return
						}
						fmt.Fprintf(w, `{"messages":[{"id":"new","date":%d,"recipients":["new@example.org"],"senderAddress":"noreply@muse.ai","subject":"Muse verification code","preview":"Your verification code is 123456"}]}`, time.Now().UnixMilli())
					default:
						t.Error("unexpected inbox request")
					}
				}))
				defer inbox.Close()
				s.cfg.OmniMailBaseURL, s.cfg.OmniMailEmail, s.cfg.OmniMailPassword = inbox.URL, "test@example.org", "fixture"
				in.EmailProvider = "omnimail"
			} else if scenario == "cancel" {
				if err := s.pool.AddEmailPoolEntry(ctx, emailpool.Entry{Kind: "domain", Provider: "omnimail", Email: in.NewEmail}); err != nil {
					t.Fatal(err)
				}
			}
			request, cancel := context.WithTimeout(ctx, 2*time.Second)
			view, err := s.StartRebind(request, 1, in)
			cancel()
			if err != nil || view.Kind != "rebind" || view.State != "starting" || view.SessionID == "" || view.AccountID != row.AccountID {
				t.Fatal("no early task", err, view.State)
			}
			wait := func(ch chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(3 * time.Second):
					t.Fatal("worker did not reach next stage")
				}
			}
			wait(entered)
			recent, err := s.Recent(ctx, 1)
			found := false
			for _, item := range recent {
				if item.ID == view.SessionID && item.TaskType == "rebind" && !item.Finished {
					found = true
				}
			}
			if err != nil || !found {
				t.Fatal("not in recent tasks", err)
			}
			if _, err := s.Get(ctx, view.SessionID, 2); !errors.Is(err, ErrSessionForbidden) {
				t.Fatal("not owner scoped")
			}
			if _, err := s.StartRebind(ctx, 1, in); err == nil {
				t.Fatal("startup capacity lost")
			}
			if scenario == "cancel" {
				cancelled, err := s.Cancel(ctx, view.SessionID, 1)
				if err != nil || cancelled.State != "cancelled" {
					t.Fatal("failed early cancellation", err)
				}
				for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
					items, err := s.ListEmailPool(ctx, "domain")
					if err == nil && len(items) == 1 && items[0].UsedFor == "" && items[0].State == "available" && adds.Load() == 0 {
						return
					}
					time.Sleep(15 * time.Millisecond)
				}
				t.Fatal("cancelled worker held its target or sent a code")
			}
			first.Do(func() { close(ready) })
			if scenario == "callback" {
				failed := waitStart(t, s, view.SessionID, func(v SessionView) bool { return v.State == "failed" })
				if failed.ErrorCode != "accountscenter_callback_failed" || failed.Upstream.HTTPStatus() != 404 || adds.Load() != 0 || strings.Contains(strings.Join(failed.Logs, ""), "private-marker") {
					t.Fatal("lost failure state", failed.ErrorCode)
				}
				return
			}
			wait(dispatch)
			if v, err := s.Cancel(ctx, view.SessionID, 1); !errors.Is(err, ErrSessionDone) || v.State != "sending_otp" {
				t.Fatal("allowed cancellation during dispatch", v.State, err)
			}
			second.Do(func() { close(sent) })
			if scenario == "manual" {
				waitStart(t, s, view.SessionID, func(v SessionView) bool { return v.State == "awaiting_otp" })
				if _, err := s.SubmitOTP(ctx, view.SessionID, 1, "123456"); err != nil {
					t.Fatal(err)
				}
			}
			final := waitStart(t, s, view.SessionID, func(v SessionView) bool { return terminal(v.State) })
			if final.State != "done" || final.Result == nil || final.Result.BoundEmail != in.NewEmail || adds.Load() != 1 {
				t.Fatal("failed or replayed dispatch", final.State, final.ErrorCode, adds.Load())
			}
		})
	}
}
