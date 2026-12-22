package egress

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"time"

	domain "github.com/chenyme/grok2api/backend/internal/domain/egress"
)

const profileProbeHost = "api.country.is"

// A profile check uses a fresh browser transport, not a cached task tunnel or
// a temporary routing node. Neither the URL nor the request is caller supplied.
func (m *Manager) ProbeProxyProfile(ctx context.Context, profile domain.ProxyProfile) domain.ProfileProbe {
	target, _, _, err := m.prepareProbe(preparedEgressProbe{}, profile.EncryptedProxyURL)
	if err != nil {
		return domain.ProfileProbe{TestedAt: time.Now().UTC(), ErrorCode: "configuration"}
	}
	client, err := newBrowserClient(target.proxyURL, DefaultUserAgent)
	if err != nil {
		return domain.ProfileProbe{TestedAt: time.Now().UTC(), ErrorCode: "configuration"}
	}
	defer client.CloseIdleConnections()
	return checkProfile(ctx, client, target.proxyURL)
}

func checkProfile(ctx context.Context, client requestClient, proxyURL string) (result domain.ProfileProbe) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	start := time.Now()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+profileProbeHost+"/", nil)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", DefaultUserAgent)
	req, trace := TraceConnection(req, proxyURL)
	defer func() {
		result.Phases = trace.Finish()
		result.LatencyMS = time.Since(start).Milliseconds()
		result.TestedAt = time.Now().UTC()
	}()
	resp, err := client.Do(req)
	if err != nil {
		result.ErrorCode = cmp.Or(ConnectionErrorCode(err), "connection")
		return
	}
	defer resp.Body.Close()
	result.HTTPStatus = resp.StatusCode
	if resp.StatusCode != http.StatusOK {
		result.ErrorCode = "http"
		return
	}
	trace.ReadingBody()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	if err != nil {
		result.ErrorCode = cmp.Or(ConnectionErrorCode(err), "read")
		return
	}
	var info struct{ IP, Country string }
	if json.Unmarshal(data, &info) != nil {
		result.ErrorCode = "invalid_response"
		return
	}
	ip, err := netip.ParseAddr(info.IP)
	if err != nil || ip.Zone() != "" {
		result.ErrorCode = "invalid_response"
		return
	}
	result.ExitIP = ip.String()
	if cc := strings.ToUpper(info.Country); len(cc) == 2 && cc[0] >= 'A' && cc[0] <= 'Z' && cc[1] >= 'A' && cc[1] <= 'Z' {
		result.Country = cc
	}
	return
}
