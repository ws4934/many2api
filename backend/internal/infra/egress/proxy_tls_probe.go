package egress

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"

	"github.com/chenyme/grok2api/backend/internal/domain/egress"
)

// ProxyTLSProbe checks a fresh tunnel with the task's already rendered
// identity. Production uses the profile probe host and system roots. No
// destination or trust settings are accepted from a task.
type ProxyTLSProbe struct {
	Host    string
	RootCAs *x509.CertPool
}

// Check uses only the selected lease's dialer. No ambient proxies, cookies,
// redirects or account headers. A successful CONNECT alone is not an exit IP.
func (p ProxyTLSProbe) Check(ctx context.Context, lease *Lease) (egress.ProfileProbe, error) {
	if lease == nil || lease.ProxyURL == "" {
		return egress.ProfileProbe{}, errors.New("预检缺少代理")
	}
	host := cmp.Or(p.Host, profileProbeHost)
	// Production uses the exact browser client built for the task route
	// (same proxy, TLS fingerprint and connection pool) when no test override
	// is present. Tests that supply a custom host/root pool keep using the
	// standalone transport below.
	var result egress.ProfileProbe
	var err error
	useLeaseClient := lease.client != nil
	if lease.client == nil && lease.newClient != nil && p.Host == "" && p.RootCAs == nil {
		lease.clientOnce.Do(func() {
			var client cachedClient
			client, lease.clientErr = lease.newClient()
			lease.client, lease.browser = client.client, client.browser
		})
		if lease.clientErr != nil {
			return egress.ProfileProbe{}, lease.clientErr
		}
		useLeaseClient = lease.client != nil
	}
	if useLeaseClient && p.Host == "" && p.RootCAs == nil {
		result, err = probeExit(ctx, lease.client, lease.ProxyURL, host)
	} else {
		dial, dialErr := browserProxyDialer(lease.ProxyURL)
		if dialErr != nil || dial == nil {
			return egress.ProfileProbe{}, errors.New("预检代理配置无效")
		}
		transport := &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: p.RootCAs, MinVersion: tls.VersionTLS12},
			DisableKeepAlives: true,
			// net/http detaches a dial from its request so it can serve later
			// requests. This one-shot probe must stop at the task deadline.
			DialContext: func(dialCtx context.Context, network, address string) (net.Conn, error) {
				bounded, cancel := context.WithCancel(dialCtx)
				defer cancel()
				stop := context.AfterFunc(ctx, cancel)
				defer stop()
				return dial(bounded, network, address)
			},
		}
		client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		defer client.CloseIdleConnections()
		result, err = probeExit(ctx, client, lease.ProxyURL, host)
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	// A reachable probe service with an unusual payload (for example an
	// outage/rate-limit page) still proves the proxy tunnel and TLS path work.
	// Do not block a valid Muse task solely because the auxiliary exit lookup
	// returned no usable IP/country.
	if err != nil && result.HTTPStatus != 0 && (result.ErrorCode == "http" || result.ErrorCode == "invalid_response") {
		return result, nil
	}
	return result, err
}
