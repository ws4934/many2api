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
