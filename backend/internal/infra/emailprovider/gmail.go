package emailprovider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GmailProvider reads Muse OTP mail through the Gmail REST API using an
// OAuth2 refresh token (client_id----client_secret----refresh_token) or a
// short-lived access token.
type GmailProvider struct {
	ownsTransport bool
	strict        bool
	closed        bool
	clientID      string
	clientSecret  string
	refreshToken  string
	accessToken   string
	expiresAt     time.Time
	mu            sync.Mutex
	client        *http.Client
	apiBase       string
	tokenURL      string
}

func NewGmailProvider(cfg Config) (Provider, error) {
	cred := strings.TrimSpace(cfg.EmailCredential)
	if cred == "" {
		return nil, errors.New("Gmail 需要 OAuth 凭据：email----client_id----client_secret----refresh_token 或 access token")
	}
	transport := http.DefaultTransport
	if cfg.DialContext != nil {
		transport = &http.Transport{DialContext: cfg.DialContext}
	}
	p := &GmailProvider{ownsTransport: cfg.DialContext != nil, strict: cfg.MuseOTP, client: &http.Client{Timeout: 30 * time.Second, Transport: transport}, apiBase: "https://gmail.googleapis.com", tokenURL: "https://oauth2.googleapis.com/token"}
	parts := strings.Split(cred, "----")
	switch len(parts) {
	case 3:
		p.clientID, p.clientSecret, p.refreshToken = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2])
		if p.clientID == "" || p.clientSecret == "" || p.refreshToken == "" {
			return nil, errors.New("Gmail OAuth 凭据不完整（需要 client_id----client_secret----refresh_token）")
		}
	case 1:
		token := strings.TrimSpace(parts[0])
		token = strings.TrimPrefix(token, "access:")
		if !strings.HasPrefix(token, "ya29.") && !strings.HasPrefix(strings.TrimSpace(parts[0]), "access:") {
			return nil, errors.New("Gmail 需要 email----client_id----client_secret----refresh_token 或 access token（ya29. 开头）")
		}
		p.accessToken = token
	default:
		return nil, errors.New("Gmail OAuth 凭据格式无效：需要 client_id----client_secret----refresh_token")
	}
	return p, nil
}

func (g *GmailProvider) Name() string          { return "gmail" }
func (g *GmailProvider) SupportsAutoOTP() bool { return true }
func (g *GmailProvider) Close() error {
	if g.ownsTransport {
		g.client.CloseIdleConnections()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	g.clientSecret, g.accessToken, g.refreshToken = "", "", ""
	return nil
}

func (g *GmailProvider) Prepare(_ context.Context, email, mailbox, _ string) (Prepared, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" || !strings.Contains(email, "@") {
		return Prepared{}, errors.New("Gmail 渠道需要邮箱地址")
	}
	if mailbox == "" {
		mailbox = email
	}
	return Prepared{Email: email, Mailbox: strings.TrimSpace(mailbox)}, nil
}

func (g *GmailProvider) token(ctx context.Context, force bool) (string, error) {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return "", context.Canceled
	}
	if !force && g.accessToken != "" && (g.expiresAt.IsZero() || time.Now().Before(g.expiresAt.Add(-30*time.Second))) {
		token := g.accessToken
		g.mu.Unlock()
		return token, nil
	}
	if g.refreshToken == "" {
		token := g.accessToken
		g.mu.Unlock()
		if token == "" {
			return "", errors.New("Gmail access token 已失效且没有 refresh_token")
		}
		return token, nil
	}
	clientID, clientSecret, refresh := g.clientID, g.clientSecret, g.refreshToken
	g.mu.Unlock()
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "client_secret": {clientSecret}, "refresh_token": {refresh}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == 400 || resp.StatusCode == 401 {
		return "", ErrAuthorization
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Gmail OAuth token 刷新失败 (HTTP %d)", resp.StatusCode)
	}
	var data struct {
		AccessToken string  `json:"access_token"`
		ExpiresIn   float64 `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &data); err != nil || data.AccessToken == "" {
		return "", errors.New("Gmail OAuth token 响应缺少 access_token")
	}
	ttl := time.Duration(data.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 50 * time.Minute
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return "", context.Canceled
	}
	g.accessToken = data.AccessToken
	g.expiresAt = time.Now().Add(ttl)
	g.mu.Unlock()
	return data.AccessToken, nil
}

func (g *GmailProvider) api(ctx context.Context, method, target string, out any) error {
	force := false
	for attempt := 0; attempt < 2; attempt++ {
		token, err := g.token(ctx, force)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, target, nil)
		if err != nil {
			return privateRequestError(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		resp, err := g.client.Do(req)
		if err != nil {
			return privateRequestError(err)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		g.mu.Lock()
		refreshable := g.refreshToken != ""
		g.mu.Unlock()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 && refreshable {
			force = true
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return ErrAuthorization
		}
		if resp.StatusCode >= 400 {
			return fmt.Errorf("Gmail API 请求失败 (HTTP %d)", resp.StatusCode)
		}
		if out != nil {
			if err := json.Unmarshal(body, out); err != nil {
				return fmt.Errorf("Gmail API 响应不是 JSON: %w", err)
			}
		}
		return nil
	}
	return errors.New("Gmail API 鉴权失败")
}

func (g *GmailProvider) listMessageIDs(ctx context.Context, email string) ([]string, error) {
	query := url.Values{"maxResults": {"20"}, "q": {"to:" + email}}
	target := g.apiBase + "/gmail/v1/users/me/messages?" + query.Encode()
	var out struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := g.api(ctx, http.MethodGet, target, &out); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.Messages))
	for _, m := range out.Messages {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}

var gmailHTMLTagRe = regexp.MustCompile(`<[^>]+>`)

func (g *GmailProvider) message(ctx context.Context, id string) (map[string]any, error) {
	var out map[string]any
	target := g.apiBase + "/gmail/v1/users/me/messages/" + url.PathEscape(id) + "?format=full"
	if err := g.api(ctx, http.MethodGet, target, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func decodeGmailBody(encoding string, data string) string {
	if data == "" {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(data, "="))
	if err != nil {
		raw, err = base64.URLEncoding.DecodeString(data)
		if err != nil {
			return ""
		}
	}
	return string(raw)
}

func collectGmailParts(payload map[string]any, out *[]string) {
	if payload == nil {
		return
	}
	body := asMap(payload["body"])
	if data, _ := body["data"].(string); data != "" {
		decoded := decodeGmailBody(strFieldAny(payload, "encoding"), data)
		mime, _ := payload["mimeType"].(string)
		if strings.Contains(strings.ToLower(mime), "html") {
			decoded = gmailHTMLTagRe.ReplaceAllString(decoded, " ")
		}
		if decoded != "" {
			*out = append(*out, decoded)
		}
	}
	for _, part := range asList(payload["parts"]) {
		if m := asMap(part); m != nil {
			collectGmailParts(m, out)
		}
	}
}

func strFieldAny(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func gmailHeader(headers []any, name string) string {
	for _, item := range headers {
		if h := asMap(item); h != nil && strings.EqualFold(strFieldAny(h, "name"), name) {
			return strFieldAny(h, "value")
		}
	}
	return ""
}

func (g *GmailProvider) Baseline(ctx context.Context, email, _ string) (map[string]struct{}, error) {
	ids, err := g.listMessageIDs(ctx, strings.ToLower(strings.TrimSpace(email)))
	if err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out, nil
}

func (g *GmailProvider) WaitOTP(ctx context.Context, email, mailbox string, baseline map[string]struct{}, since time.Time, timeout, pollInterval time.Duration, senderContains, subjectContains string) (string, map[string]any, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	if pollInterval <= 0 {
		pollInterval = 3 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		ids, err := g.listMessageIDs(ctx, email)
		if errors.Is(err, ErrAuthorization) {
			return "", nil, err
		}
		if err == nil {
			for _, id := range ids {
				if baseline != nil {
					if _, seen := baseline[id]; seen {
						continue
					}
				}
				msg, err := g.message(ctx, id)
				if err != nil {
					continue
				}
				payload := asMap(msg["payload"])
				headers := asList(payload["headers"])
				subject := gmailHeader(headers, "Subject")
				sender := gmailHeader(headers, "From")
				if g.strict {
					if !museMail(sender, subject, strFieldAny(msg, "snippet"), false) {
						continue
					}
					addresses, err := mail.ParseAddressList(gmailHeader(headers, "To"))
					if err != nil || !slices.ContainsFunc(addresses, func(a *mail.Address) bool { return strings.EqualFold(a.Address, email) }) {
						continue
					}
					ms, err := strconv.ParseInt(strFieldAny(msg, "internalDate"), 10, 64)
					if err != nil || ms < since.UnixMilli() {
						continue
					}
				}
				if subjectContains != "" && !strings.Contains(strings.ToLower(subject), strings.ToLower(subjectContains)) {
					continue
				}
				if senderContains != "" && !strings.Contains(strings.ToLower(sender), strings.ToLower(senderContains)) {
					continue
				}
				if !since.IsZero() {
					if raw, ok := msg["internalDate"].(string); ok {
						var ms int64
						_, _ = fmt.Sscan(raw, &ms)
						if ms > 0 && ms < since.UnixMilli() {
							continue
						}
					}
				}
				texts := []string{subject, strFieldAny(msg, "snippet")}
				if payload != nil {
					collectGmailParts(payload, &texts)
				}
				code := extractOTP(texts...)
				if code == "" {
					// Meta/Muse HTML mails can split the code across nodes.
					code = extractOTP(strings.Join(texts, "\n"))
				}
				if code != "" {
					return code, map[string]any{"id": id, "subject": subject, "sender": sender}, nil
				}
			}
		}
		if time.Now().After(deadline) {
			if err != nil {
				return "", nil, fmt.Errorf("Gmail 在 %s 内未收到验证码邮件: %w", timeout, err)
			}
			return "", nil, fmt.Errorf("Gmail 在 %s 内未收到验证码邮件", timeout)
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}
