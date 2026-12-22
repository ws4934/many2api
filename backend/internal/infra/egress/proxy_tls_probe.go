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
	dial, err := browserProxyDialer(lease.ProxyURL)
	if err != nil || dial == nil {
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
	result, err := probeExit(ctx, client, lease.ProxyURL, cmp.Or(p.Host, profileProbeHost))
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err == nil && result.Country == "" {
		result.ErrorCode = "invalid_response"
		err = errors.New("出口检测服务未返回国家代码")
	}
	return result, err
}
