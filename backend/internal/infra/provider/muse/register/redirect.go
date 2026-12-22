package register

import (
	"cmp"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/pkg/netguard"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

type sendRequest func(req *http.Request, external bool) (*http.Response, error)

// Apply the session jar on every first-party exchange, including intermediate
// redirect responses. Extra headers belong only to the original request.
func (r *Registrar) sendWithCookies(reg *RegistrationState, req *http.Request, kind string, extra map[string]string, send sendRequest) (*http.Response, error) {
	jar := &reg.Cookies
	host := cmp.Or(r.cookieHost, req.URL.Hostname())
	if strings.HasPrefix(kind, "accountscenter") {
		if reg.ACS == nil {
			reg.ACS = &AccountsCenterState{}
		}
		if reg.ACS.Cookies == nil {
			reg.ACS.Cookies = accountsCenterCookies(reg.Cookies)
		}
		jar = &reg.ACS.Cookies
		host = req.URL.Hostname()
		if r.cookieHost != "" && publicPageHost(req.URL) != "auth.meta.com" {
			host = "accountscenter.meta.com"
		}
	}
	outgoing := *jar
	if reg.ACS != nil && reg.FrlAccessToken != "" && req.Response == nil &&
		(kind == "accountscenter_html" || kind == "accountscenter_graphql") {
		outgoing = centerRequestCookies(outgoing, req.URL)
	}
	if cookies := requestCookieHeader(outgoing, host, req.URL.EscapedPath()); cookies != "" {
		req.Header.Set("Cookie", cookies)
	}
	if req.Response == nil {
		for k, v := range extra {
			req.Header.Set(k, v)
		}
	}
	resp, err := send(req, false)
	if err == nil {
		*jar = applyRegistrationSetCookies(*jar, resp.Header.Values("Set-Cookie"), host, time.Now())
	}
	return resp, err
}

func ambiguousLocation(resp *http.Response) bool {
	return len(resp.Header.Values("Location")) > 1 || strings.Contains(resp.Header.Get("Location"), "\\")
}

type pageTransport func(*http.Request) (*http.Response, error)

func (send pageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return send(req)
}

// net/http owns redirect resolution, response cleanup and the redirect limit.
// The transport scopes cookies and headers per destination on the same lease.
// Only document GETs enter this client; a redirect cannot replay a submission.
func (r *Registrar) navigate(reg *RegistrationState, initial *http.Request, kind string, extra map[string]string, send sendRequest) (*http.Response, error) {
	origin := initial.URL
	var bootstrap *url.URL
	if kind == "html_cross" {
		// The first URL following a bootstrap POST is itself a Location.
		var err error
		origin, err = url.Parse(r.siteURL)
		if err != nil {
			return nil, err
		}
		bootstrap, err = url.Parse(r.bootstrapURL)
		if err != nil {
			return nil, err
		}
	}
	var jar *cookiejar.Jar
	client := http.Client{Transport: pageTransport(func(req *http.Request) (*http.Response, error) {
		u := req.URL
		sameOrigin := samePageOrigin(origin, u)
		sameSite := kind != "accountscenter_html" && museCookieSite(origin) && museCookieSite(u)
		metaAuth := kind == "accountscenter_html" && publicPageHost(origin) == "accountscenter.meta.com" && publicPageHost(u) == "auth.meta.com"
		external := !sameOrigin && !sameSite && !metaAuth && !(bootstrap != nil && samePageOrigin(bootstrap, u))
		if u.User != nil || u.Opaque != "" || (!sameOrigin && publicPageHost(u) == "") {
			code := "muse_redirect_unsafe"
			if u.User != nil || u.Opaque != "" {
				code = "muse_redirect_invalid"
			}
			if req.Response != nil {
				return nil, startHTTPError(req.Response, nil, code)
			}
			return nil, regErr(http.StatusBadGateway, code, "跳转地址无效", false)
		}

		// Never let a copied Cookie, Authorization or a signed Referer survive
		// into the next hop. The initial headers contain browser defaults only.
		wire := req.Clone(req.Context())
		wire.Header = initial.Header.Clone()
		if req.Response != nil {
			site := "cross-site"
			if samePageOrigin(req.Response.Request.URL, u) {
				site = "same-origin"
			} else if (sameSite && museCookieSite(req.Response.Request.URL)) || (kind == "accountscenter_html" && isCenterHost(req.Response.Request.URL) && isCenterHost(u)) {
				site = "same-site"
			}
			wire.Header.Set("Sec-Fetch-Site", site)
		}
		var resp *http.Response
		var err error
		if external {
			if jar == nil {
				jar, _ = cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
			}
			for _, c := range jar.Cookies(u) {
				wire.AddCookie(c)
			}
			resp, err = send(wire, true)
		} else {
			resp, err = r.sendWithCookies(reg, wire, kind, extra, send)
		}
		if err != nil {
			return nil, err
		}
		resp.Request = req
		if external {
			jar.SetCookies(u, resp.Cookies())
			// A relay document is never an account or product access decision.
			if resp.StatusCode == http.StatusOK {
				_ = resp.Body.Close()
				resp.Body, resp.ContentLength = http.NoBody, 0
			}
		}
		if pageRedirect(resp.StatusCode) && ambiguousLocation(resp) {
			_ = resp.Body.Close()
			return nil, startHTTPError(resp, nil, "muse_redirect_invalid")
		}
		return resp, nil
	})}
	resp, err := client.Do(initial)
	if err != nil {
		if resp != nil {
			return nil, startHTTPError(resp, nil, "muse_redirect_limit")
		}
		// Do not expose the URL that Client.Do adds to transport errors.
		if cause, ok := err.(*url.Error); ok {
			return nil, cause.Err
		}
		return nil, err
	}
	if pageRedirect(resp.StatusCode) {
		_ = resp.Body.Close()
		return nil, startHTTPError(resp, nil, "muse_redirect_missing")
	}
	return resp, nil
}

func isCenterHost(u *url.URL) bool {
	host := publicPageHost(u)
	return host == "accountscenter.meta.com" || host == "auth.meta.com"
}

// Cookie scope, not a redirect allowlist.
func museCookieSite(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	return u.Scheme == "https" && (host == "muse.ai" || strings.HasSuffix(host, ".muse.ai"))
}

func publicPageHost(u *url.URL) string {
	if u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return ""
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		if ip.Zone() != "" || !netguard.IsPublicAddress(ip) {
			return ""
		}
		return ip.String()
	}
	host, err := idna.Lookup.ToASCII(u.Hostname())
	if err != nil || strings.Contains(host, "..") || strings.HasPrefix(host, ".") {
		return ""
	}
	return host
}

var errNonPublicPage = errors.New("跳转地址解析到非公网 IP")

// Meta's sign-in relays use the same proxy-side DNS as the initial page.
// Local TUN resolvers may only return a synthetic address for these names.
// This changes the dial target, not the isolated cookie jar or header policy.
func proxyResolvesSignInRelay(req *http.Request, proxyURL string) bool {
	scheme, _, _ := strings.Cut(proxyURL, ":")
	switch scheme {
	case "socks5h", "socks5", "http", "https":
		return metaSignInRelay(req)
	}
	return false
}

func metaSignInRelay(req *http.Request) bool {
	if req.Method != http.MethodGet || req.URL.EscapedPath() != "/aymh/redirect-cycle/" {
		return false
	}
	switch publicPageHost(req.URL) {
	case "www.facebook.com", "www.instagram.com", "auth.meta.com":
		return true
	}
	return false
}

// Local TUNs allocate synthetic addresses for these exact Meta relays.
// Keep the usual HTTPS pin, SNI verification and separate relay cookie jar.
var tunAddresses = netip.MustParsePrefix("198.18.0.0/15")

// Pin other validated peers even through a proxy. Host and TLS verification
// still use the destination name, never the numeric dial address.
func pinPublicPage(req *http.Request, lookup func(context.Context, string, string) ([]netip.Addr, error)) (string, error) {
	host := publicPageHost(req.URL)
	if req.Method != http.MethodGet || host == "" {
		return "", errNonPublicPage
	}
	ips, err := lookup(req.Context(), "ip", host)
	if err != nil {
		return "", err
	}
	if len(ips) == 0 {
		return "", errNonPublicPage
	}
	for _, ip := range ips {
		if tunAddresses.Contains(ip.Unmap()) && metaSignInRelay(req) {
			continue
		}
		if ip.Zone() != "" || !netguard.IsPublicAddress(ip) {
			return "", errNonPublicPage
		}
	}
	req.Host = host
	if strings.Contains(host, ":") {
		req.Host = "[" + host + "]"
	}
	req.URL.Host = net.JoinHostPort(ips[0].Unmap().String(), "443")
	return host, nil
}

func pageRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

func samePageOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if u.Scheme == "https" {
			return cmp.Or(u.Port(), "443")
		}
		return cmp.Or(u.Port(), "80")
	}
	return (a.Scheme == "https" || a.Scheme == "http") && a.Scheme == b.Scheme &&
		strings.ToLower(a.Hostname()) == strings.ToLower(b.Hostname()) && port(a) == port(b)
}
