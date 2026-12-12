package muse

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
)

func TestBrowserCookieMerge(t *testing.T) {
	now := time.Now()
	session := cdpCookie{Name: cookieSession, Value: "replacement", Domain: ".muse.ai", Path: "/", Secure: true, HTTPOnly: true, Expires: -1, SameSite: "None"}
	for _, tc := range []struct {
		name   string
		change func(*cdpCookie)
	}{
		{"foreign", func(c *cdpCookie) { c.Domain = "notmuse.ai" }},
		{"subdomain", func(c *cdpCookie) { c.Domain = "other.muse.ai" }},
		{"path", func(c *cdpCookie) { c.Path = "/api" }},
		{"insecure", func(c *cdpCookie) { c.Secure = false }},
		{"device", func(c *cdpCookie) { c.Name = "hatch_native_auth_device" }},
		{"empty", func(c *cdpCookie) { c.Value = "" }},
		{"expired", func(c *cdpCookie) { c.Expires = float64(now.Unix() - 10) }},
		{"unchanged", func(c *cdpCookie) { c.Value = "sess-1" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := session
			tc.change(&c)
			if got := mergeBrowserCookies(testJar, []cdpCookie{c}, now); !slices.Equal(got, testJar) {
				t.Fatal("unexpected mutation")
			}
		})
	}
	gateway := cdpCookie{Name: cookieGateway, Value: "gateway", Domain: "muse.ai", Path: "/", Secure: true, Expires: float64(now.Unix() + 900)}
	got := mergeBrowserCookies(testJar, []cdpCookie{session, gateway}, now)
	if len(got) != 4 || got[0].Value != "replacement" || got[0].Expires != 0 || got[0].SameSite != "no_restriction" || !got[0].HTTPOnly || !got[3].HostOnly || got[1] != testJar[1] || got[2] != testJar[2] || testJar[0].Value != "sess-1" {
		t.Fatal("bad merge or mutated input")
	}
	gateway.Expires += 500
	if next := mergeBrowserCookies(got, []cdpCookie{gateway}, now); next[3].Expires != gateway.Expires {
		t.Fatal("missed expiry extension")
	}
}

type browserCookieStore struct {
	material account.CredentialMaterial
	writes   int
}

func (b *browserCookieStore) GetCredentialMaterial(context.Context, uint64, account.Provider) (account.CredentialMaterial, error) {
	return b.material, nil
}
func (b *browserCookieStore) CommitMuseCookieRotation(ctx context.Context, c account.Credential, encrypted string) error {
	id, old := c.ID, c.EncryptedRefreshToken
	if ctx.Err() != nil || id != b.material.AccountID || old != b.material.EncryptedRefreshToken || old == encrypted {
		return errors.New("stale or canceled write")
	}
	b.material.EncryptedAccessToken, b.material.EncryptedRefreshToken = encrypted, encrypted
	b.writes++
	return nil
}

func TestLiveBrowserCookieRotation(t *testing.T) {
	p := blankPage(t, liveEngine(t))
	a, c, _ := newTestAdapter(t, &fakeEngine{})
	var logs bytes.Buffer
	p.log = slog.New(slog.NewJSONHandler(&logs, nil))
	store := &browserCookieStore{material: account.CredentialMaterial{Provider: c.Provider, AccountID: c.ID}}
	a.SetCookieStore(store)
	err := a.withSession(t.Context(), c, func(ctx context.Context, s session) error {
		// A renewal completed while waiting for the page slot.
		recent := parseCookieHeader("hatch_sess=before; hatch_native_auth_device=device")
		fresh, err := a.encryptJar(recent)
		if err != nil {
			return err
		}
		store.material.EncryptedAccessToken, store.material.EncryptedRefreshToken = fresh, fresh
		if err := s.Load(ctx, &s); err != nil {
			return err
		}
		if cookieValue(s.Cookies, cookieSession) != "before" {
			t.Fatal("stale page")
		}
		set := func(jar []cookie) {
			t.Helper()
			if err := p.cmd(ctx, "Network.setCookies", map[string]any{"cookies": cdpCookies(jar)}, nil); err != nil {
				t.Fatal(err)
			}
		}
		set(s.Cookies)
		p.captureCookies(ctx, &s)
		if store.writes != 0 {
			t.Fatal("unchanged jar saved")
		}
		changed := parseCookieHeader("hatch_sess=secret-one; hatch_gw=secret-two; ignored=no")
		changed[0].HTTPOnly = true
		changed[1].Expires = float64(time.Now().Unix() + 7200)
		set(changed)
		p.captureCookies(ctx, &s)
		if store.writes != 1 {
			t.Fatal("initial rotation lost")
		}
		set(parseCookieHeader("hatch_vml=secret-three"))
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		p.captureCookies(canceled, &s)
		p.captureCookies(ctx, &s)
		if store.writes != 2 {
			t.Fatalf("writes=%d", store.writes)
		}
		if err := s.Load(ctx, &s); err != nil {
			return err
		}
		if len(s.Cookies) != 4 || !s.Cookies[0].HTTPOnly || cookieValue(s.Cookies, cookieSession) != "secret-one" || cookieValue(s.Cookies, cookieGateway) != "secret-two" || cookieValue(s.Cookies, cookieVML) != "secret-three" || cookieValue(s.Cookies, "hatch_native_auth_device") != "device" {
			t.Fatal("retry did not load rotated jar")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "secret-") || !strings.Contains(logs.String(), "hatch_gw_expires_at") || !strings.Contains(logs.String(), `"hatch_sess_rotated":true`) {
		t.Fatal("unsafe or missing diagnostics")
	}
}

func TestSessionCookieScopeChangeDropsStaleHeaderValue(t *testing.T) {
	now := time.Now()
	jar := mergeSetCookies(testJar, []*http.Cookie{
		{Name: cookieSession, Value: "host-session", Secure: true, HttpOnly: true},
		{Name: cookieVML, Value: "host-vml", Secure: true, MaxAge: 172800},
	}, now)
	if header := cookieHeader(jar); strings.Count(header, "hatch_sess=") != 1 || strings.Contains(header, "sess-1") || !strings.Contains(header, "hatch_sess=host-session") || strings.Count(header, "hatch_vml=") != 1 || cookieValue(jar, cookieVML) != "host-vml" || !jar[0].HostOnly {
		t.Fatal("old domain cookie shadowed a host-only rotation")
	}
	if strings.Contains(cookieHeader(testJar), "vml-old") || jarExpiry(testJar).Before(now) {
		t.Fatal("expired workspace cookie used for renewal or scheduled immediately")
	}
}
