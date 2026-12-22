package musereg

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// No global node, as on a clean install: a missed route would still reach
// the origin successfully. Compare counts instead of merely checking status.
func TestAccountRouteAcrossLoginAndManagement(t *testing.T) {
	ctx := t.Context()
	var requests, proxied atomic.Int32
	var relogin atomic.Bool
	s, _ := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		requests.Add(1)
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			if !relogin.Load() {
				return false
			}
			w.WriteHeader(201)
			io.WriteString(w, loginDispatchWithoutMuse)
		case "/api/auth/native/confirm-otp":
			if !relogin.Load() {
				return false
			}
			io.WriteString(w, selectionReply)
		case "/api/auth/native/select-account":
			w.Header().Set("Set-Cookie", "hatch_sess=fresh; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"fixture","frl_account_id":"id"}}`)
		default:
			return false
		}
		return true
	}, false)
	profile := addTestProxy(t, s, "saved", startTestForwardProxy(t, &proxied).URL)
	v, _ := awaitRegistration(t, s, StartInput{ProxyProfileID: profile.ID})
	if v.AccountID == 0 {
		t.Fatal(v.ErrorCode)
	}
	id := v.AccountID
	c, _, err := s.accounts.GetCredentialState(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	encrypted, affinity, err := s.AccountProxy(ctx, c)
	if err != nil || encrypted != profile.EncryptedProxyURL || affinity == "" {
		t.Fatal("account route was not saved", err)
	}
	relogin.Store(true)
	before := requests.Load()
	v, err = s.StartLogin(ctx, 1, LoginInput{AccountID: id, EmailProvider: "manual", AsyncStart: true})
	if err != nil {
		t.Fatal(err)
	}
	v = waitStart(t, s, v.SessionID, func(v SessionView) bool { return terminal(v.State) || v.State == "awaiting_otp" })
	if v.State != "awaiting_otp" || v.Startup == nil || len(v.Startup.ProxyChecks) != 1 || v.Startup.ProxyChecks[0].ExitIP != "203.0.113.9" {
		t.Fatal("no verified account route", v.State, v.ErrorCode)
	}
	v, err = s.SubmitOTP(ctx, v.SessionID, 1, "123456")
	if err != nil || v.State != "done" || v.AccountID != id {
		t.Fatal(v.State, v.ErrorCode, err)
	}
	c, _, err = s.accounts.GetCredentialState(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if addr, ap, err := s.AccountProxy(ctx, c); err != nil || addr != encrypted || ap != affinity {
		t.Fatal("relogin discarded account route", err)
	}
	page, err := s.EmailPoolPage(ctx, "gmail", "", "login", 0, 1, 20)
	if err != nil || len(page.Items) != 1 {
		t.Fatal("missing review entry", err)
	}
	mockGmail(t, 200, true)
	review, record := awaitRegistration(t, s, StartInput{AsyncStart: true, EmailPoolID: page.Items[0].ID, LoginAccountID: id, ReviewLogin: true})
	if review.AccountID != id || review.State != "done" || record.Proxy != "saved" {
		t.Fatal("review lost selected route", review.State, review.ErrorCode, record.Proxy)
	}
	if _, err = s.AccountInvite(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CheckBinding(ctx, id); err != nil {
		t.Fatal(err)
	}
	if requests.Load() <= before || requests.Load() != proxied.Load() {
		t.Fatal("request outside the selected route", requests.Load(), proxied.Load())
	}
	before = requests.Load()
	if err = s.profiles.DeleteEgressProxyProfile(ctx, profile.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.StartLogin(ctx, 1, LoginInput{AccountID: id, EmailProvider: "manual", AsyncStart: true}); err == nil {
		t.Error("missing profile started a login")
	}
	if _, err = s.CheckBinding(ctx, id); err == nil {
		t.Error("missing profile checked a binding")
	}
	if _, err = s.AccountInvite(ctx, id); err == nil {
		t.Error("missing profile checked invites")
	}
	if _, _, err = s.AccountProxy(ctx, c); err == nil {
		t.Error("missing profile resolved")
	}
	if requests.Load() != before {
		t.Error("missing profile fell back to direct")
	}
}

func TestSelectedProxyAlsoCoversMailboxAndRebindRecovery(t *testing.T) {
	ctx := t.Context()
	var first, second, hits atomic.Int32
	s, _ := accountFlowFixture(t, "main_app", nil, false)
	a := addTestProxy(t, s, "first", startTestForwardProxy(t, &first).URL)
	b := addTestProxy(t, s, "second", startTestForwardProxy(t, &second).URL)
	v, _ := awaitRegistration(t, s, StartInput{ProxyProfileID: a.ID})
	if v.AccountID == 0 {
		t.Fatal(v.ErrorCode)
	}
	mail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/api/auth/token":
			io.WriteString(w, `{"accessToken":"fixture"}`)
		case "/api/domains":
			io.WriteString(w, `{"domains":[{"name":"example.org","isActive":true}]}`)
		default:
			t.Error("unknown mailbox request")
		}
	}))
	defer mail.Close()
	s.cfg.OmniMailBaseURL, s.cfg.OmniMailEmail, s.cfg.OmniMailPassword = mail.URL, "demo@example.org", "test"
	before := first.Load()
	if _, err := s.OmniMailDomainsFor(ctx, 0, v.AccountID, 0); err != nil || hits.Load() != 2 || first.Load() != before+2 {
		t.Fatal("mail route mismatch", err, hits.Load(), first.Load()-before)
	}
	before = first.Load()
	bind, err := s.StartRebind(ctx, 1, RebindInput{AccountID: v.AccountID, ProxyProfileID: &b.ID, EmailProvider: "manual", NewEmail: "new@example.org"})
	if err != nil {
		t.Fatal(err)
	}
	if bind.Startup == nil || len(bind.Startup.ProxyChecks) != 1 || bind.Startup.ProxyChecks[0].Name != "second" || bind.Startup.ProxyChecks[0].Country != "SG" {
		t.Fatal("no measured rebind exit")
	}
	_, p, err := s.loadSession(ctx, bind.SessionID, 1)
	if err != nil {
		t.Fatal(err)
	}
	c, state, err := s.accounts.GetCredentialState(ctx, v.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	n := second.Load()
	if _, _, err = s.readBinding(ctx, c, state, p.Reg); err != nil || n == 0 || second.Load() <= n || first.Load() != before {
		t.Fatal("recovery changed the task route", err)
	}
}
