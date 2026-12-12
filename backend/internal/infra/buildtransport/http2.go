package buildtransport

import (
	"errors"
	"net/http"
	"time"
)

const (
	// IdleConnTimeout stays below the CLI proxy's observed idle-close window so
	// an idle connection is retired before a later POST can reuse it.
	IdleConnTimeout = 30 * time.Second
	// HTTP2ReadIdleTimeout periodically probes an otherwise idle HTTP/2
	// connection. Go's default is zero, which leaves half-dead pooled
	// connections undetected until a request lands on them.
	HTTP2ReadIdleTimeout = 20 * time.Second
	HTTP2PingTimeout     = 10 * time.Second
)

// ConfigureHTTP2Health enables active PING health checks on a Build transport.
// It must be called after proxy and dialer options have been applied.
func ConfigureHTTP2Health(transport *http.Transport) (*http.HTTP2Config, error) {
	if transport == nil {
		return nil, errors.New("nil Build HTTP transport")
	}
	var protocols http.Protocols
	if transport.Protocols != nil {
		protocols = *transport.Protocols
	} else {
		protocols.SetHTTP1(true)
	}
	protocols.SetHTTP2(true)
	transport.Protocols = &protocols
	var h2 http.HTTP2Config
	if transport.HTTP2 != nil {
		h2 = *transport.HTTP2
	}
	h2.SendPingTimeout = HTTP2ReadIdleTimeout
	h2.PingTimeout = HTTP2PingTimeout
	transport.HTTP2 = &h2
	return transport.HTTP2, nil
}
