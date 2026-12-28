package muse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

func TestMuseLoginRenewal(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name                  string
		age                   time.Duration
		oneTap, frl, oldDead  bool
		tapStatus             int
		tapReply, vm          string
		failures              int
		verifyFails           bool
		wantSess              string
		permanent, retry, tap bool
	}{
		{name: "young login is left alone", age: 4 * day, oneTap: true, wantSess: "old"},
		{name: "renewed before it lapses", age: 5*day + time.Hour, oneTap: true, wantSess: "tap", tap: true},
		{name: "refused early keeps the login", age: 6 * day, oneTap: true, tapReply: `{"one_tap":"unavailable"}`, wantSess: "old", tap: true},
		{name: "recovered after rejection", age: 4 * day, oneTap: true, oldDead: true, wantSess: "tap", tap: true},
		{name: "meta token without one-tap", age: 6 * day, frl: true, wantSess: "frl"},
		{name: "meta token after one-tap refusal", age: 4 * day, oneTap: true, frl: true, oldDead: true, tapReply: `{"registration_state":"two_factor_required"}`, wantSess: "frl", tap: true},
		{name: "nothing to renew with", age: 8 * day, oldDead: true, permanent: true},
		{name: "outage is retried", age: 4 * day, oneTap: true, oldDead: true, tapStatus: 503, retry: true, tap: true},
		{name: "outage is bounded", age: 4 * day, oneTap: true, oldDead: true, tapStatus: 503, failures: loginRenewRetries, permanent: true, tap: true},
		{name: "another account is refused", age: 6 * day, oneTap: true, vm: "vm-other", wantSess: "old", tap: true},
		{name: "issued login survives a failed check", age: 6 * day, oneTap: true, verifyFails: true, wantSess: "tap", retry: true, tap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taps := 0
			login := func(w http.ResponseWriter, value string) {
				w.Header().Add("Set-Cookie", "hatch_sess="+value+"; Domain=.muse.ai; Path=/; Max-Age=2592000; Secure; HttpOnly")
			}
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				cookies := r.Header.Get("Cookie")
				switch r.URL.Path {
				case "/api/session":
					old := strings.Contains(cookies, "hatch_sess=old")
					if old && tc.oldDead {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					if !old && tc.verifyFails {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					vm := "vm-1"
					if !old && tc.vm != "" {
						vm = tc.vm
					}
					fmt.Fprintf(w, `{"status":"assigned","vm_id":%q,"vm_state":"RUNNING"}`, vm)
				case "/api/auth/native/restart":
					w.WriteHeader(http.StatusCreated)
					fmt.Fprint(w, `{"csrf_token":"csrf"}`)
				case "/api/auth/native/saved-accounts":
					fmt.Fprint(w, `{"saved_accounts":[{"saved_account_id":"saved-1","one_tap_available":true}]}`)
				case "/api/auth/native/one-tap-login":
					taps++
					var body map[string]any
					if json.NewDecoder(r.Body).Decode(&body) != nil || body["saved_account_id"] != "saved-1" || r.Header.Get("X-Hatch-Csrf-Token") != "csrf" {
						t.Errorf("one-tap request = %v", body)
					}
					if tc.tapStatus != 0 {
						w.WriteHeader(tc.tapStatus)
						return
					}
					if tc.tapReply != "" {
						fmt.Fprint(w, tc.tapReply)
						return
					}
					login(w, "tap")
					fmt.Fprint(w, `{"success":true}`)
				case "/bootstrap":
					login(w, "frl")
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			}))
			defer site.Close()
			a, c, _ := newTestAdapter(t, &fakeEngine{})
			a.sessionURL, a.bootstrapURL = site.URL+"/api/session", site.URL+"/bootstrap"
			store := &browserCookieStore{}
			a.SetCookieStore(store)
			issued := time.Now().Add(-tc.age)
			jar := []cookie{{Name: cookieSession, Value: "old", Domain: ".muse.ai", Path: "/", Secure: true, Expires: float64(issued.Add(loginCookieAge).Unix())}}
			if tc.oneTap {
				jar = append(jar, cookie{Name: "__Host-hatch_one_tap", Value: "device", Domain: "muse.ai", HostOnly: true, Path: "/", Secure: true})
			}
			encrypted, err := a.encryptJar(jar)
			if err != nil {
				t.Fatal(err)
			}
			c.EncryptedAccessToken, c.EncryptedRefreshToken, c.UserID, c.RefreshFailureCount = encrypted, encrypted, "vm-1", tc.failures
			store.material = account.CredentialMaterial{Provider: c.Provider, AccountID: c.ID, EncryptedAccessToken: encrypted, EncryptedRefreshToken: encrypted}
			if tc.frl {
				if c.EncryptedState, err = a.cipher.Encrypt(`{"browser":"macos-intel","frl_access_token":"token"}`); err != nil {
					t.Fatal(err)
				}
			}
			got, err := a.RefreshCredential(context.Background(), c)
			if (taps > 0) != tc.tap {
				t.Fatalf("one-tap requests = %d", taps)
			}
			var failure *provider.CredentialRefreshError
			if tc.permanent || tc.retry {
				if !errors.As(err, &failure) || failure.Permanent != tc.permanent {
					t.Fatalf("err = %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if tc.wantSess == "" {
				return
			}
			stored, err := a.jar(got.EncryptedRefreshToken)
			if err != nil || cookieValue(stored, cookieSession) != tc.wantSess || tc.oneTap && cookieValue(stored, "__Host-hatch_one_tap") != "device" {
				t.Fatalf("login = %q, want %q (%v)", cookieValue(stored, cookieSession), tc.wantSess, err)
			}
		})
	}
}

func TestMuseMetadataShowsLoginExpiry(t *testing.T) {
	a, c, _ := newTestAdapter(t, &fakeEngine{})
	issued := time.Now().UTC().Truncate(time.Second)
	encrypted, err := a.encryptJar([]cookie{{Name: cookieSession, Value: "s", Domain: ".muse.ai", Path: "/", Expires: float64(issued.Add(loginCookieAge).Unix())}})
	if err != nil {
		t.Fatal(err)
	}
	c.EncryptedRefreshToken = encrypted
	if got := a.CredentialMetadata(c).SessionExpiresAt; got == nil || !got.Equal(issued.Add(loginLifetime)) {
		t.Fatalf("login expiry = %v", got)
	}
}
