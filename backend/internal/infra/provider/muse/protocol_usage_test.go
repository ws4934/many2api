package muse

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

func TestEngineSwitchAndQuotaSync(t *testing.T) {
	browser := &fakeEngine{usage: usage{UsedPercent: 42}}
	a, c, _ := newTestAdapter(t, browser)
	store := &browserCookieStore{material: account.CredentialMaterial{Provider: c.Provider, AccountID: c.ID, EncryptedAccessToken: c.EncryptedAccessToken, EncryptedRefreshToken: c.EncryptedRefreshToken}}
	a.SetCookieStore(store)
	var calls atomic.Int32
	override := strings.Repeat("f", 42)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.URL.RequestURI() != "/?activation_view=setup" || string(body) != `[{"includeAgreement":true}]` || r.Header.Get("Priority") != "u=1, i" || r.Header.Get("Accept") != "text/x-component" || r.Header.Get("Content-Type") != "text/plain;charset=UTF-8" || !strings.Contains(r.Header.Get("Cookie"), "hatch_sess=sess-1") {
			t.Error("unexpected subscription request")
		}
		if n == 1 {
			if r.Header.Get("Next-Action") != subscriptionActionID {
				t.Error("missing action ID")
			}
			http.SetCookie(w, &http.Cookie{Name: cookieVML, Value: "new-vml", Path: "/", Secure: true})
		} else if r.Header.Get("Next-Action") != override || !strings.Contains(r.Header.Get("Cookie"), "hatch_vml=new-vml") {
			t.Error("override or rotation missing")
		}
		if n == 3 {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "text/x-component")
		fmt.Fprintln(w, `0:{"a":"$@1"}`)
		fmt.Fprintln(w, `1:{"success":true,"subscription":{"usage":{"state":"METERED","percentUsed":18,"resetsAt":1798404600},"topupBalance":40000000,"topupTotal":40000000,"topupEligible":false,"topupRowValueLabel":"已使用 0%（剩余 10 亿个词元）"}}`)
	}))
	defer server.Close()
	a.sessionURL = server.URL + "/api/session"
	a.UpdateConfig(Config{MaxPages: 1})
	got, err := a.SyncQuota(t.Context(), c)
	if err != nil || len(got.Windows) != 2 || len(browser.sessions) != 0 || calls.Load() != 1 || store.writes != 1 {
		t.Fatalf("protocol read: %+v err=%v calls=%d writes=%d", got, err, calls.Load(), store.writes)
	}
	weekly, extra := got.Windows[0], got.Windows[1]
	if weekly.Remaining != 82 || weekly.UsagePercent != 18 || weekly.ResetAt == nil || weekly.ResetAt.Unix() != 1798404600 || extra.Mode != account.MuseExtra || extra.Remaining != 1_000_000_000 {
		t.Fatalf("windows=%+v", got.Windows)
	}
	a.UpdateConfig(Config{UseBrowser: true, MaxPages: 3})
	got, err = a.SyncQuota(t.Context(), c)
	if err != nil || len(got.Windows) != 1 || got.Windows[0].Remaining != 58 || len(browser.sessions) != 1 || calls.Load() != 1 || a.QuotaSyncConcurrency() != 2 {
		t.Fatalf("browser read: %+v err=%v", got, err)
	}
	a.UpdateConfig(Config{SubscriptionActionID: override})
	w, err := a.SyncQuotaMode(t.Context(), c, account.MuseExtra)
	if err != nil || w.Remaining != 1_000_000_000 {
		t.Fatalf("extra: %+v %v", w, err)
	}
	got, err = a.SyncQuota(t.Context(), c)
	if err == nil || errors.Is(err, errLoggedOut) || len(got.Windows) != 0 || len(browser.sessions) != 1 || calls.Load() != 3 {
		t.Fatalf("action refusal triggered fallback or wrote a window: %+v err=%v", got, err)
	}
}

func TestUsageUnauthorizedReportsLoggedOut(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer server.Close()
	a, c, _ := newTestAdapter(t, &fakeEngine{})
	a.sessionURL = server.URL + "/api/session"
	a.UpdateConfig(Config{SubscriptionActionID: strings.Repeat("f", 42)})
	_, err := a.SyncQuota(t.Context(), c)
	if !errors.Is(err, provider.ErrUnauthorized) || !errors.Is(err, errLoggedOut) {
		t.Fatalf("rejected login was not reported for verification: %v", err)
	}
}

func TestDecodeSubscriptionSessionRecovery(t *testing.T) {
	auth := []byte(`1:{"success":false,"subscription":null,"sessionRecovery":{"scope":"hatch","reason":"authentication"},"error":"expired"}`)
	if _, err := decodeSubscription(auth); !errors.Is(err, errLoggedOut) {
		t.Fatalf("authentication recovery = %v", err)
	}
	checkpoint := []byte(`1:{"success":false,"subscription":null,"sessionRecovery":{"scope":"hatch","reason":"checkpoint"},"error":"checkpoint"}`)
	if _, err := decodeSubscription(checkpoint); err == nil || !strings.Contains(err.Error(), "网页安全验证") {
		t.Fatalf("checkpoint recovery = %v", err)
	}
}

func TestDecodeSubscription(t *testing.T) {
	for _, invalid := range []string{
		"<html>fallback</html>",
		`1:{"success":false,"subscription":{"usage":{"percentUsed":0}}}`,
		`1:{"success":true,"subscription":{"usage":{}}}`,
		`1:{"success":true,"subscription":{"usage":{"percentUsed":101}}}`,
	} {
		if _, err := decodeSubscription([]byte(invalid)); err == nil {
			t.Error("invalid quota accepted")
		}
	}
	for _, tc := range []struct {
		label  string
		known  bool
		tokens int
	}{
		{`"0% used (1B tokens left)"`, true, 1_000_000_000},
		{`"0 tokens remaining"`, true, 0},
		{`null`, false, 0},
		{`{"label":"buy tokens"}`, false, 0},
	} {
		raw := fmt.Appendf(nil, `1:{"success":true,"subscription":{"usage":{"percentUsed":0},"topupBalance":40000000,"topupRowValueLabel":%s}}`, tc.label)
		u, err := decodeSubscription(raw)
		if err != nil || u.ExtraKnown != tc.known || u.ExtraTokens != tc.tokens || u.UsedPercent != 0 {
			t.Fatalf("%s: %+v err=%v", tc.label, u, err)
		}
	}
}

func TestProtocolScopedVideoLimit(t *testing.T) {
	const prefix = `{"events":[{"event":"message.user","message_id":"m"},{"event":"message.assistant","payload":{"status":"streaming","text":"Working"}},`
	for _, event := range []string{
		`{"event":"delta.presentation","payload":{"id":"quota-notice-1","kind":"text_with_button","text":"You’ve reached your weekly video generation limit. Upgrade now to create more videos."}}`,
		`{"event":"delta.presentation","payload":{"id":"quota-notice-2","data":{"text":"Weekly video limit reached."}}}`,
		`{"event":"message.assistant","reply_to_message_id":"nested","payload":{"text":"这次没能生成 — 过去 7 天的视频额度已经用完了，没有产出视频。"}}`,
	} {
		raw := []byte(prefix + event + `]}`)
		_, _, err := readReply(raw, "m", mediaVideo)
		var q *videoQuotaError
		if !errors.As(err, &q) || !q.weekly || q.SafeToResubmit() {
			t.Fatalf("missed scoped denial: %v", err)
		}
		for _, kind := range []mediaKind{"", mediaImage} {
			if reply, _, err := readReply(raw, "m", kind); err != nil || reply.text != "Working" {
				t.Fatalf("affected %s: %+v %v", kind, reply, err)
			}
		}
	}
}

func TestEngineDiscoversNewSubscriptionActionID(t *testing.T) {
	const newAction = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var usageCalls, settingsCalls, scriptCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			usageCalls.Add(1)
			if r.Header.Get("Next-Action") != newAction {
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "text/x-component")
			fmt.Fprintln(w, `1:{"success":true,"subscription":{"usage":{"percentUsed":25,"resetsAt":1798404600}}}`)
		case "/settings":
			settingsCalls.Add(1)
			fmt.Fprint(w, `<html><script src="/chunk.js"></script></html>`)
		case "/chunk.js":
			scriptCalls.Add(1)
			fmt.Fprintf(w, `createServerReference("%s",b.callServer,void 0,b.findSourceMapURL,"fetchSubscriptionAction")`, newAction)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	a, c, _ := newTestAdapter(t, &fakeEngine{})
	a.UpdateConfig(Config{})
	a.sessionURL = server.URL + "/api/session"
	got, err := a.SyncQuota(t.Context(), c)
	if err != nil || len(got.Windows) != 1 || got.Windows[0].UsagePercent != 25 || usageCalls.Load() != 2 || settingsCalls.Load() != 1 || scriptCalls.Load() != 1 {
		t.Fatalf("discovery result=%+v err=%v usage=%d settings=%d scripts=%d", got, err, usageCalls.Load(), settingsCalls.Load(), scriptCalls.Load())
	}
	if _, err := a.SyncQuota(t.Context(), c); err != nil || usageCalls.Load() != 3 || settingsCalls.Load() != 1 {
		t.Fatalf("cached action was not reused: err=%v usage=%d settings=%d", err, usageCalls.Load(), settingsCalls.Load())
	}
}
