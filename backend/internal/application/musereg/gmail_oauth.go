package musereg

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

var (
	gmailOAuthTokenURL         = "https://oauth2.googleapis.com/token"
	gmailOAuthUserInfoURL      = "https://www.googleapis.com/oauth2/v2/userinfo"
	ErrGmailOAuthPasteRequired = errors.New("请将地址栏中的完整回调链接粘贴到发起授权的 Gmail 邮箱池页面")
)

const oauthKind = "muse_gmail_oauth"
const gmailOAuthLifetime = 10 * time.Minute

type gmailOAuthState struct {
	State          string
	AdminID        uint64
	ManualCallback bool
	ClientID       string
	RedirectURI    string
	CodeVerifier   string
	CreatedAt      time.Time
}

func randomURLSafe(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return base64.RawURLEncoding.EncodeToString(buf)
}

type GmailOAuthStartInput struct {
	RedirectURI    string `json:"redirectUri"`
	ManualCallback bool   `json:"manualCallback"`
}

// The browser doing the consent flow can be on a different host from this server.
func (s *Service) StartGmailOAuth(ctx context.Context, adminID uint64, input GmailOAuthStartInput, fallbackRedirectURI string) (string, error) {
	if adminID == 0 {
		return "", ErrSessionForbidden
	}
	cfg, _ := s.snapshot()
	clientID := strings.TrimSpace(cfg.GmailOAuthClientID)
	clientSecret := strings.TrimSpace(cfg.GmailOAuthClientSecret)
	if clientID == "" || clientSecret == "" {
		return "", InputError("请先在设置中配置 Gmail OAuth Client ID 和 Client Secret")
	}
	if input.ManualCallback {
		fallbackRedirectURI = "http://127.0.0.1"
	}
	redirectURI := cmp.Or(strings.TrimSpace(input.RedirectURI), strings.TrimSpace(cfg.GmailOAuthRedirectURI), strings.TrimSpace(fallbackRedirectURI))
	if redirectURI == "" {
		return "", InputError("缺少 Gmail OAuth 回调地址，请在设置中配置或在请求中提供 redirectUri")
	}
	state := randomURLSafe(24)
	verifier := randomURLSafe(48)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	now := s.now().Truncate(time.Microsecond)
	if s.sessions == nil || s.cipher == nil {
		return "", ErrSessionStorage
	}
	request := gmailOAuthState{State: state, AdminID: adminID, ClientID: clientID, RedirectURI: redirectURI, ManualCallback: input.ManualCallback, CodeVerifier: verifier, CreatedAt: now}
	raw, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	encrypted, err := s.cipher.Encrypt(string(raw))
	if err != nil {
		return "", err
	}
	session := account.AuthSession{ID: state, Kind: oauthKind, Provider: account.ProviderMuse, AdminID: adminID, EncryptedState: encrypted, ExpiresAt: now.Add(gmailOAuthLifetime)}
	if err := s.sessions.Create(ctx, session); err != nil {
		return "", ErrSessionStorage
	}
	query := url.Values{
		"client_id": {clientID}, "redirect_uri": {redirectURI}, "response_type": {"code"},
		"scope":       {"openid email https://www.googleapis.com/auth/gmail.readonly https://www.googleapis.com/auth/userinfo.email"},
		"access_type": {"offline"}, "prompt": {"consent"}, "include_granted_scopes": {"true"},
		"state": {state}, "code_challenge": {challenge}, "code_challenge_method": {"S256"},
	}
	return "https://accounts.google.com/o/oauth2/v2/auth?" + query.Encode(), nil
}

type gmailTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

// CompleteGmailOAuth handles the public redirect for automatic callback sessions.
func (s *Service) CompleteGmailOAuth(ctx context.Context, state, code, oauthError string) (PoolEntryView, error) {
	return s.completeGmailOAuth(ctx, 0, nil, state, code, oauthError)
}

// CompleteGmailOAuthURL parses the browser's redirect locally. Never request
// the pasted URL or include it in errors, logs or the response.
func (s *Service) CompleteGmailOAuthURL(ctx context.Context, adminID uint64, raw string) (PoolEntryView, error) {
	if adminID == 0 {
		return PoolEntryView{}, ErrSessionForbidden
	}
	const invalid = InputError("请粘贴 Google 授权后地址栏中的完整回调链接，包含 state 和 code")
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return PoolEntryView{}, invalid
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q["state"]) != 1 || q.Get("state") == "" || len(q["code"])+len(q["error"]) != 1 ||
		(strings.TrimSpace(q.Get("code")) == "" && strings.TrimSpace(q.Get("error")) == "") {
		return PoolEntryView{}, invalid
	}
	return s.completeGmailOAuth(ctx, adminID, u, q.Get("state"), q.Get("code"), q.Get("error"))
}

// Browsers serialize an empty HTTP path as "/" and omit default ports.
func gmailRedirectMatches(callback *url.URL, redirectURI string) bool {
	expected, err := url.Parse(redirectURI)
	if err != nil {
		return false
	}
	port := func(u *url.URL) string {
		if u.Scheme == "https" {
			return cmp.Or(u.Port(), "443")
		}
		return cmp.Or(u.Port(), "80")
	}
	return callback.Scheme == expected.Scheme && strings.EqualFold(callback.Hostname(), expected.Hostname()) &&
		port(callback) == port(expected) && cmp.Or(callback.EscapedPath(), "/") == cmp.Or(expected.EscapedPath(), "/")
}

// Read and consume the verifier exactly once, even across process restarts.
func (s *Service) takeGmailOAuthState(ctx context.Context, adminID uint64, callback *url.URL, state string) (gmailOAuthState, error) {
	const invalid = InputError("授权链接不属于当前管理员、已使用或已过期，请重新发起授权")
	if len(state) != 32 || s.sessions == nil || s.cipher == nil {
		return gmailOAuthState{}, invalid
	}
	session, err := s.sessions.Get(ctx, state, s.now())
	if err != nil || session.Kind != oauthKind || session.Provider != account.ProviderMuse || session.Finished || (callback != nil && session.AdminID != adminID) {
		return gmailOAuthState{}, invalid
	}
	raw, err := s.cipher.Decrypt(session.EncryptedState)
	var st gmailOAuthState
	if err != nil || json.Unmarshal([]byte(raw), &st) != nil || st.State != state || st.AdminID != session.AdminID || !session.ExpiresAt.Equal(st.CreatedAt.Add(gmailOAuthLifetime)) {
		return gmailOAuthState{}, invalid
	}
	if callback == nil && st.ManualCallback {
		return gmailOAuthState{}, ErrGmailOAuthPasteRequired
	}
	if callback != nil && !gmailRedirectMatches(callback, st.RedirectURI) {
		return gmailOAuthState{}, InputError("回调地址与本次授权不一致，请复制完整的原始链接")
	}
	session.Finished = true
	session.EncryptedState, err = s.cipher.Encrypt("{}")
	if err != nil || s.sessions.Update(ctx, session) != nil {
		return gmailOAuthState{}, invalid
	}
	return st, nil
}

func (s *Service) completeGmailOAuth(ctx context.Context, adminID uint64, callback *url.URL, state, code, oauthError string) (PoolEntryView, error) {
	st, err := s.takeGmailOAuthState(ctx, adminID, callback, state)
	if err != nil {
		return PoolEntryView{}, err
	}
	if strings.TrimSpace(oauthError) != "" {
		return PoolEntryView{}, InputError("Google 授权被取消或失败")
	}
	if strings.TrimSpace(code) == "" {
		return PoolEntryView{}, InputError("缺少 Google 授权 code")
	}
	if s.pool == nil {
		return PoolEntryView{}, errors.New("邮箱池未初始化")
	}
	cfg, _ := s.snapshot()
	clientID := strings.TrimSpace(cfg.GmailOAuthClientID)
	clientSecret := strings.TrimSpace(cfg.GmailOAuthClientSecret)
	if clientID != st.ClientID || clientSecret == "" {
		return PoolEntryView{}, InputError("Gmail OAuth 应用配置已变更，请重新发起授权")
	}
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	form := url.Values{
		"code": {strings.TrimSpace(code)}, "client_id": {clientID}, "client_secret": {clientSecret},
		"redirect_uri": {st.RedirectURI}, "grant_type": {"authorization_code"}, "code_verifier": {st.CodeVerifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gmailOAuthTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return PoolEntryView{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return PoolEntryView{}, fmt.Errorf("Gmail OAuth token 交换失败: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	var token gmailTokenResponse
	_ = json.Unmarshal(body, &token)
	if resp.StatusCode != http.StatusOK || token.AccessToken == "" {
		return PoolEntryView{}, fmt.Errorf("Gmail OAuth token 交换失败 (HTTP %d)", resp.StatusCode)
	}
	if strings.TrimSpace(token.RefreshToken) == "" {
		return PoolEntryView{}, InputError("Google 未返回 refresh_token；请到 Google 账号权限页撤销该应用授权后重试")
	}
	// Discover the authorized Gmail address.
	profileReq, err := http.NewRequestWithContext(ctx, http.MethodGet, gmailOAuthUserInfoURL, nil)
	if err != nil {
		return PoolEntryView{}, err
	}
	profileReq.Header.Set("Authorization", "Bearer "+token.AccessToken)
	profileResp, err := client.Do(profileReq)
	if err != nil {
		return PoolEntryView{}, fmt.Errorf("读取 Gmail 授权账号信息失败: %w", err)
	}
	profileBody, _ := io.ReadAll(io.LimitReader(profileResp.Body, 1<<20))
	profileResp.Body.Close()
	if profileResp.StatusCode != http.StatusOK {
		return PoolEntryView{}, fmt.Errorf("读取 Gmail 授权账号信息失败 (HTTP %d)", profileResp.StatusCode)
	}
	var profile struct {
		Email string `json:"email"`
	}
	if err := json.Unmarshal(profileBody, &profile); err != nil || strings.TrimSpace(profile.Email) == "" {
		return PoolEntryView{}, errors.New("Gmail 授权账号信息缺少 email")
	}
	email := strings.ToLower(strings.TrimSpace(profile.Email))
	at := strings.LastIndex(email, "@")
	if at <= 0 {
		return PoolEntryView{}, errors.New("Gmail 授权账号邮箱格式无效")
	}
	domain := email[at+1:]
	if domain != "gmail.com" && domain != "googlemail.com" {
		return PoolEntryView{}, InputError("当前仅支持 Gmail 账号（gmail.com / googlemail.com）")
	}
	raw, err := json.Marshal(managedGmail{clientID, token.RefreshToken})
	if err != nil {
		return PoolEntryView{}, err
	}
	metadata, err := s.encryptPoolCredential(string(raw))
	if err != nil {
		return PoolEntryView{}, err
	}
	entry := emailpool.Entry{
		Kind: emailpool.KindGmail, Provider: "gmail_oauth", Email: email, Domain: domain,
		Status: emailpool.StatusUnused, Metadata: metadata,
	}
	if err := s.pool.SaveEmailPoolCredential(ctx, entry); err != nil {
		return PoolEntryView{}, err
	}
	entries, _, err := s.pool.QueryEmailPool(ctx, repository.EmailPoolQuery{Kind: emailpool.KindGmail, ExactEmail: email})
	if err != nil {
		return PoolEntryView{}, err
	}
	if len(entries) == 1 {
		return poolViews(entries)[0], nil
	}
	return poolEntryView(entry), nil
}
