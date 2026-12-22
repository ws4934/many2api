package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A local SOCKS server terminates TLS itself; no public network is used.
func TestProxyTLSProbeSOCKS(t *testing.T) {
	tlsFixture := httptest.NewTLSServer(nil)
	defer tlsFixture.Close()
	roots := x509.NewCertPool()
	roots.AddCert(tlsFixture.Certificate())
	for _, tc := range []struct{ name, code, phase string }{
		{"ok", "", "body"}, {"rejected", "socks_auth", "socks"},
		{"closed-tunnel", "eof", "tls"}, {"untrusted", "tls_failed", "tls"},
		{"unreachable", "socks_failed", "socks"}, {"policy", "socks_failed", "socks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				c, err := listener.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				read := func(n int) []byte {
					b := make([]byte, n)
					if _, err := io.ReadFull(c, b); err != nil {
						t.Error("incomplete SOCKS request")
						return make([]byte, n)
					}
					return b
				}
				greeting := read(2)
				read(int(greeting[1]))
				_, _ = c.Write([]byte{5, 2})
				auth := read(2)
				user := read(int(auth[1]))
				pass := read(int(read(1)[0]))
				if string(user) != "route-test" || string(pass) != "fixture" {
					t.Error("not the selected lease")
				}
				if tc.name == "rejected" {
					_, _ = c.Write([]byte{1, 1})
					return
				}
				_, _ = c.Write([]byte{1, 0})
				command := read(4)
				host, err := readSOCKS5Host(c, command[3])
				if err != nil || host != "example.com" || string(read(2)) != "\x01\xbb" {
					t.Error("wrong target")
					return
				}
				if tc.name == "unreachable" || tc.name == "policy" {
					reply := byte(4) // host unreachable
					if tc.name == "policy" {
						reply = 2 // connection not allowed by ruleset
					}
					_, _ = c.Write([]byte{5, reply, 0, 1, 127, 0, 0, 1, 0, 0})
					return
				}
				_, _ = c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 80})
				if tc.name == "closed-tunnel" {
					header := read(5)
					read(int(header[3])*256 + int(header[4]))
					return
				}
				peer := tls.Server(c, tlsFixture.TLS)
				err = peer.Handshake()
				if tc.name == "untrusted" {
					return
				}
				if err != nil {
					t.Error(err)
					return
				}
				req, err := http.ReadRequest(bufio.NewReader(peer))
				if err != nil || req.Method != "GET" || req.Host != "example.com" || req.Header.Get("Cookie") != "" || req.Header.Get("Authorization") != "" || req.Header.Get("Proxy-Authorization") != "" {
					t.Error("unexpected exit request", err)
					return
				}
				_, _ = io.WriteString(peer, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"+`{"ip":"2001:db8::11","country":"jp"}`)
				_ = peer.Close()
			}()
			probe := ProxyTLSProbe{Host: "example.com", RootCAs: roots}
			if tc.name == "untrusted" {
				probe.RootCAs = x509.NewCertPool()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			scheme := "socks5h"
			if tc.name == "unreachable" || tc.name == "policy" {
				scheme = "socks5"
			}
			result, err := probe.Check(ctx, &Lease{ProxyURL: scheme + "://route-test:fixture@" + listener.Addr().String()})
			phases := result.Phases
			if err == nil && (result.ExitIP != "2001:db8::11" || result.Country != "JP") {
				t.Error("wrong exit", result)
			}
			if IsSOCKSNetworkFailure(err) != (tc.name == "unreachable") {
				t.Error("unexpected SOCKS recovery decision")
			}
			if (err == nil) != (tc.code == "") || ConnectionErrorCode(err) != tc.code || len(phases) == 0 || phases[len(phases)-1].Stage != tc.phase {
				t.Fatal("phase / outcome", phases, ConnectionErrorCode(err))
			}
			<-done
		})
	}
}

func TestProxyTLSProbeRejectsDirectAndStopsOnDeadline(t *testing.T) {
	p := ProxyTLSProbe{}
	for _, lease := range []*Lease{nil, {}, {ProxyURL: "bad-url"}} {
		if _, err := p.Check(t.Context(), lease); err == nil {
			t.Fatal("unexpected direct fallback")
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.Host != profileProbeHost+":443" {
			t.Error("wrong probe target")
		}
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	result, err := p.Check(ctx, &Lease{ProxyURL: server.URL})
	phases := result.Phases
	if !errors.Is(err, context.DeadlineExceeded) || len(phases) == 0 || phases[len(phases)-1].Stage != "tunnel" || time.Since(start) > 750*time.Millisecond {
		t.Fatal("unbounded CONNECT", phases, ConnectionErrorCode(err))
	}
}

type probeStubClient struct {
	called bool
	body   string
}

func (c *probeStubClient) Do(req *http.Request) (*http.Response, error) {
	c.called = true
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(c.body)), Request: req}, nil
}
func (c *probeStubClient) CloseIdleConnections() {}

func TestProxyTLSProbeUsesLeaseClientAndToleratesMissingCountry(t *testing.T) {
	for _, body := range []string{`{"ip":"203.0.113.9","country":"SG"}`, `{"ip":"203.0.113.9"}`} {
		client := &probeStubClient{body: body}
		result, err := (ProxyTLSProbe{}).Check(t.Context(), &Lease{ProxyURL: "http://proxy.example:8080", client: client})
		if err != nil || !client.called || result.ExitIP != "203.0.113.9" {
			t.Fatalf("body=%s result=%#v err=%v called=%v", body, result, err, client.called)
		}
	}
}

func TestProxyTLSProbeInitializesDeferredLeaseClient(t *testing.T) {
	client := &probeStubClient{body: `{"ip":"203.0.113.10","country":"JP"}`}
	lease := &Lease{ProxyURL: "http://proxy.example:8080", newClient: func() (cachedClient, error) {
		return cachedClient{client: client}, nil
	}}
	result, err := (ProxyTLSProbe{}).Check(t.Context(), lease)
	if err != nil || !client.called || result.ExitIP != "203.0.113.10" {
		t.Fatalf("result=%#v err=%v called=%v", result, err, client.called)
	}
}
