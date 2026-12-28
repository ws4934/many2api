package register

import (
	"strings"
	"testing"
)

func TestOneTapJarStartsLoggedOutOnSameDevice(t *testing.T) {
	jar := []cookie{
		{Name: cookieSession, Value: "s", Domain: ".muse.ai", Path: "/"}, {Name: cookieVML, Value: "v", Domain: ".muse.ai", Path: "/"},
		{Name: oneTapCookie, Value: "tap", Domain: "muse.ai", HostOnly: true, Path: "/", Secure: true},
		{Name: "hatch_native_auth_device", Value: "device", Domain: "muse.ai", HostOnly: true, Path: "/"},
		{Name: "session", Value: "private", Domain: ".meta.com", Path: "/"},
	}
	header := requestCookieHeader(oneTapJar(jar), "muse.ai", "/api/auth/native/restart")
	if strings.Contains(header, "hatch_sess") || strings.Contains(header, "hatch_vml") || strings.Contains(header, "private") ||
		!strings.Contains(header, oneTapCookie+"=tap") || !strings.Contains(header, "hatch_native_auth_device=device") {
		t.Fatalf("one-tap cookies = %q", header)
	}
	if len(jar) != 5 || jar[0].Name != cookieSession {
		t.Fatal("original jar changed")
	}
}

func TestOneTapMatchNeverGuesses(t *testing.T) {
	account := func(id, email string, available any) any {
		return map[string]any{"saved_account_id": id, "email": email, "one_tap_available": available}
	}
	for _, tc := range []struct {
		items []any
		want  string
	}{
		{nil, ""},
		{[]any{account("a", "u***@x.test", nil)}, "a"},
		{[]any{account("a", "", false)}, ""},
		{[]any{account("a", "", true), account("b", "", true)}, ""},
		{[]any{account("a", "", true), account("b", "User@x.test", true)}, "b"},
	} {
		if got := oneTapMatch(tc.items, "user@x.test"); got != tc.want {
			t.Errorf("match = %q, want %q", got, tc.want)
		}
	}
}
