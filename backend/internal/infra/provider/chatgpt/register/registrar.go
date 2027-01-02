package register

import (
	"bytes"
	"cmp"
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
	Email         string
	Password      string
	FirstName     string
	LastName      string
	BirthDate     string
	DeviceID      string
	Client        *http.Client
	OnStep        func(string)
	WaitOTP       func(context.Context, int) (string, error)
	ResendOTP     func(context.Context) error
	LoginExisting bool
	// LoginOnly forbids creating a new upstream account. Used when refreshing
	// an existing account's credentials from the accounts page.
	LoginOnly bool
	// OnEmailCommitted runs before the address is submitted for registration, or
	// once upstream reports it as registered. Earlier failures leave it reusable.
	OnEmailCommitted func()
	// ExitCountry is the proxy exit country (ISO code). It keeps locale and
	// timezone aligned with the IP geolocation during registration.
	ExitCountry string
	// HumanPacing adds small randomized pauses between browser-like steps and
	// bootstrap requests. Tests leave it off; the registration service enables it.
	HumanPacing bool
}

type Result struct {
	Email            string
	Password         string
	AccessToken      string
	RefreshToken     string
	IDToken          string
	UserID           string
	TeamID           string
	Plan             string
	ExpiresAt        time.Time
	SessionJSON      map[string]any
	Cookies          []*http.Cookie
	LoggedInExisting bool
	// PlatformOAuth is present when the freshly registered account was also
	// authorized through the Platform OAuth PKCE client. Callers should prefer
	// these credentials over the temporary web session cookies.
	PlatformOAuth      *PlatformOAuth
	PlatformOAuthError string
	// BrowserProfile is the JSON browserprofile.Profile matching the
	// registration identity, persisted so later account requests stay coherent.
	BrowserProfile string
	// ClientVersion/ClientBuild are the web build identifiers observed during
	// registration so later requests send the same client headers.
	ClientVersion string
	ClientBuild   string
	// SessionID is the browser oai-session-id used during registration.
	SessionID string
}

// PlatformOAuth is the token set returned by auth.openai.com/oauth/token for
// the Platform OAuth PKCE client.
type PlatformOAuth struct {
	AccessToken  string
	RefreshToken string
	IDToken      string
	ExpiresAt    time.Time
}

const (
	registerOAIBuildID        = "prod-d4e40d432de549a66bf9feb61d43c262b258386f"
	registerOAIClientBuildNum = "10762726"
)

type Registrar struct{}

func NewRegistrar() *Registrar { return &Registrar{} }

type worker struct {
	opts              Options
	client            *http.Client
	device            string
	iframeSID         string
	topSID            string
	docNavID          string
	oaiSessionID      string
	clientBuildNumber string
	clientVersion     string
	hw                hardwareIdentity
	traceIDHex        string
	traceIDUint       uint64
	frameLoadedIframe bool
	frameLoadedTop    bool
}

func (w *worker) humanPause(ctx context.Context, min, max time.Duration) {
	if !w.opts.HumanPacing || max <= 0 {
		return
	}
	if max <= min {
		max = min + time.Millisecond
	}
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	delay := min + time.Duration(binary.BigEndian.Uint64(buf[:])%uint64(max-min))
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (w *worker) rotateDocumentNavigationID() {
	w.docNavID = newRegisterUUID()
}

func (w *worker) ensureSentinelFrame(ctx context.Context, iframe bool) error {
	if iframe && w.frameLoadedIframe {
		return nil
	}
	if !iframe && w.frameLoadedTop {
		return nil
	}
	if iframe {
		w.frameLoadedIframe = true
	} else {
		w.frameLoadedTop = true
	}
	headers := w.navigateHeadersFor(registerSentinelFrame, registerAuthBase+"/", iframe)
	headers["Sec-Fetch-Dest"] = "iframe"
	headers["Sec-Fetch-Site"] = "same-site"
	headers["Sec-Fetch-Mode"] = "navigate"
	headers["Accept"] = "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7"
	headers["Priority"] = "u=0, i"
	status, payload, _, _, err := w.requestRetry(ctx, http.MethodGet, registerSentinelFrame, nil, headers, true)
	if err != nil {
		return fmt.Errorf("sentinel frame: %w", err)
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("sentinel frame HTTP %d: %s", status, responseError(payload))
	}
	return nil
}

func (w *worker) requestRetry(ctx context.Context, method, target string, payload any, headers map[string]string, followRedirects bool) (int, map[string]any, http.Header, string, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		status, body, header, finalURL, err := w.request(ctx, method, target, payload, headers, followRedirects)
		if err != nil {
			lastErr = err
		} else if !(status == http.StatusForbidden || status == http.StatusRequestTimeout || status == http.StatusTooEarly || status == http.StatusTooManyRequests || status >= 500) {
			return status, body, header, finalURL, nil
		} else {
			lastErr = fmt.Errorf("HTTP %d", status)
			if attempt == 2 {
				return status, body, header, finalURL, nil
			}
		}
		if attempt < 2 {
			select {
			case <-ctx.Done():
				return 0, nil, nil, "", ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * time.Second):
			}
		}
	}
	if lastErr == nil {
		lastErr = errors.New("request failed")
	}
	return 0, nil, nil, "", lastErr
}

func (w *worker) step(text string) {
	if w.opts.OnStep != nil && strings.TrimSpace(text) != "" {
		w.opts.OnStep(text)
	}
}

func (w *worker) emailCommitted() {
	if w.opts.OnEmailCommitted != nil {
		w.opts.OnEmailCommitted()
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
	if opts.Client.CheckRedirect == nil {
		opts.Client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			_, err := normalizeAuthURL(req.URL.String())
			return err
		}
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
	var trace [16]byte
	_, _ = rand.Read(trace[:])
	w := &worker{
		opts: opts, client: opts.Client, device: opts.DeviceID,
		iframeSID: newRegisterUUID(), topSID: newRegisterUUID(), docNavID: newRegisterUUID(), oaiSessionID: newRegisterUUID(),
		clientBuildNumber: registerOAIClientBuildNum, clientVersion: registerOAIBuildID,
		hw:         hardwareIdentityForSeedCountry(newRegisterUUID(), opts.ExitCountry),
		traceIDHex: hex.EncodeToString(trace[:]), traceIDUint: binary.BigEndian.Uint64(trace[8:]),
	}
	// Seed the device cookie on both auth hosts before the first navigation.
	for _, host := range []string{"https://auth.openai.com", "https://chatgpt.com"} {
		if u, err := url.Parse(host); err == nil {
			jar := w.client.Jar
			jar.SetCookies(u, []*http.Cookie{{Name: "oai-did", Value: w.device, Path: "/", Domain: strings.TrimPrefix(u.Hostname(), ".")}})
		}
	}
	w.step("检查登录页")
	if err := w.preflight(ctx); err != nil {
		return Result{}, err
	}
	w.anonymousBootstrap(ctx)
	w.humanPause(ctx, 140*time.Millisecond, 420*time.Millisecond)
	w.step("开始授权")
	authorizeFinalURL, err := w.authorize(ctx)
	if err != nil {
		return Result{}, err
	}
	kind := landingKindFromURL(authorizeFinalURL)
	if opts.LoginOnly && kind == "new" && authLandingPath(authorizeFinalURL) == "/email-verification" {
		// Passwordless accounts sign in straight from /email-verification.
		kind = "existing_otp"
	}
	if opts.LoginOnly && (kind == "new" || kind == "unknown") {
		// Existing accounts may initially land on the shared create-account
		// password page. Ask authorize/continue for the login screen instead of
		// attempting user/register (which would return invalid_auth_step).
		kind = "login"
	}
	existingLogin := false
	var otpPayload map[string]any
	nextURL := ""
	pageType := ""
	callbackReferer := registerAuthBase + "/email-verification"

	if kind == "new" || kind == "unknown" {
		finalURL, navErr := w.navigateCreateAccountPassword(ctx, authorizeFinalURL)
		if navErr != nil {
			landedKind := landingKindFromURL(finalURL)
			if isExistingLoginKind(landedKind) {
				w.emailCommitted()
			}
			if opts.LoginExisting && isExistingLoginKind(landedKind) {
				kind = landedKind
			} else if isExistingLoginKind(landedKind) {
				return Result{}, fmt.Errorf("该邮箱已注册，未开启“已注册邮箱登录”开关，停止注册")
			} else {
				return Result{}, navErr
			}
		} else {
			if opts.LoginOnly {
				return Result{}, errors.New("该邮箱在上游未注册或需要创建新账号，无法重新登录")
			}
			w.humanPause(ctx, 180*time.Millisecond, 520*time.Millisecond)
			w.step("提交注册邮箱和密码")
			w.emailCommitted()
			registerPayload, registerErr := w.registerUser(ctx)
			if registerErr != nil {
				var existingErr *alreadyRegisteredError
				if errors.As(registerErr, &existingErr) {
					if !opts.LoginExisting {
						return Result{}, fmt.Errorf("该邮箱已注册，未开启“已注册邮箱登录”开关，停止注册")
					}
					// user/register redirects an already-registered email to
					// chatgpt.com/auth/login_with; continue through the existing
					// login flow instead of treating it as a password failure.
					kind = "login"
				} else {
					return Result{}, registerErr
				}
			} else {
				continueURL, stepErr := stepURL(registerPayload)
				if stepErr != nil {
					return Result{}, stepErr
				}
				w.humanPause(ctx, 120*time.Millisecond, 360*time.Millisecond)
				w.step("发送邮箱验证码")
				if sendErr := w.sendOTP(ctx, continueURL); sendErr != nil {
					return Result{}, sendErr
				}
				otpPayload, err = w.collectAndValidateOTP(ctx, false)
				if err != nil {
					return Result{}, err
				}
			}
		}
	}

	if otpPayload == nil {
		if !isExistingLoginKind(kind) {
			return Result{}, fmt.Errorf("无法识别的认证落点: %s", authorizeFinalURL)
		}
		w.emailCommitted()
		if !opts.LoginExisting {
			return Result{}, fmt.Errorf("该邮箱已注册，未开启“已注册邮箱登录”开关，停止注册")
		}
		existingLogin = true
		w.step("检测已有账号登录状态")
		loginNextURL, loginPageType, needOTP, otpSent, loginErr := w.prepareExistingLogin(ctx, kind, authorizeFinalURL)
		if loginErr != nil {
			return Result{}, loginErr
		}
		nextURL, pageType = loginNextURL, loginPageType
		if needOTP {
			if !otpSent {
				w.step("发送邮箱验证码")
				if sendErr := w.resendOTPExisting(ctx); sendErr != nil {
					return Result{}, sendErr
				}
			}
			otpPayload, err = w.collectAndValidateOTP(ctx, true)
			if err != nil {
				return Result{}, err
			}
		}
	}

	if existingLogin {
		if otpPayload != nil {
			nextURL, err = stepURL(otpPayload)
			if err != nil {
				return Result{}, err
			}
			pageType = pageTypeFromPayload(otpPayload)
		}
		nextKind := landingKindFromURL(nextURL)
		if pageType == "mfa_challenge" || pageType == "add_phone" || nextKind == "mfa_challenge" || nextKind == "add_phone" {
			return Result{}, fmt.Errorf("该邮箱对应账号需要额外验证（%s），当前纯协议登录暂不支持", cmp.Or(pageType, nextKind))
		}
		needsAboutYou := pageType == "about_you" || pageType == "about-you" || nextKind == "about_you" || strings.Contains(strings.ToLower(nextURL), "about-you")
		if !needsAboutYou && nextURL == "" {
			if pageType == "external_url" {
				return Result{}, errors.New("已有账号登录响应缺少可跟随 URL")
			}
			recovered, recoverErr := w.reauthorizeRegistrationSession(ctx)
			if recoverErr != nil {
				return Result{}, recoverErr
			}
			nextURL = recovered
		}
		if needsAboutYou {
			if opts.LoginOnly {
				return Result{}, errors.New("该邮箱在上游未注册，无法重新登录（不会创建新账号）")
			}
			w.humanPause(ctx, 160*time.Millisecond, 460*time.Millisecond)
			callbackReferer = registerAuthBase + "/about-you"
			w.step("填写账号资料")
			if err := w.navigateAboutYou(ctx, nextURL); err != nil {
				return Result{}, err
			}
			createPayload, createErr := w.createAccount(ctx)
			if createErr != nil {
				var disallowed *registrationDisallowedError
				if !errors.As(createErr, &disallowed) {
					return Result{}, createErr
				}
				recovered, recoverErr := w.reauthorizeRegistrationSession(ctx)
				if recoverErr != nil {
					return Result{}, recoverErr
				}
				nextURL = recovered
			} else if u, stepErr := stepURL(createPayload); stepErr != nil {
				return Result{}, stepErr
			} else if u != "" {
				nextURL = u
			}
		}
		if nextURL == "" {
			nextURL = registerAuthBase + "/sign-in-with-chatgpt/codex/consent"
		}
	} else {
		nextURL, err = stepURL(otpPayload)
		if err != nil {
			return Result{}, err
		}
		callbackReferer = registerAuthBase + "/email-verification"
		// Some accounts go straight from OTP to the OAuth callback; most go to
		// about-you first. Follow the server-provided landing page rather than
		// assuming a profile form is always required.
		if nextURL == "" || strings.Contains(strings.ToLower(nextURL), "about-you") {
			if opts.LoginOnly {
				return Result{}, errors.New("该邮箱在上游未注册，无法重新登录（不会创建新账号）")
			}
			w.humanPause(ctx, 160*time.Millisecond, 460*time.Millisecond)
			callbackReferer = registerAuthBase + "/about-you"
			w.step("填写账号资料")
			if err := w.navigateAboutYou(ctx, nextURL); err != nil {
				return Result{}, err
			}
			createPayload, createErr := w.createAccount(ctx)
			if createErr != nil {
				var disallowed *registrationDisallowedError
				if !errors.As(createErr, &disallowed) {
					return Result{}, createErr
				}
				recovered, recoverErr := w.reauthorizeRegistrationSession(ctx)
				if recoverErr != nil {
					return Result{}, recoverErr
				}
				nextURL = recovered
			} else if u, stepErr := stepURL(createPayload); stepErr != nil {
				return Result{}, stepErr
			} else if u != "" {
				nextURL = u
			}
		}
		if nextURL == "" {
			if workspaceID := w.workspaceID("", registerAuthBase+"/about-you"); workspaceID != "" {
				if selected, selectErr := w.selectWorkspace(ctx, registerAuthBase+"/about-you", ""); selectErr == nil && selected != "" {
					nextURL = selected
				}
			}
		}
		if nextURL == "" {
			nextURL = registerAuthBase + "/sign-in-with-chatgpt/codex/consent"
		}
	}
	w.step("完成登录回调")
	finalURL, err := w.followCallback(ctx, nextURL, callbackReferer)
	if err != nil {
		return Result{}, err
	}
	_ = finalURL
	w.step("读取 ChatGPT 会话")
	var session map[string]any
	var accessToken string
	for attempt := 0; attempt < 3; attempt++ {
		session, accessToken, err = w.fetchSession(ctx)
		if err == nil {
			break
		}
		if attempt == 2 || ctx.Err() != nil || strings.Contains(err.Error(), "email mismatch") {
			return Result{}, err
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(time.Duration(1<<attempt) * time.Second):
		}
	}
	if err != nil {
		return Result{}, err
	}
	w.authenticatedBootstrap(ctx, accessToken)
	w.humanPause(ctx, 220*time.Millisecond, 620*time.Millisecond)
	w.step("Platform OAuth 授权")
	var platformOAuth *PlatformOAuth
	var platformOAuthErr string
	if oauth, oauthErr := w.authorizePlatformOAuth(ctx); oauthErr != nil {
		platformOAuthErr = oauthErr.Error()
		w.step("Platform OAuth 授权失败，回退网页 Session")
	} else {
		platformOAuth = oauth
		w.step("Platform OAuth 授权完成")
	}
	user, _ := session["user"].(map[string]any)
	account, _ := session["account"].(map[string]any)
	result := Result{
		Email: opts.Email, Password: opts.Password, AccessToken: accessToken,
		UserID: cleanString(user["id"]), TeamID: cleanString(account["id"]), Plan: cleanString(account["planType"]),
		SessionJSON: session, LoggedInExisting: existingLogin,
		PlatformOAuth: platformOAuth, PlatformOAuthError: platformOAuthErr,
	}
	result.ExpiresAt = tokenExpiry(accessToken)
	result.ClientVersion, result.ClientBuild, result.SessionID = w.clientVersion, w.clientBuildNumber, w.oaiSessionID
	if profile, marshalErr := json.Marshal(w.hw.browserProfile()); marshalErr == nil {
		result.BrowserProfile = string(profile)
	}
	if sessionToken := cleanString(session["sessionToken"]); sessionToken != "" {
		result.SessionJSON["sessionToken"] = sessionToken
	}
	if chatURL, err := url.Parse("https://chatgpt.com"); err == nil {
		result.Cookies = w.client.Jar.Cookies(chatURL)
	}
	return result, nil
}

func (w *worker) authorize(ctx context.Context) (string, error) {
	if finalURL, err := w.signinAuthorize(ctx); err == nil {
		return finalURL, nil
	}
	return w.directAuthorize(ctx)
}

func (w *worker) preflight(ctx context.Context) error {
	target := "https://chatgpt.com/auth/login"
	headers := w.navigateHeadersFor(target, "", true)
	status, payload, _, _, err := w.requestRetry(ctx, http.MethodGet, target, nil, headers, true)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("preflight HTTP %d: %s", status, responseError(payload))
	}
	if html := cleanString(payload["body"]); html != "" {
		if match := regexp.MustCompile(`data-build=["']([^"']+)`).FindStringSubmatch(html); len(match) > 1 && match[1] != "" {
			w.clientVersion = match[1]
		}
		if match := regexp.MustCompile(`data-seq=["']([^"']+)`).FindStringSubmatch(html); len(match) > 1 && match[1] != "" {
			w.clientBuildNumber = match[1]
		}
	}
	return nil
}

func (w *worker) requestSigninURL(ctx context.Context) (string, error) {
	headers := w.nextAuthHeaders("https://chatgpt.com/auth/login")
	// Warm the login page's NextAuth provider inventory first, matching the web
	// client order. This is best-effort: csrf/signin still decide the outcome.
	_, _, _, _, _ = w.request(ctx, http.MethodGet, "https://chatgpt.com/api/auth/providers", nil, headers, true)
	status, payload, _, _, err := w.request(ctx, http.MethodGet, "https://chatgpt.com/api/auth/csrf", nil, headers, true)
	if err != nil || status != http.StatusOK {
		return "", fmt.Errorf("nextauth csrf failed")
	}
	csrf := cleanString(payload["csrfToken"])
	if csrf == "" {
		return "", errors.New("nextauth csrf response missing csrfToken")
	}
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
		return "", fmt.Errorf("nextauth signin failed")
	}
	authorizeURL := cleanString(payload["url"])
	if authorizeURL == "" {
		return "", errors.New("nextauth signin response missing url")
	}
	parsed, err := url.Parse(authorizeURL)
	if err != nil || parsed.Hostname() != "auth.openai.com" || parsed.Scheme != "https" {
		return "", errors.New("nextauth signin did not return auth.openai.com url")
	}
	params := parsed.Query()
	required := map[string]string{
		"ext-oai-did": w.device, "auth_session_logging_id": loggingID,
		"screen_hint": "login_or_signup", "login_hint": w.opts.Email,
		"ui_locales": w.hw.LocaleTag, "ccaps": "login_methods chatgpt_login_finalizer_v1",
		"auth_return_target_category": "chatgpt_home",
	}
	for key, value := range required {
		if params.Get(key) == "" && value != "" {
			params.Set(key, value)
		}
	}
	parsed.RawQuery = params.Encode()
	return normalizeAuthURL(parsed.String())
}

func (w *worker) signinAuthorize(ctx context.Context) (string, error) {
	authorizeURL, err := w.requestSigninURL(ctx)
	if err != nil {
		return "", err
	}
	headers := w.navigateHeadersFor(authorizeURL, "https://chatgpt.com/", false)
	status, body, _, finalURL, err := w.requestRetry(ctx, http.MethodGet, authorizeURL, nil, headers, true)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("platform authorize HTTP %d: %s", status, responseError(body))
	}
	w.rotateDocumentNavigationID()
	return finalURL, nil
}

func (w *worker) reauthorizeRegistrationSession(ctx context.Context) (string, error) {
	authorizeURL, err := w.requestSigninURL(ctx)
	if err != nil {
		return "", err
	}
	parsed, err := url.Parse(authorizeURL)
	if err != nil {
		return "", err
	}
	params := parsed.Query()
	params.Del("prompt")
	parsed.RawQuery = params.Encode()
	return normalizeAuthURL(parsed.String())
}

func (w *worker) directAuthorize(ctx context.Context) (string, error) {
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
	target := registerAuthBase + "/api/accounts/authorize?" + values.Encode()
	status, body, _, finalURL, err := w.requestRetry(ctx, http.MethodGet, target, nil, w.navigateHeadersFor(target, registerPlatformBase+"/", false), true)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("platform authorize HTTP %d: %s", status, responseError(body))
	}
	w.rotateDocumentNavigationID()
	return finalURL, nil
}

// authorizePlatformOAuth completes the Platform OAuth PKCE authorization using
// the authenticated session created by registration, then exchanges the code
// for Platform tokens. No browser interaction is needed when the auth session
// is still valid; if upstream requires extra confirmation the caller falls back
// to the web session.
func (w *worker) authorizePlatformOAuth(ctx context.Context) (*PlatformOAuth, error) {
	verifier, challenge := generatePKCE()
	state := randomToken(24)
	nonce := randomToken(24)
	values := url.Values{}
	values.Set("issuer", registerAuthBase)
	values.Set("client_id", registerPlatformOAuthClientID)
	values.Set("audience", registerPlatformAudience)
	values.Set("redirect_uri", registerPlatformOAuthRedirect)
	values.Set("device_id", w.device)
	values.Set("scope", "openid profile email offline_access")
	values.Set("response_type", "code")
	values.Set("response_mode", "query")
	values.Set("state", state)
	values.Set("nonce", nonce)
	values.Set("code_challenge", challenge)
	values.Set("code_challenge_method", "S256")
	values.Set("auth0Client", registerPlatformAuth0Client)
	target := registerAuthBase + "/api/accounts/authorize?" + values.Encode()
	callback, err := w.followPlatformOAuth(ctx, target)
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(callback)
	if err != nil {
		return nil, err
	}
	q := parsed.Query()
	if errCode := cleanString(q.Get("error")); errCode != "" {
		return nil, fmt.Errorf("Platform OAuth 授权被拒绝: %s", errCode)
	}
	if q.Get("state") != state {
		return nil, errors.New("Platform OAuth 回调 state 不匹配")
	}
	code := cleanString(q.Get("code"))
	if code == "" {
		return nil, errors.New("Platform OAuth 回调缺少授权码")
	}
	w.humanPause(ctx, 200*time.Millisecond, 560*time.Millisecond)
	return w.exchangePlatformOAuth(ctx, code, verifier)
}

func (w *worker) followPlatformOAuth(ctx context.Context, startURL string) (string, error) {
	current := startURL
	referer := registerPlatformBase + "/"
	selected := map[string]bool{}
	for hop := 0; hop < 16; hop++ {
		if hop > 0 {
			w.humanPause(ctx, 80*time.Millisecond, 220*time.Millisecond)
		}
		if parsed, parseErr := url.Parse(current); parseErr == nil && strings.EqualFold(parsed.Hostname(), "platform.openai.com") && strings.TrimSuffix(parsed.Path, "/") == "/auth/callback" {
			return current, nil
		}
		status, body, header, _, err := w.request(ctx, http.MethodGet, current, nil, w.navigateHeadersFor(current, referer, false), false)
		if err != nil {
			return "", err
		}
		if status >= 300 && status < 400 {
			location := strings.TrimSpace(header.Get("Location"))
			if location == "" {
				return "", errors.New("Platform OAuth 重定向缺少 Location")
			}
			next := resolveURL(current, location)
			parsed, parseErr := url.Parse(next)
			if parseErr != nil {
				return "", parseErr
			}
			host := strings.ToLower(parsed.Hostname())
			if host == "platform.openai.com" && strings.TrimSuffix(parsed.Path, "/") == "/auth/callback" {
				return next, nil
			}
			if parsed.Scheme != "https" || (host != "auth.openai.com" && host != "chatgpt.com") || parsed.User != nil {
				return "", fmt.Errorf("Platform OAuth 跳转到非预期域名: %s", parsed.Host)
			}
			referer, current = current, next
			continue
		}
		if status != http.StatusOK {
			return "", fmt.Errorf("Platform OAuth HTTP %d: %s", status, responseError(body))
		}
		parsed, err := url.Parse(current)
		if err != nil {
			return "", err
		}
		host := strings.ToLower(parsed.Hostname())
		path := strings.TrimSuffix(parsed.Path, "/")
		if host == "platform.openai.com" && path == "/auth/callback" {
			return current, nil
		}
		if host != "auth.openai.com" {
			return "", fmt.Errorf("Platform OAuth 停留在非预期页面: %s", current)
		}
		if selected[current] {
			return "", fmt.Errorf("Platform OAuth 页面选择后仍停留在 %s", path)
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
		case path == "/workspace" || path == "/consent" || strings.HasPrefix(path, "/workspace/") || strings.HasPrefix(path, "/consent/") || strings.HasPrefix(path, "/sign-in-with-chatgpt/"):
			next, selectErr := w.selectWorkspace(ctx, current, html)
			if selectErr != nil {
				return "", selectErr
			}
			referer, current = current, next
		default:
			return "", fmt.Errorf("Platform OAuth 需要人工确认或登录（页面 %s）", path)
		}
	}
	return "", errors.New("Platform OAuth 重定向次数过多")
}

func (w *worker) exchangePlatformOAuth(ctx context.Context, code, verifier string) (*PlatformOAuth, error) {
	raw, err := json.Marshal(map[string]string{
		"client_id": registerPlatformOAuthClientID, "grant_type": "authorization_code",
		"code": code, "redirect_uri": registerPlatformOAuthRedirect, "code_verifier": verifier,
	})
	if err != nil {
		return nil, err
	}
	headers := w.nextAuthHeaders(registerPlatformBase + "/")
	headers["Content-Type"] = "application/json"
	headers["Accept"] = "application/json"
	headers["Origin"] = registerPlatformBase
	headers["Referer"] = registerPlatformBase + "/"
	status, payload, _, _, err := w.requestRaw(ctx, http.MethodPost, registerAuthBase+"/oauth/token", raw, headers, false)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("Platform OAuth token HTTP %d: %s", status, responseError(payload))
	}
	access := cleanString(payload["access_token"])
	refresh := cleanString(payload["refresh_token"])
	if access == "" {
		return nil, errors.New("Platform OAuth token 响应缺少 access_token")
	}
	if refresh == "" {
		return nil, errors.New("Platform OAuth token 响应缺少 refresh_token")
	}
	expiresAt := tokenExpiry(access)
	if exp, ok := payload["expires_in"].(float64); ok && exp > 0 {
		expiresAt = time.Now().UTC().Add(time.Duration(exp) * time.Second)
	}
	return &PlatformOAuth{AccessToken: access, RefreshToken: refresh, IDToken: cleanString(payload["id_token"]), ExpiresAt: expiresAt}, nil
}

func (w *worker) collectAndValidateOTP(ctx context.Context, existing bool) (map[string]any, error) {
	if w.opts.WaitOTP == nil {
		return nil, errors.New("registration requires an OTP provider")
	}
	var otpPayload map[string]any
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			w.step("重新发送邮箱验证码")
			if existing {
				err = w.resendOTPExisting(ctx)
			} else {
				err = w.resendOTP(ctx)
			}
			if err != nil {
				return nil, err
			}
		}
		w.step("等待邮箱验证码")
		code, waitErr := w.opts.WaitOTP(ctx, attempt)
		if waitErr != nil {
			if ctx.Err() == nil && attempt < 2 && isOTPTimeoutError(waitErr) {
				continue
			}
			return nil, waitErr
		}
		code = strings.TrimSpace(code)
		if code == "" {
			return nil, errors.New("email verification code is empty")
		}
		w.humanPause(ctx, 180*time.Millisecond, 520*time.Millisecond)
		w.step("校验邮箱验证码")
		otpPayload, err = w.validateOTP(ctx, code)
		if err == nil {
			return otpPayload, nil
		}
		var invalid *otpInvalidError
		if !errors.As(err, &invalid) || attempt == 2 {
			return nil, err
		}
	}
	if otpPayload == nil {
		return nil, errors.New("email verification was not completed")
	}
	return otpPayload, nil
}

func (w *worker) navigateCreateAccountPassword(ctx context.Context, currentURL string) (string, error) {
	if parsed, err := url.Parse(currentURL); err == nil && strings.EqualFold(parsed.Hostname(), "auth.openai.com") && strings.TrimSuffix(parsed.Path, "/") == "/create-account/password" {
		return currentURL, nil
	}
	target := registerAuthBase + "/create-account/password"
	referer := registerAuthBase + "/"
	if parsed, err := url.Parse(currentURL); err == nil && parsed.Hostname() == "auth.openai.com" {
		referer = currentURL
	}
	headers := w.navigateHeadersFor(target, referer, true)
	headers["Sec-Fetch-Site"] = "same-origin"
	headers["Sec-Fetch-User"] = "?1"
	status, payload, _, finalURL, err := w.request(ctx, http.MethodGet, target, nil, headers, true)
	if err != nil {
		return finalURL, err
	}
	if status != http.StatusOK {
		return finalURL, fmt.Errorf("create-account/password HTTP %d: %s", status, responseError(payload))
	}
	if parsed, parseErr := url.Parse(finalURL); parseErr != nil || !strings.EqualFold(parsed.Hostname(), "auth.openai.com") || strings.TrimSuffix(parsed.Path, "/") != "/create-account/password" {
		return finalURL, fmt.Errorf("无法进入注册密码页，最终落点: %s", finalURL)
	}
	w.rotateDocumentNavigationID()
	return finalURL, nil
}

func authLandingPath(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(parsed.Path, "/")
}

func landingKindFromURL(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" {
		return "unknown"
	}
	host := strings.ToLower(parsed.Hostname())
	path := strings.TrimSuffix(parsed.Path, "/")
	if path == "" {
		path = "/"
	}
	if host == "chatgpt.com" {
		if path == "/" || path == "/api/auth/callback/openai" {
			return "external_url"
		}
		return "unknown"
	}
	if host != "auth.openai.com" {
		return "unknown"
	}
	switch {
	case path == "/log-in/password":
		return "login_password"
	case path == "/log-in":
		return "login"
	case path == "/about-you":
		return "about_you"
	case path == "/add-phone":
		return "add_phone"
	case strings.HasPrefix(path, "/mfa-challenge/"):
		return "mfa_challenge"
	case path == "/create-account" || path == "/create-account/password" || path == "/email-verification":
		return "new"
	case path == "/authorize/continue" || path == "/workspace" || path == "/consent" || path == "/choose-an-account" || strings.HasPrefix(path, "/workspace/") || strings.HasPrefix(path, "/consent/") || strings.HasPrefix(path, "/sign-in-with-chatgpt/"):
		return "external_url"
	default:
		return "unknown"
	}
}

func pageTypeFromPayload(payload map[string]any) string {
	page, _ := payload["page"].(map[string]any)
	return cleanString(page["type"])
}

func emailVerificationModeFromPayload(payload map[string]any) string {
	page, _ := payload["page"].(map[string]any)
	body, _ := page["payload"].(map[string]any)
	return cleanString(body["email_verification_mode"])
}

func isExistingLoginKind(kind string) bool {
	switch kind {
	case "login", "login_password", "existing_otp", "about_you", "external_url", "mfa_challenge", "add_phone":
		return true
	}
	return false
}

func (w *worker) authSentinelHeaders(ctx context.Context, referer, flow string) (map[string]string, error) {
	if err := w.ensureSentinelFrame(ctx, false); err != nil {
		return nil, err
	}
	headers := w.jsonHeaders(referer)
	delete(headers, "Origin")
	sentinel, err := buildAuthSentinel(ctx, w.client, w.device, flow, w.topSID, w.hw, w.opts.OnStep)
	if err != nil {
		return nil, err
	}
	headers["openai-sentinel-token"] = sentinel.Header
	if sentinel.SO != "" {
		headers["openai-sentinel-so-token"] = sentinel.SO
	}
	return headers, nil
}

func (w *worker) authorizeContinueLogin(ctx context.Context, referer string) (map[string]any, error) {
	headers, err := w.authSentinelHeaders(ctx, referer, "authorize_continue")
	if err != nil {
		return nil, err
	}
	status, payload, _, _, err := w.request(ctx, http.MethodPost, registerAuthBase+"/api/accounts/authorize/continue", map[string]any{
		"username":    map[string]any{"value": w.opts.Email, "kind": "email"},
		"screen_hint": "login",
	}, headers, true)
	if err != nil {
		return nil, err
	}
	if code := accountUnusableCode(payload); code != "" {
		return nil, &accountUnusableError{Code: code}
	}
	if status != http.StatusOK && status != http.StatusCreated {
		return nil, fmt.Errorf("authorize/continue HTTP %d: %s", status, responseError(payload))
	}
	if err := authResponseError(payload, "authorize/continue"); err != nil {
		return nil, err
	}
	return payload, nil
}

func (w *worker) sendExistingLoginOTP(ctx context.Context, referer string) error {
	headers, err := w.authSentinelHeaders(ctx, referer, "authorize_continue")
	if err != nil {
		return err
	}
	// Match the browser's body-less fetch from /email-verification: no
	// Content-Type, with Origin and an accept-all header.
	headers["Accept"] = "*/*"
	headers["Origin"] = registerAuthBase
	delete(headers, "Content-Type")
	status, payload, _, _, err := w.request(ctx, http.MethodPost, registerAuthBase+"/api/accounts/passwordless/send-otp", nil, headers, true)
	if err != nil {
		return err
	}
	if code := accountUnusableCode(payload); code != "" {
		return &accountUnusableError{Code: code}
	}
	if status != http.StatusOK && status != http.StatusCreated {
		return fmt.Errorf("passwordless/send-otp HTTP %d: %s", status, responseError(payload))
	}
	if err := authResponseError(payload, "passwordless/send-otp"); err != nil {
		return err
	}
	return nil
}

func (w *worker) prepareExistingLogin(ctx context.Context, kind, currentURL string) (nextURL, pageType string, needOTP, otpSent bool, err error) {
	switch kind {
	case "login":
		payload, authErr := w.authorizeContinueLogin(ctx, registerAuthBase+"/log-in")
		if authErr != nil {
			return "", "", false, false, authErr
		}
		nextURL, err = stepURL(payload)
		if err != nil {
			return "", "", false, false, err
		}
		pageType = pageTypeFromPayload(payload)
		nextKind := landingKindFromURL(nextURL)
		if pageType == "login_password" || nextKind == "login_password" {
			if sendErr := w.sendExistingLoginOTP(ctx, registerAuthBase+"/log-in/password"); sendErr != nil {
				return "", "", false, false, sendErr
			}
			return registerAuthBase + "/email-verification", "email_otp_verification", true, true, nil
		}
		if pageType == "mfa_challenge" || pageType == "add_phone" || nextKind == "mfa_challenge" || nextKind == "add_phone" {
			return "", "", false, false, fmt.Errorf("该邮箱对应账号需要额外验证（%s），当前纯协议登录暂不支持", cmp.Or(pageType, nextKind))
		}
		if pageType == "about_you" || pageType == "about-you" || nextKind == "about_you" {
			if nextURL == "" {
				nextURL = currentURL
			}
			return nextURL, "about_you", false, false, nil
		}
		if pageType == "external_url" || nextKind == "external_url" {
			if nextURL == "" {
				nextURL = currentURL
			}
			return nextURL, "external_url", false, false, nil
		}
		if pageType == "passwordless_login" || pageType == "email_otp_verification" || nextKind == "existing_otp" || nextKind == "new" {
			otpSent = pageType == "passwordless_login" || emailVerificationModeFromPayload(payload) == "passwordless_login"
			return registerAuthBase + "/email-verification", "email_otp_verification", true, otpSent, nil
		}
		if nextURL != "" {
			return nextURL, pageType, false, false, nil
		}
		return "", "", false, false, fmt.Errorf("已有账号登录未返回可继续的认证状态")
	case "login_password":
		if sendErr := w.sendExistingLoginOTP(ctx, registerAuthBase+"/log-in/password"); sendErr != nil {
			return "", "", false, false, sendErr
		}
		return registerAuthBase + "/email-verification", "email_otp_verification", true, true, nil
	case "existing_otp":
		if sendErr := w.sendExistingLoginOTP(ctx, registerAuthBase+"/email-verification"); sendErr != nil {
			return "", "", false, false, sendErr
		}
		return registerAuthBase + "/email-verification", "email_otp_verification", true, true, nil
	case "about_you":
		return currentURL, "about_you", false, false, nil
	case "external_url":
		return currentURL, "external_url", false, false, nil
	case "mfa_challenge", "add_phone":
		return "", "", false, false, fmt.Errorf("该邮箱对应账号需要额外验证（%s），当前纯协议登录暂不支持", kind)
	default:
		return "", "", false, false, fmt.Errorf("无法识别的已有账号登录状态: %s", kind)
	}
}

func (w *worker) registerUser(ctx context.Context) (map[string]any, error) {
	if err := w.ensureSentinelFrame(ctx, true); err != nil {
		return nil, err
	}
	headers := w.jsonHeaders(registerAuthBase + "/create-account/password")
	delete(headers, "Origin")
	sentinel, err := buildPasswordSentinelBundle(ctx, w.client, w.device, w.iframeSID, w.hw)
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
	if responseErrorCode(payload) == "invalid_auth_step" {
		if redirect := errorRedirectURL(payload); isLoginRedirectURL(redirect) {
			return nil, &alreadyRegisteredError{message: fmt.Sprintf("user/register HTTP %d: %s", status, responseError(payload)), redirectURL: redirect}
		}
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("user/register HTTP %d: %s", status, responseError(payload))
	}
	if err := authResponseError(payload, "user/register"); err != nil {
		return nil, err
	}
	return payload, nil
}

func (w *worker) sendOTP(ctx context.Context, continueURL string) error {
	target := cleanString(continueURL)
	if target == "" {
		target = registerAuthBase + "/api/accounts/email-otp/send"
	}
	resolved, err := resolveAuthURL(registerAuthBase, target)
	if err != nil {
		return err
	}
	status, payload, _, finalURL, err := w.request(ctx, http.MethodGet, resolved, nil, w.navigateHeadersFor(resolved, registerAuthBase+"/create-account/password", true), true)
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusFound && status != http.StatusCreated {
		return fmt.Errorf("email-otp/send HTTP %d: %s", status, responseError(payload))
	}
	if _, hasBody := payload["body"]; !hasBody {
		if err := authResponseError(payload, "email-otp/send"); err != nil {
			return err
		}
	}
	parsed, parseErr := url.Parse(finalURL)
	if parseErr != nil || !strings.EqualFold(parsed.Hostname(), "auth.openai.com") {
		return fmt.Errorf("OTP 发送导航落点异常: %s", finalURL)
	}
	finalPath := strings.TrimSuffix(parsed.Path, "/")
	// Current web builds sometimes answer the send navigation with HTTP 200
	// directly (HTML or a JSON page) instead of redirecting to the verification
	// page. The send request has already established the verification state in
	// that case; accept it instead of failing on the missing redirect.
	if finalPath != "/email-verification" && !(finalPath == "/api/accounts/email-otp/send" && status == http.StatusOK) {
		return fmt.Errorf("OTP 发送导航落点异常: %s", finalURL)
	}
	w.rotateDocumentNavigationID()
	return nil
}

func (w *worker) validateOTP(ctx context.Context, code string) (map[string]any, error) {
	if err := w.ensureSentinelFrame(ctx, false); err != nil {
		return nil, err
	}
	headers := w.jsonHeaders(registerAuthBase + "/email-verification")
	delete(headers, "Origin")
	sentinel, err := buildAuthSentinel(ctx, w.client, w.device, "email_otp_validate", w.topSID, w.hw, w.opts.OnStep)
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
	if code := accountUnusableCode(payload); code != "" {
		return nil, &accountUnusableError{Code: code}
	}
	codeName := responseErrorCode(payload)
	if isInvalidOTPCode(codeName) || (status != http.StatusOK && (status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusUnprocessableEntity) && looksLikeInvalidOTP(responseError(payload))) {
		return nil, &otpInvalidError{message: fmt.Sprintf("email-otp/validate HTTP %d: %s", status, responseError(payload))}
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("email-otp/validate HTTP %d: %s", status, responseError(payload))
	}
	if err := authResponseError(payload, "email-otp/validate"); err != nil {
		return nil, err
	}
	return payload, nil
}

func (w *worker) resendOTP(ctx context.Context) error {
	return w.resendOTPWithMode(ctx, false)
}

func (w *worker) resendOTPExisting(ctx context.Context) error {
	return w.resendOTPWithMode(ctx, true)
}

func (w *worker) resendOTPWithMode(ctx context.Context, existing bool) error {
	paths := []string{"/api/accounts/email-otp/resend"}
	if !existing {
		paths = append(paths, "/api/accounts/passwordless/send-otp")
	}
	for _, path := range paths {
		headers := w.jsonHeaders(registerAuthBase + "/email-verification")
		delete(headers, "Origin")
		status, payload, _, _, err := w.request(ctx, http.MethodPost, registerAuthBase+path, nil, headers, true)
		if err != nil {
			return err
		}
		if status == http.StatusOK {
			if err := authResponseError(payload, path); err != nil {
				return err
			}
			return nil
		}
		if status != http.StatusBadRequest && status != http.StatusNotFound && status != http.StatusMethodNotAllowed && status != http.StatusConflict {
			return fmt.Errorf("OTP 重发 HTTP %d: %s", status, responseError(payload))
		}
	}
	// Fallback to the original send endpoint, which establishes a new
	// verification page state. The caller updates its OTP lower-bound time.
	target := registerAuthBase + "/api/accounts/email-otp/send"
	headers := w.navigateHeadersFor(target, registerAuthBase+"/email-verification", true)
	status, payload, _, _, err := w.request(ctx, http.MethodGet, target, nil, headers, true)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("OTP 重发 HTTP %d: %s", status, responseError(payload))
	}
	w.rotateDocumentNavigationID()
	return nil
}

func (w *worker) navigateAboutYou(ctx context.Context, continueURL string) error {
	target := cleanString(continueURL)
	if target == "" {
		target = registerAuthBase + "/about-you"
	}
	resolved, err := resolveAuthURL(registerAuthBase, target)
	if err != nil {
		return err
	}
	status, payload, _, finalURL, err := w.request(ctx, http.MethodGet, resolved, nil, w.navigateHeadersFor(resolved, registerAuthBase+"/email-verification", false), true)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("about-you HTTP %d: %s", status, responseError(payload))
	}
	if parsed, parseErr := url.Parse(finalURL); parseErr != nil || !strings.EqualFold(parsed.Hostname(), "auth.openai.com") || strings.TrimSuffix(parsed.Path, "/") != "/about-you" {
		return fmt.Errorf("about-you 导航落点异常: %s", finalURL)
	}
	return nil
}

func (w *worker) createAccount(ctx context.Context) (map[string]any, error) {
	if err := w.ensureSentinelFrame(ctx, false); err != nil {
		return nil, err
	}
	headers := w.jsonHeaders(registerAuthBase + "/about-you")
	delete(headers, "Origin")
	sentinel, err := buildAuthSentinel(ctx, w.client, w.device, "oauth_create_account", w.topSID, w.hw, w.opts.OnStep)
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
	if responseErrorCode(payload) == "registration_disallowed" {
		return nil, &registrationDisallowedError{message: "create_account returned registration_disallowed: " + responseError(payload)}
	}
	if status != http.StatusOK && status != http.StatusCreated && status != http.StatusFound {
		return nil, fmt.Errorf("create_account HTTP %d: %s", status, responseError(payload))
	}
	if err := authResponseError(payload, "create_account"); err != nil {
		return nil, err
	}
	return payload, nil
}

func (w *worker) followCallback(ctx context.Context, startURL, initialReferer string) (string, error) {
	current, err := normalizeAuthURL(startURL)
	if err != nil {
		return "", err
	}
	referer := initialReferer
	if strings.TrimSpace(referer) == "" {
		referer = registerAuthBase + "/about-you"
	}
	selected := map[string]bool{}
	for hop := 0; hop < 16; hop++ {
		status, body, header, _, err := w.request(ctx, http.MethodGet, current, nil, w.navigateHeadersFor(current, referer, false), false)
		if err != nil {
			return "", err
		}
		if status >= 300 && status < 400 {
			location := strings.TrimSpace(header.Get("Location"))
			if location == "" {
				return "", errors.New("OAuth callback redirect missing Location")
			}
			next, resolveErr := resolveAuthURL(current, location)
			if resolveErr != nil {
				return "", resolveErr
			}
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
	delete(headers, "Origin")
	status, payload, header, _, err := w.request(ctx, http.MethodPost, registerAuthBase+"/api/accounts/workspace/select", map[string]any{"workspace_id": workspaceID}, headers, false)
	if err != nil {
		return "", err
	}
	if status >= 300 && status < 400 {
		if location := strings.TrimSpace(header.Get("Location")); location != "" {
			return resolveAuthURL(referer, location)
		}
	}
	if next, stepErr := stepURL(payload); stepErr != nil {
		return "", stepErr
	} else if next != "" {
		return resolveAuthURL(referer, next)
	}
	if status < 200 || status >= 400 {
		return "", fmt.Errorf("workspace/select HTTP %d: %s", status, responseError(payload))
	}
	if err := authResponseError(payload, "workspace/select"); err != nil {
		return "", err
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
				orgReferer := referer
				if raw := cleanString(payload["continue_url"]); raw != "" {
					if resolved, resolveErr := resolveAuthURL(referer, raw); resolveErr == nil {
						orgReferer = resolved
					}
				}
				orgHeaders := w.jsonHeaders(orgReferer)
				delete(orgHeaders, "Origin")
				status, orgPayload, orgHeader, _, err := w.request(ctx, http.MethodPost, registerAuthBase+"/api/accounts/organization/select", orgBody, orgHeaders, false)
				if err != nil {
					return "", err
				}
				if status >= 300 && status < 400 {
					if location := strings.TrimSpace(orgHeader.Get("Location")); location != "" {
						return resolveAuthURL(orgReferer, location)
					}
				}
				if next, stepErr := stepURL(orgPayload); stepErr != nil {
					return "", stepErr
				} else if next != "" {
					return resolveAuthURL(orgReferer, next)
				}
				if status < 200 || status >= 400 {
					return "", fmt.Errorf("organization/select HTTP %d: %s", status, responseError(orgPayload))
				}
			}
		}
	}
	return "", errors.New("workspace/select 未返回 continue_url")
}

func (w *worker) fetchClientAuthSession(ctx context.Context) (map[string]any, error) {
	headers := w.jsonHeaders(registerAuthBase + "/email-verification")
	delete(headers, "Origin")
	headers["Accept"] = "application/json"
	headers["Referer"] = registerAuthBase + "/email-verification"
	headers["oai-device-id"] = w.device
	headers["oai-session-id"] = w.oaiSessionID
	headers["oai-language"] = w.hw.LocaleTag
	headers["oai-client-build-number"] = w.clientBuildNumber
	headers["oai-client-version"] = w.clientVersion
	status, payload, _, _, err := w.request(ctx, http.MethodGet, registerAuthBase+"/api/accounts/client_auth_session_dump", nil, headers, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("client_auth_session_dump HTTP %d: %s", status, responseError(payload))
	}
	session, _ := payload["client_auth_session"].(map[string]any)
	if session == nil {
		return nil, errors.New("client_auth_session_dump 缺少 client_auth_session")
	}
	return session, nil
}

func (w *worker) selectAccount(ctx context.Context, referer, html string) (string, error) {
	sessionID := ""
	if session, err := w.fetchClientAuthSession(ctx); err == nil {
		rawSessions, _ := session["unified_sessions"].([]any)
		candidates := map[string]bool{}
		for _, raw := range rawSessions {
			entry, _ := raw.(map[string]any)
			if entry == nil {
				continue
			}
			id := cleanString(entry["id"])
			if id == "" {
				continue
			}
			if len(rawSessions) == 1 {
				candidates[id] = true
				continue
			}
			username, _ := entry["username"].(map[string]any)
			value := strings.TrimSpace(cleanString(username["value"]))
			if value != "" && strings.EqualFold(value, strings.TrimSpace(w.opts.Email)) {
				candidates[id] = true
			}
		}
		if len(candidates) == 1 {
			for id := range candidates {
				sessionID = id
			}
		}
	}
	if sessionID == "" {
		// Older deployments expose the single account session id in the page HTML.
		matches := regexp.MustCompile(`\bus_[A-Za-z0-9]{16,}\b`).FindAllString(html, -1)
		unique := map[string]bool{}
		for _, id := range matches {
			unique[id] = true
		}
		if len(unique) == 1 {
			for id := range unique {
				sessionID = id
			}
		}
	}
	if sessionID == "" {
		return "", errors.New("账号选择页缺少唯一 session_id，无法自动选择")
	}
	w.humanPause(ctx, 180*time.Millisecond, 480*time.Millisecond)
	headers, headerErr := w.authSentinelHeaders(ctx, referer, "authorize_continue")
	if headerErr != nil {
		headers = w.jsonHeaders(referer)
		delete(headers, "Origin")
	}
	status, payload, header, _, err := w.request(ctx, http.MethodPost, registerAuthBase+"/api/accounts/session/select", map[string]any{"session_id": sessionID}, headers, false)
	if err != nil {
		return "", err
	}
	if status >= 300 && status < 400 {
		if location := strings.TrimSpace(header.Get("Location")); location != "" {
			return resolveAuthURL(referer, location)
		}
	}
	if next, stepErr := stepURL(payload); stepErr != nil {
		return "", stepErr
	} else if next != "" {
		return resolveAuthURL(referer, next)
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
				return resolveAuthURL(referer, location)
			}
		}
		if next, stepErr := stepURL(payload); stepErr != nil {
			return "", stepErr
		} else if next != "" {
			return resolveAuthURL(referer, next)
		}
	}
	if status < 200 || status >= 400 {
		return "", fmt.Errorf("session/select HTTP %d: %s", status, responseError(payload))
	}
	if err := authResponseError(payload, "session/select"); err != nil {
		return "", err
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
	headers := w.nextAuthHeaders("https://chatgpt.com/")
	status, payload, _, _, err := w.request(ctx, http.MethodGet, "https://chatgpt.com/api/auth/session", nil, headers, true)
	if err != nil {
		return nil, "", err
	}
	if code := accountUnusableCode(payload); code != "" {
		return nil, "", &accountUnusableError{Code: code}
	}
	if status != http.StatusOK {
		return nil, "", fmt.Errorf("chatgpt session HTTP %d: %s", status, responseError(payload))
	}
	if errValue, ok := payload["error"]; ok && hasErrorValue(errValue) {
		return nil, "", fmt.Errorf("chatgpt session returned business error: %s", responseError(payload))
	}
	if success, ok := payload["success"].(bool); ok && !success {
		return nil, "", fmt.Errorf("chatgpt session returned success=false: %s", responseError(payload))
	}
	access := cleanString(payload["accessToken"])
	if access == "" {
		access = cleanString(payload["access_token"])
	}
	if access == "" {
		return nil, "", errors.New("chatgpt session response has no accessToken")
	}
	if user, ok := payload["user"].(map[string]any); ok {
		if actual := strings.TrimSpace(cleanString(user["email"])); actual != "" && !strings.EqualFold(actual, strings.TrimSpace(w.opts.Email)) {
			return nil, "", fmt.Errorf("ChatGPT session email mismatch: got %s, want %s", actual, w.opts.Email)
		}
	}
	return payload, access, nil
}

func (w *worker) request(ctx context.Context, method, target string, payload any, headers map[string]string, followRedirects bool) (int, map[string]any, http.Header, string, error) {
	if parsed, parseErr := url.Parse(target); parseErr == nil && strings.EqualFold(parsed.Hostname(), "chatgpt.com") && (strings.HasPrefix(parsed.Path, "/backend-api/") || strings.HasPrefix(parsed.Path, "/backend-anon/") || strings.HasPrefix(parsed.Path, "/ces/")) {
		copied := make(map[string]string, len(headers)+2)
		for key, value := range headers {
			copied[key] = value
		}
		if copied["x-openai-target-path"] == "" {
			copied["x-openai-target-path"] = parsed.Path
		}
		if copied["x-openai-target-route"] == "" {
			copied["x-openai-target-route"] = chatgptTargetRoute(parsed.Path)
		}
		headers = copied
	}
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
	attempts := 1
	if method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions {
		attempts = 3
	}
	for attempt := 0; attempt < attempts; attempt++ {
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
			if attempt < attempts-1 && ctx.Err() == nil {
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

func chatgptTargetRoute(path string) string {
	if strings.HasPrefix(path, "/backend-api/accounts/check/") {
		return "/backend-api/accounts/check/{version}"
	}
	if strings.HasPrefix(path, "/backend-anon/accounts/check/") {
		return "/backend-anon/accounts/check/{version}"
	}
	if strings.HasPrefix(path, "/backend-api/conversation/") && path != "/backend-api/conversation/init" {
		return "/backend-api/conversation/{conversation_id}"
	}
	if strings.HasPrefix(path, "/backend-anon/conversation/") && path != "/backend-anon/conversation/init" {
		return "/backend-anon/conversation/{conversation_id}"
	}
	return path
}

func (w *worker) chatgptHeaders(referer string) map[string]string {
	headers := map[string]string{
		"Accept": "*/*", "Accept-Language": w.hw.AcceptLanguage, "Content-Type": "application/json",
		"User-Agent": w.hw.UserAgent, "sec-ch-ua": w.hw.SecCHUA,
		"sec-ch-ua-arch": quotedHeader(w.hw.SecCHUAArch), "sec-ch-ua-bitness": `"64"`,
		"sec-ch-ua-full-version-list": w.hw.SecCHUAFullVersionList, "sec-ch-ua-mobile": "?0",
		"sec-ch-ua-model": `""`, "sec-ch-ua-platform": quotedHeader(w.hw.SecCHUAPlatform), "sec-ch-ua-platform-version": quotedHeader(w.hw.SecCHUAPlatformVersion),
		"sec-fetch-site": "same-origin", "sec-fetch-mode": "cors", "sec-fetch-dest": "empty",
		"priority": "u=1, i", "oai-client-build-number": w.clientBuildNumber,
		"oai-client-version": w.clientVersion, "oai-device-id": w.device,
		"oai-language": w.hw.LocaleTag, "oai-session-id": w.oaiSessionID,
	}
	for key, value := range w.registerTraceHeaders() {
		headers[key] = value
	}
	if referer != "" {
		headers["Referer"] = referer
	}
	return headers
}

func (w *worker) anonymousBootstrap(ctx context.Context) {
	referer := "https://chatgpt.com/auth/login"
	offset := -w.hw.timezoneOffsetMinutes(time.Now())
	checks := []struct {
		target  string
		headers map[string]string
	}{
		{fmt.Sprintf("https://chatgpt.com/backend-anon/accounts/check/v4-2023-04-27?timezone_offset_min=%d", offset), w.chatgptHeaders(referer)},
		{"https://chatgpt.com/ces/v1/projects/oai/settings", w.nextAuthHeaders(referer)},
		{"https://chatgpt.com/backend-anon/me", w.chatgptHeaders(referer)},
	}
	for _, check := range checks {
		w.humanPause(ctx, 60*time.Millisecond, 180*time.Millisecond)
		_, _, _, _, _ = w.request(ctx, http.MethodGet, check.target, nil, check.headers, true)
	}
}

func (w *worker) authenticatedBootstrap(ctx context.Context, accessToken string) {
	referer := "https://chatgpt.com/"
	offset := -w.hw.timezoneOffsetMinutes(time.Now())
	get := func(target string) {
		w.humanPause(ctx, 70*time.Millisecond, 220*time.Millisecond)
		headers := w.chatgptHeaders(referer)
		headers["Authorization"] = "Bearer " + accessToken
		_, _, _, _, _ = w.request(ctx, http.MethodGet, target, nil, headers, true)
	}
	post := func(target string, payload any) (int, map[string]any) {
		w.humanPause(ctx, 80*time.Millisecond, 240*time.Millisecond)
		headers := w.chatgptHeaders(referer)
		headers["Authorization"] = "Bearer " + accessToken
		status, body, _, _, _ := w.request(ctx, http.MethodPost, target, payload, headers, true)
		return status, body
	}
	for _, target := range []string{
		"https://chatgpt.com/backend-api/user_granular_consent",
		"https://chatgpt.com/backend-api/settings/is_adult",
		"https://chatgpt.com/backend-api/accounts/optimized/check",
		"https://chatgpt.com/backend-api/me",
		fmt.Sprintf("https://chatgpt.com/backend-api/accounts/check/v4-2023-04-27?timezone_offset_min=%d", offset),
		"https://chatgpt.com/backend-api/settings/user",
	} {
		get(target)
	}
	// Best-effort chat requirements handshake, matching the web bootstrap order:
	// prepare before model/hint requests and finalize after them.
	p := buildLegacyRequirementsTokenWithSID(w.hw, w.hw.UserAgent, w.topSID)
	status, prepare := post("https://chatgpt.com/backend-api/sentinel/chat-requirements/prepare", map[string]any{"p": p})
	prepareToken := ""
	if status == http.StatusOK {
		prepareToken = cleanString(prepare["prepare_token"])
		if prepareToken == "" {
			prepareToken = cleanString(prepare["token"])
		}
		if prepareToken == "" {
			prepareToken = cleanString(prepare["c"])
		}
	}
	for _, target := range []string{
		"https://chatgpt.com/backend-api/system_hints?mode=basic",
		"https://chatgpt.com/backend-api/system_hints?mode=plugins&suggestions=true",
		"https://chatgpt.com/backend-api/system_hints?mode=custom_agents",
		"https://chatgpt.com/backend-api/models?iim=false&is_gizmo=false&supports_model_picker_upgrade_presets=true",
	} {
		get(target)
	}
	if prepareToken != "" {
		finalize := map[string]any{"prepare_token": prepareToken}
		if v, ok := prepare["proofofwork"]; ok && v != nil {
			finalize["proofofwork"] = v
		}
		if v, ok := prepare["turnstile"]; ok && v != nil {
			finalize["turnstile"] = v
		}
		_, _ = post("https://chatgpt.com/backend-api/sentinel/chat-requirements/finalize", finalize)
	}
	for _, target := range []string{
		"https://chatgpt.com/backend-api/calpico/chatgpt/rooms/summary?limit=10&include_pinned=true&include_magic_link=false",
		"https://chatgpt.com/backend-api/pins",
		"https://chatgpt.com/backend-api/conversations?offset=0&limit=28&order=updated&is_archived=false&is_starred=false",
		"https://chatgpt.com/backend-api/aip/first-party/eligibility",
	} {
		get(target)
	}
}

func (w *worker) nextAuthHeaders(referer string) map[string]string {
	headers := map[string]string{
		"Accept": "application/json", "Accept-Language": w.hw.AcceptLanguage, "Content-Type": "application/json",
		"User-Agent": w.hw.UserAgent, "sec-ch-ua": w.hw.SecCHUA, "sec-ch-ua-mobile": "?0",
		"sec-ch-ua-platform": quotedHeader(w.hw.SecCHUAPlatform), "sec-ch-ua-arch": quotedHeader(w.hw.SecCHUAArch), "sec-ch-ua-bitness": `"64"`,
		"sec-ch-ua-full-version-list": w.hw.SecCHUAFullVersionList, "sec-ch-ua-model": `""`,
		"sec-ch-ua-platform-version": quotedHeader(w.hw.SecCHUAPlatformVersion), "sec-fetch-site": "same-origin", "sec-fetch-mode": "cors",
		"sec-fetch-dest": "empty", "priority": "u=1, i",
	}
	for key, value := range w.registerTraceHeaders() {
		headers[key] = value
	}
	if referer != "" {
		headers["Referer"] = referer
	}
	return headers
}

// registerTraceHeaders keeps one Datadog trace id for the whole browser
// session while each request gets a fresh parent span, matching RUM traces
// instead of inventing an unrelated trace id on every request.
func (w *worker) registerTraceHeaders() map[string]string {
	var parent [8]byte
	_, _ = rand.Read(parent[:])
	parentID := binary.BigEndian.Uint64(parent[:])
	traceHex := w.traceIDHex
	traceID := w.traceIDUint
	if traceHex == "" {
		var trace [16]byte
		_, _ = rand.Read(trace[:])
		traceHex = hex.EncodeToString(trace[:])
		traceID = binary.BigEndian.Uint64(trace[8:])
	}
	return map[string]string{
		"traceparent":                 "00-" + traceHex + "-" + fmt.Sprintf("%016x", parentID) + "-01",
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
	attempts := 1
	if method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions {
		attempts = 3
	}
	for attempt := 0; attempt < attempts; attempt++ {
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
			if attempt < attempts-1 {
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

func (w *worker) navigateHeadersFor(target, referer string, userInitiated bool) map[string]string {
	headers := w.navigateHeaders(referer)
	headers["Sec-Fetch-Site"] = secFetchSite(target, referer)
	if !userInitiated {
		delete(headers, "Sec-Fetch-User")
	}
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
		"Accept-Language": w.hw.AcceptLanguage, "Upgrade-Insecure-Requests": "1",
		"User-Agent": w.hw.UserAgent, "sec-ch-ua": w.hw.SecCHUA,
		"sec-ch-ua-arch": quotedHeader(w.hw.SecCHUAArch), "sec-ch-ua-bitness": `"64"`,
		"sec-ch-ua-full-version-list": w.hw.SecCHUAFullVersionList, "sec-ch-ua-mobile": "?0",
		"sec-ch-ua-model": `""`, "sec-ch-ua-platform": quotedHeader(w.hw.SecCHUAPlatform), "sec-ch-ua-platform-version": quotedHeader(w.hw.SecCHUAPlatformVersion),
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
		"Accept": "application/json", "Accept-Language": w.hw.AcceptLanguage, "Content-Type": "application/json",
		"Origin": registerAuthBase, "priority": "u=1, i", "User-Agent": w.hw.UserAgent,
		"x-access-flow-invocation-id": newRegisterUUID(), "x-openai-document-navigation-id": w.docNavID,
		"sec-ch-ua": w.hw.SecCHUA, "sec-ch-ua-arch": quotedHeader(w.hw.SecCHUAArch), "sec-ch-ua-bitness": `"64"`,
		"sec-ch-ua-full-version-list": w.hw.SecCHUAFullVersionList, "sec-ch-ua-mobile": "?0",
		"sec-ch-ua-model": `""`, "sec-ch-ua-platform": quotedHeader(w.hw.SecCHUAPlatform), "sec-ch-ua-platform-version": quotedHeader(w.hw.SecCHUAPlatformVersion),
		"sec-fetch-dest": "empty", "sec-fetch-mode": "cors", "sec-fetch-site": "same-origin",
	}
	for key, value := range w.registerTraceHeaders() {
		headers[key] = value
	}
	if referer != "" {
		headers["Referer"] = referer
	}
	return headers
}

func stepURL(payload map[string]any) (string, error) {
	for _, key := range []string{"continue_url", "external_url", "url"} {
		if value := cleanString(payload[key]); value != "" {
			return normalizeAuthURL(value)
		}
	}
	page, _ := payload["page"].(map[string]any)
	if page == nil {
		return "", nil
	}
	for _, key := range []string{"continue_url", "external_url", "url"} {
		if value := cleanString(page[key]); value != "" {
			return normalizeAuthURL(value)
		}
	}
	if cleanString(page["type"]) == "external_url" {
		if body, ok := page["payload"].(map[string]any); ok {
			for _, key := range []string{"continue_url", "external_url", "url"} {
				if value := cleanString(body[key]); value != "" {
					return normalizeAuthURL(value)
				}
			}
		}
	}
	return "", nil
}

// normalizeAuthURL restricts auth responses and redirects to the two HTTPS
// origins used by the registration flow, matching the latest reference client.
func normalizeAuthURL(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if strings.ContainsAny(value, "\r\n\\") {
		return "", errors.New("认证响应包含无效的跳转 URL")
	}
	base, _ := url.Parse(registerAuthBase + "/")
	parsed, err := url.Parse(value)
	if err != nil {
		return "", fmt.Errorf("认证响应包含无效的跳转 URL: %w", err)
	}
	if !parsed.IsAbs() {
		parsed = base.ResolveReference(parsed)
	}
	host := strings.ToLower(parsed.Hostname())
	platformCallback := host == "platform.openai.com" && strings.TrimSuffix(parsed.Path, "/") == "/auth/callback"
	if parsed.Scheme != "https" || (host != "auth.openai.com" && host != "chatgpt.com" && !platformCallback) || parsed.User != nil || (parsed.Port() != "" && parsed.Port() != "443") {
		return "", fmt.Errorf("认证响应包含非预期的跳转域名: %s", parsed.Host)
	}
	return parsed.String(), nil
}

func resolveAuthURL(base, ref string) (string, error) {
	if strings.TrimSpace(ref) == "" {
		return "", errors.New("认证响应缺少跳转 URL")
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	refURL, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return "", err
	}
	return normalizeAuthURL(baseURL.ResolveReference(refURL).String())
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

type alreadyRegisteredError struct {
	message     string
	redirectURL string
}

func (e *alreadyRegisteredError) Error() string { return e.message }

func errorRedirectURL(payload map[string]any) string {
	if errObj, ok := payload["error"].(map[string]any); ok {
		if value := cleanString(errObj["redirect_uri"]); value != "" {
			return value
		}
	}
	return cleanString(payload["redirect_uri"])
}

func isLoginRedirectURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	path := strings.ToLower(strings.TrimSuffix(parsed.Path, "/"))
	if strings.HasPrefix(path, "/auth/login_with") {
		return true
	}
	if host == "chatgpt.com" && strings.HasPrefix(path, "/auth/login") {
		return true
	}
	if host == "auth.openai.com" && (path == "/log-in" || path == "/log-in/password" || path == "/log-in-or-create-account") {
		return true
	}
	return false
}

type registrationDisallowedError struct{ message string }

func (e *registrationDisallowedError) Error() string { return e.message }

type otpInvalidError struct{ message string }

func (e *otpInvalidError) Error() string { return e.message }

func hasErrorValue(value any) bool {
	if value == nil {
		return false
	}
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v) != ""
	case map[string]any:
		return len(v) > 0
	case bool:
		return v
	default:
		return true
	}
}

func responseErrorCode(payload map[string]any) string {
	if errObj, ok := payload["error"].(map[string]any); ok {
		if code := cleanString(errObj["code"]); code != "" {
			return code
		}
	}
	if code := cleanString(payload["code"]); code != "" {
		return code
	}
	return cleanString(payload["error_code"])
}

func isInvalidOTPCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "wrong_email_otp_code", "invalid_email_otp_code", "expired_email_otp_code", "email_otp_expired", "otp_expired", "invalid_otp", "invalid_code", "incorrect_code", "expired_code":
		return true
	}
	return false
}

func isOTPTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	low := strings.ToLower(err.Error())
	for _, marker := range []string{"timeout", "timed out", "超时", "未收到发往", "未收到验证码"} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}

func looksLikeInvalidOTP(message string) bool {
	low := strings.ToLower(message)
	for _, marker := range []string{"invalid code", "incorrect code", "expired code", "invalid otp", "expired otp", "验证码", "認証コード", "確認コード", "コード"} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}

type accountUnusableError struct {
	Code string
}

func (e *accountUnusableError) Error() string {
	if e.Code != "" {
		return "账号已废弃或封禁: " + e.Code
	}
	return "账号已废弃或封禁"
}

func accountUnusableCode(payload map[string]any) string {
	code := strings.ToLower(strings.TrimSpace(responseErrorCode(payload)))
	switch code {
	case "account_deactivated", "account_deleted", "account_banned":
		return code
	}
	text := strings.ToLower(responseError(payload))
	for _, marker := range []string{"account_deactivated", "account_deleted", "account_banned", "account deactivated", "account deleted", "account banned", "your account has been deactivated", "your account was deactivated", "账号已停用", "账号已禁用", "账号已删除", "账户已停用", "账户已禁用", "账户已删除"} {
		if strings.Contains(text, marker) {
			if strings.Contains(marker, "delete") || strings.Contains(marker, "删除") {
				return "account_deleted"
			}
			if strings.Contains(marker, "ban") || strings.Contains(marker, "封") {
				return "account_banned"
			}
			return "account_deactivated"
		}
	}
	return ""
}

func authResponseError(payload map[string]any, step string) error {
	if code := accountUnusableCode(payload); code != "" {
		return &accountUnusableError{Code: code}
	}
	if body := cleanString(payload["body"]); body != "" {
		return fmt.Errorf("%s returned non-JSON response: %s", step, summarizeBody(body))
	}
	if errValue, ok := payload["error"]; ok && hasErrorValue(errValue) {
		code := responseErrorCode(payload)
		if message := responseError(payload); message != "" {
			return fmt.Errorf("%s returned business failure: %s", step, message)
		}
		if code != "" {
			return fmt.Errorf("%s returned business failure: %s", step, code)
		}
		return fmt.Errorf("%s returned business failure", step)
	}
	if success, ok := payload["success"].(bool); ok && !success {
		if code := responseErrorCode(payload); code != "" {
			return fmt.Errorf("%s returned business failure: %s", step, code)
		}
		return fmt.Errorf("%s returned business failure: success=false", step)
	}
	return nil
}

func responseError(payload map[string]any) string {
	// Keep the upstream response intact so task logs show the original error
	// payload instead of a lossy code/message summary. Truncate only to bound
	// log size.
	if body := cleanString(payload["body"]); body != "" {
		return summarizeBody(body)
	}
	if len(payload) == 0 {
		return ""
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return summarizeBody(string(raw))
}

func summarizeBody(body string) string {
	body = strings.TrimSpace(body)
	if len(body) > 4000 {
		body = body[:4000] + "…(truncated)"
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
	now := time.Now().UTC()
	oldest := now.AddDate(-65, 0, 0)
	youngest := now.AddDate(-18, 0, 0)
	spanDays := int64(youngest.Sub(oldest).Hours() / 24)
	days := mustRand(spanDays + 1)
	return oldest.AddDate(0, 0, int(days)).Format("2006-01-02")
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
