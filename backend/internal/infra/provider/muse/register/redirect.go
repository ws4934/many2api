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

	"github.com/chenyme/grok2api/backend/internal/pkg/netguard"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// A complete Meta sign-in round trip can involve six redirects before
// returning to Muse. The entire navigation still shares one deadline.
const maxPageRedirects = 10

// Only page navigation follows redirects by default. JSON calls must observe
// their original status, and a redirect must never replay a submitted form.
func (r *Registrar) do(ctx context.Context, reg *RegistrationState, method, target, kind string, body []byte, extra map[string]string) (*http.Response, []byte, error) {
	if method != http.MethodGet || len(body) != 0 || (kind != "html" && kind != "html_same" && kind != "accountscenter_html") {
		return r.doOnce(ctx, reg, method, target, kind, body, extra)
	}
	current, err := url.Parse(target)
	if err != nil {
		return nil, nil, err
	}
	if r.cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.cfg.Timeout)
		defer cancel()
	}
	return r.followPage(reg, current, kind, extra, func(target, kind string, headers map[string]string) (*http.Response, []byte, error) {
		return r.doOnce(ctx, reg, http.MethodGet, target, kind, nil, headers)
	})
}

type pageGetter func(target, kind string, headers map[string]string) (*http.Response, []byte, error)

func (r *Registrar) followPage(reg *RegistrationState, current *url.URL, kind string, extra map[string]string, get pageGetter) (*http.Response, []byte, error) {
	// The initial site owns the authenticated request. Cross-site hops
	// have a short-lived jar, never the stored account or Accounts Center jar.
	origin, initialKind := current, kind
	var external *cookiejar.Jar
	// A redirect to the same URI after Set-Cookie is not necessarily a loop.
	// This state is local to this navigation and never included in diagnostics.
	type visit struct{ host, uri, cookies string }
	key := func(u *url.URL) visit {
		cookies := extra["Cookie"]
		if kind != "html_external" {
			cookies = r.requestCookieHeader(reg.Cookies, u, kind)
		}
		return visit{strings.ToLower(u.Hostname()), u.RequestURI(), cookies}
	}
	seen := make(map[visit]bool)
	for hop := 0; ; hop++ {
		seen[key(current)] = true
		resp, data, err := get(current.String(), kind, extra)
		if err != nil {
			return resp, data, err
		}
		if kind == "html_external" {
			external.SetCookies(current, resp.Cookies())
			// Never interpret a third-party document as a Muse access decision,
			// disclosure or Accounts Center token source.
			if resp.StatusCode == http.StatusOK {
				return resp, nil, nil
			}
		}
		if !pageRedirect(resp.StatusCode) {
			return resp, data, nil
		}
		locations := resp.Header.Values("Location")
		if len(locations) == 0 || strings.TrimSpace(locations[0]) == "" {
			return nil, nil, startHTTPError(resp, data, "muse_redirect_missing")
		}
		location := strings.TrimSpace(locations[0])
		next, err := current.Parse(location)
		if len(locations) != 1 || err != nil || next.Opaque != "" || next.User != nil || strings.Contains(location, "\\") {
			return nil, nil, startHTTPError(resp, data, "muse_redirect_invalid")
		}
		next.Fragment, next.RawFragment = "", ""
		if !samePageOrigin(current, next) {
			if publicPageHost(next) == "" {
				return nil, nil, startHTTPError(resp, data, "muse_redirect_unsafe")
			}
			// Rebuild headers for the destination. Never forward caller-supplied
			// headers, even when the redirect chain returns to the original host.
			extra = nil
			switch {
			case initialKind == "accountscenter_html" && samePageOrigin(origin, next):
				kind = initialKind
			case samePageOrigin(origin, next) || (initialKind != "accountscenter_html" && museCookieSite(origin) && museCookieSite(next)):
				if kind == "html_external" {
					kind = "html_cross"
				} else {
					kind = "html_site"
				}
			default:
				kind = "html_external"
				if external == nil {
					external, _ = cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
				}
			}
		} else if kind == "html" {
			kind = "html_same"
		}
		if kind == "html_external" {
			// Recompute even on relative redirects: Cookie Path can change.
			headers := &http.Request{Header: make(http.Header)}
			for _, c := range external.Cookies(next) {
				headers.AddCookie(c)
			}
			extra = nil
			if cookies := headers.Header.Get("Cookie"); cookies != "" {
				extra = map[string]string{"Cookie": cookies}
			}
		}
		if seen[key(next)] {
			return nil, nil, startHTTPError(resp, data, "muse_redirect_loop")
		}
		if hop >= maxPageRedirects {
			return nil, nil, startHTTPError(resp, data, "muse_redirect_limit")
		}
		current = next
	}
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
	if req.Method != http.MethodGet || req.URL.EscapedPath() != "/aymh/redirect-cycle/" {
		return false
	}
	scheme, _, _ := strings.Cut(proxyURL, ":")
	switch scheme {
	case "socks5h", "socks5", "http", "https":
	default:
		return false
	}
	switch publicPageHost(req.URL) {
	case "www.facebook.com", "www.instagram.com", "auth.meta.com":
		return true
	}
	return false
}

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
