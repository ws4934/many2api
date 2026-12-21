package register

import (
	"slices"
	"strings"
	"time"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	egressdomain "github.com/chenyme/grok2api/backend/internal/domain/egress"
)

var scope = egressdomain.Scope(accountdomain.ProviderMuse)

func cookieValue(jar []cookie, name string) string {
	for _, value := range jar {
		if value.Name == name {
			return value.Value
		}
	}
	return ""
}

// The saved credential is replayed against muse.ai as one Cookie header.
// A subdomain-only cookie must never override or accompany a main-site one.
func museCookies(jar []cookie) []cookie {
	var out []cookie
	for _, value := range jar {
		domain := strings.ToLower(strings.TrimPrefix(value.Domain, "."))
		if value.Name == "" || (domain != "" && domain != "muse.ai") {
			continue
		}
		if value.Domain == "" {
			value.Domain = ".muse.ai"
		}
		if value.Path == "" {
			value.Path = "/"
		}
		out = upsertCookie(out, value)
	}
	return out
}

func upsertCookie(jar []cookie, value cookie) []cookie {
	sessionCookie := slices.Contains(sessionCookieNames[:], value.Name) && value.Path == "/" &&
		(value.Domain == "muse.ai" || value.Domain == ".muse.ai")
	for index, existing := range jar {
		if existing.Name == value.Name && (sessionCookie || existing.HostOnly == value.HostOnly) {
			jar[index] = value
			if sessionCookie {
				tail := slices.DeleteFunc(jar[index+1:], func(c cookie) bool { return c.Name == value.Name })
				jar = jar[:index+1+len(tail)]
			}
			return jar
		}
	}
	return append(jar, value)
}

func jarExpiry(jar []cookie) time.Time {
	for _, value := range jar {
		if value.Name == cookieVML && value.Expires > float64(time.Now().Unix()) {
			return time.Unix(int64(value.Expires), 0).UTC()
		}
	}
	return time.Now().UTC().Add(24 * time.Hour)
}
