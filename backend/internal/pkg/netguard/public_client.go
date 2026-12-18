package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// NewPublicClient downloads anonymous HTTPS resources directly, independently
// of API egress and HTTP_PROXY/HTTPS_PROXY. The caller owns the body and deadline.
// Connections are pooled; each new connection resolves, validates and pins its
// destination, including redirects. It never falls back to an API proxy.
func NewPublicClient() *http.Client {
	dialer := &net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}
	public := publicDialer{resolve: net.DefaultResolver, dial: dialer.DialContext}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = public.DialContext
	transport.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{
		Transport: &publicTransport{transport: transport},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 3 {
				return errors.New("资源下载重定向次数过多")
			}
			return validatePublicRequest(req)
		},
	}
}

type publicTransport struct{ transport *http.Transport }

func (t *publicTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := validatePublicRequest(req); err != nil {
		return nil, err
	}
	request := req.Clone(req.Context())
	for key := range request.Header {
		switch strings.ToLower(key) {
		case "authorization", "proxy-authorization", "cookie", "dpop", "x-api-key", "x-xai-token-auth", "referer":
			delete(request.Header, key)
		}
	}
	return t.transport.RoundTrip(request)
}

func (t *publicTransport) CloseIdleConnections() { t.transport.CloseIdleConnections() }

func validatePublicRequest(req *http.Request) error {
	if req.URL == nil || req.URL.Scheme != "https" || req.URL.Hostname() == "" || req.URL.User != nil {
		return errors.New("资源下载地址必须是无用户信息的 HTTPS 地址")
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return errors.New("公开资源客户端仅支持下载")
	}
	if address, err := netip.ParseAddr(req.URL.Hostname()); err == nil && !IsPublicAddress(address) {
		return errors.New("资源下载地址不能指向非公网地址")
	}
	return nil
}

type publicResolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type publicDialer struct {
	resolve publicResolver
	dial    func(context.Context, string, string) (net.Conn, error)
}

func (d publicDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := d.resolve.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(addresses) == 0 {
		return nil, errors.New("资源下载地址没有可用的公网 IP")
	}
	for _, ip := range addresses {
		if !IsPublicAddress(ip) {
			return nil, errors.New("资源下载地址解析到非公网 IP")
		}
	}
	// Race address families only after validating the full DNS answer. Dial
	// numeric addresses directly so a second DNS lookup cannot change the peer.
	var primary, alternate []netip.Addr
	for _, ip := range addresses {
		if network == "tcp4" && !ip.Is4() || network == "tcp6" && !ip.Is6() {
			continue
		}
		if network != "tcp" || ip.Is4() == addresses[0].Is4() {
			primary = append(primary, ip)
		} else {
			alternate = append(alternate, ip)
		}
	}
	dialFamily := func(ctx context.Context, ips []netip.Addr) (net.Conn, error) {
		var last error = errors.New("没有匹配网络的公网地址")
		for _, ip := range ips {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			c, e := d.dial(ctx, network, net.JoinHostPort(ip.String(), port))
			if e == nil {
				return c, nil
			}
			last = e
		}
		return nil, last
	}
	if len(alternate) == 0 {
		return dialFamily(ctx, primary)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type outcome struct {
		conn net.Conn
		err  error
	}
	results := make(chan outcome)
	run := func(ips []netip.Addr) {
		c, e := dialFamily(ctx, ips)
		select {
		case results <- outcome{c, e}:
		case <-ctx.Done():
			if c != nil {
				_ = c.Close()
			}
		}
	}
	delay := 250 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		delay = min(delay, time.Until(deadline)/4)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	start := timer.C
	go run(primary)
	var first error
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-start:
			start = nil
			go run(alternate)
		case out := <-results:
			if out.err == nil {
				return out.conn, nil
			}
			if first != nil {
				return nil, errors.Join(first, out.err)
			}
			first = out.err
			if start != nil {
				start = nil
				go run(alternate)
			}
		}
	}
}
