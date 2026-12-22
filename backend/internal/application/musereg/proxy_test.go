package musereg

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/egress"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
	"github.com/chenyme/grok2api/backend/internal/infra/persistence/relational"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

func registrationTestService(t *testing.T, site string) *Service {
	t.Helper()
	return newMuseTestService(t, site, true)
}

func newMuseTestService(t *testing.T, site string, guardRegistrationRoute bool) *Service {
	t.Helper()
	ctx := t.Context()
	scopes := egress.ExtensionScopes()
	scope := egress.Scope(account.ProviderMuse)
	egress.SetExtensionScopes([]egress.Scope{scope})
	t.Cleanup(func() { egress.SetExtensionScopes(scopes) })
	db, err := relational.OpenSQLite(ctx, filepath.Join(t.TempDir(), "proxies.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	cipher := sessionTestCipher(t)
	repo := relational.NewEgressRepository(db)
	if guardRegistrationRoute {
		public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Error("registration used a public egress node")
			w.WriteHeader(http.StatusBadGateway)
		}))
		t.Cleanup(public.Close)
		encrypted, err := cipher.Encrypt(public.URL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repo.CreateEgressNode(ctx, egress.Node{Name: "public", Scope: scope, Enabled: true, EncryptedProxyURL: encrypted}); err != nil {
			t.Fatal(err)
		}
	}
	registrar := museregister.NewRegistrar(infraegress.NewManager(repo, cipher), museregister.RegisterConfig{ProxyProbe: localTLSProbe(), SiteURL: site, BootstrapURL: site + "/bootstrap", AccountsCenterURL: site + "/ac"})
	accounts := accountapp.NewService(relational.NewAccountRepository(db), nil, nil, nil, nil, cipher, nil)
	s := NewService(registrar, relational.NewEmailPoolRepository(db), repo, accounts, relational.NewMuseTaskStore(db), cipher, Config{})
	// Existing Gmail fixtures are in-memory RoundTrippers, not network
	// destinations. Separate route tests exercise a real loopback mailbox.
	s.newMailbox = func(cfg emailprovider.Config) (emailprovider.Provider, error) {
		if cfg.Provider == "gmail" {
			cfg.DialContext = nil
		}
		return emailprovider.New(cfg)
	}
	return s
}

func addTestProxy(t *testing.T, s *Service, name, address string) egress.ProxyProfile {
	t.Helper()
	encrypted, err := s.cipher.Encrypt(address)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := s.profiles.CreateEgressProxyProfile(t.Context(), egress.ProxyProfile{Name: name, EncryptedProxyURL: encrypted})
	if err != nil {
		t.Fatal(err)
	}
	return profile
}

func TestRegistrationUsesOnlyTaskRouteThroughOTP(t *testing.T) {
	ctx := t.Context()
	var direct, proxied atomic.Int32
	serveMuse := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			_, _ = io.WriteString(w, "<html></html>")
		case "/api/auth/native/restart":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"csrf_token":"test"}`)
		case "/api/auth/native/send-otp":
			_, _ = io.WriteString(w, `{"flow":"register"}`)
		case "/api/auth/native/confirm-otp":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"invalidCode"}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct.Add(1)
		serveMuse(w, r)
	}))
	defer site.Close()
	// Serve the fake HTTP origin inside each authenticated CONNECT tunnel.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveProbe(t, w, r) {
			return
		}
		if r.Method != http.MethodConnect || r.Host != site.Listener.Addr().String() || r.Header.Get("Proxy-Authorization") == "" {
			t.Error("expected authenticated CONNECT to Muse")
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
		request, err := http.ReadRequest(rw.Reader)
		if err != nil {
			t.Error(err)
			return
		}
		_ = request.Body.Close()
		proxied.Add(1)
		rec := httptest.NewRecorder()
		serveMuse(rec, request)
		response := rec.Result()
		response.Close = true
		if err := response.Write(conn); err != nil {
			t.Error(err)
		}
	}))
	defer proxy.Close()
	s := registrationTestService(t, site.URL)
	mockGmail(t, http.StatusOK, false)
	if _, err := s.ImportEmailPoolLines(ctx, []string{"direct@gmail.com----ya29.first", "proxy@gmail.com----ya29.second"}); err != nil {
		t.Fatal(err)
	}
	view, err := s.Start(ctx, 1, StartInput{EmailProvider: "gmail"})
	if err != nil || direct.Load() != 3 {
		t.Fatalf("expected direct start: %v, calls %d", err, direct.Load())
	}
	if _, err := s.Cancel(ctx, view.SessionID, 1); err != nil {
		t.Fatal(err)
	}
	profile := addTestProxy(t, s, "login", "http://user:private-marker@"+proxy.Listener.Addr().String())
	view, err = s.Start(ctx, 1, StartInput{EmailProvider: "gmail", ProxyProfileID: profile.ID})
	if err != nil || proxied.Load() != 3 {
		t.Fatalf("expected proxied start: %v, calls %d", err, proxied.Load())
	}
	data, err := json.Marshal(view)
	if err != nil || strings.Contains(string(data), "private-marker") || strings.Contains(string(data), profile.EncryptedProxyURL) {
		t.Fatal("proxy secret in session response")
	}
	if err := s.profiles.DeleteEgressProxyProfile(ctx, profile.ID); err != nil {
		t.Fatal(err)
	}
	if resend, err := s.ResendOTP(ctx, view.SessionID, 1); err != nil || resend.ErrorCode != "" {
		t.Fatalf("resend failed: %v, %s", err, resend.ErrorCode)
	}
	done, err := s.SubmitOTP(ctx, view.SessionID, 1, "123456")
	if err != nil || done.ErrorCode != "otp_invalid" || proxied.Load() != 5 || direct.Load() != 3 {
		t.Fatalf("lost proxy after selection: %v, %s, proxied=%d direct=%d", err, done.ErrorCode, proxied.Load(), direct.Load())
	}
	_, payload, err := s.loadSession(ctx, view.SessionID, 1)
	if err != nil || payload.Reg.TaskProxy != nil {
		t.Fatal("terminal session retained proxy")
	}
	report, err := s.RegistrationStats(ctx)
	groups := report.Groups
	if err != nil || report.Totals.Total != 1 || report.Totals.Failures != 1 || len(groups) != 1 || groups[0].Name != "login" || len(groups[0].Results) != 1 || groups[0].Results[0].Outcome != account.MuseFail {
		t.Fatal("cancelled direct task counted or OTP failure lost", groups, err)
	}
}

func TestProxyConnectFailureIsNotAMuseResponse(t *testing.T) {
	ctx := t.Context()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Error("expected CONNECT")
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 502 private-marker\r\nContent-Length: 0\r\n\r\n")
	}))
	defer proxy.Close()
	s := registrationTestService(t, "https://example.invalid")
	mockGmail(t, http.StatusOK, false)
	if _, err := s.ImportEmailPoolLines(ctx, []string{"one@gmail.com----ya29.first"}); err != nil {
		t.Fatal(err)
	}
	profile := addTestProxy(t, s, "fixture", "http://test:private-marker@"+proxy.Listener.Addr().String())
	_, err := s.Start(ctx, 1, StartInput{ProxyProfileID: profile.ID})
	var failure *StartFailure
	if !errors.As(err, &failure) || failure.code != "muse_proxy_connect_502" || failure.Details().Upstream != nil ||
		!strings.Contains(failure.Error(), "代理 CONNECT：HTTP 502") || strings.Contains(failure.Error(), "private-marker") {
		t.Fatal("missing or unsafe proxy failure")
	}
	page, err := s.Records(ctx, 1, "failed", 1, 10)
	if err != nil || len(page.Items) != 1 || page.Items[0].ErrorMessage != failure.Error() {
		t.Fatal("missing proxy failure summary", err)
	}
	record, err := s.Record(ctx, 1, page.Items[0].ID)
	if err != nil || record.ErrorCode != failure.code || record.Upstream != nil || record.ErrorMessage != failure.Error() {
		t.Fatal("wrong proxy failure in registration history", err)
	}
	phases := failure.Details().Phases
	if len(phases) == 0 || phases[len(phases)-1].Stage != "tunnel" || len(record.Timeline) == 0 ||
		!slices.Equal(phases, record.Timeline[len(record.Timeline)-1].Phases) || len(page.Items[0].Timeline) != 0 {
		t.Fatalf("missing or inconsistent CONNECT timings: %+v", phases)
	}
}

func TestBatchValidatesBeforeClaimAndNeverFallsBack(t *testing.T) {
	ctx := t.Context()
	var rejected atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Error("expected proxy CONNECT")
		}
		rejected.Add(1)
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	mockGmail(t, http.StatusOK, false)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("registration fell back to direct")
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer site.Close()
	s := registrationTestService(t, site.URL)
	broken := addTestProxy(t, s, "broken", "private-marker")
	selected := addTestProxy(t, s, "selected", proxy.URL)
	lines := []string{"one@gmail.com----ya29.first", "two@gmail.com----ya29.second"}
	if _, err := s.ImportEmailPoolLines(ctx, lines); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uint64{broken.ID, selected.ID + 1} {
		var inputErr InputError
		if _, err := s.StartBatch(ctx, 1, BatchInput{UsePool: true, ProxyProfileID: id}); !errors.As(err, &inputErr) || strings.Contains(err.Error(), "private-marker") {
			t.Fatalf("bad profile was not rejected safely: %v", err)
		}
	}
	batch, err := s.StartBatch(ctx, 1, BatchInput{UsePool: true, ProxyProfileID: selected.ID})
	if err != nil || batch.Total != 2 {
		t.Fatalf("expected both mailboxes still available: total=%d err=%v", batch.Total, err)
	}
	if err := s.profiles.DeleteEgressProxyProfile(ctx, selected.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for batch.State == "running" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		batch, err = s.GetBatch(ctx, 1, batch.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if batch.Failed != 2 || rejected.Load() != 2 {
		t.Fatalf("expected both items to use the selected proxy: failed=%d, CONNECTs=%d", batch.Failed, rejected.Load())
	}
	report, err := s.RegistrationStats(ctx)
	groups := report.Groups
	if err != nil || report.Totals.Total != 2 || report.Totals.Failures != 2 || len(groups) != 1 || groups[0].Name != "selected" || groups[0].SuccessRate != 0 || len(groups[0].Results) != 2 {
		t.Fatalf("each failed connection should count once even after profile deletion: %v %v", groups, err)
	}
	for _, item := range batch.Items {
		if item.ErrorCode != "muse_proxy_connect_407" || !strings.Contains(item.ErrorMessage, "代理认证未通过") ||
			!strings.Contains(item.ErrorMessage, "HTTP 407") || item.Upstream != nil {
			t.Errorf("expected a safe proxy error for row %d, got %q", item.Index, item.ErrorCode)
		}
	}
}
