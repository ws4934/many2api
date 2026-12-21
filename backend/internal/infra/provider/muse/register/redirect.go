package register

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"strings"
)

const maxPageRedirects = 5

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
	// Only registration and login start at the public home page. Access
	// checks and Accounts Center must not accept a login page as their result.
	home := kind == "html" && current.Path == "/" && musePageHost(current) == "muse.ai"
	// A redirect to the same URI after Set-Cookie is not necessarily a loop.
	// This state is local to this navigation and never included in diagnostics.
	type visit struct{ host, uri, cookies string }
	key := func(u *url.URL) visit {
		return visit{strings.ToLower(u.Hostname()), u.RequestURI(), r.requestCookieHeader(reg.Cookies, u, kind)}
	}
	seen := make(map[visit]bool)
	for hop := 0; ; hop++ {
		seen[key(current)] = true
		resp, data, err := get(current.String(), kind, extra)
		if err != nil || !pageRedirect(resp.StatusCode) {
			return resp, data, err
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
			if !home || musePageHost(next) == "" {
				return nil, nil, startHTTPError(resp, data, "muse_redirect_external")
			}
			// Rebuild headers for the destination. Never forward caller-supplied
			// headers, even when the redirect chain returns to the original host.
			extra = nil
			kind = "html_site"
		} else if kind == "html" {
			kind = "html_same"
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

// Use exact HTTPS origins, not a suffix match on arbitrary Muse subdomains.
func musePageHost(u *url.URL) string {
	if u.Scheme != "https" || u.User != nil {
		return ""
	}
	switch strings.ToLower(u.Host) {
	case "muse.ai", "muse.ai:443":
		return "muse.ai"
	case "auth.muse.ai", "auth.muse.ai:443":
		return "auth.muse.ai"
	}
	return ""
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
