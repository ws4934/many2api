package chatgpt

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
)

func TestMemorySwitchAndClearVerifiedWithoutReplay(t *testing.T) {
	var patches, deletes, reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("ChatGPT-Account-ID") != "workspace" || r.Method == "GET" && r.Header.Get("Oai-Ep-Cache-Bypass") != "true" {
			t.Error("missing account/cache header")
		}
		switch r.Method + " " + r.URL.RequestURI() {
		case "PATCH /backend-api/settings/account_user_setting?feature=m3m&value=false":
			patches.Add(1)
			w.WriteHeader(204)
		case "GET /backend-api/settings/user":
			fmt.Fprint(w, `{"nested":[{"M3M":{"value":{"is_enabled":"false"}}}]}`)
		case "DELETE /backend-api/settings/clear_account_user_memory":
			deletes.Add(1)
			w.WriteHeader(204)
		case "GET /backend-api/memories?include_memory_entries=true":
			if reads.Add(1) == 1 {
				fmt.Fprint(w, `{"memories":[]}`)
			} else {
				fmt.Fprint(w, `{"memories":[],"memory_num_tokens":0}`)
			}
		default:
			t.Error("unexpected memory call", r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	a, _ := newTestAdapter(t, server)
	c := testCredential(t, a, credentials{AccessToken: "fixture"})
	c.AuthStatus, c.TeamID = account.AuthStatusActive, "workspace"
	state, err := a.ManageMemory(t.Context(), c, account.MemoryDisable)
	if err != nil || state.Enabled == nil || *state.Enabled || state.CheckedAt == nil {
		t.Fatalf("switch=%+v err=%v", state, err)
	}
	c.Memory = state
	state, err = a.ManageMemory(t.Context(), c, account.MemoryClear)
	if err != nil || state.ClearStatus != "pending" || state.Enabled == nil || state.ClearedAt != nil {
		t.Fatalf("clear=%+v err=%v", state, err)
	}
	c.Memory = state
	state, err = a.ManageMemory(t.Context(), c, account.MemoryCheck)
	if err != nil || state.ClearStatus != "verified" || state.ClearedAt == nil || patches.Load() != 1 || deletes.Load() != 1 {
		t.Fatalf("verification=%+v err=%v", state, err)
	}
	c.AuthStatus = account.AuthStatusReauthRequired
	if _, err := a.ManageMemory(t.Context(), c, account.MemoryClear); err == nil || deletes.Load() != 1 {
		t.Fatal("invalid credential reached upstream")
	}
}

func TestMemorySwitchPrecedence(t *testing.T) {
	for _, v := range []any{
		map[string]any{"fallback": map[string]any{"m3m": false}, "active": map[string]any{"m3m": true}},
		map[string]any{"M3M": false, "m3m": true},
		map[string]any{"m3m": map[string]any{"enabled": false, "value": true}},
		map[string]any{"m3m": nil, "nested": map[string]any{"m3m": true}},
	} {
		if memorySwitch(v) != nil {
			t.Fatal("ambiguous switch", v)
		}
	}
	got := memorySwitch(map[string]any{"old": map[string]any{"nested": map[string]any{"m3m": false}}, "config": map[string]any{"m3m": "true"}})
	if got == nil || !*got {
		t.Fatal("shallower setting ignored")
	}
}

func TestMemoryUncertainDeleteCanVerifyWithoutSwitch(t *testing.T) {
	var deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "DELETE /backend-api/settings/clear_account_user_memory":
			deletes.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		case "GET /backend-api/settings/user":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "GET /backend-api/memories":
			fmt.Fprint(w, `{"memories":[],"memory_num_tokens":0}`)
		default:
			t.Error("unexpected call", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	a, _ := newTestAdapter(t, server)
	c := testCredential(t, a, credentials{AccessToken: "fixture"})
	c.AuthStatus, c.TeamID = account.AuthStatusActive, "workspace"
	state, err := a.ManageMemory(t.Context(), c, account.MemoryClear)
	if err != nil || state.ClearStatus != "pending" || deletes.Load() != 1 {
		t.Fatal(state, err, deletes.Load())
	}
	c.Memory = state
	state, err = a.ManageMemory(t.Context(), c, account.MemoryCheck)
	if err != nil || state.ClearStatus != "verified" || state.Enabled != nil || deletes.Load() != 1 {
		t.Fatal(state, err, deletes.Load())
	}
}
