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
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/egress"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
)

const defaultTOSVersion = "ntm_create_account:default_v1_meta_account_v3+docs_v2"

var ErrTaskProxy = regErr(http.StatusBadGateway, "muse_proxy_failed", "通过所选代理请求 Muse 失败，请检查代理并核对邮箱和账号状态", false)

type RegisterConfig struct {
	ProxyProbe        infraegress.ProxyTLSProbe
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
	Telemetry    *Telemetry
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
	if cfg.Telemetry == nil && (cfg.FalcoEnabled || cfg.CaaEnabled) {
		cfg.Telemetry = NewTelemetry(nil)
	}
	if cfg.Telemetry != nil {
		cfg.Telemetry.configure(cfg.FalcoEnabled, cfg.CaaEnabled)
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
	Sticky            bool   `json:"sticky,omitempty"` // Username template, not a guarantee of a different IP.
	AllowSIDRotation  bool   `json:"allowSidRotation,omitempty"`
}

// applyProxySwitch moves the session to a new proxy route and rotates the
// sticky session id (affinity) so the new exit is not tied to the old lease.
func (r *Registrar) applyProxySwitch(reg *RegistrationState, next TaskProxy) (from, to TaskProxy) {
	if reg == nil {
		return TaskProxy{}, next
	}
	if reg.TaskProxy != nil {
		from = *reg.TaskProxy
	}
	route := next
	reg.TaskProxy = &route
	r.rotateAffinity(reg)
	return from, route
}

func (r *Registrar) rotateAffinity(reg *RegistrationState) {
	if reg == nil {
		return
	}
	reg.ProxyAttempt++
	reg.EgressAffinity = "muse_register_" + reg.ID + "_" + strconv.Itoa(reg.ProxyAttempt)
}

const maxProxySIDRotations = 5

func (reg *RegistrationState) canRotateSID() bool {
	return reg != nil && reg.TaskProxy != nil && reg.TaskProxy.Sticky && reg.TaskProxy.AllowSIDRotation &&
		reg.ProxyAttempt < maxProxySIDRotations
}

// A change of session identifier never implies a verified change of exit IP.
func (r *Registrar) rotateSID(reg *RegistrationState, reason string) bool {
	if !reg.canRotateSID() {
		return false
	}
	r.rotateAffinity(reg)
	if reg.ProxySIDRotated != nil {
		reg.ProxySIDRotated(*reg.TaskProxy, reason)
	}
	return true
}

func retryableAccessError(err error) bool {
	// A transport error, HTTP error (including 403/429), or an unreadable
	// snapshot is not an access decision. Preserve the original failure.
	var regError *RegistrationError
	if !errors.As(err, &regError) || regError.Upstream.HTTPStatus() != http.StatusOK {
		return false
	}
	return regError.Code == "geo_blocked"
}

// retryAccessWithSID retries a failed access read with a fresh sticky SID on
// the same route. Non-sticky proxies keep their previous fixed behavior.
func (r *Registrar) retryAccessWithSID(ctx context.Context, reg *RegistrationState, afterTerms bool, err error, reason string) error {
	for ctx.Err() == nil && retryableAccessError(err) {
		// Age / face / verification-card outcomes require a real person;
		// changing the exit IP cannot clear them, so never rotate or recheck.
		if reg != nil && reg.Outcome == accountdomain.MuseCheckpoint {
			return err
		}
		if !r.rotateSID(reg, reason) {
			return err
		}
		if !waitForProxyRotation(ctx) {
			return ctx.Err()
		}
		err = r.checkRegistrationAccess(ctx, reg, afterTerms)
	}
	return err
}

func waitForProxyRotation(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(time.Second):
		return true
	}
}

// RegistrationState is the encrypted state persisted between registration API calls.
type RegistrationState struct {
	MetaAccounts  []MetaAccount `json:"metaAccounts,omitempty"`
	termsAccepted bool          // Current pre-activation snapshot only; never carried to another login.
	savedLogin    bool
	savedAccounts []any  // From the latest restart; never persisted.
	homeReady     bool   // One-shot preflight; never persisted or reused after initialization.
	SavedLoginID  string `json:"savedLoginId,omitempty"`

	// Non-nil when a login updates an existing local credential. Match its
	// known Meta identity before any first-use change, not just before save.
	BoundLoginID  *string                     `json:"-"`
	Progress      func(string)                `json:"-"`
	ProxyCheck    func(ProxyCheckEvent) error `json:"-"`
	RetryProxySID bool                        `json:"-"` // Probe only; never used to switch a site request.
	Checkpoint    string                      `json:"-"`
	// Keep the receipt that established the final access decision.
	AccessResponse *UpstreamResponse `json:"-"`
	// Captured during confirmation, never inferred from a later login or rebind.
	Outcome            accountdomain.MuseOutcome `json:"-"`
	OTPSendAttempted   bool                      `json:"-"`
	ID                 string                    `json:"id"`
	Email              string                    `json:"email,omitempty"`
	Mailbox            string                    `json:"mailbox,omitempty"`
	EmailProvider      string                    `json:"emailProvider,omitempty"`
	IdentityKey        string                    `json:"identityKey"`
	Lang               string                    `json:"lang,omitempty"`
	Region             string                    `json:"region,omitempty"`
	EgressAffinity     string                    `json:"egressAffinity"`
	EgressNodeID       uint64                    `json:"egressNodeId,omitempty"`
	ProxyAttempt       int                       `json:"proxyAttempt,omitempty"`
	ProxySIDRotated    func(TaskProxy, string)   `json:"-"`
	TaskProxy          *TaskProxy                `json:"taskProxy,omitempty"` // nil for account operations
	CSRFToken          string                    `json:"csrf,omitempty"`
	WaterfallID        string                    `json:"waterfallId,omitempty"`
	Cookies            []cookie                  `json:"cookies,omitempty"`
	TOSContentVersion  string                    `json:"tosContentVersion,omitempty"`
	FrlAccessToken     string                    `json:"frlAccessToken,omitempty"`
	FrlAccountID       string                    `json:"frlAccountId,omitempty"`
	DisclosureText     string                    `json:"disclosureText,omitempty"`
	DisclosureVersion  string                    `json:"disclosureVersion,omitempty"`
	Flow               string                    `json:"flow,omitempty"`
	HasMuseAccount     bool                      `json:"hasMuseAccount,omitempty"`
	Existing           bool                      `json:"existing,omitempty"`
	VMID               string                    `json:"vmId,omitempty"`
	VMName             string                    `json:"vmName,omitempty"`
	VMEndpoint         string                    `json:"vmEndpoint,omitempty"`
	InviteCode         string                    `json:"inviteCode,omitempty"`
	OwnInviteCode      string                    `json:"ownInviteCode,omitempty"`
	OwnInviteMaxUses   int                       `json:"ownInviteMaxUses,omitempty"`
	OwnInviteUseCount  int                       `json:"ownInviteUseCount,omitempty"`
	OwnInviteRemaining int                       `json:"ownInviteRemaining,omitempty"`
	ACS                *AccountsCenterState      `json:"acs,omitempty"`
	FalcoUser          map[string]any            `json:"falcoUser,omitempty"`
	// RebindAccountID makes rebind requests reuse the existing account's egress affinity.
	RebindAccountID uint64 `json:"rebindAccountId,omitempty"`
}

func (reg *RegistrationState) step(code string) {
	if reg.Progress != nil {
		reg.Progress(code)
	}
}

type RegisterStartResult struct {
	DispatchPending    bool   `json:"dispatchPending,omitempty"`
	Flow               string `json:"flow"`
	HasMuseAccount     bool   `json:"hasMuseAccount"`
	RegistrationState  string `json:"registrationState"`
	SavedAccountsCount int    `json:"savedAccountsCount"`
}

func (r *RegisterStartResult) DispatchStep() string {
	if r.DispatchPending {
		return "otp_pending"
	}
	return "otp_sent"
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
	jar := reg.Cookies
	if reg.ACS != nil && reg.ACS.Cookies != nil {
		// The isolated jar contains subsequent rotations and deletions.
		jar = reg.ACS.Cookies
	}
	data, _ := json.Marshal(metaCookies(jar))
	return string(data)
}

// ConnectionFailure preserves error classification and the observed phases
// of only the failed request, including when it followed a redirect.
type ConnectionFailure struct {
	error
	Phases     []egress.ConnectionPhase
	redirected bool
}

func (e *ConnectionFailure) Unwrap() error { return e.error }

// RegistrationError is a stable registration failure classification.
type RegistrationError struct {
	Status int
	// Only set for an actual HTTP response. Status can be a local classification.
	Upstream  *UpstreamResponse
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

func startHTTPError(resp *http.Response, body []byte, code string) *RegistrationError {
	return regErr(resp.StatusCode, code, fmt.Sprintf("HTTP %d", resp.StatusCode), false).withResponse(resp, body)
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
		identityKey = newBrowserIdentity().Key
	} else if _, ok := identityByKey(identityKey); !ok {
		identityKey = newBrowserIdentity().Key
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
		if reg.TaskProxy.EncryptedProxyURL == "" && reg.TaskProxy.GroupID != "" && reg.TaskProxy.GroupID != "direct" {
			return nil, ErrTaskProxy
		}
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
	telemetry := kind == "caa" || kind == "falco"
	identity := r.identity(reg)
	version := identity.versionFor(r.chromeVersion())
	ua := identity.userAgent(version)
	lease, err := r.acquire(infraegress.WithUserAgent(ctx, ua), reg)
	if err != nil {
		return nil, nil, err
	}
	defer lease.Release()
	timeout := r.cfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
		// These document GETs share one deadline across the entire sign-in
		// relay chain. Keep submissions and GraphQL on the shorter budget.
		if method == http.MethodGet && (kind == "accountscenter_html" || kind == "html_cross") {
			timeout = time.Minute
		}
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("User-Agent", cmp.Or(lease.UserAgent, ua))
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
	case "json", "falco":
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
		request.Header.Set("Sec-CH-Prefers-Color-Scheme", "light")
		request.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
		request.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8")
		request.Header.Set("Sec-Fetch-Site", "none")
		request.Header.Set("Sec-Fetch-Mode", "navigate")
		request.Header.Set("Sec-Fetch-Dest", "document")
		request.Header.Set("Upgrade-Insecure-Requests", "1")
	case "accountscenter_graphql":
		request.Header.Set("Sec-CH-Prefers-Color-Scheme", "light")
		request.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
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
	var trace *infraegress.ConnectionTrace
	failure := func(err error) *ConnectionFailure {
		if reg.TaskProxy != nil && lease.ProxyURL != "" && ctx.Err() != context.Canceled {
			err = taskProxyFailure(err)
		}
		phases := trace.Finish()
		// Keep the wire failure for diagnostics, but flag a possibly committed
		// registration separately. A truncated response is not a rejection.
		if method == http.MethodPost && len(phases) > 0 {
			switch phases[len(phases)-1].Stage {
			case "write", "first_byte", "headers", "body":
				switch request.URL.Path {
				case "/api/auth/native/send-otp", "/api/auth/native/confirm-otp", "/api/auth/native/register-completion", "/api/hatch/accept-tos":
					reg.step("submission_uncertain")
				}
			}
		}
		return &ConnectionFailure{error: err, Phases: phases}
	}
	send := func(req *http.Request, external bool) (*http.Response, error) {
		req, trace = infraegress.TraceConnection(req, lease.ProxyURL)
		var resp *http.Response
		var sendErr error
		if external && !proxyResolvesSignInRelay(req, lease.ProxyURL) {
			host, resolveErr := pinPublicPage(req, net.DefaultResolver.LookupNetIP)
			if errors.Is(resolveErr, errNonPublicPage) {
				resolveErr = regErr(http.StatusBadGateway, "muse_redirect_nonpublic", "跳转域名解析到非公网地址", false)
			}
			if resolveErr != nil {
				return nil, &ConnectionFailure{error: resolveErr, Phases: trace.Finish()}
			}
			resp, sendErr = lease.DoPinnedHTTPS(req, host)
		} else if telemetry {
			// Optional telemetry must not invalidate a business session or
			// contribute to egress failure feedback.
			resp, sendErr = lease.DoDeferredForbidden(req)
		} else {
			resp, sendErr = lease.Do(req)
		}
		if reg.TaskProxy == nil && !external && !telemetry {
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			r.egress.FeedbackForScope(ctx, scope, lease.NodeID, status, sendErr)
		}
		if sendErr != nil {
			var urlErr *url.Error
			if errors.As(sendErr, &urlErr) && strings.HasPrefix(urlErr.Err.Error(), "failed to parse Location header") {
				return nil, regErr(http.StatusBadGateway, "muse_redirect_invalid", "跳转地址无效", false)
			}
			wire := failure(sendErr)
			wire.redirected = req.Response != nil
			return nil, wire
		}
		resp.Request = req
		return resp, nil
	}

	page := method == http.MethodGet && len(body) == 0 && request.Header.Get("Sec-Fetch-Mode") == "navigate"
	var response *http.Response
	if page {
		response, err = r.navigate(reg, request, kind, extra, send)
	} else {
		response, err = r.sendWithCookies(reg, request, kind, extra, send)
	}
	if err != nil {
		return nil, nil, err
	}
	trace.ReadingBody()
	limit := int64(8 << 20)
	if telemetry {
		limit = maxTelemetryBytes + 1
	}
	data, readErr := io.ReadAll(io.LimitReader(response.Body, limit))
	_ = response.Body.Close()
	if readErr != nil {
		return response, nil, failure(readErr)
	}
	// The same Meta security decision can interrupt any business step.
	// Stop before endpoint-specific HTTP handling can turn it into a
	// transport, OTP, disclosure or workspace error.
	if !telemetry && webCheckpoint(response.StatusCode, data) {
		return response, nil, regErr(http.StatusConflict, "muse_confirm_challenge", "需要在 Meta 网页完成安全验证", false).withResponse(response, data)
	}
	if page && r.cfg.FalcoEnabled {
		if user := parseFalcoUser(string(data)); user != nil {
			reg.FalcoUser = user
		}
	}
	return response, data, nil
}

func (r *Registrar) jsonBody(data []byte) map[string]any {
	var out map[string]any
	if json.Unmarshal(unframeJSON(data), &out) != nil {
		return nil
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
	if reg.SavedLoginID != "" {
		h["X-Hatch-Caa-Reg-Entry-Point"] = "aymh"
	}
	return h
}

// Eligibility depends on the failing phase, not just the HTTP status or
// error text. A proxy CONNECT 502 is not a 502 response from the site.
func failedProxyDial(err error) bool {
	var wire *ConnectionFailure
	var problem *RegistrationError
	if !errors.As(err, &wire) || wire.redirected || !errors.As(err, &problem) || len(wire.Phases) == 0 {
		return false
	}
	switch wire.Phases[len(wire.Phases)-1].Stage {
	case "connection", "dns", "tcp", "proxy_tls", "tunnel", "socks":
		switch problem.Code {
		case "muse_proxy_timeout", "muse_proxy_dns_failed", "muse_proxy_refused", "muse_proxy_unreachable", "muse_proxy_reset", "muse_proxy_eof":
			return true
		}
		status := ProxyConnectStatus(problem.Code)
		return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
	}
	return false
}

// No redirect or part of a response may have established a session on
// the old route. A TLS handshake closing early is still pre-response.
func (w *ConnectionFailure) beforeResponse() bool {
	if w.redirected || len(w.Phases) == 0 {
		return false
	}
	for _, phase := range w.Phases {
		if phase.Stage == "headers" || phase.Stage == "body" {
			return false
		}
	}
	return true
}

func (r *Registrar) openHome(ctx context.Context, reg *RegistrationState, backups []TaskProxy, switched func(TaskProxy, TaskProxy, error)) error {
	if err := r.PreflightHome(ctx, reg, backups, switched); err != nil {
		return err
	}
	reg.homeReady = false
	return ctx.Err()
}

// Start performs GET /, restart and send-otp. The email provider must have
// resolved reg.Email/Mailbox before this call.
func (r *Registrar) Start(ctx context.Context, reg *RegistrationState, email string, log func(string)) (*RegisterStartResult, error) {
	return r.StartWithFallback(ctx, reg, email, log, nil, nil)
}

// StartWithFallback can change the route only before the first response to the
// initial page GET. No account state, POST or access decision is ever replayed.
func (r *Registrar) StartWithFallback(ctx context.Context, reg *RegistrationState, email string, log func(string), backups []TaskProxy, switched func(TaskProxy, TaskProxy, error)) (*RegisterStartResult, error) {
	count, err := r.PrepareRegistration(ctx, reg, email, log, backups, switched)
	if err != nil {
		return nil, err
	}
	return r.SendOTP(ctx, reg, count, log)
}

// PrepareRegistration opens the site and initializes auth, without sending a code.
func (r *Registrar) PrepareRegistration(ctx context.Context, reg *RegistrationState, email string, log func(string), backups []TaskProxy, switched func(TaskProxy, TaskProxy, error)) (int, error) {
	reg.Email = strings.TrimSpace(email)
	if log == nil {
		log = func(string) {}
	}
	if err := r.openHome(ctx, reg, backups, switched); err != nil {
		return 0, err
	}
	log("open_home OK")

	savedCount, err := r.restartAuth(ctx, reg, log)
	if err != nil {
		return 0, err
	}
	if r.cfg.CaaEnabled {
		r.caaPageShown(ctx, reg)
		r.caaFocus(ctx, reg)
		r.caaContinueClicked(ctx, reg)
		r.caaRegistrationStart(ctx, reg)
	}

	return savedCount, nil
}

// Registration, review and sign-in use one restart parser. Only a
// successful, complete response may advance to dispatch.
func (r *Registrar) restartAuth(ctx context.Context, reg *RegistrationState, log func(string)) (int, error) {
	reg.WaterfallID = uuid.NewString()
	resp, body, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/native/restart", "json", []byte("{}"), map[string]string{
		"X-Hatch-Waterfall-Id": reg.WaterfallID,
	})
	if err != nil {
		return 0, err
	}
	out, err := r.nativeReply(resp, body)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusCreated {
		return 0, startHTTPError(resp, body, "muse_restart_failed")
	}
	token := strField(out, "csrf_token")
	if !validResponse(out) || strings.TrimSpace(token) == "" {
		return 0, regErr(http.StatusBadGateway, "muse_restart_invalid", "restart 未返回有效会话", false).withResponse(resp, body)
	}
	saved := asList(out["saved_accounts"])
	if reg.savedLogin {
		reg.SavedLoginID = savedLoginMatch(saved, reg.Email, reg.FrlAccountID)
		if reg.SavedLoginID == "" {
			return 0, regErr(http.StatusConflict, "saved_account_unavailable", "无法唯一匹配已保存账号，请改用邮箱登录", false).withResponse(resp, body)
		}
	}
	reg.CSRFToken, reg.savedAccounts = token, saved
	reg.step("auth_ready")
	log(fmt.Sprintf("restart OK（saved_accounts=%d）", len(saved)))
	return len(saved), nil
}

func (r *Registrar) SendOTP(ctx context.Context, reg *RegistrationState, savedCount int, log func(string)) (*RegisterStartResult, error) {
	if log == nil {
		log = func(string) {}
	}
	startResult, err := r.sendOTP(ctx, reg, log)
	if err != nil {
		return nil, err
	}
	startResult.SavedAccountsCount = savedCount
	return startResult, nil
}

// Use the same JSON framing for dispatch, confirmation and diagnostics.
func unframeJSON(data []byte) []byte {
	data = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(data), []byte("\xef\xbb\xbf")))
	return bytes.TrimSpace(bytes.TrimPrefix(data, []byte("for (;;);")))
}

func (r *Registrar) sendOTP(ctx context.Context, reg *RegistrationState, log func(string)) (*RegisterStartResult, error) {
	path := "/api/auth/native/send-otp"
	body := map[string]any{"contact_point": reg.Email}
	if reg.SavedLoginID != "" {
		path = "/api/auth/native/saved-account-otp"
		body = map[string]any{"account_cuid": reg.SavedLoginID}
	} else if region := r.region(reg); region != "" {
		body["region"] = region
	}
	payload, _ := json.Marshal(body)
	reg.OTPSendAttempted = true
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+path, "json", payload, r.authHeaders(reg))
	if err != nil {
		return nil, err
	}
	out, err := r.nativeReply(resp, data)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 500 && (out["otp_sent"] == false || out["success"] == false) {
		return nil, regErr(http.StatusForbidden, "muse_dispatch_rejected", "Muse 未接受发码请求", false).withResponse(resp, data)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, startHTTPError(resp, data, "muse_send_otp_failed")
	}
	confirmed := validOTPDispatch(out)
	pending := !confirmed && resp.StatusCode == http.StatusCreated &&
		reg.EmailProvider == "manual" && reg.SavedLoginID == "" && manualOTPReceipt(out)
	if (!confirmed && !pending) || (reg.SavedLoginID != "" && out["flow"] == "register") {
		return nil, regErr(http.StatusBadGateway, "muse_send_otp_failed", "上游未确认验证码已发送", false).withResponse(resp, data)
	}
	result := &RegisterStartResult{
		DispatchPending:   pending,
		Flow:              strField(out, "flow"),
		HasMuseAccount:    boolField(out, "has_muse_account"),
		RegistrationState: strField(out, "registration_state"),
	}
	reg.Flow = result.Flow
	reg.HasMuseAccount = result.HasMuseAccount
	reg.step(result.DispatchStep())
	if pending {
		log("send-otp accepted; awaiting manual code")
	} else {
		log(fmt.Sprintf("send-otp OK flow=%s has_muse_account=%v", result.Flow, result.HasMuseAccount))
	}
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

func (r *Registrar) ConfirmAndComplete(ctx context.Context, reg *RegistrationState, code string, profile RegistrationProfile, inviteCodes []string, log func(string)) (_ *RegistrationResult, err error) {
	// A destination alone is insufficient when a later validation fails.
	defer func() {
		if err != nil && reg.Outcome == accountdomain.MuseProduct {
			reg.Outcome = accountdomain.MuseFail
		}
	}()
	if log == nil {
		log = func(string) {}
	}
	if r.cfg.CaaEnabled {
		r.caaOTPTyped(ctx, reg)
	}
	confirmData, err := r.confirmOTP(ctx, reg, code)
	if err != nil {
		return nil, err
	}
	if reg.HasMuseAccount || reg.Existing || reg.Flow == "login" {
		return nil, regErr(http.StatusConflict, "already_registered", "此邮箱已有账号，已停止注册", true).withJSON(confirmData)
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
		r.caaOTPSuccess(ctx, reg)
	}
	profile = defaultProfile(profile)
	if r.cfg.CaaEnabled {
		r.caaBirthdayStart(ctx, reg)
		r.caaBirthdayNext(ctx, reg)
	}
	completionBody, _ := json.Marshal(map[string]any{
		"date_of_birth": profile.DateOfBirth, "first_name": profile.FirstName, "last_name": profile.LastName,
		"tos_content_version": reg.TOSContentVersion, "remember_device": true,
	})
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/native/register-completion", "json", completionBody, r.authHeaders(reg))
	if err != nil {
		return nil, err
	}
	completionData, err := r.nativeReply(resp, data)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		switch resp.StatusCode {
		case http.StatusForbidden:
			return nil, regErr(resp.StatusCode, "registration_blocked", "Muse 拒绝了本次注册", false).withResponse(resp, data)
		case http.StatusBadRequest:
			return nil, regErr(resp.StatusCode, "invalid_request", "上游请求未成功", false).withResponse(resp, data)
		default:
			return nil, regErr(resp.StatusCode, "muse_register_completion_failed", "上游请求未成功", false).withResponse(resp, data)
		}
	}
	if sessionConflict(completionData) {
		return nil, regErr(http.StatusConflict, "muse_confirm_conflict", "创建结果与下一步状态冲突", false).withResponse(resp, data)
	}
	session := asMap(completionData["auth_meta_session"])
	if !validResponse(completionData) || !validResponse(session) {
		return nil, regErr(http.StatusBadGateway, "muse_register_completion_failed", "上游未确认账号创建结果", false).withResponse(resp, data)
	}
	reg.FrlAccessToken = strings.TrimSpace(strField(session, "frl_access_token"))
	reg.FrlAccountID = strField(session, "frl_account_id")
	if reg.FrlAccessToken == "" {
		return nil, regErr(http.StatusBadGateway, "muse_register_no_frl", "register-completion 未返回 frl_access_token", false).withResponse(resp, data)
	}
	reg.step("created")
	log(fmt.Sprintf("register-completion OK account_id=%s", reg.FrlAccountID))
	if r.cfg.CaaEnabled {
		r.caaCreateSuccess(ctx, reg, reg.FrlAccountID)
		r.caaLoginSuccess(ctx, reg, reg.FrlAccountID)
	}

	if err := r.bootstrapSession(ctx, reg, log); err != nil {
		return nil, err
	}
	if !reg.hasDisclosure() {
		if err := r.fetchDisclosure(ctx, reg); err != nil {
			return nil, err
		}
	}
	// save-account is best effort before /access.
	if _, _, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/save-account", "json", nil, nil); err != nil {
		if verificationStop(err) {
			return nil, err
		}
		log("save-account 失败: " + err.Error())
	}
	// The first snapshot is a precondition, not the registration result.
	if err := r.checkRegistrationAccess(ctx, reg, false); err != nil {
		if err := r.retryAccessWithSID(ctx, reg, false, err, "geo_blocked"); err != nil {
			return nil, err
		}
	}
	// Waitlist can be tied to the sticky exit. Rotate the session id on the
	// same route and re-read /access. Checkpoint outcomes (age, face, other
	// verification cards) require a human and must not rotate or recheck.
	for reg.Outcome == accountdomain.MuseWaitlist {
		if !r.rotateSID(reg, "waitlist") {
			break
		}
		if !waitForProxyRotation(ctx) {
			return nil, ctx.Err()
		}
		if err := r.checkRegistrationAccess(ctx, reg, false); err != nil {
			if err := r.retryAccessWithSID(ctx, reg, false, err, "geo_blocked"); err != nil {
				return nil, err
			}
		}
	}
	reg.step("access")
	if reg.Outcome == accountdomain.MuseCheckpoint {
		return registrationSummary(reg), nil
	}
	if !reg.termsAccepted {
		if !reg.hasDisclosure() {
			setup, err := r.setupPage(ctx, reg)
			if err != nil && !disclosureUnavailable(err) {
				return nil, err
			}
			if err == nil && (setup.verification || (strings.EqualFold(strings.TrimSpace(setup.destination), "waitlist") && validAccessSnapshot("waitlist", setup.status))) {
				if err := setup.apply(reg, false); err != nil {
					return nil, err
				}
				if setup.verification && reg.Outcome == accountdomain.MuseCheckpoint {
					reg.step("access")
					return registrationSummary(reg), nil
				}
				if !setup.verification && strings.EqualFold(strings.TrimSpace(setup.destination), "waitlist") {
					reg.Outcome, reg.Checkpoint = accountdomain.MuseWaitlist, ""
					reg.step("access")
					return registrationSummary(reg), nil
				}
			}
		}
		if r.cfg.FalcoEnabled {
			r.sendRegistrationTelemetry(ctx, reg)
		}
		if err := r.acceptTOS(ctx, reg, log); err != nil {
			return nil, err
		}
	}
	verifyWorkspace, err := r.accessAfterTerms(ctx, reg)
	if err != nil {
		if err := r.retryAccessWithSID(ctx, reg, true, err, "geo_blocked"); err != nil {
			return nil, err
		}
	}
	// The first snapshot immediately after accepting terms can still show
	// the previous waitlist. Read once more; never replay registration or TOS.
	if reg.Outcome == accountdomain.MuseWaitlist {
		reg.step("waitlist_rechecking")
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
		if err := r.checkRegistrationAccess(ctx, reg, true); err != nil {
			if err := r.retryAccessWithSID(ctx, reg, true, err, "geo_blocked"); err != nil {
				return nil, err
			}
		}
	}
	// Still waitlisted: rotate the sticky SID and re-read /access. Only reads
	// are replayed, never registration or TOS. Checkpoint outcomes are final.
	for reg.Outcome == accountdomain.MuseWaitlist {
		if !r.rotateSID(reg, "waitlist") {
			break
		}
		reg.step("waitlist_rechecking")
		if !waitForProxyRotation(ctx) {
			return nil, ctx.Err()
		}
		if err := r.checkRegistrationAccess(ctx, reg, true); err != nil {
			if err := r.retryAccessWithSID(ctx, reg, true, err, "geo_blocked"); err != nil {
				return nil, err
			}
		}
	}
	if !verifyWorkspace {
		reg.step("access_rechecked")
		if reg.Outcome != accountdomain.MuseProduct {
			return registrationSummary(reg), nil
		}
	}
	if err := r.initializeWorkspace(ctx, reg, log); err != nil {
		return nil, err
	}
	if _, err := r.InviteInfo(ctx, reg, log); err != nil {
		return nil, err
	}
	log("invite OK")
	var attempts []InviteAttempt
	if len(inviteCodes) > 0 {
		redemption, err := r.redeemMany(ctx, reg, inviteCodes, log)
		if err != nil {
			return nil, err
		}
		attempts = redemption.Tried
		if redemption.InviteCode != "" {
			reg.step("invite_applied")
			reg.InviteCode = redemption.InviteCode
			// A redemption response is not proof of current product access.
			if err := r.checkRegistrationAccess(ctx, reg, true); err != nil {
				if err := r.retryAccessWithSID(ctx, reg, true, err, "geo_blocked"); err != nil {
					return nil, err
				}
			}
			reg.step("access_rechecked")
			for reg.Outcome == accountdomain.MuseWaitlist {
				if !r.rotateSID(reg, "waitlist") {
					break
				}
				if !waitForProxyRotation(ctx) {
					return nil, ctx.Err()
				}
				if err := r.checkRegistrationAccess(ctx, reg, true); err != nil {
					if err := r.retryAccessWithSID(ctx, reg, true, err, "geo_blocked"); err != nil {
						return nil, err
					}
				}
			}
			if reg.Outcome != accountdomain.MuseProduct {
				return registrationSummary(reg), nil
			}
			scratch, err := r.scratchInvite(ctx, reg)
			if err != nil {
				return nil, err
			}
			if code := strField(scratch, "code"); code != "" {
				reg.OwnInviteCode = code
				reg.OwnInviteMaxUses = intField(scratch, "max_uses")
				reg.OwnInviteUseCount = intField(scratch, "use_count")
				reg.OwnInviteRemaining = max(reg.OwnInviteMaxUses-reg.OwnInviteUseCount, 0)
			}
		} else {
			log(fmt.Sprintf("邀请码均不可用（最后原因: %s）", redemption.Reason))
		}
	}
	result := registrationSummary(reg)
	result.InviteTried = attempts
	return result, nil
}

func registrationSummary(reg *RegistrationState) *RegistrationResult {
	cookies := museCookies(reg.Cookies)
	return &RegistrationResult{
		Existing: reg.Existing, Email: reg.Email, FrlAccountID: reg.FrlAccountID,
		VMID: reg.VMID, VMName: reg.VMName, VMEndpoint: reg.VMEndpoint,
		InviteCode: reg.InviteCode, OwnInviteCode: reg.OwnInviteCode, OwnInviteMaxUses: reg.OwnInviteMaxUses,
		OwnInviteUseCount: reg.OwnInviteUseCount, OwnInviteRemaining: reg.OwnInviteRemaining,
		IdentityKey: reg.IdentityKey, Cookies: cookies, ExpiresAt: jarExpiry(cookies),
		HatchSess: cookieValue(cookies, cookieSession), FrlAccessToken: reg.FrlAccessToken, MetaCookies: metaCookies(reg.Cookies),
	}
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
	_, _, err := r.bootstrapLanding(ctx, reg, log)
	return err
}

// Return the final document to login callers. A successful redirect can
// already have delivered the only access decision for this navigation.
func (r *Registrar) bootstrapLanding(ctx context.Context, reg *RegistrationState, log func(string)) (*http.Response, []byte, error) {
	if reg.FrlAccessToken == "" {
		return nil, nil, regErr(http.StatusBadRequest, "muse_missing_frl", "缺少 frl_access_token", false)
	}
	form := url.Values{"frl_access_token": {reg.FrlAccessToken}}.Encode()
	resp, body, err := r.do(ctx, reg, http.MethodPost, r.bootstrapURL, "bootstrap", []byte(form), nil)
	if err != nil {
		return nil, nil, err
	}
	// As in the reference client, do not redirect the token-bearing POST.
	// Open its Location as a fresh GET, including for 307 and 308.
	if pageRedirect(resp.StatusCode) && resp.Header.Get("Location") != "" {
		next, err := resp.Location()
		if err != nil || ambiguousLocation(resp) {
			return nil, nil, startHTTPError(resp, body, "muse_bootstrap_redirect")
		}
		resp, body, err = r.do(ctx, reg, http.MethodGet, next.String(), "html_cross", nil, map[string]string{"Referer": r.siteURL + "/"})
		if err != nil {
			return nil, nil, err
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, regErr(resp.StatusCode, "muse_bootstrap_failed", "上游请求未成功", false).withResponse(resp, body)
	}
	// An authentication relay can finish on a different host. Only the
	// product's own document may supply the offer for first-time setup.
	reg.DisclosureText, reg.DisclosureVersion = "", ""
	if site, err := url.Parse(r.siteURL); err == nil && samePageOrigin(site, resp.Request.URL) {
		reg.DisclosureText, reg.DisclosureVersion = parseDisclosure(string(body))
	}
	if log != nil {
		log("bootstrap OK")
	}
	return resp, body, nil
}

func (r *Registrar) acceptTOS(ctx context.Context, reg *RegistrationState, log func(string)) error {
	text, version := reg.DisclosureText, reg.DisclosureVersion
	if strings.TrimSpace(text) == "" || strings.TrimSpace(version) == "" {
		// Match the reference client: a missing dynamic disclosure is not a
		// reason to abandon onboarding; use the known ROW offer.
		text, version = rowDisclosureText, rowDisclosureVersion
	}
	body, _ := json.Marshal(map[string]any{
		"saw_meta_ai_tos": false, "client_request_timestamp": strconv.FormatInt(time.Now().Unix(), 10),
		"entry_point": "web_onboarding_flow", "nux_type": "ROW",
		"disclosure_version": version, "disclosure_text": text,
	})
	reg.step("accepting_terms")
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/hatch/accept-tos", "json", body, map[string]string{
		"Referer": r.siteURL + "/access/disclosure",
	})
	if err != nil {
		return err
	}
	reply, err := r.nativeReply(resp, data)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK || !validResponse(reply) || !boolField(reply, "success") {
		return regErr(http.StatusBadGateway, "muse_accept_tos_failed", "未能确认服务条款", false).withResponse(resp, data)
	}
	reg.step("terms")
	if log != nil {
		log("accept-tos OK")
	}
	return nil
}

func (r *Registrar) redeemMany(ctx context.Context, reg *RegistrationState, codes []string, log func(string)) (*InviteRedeemResult, error) {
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
			if verificationStop(err) {
				return nil, err
			}
			tried = append(tried, InviteAttempt{Code: code, Reason: "error:" + err.Error()})
			lastReason = "error"
			continue
		}
		payload := r.jsonBody(data)
		if resp.StatusCode == http.StatusOK && validResponse(payload) && boolField(payload, "success") {
			reason := strField(payload, "redemptionStatus")
			if reason == "" {
				reason = "redeemed"
			}
			tried = append(tried, InviteAttempt{Code: code, OK: true, Reason: reason})
			log(fmt.Sprintf("redeem %s OK reason=%s", code, reason))
			return &InviteRedeemResult{Tried: tried, InviteCode: code, Reason: reason}, nil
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
			return &InviteRedeemResult{Tried: tried, Reason: reason}, nil
		}
		if reason == "used_up" || reason == "invalid" {
			continue
		}
	}
	return &InviteRedeemResult{Tried: tried, Reason: lastReason}, nil
}

func (r *Registrar) scratchInvite(ctx context.Context, reg *RegistrationState) (map[string]any, error) {
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/hatch/invite", "json", nil, nil)
	if verificationStop(err) {
		return nil, err
	}
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil, nil
	}
	info := r.jsonBody(data)
	if !validResponse(info) {
		return nil, nil
	}
	return info, nil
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
