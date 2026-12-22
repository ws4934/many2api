package emailprovider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// ICloudRelayProvider fetches OTP mail from an iCloud Hide-My-Email relay /
// pickup URL that embeds its own token. The credential format is
// "email----https://relay.example/path/<token>/<email>".
type ICloudRelayProvider struct {
	relayURL string
	client   *http.Client
}

func NewICloudRelayProvider(cfg Config) (Provider, error) {
	raw := strings.TrimSpace(cfg.EmailCredential)
	if raw == "" {
		return nil, errors.New("iCloud 中转渠道需要取件链接：email----https://.../token/...")
	}
	raw = strings.TrimPrefix(raw, "url:")
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("iCloud 中转链接必须是完整的 http(s):// 地址（包含 token）")
	}
	client := &http.Client{Timeout: 25 * time.Second}
	if cfg.DialContext != nil {
		client.Transport = &http.Transport{DialContext: cfg.DialContext}
	}
	return &ICloudRelayProvider{relayURL: raw, client: client}, nil
}

func (p *ICloudRelayProvider) Name() string          { return "icloud_relay" }
func (p *ICloudRelayProvider) SupportsAutoOTP() bool { return true }
func (p *ICloudRelayProvider) Close() error {
	if p.client != nil {
		p.client.CloseIdleConnections()
	}
	return nil
}

func (p *ICloudRelayProvider) Prepare(_ context.Context, email, mailbox, _ string) (Prepared, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" || !strings.Contains(email, "@") {
		return Prepared{}, errors.New("iCloud 中转渠道需要邮箱地址")
	}
	return Prepared{Email: email, Mailbox: strings.TrimSpace(mailbox)}, nil
}

var relayHTMLTagRe = regexp.MustCompile(`(?s)<script[^>]*>.*?</script>|<style[^>]*>.*?</style>|<[^>]+>`)

func (p *ICloudRelayProvider) fetch(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.relayURL, nil)
	if err != nil {
		return nil, privateRequestError(err)
	}
	req.Header.Set("Accept", "application/json, text/html, */*")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36")
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, privateRequestError(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("iCloud 中转取件失败 (HTTP %d)", resp.StatusCode)
	}
	return body, nil
}

func relayFingerprint(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func (p *ICloudRelayProvider) Baseline(ctx context.Context, _, _ string) (map[string]struct{}, error) {
	body, err := p.fetch(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]struct{}{relayFingerprint(body): {}}
	if code := relayOTP(body); code != "" {
		out["otp:"+code] = struct{}{}
	}
	return out, nil
}

func relayOTP(body []byte) string {
	raw := string(body)
	text := relayHTMLTagRe.ReplaceAllString(raw, " ")
	text = html.UnescapeString(text)
	if code := extractOTP(text, raw); code != "" {
		return code
	}
	// Relay pages sometimes embed JSON with escaped newlines/quotes; try a
	// lightly unescaped copy as a last resort.
	unescaped := strings.NewReplacer(`\n`, "\n", `\r`, "\n", `\"`, `"`, `\/`, `/`).Replace(raw)
	return extractOTP(unescaped)
}

func (p *ICloudRelayProvider) WaitOTP(ctx context.Context, email, _ string, baseline map[string]struct{}, since time.Time, timeout, pollInterval time.Duration, senderContains, subjectContains string) (string, map[string]any, error) {
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	if pollInterval <= 0 {
		pollInterval = 3 * time.Second
	}
	deadline := time.Now().Add(timeout)
	lastErr := error(nil)
	for {
		body, err := p.fetch(ctx)
		if err == nil {
			fp := relayFingerprint(body)
			_, seen := baseline[fp]
			if !seen || len(baseline) == 0 {
				// Filtering by sender/subject is best-effort for relay HTML.
				lower := strings.ToLower(string(body))
				if senderContains != "" && !strings.Contains(lower, strings.ToLower(senderContains)) {
					// keep polling: the relay may only show the latest message
				} else if subjectContains != "" && !strings.Contains(lower, strings.ToLower(subjectContains)) {
					// same
				} else if code := relayOTP(body); code != "" {
					if _, oldCode := baseline["otp:"+code]; !oldCode {
						return code, map[string]any{"relay": true, "fingerprint": fp}, nil
					}
				}
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return "", nil, fmt.Errorf("iCloud 中转在 %s 内未收到验证码: %w", timeout, lastErr)
			}
			return "", nil, fmt.Errorf("iCloud 中转在 %s 内未收到验证码", timeout)
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}
