package musereg

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
)

// startTestForwardProxy serves each HTTP CONNECT tunnel with one request and
// forwards it to the target. Each request opens a fresh CONNECT so tests can
// assert which exit handled it.
func startTestForwardProxy(t *testing.T, count *atomic.Int32) *httptest.Server {
	t.Helper()
	forward := &http.Transport{DisableKeepAlives: true}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("expected CONNECT, got %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			t.Error("mock proxy received a non-local target")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		count.Add(1)
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
		req, err := http.ReadRequest(rw.Reader)
		if err != nil {
			return
		}
		req.URL.Scheme, req.URL.Host = "http", r.Host
		req.RequestURI = ""
		resp, err := forward.RoundTrip(req)
		if err != nil {
			_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
			return
		}
		defer resp.Body.Close()
		_ = resp.Write(conn)
	}))
	t.Cleanup(proxy.Close)
	return proxy
}

func unavailableProxy(t *testing.T, status int, calls *atomic.Int32) string {
	t.Helper()
	p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
	}))
	t.Cleanup(p.Close)
	return p.URL
}

func TestProxySelectionIsExplicit(t *testing.T) {
	s := registrationTestService(t, "http://127.0.0.1:1")
	first := addTestProxy(t, s, "first", "http://127.0.0.1:1080")
	second := addTestProxy(t, s, "second", "http://127.0.0.1:1081")
	backup := strconv.FormatUint(second.ID, 10)
	for _, tc := range []struct {
		id     uint64
		enable bool
		ids    []string
		want   int
	}{
		{0, true, []string{backup}, 0},
		{first.ID, false, []string{backup}, 0},
		{first.ID, true, []string{backup}, 1},
		{first.ID, true, nil, -1},
		{first.ID, true, []string{"0"}, -1},
		{first.ID, true, []string{strconv.FormatUint(first.ID, 10)}, -1},
		{first.ID, true, []string{backup, backup}, -1},
		{first.ID, true, []string{"9999999"}, -1},
	} {
		route, backups, err := s.registrationRoutes(t.Context(), tc.id, tc.enable, tc.ids)
		if tc.want < 0 {
			var invalid InputError
			if !errors.As(err, &invalid) {
				t.Fatal("invalid route accepted", tc, err)
			}
			continue
		}
		if err != nil || len(backups) != tc.want || (tc.id == 0) != (route.GroupID == "direct") ||
			(tc.want == 1 && backups[0].GroupID != backup) {
			t.Fatal("unexpected proxy selection", tc, err)
		}
	}
}

func TestConnectFailoverAttribution(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(map[bool]string{false: "single", true: "batch"}[batch], func(t *testing.T) {
			ctx := t.Context()
			s, _ := registrationFlowFixture(t, "main_app")
			var bad, good, other atomic.Int32
			a := addTestProxy(t, s, "primary", unavailableProxy(t, 502, &bad))
			b := addTestProxy(t, s, "backup", unavailableProxy(t, 504, &bad))
			c := addTestProxy(t, s, "final", startTestForwardProxy(t, &good).URL)
			addTestProxy(t, s, "not-selected", unavailableProxy(t, 502, &other))
			ids := []string{strconv.FormatUint(b.ID, 10), strconv.FormatUint(c.ID, 10)}
			var row RecordView
			if batch {
				v, err := s.StartBatch(ctx, 1, BatchInput{UsePool: true, ProxyProfileID: a.ID, AutoRotateProxy: true, BackupProxyIDs: ids})
				if err != nil {
					t.Fatal(err)
				}
				done := waitBatch(t, s, v.ID)
				if done.Succeeded != 1 {
					t.Fatal("batch failed", done.Items[0].ErrorCode)
				}
				row, err = s.Record(ctx, 1, done.Items[0].SessionID)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				_, row = awaitRegistration(t, s, StartInput{ProxyProfileID: a.ID, AutoRotateProxy: true, BackupProxyIDs: ids})
			}
			if row.Status != "success" || row.Proxy != "final" || other.Load() != 0 || bad.Load() != 2 || good.Load() == 0 {
				t.Fatal("incorrect route", row.Status, row.Proxy, row.ErrorCode, bad.Load(), good.Load(), other.Load())
			}
			var transitions []string
			for _, ev := range row.Timeline {
				if ev.Step == "proxy_rotated" {
					if !strings.Contains(ev.Reason, "CONNECT") || len(ev.Phases) == 0 {
						t.Fatal("missing failure cause", ev.Reason)
					}
					transitions = append(transitions, ev.FromProxy+"->"+ev.ToProxy)
				}
			}
			if strings.Join(transitions, ",") != "primary->backup,backup->final" {
				t.Fatal(transitions)
			}
			report, err := s.RegistrationStats(ctx)
			if err != nil || report.Totals.Total != 1 || len(report.Groups) != 1 || report.Groups[0].ID != ids[1] || report.Groups[0].Name != "final" {
				t.Fatal(report, err)
			}
		})
	}
}

func TestAccessDecisionNeverChangesRoute(t *testing.T) {
	for _, tc := range []struct{ dest, result string }{
		{"waitlist", "waitlist"}, {"face_verification", "face"}, {"age_verification", "age"}, {"waitlist_joined", "waitlist"}, {"checkpoint", "checkpoint"}, {"geo", "failed"}, {"invalid", "failed"},
	} {
		t.Run(tc.dest, func(t *testing.T) {
			s, changes := registrationFixtureWithOverride(t, tc.dest, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/access" && tc.dest == "geo" {
					io.WriteString(w, `{"resolvedDestination":"main_app","status":{"isGeoGated":true,"hasHatchAccess":true}}`)
					return true
				}
				return false
			})
			var primary, backup atomic.Int32
			a := addTestProxy(t, s, "first", startTestForwardProxy(t, &primary).URL)
			b := addTestProxy(t, s, "backup", unavailableProxy(t, 502, &backup))
			view, row := awaitRegistration(t, s, StartInput{ProxyProfileID: a.ID, AutoRotateProxy: true, BackupProxyIDs: []string{strconv.FormatUint(b.ID, 10)}, AutoRebind: &RebindInput{EmailProvider: "manual", NewEmail: "new@example.org"}})
			if primary.Load() == 0 || backup.Load() != 0 || changes.Load() != 0 || view.RegistrationResult != tc.result || row.Status != tc.result || view.NextSessionID != "" {
				t.Fatal("unexpected access decision", view.State, view.RegistrationResult, row.Status, row.ErrorCode)
			}
			assertNoLocalAccount(t, s, row)
		})
	}
}

func TestNoReplayAfterUpstreamRequest(t *testing.T) {
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/", 502}, {"/api/auth/native/restart", 503}, {"/api/auth/native/send-otp", 429},
		{"/api/auth/native/confirm-otp", 500}, {"/api/auth/native/register-completion", 403},
		{"/api/auth/native/register-completion", 0}, {"/api/hatch/accept-tos", 403}, {"/bootstrap", 503},
	} {
		t.Run(tc.path+":"+strconv.Itoa(tc.status), func(t *testing.T) {
			var hits, primary, backup atomic.Int32
			s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != tc.path {
					return false
				}
				hits.Add(1)
				if tc.status == 0 {
					w.Header().Set("Content-Length", "120")
					io.WriteString(w, "truncated")
				} else {
					w.WriteHeader(tc.status)
				}
				return true
			})
			a := addTestProxy(t, s, "first", startTestForwardProxy(t, &primary).URL)
			b := addTestProxy(t, s, "backup", unavailableProxy(t, 502, &backup))
			input := StartInput{ProxyProfileID: a.ID, AutoRotateProxy: true, BackupProxyIDs: []string{strconv.FormatUint(b.ID, 10)}}
			if tc.path == "/" || strings.HasSuffix(tc.path, "/restart") || strings.HasSuffix(tc.path, "/send-otp") {
				if _, err := s.Start(t.Context(), 1, input); err == nil {
					t.Fatal("expected start failure")
				}
			} else {
				v, row := awaitRegistration(t, s, input)
				if row.Status != "failed" || v.AccountID != 0 {
					t.Fatal(row.Status)
				}
				uncertain := slices.ContainsFunc(row.Timeline, func(event account.MuseRecordEvent) bool {
					return event.Step == "submission_uncertain"
				})
				if uncertain != (tc.status == 0) {
					t.Fatal("response loss and explicit rejection must remain distinct", row.ErrorCode)
				}
				assertNoLocalAccount(t, s, row)
			}
			if hits.Load() != 1 || backup.Load() != 0 {
				t.Fatal("replayed upstream operation", hits.Load(), backup.Load())
			}
		})
	}
}

func TestOTPDeadlineStartsAfterDispatch(t *testing.T) {
	ctx := t.Context()
	var elapsed atomic.Int64
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			elapsed.Store(100)
		case "/api/auth/native/restart":
			w.WriteHeader(201)
			io.WriteString(w, `{"csrf_token":"test"}`)
		case "/api/auth/native/send-otp":
			io.WriteString(w, `{"flow":"register"}`)
		default:
			t.Error("unexpected request")
		}
	}))
	defer site.Close()
	s := registrationTestService(t, site.URL)
	now := time.Now().UTC().Truncate(time.Microsecond)
	s.now = func() time.Time { return now.Add(time.Duration(elapsed.Load()) * time.Second) }
	mockGmail(t, 200, false)
	if _, err := s.ImportEmailPoolLines(ctx, gmailLines); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	p := addTestProxy(t, s, "unused", unavailableProxy(t, 502, &calls))
	v, err := s.Start(ctx, 1, StartInput{AutoRotateProxy: true, BackupProxyIDs: []string{strconv.FormatUint(p.ID, 10)}})
	if err != nil {
		t.Fatal(err)
	}
	session, payload, err := s.loadSession(ctx, v.SessionID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if remaining := payload.Deadline.Sub(s.now()); remaining != s.cfg.OTPTimeout || calls.Load() != 0 {
		t.Fatal("unexpected deadline or route", remaining, calls.Load())
	}
	if _, err = s.Cancel(ctx, session.ID, 1); err != nil {
		t.Fatal(err)
	}
	s.resumeMailbox(ctx, session, payload)
	s.endPolling(session.ID, 1, "otp_timeout")
	view, err := s.Get(ctx, session.ID, 1)
	if err != nil || view.State != "cancelled" {
		t.Fatal("cancelled session was resurrected")
	}
	entries, err := s.ListEmailPool(ctx, "gmail")
	if err != nil || entries[0].State != emailpool.Review {
		t.Fatal("cancelled address was recycled", err)
	}
}

// A rejected login to the proxy is not a connectivity failure, and neither
// the failed task nor a later recovery may change the original attribution.
func TestProxyFailureRecordsFinalAttemptOnlyOnce(t *testing.T) {
	ctx := t.Context()
	s, _ := registrationFlowFixture(t, "main_app")
	var bad, rejected, unused atomic.Int32
	a := addTestProxy(t, s, "primary", unavailableProxy(t, 502, &bad))
	b := addTestProxy(t, s, "rejected", unavailableProxy(t, 407, &rejected))
	c := addTestProxy(t, s, "unused", unavailableProxy(t, 502, &unused))
	_, err := s.Start(ctx, 1, StartInput{ProxyProfileID: a.ID, AutoRotateProxy: true, BackupProxyIDs: []string{strconv.FormatUint(b.ID, 10), strconv.FormatUint(c.ID, 10)}})
	var failure *StartFailure
	if !errors.As(err, &failure) || failure.code != "muse_proxy_connect_407" || rejected.Load() != 1 || unused.Load() != 0 {
		t.Fatal("proxy authentication was retried or misclassified", err)
	}
	page, err := s.Records(ctx, 1, "failed", 1, 10)
	if err != nil || page.Total != 1 || page.Items[0].Proxy != "rejected" {
		t.Fatal("wrong failed route", err)
	}
	if err := s.recoverTasks(ctx); err != nil {
		t.Fatal(err)
	}
	report, err := s.RegistrationStats(ctx)
	if err != nil || report.Totals.Total != 1 || report.Totals.Failures != 1 || len(report.Groups) != 1 || report.Groups[0].ID != strconv.FormatUint(b.ID, 10) {
		t.Fatal("incorrect failure attribution", report, err)
	}
}

func TestFollowUpKeepsOnlyConfirmedRoute(t *testing.T) {
	ctx := t.Context()
	s, changes := registrationFlowFixture(t, "main_app")
	var bad, good atomic.Int32
	a := addTestProxy(t, s, "primary", unavailableProxy(t, 502, &bad))
	b := addTestProxy(t, s, "backup", startTestForwardProxy(t, &good).URL)
	first, err := s.Start(ctx, 1, StartInput{ProxyProfileID: a.ID, AutoRotateProxy: true, BackupProxyIDs: []string{strconv.FormatUint(b.ID, 10)}, AutoRebind: &RebindInput{EmailProvider: "manual", NewEmail: "new@example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	var parent SessionView
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		parent, err = s.Get(ctx, first.SessionID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if terminal(parent.State) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if parent.NextSessionID == "" || changes.Load() != 1 || bad.Load() != 1 {
		t.Fatal("missing or repeated change", parent.State, parent.ErrorCode)
	}
	_, child, err := s.loadSession(ctx, parent.NextSessionID, 1)
	if err != nil || child.Reg.TaskProxy == nil || child.Reg.TaskProxy.GroupName != "backup" || child.Reg.EgressAffinity != "muse_register_"+first.SessionID {
		t.Fatal("lost the confirmed registration route", err)
	}
	if _, err = s.Cancel(ctx, parent.NextSessionID, 1); err != nil {
		t.Fatal(err)
	}
	record, err := s.Record(ctx, 1, first.SessionID)
	if err != nil || record.Proxy != "backup" || record.Result != "success" || record.LastStep != "rebind_cancelled" {
		t.Fatal("wrong parent record", err)
	}
	report, err := s.RegistrationStats(ctx)
	if err != nil || report.Totals.Total != 1 || report.Totals.Successes != 1 || len(report.Groups) != 1 || report.Groups[0].Name != "backup" {
		t.Fatal("follow-up changed registration statistics", report, err)
	}
}
