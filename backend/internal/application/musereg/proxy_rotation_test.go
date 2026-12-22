package musereg

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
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
	return localForwardProxy(t, func(*http.Request) { count.Add(1) })
}

func localForwardProxy(t *testing.T, observe func(*http.Request)) *httptest.Server {
	t.Helper()
	forward := &http.Transport{DisableKeepAlives: true}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveProbe(t, w, r) {
			return
		}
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
		observe(r)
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
		{"waitlist", "waitlist"}, {"face_verification", "face"}, {"age_verification", "age"}, {"waitlist_joined", "waitlist"}, {"checkpoint", "checkpoint"}, {"geo", "blocked"}, {"invalid", "failed"},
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
				want := "failed"
				if tc.path == "/api/auth/native/register-completion" && tc.status == http.StatusForbidden {
					want = "blocked"
				}
				if row.Status != want || v.State != want || v.AccountID != 0 {
					t.Fatal(row.Status, v.State)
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
	s.endPolling(session.ID, 1, payload.revision, "otp_timeout")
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
	if err != nil || child.Reg.TaskProxy == nil || child.Reg.TaskProxy.GroupName != "backup" || child.Reg.EgressAffinity != "muse_register_"+first.SessionID+"_1" {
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

func mockStickyGmailImmediate(t *testing.T, email string) {
	t.Helper()
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	var polls atomic.Int32
	http.DefaultTransport = gmailTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"messages":[]}`
		switch {
		case strings.HasSuffix(r.URL.Path, "/users/me/messages"):
			if polls.Add(1) > 1 {
				body = `{"messages":[{"id":"new"}]}`
			}
		case strings.HasSuffix(r.URL.Path, "/messages/new"):
			body = fmt.Sprintf(`{"internalDate":"%d","payload":{"headers":[{"name":"From","value":"no-reply@muse.ai"},{"name":"To","value":%q}]},"snippet":"Your confirmation code is 654321"}`, time.Now().UnixMilli(), email)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
}

func startStickyForwardProxy(t *testing.T, users *[]string, mu *sync.Mutex) *httptest.Server {
	t.Helper()
	return localForwardProxy(t, func(r *http.Request) {
		if auth := r.Header.Get("Proxy-Authorization"); strings.HasPrefix(auth, "Basic ") {
			if decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(auth, "Basic ")); err == nil {
				user, _, _ := strings.Cut(string(decoded), ":")
				mu.Lock()
				*users = append(*users, user)
				mu.Unlock()
			}
		}
	})
}

func stickyRotationSite(t *testing.T, access func(w http.ResponseWriter, read int32) bool) *httptest.Server {
	t.Helper()
	var reads atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/access" && access != nil && access(w, reads.Add(1)) {
			return
		}
		switch r.URL.Path {
		case "/":
			_, _ = io.WriteString(w, "ok")
		case "/api/auth/native/restart":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"csrf_token":"fixture"}`)
		case "/api/auth/native/send-otp":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"flow":"register"}`)
		case "/api/auth/native/confirm-otp":
			_, _ = io.WriteString(w, `{"registration_state":"completion_required"}`)
		case "/api/auth/native/register-completion":
			w.Header().Add("Set-Cookie", "hatch_sess=session; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			_, _ = io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"token","frl_account_id":"id"}}`)
		case "/bootstrap":
			w.Header().Add("Set-Cookie", "datr=meta-datr; Domain=.auth.meta.com; Path=/")
			_, _ = io.WriteString(w, `<html>"disclosureText":"ok","disclosureVersion":"HATCH_ROW_v0"</html>`)
		case "/access":
			_, _ = io.WriteString(w, `{"resolvedDestination":"main_app","status":{"ccvStatus":"not_required","isGeoGated":false,"hasHatchAccess":true,"isTosAccepted":true}}`)
		case "/api/session":
			_, _ = io.WriteString(w, `{"status":"assigned","vm_id":"vm-test","vm_name":"vm-test","endpoint_url":"wss://vm-test.example"}`)
		case "/api/hatch/token":
			_, _ = io.WriteString(w, `{"token":"fixture"}`)
		case "/api/hatch/invite":
			_, _ = io.WriteString(w, `{"invite_state":"ELIGIBLE"}`)
		case "/api/auth/save-account", "/api/hatch/stateful-sharing", "/api/hatch/accept-tos", "/api/hatch/vm/wake", "/access/disclosure":
			_, _ = io.WriteString(w, `{"success":true}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(site.Close)
	return site
}

func TestStickyProxyRotatesSIDOnWaitlist(t *testing.T) {
	site := stickyRotationSite(t, func(w http.ResponseWriter, read int32) bool {
		if read == 2 || read == 3 {
			_, _ = io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"isTosAccepted":true,"hasHatchAccess":true}}`)
			return true
		}
		return false
	})
	mockStickyGmailImmediate(t, "sticky@gmail.com")
	s := registrationTestService(t, site.URL)
	var mu sync.Mutex
	var users []string
	proxy := startStickyForwardProxy(t, &users, &mu)
	profile := addTestProxy(t, s, "sticky", "http://user-{account}:pass@"+proxy.Listener.Addr().String())
	if route, backups, err := s.registrationRoutes(t.Context(), profile.ID, true, nil); err != nil || !route.Sticky || len(backups) != 0 {
		t.Fatalf("sticky proxy should allow zero backups: %#v %#v %v", route, backups, err)
	}
	if _, err := s.ImportEmailPoolLines(t.Context(), []string{"sticky@gmail.com----ya29.fixture"}); err != nil {
		t.Fatal(err)
	}
	view, row := awaitRegistration(t, s, StartInput{ProxyProfileID: profile.ID, AutoRotateProxy: true})
	if view.RegistrationResult != "success" || row.Status != "success" {
		t.Fatalf("result=%q state=%s row=%s err=%s", view.RegistrationResult, view.State, row.Status, view.ErrorCode)
	}
	mu.Lock()
	defer mu.Unlock()
	distinct := map[string]bool{}
	for _, user := range users {
		distinct[user] = true
	}
	if len(distinct) < 2 {
		t.Fatalf("sticky SID did not rotate: %v", users)
	}
	rotated := false
	for user := range distinct {
		if strings.HasSuffix(user, "_1") {
			rotated = true
		}
	}
	if !rotated {
		t.Fatalf("expected rotated affinity suffix _1, got %v", users)
	}
}

func TestStickyProxyDoesNotRotateOnHumanCheckpoint(t *testing.T) {
	site := stickyRotationSite(t, func(w http.ResponseWriter, _ int32) bool {
		_, _ = io.WriteString(w, `{"resolvedDestination":"face_verification","status":{"isTosAccepted":true,"hasHatchAccess":true}}`)
		return true
	})
	mockStickyGmailImmediate(t, "sticky@gmail.com")
	s := registrationTestService(t, site.URL)
	var mu sync.Mutex
	var users []string
	proxy := startStickyForwardProxy(t, &users, &mu)
	profile := addTestProxy(t, s, "sticky", "http://user-{account}:pass@"+proxy.Listener.Addr().String())
	if _, err := s.ImportEmailPoolLines(t.Context(), []string{"sticky@gmail.com----ya29.fixture"}); err != nil {
		t.Fatal(err)
	}
	view, row := awaitRegistration(t, s, StartInput{ProxyProfileID: profile.ID, AutoRotateProxy: true})
	if view.RegistrationResult != "face" || row.Status != "face" {
		t.Fatalf("result=%q state=%s row=%s err=%s", view.RegistrationResult, view.State, row.Status, view.ErrorCode)
	}
	mu.Lock()
	defer mu.Unlock()
	distinct := map[string]bool{}
	for _, user := range users {
		distinct[user] = true
	}
	if len(distinct) != 1 {
		t.Fatalf("human verification checkpoint must not rotate SID: %v", users)
	}
}

func TestStickyProxyKeepsIdentityOnRequestFailureOrOptOut(t *testing.T) {
	for _, tc := range []struct {
		name         string
		enabled      bool
		status       int
		body, result string
		reads        int32
	}{
		{"disabled", false, 200, `{"resolvedDestination":"waitlist","status":{"isTosAccepted":true}}`, "waitlist", 3},
		{"forbidden", true, 403, "", "failed", 2},
		{"rate limited", true, 429, "", "failed", 2},
		{"upstream unavailable", true, 503, "", "failed", 2},
		{"unknown response", true, 200, `{}`, "failed", 2},
		{"age", true, 200, `{"resolvedDestination":"age_verification","status":{"isAgeGated":true}}`, "age", 2},
		{"card", true, 200, `{"resolvedDestination":"checkpoint","status":{"ccvStatus":"ccv_required"}}`, "checkpoint", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads, backupCalls atomic.Int32
			s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/access" || reads.Add(1) == 1 {
					return false
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
				return true
			})
			var mu sync.Mutex
			var users []string
			proxy := startStickyForwardProxy(t, &users, &mu)
			profile := addTestProxy(t, s, "template", "http://user-{account}:pass@"+proxy.Listener.Addr().String())
			backup := addTestProxy(t, s, "backup", unavailableProxy(t, 502, &backupCalls))
			input := StartInput{ProxyProfileID: profile.ID, AutoRotateProxy: tc.enabled, BackupProxyIDs: []string{strconv.FormatUint(backup.ID, 10)}}
			view, row := awaitRegistration(t, s, input)
			if view.RegistrationResult != tc.result || row.Status != tc.result || reads.Load() != tc.reads || backupCalls.Load() != 0 {
				t.Fatalf("result=%s status=%s reads=%d backups=%d", view.RegistrationResult, row.Status, reads.Load(), backupCalls.Load())
			}
			for _, event := range row.Timeline {
				if event.Step == "proxy_rotated" || event.Step == "proxy_sid_rotated" {
					t.Fatalf("unexpected event %s", event.Step)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if len(users) == 0 || len(slices.Compact(users)) != 1 {
				t.Fatal("missing or changed proxy identity")
			}
		})
	}
}

func TestProxyTimelinePreservesSeparateChangesAndRedactsUnknownReasons(t *testing.T) {
	s := registrationTestService(t, "")
	ctx := t.Context()
	proxy, err := s.taskProxy(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	item := &batchItem{SessionID: "test-record", Email: "test@example.org"}
	if err := s.openRecords(ctx, 1, proxy, []*batchItem{item}, false, s.now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"access_error", "access_error", "private-marker"} {
		s.trace(1, item.SessionID, "proxy_sid_rotated", account.MuseRecordUpdate{Event: account.MuseRecordEvent{Reason: reason}})
	}
	row, err := s.Record(ctx, 1, item.SessionID)
	if err != nil || len(row.Timeline) != 4 {
		t.Fatal("lost timeline events", err)
	}
	for i, reason := range []string{"access_error", "access_error", ""} {
		ev := row.Timeline[i+1]
		if ev.Step != "proxy_sid_rotated" || ev.Reason != reason || ev.FromProxy != "" || ev.ToProxy != "" {
			t.Fatalf("incorrect SID event %d", i)
		}
	}
}

func TestStickyProxyRotatesSIDOnGeoStates(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"isGeoGated", `{"resolvedDestination":"main_app","status":{"isGeoGated":true,"hasHatchAccess":true}}`},
		{"waitlist_joined", `{"resolvedDestination":"waitlist_joined","status":{"isTosAccepted":true,"hasHatchAccess":true}}`},
	} {
		for _, phase := range []struct {
			name string
			read int32
		}{{"initial", 1}, {"after_terms", 2}} {
			t.Run(tc.name+"/"+phase.name, func(t *testing.T) {
				site := stickyRotationSite(t, func(w http.ResponseWriter, read int32) bool {
					if read == phase.read {
						_, _ = io.WriteString(w, tc.body)
						return true
					}
					return false
				})
				mockStickyGmailImmediate(t, "sticky@gmail.com")
				s := registrationTestService(t, site.URL)
				var mu sync.Mutex
				var users []string
				proxy := startStickyForwardProxy(t, &users, &mu)
				profile := addTestProxy(t, s, "sticky", "http://user-{account}:pass@"+proxy.Listener.Addr().String())
				if _, err := s.ImportEmailPoolLines(t.Context(), []string{"sticky@gmail.com----ya29.fixture"}); err != nil {
					t.Fatal(err)
				}
				view, row := awaitRegistration(t, s, StartInput{ProxyProfileID: profile.ID, AutoRotateProxy: true})
				if view.RegistrationResult != "success" || row.Status != "success" {
					t.Fatalf("result=%q state=%s row=%s err=%s", view.RegistrationResult, view.State, row.Status, view.ErrorCode)
				}
				mu.Lock()
				defer mu.Unlock()
				distinct := map[string]bool{}
				for _, user := range users {
					distinct[user] = true
				}
				if len(distinct) < 2 {
					t.Fatalf("SID did not rotate for %s/%s: %v", tc.name, phase.name, users)
				}
			})
		}
	}
}

func TestLoginWaitlistRotatesStickySID(t *testing.T) {
	ctx := t.Context()
	var loginPhase atomic.Bool
	var accessReads atomic.Int32
	s, _ := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		if !loginPhase.Load() {
			return false
		}
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, loginDispatchWithoutMuse)
			return true
		case "/api/auth/native/confirm-otp":
			_, _ = io.WriteString(w, selectionReply)
			return true
		case "/api/auth/native/select-account":
			w.Header().Add("Set-Cookie", "hatch_sess=fresh; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			_, _ = io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
			return true
		case "/access":
			if accessReads.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"resolvedDestination":"waitlist","status":{"hasHatchAccess":true,"isTosAccepted":true,"waitlistStatus":"waitlisted"}}`)
				return true
			}
		}
		return false
	}, false)
	var mu sync.Mutex
	var users []string
	proxy := startStickyForwardProxy(t, &users, &mu)
	profile := addTestProxy(t, s, "sticky-login", "http://user-{account}:pass@"+proxy.Listener.Addr().String())
	registered, _ := awaitRegistration(t, s, StartInput{ProxyProfileID: profile.ID, AutoRotateProxy: true})
	if registered.AccountID == 0 {
		t.Fatalf("registration failed: %s %s", registered.State, registered.ErrorCode)
	}
	loginPhase.Store(true)
	started, err := s.StartLogin(ctx, 1, LoginInput{AccountID: registered.AccountID, EmailProvider: "manual", AsyncStart: true, RetryProxySID: true})
	if err != nil {
		t.Fatal(err)
	}
	started = waitStart(t, s, started.SessionID, func(v SessionView) bool { return v.State == "awaiting_otp" || terminal(v.State) })
	if started.State != "awaiting_otp" {
		t.Fatalf("login did not await OTP: %s %s", started.State, started.ErrorCode)
	}
	done, err := s.SubmitOTP(ctx, started.SessionID, 1, "123456")
	if err != nil || done.State != "done" || done.RegistrationResult != "success" {
		t.Fatalf("login result=%s result=%q code=%s err=%v", done.State, done.RegistrationResult, done.ErrorCode, err)
	}
	mu.Lock()
	defer mu.Unlock()
	distinct := map[string]bool{}
	for _, user := range users {
		distinct[user] = true
	}
	if len(distinct) < 2 {
		t.Fatalf("login waitlist did not rotate SID: %v", users)
	}
}
