package musereg

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

func TestProxyPreflightTimeout(t *testing.T) {
	for _, tc := range []struct {
		name               string
		optIn, changed     bool
		homes, auth, codes int32
	}{
		{"new-session", true, true, 2, 1, 1},
		{"opt-out", false, false, 2, 1, 1},
		{"domain-login", false, false, 2, 1, 1},
		{"redirect", true, false, 2, 1, 1},
		{"still-timeout", true, true, 2, 0, 0},
		{"limited", true, false, 1, 0, 0},
		{"dispatch-timeout", true, false, 1, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var homes, auth, codes atomic.Int32
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/":
					n := homes.Add(1)
					if tc.name == "limited" {
						w.WriteHeader(429)
						return
					}
					if tc.name == "redirect" && n == 1 {
						http.Redirect(w, r, "/start", 302)
						return
					}
					if tc.name == "still-timeout" || n == 1 && tc.name != "dispatch-timeout" {
						time.Sleep(480 * time.Millisecond)
					}
					io.WriteString(w, "OK")
				case "/start":
					time.Sleep(480 * time.Millisecond)
				case "/api/auth/native/restart":
					auth.Add(1)
					w.WriteHeader(201)
					io.WriteString(w, `{"csrf_token":"fixture"}`)
				case "/api/auth/native/send-otp":
					codes.Add(1)
					if tc.name == "dispatch-timeout" {
						time.Sleep(480 * time.Millisecond)
					}
					if tc.name == "domain-login" {
						io.WriteString(w, `{"flow":"login"}`)
					} else {
						io.WriteString(w, `{"flow":"register"}`)
					}
				default:
					t.Error("unexpected request")
				}
			}))
			defer site.Close()
			s := registrationTestService(t, site.URL)
			s.registrar = museregister.NewRegistrar(infraegress.NewManager(nil, s.cipher), museregister.RegisterConfig{SiteURL: site.URL, Timeout: 240 * time.Millisecond})
			var mu sync.Mutex
			var users []string
			proxy := startStickyForwardProxy(t, &users, &mu)
			p := addTestProxy(t, s, "test", "http://test-{account}:fixture@"+proxy.Listener.Addr().String())
			var v SessionView
			var err error
			if tc.name == "domain-login" {
				v, err = s.StartLogin(t.Context(), 1, LoginInput{AsyncStart: true, EmailProvider: "manual", Email: "test@example.org", ProxyProfileID: p.ID})
			} else {
				v, err = s.Start(t.Context(), 1, StartInput{AsyncStart: true, EmailProvider: "manual", Email: "test@gmail.com", ProxyProfileID: p.ID, AutoRotateProxy: tc.optIn})
			}
			if err != nil || v.Startup == nil || !v.Startup.ProxyCheck {
				t.Fatal(err, v.State)
			}
			v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return v.State != "starting" && v.State != "sending_otp" })
			tm := v.Startup
			if (tc.homes > 1) != (tm.HomeRetryAt != 0) || tc.changed != tm.SIDChanged || homes.Load() != tc.homes || auth.Load() != tc.auth || codes.Load() != tc.codes {
				t.Fatal("wrong attempt count or preflight", v.State, v.ErrorCode, tm, homes.Load(), auth.Load(), codes.Load())
			}
			if tc.auth == 0 && (tm.InboxReadyAt != 0 || tm.HomeAt != 0 || tm.SendingAt != 0) {
				t.Fatal("failed preflight did not gate startup")
			}
			if tc.auth != 0 && (tm.HomeAt == 0 || tm.HomeAt > tm.InboxReadyAt || tm.HomeAt > tm.AuthReadyAt) {
				t.Fatal("mail or auth before home")
			}
			if tc.name == "still-timeout" || tc.name == "dispatch-timeout" {
				if v.ErrorCode != "muse_proxy_timeout" {
					t.Fatal("timeout lost", v.ErrorCode)
				}
			} else if tc.name == "limited" {
				if v.State != "failed" {
					t.Fatal("HTTP error was retried")
				}
			} else {
				if !tm.Sent || v.State != "awaiting_otp" {
					t.Fatal("not awaiting OTP", v.State, v.ErrorCode)
				}
				_, _ = s.Cancel(t.Context(), v.SessionID, 1)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(users) < int(tc.homes+tc.auth+tc.codes) {
				t.Fatal("proxy bypassed")
			}
			for i := 1; i < len(users); i++ {
				if (users[i] != users[0]) != tc.changed || users[i] != users[1] {
					t.Fatal("unexpected route change")
				}
			}
		})
	}
}

func TestProxyPreflightRejectsBeforeMailbox(t *testing.T) {
	for _, async := range []bool{true, false} {
		s := registrationTestService(t, "http://127.0.0.1:1")
		if _, err := s.ImportEmailPoolLines(t.Context(), gmailLines[:1]); err != nil {
			t.Fatal(err)
		}
		var count, mail atomic.Int32
		p := addTestProxy(t, s, "bad", unavailableProxy(t, 407, &count))
		original := http.DefaultTransport
		http.DefaultTransport = gmailTransport(func(*http.Request) (*http.Response, error) {
			mail.Add(1)
			return nil, io.ErrUnexpectedEOF
		})
		t.Cleanup(func() { http.DefaultTransport = original })
		v, err := s.Start(t.Context(), 1, StartInput{ProxyProfileID: p.ID, AsyncStart: async})
		if async {
			if err != nil {
				t.Fatal(err)
			}
			v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return v.State == "failed" })
			if v.ErrorCode != "muse_proxy_connect_407" {
				t.Fatal(v.ErrorCode)
			}
		} else if err == nil {
			t.Fatal("proxy failure ignored")
		}
		stats, err := s.RegistrationStats(t.Context())
		if err != nil || stats.Totals.Total != 1 || stats.Totals.Failures != 1 {
			t.Fatal("failed preflight attribution", err, stats.Totals)
		}
		available, err := s.AvailableAddresses(t.Context(), 0, "", 1, 20)
		if err != nil || available.Total != 1 || count.Load() != 1 || mail.Load() != 0 {
			t.Fatal("inbox used, lease lost or rejected request retried", err, available.Total, count.Load(), mail.Load())
		}
	}
}
