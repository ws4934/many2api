package egress

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"

	"github.com/chenyme/grok2api/backend/internal/domain/egress"
)

// ProxyTLSProbe checks a fresh tunnel with the task's already rendered
// identity. Production uses the profile probe host and system roots. No
// destination or trust settings are accepted from a task.
type ProxyTLSProbe struct {
	Host    string
	RootCAs *x509.CertPool
}

// Check stops at verified TLS: a proxy that only accepts TCP or replies
// CONNECT 200 then closes is not usable. No HTTP, cookies or IP lookup.
func (p ProxyTLSProbe) Check(ctx context.Context, lease *Lease) ([]egress.ConnectionPhase, error) {
	if lease == nil || lease.ProxyURL == "" {
		return nil, errors.New("预检缺少代理")
	}
	dial, err := browserProxyDialer(lease.ProxyURL)
	if err != nil || dial == nil {
		return nil, errors.New("预检代理配置无效")
	}
	host := cmp.Or(p.Host, profileProbeHost)
	ctx, trace := traceConnectionContext(ctx, lease.ProxyURL, true)
	conn, err := dial(ctx, "tcp", net.JoinHostPort(host, "443"))
	if err == nil {
		defer conn.Close()
		secure := tls.Client(conn, &tls.Config{ServerName: host, RootCAs: p.RootCAs, MinVersion: tls.VersionTLS12})
		err = secure.HandshakeContext(ctx)
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return trace.Finish(), err
}
