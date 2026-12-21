package emailprovider

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

// OmniMailProvider talks to a self-hosted OmniMail instance (REST).
type OmniMailProvider struct {
	baseURL     string
	loginEmail  string
	password    string
	mode        string // "domain" or "icloud"
	domain      string
	forward     string
	accountID   string
	pool        repository.EmailPoolRepository
	client      tlsclient.HttpClient
	mu          sync.Mutex
	accessToken string
	expiresAt   time.Time
}

func NewOmniMailProvider(cfg Config, mode string) *OmniMailProvider {
	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(),
		tlsclient.WithTimeoutSeconds(30),
		// A 307/308 could forward the login body to a different origin.
		tlsclient.WithNotFollowRedirects(),
		tlsclient.WithClientProfile(profiles.Chrome_133),
	)
	if err != nil {
		client = nil
	}
	forward := strings.TrimSpace(cfg.ICloudForward)
	return &OmniMailProvider{
		baseURL: strings.TrimRight(strings.TrimSpace(cfg.OmniMailBaseURL), "/"), loginEmail: cfg.OmniMailEmail,
		password: cfg.OmniMailPassword, mode: mode, domain: strings.TrimSpace(cfg.OmniMailDomain),
		forward: forward, accountID: strings.TrimSpace(cfg.ICloudAccountID), pool: cfg.Pool, client: client,
	}
}

func (o *OmniMailProvider) Name() string {
	if o.mode == "icloud" {
		return "icloud"
	}
	return "omnimail"
}
func (o *OmniMailProvider) SupportsAutoOTP() bool { return true }
func (o *OmniMailProvider) Close() error {
	o.mu.Lock()
	client := o.client
	o.client = nil
	o.loginEmail, o.password, o.accessToken = "", "", ""
	o.expiresAt = time.Time{}
	o.mu.Unlock()
	if client != nil {
		client.CloseIdleConnections()
	}
	return nil
}

func (o *OmniMailProvider) do(ctx context.Context, method, path string, params url.Values, body any, auth bool) (map[string]any, error) {
	return o.doWithRetry(ctx, method, path, params, body, auth, false)
}

func (o *OmniMailProvider) doWithRetry(ctx context.Context, method, path string, params url.Values, body any, auth, retried bool) (map[string]any, error) {
	target := o.baseURL + path
	if len(params) > 0 {
		target += "?" + params.Encode()
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = strings.NewReader(string(data))
	}
	req, err := fhttp.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		if err := o.ensureLogin(ctx); err != nil {
			return nil, err
		}
	}
	o.mu.Lock()
	client, token := o.client, o.accessToken
	o.mu.Unlock()
	if client == nil {
		return nil, io.ErrClosedPipe
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode == http.StatusUnauthorized && auth && !retried {
		// Retry once with a fresh login.
		o.mu.Lock()
		o.accessToken = ""
		o.mu.Unlock()
		if err := o.ensureLogin(ctx); err != nil {
			return nil, err
		}
		return o.doWithRetry(ctx, method, path, params, body, true, true)
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("OmniMail %s 请求失败 (HTTP %d)", method, resp.StatusCode)
	}
	var out map[string]any
	if len(data) > 0 && json.Unmarshal(data, &out) != nil {
		return map[string]any{}, nil
	}
	return out, nil
}

func (o *OmniMailProvider) ensureLogin(ctx context.Context) error {
	o.mu.Lock()
	if o.client == nil {
		o.mu.Unlock()
		return io.ErrClosedPipe
	}
	if o.accessToken != "" && (o.expiresAt.IsZero() || time.Now().Before(o.expiresAt)) {
		o.mu.Unlock()
		return nil
	}
	email, password := o.loginEmail, o.password
	o.mu.Unlock()
	data, err := o.do(ctx, http.MethodPost, "/api/auth/token", nil, map[string]any{
		"email": email, "password": password, "deviceName": "many2api-muse-register",
	}, false)
	if err != nil {
		return fmt.Errorf("OmniMail login: %w", err)
	}
	token, _ := data["accessToken"].(string)
	if token == "" {
		return errors.New("OmniMail login returned no accessToken")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.client == nil {
		// A late response must not restore credentials after cancellation.
		return io.ErrClosedPipe
	}
	o.accessToken = token
	if exp, ok := data["expiresIn"].(float64); ok && exp > 0 {
		ttl := exp - 60
		if ttl < 30 {
			ttl = 30
		}
		o.expiresAt = time.Now().Add(time.Duration(ttl) * time.Second)
	} else {
		o.expiresAt = time.Now().Add(10 * time.Minute)
	}
	return nil
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}
func asList(v any) []any {
	if l, ok := v.([]any); ok {
		return l
	}
	return nil
}

func (o *OmniMailProvider) listDomains(ctx context.Context) ([]map[string]any, error) {
	data, err := o.do(ctx, http.MethodGet, "/api/domains", nil, nil, true)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, item := range asList(data["domains"]) {
		if m := asMap(item); m != nil {
			out = append(out, m)
		}
	}
	return out, nil
}

func (o *OmniMailProvider) addMailbox(ctx context.Context, address string) error {
	_, err := o.do(ctx, http.MethodPost, "/api/mailboxes", nil, map[string]any{"address": address}, true)
	return err
}

func (o *OmniMailProvider) icloudAccounts(ctx context.Context) ([]map[string]any, error) {
	data, err := o.do(ctx, http.MethodGet, "/api/icloud/accounts", nil, nil, true)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, item := range asList(data["accounts"]) {
		if m := asMap(item); m != nil {
			out = append(out, m)
		}
	}
	return out, nil
}

func (o *OmniMailProvider) icloudAliases(ctx context.Context, accountID string) ([]map[string]any, error) {
	data, err := o.do(ctx, http.MethodGet, "/api/icloud/aliases", url.Values{"accountId": {accountID}}, nil, true)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, item := range asList(data["aliases"]) {
		if m := asMap(item); m != nil {
			out = append(out, m)
		}
	}
	return out, nil
}

func randomPrefix() string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	buf := make([]byte, 8)
	_, _ = rand.Read(buf)
	for i := range buf {
		buf[i] = chars[int(buf[i])%len(chars)]
	}
	return "muse" + string(buf)
}

func (o *OmniMailProvider) Prepare(ctx context.Context, email, mailbox, usedFor string) (Prepared, error) {
	email = strings.TrimSpace(email)
	mailbox = strings.TrimSpace(mailbox)
	if mailbox == "" && o.forward == "" && ((email == "" && o.mode == "icloud") || strings.HasSuffix(strings.ToLower(email), "@icloud.com")) {
		return Prepared{}, errors.New("未配置 iCloud 转发邮箱")
	}
	meta := map[string]any{}
	if email == "" {
		if o.mode == "icloud" {
			accounts, err := o.icloudAccounts(ctx)
			if err != nil {
				return Prepared{}, err
			}
			aid := o.accountID
			if aid == "" {
				for _, acc := range accounts {
					status, _ := acc["status"].(string)
					if status == "" || status == "active" {
						aid, _ = acc["id"].(string)
						break
					}
				}
			}
			if aid == "" {
				return Prepared{}, errors.New("OmniMail 没有可用的 iCloud 账号")
			}
			aliases, err := o.icloudAliases(ctx, aid)
			if err != nil {
				return Prepared{}, err
			}
			used := map[string]bool{}
			if o.pool != nil {
				entries, err := o.pool.ListEmailPool(ctx, emailpool.KindICloud)
				if err != nil {
					return Prepared{}, err
				}
				for _, entry := range entries {
					if entry.Status == emailpool.StatusUsed {
						used[strings.ToLower(entry.Email)] = true
					}
				}
			}
			for _, al := range aliases {
				if active, ok := al["active"].(bool); ok && !active {
					continue
				}
				candidate, _ := al["email"].(string)
				candidate = strings.ToLower(strings.TrimSpace(candidate))
				if candidate == "" || used[candidate] {
					continue
				}
				email = candidate
				meta["account_id"] = aid
				if o.pool != nil {
					if err := o.pool.MarkEmailPoolUsed(ctx, emailpool.KindICloud, "omnimail", email, "", usedFor); err != nil {
						return Prepared{}, err
					}
				}
				break
			}
			if email == "" {
				return Prepared{}, errors.New("OmniMail 没有未使用的 iCloud 隐私邮箱")
			}
			if mailbox == "" {
				mailbox = o.forward
			}
			return Prepared{Email: email, Mailbox: mailbox, Meta: meta}, nil
		}
		// domain mailbox mode
		domain := o.domain
		if domain == "" {
			domains, err := o.listDomains(ctx)
			if err != nil {
				return Prepared{}, err
			}
			for _, d := range domains {
				if active, ok := d["isActive"].(bool); ok && !active {
					continue
				}
				domain, _ = d["name"].(string)
				if domain != "" {
					break
				}
			}
		}
		if domain == "" {
			return Prepared{}, errors.New("OmniMail 没有可用域名")
		}
		email = randomPrefix() + "@" + domain
		if err := o.addMailbox(ctx, email); err != nil {
			return Prepared{}, err
		}
		meta["domain"] = domain
		if o.pool != nil {
			if err := o.pool.MarkEmailPoolUsed(ctx, emailpool.KindDomain, "omnimail", email, domain, usedFor); err != nil {
				return Prepared{}, err
			}
		}
		mailbox = email
		return Prepared{Email: email, Mailbox: mailbox, Meta: meta}, nil
	}
	lower := strings.ToLower(email)
	if strings.HasSuffix(lower, "@icloud.com") {
		if o.pool != nil {
			if err := o.pool.MarkEmailPoolUsed(ctx, emailpool.KindICloud, "omnimail", lower, "", usedFor); err != nil {
				return Prepared{}, err
			}
		}
		if mailbox == "" {
			mailbox = o.forward
		}
	} else {
		if o.pool != nil && strings.Contains(lower, "@") && !strings.HasSuffix(lower, "@gmail.com") {
			if err := o.pool.MarkEmailPoolUsed(ctx, emailpool.KindDomain, "omnimail", lower, strings.SplitN(lower, "@", 2)[1], usedFor); err != nil {
				return Prepared{}, err
			}
		}
		if mailbox == "" {
			mailbox = lower
		}
	}
	return Prepared{Email: email, Mailbox: mailbox, Meta: meta}, nil
}

func (o *OmniMailProvider) messages(ctx context.Context, mailbox, recipient string) ([]map[string]any, error) {
	params := url.Values{"folder": {"inbox"}, "mailbox": {mailbox}, "limit": {"30"}}
	if recipient != "" {
		params.Set("recipient", strings.ToLower(recipient))
	}
	data, err := o.do(ctx, http.MethodGet, "/api/messages", params, nil, true)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, item := range asList(data["messages"]) {
		if m := asMap(item); m != nil {
			out = append(out, m)
		}
	}
	return out, nil
}

func (o *OmniMailProvider) Baseline(ctx context.Context, email, mailbox string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	if strings.TrimSpace(mailbox) == "" {
		return out, nil
	}
	msgs, err := o.messages(ctx, mailbox, email)
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		if id, _ := m["id"].(string); id != "" {
			out[id] = struct{}{}
		}
	}
	return out, nil
}

var otpPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(?:confirmation\s+code|security\s+code|verification\s+code|验证码|驗證碼|認証コード|確認コード)[^0-9]{0,24}?([0-9]{6})`),
	regexp.MustCompile(`(?m)(?:^|[^0-9])([0-9]{6})(?:[^0-9]|$)`),
}

func extractOTP(texts ...string) string {
	for _, re := range otpPatterns {
		for _, text := range texts {
			if m := re.FindStringSubmatch(text); len(m) > 1 {
				return m[1]
			}
		}
	}
	return ""
}

func hasRecipient(msg map[string]any, recipient string) bool {
	recipient = strings.ToLower(strings.TrimSpace(recipient))
	foundField := false
	for _, field := range []string{"recipients", "cc"} {
		values := asList(msg[field])
		if len(values) == 0 {
			if raw, ok := msg[field].(string); ok && strings.TrimSpace(raw) != "" {
				values = []any{raw}
			}
		}
		if len(values) == 0 {
			continue
		}
		foundField = true
		for _, v := range values {
			addr := ""
			switch x := v.(type) {
			case string:
				addr = x
			case map[string]any:
				addr, _ = x["address"].(string)
			}
			if strings.ToLower(strings.TrimSpace(addr)) == recipient {
				return true
			}
		}
	}
	// If the API response omits recipients/cc entirely, trust the recipient
	// query parameter rather than dropping every message.
	return !foundField
}

func (o *OmniMailProvider) WaitOTP(ctx context.Context, email, mailbox string, baseline map[string]struct{}, since time.Time, timeout, pollInterval time.Duration, senderContains, subjectContains string) (string, map[string]any, error) {
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	if pollInterval <= 0 {
		pollInterval = 3 * time.Second
	}
	deadline := time.Now().Add(timeout)
	sinceMS := since.UnixMilli()
	for {
		msgs, err := o.messages(ctx, mailbox, email)
		if err == nil {
			sort.SliceStable(msgs, func(i, j int) bool {
				di, _ := msgs[i]["date"].(float64)
				dj, _ := msgs[j]["date"].(float64)
				return di > dj
			})
			for _, m := range msgs {
				id, _ := m["id"].(string)
				if id == "" {
					continue
				}
				if baseline != nil {
					if _, ok := baseline[id]; ok {
						continue
					}
				}
				if date, ok := m["date"].(float64); ok && int64(date) < sinceMS {
					continue
				}
				subject, _ := m["subject"].(string)
				sender, _ := m["senderAddress"].(string)
				if subjectContains != "" && !strings.Contains(strings.ToLower(subject), strings.ToLower(subjectContains)) {
					continue
				}
				if senderContains != "" && !strings.Contains(strings.ToLower(sender), strings.ToLower(senderContains)) {
					continue
				}
				if !hasRecipient(m, email) {
					continue
				}
				preview, _ := m["preview"].(string)
				code := extractOTP(preview, subject)
				if code == "" {
					detail, derr := o.do(ctx, http.MethodGet, "/api/messages/"+url.PathEscape(id), nil, nil, true)
					if derr == nil {
						if mm := asMap(detail["message"]); mm != nil {
							if !hasRecipient(mm, email) {
								continue
							}
							text, _ := mm["text"].(string)
							html, _ := mm["html"].(string)
							html = regexp.MustCompile(`<[^>]+>`).ReplaceAllString(html, " ")
							subj, _ := mm["subject"].(string)
							code = extractOTP(text+"\n"+html, subj, subject)
						}
					}
				}
				if code != "" {
					return code, m, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return "", nil, fmt.Errorf("OmniMail 在 %s 内未收到发往 %s 的验证码邮件", timeout, email)
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}
