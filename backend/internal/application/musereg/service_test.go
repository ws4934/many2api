package musereg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/infra/persistence/relational"
	"github.com/chenyme/grok2api/backend/internal/infra/runtime/memory"
)

func TestInviteCodeSelection(t *testing.T) {
	defaults, custom := []string{"default"}, []string{"custom"}
	cfg := Config{InviteCodes: defaults}
	for _, tc := range []struct {
		mode        string
		input, want []string
	}{
		{"", nil, defaults},
		{"", custom, custom},
		{"global", custom, defaults},
		{"custom", custom, custom},
		{"none", custom, nil},
		{"none", nil, nil},
	} {
		got, err := cfg.resolveInviteCodes(tc.mode, tc.input)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("unexpected invite selection for %q: %v", tc.mode, err)
		}
	}
	for _, mode := range []string{"custom", "invalid"} {
		if _, err := cfg.resolveInviteCodes(mode, []string{"  "}); err == nil {
			t.Errorf("%q must not silently use global codes", mode)
		}
	}
}

func TestConfigReloadAndAdmission(t *testing.T) {
	cfg := Config{MaxConcurrent: 2, InviteCodes: []string{"fixture"}}
	s := NewService(nil, nil, nil, nil, memory.NewDeviceSessionStore(), nil, cfg)
	var wg sync.WaitGroup
	var accepted atomic.Int32
	for range 32 {
		wg.Go(func() {
			s.UpdateRuntime(cfg, nil)
			s.Options()
			if s.reserveStart(t.Context()) == nil {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 2 {
		t.Fatalf("admitted %d", accepted.Load())
	}
	s.releaseStart()
	if err := s.reserveStart(t.Context()); err != nil {
		t.Fatal(err)
	}
	cfg.InviteCodes[0] = "changed"
	loaded, _ := s.snapshot()
	if loaded.InviteCodes[0] != "fixture" {
		t.Fatal("config shared mutable slices")
	}
}

func TestTerminalWriteFailureIsNotSuccess(t *testing.T) {
	s, session, payload := storageFixture(t, unavailableStore{memory.NewDeviceSessionStore()})
	s.active[session.ID] = struct{}{}
	payload.persistedStatus = "confirming"
	payload.Status = "done"
	_, err := s.finishSession(t.Context(), session, payload)
	if !errors.Is(err, ErrSessionStorage) || len(s.active) > 0 {
		t.Fatal("terminal failure did not release resources and return an error")
	}
}

func TestCheckOwnerBeforeDecrypt(t *testing.T) {
	ctx := t.Context()
	s, session, _ := storageFixture(t, memory.NewDeviceSessionStore())
	session.EncryptedState = "broken"
	if err := s.sessions.Create(ctx, session); err != nil {
		t.Fatal(err)
	}
	for _, adminID := range []uint64{0, 1} {
		for _, fn := range []func(context.Context, string, uint64) (SessionView, error){s.Get, s.Cancel, s.ResendOTP} {
			if _, err := fn(ctx, session.ID, adminID); !errors.Is(err, ErrSessionForbidden) {
				t.Fatalf("ownership check failed: %v", err)
			}
		}
		if _, err := s.SubmitOTP(ctx, session.ID, adminID, ""); !errors.Is(err, ErrSessionForbidden) {
			t.Fatalf("unexpected submission response: %v", err)
		}
	}
	if len(s.locks) != 0 {
		t.Fatal("rejected access left an orphan lock")
	}
	if _, err := s.Get(ctx, session.ID, session.AdminID); err != ErrSessionStorage {
		t.Fatal("invalid state must be a generic storage error")
	}
	if _, err := s.Start(ctx, 0, StartInput{}); err != ErrSessionForbidden {
		t.Fatal("missing administrator accepted")
	}
	if _, err := s.StartRebind(ctx, 0, RebindInput{}); err != ErrSessionForbidden {
		t.Fatal("missing administrator accepted")
	}
}

func TestSessionPrivacy(t *testing.T) {
	const legacy = `{
		"kind":"register","status":"awaiting_otp","accountId":7,
		"reg":{"email":"example@example.invalid","mailbox":"private-marker","csrf":"private-marker","identityKey":"private-marker",
			"frlAccessToken":"private-marker","acs":{"lsd":"private-marker"},"falcoUser":{"data":"private-marker"}},
		"logs":["landing=private-marker"],"errorCode":"private-marker","errorMessage":"private-marker",
		"inviteCodes":["private-marker"],"profile":{"dateOfBirth":"private-marker"},
		"rebindOldEmail":"private-marker","rebindNewEmail":"private-marker"}`
	for _, state := range []string{"cancelled", "blocked", "failed", "done"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			s, session := legacySession(t, legacy)
			_, payload, err := s.loadSession(ctx, session.ID, session.AdminID)
			if err != nil || payload.Reg.CSRFToken == "" || payload.Profile.DateOfBirth == "" {
				t.Fatalf("lost pending state: %v", err)
			}
			if state == "cancelled" {
				_, err = s.Cancel(ctx, session.ID, session.AdminID)
			} else {
				payload.Status = "confirming"
				if err = s.saveSession(ctx, session, payload); err != nil {
					t.Fatal(err)
				}
				payload.Status = state
				payload.Result = &ResultView{Email: payload.Reg.Email, VMID: "public-vm"}
				_, err = s.finishSession(ctx, session, payload)
			}
			if err != nil {
				t.Fatal(err)
			}
			stored, err := s.sessions.Get(ctx, session.ID, s.now())
			if err != nil {
				t.Fatal(err)
			}
			raw, err := s.cipher.Decrypt(stored.EncryptedState)
			if err != nil || strings.Contains(raw, "private-marker") {
				t.Fatal("terminal state retained private data", err)
			}
			view, err := s.Get(ctx, session.ID, session.AdminID)
			wantLogs := 2
			if state == "cancelled" {
				wantLogs = 1
			}
			if err != nil || view.State != state || len(view.Logs) != wantLogs {
				t.Fatalf("unexpected session state: %q, error: %v", view.State, err)
			}
			if state == "done" {
				if view.Result == nil || view.Result.VMID != "public-vm" || view.Result.AccountID != 7 {
					t.Fatal("lost public result")
				}
			} else if view.Result != nil || strings.Contains(raw, "public-vm") {
				t.Fatal("partial result exposed")
			}
		})
	}
}

func TestLegacyResultsAreRedactedOnRead(t *testing.T) {
	for _, raw := range []string{
		`{"status":"done","reg":{},"result":{"email":"public@example.invalid","frlAccessToken":"private-marker","hatchSess":"private-marker","vmEndpoint":"private-marker","inviteTried":[{"code":"private-marker"}]}}`,
		`{"status":"done","reg":{},"rebindResult":{"boundEmail":"public@example.invalid","contactPoints":[{"value":"private-marker"}]}}`,
		`{"status":"failed","reg":{},"logs":["private-marker"],"errorCode":"private-marker","errorMessage":"private-marker","result":{"email":"private-marker"}}`,
	} {
		s, session := legacySession(t, raw)
		view, err := s.Get(t.Context(), session.ID, session.AdminID)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(view)
		if err != nil || strings.Contains(string(data), "private-marker") || !strings.Contains(string(data), `"logs":[]`) {
			t.Fatal("unsafe or malformed response", err)
		}
		if view.State == "done" && (view.Result == nil || view.Result.Email != "public@example.invalid") {
			t.Fatal("legacy summary lost")
		}
		if view.State == "failed" && (view.ErrorMessage == "" || view.Result != nil) {
			t.Fatal("invalid failure summary")
		}
	}
}

type gmailTransport func(*http.Request) (*http.Response, error)

func (fn gmailTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func mockGmail(t *testing.T, status int, sendCode bool) {
	t.Helper()
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	var polls atomic.Int32
	http.DefaultTransport = gmailTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "gmail.googleapis.com" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ya29.") {
			return nil, errors.New("unexpected mailbox request")
		}
		body := `{"messages":[]}`
		if sendCode && polls.Add(1) > 1 {
			body = `{"messages":[{"id":"new"}]}`
			if strings.HasSuffix(r.URL.Path, "/new") {
				body = fmt.Sprintf(`{"internalDate":"%d","payload":{"headers":[{"name":"From","value":"no-reply@muse.ai"},{"name":"To","value":"selected@gmail.com"}]},"snippet":"Your confirmation code is 654321"}`, time.Now().UnixMilli())
			}
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
}

func TestAutoOTPRegistrationPersistsAndRunsWorker(t *testing.T) {
	ctx := t.Context()
	museServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			_, _ = io.WriteString(w, "<html></html>")
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/native/restart":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"csrf_token":"csrf1","saved_accounts":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/native/send-otp":
			if !strings.Contains(string(body), "selected@gmail.com") {
				t.Errorf("send-otp body = %s", body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"flow":"register","has_muse_account":false}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/native/confirm-otp":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"invalidCode"}`)
		default:
			t.Errorf("unexpected Muse request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer museServer.Close()
	mockGmail(t, http.StatusOK, true)
	s := registrationTestService(t, museServer.URL)
	result, err := s.ImportEmailPoolLines(ctx, []string{
		"first@gmail.com----ya29.first",
		"selected@gmail.com----ya29.private-marker",
	})
	if err != nil || result.Imported != 2 {
		t.Fatalf("import: %v", err)
	}
	input := StartInput{EmailProvider: "gmail", EmailPoolID: result.Entries[1].ID}
	view, err := s.Start(ctx, 1, input)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	raw, _ := json.Marshal(view)
	if view.State != "auto_waiting" || view.SessionID == "" || view.Email != "selected@gmail.com" || strings.Contains(string(raw), "private-marker") {
		t.Fatal("unexpected pooled session or credential leak")
	}
	if _, err := s.Start(ctx, 1, input); err == nil {
		t.Fatal("already claimed address must not fall back to another one")
	}
	entries, err := s.ListEmailPool(ctx, "gmail")
	if err != nil || entries[0].Status != "unused" || entries[1].UsedFor != "register:"+view.SessionID {
		t.Fatal("unexpected pool reservation", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := s.Get(ctx, view.SessionID, 1)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.State == "failed" && got.ErrorCode == "otp_invalid" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	got, _ := s.Get(ctx, view.SessionID, 1)
	t.Fatalf("auto worker did not complete: %#v", got)
}

func TestRegistrationRejectsRebindSourcesAndReleasesFailedPreflight(t *testing.T) {
	ctx := t.Context()
	mockGmail(t, http.StatusUnauthorized, false)
	s := registrationTestService(t, "http://127.0.0.1:1")
	for _, kind := range []string{"manual", "omnimail", "icloud", "domain", "icloud_relay", "icloud_token"} {
		var invalid InputError
		if _, err := s.Start(ctx, 1, StartInput{EmailProvider: kind}); !errors.As(err, &invalid) {
			t.Fatalf("%q should not be a registration provider: %v", kind, err)
		}
	}
	result, err := s.ImportEmailPoolLines(ctx, []string{"user@gmail.com----ya29.private-marker"})
	if err != nil {
		t.Fatal(err)
	}
	var invalid InputError
	if _, err := s.Start(ctx, 1, StartInput{EmailProvider: "gmail", EmailPoolID: result.Entries[0].ID}); !errors.As(err, &invalid) || strings.Contains(err.Error(), "private-marker") {
		t.Fatal("expected safe validation or mailbox error")
	}
	entries, err := s.ListEmailPool(ctx, "")
	if err != nil || len(entries) != 1 || entries[0].Status != "unused" || entries[0].UsedFor != "" {
		t.Fatal("failed preflight consumed an email")
	}
}

func TestBatchParsingAndLimitValidation(t *testing.T) {
	if item, err := parseBatchLine("user@gmail.com----cid----secret----refresh"); err != nil || item.Provider != "gmail" || item.Email != "user@gmail.com" {
		t.Fatalf("gmail oauth line: %#v err=%v", item, err)
	}
	if item, err := parseBatchLine("user@googlemail.com----ya29.token"); err != nil || item.Provider != "gmail" {
		t.Fatalf("gmail access token line: %#v err=%v", item, err)
	}
	for _, line := range []string{"user@outlook.com----a----b----c", "user@gmail.com", "alias@icloud.com----https://relay.example/token/alias@icloud.com", "bad-email"} {
		if _, err := parseBatchLine(line); err == nil {
			t.Fatalf("expected invalid batch line: %q", line)
		}
	}
	s := NewService(nil, nil, nil, nil, memory.NewDeviceSessionStore(), nil, Config{BatchMaxEmails: 2})
	_, err := s.StartBatch(t.Context(), 1, BatchInput{Lines: []string{
		"a@gmail.com----cid----secret----refresh",
		"b@gmail.com----cid----secret----refresh",
		"c@gmail.com----cid----secret----refresh",
	}})
	var inputErr InputError
	if !errors.As(err, &inputErr) || !strings.Contains(inputErr.Error(), "最多支持 2") {
		t.Fatalf("limit error = %#v", err)
	}
	_, err = s.StartBatch(t.Context(), 1, BatchInput{Lines: []string{"a@yahoo.com----cid----secret----refresh"}})
	if !errors.As(err, &inputErr) {
		t.Fatalf("provider error = %#v", err)
	}
	_, err = s.StartBatch(t.Context(), 1, BatchInput{Lines: []string{
		"a@gmail.com----cid----secret----refresh",
		"a@gmail.com----cid----secret----refresh",
	}})
	if !errors.As(err, &inputErr) || !strings.Contains(inputErr.Error(), "重复") {
		t.Fatalf("duplicate error = %#v", err)
	}
	if batchLimit(Config{}) != 20 {
		t.Fatal("default batch limit should be 20")
	}
}

func TestGmailOAuthAuthorizationStoresPoolCredential(t *testing.T) {
	ctx := t.Context()
	cipher := sessionTestCipher(t)
	db, err := relational.OpenSQLite(ctx, filepath.Join(t.TempDir(), "pool.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	pool := relational.NewEmailPoolRepository(db)
	var gotVerifier, gotCode, gotClient, gotRedirect string
	oauthServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			gotVerifier = r.Form.Get("code_verifier")
			gotCode = r.Form.Get("code")
			gotClient = r.Form.Get("client_id")
			gotRedirect = r.Form.Get("redirect_uri")
			_, _ = io.WriteString(w, `{"access_token":"ya29.access","refresh_token":"1//refresh-token","expires_in":3600}`)
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer ya29.access" {
				t.Errorf("userinfo auth = %q", r.Header.Get("Authorization"))
			}
			_, _ = io.WriteString(w, `{"email":"User@Gmail.com"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer oauthServer.Close()
	oldToken, oldUserInfo := gmailOAuthTokenURL, gmailOAuthUserInfoURL
	gmailOAuthTokenURL, gmailOAuthUserInfoURL = oauthServer.URL+"/token", oauthServer.URL+"/userinfo"
	t.Cleanup(func() { gmailOAuthTokenURL, gmailOAuthUserInfoURL = oldToken, oldUserInfo })

	s := NewService(nil, pool, nil, nil, relational.NewMuseTaskStore(db), cipher, Config{
		GmailOAuthClientID: "client-id", GmailOAuthClientSecret: "client-secret",
		GmailOAuthRedirectURI: "https://gateway.example/api/admin/v1/muse/email-pool/oauth/gmail/callback",
	})
	authorizeURL, err := s.StartGmailOAuth(ctx, 9, GmailOAuthStartInput{}, "")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(authorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	state := u.Query().Get("state")
	if state == "" || u.Query().Get("client_id") != "client-id" || u.Query().Get("code_challenge") == "" || u.Query().Get("access_type") != "offline" || !strings.Contains(u.Query().Get("scope"), "userinfo.email") {
		t.Fatalf("authorize url = %s", authorizeURL)
	}
	entry, err := s.CompleteGmailOAuth(ctx, state, "auth-code", "")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Email != "user@gmail.com" || entry.Kind != "gmail" || entry.Status != "unused" || !entry.HasCredential {
		t.Fatalf("entry = %#v", entry)
	}
	if gotCode != "auth-code" || gotClient != "client-id" || gotVerifier == "" {
		t.Fatalf("token exchange code=%q client=%q verifier=%q", gotCode, gotClient, gotVerifier)
	}
	rawEntries, err := pool.ListEmailPool(ctx, "gmail")
	if err != nil || len(rawEntries) != 1 || !strings.HasPrefix(rawEntries[0].Metadata, "enc:") || strings.Contains(rawEntries[0].Metadata, "1//refresh-token") {
		t.Fatalf("stored pool entry = %#v err=%v", rawEntries, err)
	}
	raw, err := s.decryptPoolCredential(rawEntries[0].Metadata)
	if err != nil || strings.Contains(raw, "client-secret") {
		t.Fatal("managed credential embeds application secret")
	}
	resolved, err := s.mailboxCredential(rawEntries[0], Config{GmailOAuthClientID: "client-id", GmailOAuthClientSecret: "rotated"})
	if err != nil || resolved != "client-id----rotated----1//refresh-token" {
		t.Fatal("rotation not applied")
	}
	if _, err := s.mailboxCredential(rawEntries[0], Config{GmailOAuthClientID: "client-id"}); err == nil {
		t.Fatal("cleared secret still usable")
	}
	if _, err := s.CompleteGmailOAuth(ctx, state, "auth-code", ""); err == nil {
		t.Fatal("OAuth state must be single-use")
	}

	// A loopback callback may never reach the server. Copying the full URL
	// must use the same verifier and the exact redirect URI sent to Google.
	oldVerifier := gotVerifier
	s.UpdateRuntime(Config{GmailOAuthClientID: "client-id", GmailOAuthClientSecret: "client-secret"}, nil)
	manual, err := s.StartGmailOAuth(ctx, 9, GmailOAuthStartInput{ManualCallback: true}, "https://gateway.example/automatic")
	if err != nil {
		t.Fatal(err)
	}
	m, err := url.Parse(manual)
	if err != nil || m.Query().Get("redirect_uri") != "http://127.0.0.1" {
		t.Fatal("wrong loopback redirect")
	}
	state = m.Query().Get("state")
	callback := "http://127.0.0.1/?state=" + state + "&code=4%2Fprivate-marker%2B1&scope=openid+email"
	if _, err = s.CompleteGmailOAuth(ctx, state, "private-marker", ""); !errors.Is(err, ErrGmailOAuthPasteRequired) {
		t.Fatal("public GET must not consume manual state")
	}
	for _, tc := range []struct {
		admin uint64
		raw   string
	}{
		{0, callback}, {10, callback}, {9, "private-marker"}, {9, "http://127.0.0.1/?state=" + state},
		{9, callback + "&code=other"}, {9, callback + "&state=other"}, {9, callback + "&error=denied"},
		{9, strings.Replace(callback, "127.0.0.1", "127.0.0.1:9000", 1)},
		{9, strings.Replace(callback, "127.0.0.1", "127.0.0.1@other.example", 1)},
		{9, strings.Replace(callback, "127.0.0.1", "other.example", 1)},
		{9, strings.Replace(callback, "/?", "/not-the-redirect?", 1)},
	} {
		if _, err := s.CompleteGmailOAuthURL(ctx, tc.admin, tc.raw); err == nil || strings.Contains(err.Error(), "private-marker") || gotVerifier != oldVerifier {
			t.Fatal("invalid callback accepted, leaked or exchanged")
		}
	}
	cfg, _ := s.snapshot()
	s = NewService(nil, pool, nil, nil, relational.NewMuseTaskStore(db), cipher, cfg)
	entry, err = s.CompleteGmailOAuthURL(ctx, 9, " "+callback+" ")
	if err != nil || entry.Email != "user@gmail.com" || gotCode != "4/private-marker+1" || gotRedirect != "http://127.0.0.1" || gotVerifier == oldVerifier || gotVerifier == "" {
		t.Fatal("manual callback did not exchange the original code with the correct session", err)
	}
	if _, err := s.CompleteGmailOAuthURL(ctx, 9, callback); err == nil {
		t.Fatal("replayed manual callback accepted")
	}

}

func TestGmailLoginProviderUsesPoolCredentialForAutoOTP(t *testing.T) {
	ctx := t.Context()
	s := registrationTestService(t, "http://127.0.0.1:1")
	if _, err := s.ImportEmailPoolLines(ctx, []string{"existing@gmail.com----ya29.fixture"}); err != nil {
		t.Fatal(err)
	}
	cfg, registrar := s.snapshot()
	reg := registrar.NewLoginState(7, "", cfg.DefaultLang, cfg.DefaultRegion, 0, "login-gmail-auto")
	provider, err := s.loginProvider(ctx, cfg, "auto", "existing@gmail.com", registrar, reg)
	if err != nil || provider.Name() != "gmail" {
		t.Fatalf("provider=%v err=%v", provider, err)
	}
	_ = provider.Close()
}
