package buildtransport

import (
	"net/http"
	"testing"
)

func TestConfigureHTTP2HealthEnablesActivePing(t *testing.T) {
	transport := &http.Transport{ForceAttemptHTTP2: true}
	h2, err := ConfigureHTTP2Health(transport)
	if err != nil {
		t.Fatal(err)
	}
	if h2.SendPingTimeout != HTTP2ReadIdleTimeout || h2.PingTimeout != HTTP2PingTimeout {
		t.Fatalf("HTTP/2 health = (%s, %s)", h2.SendPingTimeout, h2.PingTimeout)
	}
	if transport.HTTP2 != h2 || !transport.Protocols.HTTP2() || !transport.Protocols.HTTP1() {
		t.Fatal("transport must negotiate HTTP/2 and retain HTTP/1 fallback")
	}
}

func TestConfigureHTTP2HealthRejectsNilTransport(t *testing.T) {
	if _, err := ConfigureHTTP2Health(nil); err == nil {
		t.Fatal("nil transport was accepted")
	}
}
