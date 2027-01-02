package emailprovider

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestOmniMailAPIKey(t *testing.T) {
	const key = "om_sk_fixture"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("missing API key")
		}
		switch r.URL.Path {
		case "/api/domains":
			io.WriteString(w, `{"domains":[{"name":"example.org","isActive":true}]}`)
		case "/api/icloud/accounts":
			io.WriteString(w, `{"accounts":[{"status":"active","id":"one"}]}`)
		case "/api/icloud/aliases":
			if r.URL.RawQuery != "accountId=one" {
				t.Error("expected a live alias request")
			}
			io.WriteString(w, `{"aliases":[{"email":"test@icloud.com","active":true}]}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	cfg := Config{Provider: "omnimail", OmniMailBaseURL: server.URL, OmniMailPassword: " " + key + " ", Pool: newPoolStub()}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	o := p.(*OmniMailProvider)
	defer o.Close()
	if domains, err := o.ActiveDomains(t.Context()); err != nil || len(domains) != 1 {
		t.Fatal("domains", err)
	}
	if _, err := o.SyncAliases(t.Context()); err != nil || requests.Load() != 3 {
		t.Fatal("sync", requests.Load(), err)
	}
	if err := o.Close(); err != nil || o.accessToken != "" || o.password != "" {
		t.Fatal("key retained after close")
	}
	cfg.OmniMailBaseURL = " "
	if _, err := New(cfg); err == nil {
		t.Fatal("accepted key without service URL")
	}
}

func TestOmniMailKeyFailureStopsRetries(t *testing.T) {
	for _, tc := range []struct {
		path   string
		status int
		want   error
	}{
		{"/api/icloud/aliases", 401, ErrOmniMailInvalidKey},
		{"/api/mailboxes", 403, ErrOmniMailForbidden},
		{"/api/messages", 401, ErrOmniMailInvalidKey},
		{"/api/messages/one", 403, ErrOmniMailForbidden},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var failures atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer om_sk_fixture" {
					t.Error("key did not take precedence over email")
				}
				switch r.URL.Path {
				case tc.path:
					failures.Add(1)
					http.Error(w, "private upstream response", tc.status)
				case "/api/domains":
					io.WriteString(w, `{"domains":[{"name":"a.test","isActive":true},{"name":"b.test","isActive":true}]}`)
				case "/api/messages":
					io.WriteString(w, `{"messages":[{"id":"one"}]}`)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			o := NewOmniMailProvider(Config{OmniMailBaseURL: server.URL, OmniMailEmail: "a@example.org", OmniMailPassword: "om_sk_fixture", ICloudAccountID: "one"}, "domain")
			defer o.Close()
			var err error
			switch tc.path {
			case "/api/icloud/aliases":
				_, err = o.SyncAliases(t.Context())
			case "/api/mailboxes":
				_, err = o.Prepare(t.Context(), "", "", "")
			default:
				_, _, err = o.WaitOTP(t.Context(), "a@example.org", "a@example.org", nil, time.Time{}, time.Second, 100*time.Millisecond, "", "")
			}
			if !errors.Is(err, tc.want) || failures.Load() != 1 {
				t.Fatalf("failures=%d err=%v", failures.Load(), err)
			}
		})
	}
}

func TestOmniMailPasswordRefreshesOnce(t *testing.T) {
	var logins atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/token":
			var body struct{ Email, Password string }
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Email != "test@example.org" || body.Password != " pw " {
				t.Error("login credentials changed")
			}
			fmt.Fprintf(w, `{"accessToken":"token-%d"}`, logins.Add(1))
		case "/api/domains":
			if r.Header.Get("Authorization") != "Bearer token-2" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			io.WriteString(w, `{"domains":[]}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	o := NewOmniMailProvider(Config{OmniMailBaseURL: server.URL, OmniMailEmail: "test@example.org", OmniMailPassword: " pw "}, "domain")
	defer o.Close()
	if _, err := o.ActiveDomains(t.Context()); err != nil || logins.Load() != 2 {
		t.Fatal("password refresh", logins.Load(), err)
	}
}
