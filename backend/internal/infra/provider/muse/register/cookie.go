package register

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// cookie is the JSON shape stored in the encrypted Muse credential jar.
type cookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain,omitempty"`
	Path     string  `json:"path,omitempty"`
	Expires  float64 `json:"expirationDate,omitempty"` // unix seconds; 0 is a session cookie
	HostOnly bool    `json:"hostOnly,omitempty"`
	HTTPOnly bool    `json:"httpOnly,omitempty"`
	Secure   bool    `json:"secure,omitempty"`
	SameSite string  `json:"sameSite,omitempty"` // lax, strict, no_restriction or unspecified
}

func seedRegistrationCookies(jar []cookie) []cookie {
	names := map[string]bool{}
	for _, c := range jar {
		names[c.Name] = true
	}
	now := time.Now().UnixMilli()
	if !names["_fbp"] {
		buf := make([]byte, 9)
		_, _ = rand.Read(buf)
		randNum := ""
		for _, b := range buf {
			randNum += strconv.Itoa(int(b) % 10)
		}
		randNum = strings.TrimLeft(randNum, "0")
		if len(randNum) < 15 {
			randNum = "123456789012345" + randNum
		}
		if len(randNum) > 18 {
			randNum = randNum[:18]
		}
		jar = upsertRegistrationCookie(jar, cookie{Name: "_fbp", Value: "fb.1." + strconv.FormatInt(now, 10) + "." + randNum, Domain: ".muse.ai", Path: "/"})
	}
	if !names["wd"] {
		jar = upsertRegistrationCookie(jar, cookie{Name: "wd", Value: "1440x813", Domain: ".muse.ai", Path: "/"})
	}
	if !names["dpr"] {
		jar = upsertRegistrationCookie(jar, cookie{Name: "dpr", Value: "2", Domain: ".muse.ai", Path: "/"})
	}
	return jar
}

func registrationSessionCookie(name string) bool {
	for _, value := range sessionCookieNames {
		if value == name {
			return true
		}
	}
	return false
}

func upsertRegistrationCookie(jar []cookie, value cookie) []cookie {
	if value.Domain == "" {
		value.Domain = "muse.ai"
		value.HostOnly = true
	}
	if value.Path == "" {
		value.Path = "/"
	}
	// A newly set host-only login cookie must replace a stale domain one.
	dropSameSession := registrationSessionCookie(value.Name) && (value.Domain == "muse.ai" || value.Domain == ".muse.ai")
	out := jar[:0]
	for _, existing := range jar {
		if dropSameSession && existing.Name == value.Name && strings.TrimPrefix(existing.Domain, ".") == "muse.ai" {
			continue
		}
		if existing.Name == value.Name && existing.Domain == value.Domain && existing.HostOnly == value.HostOnly && existing.Path == value.Path {
			continue
		}
		out = append(out, existing)
	}
	return append(out, value)
}

func removeRegistrationCookie(jar []cookie, name, domain string, hostOnly bool) []cookie {
	out := jar[:0]
	for _, existing := range jar {
		if existing.Name == name && existing.Domain == domain && existing.HostOnly == hostOnly {
			continue
		}
		// Deletions of __Host-/auth cookies are domain-specific; also remove a
		// host-only duplicate with the same name when the server clears it.
		if existing.Name == name && registrationSessionCookie(name) && strings.TrimPrefix(existing.Domain, ".") == strings.TrimPrefix(domain, ".") {
			continue
		}
		out = append(out, existing)
	}
	return out
}

// Following a page redirect does not grant another subdomain access to
// the shared sign-in cookies. Only the existing auth host shares those.
func isolatedMuseHost(host string) bool {
	return strings.HasSuffix(host, ".muse.ai") && host != "auth.muse.ai"
}

// applyRegistrationSetCookies parses raw Set-Cookie lines for any domain and
// applies them to the jar. requestHost supplies the host for host-only cookies.
func applyRegistrationSetCookies(jar []cookie, lines []string, requestHost string, now time.Time) []cookie {
	requestHost = strings.ToLower(strings.TrimSpace(requestHost))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		c, err := http.ParseSetCookie(line)
		if err != nil || c.Name == "" {
			continue
		}
		item := cookie{Name: c.Name, Value: c.Value, Path: c.Path, HTTPOnly: c.HttpOnly, Secure: c.Secure}
		if item.Path == "" {
			item.Path = "/"
		}
		domain := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
		if strings.HasSuffix(requestHost, ".muse.ai") && c.Domain != "" {
			shared := !isolatedMuseHost(requestHost) && domain == "muse.ai"
			if (domain != requestHost && !shared) || strings.HasPrefix(c.Name, "__Host-") {
				continue
			}
		}
		if c.Domain == "" {
			domain = requestHost
			item.HostOnly = true
		} else {
			domain = "." + domain
			item.HostOnly = false
		}
		item.Domain = domain
		switch c.SameSite {
		case http.SameSiteLaxMode:
			item.SameSite = "lax"
		case http.SameSiteStrictMode:
			item.SameSite = "strict"
		case http.SameSiteNoneMode:
			item.SameSite = "no_restriction"
		}
		lowerLine := strings.ToLower(line)
		expired := c.MaxAge < 0 || c.Value == "" || strings.Contains(lowerLine, "max-age=0")
		if !c.Expires.IsZero() && !c.Expires.After(now) {
			expired = true
		}
		if expired {
			jar = removeRegistrationCookie(jar, item.Name, item.Domain, item.HostOnly)
			continue
		}
		if c.MaxAge > 0 {
			item.Expires = float64(now.Add(time.Duration(c.MaxAge) * time.Second).Unix())
		} else if !c.Expires.IsZero() {
			item.Expires = float64(c.Expires.Unix())
		}
		jar = upsertRegistrationCookie(jar, item)
	}
	return jar
}

func (r *Registrar) requestCookieHeader(jar []cookie, target *url.URL, kind string) string {
	if strings.HasPrefix(kind, "accountscenter") {
		return metaCookieHeader(jar)
	}
	host := strings.ToLower(cmp.Or(r.cookieHost, target.Hostname()))
	isolated := isolatedMuseHost(host)
	path := cmp.Or(target.EscapedPath(), "/")
	now := time.Now().Unix()
	parts := make([]string, 0, len(jar))
	for _, c := range jar {
		if c.Name == "" || c.Value == "" {
			continue
		}
		if c.Expires > 0 && int64(c.Expires) < now {
			continue
		}
		domain := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
		if domain == "" {
			continue
		}
		if isolated || c.HostOnly || strings.HasPrefix(c.Name, "__Host-") {
			if host != domain {
				continue
			}
		} else if host != domain && !strings.HasSuffix(host, "."+domain) {
			continue
		}
		if c.Path != "" && path != c.Path && !strings.HasPrefix(path, strings.TrimSuffix(c.Path, "/")+"/") {
			continue
		}
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

func randomHex(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// metaCookies filters the Meta-domain cookies (auth.meta.com / .meta.com)
// out of a mixed jar for reuse by Accounts Center.
func metaCookies(jar []cookie) []cookie {
	out := make([]cookie, 0, len(jar))
	for _, c := range jar {
		if c.Name == "" || c.Value == "" {
			continue
		}
		domain := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
		if domain != "meta.com" && !strings.HasSuffix(domain, ".meta.com") {
			continue
		}
		out = append(out, c)
	}
	return out
}

// metaCookieHeader sends cookies from any meta.com domain (including
// auth.meta.com) to accountscenter.meta.com, matching how the browser's
// .meta.com session cookies are reused by the Accounts Center client.
func metaCookieHeader(jar []cookie) string {
	now := time.Now().Unix()
	parts := make([]string, 0, len(jar))
	for _, c := range jar {
		if c.Name == "" || c.Value == "" {
			continue
		}
		if c.Expires > 0 && int64(c.Expires) < now {
			continue
		}
		domain := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
		if domain != "meta.com" && !strings.HasSuffix(domain, ".meta.com") {
			continue
		}
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

var (
	resolvedDestRe   = regexp.MustCompile(`"resolvedDestination"\s*:\s*"([^"]+)"`)
	disclosureTextRe = regexp.MustCompile(`"disclosureText"\s*:\s*"((?:[^"\\]|\\.)*)"`)
	disclosureVerRe  = regexp.MustCompile(`"disclosureVersion"\s*:\s*"([^"]+)"`)
)
