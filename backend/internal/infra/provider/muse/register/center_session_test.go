package register

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCenterSessionLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, code       string
		homes, refreshes int32
	}{
		{"valid", "", 1, 1}, {"expired", "accountscenter_login_required", 1, 1},
		{"bootstrap-failed", "muse_bootstrap_failed", 0, 1},
		{"callback", "accountscenter_callback_failed", 1, 1}, {"not-found", "accountscenter_bootstrap_failed", 1, 1},
		{"limited", "accountscenter_bootstrap_failed", 1, 1}, {"login-page", "accountscenter_login_required", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var homes, refreshes, queries atomic.Int32
			r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/ac/":
					homes.Add(1)
					if refreshes.Load() != 1 || !strings.Contains(req.Header.Get("Cookie"), "session=original") {
						t.Error("center opened before bootstrap or lost its stored session")
					}
					switch tc.name {
					case "expired":
						w.WriteHeader(401)
						return
					case "callback":
						http.Redirect(w, req, "/login/", 302)
						return
					case "login-page":
						http.Redirect(w, req, "/login/", 302)
						return
					case "not-found":
						w.WriteHeader(404)
						return
					case "limited":
						w.WriteHeader(429)
						return
					}
					w.Header().Add("Set-Cookie", "session=renewed; Path=/; Secure")
					io.WriteString(w, `<html>"DTSGInitialData",[],{"token":"fixture"}</html>`)
				case "/login/":
					if tc.name == "login-page" {
						io.WriteString(w, `<html>"DTSGInitialData",[],{"token":"login-page"}</html>`)
						return
					}
					http.Redirect(w, req, "/oidc/callback/?code=private-marker", 302)
				case "/oidc/callback/":
					w.WriteHeader(404)
					io.WriteString(w, `<html>"DTSGInitialData",[],{"token":"private-marker"}</html>`)
				case "/bootstrap":
					refreshes.Add(1)
					if req.Method != "POST" || req.FormValue("frl_access_token") != "fixture" || !strings.Contains(req.Header.Get("Cookie"), "only_muse=muse") || strings.Contains(req.Header.Get("Cookie"), "session=original") {
						t.Error("wrong bootstrap method or scope")
					}
					if tc.name == "bootstrap-failed" {
						w.Header().Set("Set-Cookie", "only_muse=unexpected; Domain=.muse.ai; Path=/")
						w.WriteHeader(503)
						return
					}
					io.WriteString(w, "ok")
				case "/ac/api/graphql/":
					queries.Add(1)
					if !strings.HasSuffix(req.FormValue("fb_api_req_friendly_name"), "Query") || !strings.Contains(req.Header.Get("Cookie"), "session=renewed") {
						t.Error("unexpected mutation or stale session")
					}
					io.WriteString(w, `{"data":{"fxcal_settings":{"contact_point_node":{"all_contact_points":[{"contact_point_type":"EMAIL","normalized_contact_point":"old@example.org","contact_point_status":"CONFIRMED"}]}}}}`)
				default:
					t.Error("unexpected endpoint")
				}
			})
			r.accountsCenterURL = r.siteURL + "/ac"
			r.bootstrapURL = r.siteURL + "/bootstrap"
			r.cookieHost = "muse.ai"
			reg := r.NewRegistration("fixture", "", "", "", TaskProxy{})
			reg.FrlAccessToken = "fixture"
			reg.Cookies = []cookie{{Name: "session", Value: "original", Domain: "accountscenter.meta.com", HostOnly: true, Path: "/"}, {Name: "only_muse", Value: "muse", Domain: ".muse.ai", Path: "/"}}
			saved := slices.Clone(reg.Cookies)
			emails, err := r.CheckBindings(t.Context(), reg)
			if homes.Load() != tc.homes || refreshes.Load() != tc.refreshes {
				t.Fatal("unexpected navigation", homes.Load(), refreshes.Load())
			}
			if tc.code != "" {
				if !slices.Equal(reg.Cookies, saved) {
					t.Fatal("failed bootstrap modified the original session")
				}
				var fail *RegistrationError
				if !errors.As(err, &fail) || fail.Code != tc.code || queries.Load() != 0 || reg.ACS != nil {
					t.Fatal("unexpected failure path", err)
				}
				if tc.name == "callback" && (fail.Upstream.HTTPStatus() != 404 || fail.Upstream.Location != "" || fail.Upstream.Message != "" || fail.Upstream.Format != "html") {
					t.Fatal("unsafe callback diagnostic")
				}
				return
			}
			if err != nil || len(emails) != 1 || !emails[0].Confirmed || queries.Load() != 3 {
				t.Fatal("incomplete read", err)
			}
			snapshot := MetaCookiesJSON(reg)
			if !strings.Contains(snapshot, "renewed") || strings.Contains(snapshot, "original") || strings.Contains(snapshot, "only_muse") {
				t.Fatal("wrong snapshot for binding commit")
			}
		})
	}
}

func TestCenterRequestScope(t *testing.T) {
	jar := []cookie{
		{Name: "fs", Value: "fixture", Domain: ".auth.meta.com", Secure: true, Path: "/"},
		{Name: "ps_l", Value: "fixture", Domain: ".auth.meta.com", Secure: true, Path: "/api"},
		{Name: "meta_csrf", Value: "host", Domain: ".auth.meta.com", HostOnly: true, Secure: true},
		{Name: "ps_n", Value: "expired", Domain: ".auth.meta.com", Secure: true, Expires: 1},
		{Name: "__Host-private", Value: "host", Domain: ".auth.meta.com", Secure: true},
		{Name: "unrelated", Value: "unrelated", Domain: ".auth.meta.com", Secure: true},
		{Name: "fs", Value: "muse", Domain: ".muse.ai", Secure: true},
		{Name: "ps_l", Value: "other", Domain: ".other.meta.com", Secure: true},
	}
	saved := slices.Clone(jar)
	for _, tc := range []struct{ raw, want string }{
		{accountsCenterBase + "/", "fs=fixture"},
		{accountsCenterBase + "/api/graphql/", "ps_l=fixture; fs=fixture"},
		{accountsCenterBase + "/oidc/callback/", ""},
		{accountsCenterBase + "/login/", ""},
		{"https://accountscenter.meta.com.example.org/", ""},
		{"https://other.meta.com/", "ps_l=other"},
		{"https://accountscenter.meta.com:444/", ""},
		{"http://accountscenter.meta.com/", ""},
	} {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		projected := centerRequestCookies(jar, u)
		if got := requestCookieHeader(projected, u.Hostname(), u.EscapedPath()); got != tc.want {
			t.Errorf("unexpected scope for %s: %s", tc.raw, got)
		}
	}
	if !slices.Equal(saved, jar) {
		t.Fatal("original cookie jar changed")
	}
	jar = append(jar, cookie{Name: "fs", Value: "local", Domain: "accountscenter.meta.com", HostOnly: true, Secure: true})
	u, _ := url.Parse(accountsCenterBase + "/")
	if got := requestCookieHeader(centerRequestCookies(jar, u), u.Hostname(), "/"); got != "fs=local" {
		t.Fatal("center cookie lost precedence")
	}
}
