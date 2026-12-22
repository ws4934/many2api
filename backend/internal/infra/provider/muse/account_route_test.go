package muse

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
)

func TestAccountOperationsCannotBypassProxy(t *testing.T) {
	a, c, _ := newTestAdapter(t, &fakeEngine{})
	a.UpdateConfig(Config{})
	var direct, proxied atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { direct.Add(1); w.WriteHeader(500) }))
	defer site.Close()
	a.sessionURL = site.URL + "/api/session"
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" {
			t.Error("not CONNECT")
		}
		proxied.Add(1)
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	encrypted, err := a.cipher.Encrypt(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	a.SetAccountProxy(func(ctx context.Context, cred account.Credential) (string, string, error) {
		return encrypted, "local", nil
	})
	ctx := t.Context()
	if _, err = a.RefreshCredential(ctx, c); err == nil {
		t.Error("refresh ignored proxy rejection")
	}
	if _, err = a.SyncAccountIdentity(ctx, c); err == nil {
		t.Error("account sync ignored proxy rejection")
	}
	if _, err = a.SyncQuota(ctx, c); err == nil {
		t.Error("quota ignored proxy rejection")
	}
	if direct.Load() != 0 || proxied.Load() != 3 {
		t.Fatal("unexpected requests", direct.Load(), proxied.Load())
	}
	a.SetAccountProxy(func(ctx context.Context, cred account.Credential) (string, string, error) {
		return "", "", errors.New("missing route")
	})
	if _, err = a.SyncQuota(ctx, c); err == nil || direct.Load() != 0 || proxied.Load() != 3 {
		t.Fatal("rerouted after a missing profile")
	}
}
