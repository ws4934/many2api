package register

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	egressdomain "github.com/chenyme/grok2api/backend/internal/domain/egress"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
)

func pageTestRegistrar(t *testing.T, handler http.HandlerFunc) *Registrar {
	t.Helper()
	scopes := egressdomain.ExtensionScopes()
	egressdomain.SetExtensionScopes([]egressdomain.Scope{scope})
	t.Cleanup(func() { egressdomain.SetExtensionScopes(scopes) })
	cipher, err := security.NewCipher(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	site := httptest.NewServer(handler)
	t.Cleanup(site.Close)
	return NewRegistrar(infraegress.NewManager(egressRepositoryStub{}, cipher), RegisterConfig{SiteURL: site.URL})
}

func TestHomeRedirectsForRegisterAndLogin(t *testing.T) {
	for _, flow := range []string{"register", "login"} {
		t.Run(flow, func(t *testing.T) {
			var requests atomic.Int32
			r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
				requests.Add(1)
				switch req.URL.Path {
				case "/":
					if _, err := req.Cookie("locale"); err != nil {
						w.Header().Set("Set-Cookie", "locale=en; Path=/")
						w.Header().Set("Location", "/")
					} else {
						w.Header().Set("Location", "/en/start")
					}
					w.WriteHeader(307)
				case "/en/start":
					w.Header().Set("Location", "home?lang=en#ignore")
					w.WriteHeader(302)
				case "/en/home":
					if req.Method != "GET" || req.URL.RawQuery != "lang=en" || !strings.Contains(req.Header.Get("Cookie"), "locale=en") {
						t.Error("lost GET navigation state")
					}
					io.WriteString(w, "home")
				case "/api/auth/native/restart":
					// A redirect from the next POST must be surfaced, not replayed.
					w.Header().Set("Location", "/other?code=private-marker")
					w.WriteHeader(307)
				default:
					t.Error("unexpected redirect request")
					w.WriteHeader(404)
				}
			})
			reg := r.NewRegistration("fixture", "", "en", "", TaskProxy{})
			var err error
			if flow == "login" {
				reg = r.NewLoginState(1, "", "en", "", 0, "fixture")
				_, err = r.StartLogin(t.Context(), reg, "test@example.invalid", nil)
			} else {
				_, err = r.Start(t.Context(), reg, "test@example.invalid", nil)
			}
			var problem *RegistrationError
			if !errors.As(err, &problem) || problem.Code != "muse_restart_failed" || problem.Upstream == nil || problem.Upstream.Location != "/other" || requests.Load() != 5 {
				t.Fatalf("unexpected result %v after %d calls", err, requests.Load())
			}
		})
	}
}

func TestMuseAuthHomeRedirect(t *testing.T) {
	r := &Registrar{}
	start, _ := url.Parse("https://muse.ai/")
	reg := &RegistrationState{Cookies: applyRegistrationSetCookies(nil, []string{
		"hatch_sess=main; Secure; Path=/",
		"lang=en; Domain=.muse.ai; Secure; Path=/",
		"limited=one; Domain=.muse.ai; Secure; Path=/api",
	}, "muse.ai", time.Now())}
	const auth = "https://auth.muse.ai/aymh/"
	const relay = "https://login.region.muse.ai/continue"
	steps := []struct{ target, cookies, location string }{
		{start.String(), "hatch_sess=main; lang=en", auth},
		{auth, "lang=en", "/aymh/"},
		{auth, "lang=en; hatch_sess=auth", relay},
		{relay, "", "/continue"},
		{relay, "step=1", "https://muse.ai/ready"},
		{"https://muse.ai/ready", "hatch_sess=main; lang=en", ""},
	}
	calls := 0
	get := func(target, kind string, headers map[string]string) (*http.Response, []byte, error) {
		if calls >= len(steps) || target != steps[calls].target {
			t.Fatalf("unexpected hop %d: %s", calls, target)
		}
		u, _ := url.Parse(target)
		if calls > 0 && (kind != "html_site" || len(headers) != 0) {
			t.Fatalf("incorrect cross-origin headers at hop %d", calls)
		}
		if got := r.requestCookieHeader(reg.Cookies, u, kind); got != steps[calls].cookies {
			t.Fatalf("incorrect cookie scope at hop %d: %s", calls, got)
		}
		if calls == 1 {
			reg.Cookies = applyRegistrationSetCookies(reg.Cookies, []string{
				"hatch_sess=; Max-Age=0; Path=/",
				"hatch_sess=auth; Secure; Path=/",
				"bad=one; Domain=.ai",
				"bad=two; Domain=.meta.com",
			}, u.Hostname(), time.Now())
		}
		if calls == 3 {
			reg.Cookies = applyRegistrationSetCookies(reg.Cookies, []string{
				"step=1; Path=/; Secure",
				"hatch_sess=overwritten; Domain=.muse.ai; Secure; Path=/",
				"lang=; Domain=.muse.ai; Max-Age=0",
				"bad=three; Domain=auth.muse.ai",
			}, u.Hostname(), time.Now())
		}
		location := steps[calls].location
		calls++
		if location == "" {
			return &http.Response{StatusCode: 200}, []byte("home"), nil
		}
		return &http.Response{StatusCode: 307, Header: http.Header{"Location": {location}}}, nil, nil
	}
	resp, body, err := r.followPage(reg, start, "html", map[string]string{"Authorization": "fixture"}, get)
	if err != nil || calls != len(steps) || resp.StatusCode != 200 || string(body) != "home" {
		t.Fatalf("failed after %d hops: %v", calls, err)
	}
	if saved := museCookies(reg.Cookies); len(saved) != 3 || cookieValue(saved, cookieSession) != "main" || cookieValue(reg.Cookies, "bad") != "" {
		t.Fatal("authentication cookies contaminated the primary credential")
	}
}

func TestMusePageRedirectBoundary(t *testing.T) {
	const home = "https://muse.ai/"
	const auth = "https://auth.muse.ai/aymh/"
	for _, tc := range []struct {
		start, kind, target, code string
	}{
		{home, "html", "https://AUTH.MUSE.AI:443/", ""},
		{home, "html", "https://other.muse.ai/", ""},
		{home + "access", "html_same", auth, ""},
		{home + "access/disclosure", "html_same", "//eu-1.pages.muse.ai/terms", ""},
		{auth, "html_same", home, ""},
		{auth, "html_same", "https://notmuse.ai/", "muse_redirect_external"},
		{home, "html", "https://auth.muse.ai.attacker.invalid/", "muse_redirect_external"},
		{home, "html", "https://login..muse.ai/", "muse_redirect_external"},
		{home, "html", "http://auth.muse.ai/", "muse_redirect_external"},
		{home, "html", "https://auth.muse.ai:444/", "muse_redirect_external"},
		{home, "html", "https://user@auth.muse.ai/", "muse_redirect_invalid"},
		{"https://accountscenter.meta.com/", "accountscenter_html", auth, "muse_redirect_external"},
		{"https://custom.invalid/", "html", auth, "muse_redirect_external"},
	} {
		t.Run(tc.start+"->"+tc.target, func(t *testing.T) {
			start, _ := url.Parse(tc.start)
			calls := 0
			get := func(target, kind string, headers map[string]string) (*http.Response, []byte, error) {
				calls++
				if calls == 1 {
					return &http.Response{StatusCode: 307, Header: http.Header{"Location": {tc.target}}}, nil, nil
				}
				return &http.Response{StatusCode: 200}, nil, nil
			}
			_, _, err := (&Registrar{}).followPage(&RegistrationState{}, start, tc.kind, nil, get)
			var problem *RegistrationError
			if tc.code == "" {
				if err != nil || calls != 2 {
					t.Fatalf("trusted host not reached: %v", err)
				}
			} else if !errors.As(err, &problem) || problem.Code != tc.code || calls != 1 {
				t.Fatalf("unexpected result %v after %d calls", err, calls)
			}
		})
	}
}

func TestNavigationRedirectGuards(t *testing.T) {
	var foreignCalls atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { foreignCalls.Add(1) }))
	defer other.Close()
	for _, tc := range []struct {
		name, location, code string
		calls                int32
	}{
		{"cross-port", other.URL + "/welcome?lang=fr&token=private-marker", "muse_redirect_external", 1},
		{"cross-host", "//example.invalid/", "muse_redirect_external", 1},
		{"missing", "", "muse_redirect_missing", 1},
		{"invalid", "/%zz", "muse_redirect_invalid", 1},
		{"loop", "/#fragment", "muse_redirect_loop", 1},
		{"limit", "/next", "muse_redirect_limit", maxPageRedirects + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
				n := calls.Add(1)
				location := tc.location
				if tc.name == "limit" {
					location += strconv.Itoa(int(n))
				}
				if location != "" {
					w.Header().Set("Location", location)
				}
				w.WriteHeader(307)
			})
			reg := r.NewRegistration("test", "", "en", "", TaskProxy{})
			_, err := r.Start(t.Context(), reg, "test@example.invalid", nil)
			var problem *RegistrationError
			if !errors.As(err, &problem) || problem.Code != tc.code || calls.Load() != tc.calls || reg.OTPSendAttempted {
				t.Fatalf("unexpected result %v after %d calls", err, calls.Load())
			}
			if tc.name == "invalid" {
				if problem.Upstream != nil || strings.Contains(err.Error(), "%zz") {
					t.Fatal("client parse error leaked a URL or invented a response")
				}
			} else if problem.Upstream.HTTPStatus() != 307 {
				t.Fatal("lost original redirect status")
			}
			if tc.name == "cross-port" && problem.Upstream.Location != other.URL+"/welcome?lang=fr" {
				t.Error("missing or unsafe destination")
			}
		})
	}
	if foreignCalls.Load() != 0 {
		t.Fatal("followed a cross-origin redirect")
	}
}

func TestPageOriginAndStatuses(t *testing.T) {
	base, _ := url.Parse("https://example.test")
	for _, raw := range []string{"https://EXAMPLE.test:443/path", "http://example.test", "https://example.test:444", "https://example.test.attacker.invalid"} {
		to, _ := url.Parse(raw)
		if samePageOrigin(base, to) != (raw == "https://EXAMPLE.test:443/path") {
			t.Fatal(raw)
		}
	}
	for _, status := range []int{301, 302, 303, 307, 308} {
		if !pageRedirect(status) {
			t.Fatal(status)
		}
	}
	if pageRedirect(304) {
		t.Fatal("not modified is not a redirect")
	}
}

func TestRedirectLocationProjection(t *testing.T) {
	for raw, want := range map[string]string{
		"/zh-Hans/welcome.html?locale=zh-Hans-CN":                                                            "/zh-Hans/welcome.html?locale=zh-Hans-CN",
		"https://user:private-marker@example.test/en-US/login?lang=en-US&code=private-marker#private-marker": "https://example.test/en-US/login?lang=en-US",
		"/zh-CN/welcome?region=SG&state=private-marker":                                                      "/zh-CN/welcome?region=SG",
		"/reset/veryShort?access_token=abc":                                                                  "/reset/...",
		"/a%40example.test/123456":                                                                           "/.../...",
		"javascript:alert(1)":                                                                                "",
	} {
		reply := (&UpstreamResponse{Status: 307, Format: "empty", Location: raw}).Safe()
		if reply.Location != want || *reply.Safe() != *reply {
			t.Errorf("expected %q, got %q", want, reply.Location)
		}
	}
}
