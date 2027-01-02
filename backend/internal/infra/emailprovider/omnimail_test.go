package emailprovider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tlsclient "github.com/bogdanfinn/tls-client"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

type poolStub struct {
	mu      sync.Mutex
	entries map[string]emailpool.Entry
}

func newPoolStub() *poolStub { return &poolStub{entries: map[string]emailpool.Entry{}} }

func (p *poolStub) key(kind, email string) string { return kind + "\x00" + strings.ToLower(email) }
func (p *poolStub) ListEmailPool(_ context.Context, kind string) ([]emailpool.Entry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []emailpool.Entry
	for _, entry := range p.entries {
		if kind == "" || entry.Kind == kind {
			out = append(out, entry)
		}
	}
	return out, nil
}
func (p *poolStub) MarkEmailPoolUsed(_ context.Context, kind, provider, email, domain, usedFor string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	p.entries[p.key(kind, email)] = emailpool.Entry{Kind: kind, Provider: provider, Email: strings.ToLower(email), Domain: domain, Status: emailpool.StatusUsed, UsedAt: &now, UsedFor: usedFor}
	return nil
}
func (p *poolStub) AddEmailPoolEntry(_ context.Context, value emailpool.Entry) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.key(value.Kind, value.Email)
	if _, ok := p.entries[k]; !ok {
		value.Status = emailpool.StatusUnused
		p.entries[k] = value
	}
	return nil
}
func (p *poolStub) ReleaseEmailPool(_ context.Context, kind, email string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if entry, ok := p.entries[p.key(kind, email)]; ok {
		entry.Status = emailpool.StatusUnused
		entry.UsedAt = nil
		p.entries[p.key(kind, email)] = entry
	}
	return nil
}
func (p *poolStub) IsEmailPoolUsed(_ context.Context, kind, email string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.entries[p.key(kind, email)]
	return ok && entry.Status == emailpool.StatusUsed, nil
}
func (p *poolStub) ReleaseEmailPoolByID(_ context.Context, id uint64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, entry := range p.entries {
		if entry.ID == id {
			entry.Status = emailpool.StatusUnused
			entry.UsedAt = nil
			entry.UsedFor = ""
			p.entries[k] = entry
		}
	}
	return nil
}
func (p *poolStub) ReleaseEmailPoolByEmail(_ context.Context, email string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, entry := range p.entries {
		if entry.Email == strings.ToLower(strings.TrimSpace(email)) {
			entry.Status = emailpool.StatusUnused
			entry.UsedAt = nil
			entry.UsedFor = ""
			p.entries[k] = entry
		}
	}
	return nil
}
func (p *poolStub) DeleteEmailPoolEntry(_ context.Context, id uint64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, entry := range p.entries {
		if entry.ID == id {
			delete(p.entries, k)
		}
	}
	return nil
}

func (p *poolStub) ClaimICloudAlias(_ context.Context, usedFor string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, entry := range p.entries {
		if entry.Kind == emailpool.KindICloud && entry.Status == emailpool.StatusUnused {
			entry.Status, entry.UsedFor = emailpool.StatusUsed, usedFor
			p.entries[k] = entry
			return entry.Email, nil
		}
	}
	return "", repository.ErrNotFound
}
func (p *poolStub) SyncICloudAliases(ctx context.Context, emails []string) (emailpool.AliasSync, error) {
	for _, email := range emails {
		_ = p.AddEmailPoolEntry(ctx, emailpool.Entry{Kind: emailpool.KindICloud, Email: email})
	}
	return emailpool.AliasSync{}, nil
}

func TestOmniMailDomainPrepareAndWaitOTP(t *testing.T) {
	var addedMailbox string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/token":
			_, _ = w.Write([]byte(`{"accessToken":"tok","refreshToken":"ref","expiresIn":900}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/domains":
			_, _ = w.Write([]byte(`{"domains":[{"name":"vlcase.com","isActive":true},{"name":"vovcase.com","isActive":true}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/mailboxes":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			addedMailbox, _ = body["address"].(string)
			_, _ = w.Write([]byte(`{"mailbox":{"address":"` + addedMailbox + `"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/messages":
			if r.URL.Query().Get("mailbox") == "" {
				t.Errorf("messages missing mailbox")
			}
			recipient := r.URL.Query().Get("recipient")
			payload, _ := json.Marshal(map[string]any{"messages": []map[string]any{{"id": "m1", "date": time.Now().UnixMilli(), "subject": "Your confirmation code", "preview": "code 654321", "recipients": []string{recipient}}}})
			_, _ = w.Write(payload)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	pool := newPoolStub()
	provider, err := New(Config{Provider: "omnimail", OmniMailBaseURL: server.URL, OmniMailEmail: "admin@example.com", OmniMailPassword: "pw", Pool: pool})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := provider.Prepare(context.Background(), "", "", "register:1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(prepared.Email, "muse") || (!strings.HasSuffix(prepared.Email, "@vlcase.com") && !strings.HasSuffix(prepared.Email, "@vovcase.com")) || prepared.Mailbox != prepared.Email {
		t.Fatalf("prepared = %#v", prepared)
	}
	if prepared.Email != addedMailbox {
		t.Fatalf("added mailbox = %q prepared = %q", addedMailbox, prepared.Email)
	}
	if used, _ := pool.IsEmailPoolUsed(context.Background(), emailpool.KindDomain, prepared.Email); !used {
		t.Fatalf("domain mailbox was not marked used")
	}
	code, _, err := provider.WaitOTP(context.Background(), prepared.Email, prepared.Mailbox, map[string]struct{}{}, time.Now().Add(-time.Second), 2*time.Second, 100*time.Millisecond, "", "")
	if err != nil || code != "654321" {
		t.Fatalf("WaitOTP code=%q err=%v", code, err)
	}
	_ = provider.Close()
}

func TestOmniMailICloudPicksUnusedAlias(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/token":
			_, _ = w.Write([]byte(`{"accessToken":"tok","expiresIn":900}`))
		case "/api/icloud/accounts":
			_, _ = w.Write([]byte(`{"accounts":[{"id":"icloud_1","status":"active"}]}`))
		case "/api/icloud/aliases":
			if r.URL.Query().Get("accountId") != "icloud_1" {
				t.Errorf("accountId = %q", r.URL.Query().Get("accountId"))
			}
			_, _ = w.Write([]byte(`{"aliases":[{"email":"used@icloud.com","active":true},{"email":"disabled@icloud.com","active":false},{"email":"unused@icloud.com","active":true}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	pool := newPoolStub()
	_ = pool.MarkEmailPoolUsed(context.Background(), emailpool.KindICloud, "omnimail", "used@icloud.com", "", "previous")
	provider, err := New(Config{Provider: "icloud", OmniMailBaseURL: server.URL, OmniMailEmail: "admin@example.com", OmniMailPassword: "pw", ICloudForward: "ws4934@vlcase.com", Pool: pool})
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	prepared, err := provider.Prepare(context.Background(), "", "", "register:2")
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Email != "unused@icloud.com" || prepared.Mailbox != "ws4934@vlcase.com" {
		t.Fatalf("prepared = %#v", prepared)
	}
	if used, _ := pool.IsEmailPoolUsed(context.Background(), emailpool.KindICloud, "unused@icloud.com"); !used {
		t.Fatalf("picked alias not marked used")
	}
}

func TestICloudUsesLocalInventoryAndWaitsForSlowList(t *testing.T) {
	var lists, accounts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/token":
			_, _ = w.Write([]byte(`{"accessToken":"tok","expiresIn":900}`))
		case "/api/icloud/accounts":
			accounts.Add(1)
		case "/api/icloud/aliases":
			lists.Add(1)
			time.Sleep(900 * time.Millisecond) // beyond the normal client timeout below
			_, _ = w.Write([]byte(`{"aliases":[{"email":"one@icloud.com","active":true},{"email":"two@icloud.com","active":true}]}`))
		}
	}))
	defer server.Close()
	pool := newPoolStub()
	seen := map[string]bool{}
	for i, wantLists := range []int32{1, 1} {
		provider := NewOmniMailProvider(Config{OmniMailBaseURL: server.URL, OmniMailEmail: "a@example.com", OmniMailPassword: "pw", ICloudForward: "f@example.com", ICloudAccountID: "fixed", Pool: pool}, emailpool.KindICloud)
		client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(), tlsclient.WithTimeoutMilliseconds(300))
		if err != nil {
			t.Fatal(err)
		}
		provider.client = client
		prepared, err := provider.Prepare(t.Context(), "", "", fmt.Sprint("task:", i))
		_ = provider.Close()
		if err != nil || !prepared.Reserved || seen[prepared.Email] {
			t.Fatalf("prepare %d: %+v err=%v", i, prepared, err)
		}
		seen[prepared.Email] = true
		if got := lists.Load(); got != wantLists {
			t.Fatalf("prepare %d: alias list requests = %d, want %d", i, got, wantLists)
		}
	}
	if accounts.Load() != 0 {
		t.Fatal("configured account still queried the account list")
	}
}

func TestWaitOTPPollsWithVersion(t *testing.T) {
	var versions []string
	details := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/messages/m1" {
			if details++; details == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte(`{"message":{"text":"code 123456","recipients":["a@example.com"]}}`))
			return
		}
		version := r.URL.Query().Get("version")
		versions = append(versions, version)
		switch {
		case len(versions) == 1:
			_, _ = w.Write([]byte(`{"messages":[],"version":7}`))
		case len(versions) == 2:
			_, _ = w.Write([]byte(`{"unchanged":true,"version":7}`))
		default: // the mail arrived; its body is unreadable on the first attempt
			_, _ = fmt.Fprintf(w, `{"version":8,"messages":[{"id":"m1","date":%d,"subject":"Hello","recipients":["a@example.com"]}]}`, time.Now().UnixMilli())
		}
	}))
	defer server.Close()
	provider := NewOmniMailProvider(Config{OmniMailBaseURL: server.URL, OmniMailPassword: "om_sk_fixture"}, "domain")
	defer provider.Close()
	code, _, err := provider.WaitOTP(t.Context(), "a@example.com", "a@example.com", nil, time.Now().Add(-time.Second), 2*time.Second, 10*time.Millisecond, "", "")
	if err != nil || code != "123456" || strings.Join(versions, ",") != ",7,7," {
		t.Fatalf("code=%q err=%v versions=%q", code, err, versions)
	}
}

func jsonNumber(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestOmniMailDoesNotForwardCredentials(t *testing.T) {
	var redirected atomic.Bool
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Store(true)
	}))
	defer second.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL, http.StatusTemporaryRedirect)
	}))
	defer first.Close()
	provider := NewOmniMailProvider(Config{OmniMailBaseURL: first.URL, OmniMailPassword: "synthetic-marker"}, "domain")
	defer provider.Close()
	err := provider.ensureLogin(t.Context())
	if err == nil || redirected.Load() || !strings.Contains(err.Error(), "307") {
		t.Fatalf("credential redirect was not rejected: %v", err)
	}
}

func TestOmniMailCloseDiscardsLateResponse(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		_, _ = w.Write([]byte(`{"accessToken":"synthetic-token"}`))
	}))
	defer server.Close()
	provider := NewOmniMailProvider(Config{OmniMailBaseURL: server.URL, OmniMailEmail: "sample@example.invalid", OmniMailPassword: "private-marker"}, "domain")
	done := make(chan error, 1)
	go func() { done <- provider.ensureLogin(t.Context()) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("local fixture unavailable: %v", err)
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("timeout waiting for local fixture")
	}
	_ = provider.Close()
	close(release)
	if err := <-done; !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("late response accepted: %v", err)
	}
	if provider.accessToken != "" || provider.password != "" || provider.loginEmail != "" {
		t.Fatal("credentials retained after close")
	}
	if err := provider.ensureLogin(t.Context()); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("closed provider accepted reuse: %v", err)
	}
}

func TestOmniMailSupportsEmailForLoginAutoOTP(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/token":
			_, _ = w.Write([]byte(`{"accessToken":"tok","expiresIn":900}`))
		case "/api/domains":
			_, _ = w.Write([]byte(`{"domains":[{"name":"vlcase.com","isActive":true},{"name":"disabled.com","isActive":false}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	domainProvider, err := New(Config{Provider: "omnimail", OmniMailBaseURL: server.URL, OmniMailEmail: "a@example.com", OmniMailPassword: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	checker := domainProvider.(interface {
		SupportsEmail(context.Context, string) (bool, error)
	})
	for _, tc := range []struct {
		email string
		want  bool
	}{{"a@vlcase.com", true}, {"A@VLCASE.COM", true}, {"a@disabled.com", false}, {"a@other.com", false}, {"a@icloud.com", false}} {
		got, err := checker.SupportsEmail(context.Background(), tc.email)
		if err != nil || got != tc.want {
			t.Fatalf("SupportsEmail(%q) = %v, %v want %v", tc.email, got, err, tc.want)
		}
	}
	_ = domainProvider.Close()
	icloudProvider, err := New(Config{Provider: "icloud", OmniMailBaseURL: server.URL, OmniMailEmail: "a@example.com", OmniMailPassword: "pw", ICloudForward: "ws4934@vlcase.com"})
	if err != nil {
		t.Fatal(err)
	}
	defer icloudProvider.Close()
	icloudChecker := icloudProvider.(interface {
		SupportsEmail(context.Context, string) (bool, error)
	})
	if ok, err := icloudChecker.SupportsEmail(context.Background(), "alias@icloud.com"); err != nil || !ok {
		t.Fatalf("icloud SupportsEmail = %v, %v", ok, err)
	}
}

func TestOmniMailDomainSelection(t *testing.T) {
	var added atomic.Int32
	var reject atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/token":
			_, _ = w.Write([]byte(`{"accessToken":"tok","expiresIn":900}`))
		case "/api/domains":
			_, _ = w.Write([]byte(`{"domains":[{"name":"vlcase.com","isActive":true},{"name":"vovcase.com","isActive":true},{"name":"off.com","isActive":false}]}`))
		case "/api/mailboxes":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			addr, _ := body["address"].(string)
			added.Add(1)
			if !strings.HasSuffix(addr, "@vlcase.com") && !strings.HasSuffix(addr, "@vovcase.com") {
				t.Error("created mailbox on inactive or unknown domain")
			}
			if reject.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"mailbox":{}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	prepare := func(domain string) (Prepared, error) {
		provider := NewOmniMailProvider(Config{OmniMailBaseURL: server.URL, OmniMailEmail: "a@example.com", OmniMailPassword: "pw", OmniMailDomain: domain}, "domain")
		defer provider.Close()
		return provider.Prepare(t.Context(), "", "", "rebind:test")
	}
	for _, domain := range []string{"off.com", "absent.com"} {
		if _, err := prepare(domain); !errors.Is(err, ErrDomainUnavailable) || added.Load() != 0 {
			t.Fatal("invalid selection fell back to another domain", err)
		}
	}
	fixed, err := prepare(" VOVCASE.COM ")
	if err != nil || !strings.HasSuffix(fixed.Email, "@vovcase.com") || fixed.Email != fixed.Mailbox {
		t.Fatal("wrong fixed domain", err)
	}
	reject.Store(true)
	if _, err := prepare("vlcase.com"); err == nil || added.Load() != 2 {
		t.Fatal("fixed domain should only attempt the selected domain")
	}
	if _, err := prepare(""); err == nil || added.Load() != 4 {
		t.Fatal("random choice should try each active domain on failure")
	}
	reject.Store(false)
	random, err := prepare("")
	if err != nil || random.Email == "" || random.Email != random.Mailbox {
		t.Fatal("could not allocate a random mailbox", err)
	}
}

func TestGmailProviderFetchesOTPWithAccessToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/gmail/v1/users/me/messages":
			if r.Header.Get("Authorization") != "Bearer ya29.test" {
				t.Errorf("auth = %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"messages":[{"id":"m1"}]}`))
		case "/gmail/v1/users/me/messages/m1":
			body := base64.RawURLEncoding.EncodeToString([]byte("Your confirmation code is 246810"))
			payload, _ := json.Marshal(map[string]any{
				"internalDate": fmt.Sprintf("%d", time.Now().UnixMilli()), "snippet": "Your confirmation code",
				"payload": map[string]any{"headers": []map[string]any{{"name": "Subject", "value": "Your confirmation code"}, {"name": "From", "value": "Muse <noreply@muse.ai>"}}, "body": map[string]any{"data": body}, "mimeType": "text/plain"},
			})
			_, _ = w.Write(payload)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	provider, err := NewGmailProvider(Config{Provider: "gmail", EmailCredential: "ya29.test"})
	if err != nil {
		t.Fatal(err)
	}
	g := provider.(*GmailProvider)
	g.apiBase = server.URL
	g.client = server.Client()
	prepared, err := g.Prepare(context.Background(), "user@gmail.com", "", "test")
	if err != nil || prepared.Email != "user@gmail.com" {
		t.Fatalf("Prepare = %#v err=%v", prepared, err)
	}
	code, _, err := g.WaitOTP(context.Background(), "user@gmail.com", "", map[string]struct{}{"old": {}}, time.Now().Add(-time.Minute), 2*time.Second, 50*time.Millisecond, "", "")
	if err != nil || code != "246810" {
		t.Fatalf("WaitOTP = %q err=%v", code, err)
	}
}

func TestICloudRelayProviderFetchesOTP(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			_, _ = w.Write([]byte(`<html>old mail</html>`))
			return
		}
		_, _ = w.Write([]byte(`<html><div class="subject">Muse confirmation code</div><pre>Your confirmation code is 135790</pre></html>`))
	}))
	defer server.Close()
	provider, err := NewICloudRelayProvider(Config{Provider: "icloud_relay", EmailCredential: server.URL + "/pickup/token/user@icloud.com"})
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := provider.Baseline(context.Background(), "user@icloud.com", "")
	if err != nil || len(baseline) != 1 {
		t.Fatalf("Baseline = %#v err=%v", baseline, err)
	}
	code, _, err := provider.WaitOTP(context.Background(), "user@icloud.com", "", baseline, time.Now().Add(-time.Minute), 2*time.Second, 50*time.Millisecond, "", "")
	if err != nil || code != "135790" {
		t.Fatalf("WaitOTP = %q err=%v", code, err)
	}
}

func TestBatchLineValidation(t *testing.T) {
	// batch parser lives in application/musereg; provider factory validation here.
	if _, err := NewGmailProvider(Config{Provider: "gmail", EmailCredential: "bad"}); err == nil {
		t.Fatal("invalid gmail credential accepted")
	}
	if _, err := NewGmailProvider(Config{Provider: "gmail", EmailCredential: "cid----secret----refresh"}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewICloudRelayProvider(Config{Provider: "icloud_relay", EmailCredential: "not-a-url"}); err == nil {
		t.Fatal("invalid icloud relay accepted")
	}
}

func (p *poolStub) SaveEmailPoolCredential(_ context.Context, value emailpool.Entry) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.key(value.Kind, value.Email)
	existing, ok := p.entries[k]
	if ok {
		existing.Provider = value.Provider
		existing.Domain = value.Domain
		existing.Metadata = value.Metadata
		p.entries[k] = existing
		return nil
	}
	value.Email = strings.ToLower(strings.TrimSpace(value.Email))
	value.Status = emailpool.StatusUnused
	p.entries[k] = value
	return nil
}

func TestOmniMailForwardedAliasUsesExactRecipientAndDestination(t *testing.T) {
	const alias = "private@icloud.com"
	const destination = "owner@example.org"
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/token":
			_, _ = io.WriteString(w, `{"accessToken":"fixture","expiresIn":900}`)
		case "/api/messages":
			q := r.URL.Query()
			if q.Get("mailbox") != destination || q.Get("recipient") != alias || q.Get("folder") != "inbox" {
				t.Error("forwarded mail must be scoped to the destination and original address")
			}
			if polls.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"messages":[]}`)
				return
			}
			_, _ = io.WriteString(w, `{"messages":[{"id":"one","recipients":["other@icloud.com"],"preview":"code 123456"},{"id":"two","recipients":["other@icloud.com"]}]}`)
		case "/api/messages/one":
			_, _ = io.WriteString(w, `{"message":{"recipients":["other@icloud.com"],"text":"code 123456"}}`)
		case "/api/messages/two":
			_, _ = io.WriteString(w, `{"message":{"recipients":["other@icloud.com"],"cc":["private@icloud.com"],"text":"code 654321"}}`)
		default:
			t.Errorf("existing aliases must not require an Apple account lookup: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	p, err := New(Config{Provider: "icloud", OmniMailBaseURL: server.URL, OmniMailEmail: "test@example.org", OmniMailPassword: "test", ICloudForward: destination})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx := t.Context()
	address, err := p.Prepare(ctx, alias, "", "rebind:1")
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := p.Baseline(ctx, address.Email, address.Mailbox)
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := p.WaitOTP(ctx, address.Email, address.Mailbox, baseline, time.Now(), time.Second, time.Millisecond*10, "", "")
	if err != nil || code != "654321" {
		t.Fatal("did not select the matching forwarded message", err)
	}
}

func TestMailRouteSupportsICloudRelay(t *testing.T) {
	route := MailRoute("icloud_relay")
	if route.Delivery != "icloud_relay" || route.Source != "icloud_relay" {
		t.Fatalf("route = %#v", route)
	}
	provider, err := New(Config{Provider: "icloud_relay", EmailCredential: "https://relay.example/token/user@icloud.com"})
	if err != nil || provider.Name() != "icloud_relay" {
		t.Fatalf("provider = %#v err=%v", provider, err)
	}
}
