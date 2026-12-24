package register

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Options describes one protocol-only ChatGPT account registration. Client
// must carry the task's cookie jar and proxy transport; this package never
// creates a direct fallback when a proxy is configured.
type Options struct {
	Email     string
	Password  string
	FirstName string
	LastName  string
	BirthDate string
	DeviceID  string
	Client    *http.Client
	OnStep    func(string)
	WaitOTP   func(context.Context) (string, error)
	ResendOTP func(context.Context) error
}

type Result struct {
	Email        string
	Password     string
	AccessToken  string
	RefreshToken string
	IDToken      string
	UserID       string
	TeamID       string
	Plan         string
	ExpiresAt    time.Time
	SessionJSON  map[string]any
	Cookies      []*http.Cookie
}

type Registrar struct{}

func NewRegistrar() *Registrar { return &Registrar{} }

type worker struct {
	opts        Options
	client      *http.Client
	device      string
	iframeSID   string
	topSID      string
	frameLoaded bool
}

func (w *worker) ensureSentinelFrame(ctx context.Context) {
	if w.frameLoaded {
		return
	}
	w.frameLoaded = true
	headers := w.navigateHeaders(registerAuthBase + "/")
	headers["Sec-Fetch-Dest"] = "iframe"
	headers["Sec-Fetch-Site"] = "same-site"
	headers["Accept"] = "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7"
	// Best-effort: older sentinel deployments do not serve the versioned frame.
	// The challenge request still carries the matching referer, and a frame
	// failure is surfaced by the subsequent sentinel/req response if required.
	_, _, _, _, _ = w.request(ctx, http.MethodGet, registerSentinelFrame, nil, headers, true)
}

func (w *worker) step(text string) {
	if w.opts.OnStep != nil && strings.TrimSpace(text) != "" {
		w.opts.OnStep(text)
	}
}

func (r *Registrar) Register(ctx context.Context, opts Options) (Result, error) {
	if opts.Client == nil {
		jar, err := cookiejar.New(nil)
		if err != nil {
			return Result{}, err
		}
		opts.Client = &http.Client{Timeout: 60 * time.Second, Jar: jar}
	}
	if opts.Client.Jar == nil {
		jar, err := cookiejar.New(nil)
		if err != nil {
			return Result{}, err
		}
		opts.Client.Jar = jar
	}
	if strings.TrimSpace(opts.Email) == "" {
		return Result{}, errors.New("registration email is required")
	}
	if opts.Password == "" {
		opts.Password = randomPassword(16)
	}
	if opts.FirstName == "" {
		opts.FirstName = randomStringChoice(registerFirstNames)
	}
	if opts.LastName == "" {
		opts.LastName = randomStringChoice(registerLastNames)
	}
	if opts.BirthDate == "" {
		opts.BirthDate = randomBirthDate()
	}
	if opts.DeviceID == "" {
		opts.DeviceID = newRegisterUUID()
	}
	w := &worker{opts: opts, client: opts.Client, device: opts.DeviceID, iframeSID: newRegisterUUID(), topSID: newRegisterUUID()}
	// Seed the device cookie on both auth hosts before the first navigation.
	for _, host := range []string{"https://auth.openai.com", "https://chatgpt.com"} {
		if u, err := url.Parse(host); err == nil {
			jar := w.client.Jar
			jar.SetCookies(u, []*http.Cookie{{Name: "oai-did", Value: w.device, Path: "/", Domain: strings.TrimPrefix(u.Hostname(), ".")}})
		}
	}
	w.step("开始授权")
	if err := w.authorize(ctx); err != nil {
		return Result{}, err
	}
	w.step("提交注册邮箱和密码")
	registerPayload, err := w.registerUser(ctx)
	if err != nil {
		return Result{}, err
	}
	continueURL := stepURL(registerPayload)
	w.step("发送邮箱验证码")
	if err := w.sendOTP(ctx, continueURL); err != nil {
		return Result{}, err
	}
	if opts.WaitOTP == nil {
		return Result{}, errors.New("registration requires an OTP provider")
	}
	w.step("等待邮箱验证码")
	code, err := opts.WaitOTP(ctx)
	if err != nil {
		return Result{}, err
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return Result{}, errors.New("email verification code is empty")
	}
	w.step("校验邮箱验证码")
	otpPayload, err := w.validateOTP(ctx, code)
	if err != nil {
		return Result{}, err
	}
	nextURL := stepURL(otpPayload)
	// Some accounts go straight from OTP to the OAuth callback; most go to
	// about-you first. Follow the server-provided landing page rather than
	// assuming a profile form is always required.
	if nextURL == "" || strings.Contains(strings.ToLower(nextURL), "about-you") {
		w.step("填写账号资料")
		if err := w.navigateAboutYou(ctx, nextURL); err != nil {
			return Result{}, err
		}
		createPayload, err := w.createAccount(ctx)
		if err != nil {
			return Result{}, err
		}
		if u := stepURL(createPayload); u != "" {
			nextURL = u
		}
	}
	if nextURL == "" {
		nextURL = registerAuthBase + "/sign-in-with-chatgpt/codex/consent"
	}
	w.step("完成登录回调")
	finalURL, err := w.followCallback(ctx, nextURL)
	if err != nil {
		return Result{}, err
	}
	_ = finalURL
	w.step("读取 ChatGPT 会话")
	session, accessToken, err := w.fetchSession(ctx)
	if err != nil {
		return Result{}, err
	}
	user, _ := session["user"].(map[string]any)
	account, _ := session["account"].(map[string]any)
	result := Result{
		Email: opts.Email, Password: opts.Password, AccessToken: accessToken,
		UserID: cleanString(user["id"]), TeamID: cleanString(account["id"]), Plan: cleanString(account["planType"]),
		SessionJSON: session,
	}
	result.ExpiresAt = tokenExpiry(accessToken)
	if sessionToken := cleanString(session["sessionToken"]); sessionToken != "" {
		result.SessionJSON["sessionToken"] = sessionToken
	}
	if chatURL, err := url.Parse("https://chatgpt.com"); err == nil {
		result.Cookies = w.client.Jar.Cookies(chatURL)
	}
	return result, nil
}

func (w *worker) authorize(ctx context.Context) error {
	if err := w.signinAuthorize(ctx); err == nil {
		return nil
	}
	return w.directAuthorize(ctx)
}

func (w *worker) signinAuthorize(ctx context.Context) error {
	headers := w.nextAuthHeaders("https://chatgpt.com/auth/login")
	// Warm the login page's NextAuth provider inventory first, matching the web
	// client order. This is best-effort: csrf/signin still decide the outcome.
	_, _, _, _, _ = w.request(ctx, http.MethodGet, "https://chatgpt.com/api/auth/providers", nil, headers, true)
	status, payload, _, _, err := w.request(ctx, http.MethodGet, "https://chatgpt.com/api/auth/csrf", nil, headers, true)
	if err != nil || status != http.StatusOK {
		return fmt.Errorf("nextauth csrf failed")
	}
	csrf := cleanString(payload["csrfToken"])
	if csrf == "" {
		return errors.New("nextauth csrf response missing csrfToken")
	}
	// Match the anonymous session read that the login page performs before
	// requesting the provider signin URL.
	_, _, _, _, _ = w.request(ctx, http.MethodGet, "https://chatgpt.com/api/auth/session", nil, headers, true)
	loggingID := newRegisterUUID()
	query := url.Values{}
	query.Set("prompt", "login")
	query.Set("ext-oai-did", w.device)
	query.Set("auth_session_logging_id", loggingID)
	query.Set("screen_hint", "login_or_signup")
	query.Set("login_hint", w.opts.Email)
	form := url.Values{}
	form.Set("callbackUrl", "/")
	form.Set("csrfToken", csrf)
	form.Set("json", "true")
	signinHeaders := w.nextAuthHeaders("https://chatgpt.com/auth/login")
	signinHeaders["Content-Type"] = "application/x-www-form-urlencoded"
	status, payload, _, _, err = w.requestRaw(ctx, http.MethodPost, "https://chatgpt.com/api/auth/signin/openai?"+query.Encode(), []byte(form.Encode()), signinHeaders, true)
	if err != nil || status != http.StatusOK {
		return fmt.Errorf("nextauth signin failed")
	}
	authorizeURL := cleanString(payload["url"])
	if authorizeURL == "" {
		return errors.New("nextauth signin response missing url")
	}
	parsed, err := url.Parse(authorizeURL)
	if err != nil || parsed.Hostname() != "auth.openai.com" {
		return errors.New("nextauth signin did not return auth.openai.com url")
	}
	params := parsed.Query()
	required := map[string]string{
		"ext-oai-did": w.device, "auth_session_logging_id": loggingID,
		"screen_hint": "login_or_signup", "login_hint": w.opts.Email,
		"ui_locales": "en-US", "ccaps": "login_methods chatgpt_login_finalizer_v1",
		"auth_return_target_category": "chatgpt_home",
	}
	for key, value := range required {
		if params.Get(key) == "" && value != "" {
			params.Set(key, value)
		}
	}
	parsed.RawQuery = params.Encode()
	status, body, _, _, err := w.request(ctx, http.MethodGet, parsed.String(), nil, w.navigateHeadersFor(parsed.String(), "https://chatgpt.com/"), true)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("platform authorize HTTP %d: %s", status, responseError(body))
	}
	return nil
}

func (w *worker) directAuthorize(ctx context.Context) error {
	_, challenge := generatePKCE()
	values := url.Values{}
	values.Set("issuer", registerAuthBase)
	values.Set("client_id", registerPlatformOAuthClientID)
	values.Set("audience", registerPlatformAudience)
	values.Set("redirect_uri", registerPlatformOAuthRedirect)
	values.Set("device_id", w.device)
	values.Set("screen_hint", "login_or_signup")
	values.Set("max_age", "0")
	values.Set("login_hint", w.opts.Email)
	values.Set("scope", "openid profile email offline_access")
	values.Set("response_type", "code")
	values.Set("response_mode", "query")
	values.Set("state", randomToken(24))
	values.Set("nonce", randomToken(24))
	values.Set("code_challenge", challenge)
	values.Set("code_challenge_method", "S256")
	values.Set("auth0Client", registerPlatformAuth0Client)
	status, body, _, _, err := w.request(ctx, http.MethodGet, registerAuthBase+"/api/accounts/authorize?"+values.Encode(), nil, w.navigateHeaders(registerPlatformBase+"/"), true)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("platform authorize HTTP %d: %s", status, responseError(body))
	}
	return nil
}

func (w *worker) registerUser(ctx context.Context) (map[string]any, error) {
	w.ensureSentinelFrame(ctx)
	headers := w.jsonHeaders(registerAuthBase + "/create-account/password")
	delete(headers, "Origin")
	sentinel, err := buildPasswordSentinelBundle(ctx, w.client, w.device, w.iframeSID)
	if err != nil {
		return nil, err
	}
	headers["openai-sentinel-token"] = sentinel.Header
	if sentinel.SO != "" {
		headers["openai-sentinel-so-token"] = sentinel.SO
	}
	status, payload, _, _, err := w.request(ctx, http.MethodPost, registerAuthBase+"/api/accounts/user/register", map[string]any{
		"username": w.opts.Email, "password": w.opts.Password,
	}, headers, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("user/register HTTP %d: %s", status, responseError(payload))
	}
	return payload, nil
}

func (w *worker) sendOTP(ctx context.Context, continueURL string) error {
	target := cleanString(continueURL)
	if target == "" {
		target = registerAuthBase + "/api/accounts/email-otp/send"
	}
	target = resolveURL(registerAuthBase, target)
	status, payload, _, _, err := w.request(ctx, http.MethodGet, target, nil, w.navigateHeaders(registerAuthBase+"/create-account/password"), true)
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusFound && status != http.StatusCreated {
		return fmt.Errorf("email-otp/send HTTP %d: %s", status, responseError(payload))
	}
	return nil
}

func (w *worker) validateOTP(ctx context.Context, code string) (map[string]any, error) {
	w.ensureSentinelFrame(ctx)
	headers := w.jsonHeaders(registerAuthBase + "/email-verification")
	delete(headers, "Origin")
	sentinel, err := buildAuthSentinel(ctx, w.client, w.device, "email_otp_validate", w.topSID, w.opts.OnStep)
	if err != nil {
		return nil, err
	}
	headers["openai-sentinel-token"] = sentinel.Header
	if sentinel.SO != "" {
		headers["openai-sentinel-so-token"] = sentinel.SO
	}
	status, payload, _, _, err := w.request(ctx, http.MethodPost, registerAuthBase+"/api/accounts/email-otp/validate", map[string]any{"code": code}, headers, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("email-otp/validate HTTP %d: %s", status, responseError(payload))
	}
	return payload, nil
}

func (w *worker) navigateAboutYou(ctx context.Context, continueURL string) error {
	target := cleanString(continueURL)
	if target == "" {
		target = registerAuthBase + "/about-you"
	}
	target = resolveURL(registerAuthBase, target)
	status, payload, _, finalURL, err := w.request(ctx, http.MethodGet, target, nil, w.navigateHeaders(registerAuthBase+"/email-verification"), true)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("about-you HTTP %d: %s", status, responseError(payload))
	}
	if parsed, parseErr := url.Parse(finalURL); parseErr != nil || strings.TrimSuffix(parsed.Path, "/") != "/about-you" {
		return fmt.Errorf("about-you 导航落点异常: %s", finalURL)
	}
	return nil
}

func (w *worker) createAccount(ctx context.Context) (map[string]any, error) {
	w.ensureSentinelFrame(ctx)
	headers := w.jsonHeaders(registerAuthBase + "/about-you")
	delete(headers, "Origin")
	sentinel, err := buildAuthSentinel(ctx, w.client, w.device, "oauth_create_account", w.topSID, w.opts.OnStep)
	if err != nil {
		return nil, err
	}
	headers["openai-sentinel-token"] = sentinel.Header
	if sentinel.SO != "" {
		headers["openai-sentinel-so-token"] = sentinel.SO
	}
	name := strings.TrimSpace(w.opts.FirstName + " " + w.opts.LastName)
	status, payload, _, _, err := w.request(ctx, http.MethodPost, registerAuthBase+"/api/accounts/create_account", map[string]any{
		"name": name, "birthdate": w.opts.BirthDate,
	}, headers, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK && status != http.StatusCreated && status != http.StatusFound {
		return nil, fmt.Errorf("create_account HTTP %d: %s", status, responseError(payload))
	}
	return payload, nil
}

func (w *worker) followCallback(ctx context.Context, startURL string) (string, error) {
	current := resolveURL(registerAuthBase, startURL)
	referer := registerAuthBase + "/about-you"
	selected := map[string]bool{}
	for hop := 0; hop < 16; hop++ {
		status, body, header, _, err := w.request(ctx, http.MethodGet, current, nil, w.navigateHeadersFor(current, referer), false)
		if err != nil {
			return "", err
		}
		if status >= 300 && status < 400 {
			location := strings.TrimSpace(header.Get("Location"))
			if location == "" {
				return "", errors.New("OAuth callback redirect missing Location")
			}
			next := resolveURL(current, location)
			referer, current = current, next
			continue
		}
		if status != http.StatusOK {
			return "", fmt.Errorf("OAuth callback HTTP %d: %s", status, responseError(body))
		}
		parsed, err := url.Parse(current)
		if err != nil {
			return "", err
		}
		host := strings.ToLower(parsed.Hostname())
		path := strings.TrimSuffix(parsed.Path, "/")
		if host == "chatgpt.com" {
			return current, nil
		}
		if host != "auth.openai.com" {
			return "", fmt.Errorf("OAuth callback stopped at %s", current)
		}
		if selected[current] {
			return "", fmt.Errorf("认证页面选择后仍停留在 %s", path)
		}
		selected[current] = true
		html := cleanString(body["body"])
		switch {
		case path == "/choose-an-account":
			next, selectErr := w.selectAccount(ctx, current, html)
			if selectErr != nil {
				return "", selectErr
			}
			referer, current = current, next
		case path == "/add-phone":
			return "", errors.New("注册流程要求手机验证，当前纯协议实现未包含接码步骤")
		case path == "/workspace" || path == "/consent" || strings.HasPrefix(path, "/workspace/") || strings.HasPrefix(path, "/consent/") || strings.HasPrefix(path, "/sign-in-with-chatgpt/"):
			next, selectErr := w.selectWorkspace(ctx, current, html)
			if selectErr != nil {
				return "", selectErr
			}
			referer, current = current, next
		default:
			return "", fmt.Errorf("OAuth callback stopped at %s", current)
		}
	}
	return "", errors.New("OAuth callback exceeded redirect limit")
}

func (w *worker) selectWorkspace(ctx context.Context, referer, html string) (string, error) {
	workspaceID := w.workspaceID(html, referer)
	if workspaceID == "" {
		return "", errors.New("认证流程需要 workspace 选择，但未找到 workspace_id")
	}
	headers := w.jsonHeaders(referer)
	status, payload, header, _, err := w.request(ctx, http.MethodPost, registerAuthBase+"/api/accounts/workspace/select", map[string]any{"workspace_id": workspaceID}, headers, false)
	if err != nil {
		return "", err
	}
	if status >= 300 && status < 400 {
		if location := strings.TrimSpace(header.Get("Location")); location != "" {
			return resolveURL(referer, location), nil
		}
	}
	if next := stepURL(payload); next != "" {
		return resolveURL(referer, next), nil
	}
	if status < 200 || status >= 400 {
		return "", fmt.Errorf("workspace/select HTTP %d: %s", status, responseError(payload))
	}
	// Some organization accounts return an org/project list after workspace
	// selection. Select the first concrete org/project, matching the reference
	// Go client, instead of guessing a URL.
	data, _ := payload["data"].(map[string]any)
	if orgs, ok := data["orgs"].([]any); ok && len(orgs) > 0 {
		if first, ok := orgs[0].(map[string]any); ok {
			orgBody := map[string]any{"org_id": cleanString(first["id"])}
			if projects, ok := first["projects"].([]any); ok && len(projects) > 0 {
				if project, ok := projects[0].(map[string]any); ok {
					if projectID := cleanString(project["id"]); projectID != "" {
						orgBody["project_id"] = projectID
					}
				}
			}
			if cleanString(orgBody["org_id"]) != "" {
				orgReferer := resolveURL(referer, cleanString(payload["continue_url"]))
				if orgReferer == "" || orgReferer == referer {
					orgReferer = referer
				}
				status, orgPayload, orgHeader, _, err := w.request(ctx, http.MethodPost, registerAuthBase+"/api/accounts/organization/select", orgBody, w.jsonHeaders(orgReferer), false)
				if err != nil {
					return "", err
				}
				if status >= 300 && status < 400 {
					if location := strings.TrimSpace(orgHeader.Get("Location")); location != "" {
						return resolveURL(orgReferer, location), nil
					}
				}
				if next := stepURL(orgPayload); next != "" {
					return resolveURL(orgReferer, next), nil
				}
				if status < 200 || status >= 400 {
					return "", fmt.Errorf("organization/select HTTP %d: %s", status, responseError(orgPayload))
				}
			}
		}
	}
	return "", errors.New("workspace/select 未返回 continue_url")
}

func (w *worker) selectAccount(ctx context.Context, referer, html string) (string, error) {
	matches := regexp.MustCompile(`\bus_[A-Za-z0-9]{16,}\b`).FindAllString(html, -1)
	unique := map[string]bool{}
	for _, id := range matches {
		unique[id] = true
	}
	if len(unique) != 1 {
		return "", errors.New("账号选择页缺少唯一 session_id，无法自动选择")
	}
	var sessionID string
	for id := range unique {
		sessionID = id
	}
	headers := w.jsonHeaders(referer)
	status, payload, header, _, err := w.request(ctx, http.MethodPost, registerAuthBase+"/api/accounts/session/select", map[string]any{"session_id": sessionID}, headers, false)
	if err != nil {
		return "", err
	}
	if status >= 300 && status < 400 {
		if location := strings.TrimSpace(header.Get("Location")); location != "" {
			return resolveURL(referer, location), nil
		}
	}
	if next := stepURL(payload); next != "" {
		return resolveURL(referer, next), nil
	}
	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
		form := url.Values{}
		form.Set("intent", "select")
		form.Set("session_id", sessionID)
		formHeaders := w.jsonHeaders(referer)
		formHeaders["Content-Type"] = "application/x-www-form-urlencoded"
		formHeaders["Accept"] = "application/json, text/html;q=0.9"
		status, payload, header, _, err = w.requestRaw(ctx, http.MethodPost, registerAuthBase+"/choose-an-account", []byte(form.Encode()), formHeaders, false)
		if err != nil {
			return "", err
		}
		if status >= 300 && status < 400 {
			if location := strings.TrimSpace(header.Get("Location")); location != "" {
				return resolveURL(referer, location), nil
			}
		}
		if next := stepURL(payload); next != "" {
			return resolveURL(referer, next), nil
		}
	}
	if status < 200 || status >= 400 {
		return "", fmt.Errorf("session/select HTTP %d: %s", status, responseError(payload))
	}
	return "", errors.New("session/select 未返回 continue_url")
}

func (w *worker) workspaceID(html, referer string) string {
	if w.client != nil && w.client.Jar != nil {
		authURL, _ := url.Parse(registerAuthBase)
		for _, cookie := range w.client.Jar.Cookies(authURL) {
			if cookie.Name != "oai-client-auth-session" {
				continue
			}
			segments := strings.Split(cookie.Value, ".")
			if len(segments) > 2 {
				segments = segments[:2]
			}
			for _, segment := range segments {
				segment = strings.TrimSpace(segment)
				if pad := len(segment) % 4; pad != 0 {
					segment += strings.Repeat("=", 4-pad)
				}
				raw, err := base64.URLEncoding.DecodeString(segment)
				if err != nil {
					continue
				}
				var payload map[string]any
				if json.Unmarshal(raw, &payload) != nil {
					continue
				}
				if id := cleanString(payload["workspace_id"]); id != "" {
					return id
				}
				if workspaces, ok := payload["workspaces"].([]any); ok && len(workspaces) > 0 {
					if first, ok := workspaces[0].(map[string]any); ok {
						if id := cleanString(first["id"]); id != "" {
							return id
						}
					}
				}
			}
		}
	}
	if u, err := url.Parse(referer); err == nil && strings.HasPrefix(u.Path, "/workspace") {
		query := u.Query()
		if id := strings.TrimSpace(query.Get("workspace_id")); id != "" {
			return id
		}
		if id := strings.TrimSpace(query.Get("id")); id != "" {
			return id
		}
	}
	clean := strings.ReplaceAll(html, `\"`, `"`)
	for _, pattern := range []string{`"(?:workspace_id|workspaceId)"\s*:\s*"([^"\s]+)"`, `"workspaces"\s*:\s*\[\s*\{\s*"id"\s*:\s*"([^"\s]+)"`} {
		if match := regexp.MustCompile(pattern).FindStringSubmatch(clean); len(match) > 1 {
			return match[1]
		}
	}
	if match := regexp.MustCompile(`(?s)workspaces".{0,1600}?"id","([0-9a-fA-F-]{36})"`).FindStringSubmatch(clean); len(match) > 1 {
		return match[1]
	}
	return ""
}

func (w *worker) fetchSession(ctx context.Context) (map[string]any, string, error) {
	headers := w.navigateHeaders("https://chatgpt.com/")
	headers["Accept"] = "application/json"
	headers["Sec-Fetch-Mode"] = "cors"
	headers["Sec-Fetch-Dest"] = "empty"
	headers["Sec-Fetch-Site"] = "same-origin"
	status, payload, _, _, err := w.request(ctx, http.MethodGet, "https://chatgpt.com/api/auth/session", nil, headers, true)
	if err != nil {
		return nil, "", err
	}
	if status != http.StatusOK {
		return nil, "", fmt.Errorf("chatgpt session HTTP %d: %s", status, responseError(payload))
	}
	access := cleanString(payload["accessToken"])
	if access == "" {
		access = cleanString(payload["access_token"])
	}
	if access == "" {
		return nil, "", errors.New("chatgpt session response has no accessToken")
	}
	return payload, access, nil
}

func (w *worker) request(ctx context.Context, method, target string, payload any, headers map[string]string, followRedirects bool) (int, map[string]any, http.Header, string, error) {
	var bodyData []byte
	if payload != nil {
		var err error
		bodyData, err = json.Marshal(payload)
		if err != nil {
			return 0, nil, nil, "", err
		}
	}
	client := w.client
	if !followRedirects {
		copyClient := *w.client
		copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &copyClient
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(bodyData)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, body)
		if err != nil {
			return 0, nil, nil, "", err
		}
		for key, value := range headers {
			if strings.TrimSpace(value) != "" {
				req.Header.Set(key, value)
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			if attempt < 2 && ctx.Err() == nil {
				select {
				case <-ctx.Done():
					return 0, nil, nil, "", ctx.Err()
				case <-time.After(time.Second):
				}
				continue
			}
			return 0, nil, nil, "", err
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		result := map[string]any{}
		if len(raw) > 0 {
			if json.Unmarshal(raw, &result) != nil {
				result["body"] = string(raw)
			}
		}
		finalURL := target
		if resp.Request != nil && resp.Request.URL != nil {
			finalURL = resp.Request.URL.String()
		}
		return resp.StatusCode, result, resp.Header.Clone(), finalURL, nil
	}
	return 0, nil, nil, "", lastErr
}

func (w *worker) nextAuthHeaders(referer string) map[string]string {
	headers := map[string]string{
		"Accept": "application/json", "Accept-Language": "en-US,en;q=0.9", "Content-Type": "application/json",
		"User-Agent": registerUserAgent, "sec-ch-ua": registerSecCHUA, "sec-ch-ua-mobile": "?0",
		"sec-ch-ua-platform": `"Windows"`, "sec-fetch-site": "same-origin", "sec-fetch-mode": "cors",
		"sec-fetch-dest": "empty", "priority": "u=1, i",
	}
	for key, value := range registerTraceHeaders() {
		headers[key] = value
	}
	if referer != "" {
		headers["Referer"] = referer
	}
	return headers
}

func registerTraceHeaders() map[string]string {
	var trace [16]byte
	var parent [8]byte
	_, _ = rand.Read(trace[:])
	_, _ = rand.Read(parent[:])
	parentID := binary.BigEndian.Uint64(parent[:])
	traceID := binary.BigEndian.Uint64(trace[8:])
	return map[string]string{
		"traceparent":                 "00-" + hex.EncodeToString(trace[:]) + "-" + fmt.Sprintf("%016x", parentID) + "-01",
		"tracestate":                  "dd=s:1;o=rum",
		"x-datadog-origin":            "rum",
		"x-datadog-parent-id":         strconv.FormatUint(parentID, 10),
		"x-datadog-sampling-priority": "1",
		"x-datadog-trace-id":          strconv.FormatUint(traceID, 10),
	}
}

func (w *worker) requestRaw(ctx context.Context, method, target string, bodyData []byte, headers map[string]string, followRedirects bool) (int, map[string]any, http.Header, string, error) {
	client := w.client
	if !followRedirects {
		copyClient := *w.client
		copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &copyClient
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(bodyData))
		if err != nil {
			return 0, nil, nil, "", err
		}
		for key, value := range headers {
			if strings.TrimSpace(value) != "" {
				req.Header.Set(key, value)
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			if attempt < 2 {
				select {
				case <-ctx.Done():
					return 0, nil, nil, "", ctx.Err()
				case <-time.After(time.Second):
				}
				continue
			}
			return 0, nil, nil, "", err
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		result := map[string]any{}
		if len(raw) > 0 && json.Unmarshal(raw, &result) != nil {
			result["body"] = string(raw)
		}
		finalURL := target
		if resp.Request != nil && resp.Request.URL != nil {
			finalURL = resp.Request.URL.String()
		}
		return resp.StatusCode, result, resp.Header.Clone(), finalURL, nil
	}
	return 0, nil, nil, "", lastErr
}

func (w *worker) navigateHeadersFor(target, referer string) map[string]string {
	headers := w.navigateHeaders(referer)
	headers["Sec-Fetch-Site"] = secFetchSite(target, referer)
	return headers
}

func secFetchSite(target, referer string) string {
	if strings.TrimSpace(referer) == "" {
		return "none"
	}
	t, err1 := url.Parse(target)
	r, err2 := url.Parse(referer)
	if err1 != nil || err2 != nil {
		return "same-origin"
	}
	th, rh := strings.ToLower(t.Hostname()), strings.ToLower(r.Hostname())
	if th == rh {
		return "same-origin"
	}
	if strings.HasSuffix(th, ".openai.com") && strings.HasSuffix(rh, ".openai.com") {
		return "same-site"
	}
	if strings.HasSuffix(th, ".chatgpt.com") && strings.HasSuffix(rh, ".chatgpt.com") {
		return "same-site"
	}
	return "cross-site"
}

func (w *worker) navigateHeaders(referer string) map[string]string {
	headers := map[string]string{
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7",
		"Accept-Language": "en-US,en;q=0.9", "Upgrade-Insecure-Requests": "1",
		"User-Agent": registerUserAgent, "sec-ch-ua": registerSecCHUA,
		"sec-ch-ua-arch": `"x86_64"`, "sec-ch-ua-bitness": `"64"`,
		"sec-ch-ua-full-version-list": registerSecCHUAFullVersionList, "sec-ch-ua-mobile": "?0",
		"sec-ch-ua-model": `""`, "sec-ch-ua-platform": `"Windows"`, "sec-ch-ua-platform-version": `"10.0.0"`,
		"sec-fetch-dest": "document", "sec-fetch-mode": "navigate", "sec-fetch-site": "same-origin", "sec-fetch-user": "?1",
		"priority": "u=0, i",
	}
	if referer != "" {
		headers["Referer"] = referer
	}
	return headers
}

func (w *worker) jsonHeaders(referer string) map[string]string {
	headers := map[string]string{
		"Accept": "application/json", "Accept-Language": "en-US,en;q=0.9", "Content-Type": "application/json",
		"Origin": registerAuthBase, "priority": "u=1, i", "User-Agent": registerUserAgent, "oai-device-id": w.device,
		"sec-ch-ua": registerSecCHUA, "sec-ch-ua-arch": `"x86_64"`, "sec-ch-ua-bitness": `"64"`,
		"sec-ch-ua-full-version-list": registerSecCHUAFullVersionList, "sec-ch-ua-mobile": "?0",
		"sec-ch-ua-model": `""`, "sec-ch-ua-platform": `"Windows"`, "sec-ch-ua-platform-version": `"10.0.0"`,
		"sec-fetch-dest": "empty", "sec-fetch-mode": "cors", "sec-fetch-site": "same-origin",
	}
	for key, value := range registerTraceHeaders() {
		headers[key] = value
	}
	if referer != "" {
		headers["Referer"] = referer
	}
	return headers
}

func stepURL(payload map[string]any) string {
	for _, key := range []string{"continue_url", "external_url", "url"} {
		if value := cleanString(payload[key]); value != "" {
			return value
		}
	}
	page, _ := payload["page"].(map[string]any)
	if page == nil {
		return ""
	}
	for _, key := range []string{"continue_url", "external_url", "url"} {
		if value := cleanString(page[key]); value != "" {
			return value
		}
	}
	if cleanString(page["type"]) == "external_url" {
		if body, ok := page["payload"].(map[string]any); ok {
			for _, key := range []string{"continue_url", "external_url", "url"} {
				if value := cleanString(body[key]); value != "" {
					return value
				}
			}
		}
	}
	return ""
}

func resolveURL(base, ref string) string {
	baseURL, err := url.Parse(base)
	if err != nil {
		return ref
	}
	refURL, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return baseURL.ResolveReference(refURL).String()
}

func oauthCode(target string) string {
	u, err := url.Parse(strings.TrimSpace(target))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(u.Query().Get("code"))
}

func cleanString(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func responseError(payload map[string]any) string {
	if errObj, ok := payload["error"].(map[string]any); ok {
		code := cleanString(errObj["code"])
		message := cleanString(errObj["message"])
		if code != "" || message != "" {
			return strings.TrimSpace(code + " " + message)
		}
	}
	if body := cleanString(payload["body"]); body != "" {
		return summarizeBody(body)
	}
	return ""
}

func summarizeBody(body string) string {
	body = strings.TrimSpace(body)
	if len(body) > 300 {
		body = body[:300]
	}
	return body
}

func tokenExpiry(token string) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var claims map[string]any
	if json.Unmarshal(raw, &claims) != nil {
		return time.Time{}
	}
	if exp, ok := claims["exp"].(float64); ok && exp > 0 {
		return time.Unix(int64(exp), 0).UTC()
	}
	return time.Time{}
}

func generatePKCE() (string, string) {
	buf := make([]byte, 64)
	_, _ = rand.Read(buf)
	verifier := base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func randomToken(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return base64.RawURLEncoding.EncodeToString(buf)
}

func randomStringChoice(values []string) string {
	if len(values) == 0 {
		return ""
	}
	n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(values))))
	return values[n.Int64()]
}

func randomPassword(n int) string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789!@#$%^&*"
	buf := make([]byte, n)
	for i := range buf {
		v, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		buf[i] = alphabet[v.Int64()]
	}
	return string(buf)
}

func randomBirthDate() string {
	year := 1980 + int(mustRand(40))
	month := 1 + int(mustRand(12))
	day := 1 + int(mustRand(27))
	return fmt.Sprintf("%04d-%02d-%02d", year, month, day)
}

func mustRand(max int64) int64 {
	if max <= 0 {
		return 0
	}
	n, _ := rand.Int(rand.Reader, big.NewInt(max))
	return n.Int64()
}

var (
	registerFirstNames = []string{"James", "Robert", "John", "Michael", "David", "Mary", "Emma", "Olivia", "William", "Sophia"}
	registerLastNames  = []string{"Smith", "Johnson", "Williams", "Brown", "Jones", "Garcia", "Miller", "Davis", "Wilson", "Taylor"}
)
