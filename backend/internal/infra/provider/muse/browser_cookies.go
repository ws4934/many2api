package muse

import (
	"context"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"
)

// Read HttpOnly cookies in the attached page's isolated context. CDP errors
// can contain request data: never log them, nor fail/replay a completed turn.
func (p *page) captureCookies(parent context.Context, s *session) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 3*time.Second)
	defer cancel()
	var result struct {
		Cookies []cdpCookie `json:"cookies"`
	}
	if err := p.cmd(ctx, "Network.getCookies", map[string]any{"urls": []string{"https://muse.ai/api/session"}}, &result); err != nil {
		p.log.Warn("muse_cookie_read_failed")
		return
	}
	updated := mergeBrowserCookies(s.Cookies, result.Cookies, time.Now())
	if slices.Equal(s.Cookies, updated) {
		return
	}
	if err := s.Save(ctx, updated); err != nil {
		p.log.Warn("muse_cookie_write_failed")
		return
	}
	logSessionCookies(p.log, "browser", s.Cookies, updated)
	s.Cookies = updated
}

// A missing cookie is not a deletion signal. Keep device identity and
// unrelated cookies intact; ignore CDP rounding and session expiry (-1).
func mergeBrowserCookies(jar []cookie, observed []cdpCookie, now time.Time) []cookie {
	out := slices.Clone(jar)
	for _, name := range sessionCookieNames {
		var candidate *cdpCookie
		for i := range observed {
			c := &observed[i]
			if c.Name != name || c.Value == "" || !c.Secure || c.Path != "/" ||
				(c.Domain != "muse.ai" && c.Domain != ".muse.ai") ||
				(c.Expires > 0 && c.Expires <= float64(now.Unix())) {
				continue
			}
			if candidate != nil {
				// Host and domain variants disagree: don't guess by CDP order.
				candidate = nil
				break
			}
			candidate = c
		}
		if candidate == nil {
			continue
		}
		c := candidate
		item := cookie{Name: name, Value: c.Value, Domain: c.Domain, Path: c.Path, Secure: c.Secure,
			HostOnly: c.Domain == "muse.ai", HTTPOnly: c.HTTPOnly, Expires: max(0, c.Expires), SameSite: strings.ToLower(c.SameSite)}
		if item.SameSite == "none" {
			item.SameSite = "no_restriction"
		}
		idx := slices.IndexFunc(out, func(v cookie) bool { return v.Name == name })
		if idx >= 0 {
			old := out[idx]
			if old.Value == item.Value && old.HostOnly == item.HostOnly && math.Abs(old.Expires-item.Expires) < 1 {
				continue
			}
		}
		out = upsertCookie(out, item)
	}
	return out
}

func (a *Adapter) logSessionCookies(id uint64, source string, before, after []cookie) {
	logSessionCookies(a.log().With("account_id", id, "provider", "muse"), source, before, after)
}

func logSessionCookies(log *slog.Logger, source string, before, after []cookie) {
	fields := []any{"source", source}
	for _, name := range sessionCookieNames {
		fields = append(fields, name+"_rotated", cookieValue(before, name) != cookieValue(after, name))
		for _, c := range after {
			if c.Name == name && c.Expires > 0 {
				fields = append(fields, name+"_expires_at", time.Unix(int64(c.Expires), 0).UTC())
				break
			}
		}
	}
	if source == "session_rejected" {
		fields = append(fields, "http_status", 401, "error_code", "refresh_token_invalidated", "error", "Muse 会话已失效，请重新导入 Cookie")
		log.Warn("muse_session_rejected", fields...)
		return
	}
	log.Info("muse_session_cookies", fields...)
}
