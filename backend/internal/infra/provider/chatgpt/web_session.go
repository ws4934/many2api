package chatgpt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/provider/chatgpt/browserprofile"
)

// webSessionAuthKind marks credentials backed by ChatGPT's web session cookie
// instead of an OAuth refresh token. The cookie jar is stored encrypted in the
// same refresh credential slot, so the existing refresh scheduler can renew it.
const webSessionAuthKind = "web_session"

// webSessionCredentialKind is the account-list label for cookie-backed logins.
const webSessionCredentialKind = "webSession"

const defaultWebSessionURL = "https://chatgpt.com/api/auth/session"

type rawWebCookie struct {
	Name           string          `json:"name"`
	Value          string          `json:"value"`
	Domain         string          `json:"domain,omitempty"`
	Path           string          `json:"path,omitempty"`
	Expires        json.RawMessage `json:"expires,omitempty"`
	ExpirationDate json.RawMessage `json:"expirationDate,omitempty"`
	HostOnly       bool            `json:"hostOnly,omitempty"`
	HTTPOnly       bool            `json:"httpOnly,omitempty"`
	Secure         bool            `json:"secure,omitempty"`
	SameSite       any             `json:"sameSite,omitempty"`
}

func cookieTimestamp(raw json.RawMessage) time.Time {
	if len(raw) == 0 || string(raw) == "null" {
		return time.Time{}
	}
	var number float64
	if json.Unmarshal(raw, &number) == nil && number > 0 {
		if number > 1e12 {
			number /= 1000
		}
		return time.Unix(int64(number), 0).UTC()
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		text = strings.TrimSpace(text)
		if text == "" {
			return time.Time{}
		}
		if parsed, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return parsed.UTC()
		}
		if number, err := strconv.ParseFloat(text, 64); err == nil && number > 0 {
			if number > 1e12 {
				number /= 1000
			}
			return time.Unix(int64(number), 0).UTC()
		}
	}
	return time.Time{}
}

func (c rawWebCookie) cookie() (browserprofile.Cookie, bool) {
	name := strings.TrimSpace(c.Name)
	value := c.Value
	if name == "" || value == "" {
		return browserprofile.Cookie{}, false
	}
	domain := strings.ToLower(strings.TrimSpace(c.Domain))
	path := strings.TrimSpace(c.Path)
	if path == "" {
		path = "/"
	}
	expires := cookieTimestamp(c.ExpirationDate)
	if expires.IsZero() {
		expires = cookieTimestamp(c.Expires)
	}
	return browserprofile.Cookie{
		Name: name, Value: value, Domain: domain, Path: path, Expires: expires,
		Secure: c.Secure, HTTPOnly: c.HTTPOnly,
	}, true
}

func parseWebCookieHeader(header string) []browserprofile.Cookie {
	var cookies []browserprofile.Cookie
	for _, part := range strings.Split(header, ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if name == "" || value == "" {
			continue
		}
		cookies = append(cookies, browserprofile.Cookie{Name: name, Value: value, Path: "/"})
	}
	return cookies
}

func rawWebCookies(raw []byte) []browserprofile.Cookie {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var items []rawWebCookie
	if raw[0] == '[' {
		if json.Unmarshal(raw, &items) != nil {
			return nil
		}
	} else if raw[0] == '{' {
		// A single Cookie object or an envelope with cookies/cookie fields.
		var single rawWebCookie
		if json.Unmarshal(raw, &single) == nil && strings.TrimSpace(single.Name) != "" && single.Value != "" {
			items = []rawWebCookie{single}
		} else {
			var envelope struct {
				Cookies       json.RawMessage `json:"cookies"`
				Cookie        json.RawMessage `json:"cookie"`
				SessionCookie string          `json:"session_cookie"`
				SessionToken  string          `json:"sessionToken"`
				SessionToken2 string          `json:"session_token"`
			}
			if json.Unmarshal(raw, &envelope) != nil {
				return nil
			}
			if len(envelope.Cookies) > 0 {
				return rawWebCookies(envelope.Cookies)
			}
			if len(envelope.Cookie) > 0 {
				var header string
				if json.Unmarshal(envelope.Cookie, &header) == nil {
					return parseWebCookieHeader(header)
				}
				return rawWebCookies(envelope.Cookie)
			}
			// /api/auth/session returns the NextAuth JWE as sessionToken. It is
			// the same value the browser stores in __Secure-next-auth.session-token,
			// so a pasted session JSON can renew without a separate cookie export.
			sessionToken := strings.TrimSpace(envelope.SessionToken)
			if sessionToken == "" {
				sessionToken = strings.TrimSpace(envelope.SessionToken2)
			}
			if sessionToken == "" {
				sessionToken = strings.TrimSpace(envelope.SessionCookie)
			}
			if sessionToken != "" {
				return []browserprofile.Cookie{{
					Name: "__Secure-next-auth.session-token", Value: sessionToken,
					Path: "/", Secure: true, HTTPOnly: true,
				}}
			}
		}
	}
	if len(items) == 0 {
		return nil
	}
	out := make([]browserprofile.Cookie, 0, len(items))
	for _, item := range items {
		if cookie, ok := item.cookie(); ok {
			out = append(out, cookie)
		}
	}
	return out
}

func isWebSessionCookieName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return strings.Contains(lower, "session-token") || strings.Contains(lower, "session_token")
}

func hasWebSessionCookie(cookies []browserprofile.Cookie) bool {
	for _, cookie := range cookies {
		if isWebSessionCookieName(cookie.Name) && strings.TrimSpace(cookie.Value) != "" {
			return true
		}
	}
	return false
}

func canonicalWebSessionCookies(cookies []browserprofile.Cookie) (string, error) {
	if len(cookies) == 0 || !hasWebSessionCookie(cookies) {
		return "", errors.New("ChatGPT web session cookie is missing")
	}
	raw, err := json.Marshal(cookies)
	if err != nil {
		return "", err
	}
	if len(raw) > 128<<10 {
		return "", errors.New("ChatGPT web session cookies exceed size limit")
	}
	return string(raw), nil
}

func decodeWebSessionCookies(raw string) ([]browserprofile.Cookie, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("ChatGPT web session cookies are missing")
	}
	var cookies []browserprofile.Cookie
	if err := json.Unmarshal([]byte(raw), &cookies); err != nil {
		return nil, errors.New("stored ChatGPT web session cookies are invalid")
	}
	if !hasWebSessionCookie(cookies) {
		return nil, errors.New("stored ChatGPT web session cookie is missing")
	}
	return cookies, nil
}

func webSessionSeed(cookies []browserprofile.Cookie, name string) (provider.CredentialSeed, error) {
	raw, err := canonicalWebSessionCookies(cookies)
	if err != nil {
		return provider.CredentialSeed{}, err
	}
	c := credentials{WebSession: raw, DeviceID: firstUUID(), SessionID: firstUUID()}
	if _, err := wire(context.Background(), c); err != nil {
		return provider.CredentialSeed{}, err
	}
	return newSeed(name, c, provider.AccountIdentity{}), nil
}

// parseWebCookieDocument recognizes a Cookie-Editor/JSON cookie jar or a raw
// Cookie header. It returns ok only when a ChatGPT session cookie is present.
func parseWebCookieDocument(data []byte) ([]browserprofile.Cookie, bool) {
	cookies := rawWebCookies(data)
	if len(cookies) == 0 || !hasWebSessionCookie(cookies) {
		return nil, false
	}
	return cookies, true
}

func parseWebCookieLine(line string) ([]browserprofile.Cookie, bool) {
	if !strings.Contains(strings.ToLower(line), "session-token=") && !strings.Contains(strings.ToLower(line), "session_token=") {
		return nil, false
	}
	cookies := parseWebCookieHeader(line)
	if !hasWebSessionCookie(cookies) {
		return nil, false
	}
	return cookies, true
}

// fetchWebSession exchanges the stored web cookies for the current access
// token. It is the ChatGPT web equivalent of an OAuth refresh-token exchange.
func (a *Adapter) fetchWebSession(ctx context.Context, credential account.Credential, c credentials) (credentials, error) {
	cookies, err := decodeWebSessionCookies(c.WebSession)
	if err != nil {
		return c, &provider.CredentialRefreshError{Status: http.StatusUnauthorized, Code: "web_session_invalid", Message: "ChatGPT 网页会话 Cookie 无效，请重新导入", Permanent: true}
	}
	callCtx := ctx
	var lease *infraegress.Lease
	if a.egress != nil {
		callCtx, lease, err = a.lease(ctx, credential)
		if err != nil {
			return c, &provider.CredentialRefreshError{Code: "oauth_unavailable", Message: "No egress for the ChatGPT session endpoint", Cause: err}
		}
		defer lease.Release()
	}
	env := environmentFrom(callCtx)
	profile := browserprofile.Default()
	if c.BrowserProfile != "" {
		if parsed, ok := browserprofile.Parse(c.BrowserProfile); ok {
			profile = parsed
		}
	}
	origin := strings.TrimRight(a.image.BaseURL, "/")
	if origin == "" {
		origin = "https://chatgpt.com"
	}
	sessionURL := strings.TrimSpace(a.webSessionURL)
	if sessionURL == "" {
		sessionURL = origin + "/api/auth/session"
	}
	saved := append([]browserprofile.Cookie(nil), cookies...)
	if env.CFCookies != "" {
		if solver, ok := browserprofile.ForUserAgent(profile, env.UserAgent); ok {
			profile = solver
		}
		saved = append(saved, clearanceCookies(map[string]any{"clearance_cookies": env.CFCookies})...)
	}
	browser, err := newBrowserHTTP(origin, env.ProxyURL, 60*time.Second, profile, saved)
	if err != nil {
		return c, &provider.CredentialRefreshError{Code: "web_session_transport_error", Message: "ChatGPT session client could not be created", Cause: err}
	}
	defer browser.CloseIdleConnections()
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, sessionURL, nil)
	if err != nil {
		return c, &provider.CredentialRefreshError{Code: "web_session_request_invalid", Message: "Invalid ChatGPT session request", Cause: err}
	}
	for key, value := range profile.Headers() {
		req.Header.Set(key, value)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", origin+"/")
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := browser.Do(req)
	if err != nil {
		return c, &provider.CredentialRefreshError{Code: "web_session_transport_error", Message: "ChatGPT session endpoint unreachable", Cause: err}
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return c, &provider.CredentialRefreshError{Code: "web_session_transport_error", Message: "Could not read ChatGPT session response", Cause: readErr}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		challenge := isCloudflareChallenge(resp.StatusCode, resp.Header, string(body))
		code, message := "web_session_invalid", "ChatGPT 网页会话 Cookie 已失效，请重新导入"
		permanent := true
		if challenge || resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
			// 403 from chatgpt.com is usually a Cloudflare/edge rejection, not a
			// revoked login; do not turn a transient challenge into reauth.
			code, message, permanent = "web_session_unavailable", "ChatGPT 会话接口暂时不可用", false
		}
		return c, &provider.CredentialRefreshError{Status: resp.StatusCode, Code: code, Message: message, Permanent: permanent}
	}
	var payload struct {
		AccessToken   string          `json:"accessToken"`
		AccessToken2  string          `json:"access_token"`
		SessionToken  string          `json:"sessionToken"`
		SessionToken2 string          `json:"session_token"`
		Expires       json.RawMessage `json:"expires"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return c, &provider.CredentialRefreshError{Code: "web_session_invalid_response", Message: "ChatGPT session response was invalid", Cause: err}
	}
	accessToken := provider.FirstNonEmptyFailure(payload.AccessToken, payload.AccessToken2)
	if accessToken == "" {
		return c, &provider.CredentialRefreshError{Status: http.StatusUnauthorized, Code: "web_session_invalid", Message: "ChatGPT 网页会话未返回有效 Access Token，请重新导入 Cookie", Permanent: true}
	}
	next := c
	next.AccessToken = accessToken
	next.ExpiresAt = tokenExpiry(accessToken)
	if sessionExpires := cookieTimestamp(payload.Expires); !sessionExpires.IsZero() {
		next.SessionExpiresAt = sessionExpires
	}
	if next.ExpiresAt.IsZero() {
		next.ExpiresAt = next.SessionExpiresAt
	}
	if originURL, parseErr := url.Parse(origin); parseErr == nil {
		if updated := browser.client.GetCookies(originURL); len(updated) > 0 {
			jar := make([]browserprofile.Cookie, 0, len(updated))
			for _, cookie := range updated {
				if cookie == nil || cookie.Name == "" || cookie.Value == "" {
					continue
				}
				domain := strings.ToLower(cookie.Domain)
				trimmed := strings.TrimPrefix(domain, ".")
				if trimmed != "" && trimmed != "chatgpt.com" && !strings.HasSuffix(trimmed, ".chatgpt.com") && trimmed != strings.ToLower(originURL.Hostname()) {
					continue
				}
				if trimmed == strings.ToLower(originURL.Hostname()) {
					// Keep a host-only cookie host-only; IP test servers reject
					// Domain attributes, and a host-only jar entry is enough for
					// the single chatgpt.com session endpoint.
					domain = ""
				}
				cookiePath := cookie.Path
				if cookiePath == "" {
					cookiePath = "/"
				}
				jar = append(jar, browserprofile.Cookie{
					Name: cookie.Name, Value: cookie.Value, Domain: domain, Path: cookiePath, Expires: cookie.Expires,
					Secure: cookie.Secure, HTTPOnly: cookie.HttpOnly,
				})
			}
			if raw, marshalErr := canonicalWebSessionCookies(jar); marshalErr == nil {
				next.WebSession = raw
			}
		}
	}
	if sessionToken := provider.FirstNonEmptyFailure(payload.SessionToken, payload.SessionToken2); sessionToken != "" {
		if current, decodeErr := decodeWebSessionCookies(next.WebSession); decodeErr == nil {
			updated := replaceWebSessionCookie(current, sessionToken)
			if raw, marshalErr := canonicalWebSessionCookies(updated); marshalErr == nil {
				next.WebSession = raw
			}
		}
	}
	return next, nil
}

func replaceWebSessionCookie(cookies []browserprofile.Cookie, value string) []browserprofile.Cookie {
	for index := range cookies {
		if isWebSessionCookieName(cookies[index].Name) {
			cookies[index].Value = value
			if cookies[index].Path == "" {
				cookies[index].Path = "/"
			}
			return cookies
		}
	}
	return append(cookies, browserprofile.Cookie{Name: "__Secure-next-auth.session-token", Value: value, Path: "/", Secure: true, HTTPOnly: true})
}
