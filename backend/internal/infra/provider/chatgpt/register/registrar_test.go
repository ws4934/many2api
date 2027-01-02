package register

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
	"testing"
)

type mockRoundTripper struct {
	mu                 sync.Mutex
	flows              []string
	bodies             map[string]string
	invalidOTPOnce     bool
	otpValidations     int
	resendCalls        int
	existingLogin      bool
	passwordlessCalls  int
	loginContinueCalls int
	directOTPSend      bool
	passwordlessLogin  bool
	platformOAuth      bool
	existingRegister   bool
}

func (m *mockRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bodies == nil {
		m.bodies = map[string]string{}
	}
	if body != nil {
		m.bodies[req.URL.Path] = string(body)
	}
	header := http.Header{}
	status := http.StatusOK
	response := `{}`
	switch {
	case req.URL.Host == "chatgpt.com" && req.URL.Path == "/auth/login":
		response = `<html></html>`
	case req.URL.Host == "chatgpt.com" && req.URL.Path == "/api/auth/providers":
		response = `{}`
	case req.URL.Host == "sentinel.openai.com" && req.URL.Path == "/backend-api/sentinel/frame.html":
		response = `<html></html>`
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/create-account/password":
		if m.existingLogin {
			status = http.StatusFound
			header.Set("Location", "https://auth.openai.com/log-in/password")
			response = ``
		} else {
			response = `<html></html>`
		}
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/log-in/password":
		response = `<html></html>`
	case req.URL.Host == "sentinel.openai.com" && req.URL.Path == "/backend-api/sentinel/req":
		var input map[string]string
		_ = json.Unmarshal(body, &input)
		m.flows = append(m.flows, input["flow"])
		response = `{"token":"challenge-token","proofofwork":{"required":false},"turnstile":{"required":false}}`
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/api/accounts/authorize":
		if m.platformOAuth && req.URL.Query().Get("max_age") == "" && req.URL.Query().Get("redirect_uri") == registerPlatformOAuthRedirect {
			status = http.StatusFound
			header.Set("Location", registerPlatformOAuthRedirect+"?code=platform-code&state="+req.URL.Query().Get("state"))
			response = ``
		} else if m.passwordlessLogin {
			status = http.StatusFound
			header.Set("Location", "https://auth.openai.com/email-verification")
			response = ``
		} else {
			response = `<html></html>`
		}
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/api/accounts/user/register":
		if m.existingRegister {
			status = http.StatusBadRequest
			response = `{"error":{"code":"invalid_auth_step","message":"Invalid authorization step.","redirect_uri":"https://chatgpt.com/auth/login_with?callback_path=/"}}`
		} else {
			response = `{"continue_url":"https://auth.openai.com/api/accounts/email-otp/send"}`
		}
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/api/accounts/email-otp/send":
		if m.directOTPSend {
			response = `{"page":{"type":"email_otp_verification"}}`
		} else {
			status = http.StatusFound
			header.Set("Location", "https://auth.openai.com/email-verification")
			response = ``
		}
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/email-verification":
		response = `<html></html>`
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/api/accounts/email-otp/validate":
		m.otpValidations++
		if m.invalidOTPOnce && m.otpValidations == 1 {
			status = http.StatusBadRequest
			response = `{"error":{"code":"wrong_email_otp_code"}}`
		} else if m.existingLogin || m.existingRegister {
			response = `{"continue_url":"https://chatgpt.com/api/auth/callback/openai?code=existing"}`
		} else {
			response = `{"continue_url":"https://auth.openai.com/about-you"}`
		}
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/api/accounts/passwordless/send-otp":
		m.passwordlessCalls++
		response = `{}`
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/api/accounts/authorize/continue":
		m.loginContinueCalls++
		response = `{"continue_url":"https://auth.openai.com/log-in/password"}`
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/api/accounts/email-otp/resend":
		m.resendCalls++
		response = `{}`
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/about-you":
		response = `<html></html>`
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/oauth/token":
		response = `{"access_token":"platform-AT","refresh_token":"platform-RT","id_token":"platform-ID","expires_in":3600}`
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/api/accounts/create_account":
		response = `{"continue_url":"https://auth.openai.com/sign-in-with-chatgpt/codex/consent"}`
	case req.URL.Host == "auth.openai.com" && req.URL.Path == "/sign-in-with-chatgpt/codex/consent":
		status = http.StatusFound
		header.Set("Location", "https://chatgpt.com/api/auth/callback/openai?code=test-code")
		response = ``
	case req.URL.Host == "chatgpt.com" && req.URL.Path == "/api/auth/callback/openai":
		header.Set("Set-Cookie", "__Secure-next-auth.session-token=session-cookie; Path=/; Secure; HttpOnly")
		response = `<html></html>`
	case req.URL.Host == "chatgpt.com" && req.URL.Path == "/api/auth/session":
		response = `{"accessToken":"header.payload.signature","sessionToken":"session-cookie","user":{"id":"user-1","email":"test@example.com"},"account":{"id":"account-1","planType":"free"},"expires":"2099-01-01T00:00:00Z"}`
	default:
		status = http.StatusNotFound
		response = `{"error":{"code":"not_found","message":"unexpected request"}}`
	}
	header.Set("Content-Type", "application/json")
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: header, Body: io.NopCloser(strings.NewReader(response)), Request: req}, nil
}

func TestRegisterProtocolFlow(t *testing.T) {
	transport := &mockRoundTripper{}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: transport, Jar: jar}
	var steps []string
	result, err := NewRegistrar().Register(context.Background(), Options{
		Email: "test@example.com", Password: "Password123!", FirstName: "Test", LastName: "User", BirthDate: "1990-01-01",
		DeviceID: "device-123", Client: client,
		OnStep:  func(step string) { steps = append(steps, step) },
		WaitOTP: func(context.Context, int) (string, error) { return "123456", nil },
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if result.AccessToken != "header.payload.signature" || result.UserID != "user-1" || result.Plan != "free" {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.SessionJSON["sessionToken"] != "session-cookie" {
		t.Fatalf("sessionToken missing: %+v", result.SessionJSON)
	}
	wantFlows := []string{"email_otp_validate", "username_password_create", "authorize_continue", "email_otp_validate", "oauth_create_account"}
	if len(transport.flows) != len(wantFlows) {
		t.Fatalf("unexpected sentinel flows: %v", transport.flows)
	}
	for i, flow := range wantFlows {
		if transport.flows[i] != flow {
			t.Fatalf("sentinel flow %d = %q, want %q (all=%v)", i, transport.flows[i], flow, transport.flows)
		}
	}
	if !strings.Contains(transport.bodies["/api/accounts/user/register"], `"username":"test@example.com"`) {
		t.Fatalf("register body missing username: %s", transport.bodies["/api/accounts/user/register"])
	}
	if !strings.Contains(transport.bodies["/api/accounts/create_account"], `"name":"Test User"`) {
		t.Fatalf("create account body missing name: %s", transport.bodies["/api/accounts/create_account"])
	}
	if len(steps) == 0 {
		t.Fatal("expected progress steps")
	}
}

func TestStepURLSupportsNestedExternalURL(t *testing.T) {
	payload := map[string]any{
		"page": map[string]any{
			"type": "external_url",
			"payload": map[string]any{
				"continue_url": "https://auth.openai.com/authorize/continue?foo=1",
			},
		},
	}
	if got, err := stepURL(payload); err != nil || got != "https://auth.openai.com/authorize/continue?foo=1" {
		t.Fatalf("stepURL = %q, err=%v", got, err)
	}
	if got, err := stepURL(map[string]any{"page": map[string]any{"type": "about_you"}}); err != nil || got != "" {
		t.Fatalf("stepURL without URL = %q, err=%v", got, err)
	}
}

func TestWorkspaceIDFromHTML(t *testing.T) {
	w := &worker{}
	if got := w.workspaceID(`{"workspace_id":"ws-html-1"}`, "https://auth.openai.com/workspace"); got != "ws-html-1" {
		t.Fatalf("workspaceID from HTML = %q", got)
	}
	if got := w.workspaceID(`{"workspaces":[{"id":"ws-html-2"}]}`, "https://auth.openai.com/workspace"); got != "ws-html-2" {
		t.Fatalf("workspaceID from workspaces HTML = %q", got)
	}
	if got := w.workspaceID("", "https://auth.openai.com/workspace?workspace_id=ws-query"); got != "ws-query" {
		t.Fatalf("workspaceID from query = %q", got)
	}
}

func TestRegisterRetriesInvalidOTPAndResends(t *testing.T) {
	transport := &mockRoundTripper{invalidOTPOnce: true}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: transport, Jar: jar}
	attempts := 0
	result, err := NewRegistrar().Register(context.Background(), Options{
		Email: "test@example.com", Password: "Password123!", FirstName: "Test", LastName: "User", BirthDate: "1990-01-01",
		DeviceID: "device-123", Client: client,
		WaitOTP: func(context.Context, int) (string, error) {
			attempts++
			if attempts == 1 {
				return "111111", nil
			}
			return "222222", nil
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if result.AccessToken == "" {
		t.Fatal("missing access token after OTP retry")
	}
	if transport.otpValidations != 2 || transport.resendCalls != 1 || attempts != 2 {
		t.Fatalf("otpValidations=%d resendCalls=%d attempts=%d", transport.otpValidations, transport.resendCalls, attempts)
	}
}

func TestNormalizeAuthURLRejectsUnexpectedOrigins(t *testing.T) {
	if _, err := normalizeAuthURL("https://evil.example/callback"); err == nil {
		t.Fatal("expected unexpected origin to be rejected")
	}
	if _, err := normalizeAuthURL("http://auth.openai.com/create-account/password"); err == nil {
		t.Fatal("expected http origin to be rejected")
	}
	if got, err := normalizeAuthURL("/about-you"); err != nil || got != "https://auth.openai.com/about-you" {
		t.Fatalf("relative URL = %q, err=%v", got, err)
	}
	if got, err := normalizeAuthURL("https://chatgpt.com/api/auth/callback/openai?code=x"); err != nil || got != "https://chatgpt.com/api/auth/callback/openai?code=x" {
		t.Fatalf("callback URL = %q, err=%v", got, err)
	}
}

func TestRegisterExistingEmailRequiresLoginSwitch(t *testing.T) {
	transport := &mockRoundTripper{existingLogin: true}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: transport, Jar: jar}
	_, err := NewRegistrar().Register(context.Background(), Options{
		Email: "test@example.com", Password: "Password123!", DeviceID: "device-123", Client: client,
		WaitOTP: func(context.Context, int) (string, error) { return "123456", nil },
	})
	if err == nil || !strings.Contains(err.Error(), "已注册") {
		t.Fatalf("expected already-registered error, got %v", err)
	}
	if transport.passwordlessCalls != 0 {
		t.Fatalf("passwordless should not be called when login switch is off")
	}
}

func TestRegisterReportsCommittedEmail(t *testing.T) {
	for name, tc := range map[string]struct {
		transport http.RoundTripper
		want      bool
	}{
		"registered":         {&mockRoundTripper{}, true},
		"already registered": {&mockRoundTripper{existingLogin: true}, true},
		"passwordless":       {&mockRoundTripper{passwordlessLogin: true}, true},
		"unreachable": {roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("offline")
		}), false},
	} {
		t.Run(name, func(t *testing.T) {
			jar, _ := cookiejar.New(nil)
			committed := false
			_, err := NewRegistrar().Register(t.Context(), Options{
				Email: "test@example.com", Password: "Password123!", DeviceID: "device-123", Client: &http.Client{Transport: tc.transport, Jar: jar},
				WaitOTP:          func(context.Context, int) (string, error) { return "123456", nil },
				OnEmailCommitted: func() { committed = true },
			})
			if committed != tc.want {
				t.Fatalf("committed = %v, want %v (err=%v)", committed, tc.want, err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRegisterExistingEmailLogsInWithOTP(t *testing.T) {
	transport := &mockRoundTripper{existingLogin: true}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: transport, Jar: jar}
	result, err := NewRegistrar().Register(context.Background(), Options{
		Email: "test@example.com", Password: "Password123!", DeviceID: "device-123", Client: client, LoginExisting: true,
		WaitOTP: func(context.Context, int) (string, error) { return "123456", nil },
	})
	if err != nil {
		t.Fatalf("Register existing login: %v", err)
	}
	if !result.LoggedInExisting || result.AccessToken == "" {
		t.Fatalf("expected logged-in existing result, got %+v", result)
	}
	if transport.passwordlessCalls != 1 {
		t.Fatalf("passwordlessCalls = %d, want 1", transport.passwordlessCalls)
	}
	if transport.otpValidations != 1 {
		t.Fatalf("otpValidations = %d, want 1", transport.otpValidations)
	}
}

func TestLandingKindFromURL(t *testing.T) {
	cases := map[string]string{
		"https://auth.openai.com/log-in/password":         "login_password",
		"https://auth.openai.com/log-in":                  "login",
		"https://auth.openai.com/create-account/password": "new",
		"https://auth.openai.com/email-verification":      "new",
		"https://auth.openai.com/about-you":               "about_you",
		"https://auth.openai.com/mfa-challenge/abc":       "mfa_challenge",
		"https://auth.openai.com/add-phone":               "add_phone",
		"https://chatgpt.com/api/auth/callback/openai":    "external_url",
		"https://auth.openai.com/workspace":               "external_url",
		"https://evil.example/log-in/password":            "unknown",
	}
	for raw, want := range cases {
		if got := landingKindFromURL(raw); got != want {
			t.Fatalf("landingKindFromURL(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestAccountUnusableErrorClassification(t *testing.T) {
	payload := map[string]any{"error": map[string]any{"code": "account_banned", "message": "account banned"}}
	if got := accountUnusableCode(payload); got != "account_banned" {
		t.Fatalf("accountUnusableCode = %q", got)
	}
	err := authResponseError(payload, "test")
	var unusable *accountUnusableError
	if !errors.As(err, &unusable) || unusable.Code != "account_banned" {
		t.Fatalf("authResponseError = %v", err)
	}
}

func TestRegisterAcceptsDirectOTPSendNavigation(t *testing.T) {
	transport := &mockRoundTripper{directOTPSend: true}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: transport, Jar: jar}
	result, err := NewRegistrar().Register(context.Background(), Options{
		Email: "test@example.com", Password: "Password123!", FirstName: "Test", LastName: "User", BirthDate: "1990-01-01",
		DeviceID: "device-123", Client: client,
		WaitOTP: func(context.Context, int) (string, error) { return "123456", nil },
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if result.AccessToken == "" {
		t.Fatal("missing access token")
	}
}

func TestRegisterLoginOnlyRejectsNewAccountFlow(t *testing.T) {
	transport := &mockRoundTripper{}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: transport, Jar: jar}
	_, err := NewRegistrar().Register(context.Background(), Options{
		Email: "test@example.com", Password: "Password123!", DeviceID: "device-123", Client: client,
		LoginExisting: true, LoginOnly: true,
		WaitOTP: func(context.Context, int) (string, error) { return "123456", nil },
	})
	if err == nil || !strings.Contains(err.Error(), "无法重新登录") {
		t.Fatalf("expected login-only rejection, got %v", err)
	}
	if transport.bodies["/api/accounts/user/register"] != "" {
		t.Fatalf("login-only must not register a new account: %s", transport.bodies["/api/accounts/user/register"])
	}
}

func TestRegisterLoginOnlyExistingEmailLogsInWithOTP(t *testing.T) {
	transport := &mockRoundTripper{existingLogin: true}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: transport, Jar: jar}
	result, err := NewRegistrar().Register(context.Background(), Options{
		Email: "test@example.com", Password: "Password123!", DeviceID: "device-123", Client: client,
		LoginExisting: true, LoginOnly: true,
		WaitOTP: func(context.Context, int) (string, error) { return "123456", nil },
	})
	if err != nil {
		t.Fatalf("login-only existing login: %v", err)
	}
	if !result.LoggedInExisting || result.AccessToken == "" {
		t.Fatalf("expected existing login result, got %+v", result)
	}
	if transport.passwordlessCalls != 1 {
		t.Fatalf("passwordlessCalls = %d, want 1", transport.passwordlessCalls)
	}
}

func TestRegisterLoginOnlyPasswordlessLandingLogsIn(t *testing.T) {
	transport := &mockRoundTripper{existingLogin: true, passwordlessLogin: true}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: transport, Jar: jar}
	result, err := NewRegistrar().Register(context.Background(), Options{
		Email: "test@example.com", Password: "Password123!", DeviceID: "device-123", Client: client,
		LoginExisting: true, LoginOnly: true,
		WaitOTP: func(context.Context, int) (string, error) { return "123456", nil },
	})
	if err != nil {
		t.Fatalf("passwordless login-only: %v", err)
	}
	if !result.LoggedInExisting || result.AccessToken == "" {
		t.Fatalf("expected existing login result, got %+v", result)
	}
	if transport.passwordlessCalls != 1 {
		t.Fatalf("passwordlessCalls = %d, want 1", transport.passwordlessCalls)
	}
	if transport.bodies["/api/accounts/user/register"] != "" {
		t.Fatalf("login-only must not register: %s", transport.bodies["/api/accounts/user/register"])
	}
}

func TestRegisterCompletesPlatformOAuth(t *testing.T) {
	transport := &mockRoundTripper{platformOAuth: true}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: transport, Jar: jar}
	result, err := NewRegistrar().Register(context.Background(), Options{
		Email: "test@example.com", Password: "Password123!", FirstName: "Test", LastName: "User", BirthDate: "1990-01-01",
		DeviceID: "device-123", Client: client,
		WaitOTP: func(context.Context, int) (string, error) { return "123456", nil },
	})
	if err != nil {
		t.Fatalf("Register with Platform OAuth: %v", err)
	}
	if result.PlatformOAuth == nil || result.PlatformOAuth.AccessToken != "platform-AT" || result.PlatformOAuth.RefreshToken != "platform-RT" || result.PlatformOAuth.IDToken != "platform-ID" || result.PlatformOAuth.ExpiresAt.IsZero() {
		t.Fatalf("platform OAuth = %+v error=%q", result.PlatformOAuth, result.PlatformOAuthError)
	}
	if result.PlatformOAuthError != "" {
		t.Fatalf("unexpected Platform OAuth error: %s", result.PlatformOAuthError)
	}
	if !strings.Contains(transport.bodies["/oauth/token"], `"grant_type":"authorization_code"`) || !strings.Contains(transport.bodies["/oauth/token"], `"code_verifier"`) {
		t.Fatalf("token exchange body = %s", transport.bodies["/oauth/token"])
	}
}

func TestRegisterFallsBackToWebSessionWhenPlatformOAuthUnavailable(t *testing.T) {
	transport := &mockRoundTripper{}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: transport, Jar: jar}
	result, err := NewRegistrar().Register(context.Background(), Options{
		Email: "test@example.com", Password: "Password123!", FirstName: "Test", LastName: "User", BirthDate: "1990-01-01",
		DeviceID: "device-123", Client: client,
		WaitOTP: func(context.Context, int) (string, error) { return "123456", nil },
	})
	if err != nil {
		t.Fatalf("Register fallback: %v", err)
	}
	if result.PlatformOAuth != nil || result.PlatformOAuthError == "" {
		t.Fatalf("expected fallback: oauth=%+v err=%q", result.PlatformOAuth, result.PlatformOAuthError)
	}
	if result.AccessToken == "" || result.SessionJSON["sessionToken"] != "session-cookie" {
		t.Fatalf("web session fallback missing: %+v", result)
	}
}

func TestRegisterExistingEmailFromUserRegisterRequiresLoginSwitch(t *testing.T) {
	transport := &mockRoundTripper{existingRegister: true}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: transport, Jar: jar}
	_, err := NewRegistrar().Register(context.Background(), Options{
		Email: "test@example.com", Password: "Password123!", DeviceID: "device-123", Client: client,
		WaitOTP: func(context.Context, int) (string, error) { return "123456", nil },
	})
	if err == nil || !strings.Contains(err.Error(), "该邮箱已注册") {
		t.Fatalf("expected already-registered error, got %v", err)
	}
	if transport.passwordlessCalls != 0 || transport.otpValidations != 0 {
		t.Fatalf("existing login should not start with switch off: passwordless=%d otp=%d", transport.passwordlessCalls, transport.otpValidations)
	}
}

func TestRegisterExistingEmailFromUserRegisterLogsInWithOTP(t *testing.T) {
	transport := &mockRoundTripper{existingRegister: true}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: transport, Jar: jar}
	result, err := NewRegistrar().Register(context.Background(), Options{
		Email: "test@example.com", Password: "Password123!", DeviceID: "device-123", Client: client, LoginExisting: true,
		WaitOTP: func(context.Context, int) (string, error) { return "123456", nil },
	})
	if err != nil {
		t.Fatalf("Register existing account from user/register redirect: %v", err)
	}
	if !result.LoggedInExisting || result.AccessToken == "" {
		t.Fatalf("expected existing login result, got %+v", result)
	}
	if transport.passwordlessCalls != 1 || transport.otpValidations != 1 {
		t.Fatalf("passwordlessCalls=%d otpValidations=%d, want 1/1", transport.passwordlessCalls, transport.otpValidations)
	}
}
