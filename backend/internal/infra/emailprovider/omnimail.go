package emailprovider

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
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
	strict      bool
	baseURL     string
	loginEmail  string
	password    string
	mode        string // "domain" or "icloud"
	domain      string
	forward     string
	accountID   string
	pool        AliasPool
	client      tlsclient.HttpClient
	dial        func(context.Context, string, string) (net.Conn, error)
	mu          sync.Mutex
	apiKeyAuth  bool
	accessToken string
	expiresAt   time.Time
}

// OmniMail reads aliases live from Apple: two calls, each up to two 15s attempts.
const aliasListTimeoutSeconds = 75

func newOmniMailClient(dial func(context.Context, string, string) (net.Conn, error), timeoutSeconds int) tlsclient.HttpClient {
	opts := []tlsclient.HttpClientOption{
		tlsclient.WithTimeoutSeconds(timeoutSeconds),
		// A 307/308 could forward the login body to a different origin.
		tlsclient.WithNotFollowRedirects(),
		tlsclient.WithClientProfile(profiles.Chrome_133),
	}
	if dial != nil {
		opts = append(opts, tlsclient.WithDialContext(dial))
	}
	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(), opts...)
	if err != nil {
		return nil
	}
	return client
}

func NewOmniMailProvider(cfg Config, mode string) *OmniMailProvider {
	forward := strings.TrimSpace(cfg.ICloudForward)
	o := &OmniMailProvider{strict: cfg.MuseOTP,
		baseURL: strings.TrimRight(strings.TrimSpace(cfg.OmniMailBaseURL), "/"),
		mode:    mode, domain: strings.TrimSpace(cfg.OmniMailDomain),
		forward: forward, accountID: strings.TrimSpace(cfg.ICloudAccountID), pool: cfg.Pool,
		client: newOmniMailClient(cfg.DialContext, 30), dial: cfg.DialContext,
	}
	if key := cfg.omniMailAPIKey(); key != "" {
		// A static bearer has no expiry or password fallback.
		o.apiKeyAuth, o.accessToken = true, key
	} else {
		o.loginEmail, o.password = cfg.OmniMailEmail, cfg.OmniMailPassword
	}
	return o
}

var (
	ErrOmniMailInvalidKey = errors.New("OmniMail API Key 无效或已撤销")
	ErrOmniMailForbidden  = errors.New("OmniMail API Key 缺少所需权限")
)

func isOmniMailKeyError(err error) bool {
	return errors.Is(err, ErrOmniMailInvalidKey) || errors.Is(err, ErrOmniMailForbidden)
}

func (o *OmniMailProvider) Name() string {
	if o.mode == "icloud" {
		return "icloud"
	}
	return "omnimail"
}
func (o *OmniMailProvider) SupportsAutoOTP() bool { return true }

// SupportsEmail reports whether this OmniMail provider can receive OTP mail
// for the given address (self-hosted domain mailbox or forwarded iCloud alias).
func (o *OmniMailProvider) SupportsEmail(ctx context.Context, email string) (bool, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndex(email, "@")
	if at <= 0 || at == len(email)-1 {
		return false, nil
	}
	domain := email[at+1:]
	if domain == "icloud.com" {
		return o.mode == "icloud" && strings.TrimSpace(o.forward) != "", nil
	}
	if o.mode != "domain" {
		return false, nil
	}
	if o.domain != "" && strings.EqualFold(o.domain, domain) {
		return true, nil
	}
	domains, err := o.ActiveDomains(ctx)
	return slices.Contains(domains, domain), err
}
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
	if auth && o.apiKeyAuth {
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return nil, ErrOmniMailInvalidKey
		case http.StatusForbidden:
			return nil, ErrOmniMailForbidden
		}
	}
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

var ErrDomainUnavailable = errors.New("所选域名已停用或不存在，请刷新后重新选择")
var ErrNoActiveDomains = errors.New("OmniMail 没有已启用的自建域名")

// ActiveDomains projects the same list for the admin picker and mailbox creation.
// OmniMail includes disabled domains for administrator accounts.
func (o *OmniMailProvider) ActiveDomains(ctx context.Context) ([]string, error) {
	data, err := o.do(ctx, http.MethodGet, "/api/domains", nil, nil, true)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0)
	seen := make(map[string]bool)
	for _, item := range asList(data["domains"]) {
		d := asMap(item)
		if active, _ := d["isActive"].(bool); !active {
			continue
		}
		name, _ := d["name"].(string)
		if name == "" {
			name, _ = d["domain"].(string)
		}
		name = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
		if name == "" || seen[name] || strings.ContainsAny(name, "@/ \t\r\n") {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names, nil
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

// activeAliases lists the usable aliases of the configured (or first active) iCloud account.
func (o *OmniMailProvider) activeAliases(ctx context.Context) ([]string, error) {
	aid := o.accountID
	if aid == "" {
		accounts, err := o.icloudAccounts(ctx)
		if err != nil {
			return nil, err
		}
		for _, acc := range accounts {
			status, _ := acc["status"].(string)
			if status == "" || status == "active" {
				aid, _ = acc["id"].(string)
				break
			}
		}
		if aid == "" {
			return nil, errors.New("OmniMail 没有可用的 iCloud 账号")
		}
	}
	aliases, err := o.icloudAliases(ctx, aid)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, al := range aliases {
		if active, ok := al["active"].(bool); ok && !active {
			continue
		}
		if email, _ := al["email"].(string); strings.TrimSpace(email) != "" {
			out = append(out, email)
		}
	}
	return out, nil
}

// SyncAliases copies the OmniMail alias list into the pool. It uses its own
// client so that only this call may outlast the normal request timeout.
func (o *OmniMailProvider) SyncAliases(ctx context.Context) (emailpool.AliasSync, error) {
	if err := o.ensureLogin(ctx); err != nil {
		return emailpool.AliasSync{}, err
	}
	o.mu.Lock()
	if o.client == nil {
		o.mu.Unlock()
		return emailpool.AliasSync{}, io.ErrClosedPipe
	}
	slow := &OmniMailProvider{
		baseURL: o.baseURL, loginEmail: o.loginEmail, password: o.password, accountID: o.accountID,
		apiKeyAuth: o.apiKeyAuth, accessToken: o.accessToken, expiresAt: o.expiresAt,
		client: newOmniMailClient(o.dial, aliasListTimeoutSeconds),
	}
	o.mu.Unlock()
	defer slow.Close()
	emails, err := slow.activeAliases(ctx)
	if err != nil {
		return emailpool.AliasSync{}, err
	}
	if len(emails) == 0 {
		// Also covers an unreadable body: never clear the inventory on it.
		return emailpool.AliasSync{}, errors.New("OmniMail 没有返回可用的 iCloud 隐私地址")
	}
	return o.pool.SyncICloudAliases(ctx, emails)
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
	reserved := false
	if email == "" {
		if o.mode == "icloud" {
			if o.pool == nil {
				return Prepared{}, errors.New("邮箱池未初始化")
			}
			// Use the local inventory first. OmniMail is only needed once it runs out.
			alias, err := o.pool.ClaimICloudAlias(ctx, usedFor)
			if errors.Is(err, repository.ErrNotFound) {
				if _, err := o.SyncAliases(ctx); err != nil {
					return Prepared{}, fmt.Errorf("同步 iCloud 隐私地址失败: %w", err)
				}
				alias, err = o.pool.ClaimICloudAlias(ctx, usedFor)
			}
			if errors.Is(err, repository.ErrNotFound) {
				return Prepared{}, errors.New("OmniMail 没有未使用的 iCloud 隐私邮箱")
			}
			if err != nil {
				return Prepared{}, err
			}
			if mailbox == "" {
				mailbox = o.forward
			}
			return Prepared{Email: alias, Mailbox: mailbox, Meta: meta, Reserved: true}, nil
		}
		candidates, err := o.ActiveDomains(ctx)
		if err != nil {
			return Prepared{}, err
		}
		if domain := strings.ToLower(o.domain); domain != "" {
			if !slices.Contains(candidates, domain) {
				return Prepared{}, ErrDomainUnavailable
			}
			candidates = []string{domain}
		} else if len(candidates) == 0 {
			return Prepared{}, ErrNoActiveDomains
		} else {
			// Each task has its own provider, so a per-instance cursor would
			// always start at the first domain. Randomize the fallback order too.
			mathrand.Shuffle(len(candidates), func(i, j int) {
				candidates[i], candidates[j] = candidates[j], candidates[i]
			})
		}
		var lastErr error
		for _, domain := range candidates {
			address := randomPrefix() + "@" + domain
			if err := o.addMailbox(ctx, address); err != nil {
				if isOmniMailKeyError(err) {
					return Prepared{}, err
				}
				lastErr = err
				continue
			}
			email = address
			meta["domain"] = domain
			if o.pool != nil {
				if err := o.pool.MarkEmailPoolUsed(ctx, emailpool.KindDomain, "omnimail", email, domain, usedFor); err != nil {
					return Prepared{}, err
				}
			}
			mailbox = email
			return Prepared{Email: email, Mailbox: mailbox, Meta: meta}, nil
		}
		if lastErr == nil {
			lastErr = errors.New("OmniMail 创建域名邮箱失败")
		}
		return Prepared{}, lastErr
	}
	lower := strings.ToLower(email)
	if strings.HasSuffix(lower, "@icloud.com") {
		if o.pool != nil {
			if err := o.pool.MarkEmailPoolUsed(ctx, emailpool.KindICloud, "omnimail", lower, "", usedFor); err != nil {
				return Prepared{}, err
			}
			reserved = true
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
	return Prepared{Email: email, Mailbox: mailbox, Meta: meta, Reserved: reserved}, nil
}

func (o *OmniMailProvider) messages(ctx context.Context, mailbox, recipient string) ([]map[string]any, error) {
	out, _, err := o.messagesSince(ctx, mailbox, recipient, "")
	return out, err
}

// messagesSince skips the listing when the mailbox state still has the given
// version, so OTP polling does not rescan the inbox every few seconds.
func (o *OmniMailProvider) messagesSince(ctx context.Context, mailbox, recipient, version string) ([]map[string]any, string, error) {
	params := url.Values{"folder": {"inbox"}, "mailbox": {mailbox}, "limit": {"30"}}
	if recipient != "" {
		params.Set("recipient", strings.ToLower(recipient))
	}
	if version != "" {
		params.Set("version", version)
	}
	data, err := o.do(ctx, http.MethodGet, "/api/messages", params, nil, true)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if value, ok := data["version"].(float64); ok {
		next = strconv.FormatInt(int64(value), 10)
	}
	var out []map[string]any
	for _, item := range asList(data["messages"]) {
		if m := asMap(item); m != nil {
			out = append(out, m)
		}
	}
	return out, next, nil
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

func explicitRecipient(m map[string]any) bool {
	for _, field := range []string{"recipients", "cc"} {
		if len(asList(m[field])) > 0 {
			return true
		}
		if s, _ := m[field].(string); strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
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
	version := ""
	for {
		msgs, next, err := o.messagesSince(ctx, mailbox, email, version)
		if isOmniMailKeyError(err) {
			return "", nil, err
		}
		if err == nil {
			version = next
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
				if o.strict {
					preview, _ := m["preview"].(string)
					date, ok := m["date"].(float64)
					if !ok || int64(date) < sinceMS || !museMail(sender, subject, preview, o.mode == "icloud") {
						continue
					}
				}
				if subjectContains != "" && !strings.Contains(strings.ToLower(subject), strings.ToLower(subjectContains)) {
					continue
				}
				if senderContains != "" && !strings.Contains(strings.ToLower(sender), strings.ToLower(senderContains)) {
					continue
				}
				// OmniMail filters by To or Cc, but summaries only include To.
				// Check the full recipient list before accepting a Cc-only match.
				code := ""
				if hasRecipient(m, email) {
					preview, _ := m["preview"].(string)
					code = extractOTP(preview, subject)
				}
				if code == "" {
					detail, derr := o.do(ctx, http.MethodGet, "/api/messages/"+url.PathEscape(id), nil, nil, true)
					if isOmniMailKeyError(derr) {
						return "", nil, derr
					}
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
				version = "" // list a matching mail again until its code is readable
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
