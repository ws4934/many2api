package emailprovider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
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
	if !strings.HasPrefix(prepared.Email, "muse") || !strings.HasSuffix(prepared.Email, "@vlcase.com") || prepared.Mailbox != prepared.Email {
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
