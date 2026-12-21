package egress

import (
	"context"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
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
	t := &ConnectionTrace{since: time.Now(), stage: "connection", afterDial: "write"}
	if req.URL.Scheme == "https" {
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
	ctx := context.WithValue(req.Context(), connectionTraceKey{}, t)
	// net.Dialer and the browser transport use different trace keys.
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		DNSStart:     func(httptrace.DNSStartInfo) { t.advance("dns") },
		ConnectStart: func(_, _ string) { t.advance("tcp") },
		ConnectDone: func(_, _ string, err error) {
			if err == nil {
				t.advance(afterTCP)
			}
		},
	})
	ctx = ftrace.WithClientTrace(ctx, &ftrace.ClientTrace{
		GotConn: func(ftrace.GotConnInfo) { t.advance("write") },
		WroteRequest: func(info ftrace.WroteRequestInfo) {
			if info.Err == nil {
				t.advance("first_byte")
			}
		},
		GotFirstResponseByte: func() { t.advance("headers") },
	})
	return req.WithContext(ctx), t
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
