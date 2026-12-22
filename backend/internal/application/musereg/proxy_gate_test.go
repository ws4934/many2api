package musereg

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

const testProbeHost = "127.0.0.1:443"

// Use the standard loopback test certificate on the mock proxy itself.
// Do not dial any probe destination, including the real profile service.
var probeFixture = sync.OnceValues(func() (*tls.Config, *x509.CertPool) {
	site := httptest.NewTLSServer(nil)
	defer site.Close()
	roots := x509.NewCertPool()
	roots.AddCert(site.Certificate())
	return site.TLS.Clone(), roots
})

func localTLSProbe() infraegress.ProxyTLSProbe {
	_, roots := probeFixture()
	return infraegress.ProxyTLSProbe{Host: "127.0.0.1", RootCAs: roots}
}

func serveProbe(t *testing.T, w http.ResponseWriter, r *http.Request) bool {
	t.Helper()
	if r.Method != http.MethodConnect || r.Host != testProbeHost {
		return false
	}
	cfg, _ := probeFixture()
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Error(err)
		return true
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
	peer := tls.Server(conn, cfg)
	defer peer.Close()
	req, err := http.ReadRequest(bufio.NewReader(peer))
	if err != nil || req.Host != "127.0.0.1" || req.Method != "GET" {
		t.Error("unexpected probe", err)
		return true
	}
	_, _ = io.WriteString(peer, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"+`{"ip":"203.0.113.9","country":"SG"}`)
	return true
}

// Script only the neutral CONNECT. Site requests use the real forwarder
// and an opaque identity comparison, never a simulated "probe succeeded".
func gateProxy(t *testing.T, s *Service, faults ...string) (uint64, func() (int, int)) {
	t.Helper()
	forward := localForwardProxy(t, func(*http.Request) {})
	var mu sync.Mutex
	seen := map[string]bool{}
	var winner string
	var checks, uses int
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Proxy-Authorization")
		mu.Lock()
		if r.Host != testProbeHost {
			uses++
			if key == "" || key != winner {
				t.Error("site request before a valid probe or with an unverified SID")
			}
			mu.Unlock()
			forward.Config.Handler.ServeHTTP(w, r)
			return
		}
		if key == "" || seen[key] || uses != 0 {
			t.Error("empty, repeated or late probe identity")
		}
		seen[key] = true
		var fault string
		if checks < len(faults) {
			fault = faults[checks]
		}
		checks++
		if fault == "" {
			winner = key
		}
		mu.Unlock()
		switch fault {
		case "eof":
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
			_, _ = rw.Read(make([]byte, 16384))
		case "timeout":
			select {
			case <-r.Context().Done():
			case <-time.After(6 * time.Second):
				t.Error("preflight did not cancel the tunnel")
			}
		case "auth":
			w.WriteHeader(http.StatusProxyAuthRequired)
		case "bad-gateway":
			w.WriteHeader(http.StatusBadGateway)
		case "":
			if !serveProbe(t, w, r) {
				t.Error("not a TLS probe")
			}
		default:
			t.Error("unknown probe fault")
		}
	}))
	t.Cleanup(proxy.Close)
	p := addTestProxy(t, s, "dynamic", "http://test-{account}:fixture@"+proxy.Listener.Addr().String())
	return p.ID, func() (int, int) { mu.Lock(); defer mu.Unlock(); return checks, uses }
}

func TestProxyGateBeforeHome(t *testing.T) {
	for _, tc := range []struct {
		name       string
		faults     []string
		wantChecks int
		finalCode  string
	}{
		{"ready", nil, 1, ""},
		{"eof", []string{"eof"}, 2, ""},
		{"timeout", []string{"timeout"}, 2, ""},
		{"third", []string{"bad-gateway", "eof"}, 3, ""},
		{"opt-out", []string{"eof"}, 1, "muse_proxy_probe_eof"},
		{"auth", []string{"auth"}, 1, "muse_proxy_connect_407"},
		{"exhausted", []string{"eof", "eof", "eof"}, 3, "muse_proxy_probe_eof"},
		{"login", []string{"bad-gateway"}, 2, ""},
		{"login-disabled", []string{"bad-gateway"}, 1, "muse_proxy_connect_502"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			login := strings.HasPrefix(tc.name, "login")
			var received, other atomic.Int32
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received.Add(1)
				switch r.URL.Path {
				case "/":
					io.WriteString(w, "ok")
				case "/api/auth/native/restart":
					w.WriteHeader(http.StatusCreated)
					io.WriteString(w, `{"csrf_token":"fixture"}`)
				case "/api/auth/native/send-otp":
					if login {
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
			if tc.name == "timeout" {
				s.registrar = museregister.NewRegistrar(infraegress.NewManager(nil, s.cipher), museregister.RegisterConfig{ProxyProbe: localTLSProbe(), SiteURL: site.URL, Timeout: 400 * time.Millisecond})
			}
			id, counts := gateProxy(t, s, tc.faults...)
			var v SessionView
			var err error
			if login {
				v, err = s.StartLogin(ctx, 1, LoginInput{AsyncStart: true, EmailProvider: "manual", Email: "user@example.org", ProxyProfileID: id, RetryProxySID: tc.name == "login"})
			} else {
				input := StartInput{AsyncStart: true, EmailProvider: "manual", Email: "input@gmail.com", ProxyProfileID: id, AutoRotateProxy: tc.name != "opt-out"}
				if tc.name == "auth" {
					spare := addTestProxy(t, s, "spare", unavailableProxy(t, 502, &other))
					input.BackupProxyIDs = []string{strconv.FormatUint(spare.ID, 10)}
				}
				v, err = s.Start(ctx, 1, input)
			}
			if err != nil {
				t.Fatal(err)
			}
			v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return v.State != "starting" && v.State != "sending_otp" })
			checks, uses := counts()
			tm := v.Startup
			if tm == nil || len(tm.ProxyChecks) != tc.wantChecks || checks != tc.wantChecks || other.Load() != 0 || v.ErrorCode != tc.finalCode || tm.HomeRetryAt != 0 || tm.SIDChanged != (checks > 1) {
				t.Fatal("wrong attempt count, route, or status", checks, uses, other.Load(), v.State, v.ErrorCode, tm)
			}
			if tc.name == "timeout" && tm.ProxyChecks[0].ErrorCode != "muse_proxy_probe_timeout" {
				t.Fatal("timeout misclassified", tm.ProxyChecks)
			}
			for i, check := range tm.ProxyChecks {
				if check.ErrorCode == "" && (check.ExitIP != "203.0.113.9" || check.Country != "SG") {
					t.Fatalf("missing measured exit: %+v", check)
				}
				if check.Name != "dynamic" || check.SIDChanged != (i > 0) || check.FinishedAt < check.StartedAt || (i > 0 && check.StartedAt < tm.ProxyChecks[i-1].FinishedAt) || (check.ErrorCode != "") != (i < len(tc.faults)) {
					t.Fatal("incorrect per-probe timing", tm)
				}
			}
			row, err := s.Record(ctx, 1, v.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			var sequence []string
			for _, ev := range row.Timeline {
				if strings.HasPrefix(ev.Step, "proxy_") || ev.Step == "home" {
					sequence = append(sequence, ev.Step)
					if ev.Step == "proxy_ready" && (ev.ExitIP != "203.0.113.9" || ev.Country != "SG") {
						t.Fatal("record missing exit", ev)
					}
					if ev.Step == "proxy_unavailable" && (len(ev.Phases) == 0 || ev.Reason == "" || ev.ToProxy != "dynamic") {
						t.Fatal("missing probe diagnostic", ev)
					}
				}
			}
			want := []string{"proxy_check"}
			for i := range tc.faults {
				if i > 0 {
					want = append(want, "proxy_sid_retry")
				}
				want = append(want, "proxy_unavailable")
			}
			if tc.finalCode != "" {
				if v.State != "failed" || uses != 0 || received.Load() != 0 || tm.HomeAt != 0 || tm.InboxReadyAt != 0 || tm.AuthReadyAt != 0 || tm.SendingAt != 0 || v.Upstream != nil {
					t.Fatal("unusable route continued to site or mail", uses, received.Load(), v.State)
				}
			} else {
				if len(tc.faults) > 0 {
					want = append(want, "proxy_sid_retry")
				}
				want = append(want, "proxy_ready", "home")
				if v.State != "awaiting_otp" || uses != 3 || received.Load() != 3 || tm.HomeAt < tm.ProxyChecks[checks-1].FinishedAt {
					t.Fatal("probe not consumed once", uses, received.Load(), v.State)
				}
				_, _ = s.Cancel(ctx, v.SessionID, 1)
			}
			if !slices.Equal(sequence, want) {
				t.Fatal("unexpected timeline", sequence, want)
			}
		})
	}
}

func TestProxyGateBatchBackup(t *testing.T) {
	ctx := t.Context()
	s, _ := registrationFlowFixture(t, "main_app")
	id, counts := gateProxy(t, s, "bad-gateway", "bad-gateway", "bad-gateway")
	var backupChecks, backupUses atomic.Int32
	forward := startTestForwardProxy(t, &backupUses)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == testProbeHost {
			backupChecks.Add(1)
		}
		if probes, uses := counts(); probes != 3 || uses != 0 {
			t.Error("switched before testing the allowed SIDs")
		}
		forward.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	backup := addTestProxy(t, s, "backup", server.URL)
	task, err := s.StartBatch(ctx, 1, BatchInput{UsePool: true, ProxyProfileID: id, AutoRotateProxy: true, BackupProxyIDs: []string{strconv.FormatUint(backup.ID, 10)}})
	if err != nil {
		t.Fatal(err)
	}
	done := waitBatch(t, s, task.ID)
	if done.Succeeded != 1 || backupChecks.Load() != 1 || backupUses.Load() == 0 {
		t.Fatal("backup not checked once", done.State, done.Items[0].ErrorCode)
	}
	row, err := s.Record(ctx, 1, done.Items[0].SessionID)
	if err != nil || row.Proxy != "backup" {
		t.Fatal("missing final route", err, row.Proxy)
	}
}

func TestProxyGateCancel(t *testing.T) {
	ctx := t.Context()
	s, _ := registrationFlowFixture(t, "main_app")
	id, counts := gateProxy(t, s, "timeout")
	v, err := s.Start(ctx, 1, StartInput{AsyncStart: true, ProxyProfileID: id, AutoRotateProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	v = waitStart(t, s, v.SessionID, func(v SessionView) bool { checks, _ := counts(); return checks == 1 && len(v.Startup.ProxyChecks) > 0 })
	if v.Startup.InboxReadyAt != 0 || v.Startup.ProxyChecks[0].FinishedAt != 0 {
		t.Fatal("probe not in progress")
	}
	cancelled, err := s.Cancel(ctx, v.SessionID, 1)
	if err != nil || cancelled.State != "cancelled" {
		t.Fatal(err, cancelled.State)
	}
	pool, err := s.AvailableAddresses(ctx, 0, "", 1, 20)
	if checks, uses := counts(); err != nil || checks != 1 || uses != 0 || pool.Total != 1 {
		t.Fatal("cancelled probe consumed mailbox or retried", err, pool.Total, checks, uses)
	}
}

func TestProxyGateDynamicBackupAfterFixedPrimary(t *testing.T) {
	ctx := t.Context()
	s, _ := registrationFlowFixture(t, "main_app")
	var fixed atomic.Int32
	primary := addTestProxy(t, s, "fixed", unavailableProxy(t, 502, &fixed))
	id, counts := gateProxy(t, s, "eof")
	v, err := s.Start(ctx, 1, StartInput{AsyncStart: true, EmailProvider: "manual", Email: "input@gmail.com", ProxyProfileID: primary.ID, AutoRotateProxy: true, BackupProxyIDs: []string{strconv.FormatUint(id, 10)}})
	if err != nil {
		t.Fatal(err)
	}
	v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return v.State != "starting" && v.State != "sending_otp" })
	checks, uses := counts()
	if fixed.Load() != 1 || checks != 2 || uses != 3 || v.State != "awaiting_otp" || len(v.Startup.ProxyChecks) != 3 {
		t.Fatal("unexpected attempts", fixed.Load(), checks, uses, v.State, v.ErrorCode)
	}
	probes := v.Startup.ProxyChecks
	if probes[0].Name != "fixed" || probes[1].Name != "dynamic" || probes[1].SIDChanged || !probes[2].SIDChanged {
		t.Fatal("profile and SID changes were conflated", probes)
	}
	_, _ = s.Cancel(ctx, v.SessionID, 1)
}
