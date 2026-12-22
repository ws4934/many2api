package musereg

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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
			s.registrar = museregister.NewRegistrar(infraegress.NewManager(nil, s.cipher), museregister.RegisterConfig{ProxyProbe: localTLSProbe(), SiteURL: site.URL, Timeout: 240 * time.Millisecond})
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
			wantChecks := 1
			if tc.changed {
				wantChecks++
			}
			if len(tm.ProxyChecks) != wantChecks || tm.ProxyChecks[0].FinishedAt == 0 || tm.ProxyChecks[wantChecks-1].SIDChanged != tc.changed {
				t.Fatal("wrong proxy probe count or SID state", tm.ProxyChecks)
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

// A closed proxy tunnel before the first response byte must not be confused
// with a truncated response. Only the initial homepage can change SID.
func TestProxyPreflightEOF(t *testing.T) {
	for _, tc := range []struct {
		name         string
		enabled      bool
		wantAttempts int
		wantReady    bool
	}{
		{"recover", true, 4, true},
		{"tls-eof", true, 2, false},
		{"disabled", false, 1, false},
		{"partial-body", true, 1, false},
		{"after-redirect", true, 2, false},
		{"dispatch", true, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts, auth, codes atomic.Int32
			var mu sync.Mutex
			var identities []string
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/":
					if tc.name == "after-redirect" {
						http.Redirect(w, r, "/start", 302)
						return
					}
					io.WriteString(w, "OK")
				case "/api/auth/native/restart":
					auth.Add(1)
					w.WriteHeader(201)
					io.WriteString(w, `{"csrf_token":"fixture"}`)
				case "/api/auth/native/send-otp":
					codes.Add(1)
					io.WriteString(w, `{"flow":"register"}`)
				default:
					t.Error("unexpected request", r.URL.Path)
				}
			}))
			defer site.Close()
			forward := localForwardProxy(t, func(*http.Request) {})
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveProbe(t, w, r) {
					return
				}
				n := attempts.Add(1)
				mu.Lock()
				identities = append(identities, r.Header.Get("Proxy-Authorization"))
				mu.Unlock()
				if tc.name == "recover" && n > 1 || tc.name == "after-redirect" && n == 1 || tc.name == "dispatch" && n < 3 {
					forward.Config.Handler.ServeHTTP(w, r)
					return
				}
				conn, rw, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
				if tc.name == "tls-eof" {
					// Close after receiving the ClientHello, before the TLS reply.
					_, _ = rw.Read(make([]byte, 16384))
					return
				}
				req, err := http.ReadRequest(rw.Reader)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.Copy(io.Discard, req.Body)
				req.Body.Close()
				if req.URL.Path == "/api/auth/native/send-otp" {
					codes.Add(1)
				}
				if tc.name == "partial-body" {
					io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\nshort")
				}
			}))
			defer proxy.Close()
			target := site.URL
			if tc.name == "tls-eof" {
				target = "https://" + site.Listener.Addr().String()
			}
			s := registrationTestService(t, target)
			p := addTestProxy(t, s, "test", "http://test-{account}:fixture@"+proxy.Listener.Addr().String())
			v, err := s.Start(t.Context(), 1, StartInput{AsyncStart: true, EmailProvider: "manual", Email: "test@gmail.com", ProxyProfileID: p.ID, AutoRotateProxy: tc.enabled})
			if err != nil {
				t.Fatal(err)
			}
			v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return v.State != "starting" && v.State != "sending_otp" })
			retry := tc.name == "recover" || tc.name == "tls-eof"
			if v.Startup.SIDChanged != retry || (v.Startup.HomeRetryAt != 0) != retry || (v.State == "awaiting_otp") != tc.wantReady {
				t.Fatal("unexpected retry", v.State, v.ErrorCode, v.Startup.SIDChanged, attempts.Load())
			}
			if retry {
				logs := strings.Join(v.Logs, "\n")
				if strings.Count(logs, eventLabels["home_eof_sid_retry"]) != 1 || strings.Count(logs, eventLabels["starting"]) != 1 {
					t.Fatal("missing or duplicate preflight events", v.Logs)
				}
				row, err := s.Record(t.Context(), 1, v.SessionID)
				var steps []string
				for _, e := range row.Timeline {
					if e.Step == "proxy_check" || e.Step == "proxy_ready" || e.Step == "home_eof_sid_retry" {
						steps = append(steps, e.Step)
					}
				}
				if err != nil || v.Startup.HomeRetryReason != "eof" ||
					!slices.Equal(steps, []string{"proxy_check", "proxy_ready", "home_eof_sid_retry", "proxy_check", "proxy_ready"}) {
					t.Fatal("missing EOF retry or reused unverified SID", steps, err, v.Startup.HomeRetryReason)
				}
			}
			if !tc.wantReady && v.ErrorCode != "muse_proxy_eof" {
				t.Fatal("lost EOF", v.ErrorCode)
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.wantReady || tc.name == "dispatch" {
				if auth.Load() != 1 || codes.Load() != 1 {
					t.Fatal("authentication or dispatch repeated")
				}
			} else if auth.Load() != 0 || codes.Load() != 0 || v.Startup.InboxReadyAt != 0 {
				t.Fatal("continued after failed preflight")
			}
			if len(identities) != tc.wantAttempts || identities[0] == "" {
				t.Fatal("unexpected proxy use", len(identities))
			}
			for i := 1; i < len(identities); i++ {
				if (identities[i] != identities[0]) != retry || identities[i] != identities[1] {
					t.Fatal("wrong SID used")
				}
			}
			if tc.wantReady {
				_, _ = s.Cancel(t.Context(), v.SessionID, 1)
			}
		})
	}
}
