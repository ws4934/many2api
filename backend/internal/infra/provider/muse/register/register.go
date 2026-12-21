package register

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
)

const defaultTOSVersion = "ntm_create_account:default_v1_meta_account_v3+docs_v2"

var ErrTaskProxy = regErr(http.StatusBadGateway, "muse_proxy_failed", "通过所选代理请求 Muse 失败，请检查代理并核对邮箱和账号状态", false)

type RegisterConfig struct {
	SiteURL           string
	BootstrapURL      string
	AccountsCenterURL string
	ChromeVersion     string
	Lang              string
	Region            string
	Timeout           time.Duration
	// FalcoEnabled/CaaEnabled opt into optional muse.ai behavior/funnel telemetry.
	FalcoEnabled bool
	CaaEnabled   bool
}

// Registrar uses the same Chrome identity and route throughout each HTTP session.
type Registrar struct {
	egress            *infraegress.Manager
	cfg               RegisterConfig
	siteURL           string
	bootstrapURL      string
	accountsCenterURL string
	// cookieHost overrides request host for cookie matching (tests only).
	cookieHost string
}

func NewRegistrar(egress *infraegress.Manager, cfg RegisterConfig) *Registrar {
	if strings.TrimSpace(cfg.SiteURL) == "" {
		cfg.SiteURL = "https://muse.ai"
	}
	if strings.TrimSpace(cfg.BootstrapURL) == "" {
		cfg.BootstrapURL = "https://auth.meta.com/hatch/session/bootstrap/"
	}
	if strings.TrimSpace(cfg.ChromeVersion) == "" {
		cfg.ChromeVersion = defaultChromeVersion
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	return &Registrar{
		egress: egress, cfg: cfg,
		siteURL:           strings.TrimRight(strings.TrimSpace(cfg.SiteURL), "/"),
		bootstrapURL:      strings.TrimSpace(cfg.BootstrapURL),
		accountsCenterURL: cmp.Or(strings.TrimRight(cfg.AccountsCenterURL, "/"), accountsCenterBase),
	}
}

// TaskProxy is a snapshot, not a node binding. The zero value means direct.
type TaskProxy struct {
	GroupID           string `json:"groupId,omitempty"`
	GroupName         string `json:"groupName,omitempty"`
	EncryptedProxyURL string `json:"encryptedProxyURL,omitempty"`
}

// RegistrationState is the encrypted state persisted between registration API calls.
type RegistrationState struct {
	Progress   func(string) `json:"-"`
	Checkpoint string       `json:"-"`
	// Captured during confirmation, never inferred from a later login or rebind.
	Outcome            accountdomain.MuseOutcome `json:"-"`
	waitlistCleared    bool
	OTPSendAttempted   bool                 `json:"-"`
	ID                 string               `json:"id"`
	Email              string               `json:"email,omitempty"`
	Mailbox            string               `json:"mailbox,omitempty"`
	EmailProvider      string               `json:"emailProvider,omitempty"`
	IdentityKey        string               `json:"identityKey"`
	Lang               string               `json:"lang,omitempty"`
	Region             string               `json:"region,omitempty"`
	EgressAffinity     string               `json:"egressAffinity"`
	EgressNodeID       uint64               `json:"egressNodeId,omitempty"`
	TaskProxy          *TaskProxy           `json:"taskProxy,omitempty"` // nil for account operations
	CSRFToken          string               `json:"csrf,omitempty"`
	WaterfallID        string               `json:"waterfallId,omitempty"`
	Cookies            []cookie             `json:"cookies,omitempty"`
	TOSContentVersion  string               `json:"tosContentVersion,omitempty"`
	FrlAccessToken     string               `json:"frlAccessToken,omitempty"`
	FrlAccountID       string               `json:"frlAccountId,omitempty"`
	DisclosureText     string               `json:"disclosureText,omitempty"`
	DisclosureVersion  string               `json:"disclosureVersion,omitempty"`
	Flow               string               `json:"flow,omitempty"`
	HasMuseAccount     bool                 `json:"hasMuseAccount,omitempty"`
	Existing           bool                 `json:"existing,omitempty"`
	VMID               string               `json:"vmId,omitempty"`
	VMName             string               `json:"vmName,omitempty"`
	VMEndpoint         string               `json:"vmEndpoint,omitempty"`
	InviteCode         string               `json:"inviteCode,omitempty"`
	OwnInviteCode      string               `json:"ownInviteCode,omitempty"`
	OwnInviteMaxUses   int                  `json:"ownInviteMaxUses,omitempty"`
	OwnInviteUseCount  int                  `json:"ownInviteUseCount,omitempty"`
	OwnInviteRemaining int                  `json:"ownInviteRemaining,omitempty"`
	ACS                *AccountsCenterState `json:"acs,omitempty"`
	FalcoUser          map[string]any       `json:"falcoUser,omitempty"`
	// RebindAccountID makes rebind requests reuse the existing account's egress affinity.
	RebindAccountID uint64 `json:"rebindAccountId,omitempty"`
}

func (reg *RegistrationState) step(code string) {
	if reg.Progress != nil {
		reg.Progress(code)
	}
}

type RegisterStartResult struct {
	Flow               string `json:"flow"`
	HasMuseAccount     bool   `json:"hasMuseAccount"`
	RegistrationState  string `json:"registrationState"`
	SavedAccountsCount int    `json:"savedAccountsCount"`
}

type RegistrationProfile struct {
	FirstName   string `json:"firstName,omitempty"`
	LastName    string `json:"lastName,omitempty"`
	DateOfBirth string `json:"dateOfBirth,omitempty"`
}

type InviteAttempt struct {
	Code   string `json:"code"`
	OK     bool   `json:"ok"`
	Reason string `json:"reason"`
}

type RegistrationResult struct {
	Existing           bool            `json:"existing"`
	Email              string          `json:"email"`
	FrlAccountID       string          `json:"frlAccountId"`
	VMID               string          `json:"vmId"`
	VMName             string          `json:"vmName"`
	VMEndpoint         string          `json:"vmEndpoint"`
	InviteCode         string          `json:"inviteCode,omitempty"`
	OwnInviteCode      string          `json:"ownInviteCode,omitempty"`
	OwnInviteMaxUses   int             `json:"ownInviteMaxUses,omitempty"`
	OwnInviteUseCount  int             `json:"ownInviteUseCount,omitempty"`
	OwnInviteRemaining int             `json:"ownInviteRemaining,omitempty"`
	InviteTried        []InviteAttempt `json:"inviteTried,omitempty"`
	Cookies            []cookie        `json:"cookies"`
	IdentityKey        string          `json:"identityKey"`
	EgressNodeID       uint64          `json:"egressNodeId,omitempty"`
	ExpiresAt          time.Time       `json:"expiresAt"`
	HatchSess          string          `json:"hatchSess,omitempty"`
	FrlAccessToken     string          `json:"frlAccessToken,omitempty"`
	MetaCookies        []cookie        `json:"metaCookies,omitempty"`
}

// MetaCookiesJSON returns the Meta-domain cookies (auth.meta.com etc.) that
// can be reused by Accounts Center rebind without a frl token.
func (r *RegistrationResult) MetaCookiesJSON() string {
	if r == nil {
		return ""
	}
	data, _ := json.Marshal(metaCookies(r.MetaCookies))
	return string(data)
}

// MetaCookiesJSON returns the Meta-domain cookies currently held in state.
func MetaCookiesJSON(reg *RegistrationState) string {
	if reg == nil {
		return ""
	}
	data, _ := json.Marshal(metaCookies(reg.Cookies))
	return string(data)
}

// RegistrationError is a stable registration failure classification.
type RegistrationError struct {
	Status    int
	Code      string
	Message   string
	Permanent bool
}

func (e *RegistrationError) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

func regErr(status int, code, message string, permanent bool) *RegistrationError {
	return &RegistrationError{Status: status, Code: code, Message: message, Permanent: permanent}
}

func (r *Registrar) chromeVersion() string {
	if strings.TrimSpace(r.cfg.ChromeVersion) != "" {
		return r.cfg.ChromeVersion
	}
	return defaultChromeVersion
}

func (r *Registrar) lang(reg *RegistrationState) string {
	if strings.TrimSpace(reg.Lang) != "" {
		return strings.TrimSpace(reg.Lang)
	}
	if strings.TrimSpace(r.cfg.Lang) != "" {
		return strings.TrimSpace(r.cfg.Lang)
	}
	return "en-SG"
}

func (r *Registrar) region(reg *RegistrationState) string {
	if strings.TrimSpace(reg.Region) != "" {
		return strings.TrimSpace(reg.Region)
	}
	return strings.TrimSpace(r.cfg.Region)
}

func (r *Registrar) NewRegistration(sessionID, identityKey, lang, region string, proxy TaskProxy) *RegistrationState {
	state := r.newState(sessionID, identityKey, lang, region, 0)
	state.TaskProxy = &proxy
	return state
}

func (r *Registrar) newState(sessionID, identityKey, lang, region string, egressNodeID uint64) *RegistrationState {
	if identityKey == "" {
		identityKey = browserIdentities[rand.IntN(len(browserIdentities))].Key
	} else if _, ok := identityByKey(identityKey); !ok {
		identityKey = browserIdentities[rand.IntN(len(browserIdentities))].Key
	}
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	if lang == "" {
		lang = r.cfg.Lang
	}
	if region == "" {
		region = r.cfg.Region
	}
	return &RegistrationState{
		ID: sessionID, IdentityKey: identityKey, Lang: lang, Region: region,
		EgressAffinity: "muse_register_" + sessionID, EgressNodeID: egressNodeID,
	}
}

func (r *Registrar) identity(reg *RegistrationState) browserIdentity {
	if id, ok := identityByKey(reg.IdentityKey); ok {
		return id
	}
	return browserIdentities[0]
}

func acceptLanguage(lang string) string {
	lang = strings.TrimSpace(lang)
	if lang == "" {
		lang = "en-US"
	}
	if strings.ContainsAny(lang, "-_") {
		base := strings.Split(strings.NewReplacer("_", "-").Replace(lang), "-")[0]
		return lang + "," + strings.ToLower(base) + ";q=0.9"
	}
	base := strings.ToLower(lang)
	regions := map[string]string{"ja": "JP", "en": "US", "zh": "CN", "ko": "KR", "de": "DE", "fr": "FR", "es": "ES", "it": "IT"}
	if region, ok := regions[base]; ok {
		return base + "-" + region + "," + base + ";q=0.9"
	}
	return lang + ";q=0.9"
}

func (r *Registrar) acquire(ctx context.Context, reg *RegistrationState) (*infraegress.Lease, error) {
	if r.egress == nil {
		return nil, errors.New("Muse 注册出口管理器未初始化")
	}
	if reg.TaskProxy != nil {
		return r.egress.AcquireStandalone(ctx, scope, reg.EgressAffinity, reg.TaskProxy.EncryptedProxyURL)
	}
	if reg.EgressNodeID != 0 {
		ctx = infraegress.WithEgressNode(ctx, reg.EgressNodeID)
	}
	affinity := reg.EgressAffinity
	if reg.RebindAccountID != 0 {
		// Match AcquireCredential's account identity/affinity so rebind uses the
		// same sticky egress node as the account's normal requests.
		ctx = infraegress.WithAccountIdentity(ctx, fmt.Sprintf("%s_%d", accountdomain.ProviderMuse, reg.RebindAccountID))
		affinity = strconv.FormatUint(reg.RebindAccountID, 10)
	} else if affinity == "" {
		affinity = "muse_register_" + reg.ID
	}
	lease, err := r.egress.Acquire(ctx, scope, affinity)
	if err == nil && reg.EgressNodeID == 0 {
		reg.EgressNodeID = lease.NodeID
	}
	return lease, err
}

func (r *Registrar) do(ctx context.Context, reg *RegistrationState, method, target, kind string, body []byte, extra map[string]string) (*http.Response, []byte, error) {
	identity := r.identity(reg)
	version := r.chromeVersion()
	ua := identity.userAgent(version)
	lease, err := r.acquire(infraegress.WithUserAgent(ctx, ua), reg)
	if err != nil {
		return nil, nil, err
	}
	defer lease.Release()
	requestCtx := ctx
	if r.cfg.Timeout > 0 {
		var cancel context.CancelFunc
		requestCtx, cancel = context.WithTimeout(ctx, r.cfg.Timeout)
		defer cancel()
	}
	request, err := http.NewRequestWithContext(requestCtx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	if request.Header.Get("User-Agent") == "" {
		request.Header.Set("User-Agent", ua)
	}
	if lease.UserAgent != "" {
		request.Header.Set("User-Agent", lease.UserAgent)
	}
	request.Header.Set("Accept-Language", acceptLanguage(r.lang(reg)))
	for name, value := range identity.clientHints(version) {
		request.Header.Set(name, value)
	}
	request.Header.Set("Sec-Ch-Prefers-Color-Scheme", "light")
	switch kind {
	case "html", "html_same", "html_cross":
		request.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7")
		site := "none"
		if kind == "html_same" {
			site = "same-origin"
		} else if kind == "html_cross" {
			site = "cross-site"
		}
		request.Header.Set("Sec-Fetch-Site", site)
		request.Header.Set("Sec-Fetch-Mode", "navigate")
		request.Header.Set("Sec-Fetch-Dest", "document")
		request.Header.Set("Upgrade-Insecure-Requests", "1")
	case "json":
		request.Header.Set("Accept", "*/*")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", r.siteURL)
		request.Header.Set("Referer", r.siteURL+"/")
		request.Header.Set("Priority", "u=1, i")
		request.Header.Set("Sec-Fetch-Site", "same-origin")
		request.Header.Set("Sec-Fetch-Mode", "cors")
		request.Header.Set("Sec-Fetch-Dest", "empty")
	case "get_json":
		request.Header.Set("Accept", "*/*")
		request.Header.Set("Referer", r.siteURL+"/")
		request.Header.Set("Priority", "u=1, i")
		request.Header.Set("Sec-Fetch-Site", "same-origin")
		request.Header.Set("Sec-Fetch-Mode", "cors")
		request.Header.Set("Sec-Fetch-Dest", "empty")
	case "bootstrap":
		request.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8")
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Origin", r.siteURL)
		request.Header.Set("Referer", r.siteURL+"/")
		request.Header.Set("Sec-Fetch-Site", "cross-site")
		request.Header.Set("Sec-Fetch-Mode", "navigate")
		request.Header.Set("Sec-Fetch-Dest", "document")
		request.Header.Set("Upgrade-Insecure-Requests", "1")
	case "accountscenter_html":
		request.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8")
		request.Header.Set("Sec-Fetch-Site", "none")
		request.Header.Set("Sec-Fetch-Mode", "navigate")
		request.Header.Set("Sec-Fetch-Dest", "document")
		request.Header.Set("Upgrade-Insecure-Requests", "1")
	case "accountscenter_graphql":
		request.Header.Set("Accept", "*/*")
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Origin", "https://accountscenter.meta.com")
		request.Header.Set("Referer", "https://accountscenter.meta.com/")
		request.Header.Set("Priority", "u=1, i")
		request.Header.Set("Sec-Fetch-Site", "same-origin")
		request.Header.Set("Sec-Fetch-Mode", "cors")
		request.Header.Set("Sec-Fetch-Dest", "empty")
	case "caa":
		// sendBeacon style: Content-Type + Referer + UA/sec-ch only.
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Referer", r.siteURL+"/")
		request.Header.Del("Accept-Language")
	}
	cookieHost := request.URL.Hostname()
	if r.cookieHost != "" {
		cookieHost = r.cookieHost
	}
	cookieHeader := registrationCookieHeader(reg.Cookies, cookieHost)
	if strings.HasPrefix(kind, "accountscenter") {
		cookieHeader = metaCookieHeader(reg.Cookies)
	}
	if cookieHeader != "" {
		request.Header.Set("Cookie", cookieHeader)
	}
	for k, v := range extra {
		request.Header.Set(k, v)
	}
	response, err := lease.Do(request)
	if err != nil {
		if reg.TaskProxy == nil {
			r.egress.FeedbackForScope(ctx, scope, lease.NodeID, 0, err)
		} else if lease.ProxyURL != "" && ctx.Err() == nil {
			return nil, nil, ErrTaskProxy
		}
		return nil, nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	_ = response.Body.Close()
	if reg.TaskProxy == nil {
		r.egress.FeedbackForScope(ctx, scope, lease.NodeID, response.StatusCode, nil)
	}
	reg.Cookies = applyRegistrationSetCookies(reg.Cookies, response.Header.Values("Set-Cookie"), cookieHost, time.Now())
	if readErr != nil {
		return response, nil, readErr
	}
	if kind == "html" || kind == "html_same" || kind == "html_cross" || kind == "accountscenter_html" {
		if user := parseFalcoUser(string(data)); user != nil {
			reg.FalcoUser = user
		}
	}
	return response, data, nil
}

func (r *Registrar) jsonBody(data []byte) map[string]any {
	var out map[string]any
	if len(data) > 0 && json.Unmarshal(data, &out) != nil {
		return map[string]any{}
	}
	return out
}

func (r *Registrar) authHeaders(reg *RegistrationState) map[string]string {
	h := map[string]string{}
	if reg.CSRFToken != "" {
		h["X-Hatch-CSRF-Token"] = reg.CSRFToken
	}
	if reg.WaterfallID != "" {
		h["X-Hatch-Waterfall-Id"] = reg.WaterfallID
	}
	h["X-Hatch-Caa-Reg-Entry-Point"] = "login_home"
	return h
}

// Start performs GET /, restart and send-otp. The email provider must have
// resolved reg.Email/Mailbox before this call.
func (r *Registrar) Start(ctx context.Context, reg *RegistrationState, email string, log func(string)) (*RegisterStartResult, error) {
	reg.Email = strings.TrimSpace(email)
	if log == nil {
		log = func(string) {}
	}
	homeResp, _, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/", "html", nil, nil)
	if err != nil {
		return nil, err
	}
	if homeResp.StatusCode != http.StatusOK {
		return nil, regErr(homeResp.StatusCode, "muse_home_failed", fmt.Sprintf("muse.ai 首页返回 HTTP %d", homeResp.StatusCode), false)
	}
	reg.Cookies = seedRegistrationCookies(reg.Cookies)
	reg.step("home")
	log("open_home OK")

	reg.WaterfallID = uuid.NewString()
	restartResp, restartBody, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/native/restart", "json", []byte("{}"), map[string]string{
		"X-Hatch-Waterfall-Id": reg.WaterfallID,
	})
	if err != nil {
		return nil, err
	}
	if restartResp.StatusCode != http.StatusCreated {
		return nil, regErr(restartResp.StatusCode, "muse_restart_failed", fmt.Sprintf("restart 返回 HTTP %d: %s", restartResp.StatusCode, truncate(string(restartBody), 160)), false)
	}
	restartData := r.jsonBody(restartBody)
	reg.CSRFToken = strField(restartData, "csrf_token")
	if reg.CSRFToken == "" {
		return nil, regErr(http.StatusBadGateway, "muse_restart_invalid", "restart 未返回 csrf_token", false)
	}
	savedCount := len(asList(restartData["saved_accounts"]))
	reg.step("auth_ready")
	log(fmt.Sprintf("restart OK（saved_accounts=%d）", savedCount))
	if r.cfg.CaaEnabled {
		r.caaPageShown(ctx, reg, log)
		r.caaFocus(ctx, reg, log)
		r.caaContinueClicked(ctx, reg, log)
		r.caaRegistrationStart(ctx, reg, log)
	}

	startResult, err := r.sendOTP(ctx, reg, log)
	if err != nil {
		return nil, err
	}
	startResult.SavedAccountsCount = savedCount
	return startResult, nil
}

func (r *Registrar) sendOTP(ctx context.Context, reg *RegistrationState, log func(string)) (*RegisterStartResult, error) {
	body := map[string]any{"contact_point": reg.Email}
	if region := r.region(reg); region != "" {
		body["region"] = region
	}
	payload, _ := json.Marshal(body)
	reg.OTPSendAttempted = true
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/native/send-otp", "json", payload, r.authHeaders(reg))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, regErr(resp.StatusCode, "muse_send_otp_failed", fmt.Sprintf("send-otp 返回 HTTP %d: %s", resp.StatusCode, truncate(string(data), 200)), false)
	}
	out := r.jsonBody(data)
	result := &RegisterStartResult{
		Flow: strField(out, "flow"), HasMuseAccount: boolField(out, "has_muse_account"),
		RegistrationState: strField(out, "registration_state"),
	}
	reg.Flow = result.Flow
	reg.HasMuseAccount = result.HasMuseAccount
	reg.step("otp_sent")
	log(fmt.Sprintf("send-otp OK flow=%s has_muse_account=%v", result.Flow, result.HasMuseAccount))
	return result, nil
}

// ResendOTP sends the OTP again using the existing restart/waterfall state.
func (r *Registrar) ResendOTP(ctx context.Context, reg *RegistrationState, log func(string)) (*RegisterStartResult, error) {
	return r.sendOTP(ctx, reg, log)
}

func defaultProfile(p RegistrationProfile) RegistrationProfile {
	if strings.TrimSpace(p.FirstName) == "" {
		p.FirstName = randomFirstName()
	}
	if strings.TrimSpace(p.LastName) == "" {
		p.LastName = randomLastName()
	}
	if strings.TrimSpace(p.DateOfBirth) == "" {
		p.DateOfBirth = randomDOB()
	}
	return p
}

func (r *Registrar) ConfirmAndComplete(ctx context.Context, reg *RegistrationState, code string, profile RegistrationProfile, inviteCodes []string, log func(string)) (*RegistrationResult, error) {
	if log == nil {
		log = func(string) {}
	}
	if r.cfg.CaaEnabled {
		r.caaOTPTyped(ctx, reg, log)
	}
	confirmBody, _ := json.Marshal(map[string]any{
		"otp_code": strings.TrimSpace(code), "remember_device": true,
		"supports_muse_link_transparency": true, "security_key_related_origins": true,
	})
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/native/confirm-otp", "json", confirmBody, r.authHeaders(reg))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		confirmData := r.jsonBody(data)
		codeName := strField(confirmData, "type")
		if codeName == "invalidCode" || resp.StatusCode == http.StatusBadRequest {
			return nil, regErr(resp.StatusCode, "otp_invalid", "验证码无效或已过期", false)
		}
		return nil, regErr(resp.StatusCode, "muse_confirm_otp_failed", fmt.Sprintf("confirm-otp 返回 HTTP %d: %s", resp.StatusCode, truncate(string(data), 160)), false)
	}
	confirmData := r.jsonBody(data)
	session := asMap(confirmData["auth_meta_session"])
	if len(session) > 0 || reg.HasMuseAccount || reg.Existing {
		return nil, regErr(http.StatusConflict, "already_registered", "此邮箱已有账号，已停止注册", true)
	}
	if state := strField(confirmData, "registration_state"); state != "completion_required" {
		return nil, regErr(http.StatusBadGateway, "muse_confirm_unexpected", "confirm-otp 返回了意外状态: "+state, false)
	}
	if tos := asMap(confirmData["tos"]); tos != nil {
		reg.TOSContentVersion = strField(tos, "content_version")
	}
	if reg.TOSContentVersion == "" {
		reg.TOSContentVersion = defaultTOSVersion
	}
	reg.step("otp_verified")
	log(fmt.Sprintf("confirm-otp OK state=completion_required tos=%s", reg.TOSContentVersion))
	if r.cfg.CaaEnabled {
		r.caaOTPSuccess(ctx, reg, log)
	}
	profile = defaultProfile(profile)
	if r.cfg.CaaEnabled {
		r.caaBirthdayStart(ctx, reg, log)
		r.caaBirthdayNext(ctx, reg, log)
	}
	completionBody, _ := json.Marshal(map[string]any{
		"date_of_birth": profile.DateOfBirth, "first_name": profile.FirstName, "last_name": profile.LastName,
		"tos_content_version": reg.TOSContentVersion, "remember_device": true,
	})
	resp, data, err = r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/native/register-completion", "json", completionBody, r.authHeaders(reg))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		bodyMap := r.jsonBody(data)
		codeName := strField(bodyMap, "type")
		switch resp.StatusCode {
		case http.StatusForbidden:
			return nil, regErr(resp.StatusCode, "registration_blocked", "muse.ai 拒绝了本次注册（registrationBlocked），请更换出口后重试", false)
		case http.StatusBadRequest:
			return nil, regErr(resp.StatusCode, "invalid_request", "Meta 拒绝了账号资料（invalidRequest: "+truncate(string(data), 160)+"）", false)
		default:
			return nil, regErr(resp.StatusCode, "muse_register_completion_failed", fmt.Sprintf("register-completion 返回 HTTP %d: %s (%s)", resp.StatusCode, truncate(string(data), 160), codeName), false)
		}
	}
	completionData := r.jsonBody(data)
	session = asMap(completionData["auth_meta_session"])
	reg.FrlAccessToken = strField(session, "frl_access_token")
	reg.FrlAccountID = strField(session, "frl_account_id")
	if reg.FrlAccessToken == "" {
		return nil, regErr(http.StatusBadGateway, "muse_register_no_frl", "register-completion 未返回 frl_access_token", false)
	}
	reg.step("created")
	log(fmt.Sprintf("register-completion OK account_id=%s", reg.FrlAccountID))
	if r.cfg.CaaEnabled {
		r.caaCreateSuccess(ctx, reg, reg.FrlAccountID, log)
		r.caaLoginSuccess(ctx, reg, reg.FrlAccountID, log)
	}

	if err := r.bootstrapSession(ctx, reg, log); err != nil {
		return nil, err
	}
	if reg.DisclosureText == "" {
		if resp, body, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/access/disclosure", "html_same", nil, nil); err == nil && resp.StatusCode == http.StatusOK {
			text, version := parseDisclosure(string(body))
			if text != "" {
				reg.DisclosureText, reg.DisclosureVersion = text, version
			}
		}
	}
	// save-account is best effort before /access.
	if _, _, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/save-account", "json", nil, nil); err != nil {
		log("save-account 失败: " + err.Error())
	}
	accessResp, accessBody, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/access", "html_same", nil, nil)
	if err != nil {
		return nil, err
	}
	if accessResp.StatusCode != http.StatusOK {
		return nil, regErr(accessResp.StatusCode, "muse_access_failed", fmt.Sprintf("/access 返回 HTTP %d", accessResp.StatusCode), false)
	}
	dest, status := parseAccessStatus(string(accessBody))
	reg.Checkpoint = checkpointType(dest, status)
	reg.Outcome = accessOutcome(dest, status)
	if isGeoBlocked(dest, status) {
		return nil, regErr(http.StatusForbidden, "geo_blocked", fmt.Sprintf("账号被地区/年龄验证拦截（resolvedDestination=%s ccvStatus=%s isGeoGated=%v）", dest, strField(status, "ccvStatus"), boolField(status, "isGeoGated")), true)
	}
	reg.step("access")
	log(fmt.Sprintf("access OK dest=%s ccvStatus=%s hasHatchAccess=%v", dest, strField(status, "ccvStatus"), boolField(status, "hasHatchAccess")))
	if r.cfg.FalcoEnabled {
		r.sendRegistrationTelemetry(ctx, reg, log)
	}

	if err := r.acceptTOS(ctx, reg, log); err != nil {
		return nil, err
	}
	if _, _, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/hatch/stateful-sharing", "json", nil, nil); err != nil {
		log("stateful-sharing 失败: " + err.Error())
	}
	if err := r.wakeAndReadSession(ctx, reg, log); err != nil {
		return nil, err
	}
	invResp, invBody, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/api/hatch/invite", "get_json", nil, nil)
	if err != nil {
		return nil, err
	}
	if invResp.StatusCode != http.StatusOK {
		return nil, regErr(invResp.StatusCode, "muse_invite_unavailable", fmt.Sprintf("GET /api/hatch/invite 返回 HTTP %d: %s", invResp.StatusCode, truncate(string(invBody), 160)), false)
	}
	log("invite OK")

	result := &RegistrationResult{
		Existing: reg.Existing, Email: reg.Email, FrlAccountID: reg.FrlAccountID,
		VMID: reg.VMID, VMName: reg.VMName, VMEndpoint: reg.VMEndpoint,
	}
	if len(inviteCodes) > 0 {
		ok, usedCode, reason, tried := r.redeemMany(ctx, reg, inviteCodes, log)
		result.InviteTried = tried
		if ok {
			// A successful redemption may explicitly clear an earlier waitlist.
			if reg.Outcome == accountdomain.MuseWaitlist && boolField(status, "hasHatchAccess") && reg.waitlistCleared {
				reg.Outcome = accountdomain.MuseProduct
			}
			reg.step("invite_applied")
			reg.InviteCode = usedCode
			result.InviteCode = usedCode
			scratch := r.scratchInvite(ctx, reg, log)
			if code := strField(scratch, "code"); code != "" {
				reg.OwnInviteCode = code
				result.OwnInviteCode = code
				result.OwnInviteMaxUses = intField(scratch, "max_uses")
				result.OwnInviteUseCount = intField(scratch, "use_count")
				result.OwnInviteRemaining = max(result.OwnInviteMaxUses-result.OwnInviteUseCount, 0)
				reg.OwnInviteMaxUses, reg.OwnInviteUseCount, reg.OwnInviteRemaining = result.OwnInviteMaxUses, result.OwnInviteUseCount, result.OwnInviteRemaining
				log(fmt.Sprintf("own invite=%s max_uses=%d use_count=%d remaining=%d", code, result.OwnInviteMaxUses, result.OwnInviteUseCount, result.OwnInviteRemaining))
			}
		} else {
			log(fmt.Sprintf("邀请码均不可用（最后原因: %s）", reason))
		}
	}
	finalCookies := museCookies(reg.Cookies)
	result.Cookies = finalCookies
	result.IdentityKey = reg.IdentityKey
	result.ExpiresAt = jarExpiry(finalCookies)
	result.HatchSess = cookieValue(finalCookies, cookieSession)
	result.FrlAccessToken = reg.FrlAccessToken
	result.MetaCookies = metaCookies(reg.Cookies)
	return result, nil
}

func intField(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	if v, ok := m[key].(float64); ok {
		return int(v)
	}
	return 0
}

func (r *Registrar) bootstrapSession(ctx context.Context, reg *RegistrationState, log func(string)) error {
	if reg.FrlAccessToken == "" {
		return regErr(http.StatusBadRequest, "muse_missing_frl", "缺少 frl_access_token", false)
	}
	form := url.Values{"frl_access_token": {reg.FrlAccessToken}}.Encode()
	resp, body, err := r.do(ctx, reg, http.MethodPost, r.bootstrapURL, "bootstrap", []byte(form), nil)
	if err != nil {
		return err
	}
	currentURL := r.bootstrapURL
	for hop := 0; hop < 12; hop++ {
		if text, version := parseDisclosure(string(body)); text != "" {
			reg.DisclosureText, reg.DisclosureVersion = text, version
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			location := resp.Header.Get("Location")
			if location == "" {
				break
			}
			base, _ := url.Parse(currentURL)
			next, err := base.Parse(location)
			if err != nil {
				return regErr(http.StatusBadGateway, "muse_bootstrap_redirect", "bootstrap 重定向地址无效: "+err.Error(), false)
			}
			prevHost := strings.ToLower(base.Hostname())
			nextHost := strings.ToLower(next.Hostname())
			currentURL = next.String()
			kind := "html_cross"
			if nextHost == prevHost {
				kind = "html_same"
			}
			resp, body, err = r.do(ctx, reg, http.MethodGet, currentURL, kind, nil, map[string]string{"Referer": r.siteURL + "/"})
			if err != nil {
				return err
			}
			continue
		}
		break
	}
	if resp.StatusCode != http.StatusOK {
		return regErr(resp.StatusCode, "muse_bootstrap_failed", fmt.Sprintf("bootstrap 返回 HTTP %d: %s", resp.StatusCode, truncate(string(body), 160)), false)
	}
	log(fmt.Sprintf("bootstrap OK landing=%s", currentURL))
	return nil
}

func (r *Registrar) acceptTOS(ctx context.Context, reg *RegistrationState, log func(string)) error {
	text := reg.DisclosureText
	if text == "" {
		if strings.HasPrefix(strings.ToLower(r.lang(reg)), "zh") {
			text = "继续即表示你同意 Muse 条款和 Meta 的 AI 条款，其中包含与你的权利和责任相关的重要信息。请阅读 Muse 隐私政策，详细了解 Muse 如何保护用户隐私。"
		} else {
			text = "次に進むことで、Muse利用規約およびMetaのAI利用規約に同意するものとします。これには利用者の権利と責任に関する重要な情報が含まれています。プライバシーに関するMuseのアプローチについて詳しくはMuseプライバシーポリシーをご覧ください。"
		}
	}
	version := reg.DisclosureVersion
	if version == "" {
		version = "HATCH_ROW_v0"
	}
	body, _ := json.Marshal(map[string]any{
		"saw_meta_ai_tos": false, "client_request_timestamp": strconv.FormatInt(time.Now().Unix(), 10),
		"entry_point": "web_onboarding_flow", "nux_type": "ROW",
		"disclosure_version": version, "disclosure_text": text,
	})
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/hatch/accept-tos", "json", body, map[string]string{
		"Referer": r.siteURL + "/access/disclosure",
	})
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return regErr(resp.StatusCode, "muse_accept_tos_failed", fmt.Sprintf("accept-tos 返回 HTTP %d: %s", resp.StatusCode, truncate(string(data), 160)), false)
	}
	reg.step("terms")
	log("accept-tos OK")
	return nil
}

func (r *Registrar) wakeAndReadSession(ctx context.Context, reg *RegistrationState, log func(string)) error {
	read := func() (map[string]any, error) {
		resp, data, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/api/session?vm_state=live", "get_json", nil, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, regErr(resp.StatusCode, "muse_session_failed", fmt.Sprintf("/api/session 返回 HTTP %d: %s", resp.StatusCode, truncate(string(data), 160)), false)
		}
		return r.jsonBody(data), nil
	}
	info, err := read()
	if err != nil {
		return err
	}
	reg.VMID = strField(info, "vm_id")
	reg.VMName = strField(info, "vm_name")
	reg.VMEndpoint = strField(info, "endpoint_url")
	if reg.VMID == "" {
		if resp, page, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/?aymh_complete=1", "html_same", nil, nil); err == nil && resp.StatusCode == http.StatusOK {
			if m := vmIDRe.FindStringSubmatch(string(page)); len(m) > 1 {
				reg.VMID = m[1]
			}
		}
	}
	if reg.VMID != "" {
		wakeBody, _ := json.Marshal(map[string]any{
			"vm_id": reg.VMID, "retry_count": 0, "connect_attempt_id": uuid.NewString(),
			"wake_trigger": "mount", "open_id": uuid.NewString(), "away_ms": 0,
		})
		if _, _, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/hatch/vm/wake", "json", wakeBody, nil); err == nil {
			log("vm/wake mount OK")
		}
		if info2, err := read(); err == nil {
			if v := strField(info2, "vm_id"); v != "" {
				reg.VMID = v
			}
			if v := strField(info2, "vm_name"); v != "" {
				reg.VMName = v
			}
			if v := strField(info2, "endpoint_url"); v != "" {
				reg.VMEndpoint = v
			}
		}
	}
	if reg.VMEndpoint != "" && reg.VMName != "" {
		tokenBody, _ := json.Marshal(map[string]any{"vmAddress": reg.VMEndpoint, "vmName": reg.VMName, "force_refresh": true})
		_, _, _ = r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/hatch/token", "json", tokenBody, nil)
	}
	reg.step("session_ready")
	log(fmt.Sprintf("session OK vm_id=%s vm_name=%s", reg.VMID, reg.VMName))
	return nil
}

func (r *Registrar) redeemMany(ctx context.Context, reg *RegistrationState, codes []string, log func(string)) (bool, string, string, []InviteAttempt) {
	if log == nil {
		log = func(string) {}
	}
	tried := make([]InviteAttempt, 0, len(codes))
	lastReason := "no_codes"
	for _, raw := range codes {
		code := strings.TrimSpace(raw)
		if code == "" {
			continue
		}
		body, _ := json.Marshal(map[string]any{"code": code, "supportsRedemptionStatus": true})
		resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/hatch/invite-code/redeem", "json", body, nil)
		if err != nil {
			tried = append(tried, InviteAttempt{Code: code, Reason: "error:" + err.Error()})
			lastReason = "error"
			continue
		}
		payload := r.jsonBody(data)
		if resp.StatusCode == http.StatusOK && boolField(payload, "success") {
			reason := strField(payload, "redemptionStatus")
			if reason == "" {
				reason = "redeemed"
			}
			waitlist, present := payload["waitlistStatus"]
			reg.waitlistCleared = present && waitlist == nil && strings.EqualFold(reason, "redeemed")
			tried = append(tried, InviteAttempt{Code: code, OK: true, Reason: reason})
			log(fmt.Sprintf("redeem %s OK reason=%s", code, reason))
			return true, code, reason, tried
		}
		reason := strField(payload, "reason")
		if reason == "" {
			reason = strField(payload, "error")
		}
		if reason == "" {
			reason = strField(payload, "detail")
		}
		if reason == "" {
			reason = fmt.Sprintf("http-%d", resp.StatusCode)
		}
		tried = append(tried, InviteAttempt{Code: code, Reason: reason})
		lastReason = reason
		log(fmt.Sprintf("redeem %s 失败 reason=%s", code, reason))
		if reason == "already_redeemed" {
			return false, "", reason, tried
		}
		if reason == "used_up" || reason == "invalid" {
			continue
		}
	}
	return false, "", lastReason, tried
}

func (r *Registrar) scratchInvite(ctx context.Context, reg *RegistrationState, log func(string)) map[string]any {
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/hatch/invite", "json", nil, nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	return r.jsonBody(data)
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

var vmIDRe = regexp.MustCompile(`vmId[\\"]*:[\\"]*([0-9a-fA-F-]{36})`)

var registerFirstNames = []string{
	"James", "John", "Robert", "Michael", "William", "David", "Richard", "Joseph", "Thomas", "Charles",
	"Daniel", "Matthew", "Anthony", "Mark", "Steven", "Paul", "Andrew", "Joshua", "Kenneth", "Kevin",
	"Brian", "George", "Edward", "Ronald", "Timothy", "Jason", "Jeffrey", "Ryan", "Jacob", "Gary",
	"Nicholas", "Eric", "Jonathan", "Stephen", "Larry", "Justin", "Scott", "Brandon", "Benjamin", "Samuel",
	"Gregory", "Alexander", "Patrick", "Frank", "Raymond", "Jack", "Dennis", "Jerry", "Tyler", "Aaron",
	"Jose", "Adam", "Nathan", "Henry", "Douglas", "Zachary", "Peter", "Kyle", "Walter", "Ethan",
}

var registerLastNames = []string{
	"Smith", "Johnson", "Williams", "Brown", "Jones", "Garcia", "Miller", "Davis", "Rodriguez", "Martinez",
	"Hernandez", "Lopez", "Gonzalez", "Wilson", "Anderson", "Thomas", "Taylor", "Moore", "Jackson", "Martin",
	"Lee", "Perez", "Thompson", "White", "Harris", "Sanchez", "Clark", "Ramirez", "Lewis", "Robinson",
	"Walker", "Young", "Allen", "King", "Wright", "Scott", "Torres", "Nguyen", "Hill", "Flores",
	"Green", "Adams", "Nelson", "Baker", "Hall", "Rivera", "Campbell", "Mitchell", "Carter", "Roberts",
}

func randomFirstName() string { return registerFirstNames[rand.IntN(len(registerFirstNames))] }
func randomLastName() string  { return registerLastNames[rand.IntN(len(registerLastNames))] }

func randomDOB() string {
	year := 1970 + rand.IntN(2004-1970+1)
	month := 1 + rand.IntN(12)
	days := 31
	switch month {
	case 4, 6, 9, 11:
		days = 30
	case 2:
		leap := (year%4 == 0 && year%100 != 0) || year%400 == 0
		if leap {
			days = 29
		} else {
			days = 28
		}
	}
	day := 1 + rand.IntN(days)
	return fmt.Sprintf("%04d-%02d-%02d", year, month, day)
}

// seedRegistrationCookies adds the browser-side cookies a fresh visit writes.
