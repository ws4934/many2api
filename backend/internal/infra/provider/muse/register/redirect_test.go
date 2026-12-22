package register

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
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

func navigateForTest(t *testing.T, reg *RegistrationState, start, kind string, get func(*http.Request, bool) *http.Response) (*http.Response, string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, start, nil)
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{"Authorization": "never-forward", "Referer": "private"}
	resp, err := (&Registrar{}).navigate(reg, req, kind, headers, func(req *http.Request, external bool) (*http.Response, error) {
		if req.Response != nil && (req.Header.Get("Authorization") != "" || req.Header.Get("Referer") != "") {
			t.Fatal("forwarded initial headers")
		}
		result := get(req, external)
		if result.Body == nil {
			result.Body = http.NoBody
		}
		return result, nil
	})
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp, string(body), err
}

func TestMuseAuthHomeRedirect(t *testing.T) {
	const start = "https://muse.ai/"
	reg := &RegistrationState{Cookies: applyRegistrationSetCookies(nil, []string{
		"hatch_sess=main; Secure; Path=/",
		"lang=en; Domain=.muse.ai; Secure; Path=/",
		"limited=one; Domain=.muse.ai; Secure; Path=/api",
	}, "muse.ai", time.Now())}
	const auth = "https://auth.muse.ai/aymh/"
	const relay = "https://login.region.muse.ai/continue"
	steps := []struct{ target, cookies, location string }{
		{start, "hatch_sess=main; lang=en", auth},
		{auth, "lang=en", "/aymh/"},
		{auth, "lang=en; hatch_sess=auth", relay},
		{relay, "", "/continue"},
		{relay, "step=1", "https://muse.ai/ready"},
		{"https://muse.ai/ready", "hatch_sess=main; lang=en", ""},
	}
	calls := 0
	get := func(req *http.Request, external bool) *http.Response {
		target := req.URL.String()
		if calls >= len(steps) || target != steps[calls].target {
			t.Fatalf("unexpected hop %d: %s", calls, target)
		}
		if external || (calls > 0 && req.Header.Get("Sec-Fetch-Site") != "same-site" && req.Header.Get("Sec-Fetch-Site") != "same-origin") {
			t.Fatalf("incorrect cross-origin headers at hop %d", calls)
		}
		if got := req.Header.Get("Cookie"); got != steps[calls].cookies {
			t.Fatalf("incorrect cookie scope at hop %d: %s", calls, got)
		}
		h := make(http.Header)
		if calls == 1 {
			h["Set-Cookie"] = []string{
				"hatch_sess=; Max-Age=0; Path=/",
				"hatch_sess=auth; Secure; Path=/",
				"bad=one; Domain=.ai",
				"bad=two; Domain=.meta.com",
			}
		}
		if calls == 3 {
			h["Set-Cookie"] = []string{
				"step=1; Path=/; Secure",
				"hatch_sess=overwritten; Domain=.muse.ai; Secure; Path=/",
				"lang=; Domain=.muse.ai; Max-Age=0",
				"bad=three; Domain=auth.muse.ai",
			}
		}
		location := steps[calls].location
		calls++
		if location == "" {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("home"))}
		}
		h.Set("Location", location)
		return &http.Response{StatusCode: 307, Header: h}
	}
	resp, body, err := navigateForTest(t, reg, start, "html", get)
	if err != nil || calls != len(steps) || resp.StatusCode != 200 || body != "home" {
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
		{auth, "html_same", "https://notmuse.ai/", ""},
		{home, "html", "https://auth.muse.ai.attacker.invalid/", ""},
		{home, "html", "https://127.0.0.1/", "muse_redirect_unsafe"},
		{home, "html", "https://[::1]/", "muse_redirect_unsafe"},
		{home, "html", "https://169.254.169.254/", "muse_redirect_unsafe"},
		{home, "html", "https://login..muse.ai/", "muse_redirect_unsafe"},
		{home, "html", "http://auth.muse.ai/", "muse_redirect_unsafe"},
		{home, "html", "https://auth.muse.ai:444/", "muse_redirect_unsafe"},
		{home, "html", "https://user@auth.muse.ai/", "muse_redirect_invalid"},
		{"https://accountscenter.meta.com/", "accountscenter_html", auth, ""},
		{"https://custom.invalid/", "html", auth, ""},
	} {
		t.Run(tc.start+"->"+tc.target, func(t *testing.T) {
			calls := 0
			get := func(req *http.Request, external bool) *http.Response {
				calls++
				if calls == 1 {
					return &http.Response{StatusCode: 307, Header: http.Header{"Location": {tc.target}}}
				}
				return &http.Response{StatusCode: 200}
			}
			_, _, err := navigateForTest(t, &RegistrationState{}, tc.start, tc.kind, get)
			var problem *RegistrationError
			if tc.code == "" {
				if err != nil || calls != 2 {
					t.Fatalf("redirect target not reached: %v", err)
				}
			} else if !errors.As(err, &problem) || problem.Code != tc.code || calls != 1 {
				t.Fatalf("unexpected result %v after %d calls", err, calls)
			}
		})
	}
}

func TestCrossSitePageRedirects(t *testing.T) {
	const home = "https://muse.ai/"
	const auth = "https://auth.muse.ai/aymh/"
	const relay = "https://www.facebook.com/aymh/redirect-cycle/"
	const instagram = "https://www.instagram.com/aymh/redirect-cycle/?test=1"
	const meta = "https://auth.meta.com/aymh/redirect-cycle/"
	const callback = "https://another.example.org/callback?lang=en"
	reg := &RegistrationState{Cookies: []cookie{
		{Name: "hatch_sess", Value: "original", Domain: "muse.ai", HostOnly: true, Path: "/"},
		{Name: "saved", Value: "never-forward", Domain: ".facebook.com", Path: "/"},
	}}
	steps := []struct{ target, location, cookie string }{
		{home, auth, "hatch_sess=original"},
		{auth, relay, ""},
		{relay, "/aymh/redirect-cycle/", ""},
		{relay, instagram, "relay=one"},
		{instagram, meta, ""},
		{meta, callback, ""},
		{callback, auth + "?complete=1", ""},
		{auth + "?complete=1", home + "ready", ""},
		{home + "ready", "", "hatch_sess=original"},
	}
	calls := 0
	get := func(req *http.Request, external bool) *http.Response {
		target := req.URL.String()
		if calls >= len(steps) {
			t.Fatal("unexpected extra request")
		}
		step := steps[calls]
		if target != step.target || req.Header.Get("Cookie") != step.cookie {
			t.Fatalf("unexpected navigation or leaked headers at hop %d", calls)
		}
		if external != (target == relay || target == instagram || target == meta || target == callback) {
			t.Fatalf("wrong isolation at hop %d", calls)
		}
		if proxyResolvesSignInRelay(req, "socks5h://proxy.test:1080") != (target == relay || target == instagram || target == meta) {
			t.Fatalf("wrong name resolution at hop %d", calls)
		}
		calls++
		if step.location == "" {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ready"))}
		}
		h := http.Header{"Location": {step.location}}
		if target == relay {
			h.Add("Set-Cookie", "relay=one; Secure; Path=/aymh/")
			h.Add("Set-Cookie", "hatch_sess=wrong; Domain=.muse.ai; Path=/")
		}
		return &http.Response{StatusCode: 302, Header: h}
	}
	_, body, err := navigateForTest(t, reg, home, "html", get)
	if err != nil || calls != len(steps) || body != "ready" || len(reg.Cookies) != 2 || reg.Cookies[0].Value != "original" {
		t.Fatalf("wrong result after %d hops: %v", calls, err)
	}
}

func TestExternalLandingIsNotAnAccountDocument(t *testing.T) {
	const start = "https://accountscenter.meta.com/"
	reg := &RegistrationState{Cookies: []cookie{{Name: "state", Value: "private", Domain: ".meta.com", Path: "/"}}}
	get := func(req *http.Request, external bool) *http.Response {
		if req.URL.String() == start {
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"https://relay.example.org/"}}}
		}
		if !external || req.Header.Get("Cookie") != "" {
			t.Fatal("did not isolate the landing page")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("not an account document"))}
	}
	resp, body, err := navigateForTest(t, reg, start, "accountscenter_html", get)
	if err != nil || resp.StatusCode != 200 || len(body) != 0 {
		t.Fatalf("third-party page was trusted: %v", err)
	}
}

func TestPublicRedirectPinsOnlyPublicDNSAnswers(t *testing.T) {
	for _, tc := range []struct {
		answer  string
		allowed bool
	}{
		{"1.1.1.1", true}, {"127.0.0.1", false}, {"10.0.0.1", false}, {"::ffff:169.254.169.254", false}, {"198.18.0.42", false},
	} {
		req, _ := http.NewRequest(http.MethodGet, "https://relay.example.org/next?lang=en", nil)
		lookup := func(ctx context.Context, network, host string) ([]netip.Addr, error) {
			if host != "relay.example.org" {
				t.Fatal("incorrect DNS target")
			}
			return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr(tc.answer)}, nil
		}
		name, err := pinPublicPage(req, lookup)
		if !tc.allowed {
			if !errors.Is(err, errNonPublicPage) {
				t.Fatalf("accepted mixed DNS answer %s", tc.answer)
			}
		} else if err != nil || name != "relay.example.org" || req.Host != name || req.URL.Host != "8.8.8.8:443" || req.URL.RequestURI() != "/next?lang=en" {
			t.Fatalf("wrong HTTPS identity or pinned destination: %v", err)
		}
	}
}

func TestSignInRelayDNSBoundary(t *testing.T) {
	const proxy = "socks5h://proxy.test:1080"
	const relay = "https://www.facebook.com/aymh/redirect-cycle/"
	for _, tc := range []struct{ method, target, route string }{
		{"GET", relay, ""},
		{"POST", relay, proxy},
		{"GET", "https://www.facebook.com.example.org/aymh/redirect-cycle/", proxy},
		{"GET", "https://www.facebook.com/other", proxy},
		{"GET", "http://www.instagram.com/aymh/redirect-cycle/", proxy},
		{"GET", "https://auth.meta.com:8443/aymh/redirect-cycle/", proxy},
		{"GET", "https://198.18.0.42/aymh/redirect-cycle/", proxy},
	} {
		req, err := http.NewRequest(tc.method, tc.target, nil)
		if err != nil || proxyResolvesSignInRelay(req, tc.route) {
			t.Fatalf("unexpected relay routing for %s %s", tc.method, tc.target)
		}
	}
}

func TestSignInRelaySendsHostnameToSOCKS(t *testing.T) {
	// A loopback SOCKS server records the requested destination and stops
	// before opening any outbound connection.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	received := make(chan string, 1)
	go func() {
		c, err := listener.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		var buf [256]byte
		if _, err = io.ReadFull(c, buf[:2]); err != nil || buf[0] != 5 {
			return
		}
		if _, err = io.ReadFull(c, buf[:buf[1]]); err != nil {
			return
		}
		_, _ = c.Write([]byte{5, 0})
		if _, err = io.ReadFull(c, buf[:5]); err != nil || buf[3] != 3 {
			return
		}
		host := buf[:buf[4]]
		if _, err = io.ReadFull(c, host); err == nil {
			received <- string(host)
		}
	}()
	r := pageTestRegistrar(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected direct request") })
	cipher, err := security.NewCipher(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := cipher.Encrypt("socks5h://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	reg := r.NewRegistration("fixture", "", "en", "", TaskProxy{EncryptedProxyURL: encrypted})
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	_, _, err = r.do(ctx, reg, http.MethodGet, "https://www.facebook.com/aymh/redirect-cycle/?test=1", "html_cross", nil, nil)
	if err == nil {
		t.Fatal("test proxy unexpectedly connected")
	}
	select {
	case host := <-received:
		if host != "www.facebook.com" {
			t.Fatalf("unexpected target %q", host)
		}
	default:
		t.Fatal("proxy did not receive the original domain")
	}
}

func TestExternalPageUsesSelectedProxy(t *testing.T) {
	// The local proxy handles both hops itself, never dialing the target.
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodConnect || req.Header.Get("Cookie") != "" || req.Header.Get("Authorization") != "" {
			t.Error("unexpected proxy headers or method")
		}
		switch calls.Add(1) {
		case 1:
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
			in, err := http.ReadRequest(rw.Reader)
			if err != nil {
				t.Error(err)
				return
			}
			_ = in.Body.Close()
			_, _ = io.WriteString(conn, "HTTP/1.1 302 Found\r\nLocation: https://1.1.1.1/next\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		case 2:
			if req.Host != "1.1.1.1:443" {
				t.Errorf("unexpected target %s", req.Host)
			}
			w.WriteHeader(http.StatusBadGateway)
		default:
			t.Error("unexpected retry")
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer proxy.Close()
	r := pageTestRegistrar(t, func(http.ResponseWriter, *http.Request) { t.Error("bypassed proxy") })
	cipher, err := security.NewCipher(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := cipher.Encrypt(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	reg := r.NewRegistration("fixture", "", "en", "", TaskProxy{EncryptedProxyURL: encrypted})
	_, _, err = r.do(t.Context(), reg, http.MethodGet, r.siteURL+"/", "html", nil, nil)
	var wire *ConnectionFailure
	if calls.Load() != 2 || !errors.As(err, &wire) || len(wire.Phases) == 0 || wire.Phases[len(wire.Phases)-1].Stage != "tunnel" {
		t.Fatalf("expected failure at second CONNECT, calls=%d err=%v", calls.Load(), err)
	}
	var cause *RegistrationError
	if !errors.As(err, &cause) || cause.Code != "muse_proxy_connect_502" || cause.Upstream != nil {
		t.Fatal("tunnel rejection was lost or reported as a Muse response")
	}
}

func TestBootstrapRedirectsOpenLocationAsGET(t *testing.T) {
	var submissions, visits atomic.Int32
	r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/bootstrap":
			if req.Method != http.MethodPost || submissions.Add(1) != 1 {
				t.Error("unexpected bootstrap submission")
			}
			w.Header().Set("Location", "/landing")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/landing":
			body, _ := io.ReadAll(req.Body)
			if req.Method != http.MethodGet || len(body) != 0 || req.Header.Get("Content-Type") != "" {
				t.Error("bootstrap credentials replayed")
			}
			// An unchanged URL and cookie set do not prove a server-side loop.
			if visits.Add(1) == 1 {
				w.Header().Set("Location", "/landing")
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}
			io.WriteString(w, `{"disclosureText":"test terms","disclosureVersion":"v2"}`)
		default:
			t.Error("unexpected request")
		}
	})
	r.bootstrapURL = r.siteURL + "/bootstrap"
	reg := r.NewRegistration("test", "", "", "", TaskProxy{})
	reg.FrlAccessToken = "fixture"
	if err := r.bootstrapSession(t.Context(), reg, func(string) {}); err != nil || visits.Load() != 2 || submissions.Load() != 1 || reg.DisclosureVersion != "v2" {
		t.Fatal("bootstrap did not land on the expected document", err)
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
		{"cross-port", other.URL + "/welcome?lang=fr&token=private-marker", "muse_redirect_unsafe", 1},
		{"cross-host", "//example.invalid/", "muse_redirect_unsafe", 1},
		{"missing", "", "muse_redirect_missing", 1},
		{"invalid", "/%zz", "muse_redirect_invalid", 1},
		{"loop", "/#fragment", "muse_redirect_limit", 10},
		{"limit", "/next", "muse_redirect_limit", 10},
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

func TestTUNRelayAddressesStayScoped(t *testing.T) {
	for _, tc := range []struct {
		host, path, ip string
		allow          bool
	}{
		{"www.facebook.com", "/aymh/redirect-cycle/", "198.18.0.24", true},
		{"www.instagram.com", "/aymh/redirect-cycle/", "198.19.0.24", true},
		{"www.facebook.com", "/other", "198.18.1.2", false},
		{"fake.example", "/aymh/redirect-cycle/", "198.18.0.24", false},
		{"www.instagram.com", "/aymh/redirect-cycle/", "127.0.0.1", false},
	} {
		req, _ := http.NewRequest("GET", "https://"+tc.host+tc.path, nil)
		host, err := pinPublicPage(req, func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(tc.ip)}, nil
		})
		if (err == nil) != tc.allow || tc.allow && (host != tc.host || req.Host != tc.host || req.URL.Hostname() != tc.ip) {
			t.Fatal(tc, err)
		}
	}
}

func TestAccountsCenterReturnUsesScopedMetaLogin(t *testing.T) {
	const start = "https://accountscenter.meta.com/"
	const auth = "https://auth.meta.com/"
	const relay = "https://www.facebook.com/aymh/redirect-cycle/"
	reg := &RegistrationState{Cookies: []cookie{
		{Name: "auth", Value: "example", Domain: "auth.meta.com", HostOnly: true, Path: "/"},
		{Name: "center", Value: "example", Domain: "accountscenter.meta.com", HostOnly: true, Path: "/"},
	}}
	_, body, err := navigateForTest(t, reg, start, "accountscenter_html", func(req *http.Request, external bool) *http.Response {
		redirect := func(location string) *http.Response {
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": {location}}}
		}
		switch req.URL.String() {
		case start:
			return redirect(auth)
		case auth:
			if external || req.Header.Get("Cookie") != "auth=example" {
				t.Fatal("authorization hop must only use auth cookies")
			}
			return redirect(relay)
		case relay:
			if !external || req.Header.Get("Cookie") != "" {
				t.Fatal("relay received account cookies")
			}
			return redirect(start + "ready")
		default:
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ready"))}
		}
	})
	if err != nil || body != "ready" {
		t.Fatal(err)
	}
}
