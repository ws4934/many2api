package emailprovider

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestMailProxyFailureNeverDialsOrigin(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("mailbox request sent directly") }))
	defer origin.Close()
	var attempts atomic.Int32
	cfg := Config{EmailCredential: "ya29.fixture", OmniMailBaseURL: origin.URL, DialContext: func(context.Context, string, string) (net.Conn, error) {
		attempts.Add(1)
		return nil, errors.New("proxy offline")
	}}
	gmail, err := NewGmailProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer gmail.Close()
	gmail.(*GmailProvider).apiBase = origin.URL
	if _, err = gmail.Baseline(t.Context(), "mail@example.org", ""); err == nil || attempts.Load() == 0 {
		t.Fatal("Gmail failed to use the task dialer")
	}
	before := attempts.Load()
	omni := NewOmniMailProvider(cfg, "domain")
	defer omni.Close()
	if _, err = omni.ActiveDomains(t.Context()); err == nil || attempts.Load() == before {
		t.Fatal("OmniMail failed to use the task dialer")
	}
}
