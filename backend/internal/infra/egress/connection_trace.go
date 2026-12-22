package egress

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ftrace "github.com/bogdanfinn/fhttp/httptrace"
	"github.com/chenyme/grok2api/backend/internal/domain/egress"
)

type connectionTraceKey struct{}

// ConnectionTrace is per physical navigation, never per cached client. A
// transport may report events concurrently or after the caller has returned.
type ConnectionTrace struct {
	mu        sync.Mutex
	since     time.Time
	stage     string
	afterDial string
	phases    []egress.ConnectionPhase
}

func TraceConnection(req *http.Request, proxyURL string) (*http.Request, *ConnectionTrace) {
	ctx, trace := traceConnectionContext(req.Context(), proxyURL, req.URL.Scheme == "https")
	return req.WithContext(ctx), trace
}

func traceConnectionContext(parent context.Context, proxyURL string, secure bool) (context.Context, *ConnectionTrace) {
	t := &ConnectionTrace{since: time.Now(), stage: "connection", afterDial: "write"}
	if secure {
		t.afterDial = "tls"
	}
	afterTCP := t.afterDial
	scheme, _, _ := strings.Cut(proxyURL, ":")
	switch scheme {
	case "socks4", "socks4a", "socks5", "socks5h":
		afterTCP = "socks"
	case "https":
		afterTCP = "proxy_tls"
	case "http":
		afterTCP = "tunnel"
	case "":
	default:
		afterTCP = "proxy"
	}
	ctx := context.WithValue(parent, connectionTraceKey{}, t)
	// Pinned HTTPS uses net/http; the browser transport uses fhttp. Both
	// dial through net.Dialer, but their HTTP trace keys are distinct.
	wrote := func(err error) {
		if err == nil {
			t.advance("first_byte")
		}
	}
	firstByte := func() { t.advance("headers") }
	// With an HTTPS proxy, net/http negotiates TLS twice: first with
	// the proxy, then with the destination after CONNECT succeeds.
	var proxyHandshake atomic.Bool
	proxyHandshake.Store(scheme == "https")
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		DNSStart:     func(httptrace.DNSStartInfo) { t.advance("dns") },
		ConnectStart: func(_, _ string) { t.advance("tcp") },
		ConnectDone: func(_, _ string, err error) {
			if err == nil {
				t.advance(afterTCP)
			}
		},
		TLSHandshakeStart: func() {
			if !proxyHandshake.Load() {
				t.advance("tls")
			}
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil {
				if proxyHandshake.Swap(false) {
					t.advance("tunnel")
				} else {
					t.advance("write")
				}
			}
		},
		GotConn:              func(httptrace.GotConnInfo) { t.advance("write") },
		WroteRequest:         func(info httptrace.WroteRequestInfo) { wrote(info.Err) },
		GotFirstResponseByte: firstByte,
	})
	ctx = ftrace.WithClientTrace(ctx, &ftrace.ClientTrace{
		GotConn:              func(ftrace.GotConnInfo) { t.advance("write") },
		WroteRequest:         func(info ftrace.WroteRequestInfo) { wrote(info.Err) },
		GotFirstResponseByte: firstByte,
	})
	return ctx, t
}

// The TLS client negotiates HTTPS itself, outside net/http's TLS hooks.
// A completed proxy dial is the start of the destination handshake.
func traceProxyDial(dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if t, _ := ctx.Value(connectionTraceKey{}).(*ConnectionTrace); t != nil && err == nil {
			t.advance(t.afterDial)
		}
		return conn, err
	}
}

func (t *ConnectionTrace) advance(next string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stage == "" || t.stage == next || (next == "first_byte" && (t.stage == "headers" || t.stage == "body")) {
		return
	}
	now := time.Now()
	ms := now.Sub(t.since).Milliseconds()
	if t.stage != "connection" || ms > 0 || next == "" {
		t.phases = append(t.phases, egress.ConnectionPhase{Stage: t.stage, DurationMS: ms})
	}
	t.stage, t.since = next, now
}

func (t *ConnectionTrace) ReadingBody() { t.advance("body") }

func (t *ConnectionTrace) Finish() []egress.ConnectionPhase {
	t.advance("")
	return t.phases
}
