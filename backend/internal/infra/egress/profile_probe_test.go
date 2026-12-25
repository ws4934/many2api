package egress

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	domain "github.com/chenyme/grok2api/backend/internal/domain/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
)

func TestProfileProbeFixedEndpoint(t *testing.T) {
	for _, tt := range []struct {
		status     int
		body, code string
	}{
		{200, `{"ip":"203.0.113.6","country":"sg","extra":"private-marker"}`, ""},
		{302, "private-marker", "http"},
		{200, `{"ip":"private-marker","country":"secret"}`, "invalid_response"},
	} {
		client := &scriptedRequestClient{do: func(_ int, r *http.Request) (*http.Response, error) {
			if r.URL.String() != "https://api.country.is/" || r.Method != "GET" || r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Cookie") != "" {
				t.Fatal("unexpected probe request")
			}
			return &http.Response{StatusCode: tt.status, Body: io.NopCloser(strings.NewReader(tt.body))}, nil
		}}
		got := checkProfile(t.Context(), client, "socks5h://fixture.invalid")
		data, _ := json.Marshal(got)
		if client.calls != 1 || got.ErrorCode != tt.code || strings.Contains(string(data), "private-marker") || got.TestedAt.IsZero() {
			t.Fatalf("wrong profile result: %s", data)
		}
		if tt.code == "" && (got.Country != "SG" || got.ExitIP != "203.0.113.6" || got.Phases[len(got.Phases)-1].Stage != "body") {
			t.Fatalf("missing probe data: %+v", got)
		}
	}
}

// Stop a real SOCKS transport on either side of its CONNECT acknowledgement.
func TestProfileProbeEOFStage(t *testing.T) {
	cipher, err := security.NewCipher("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(nil, cipher)
	if got := m.ProbeProxyProfile(t.Context(), domain.ProxyProfile{}); got.ErrorCode != "configuration" {
		t.Fatal("missing proxy must not use direct egress")
	}
	for _, stage := range []string{"socks", "tls"} {
		t.Run(stage, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			go func() {
				c, err := l.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				var buf [512]byte
				if _, err = io.ReadFull(c, buf[:2]); err != nil {
					return
				}
				if _, err = io.ReadFull(c, buf[:int(buf[1])]); err != nil || stage == "socks" {
					return
				}
				_, _ = c.Write([]byte{5, 0})
				if _, err = io.ReadFull(c, buf[:4]); err != nil {
					return
				}
				if _, err = readSOCKS5Host(c, buf[3]); err != nil {
					return
				}
				if _, err = io.ReadFull(c, buf[:2]); err != nil {
					return
				}
				_, _ = c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 80})
				// Consume the first TLS record and close without a ServerHello.
				if _, err = io.ReadFull(c, buf[:5]); err == nil {
					_, _ = io.CopyN(io.Discard, c, int64(buf[3])*256+int64(buf[4]))
				}
			}()
			encrypted, err := cipher.Encrypt("socks5h://" + l.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			got := m.ProbeProxyProfile(t.Context(), domain.ProxyProfile{ID: 4, EncryptedProxyURL: encrypted})
			if got.ErrorCode != "eof" || len(got.Phases) == 0 || got.Phases[len(got.Phases)-1].Stage != stage || got.HTTPStatus != 0 {
				t.Fatalf("wrong stage: %+v", got)
			}
		})
	}
}

func TestProfileProbeUsesDistinctStickySessionPerProxyURL(t *testing.T) {
	cipher, err := security.NewCipher("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(nil, cipher)
	encrypt := func(raw string) string {
		value, encryptErr := cipher.Encrypt(raw)
		if encryptErr != nil {
			t.Fatal(encryptErr)
		}
		return value
	}
	us, _, _, err := m.prepareProbe(preparedEgressProbe{}, encrypt("socks5h://acct-region-US-sid-{account}-t-3:pass@proxy.example:1080"))
	if err != nil {
		t.Fatal(err)
	}
	sg, _, _, err := m.prepareProbe(preparedEgressProbe{}, encrypt("socks5h://acct-region-SG-sid-{account}-t-10:pass@proxy.example:1080"))
	if err != nil {
		t.Fatal(err)
	}
	if us.proxyURL == sg.proxyURL || us.proxyURL == "" || sg.proxyURL == "" {
		t.Fatalf("probe URLs must differ: us=%q sg=%q", us.proxyURL, sg.proxyURL)
	}
	if !strings.Contains(us.proxyURL, "-region-US-sid-egress_probe_") || !strings.Contains(sg.proxyURL, "-region-SG-sid-egress_probe_") {
		t.Fatalf("probe session keys missing: us=%q sg=%q", us.proxyURL, sg.proxyURL)
	}
	if strings.Contains(us.proxyURL, "{account}") || strings.Contains(sg.proxyURL, "{account}") {
		t.Fatalf("placeholder left in probe URLs: us=%q sg=%q", us.proxyURL, sg.proxyURL)
	}
}
