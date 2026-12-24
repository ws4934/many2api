package chatgpt

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

func TestImportWebSessionCookieFormats(t *testing.T) {
	a := &Adapter{}
	for name, input := range map[string]string{
		"cookie header": "next-auth.session-token=abc; other=value",
		"cookie object": `{"cookie":"next-auth.session-token=abc; other=value"}`,
		"cookie array":  `[{"name":"next-auth.session-token","value":"abc","domain":".chatgpt.com","path":"/","expirationDate":1893456000}]`,
		"cookies field": `{"cookies":[{"name":"next-auth.session-token","value":"abc","path":"/"}]}`,
		"session JSON":  `{"accessToken":"access","sessionToken":"session-jwe","expires":"2030-01-01T00:00:00Z","user":{"email":"a@example.com"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			seeds, err := a.ParseImportedCredentials([]byte(input))
			if err != nil || len(seeds) != 1 {
				t.Fatalf("seeds=%d err=%v", len(seeds), err)
			}
			seed := seeds[0]
			if seed.State["auth_kind"] != webSessionAuthKind || seed.RefreshToken == "" || !strings.Contains(seed.RefreshToken, "session-token") {
				t.Fatalf("seed = %+v", seed)
			}
		})
	}
	if _, err := a.ParseImportedCredentials([]byte(`{"cookie":"other=value"}`)); err == nil {
		t.Fatal("cookie without ChatGPT session cookie was accepted")
	}
}

func TestWebSessionCookieImportPrepareRefreshAndExport(t *testing.T) {
	const token1 = "eyJhbGciOiJub25lIn0.eyJleHAiOjQxMDI0NDQ4MDB9.sig"
	const token2 = "eyJhbGciOiJub25lIn0.eyJleHAiOjQxMDI0NDQ4MDB9.sig2"
	var calls atomic.Int32
	var lastCookie atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/session":
			calls.Add(1)
			lastCookie.Store(r.Header.Get("Cookie"))
			w.Header().Set("Content-Type", "application/json")
			if calls.Load() == 1 {
				w.Header().Add("Set-Cookie", "next-auth.session-token=rotated; Path=/; HttpOnly")
				_, _ = w.Write([]byte(`{"accessToken":"` + token1 + `","expires":"2030-01-01T00:00:00Z","user":{"id":"user-1","email":"a@example.com"}}`))
			} else {
				w.Header().Add("Set-Cookie", "next-auth.session-token=final; Path=/; HttpOnly")
				_, _ = w.Write([]byte(`{"accessToken":"` + token2 + `","sessionToken":"final-session","user":{"id":"user-1","email":"a@example.com"}}`))
			}
		case "/backend-api/me":
			if r.Header.Get("Authorization") != "Bearer "+token1 && r.Header.Get("Authorization") != "Bearer "+token2 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"id":"user-1","email":"a@example.com"}`))
		case "/backend-api/accounts/check/v4-2023-04-27":
			_, _ = w.Write([]byte(`{"accounts":{}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	a, _ := newTestAdapter(t, server)
	input := `[{"name":"next-auth.session-token","value":"initial","domain":"","path":"/"},{"name":"other","value":"keep","path":"/"}]`
	seeds, err := a.ParseImportedCredentials([]byte(input))
	if err != nil || len(seeds) != 1 {
		t.Fatalf("seeds=%d err=%v", len(seeds), err)
	}
	prepared, err := a.PrepareImportedCredential(context.Background(), seeds[0])
	if err != nil || prepared.AccessToken != token1 || prepared.Email != "a@example.com" || prepared.State["auth_kind"] != webSessionAuthKind || prepared.State["session_expires_at"] != "2030-01-01T00:00:00Z" {
		t.Fatalf("prepared=%+v err=%v", prepared, err)
	}
	if calls.Load() != 1 || !strings.Contains(lastCookie.Load().(string), "next-auth.session-token=initial") {
		t.Fatalf("session calls=%d cookie=%q", calls.Load(), lastCookie.Load())
	}
	var cookies []map[string]any
	if json.Unmarshal([]byte(prepared.RefreshToken), &cookies) != nil || !strings.Contains(prepared.RefreshToken, "rotated") {
		t.Fatalf("rotated cookies = %s", prepared.RefreshToken)
	}

	exported, err := a.MarshalCredentials([]provider.CredentialSeed{prepared})
	if err != nil {
		t.Fatal(err)
	}
	again, err := a.ParseImportedCredentials(exported)
	if err != nil || len(again) != 1 || again[0].State["auth_kind"] != webSessionAuthKind || !strings.Contains(again[0].RefreshToken, "rotated") {
		t.Fatalf("export round trip = %+v, %v", again, err)
	}

	credential := testCredential(t, a, credentials{AccessToken: prepared.AccessToken, WebSession: prepared.RefreshToken, DeviceID: prepared.State["device_id"], SessionID: prepared.State["session_id"], SessionExpiresAt: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)})
	if metadata := a.CredentialMetadata(credential); metadata.CredentialKind != webSessionCredentialKind || metadata.SessionExpiresAt == nil || metadata.SessionExpiresAt.Format("2006-01-02") != "2030-01-01" {
		t.Fatalf("metadata = %+v", metadata)
	}
	refreshed, err := a.RefreshCredential(context.Background(), credential)
	if err != nil || !refreshed.RefreshTokenRotated || refreshed.ExpiresAt.IsZero() {
		t.Fatalf("refreshed=%+v err=%v", refreshed, err)
	}
	next, err := a.decrypt(accountCredential(credential.ID, refreshed))
	if err != nil || next.AccessToken != token2 || next.WebSession == "" || next.RefreshToken != "" || next.ClientProfile != "" {
		t.Fatalf("next=%+v err=%v", next, err)
	}
	if calls.Load() != 2 || !strings.Contains(lastCookie.Load().(string), "next-auth.session-token=rotated") || !strings.Contains(next.WebSession, "final-session") {
		t.Fatalf("refresh calls=%d cookie=%q session=%s", calls.Load(), lastCookie.Load(), next.WebSession)
	}
}

func accountCredential(id uint64, refreshed provider.RefreshedCredential) account.Credential {
	return account.Credential{ID: id, Provider: account.ProviderChatGPT, AuthType: account.AuthTypeOAuth, EncryptedAccessToken: refreshed.EncryptedAccessToken, EncryptedRefreshToken: refreshed.EncryptedRefreshToken, EncryptedState: refreshed.EncryptedState}
}

func TestWebSessionMetadataAndInvalidCookie(t *testing.T) {
	a, _ := newTestAdapter(t, httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"session expired"}`))
	})))
	credential := testCredential(t, a, credentials{AccessToken: "AT", WebSession: `[{"name":"next-auth.session-token","value":"abc","path":"/"}]`})
	metadata := a.CredentialMetadata(credential)
	if metadata.CredentialKind != webSessionCredentialKind || metadata.RefreshUnsupported {
		t.Fatalf("metadata = %+v", metadata)
	}
	_, err := a.RefreshCredential(context.Background(), credential)
	refreshErr, ok := err.(*provider.CredentialRefreshError)
	if !ok || refreshErr.Code != "web_session_invalid" || !refreshErr.Permanent || refreshErr.Status != http.StatusUnauthorized {
		t.Fatalf("refresh err = %#v", err)
	}
}
