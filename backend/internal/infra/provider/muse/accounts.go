package muse

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
)

// The login cookie that /api/session needs; the 48-hour hatch_vml is minted from it.
const (
	cookieSession = "hatch_sess"
	cookieVML     = "hatch_vml"
	cookieGateway = "hatch_gw"
)

var sessionCookieNames = [...]string{cookieSession, cookieGateway, cookieVML}

// --- credential import / export (CredentialCodecAdapter) ---

// importRecord is this service's export line; Cookie also accepts a header string.
type importRecord struct {
	Cookies []cookie `json:"cookies,omitempty"`
	Cookie  string   `json:"cookie,omitempty"`
	Name    string   `json:"name,omitempty"`
	Email   string   `json:"email,omitempty"`
	// Browser is the account's browser identity, exported so it survives a
	// move to another instance.
	Browser string `json:"browser,omitempty"`
	// FRLToken/BoundEmail and Meta cookies allow rebind without re-registering
	// when importing accounts exported by the Python/reference tool.
	FRLToken   string `json:"frl_access_token,omitempty"`
	BoundEmail string `json:"bound_email,omitempty"`
}

// metaCookies keeps Meta-domain cookies (auth.meta.com / .meta.com) separate
// from the Muse cookie jar so Accounts Center rebind can reuse them.
func metaCookies(jar []cookie) []cookie {
	out := make([]cookie, 0, len(jar))
	for _, c := range jar {
		if c.Name == "" || c.Value == "" {
			continue
		}
		domain := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
		if domain != "meta.com" && !strings.HasSuffix(domain, ".meta.com") {
			continue
		}
		out = append(out, c)
	}
	return out
}

// ParseImportedCredentials accepts a Cookie-Editor JSON export (one account),
// JSON/JSONL records of this service's export, or one Cookie header per line
// ("label | " prefix optional). Each account needs hatch_sess; whether it
// still works is checked by PrepareImportedCredential.
func (a *Adapter) ParseImportedCredentials(data []byte) ([]provider.CredentialSeed, error) {
	trimmed := strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff"))
	if trimmed == "" {
		return nil, nil
	}
	var records []importRecord
	switch {
	case isCookieExport(trimmed):
		var jar []cookie
		if err := json.Unmarshal([]byte(trimmed), &jar); err != nil {
			return nil, fmt.Errorf("解析 Muse Cookie 导出: %w", err)
		}
		records = []importRecord{{Cookies: jar}}
	case trimmed[0] == '{' || trimmed[0] == '[':
		var err error
		if records, err = provider.DecodeCredentialJSONEntries[importRecord]([]byte(trimmed), string(account.ProviderMuse), 0); err != nil {
			return nil, fmt.Errorf("解析 Muse 账号 JSON: %w", err)
		}
	default:
		for _, line := range strings.Split(trimmed, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			record := importRecord{Cookie: line}
			// A "|" inside the cookie is not a separator: the label has no "=".
			if label, rest, ok := strings.Cut(line, "|"); ok && !strings.Contains(label, "=") {
				record = importRecord{Name: strings.TrimSpace(label), Cookie: strings.TrimSpace(rest)}
			}
			records = append(records, record)
		}
	}
	seeds := make([]provider.CredentialSeed, 0, len(records))
	for _, record := range records {
		rawJar := record.Cookies
		if len(rawJar) == 0 {
			rawJar = parseCookieHeader(record.Cookie)
		}
		metaJar := metaCookies(rawJar)
		jar := museCookies(rawJar)
		sess := cookieValue(jar, cookieSession)
		if sess == "" {
			continue
		}
		encoded, err := encodeJar(jar)
		if err != nil {
			return nil, err
		}
		// A label that is itself an address is the login email; without it
		// the account could not be signed in again.
		email := cmp.Or(strings.TrimSpace(record.Email), strings.TrimSpace(record.BoundEmail), account.EmailFromName(record.Name))
		seed := provider.CredentialSeed{
			Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth,
			Name: strings.TrimSpace(record.Name), Email: email,
			SourceKey:   "muse:" + security.HashToken(sess)[:24],
			AccessToken: encoded, RefreshToken: encoded,
		}
		state := map[string]string{}
		if _, ok := identityByKey(record.Browser); ok {
			state[stateBrowser] = record.Browser
		}
		if token := strings.TrimSpace(record.FRLToken); token != "" {
			state["frl_access_token"] = token
		}
		if bound := strings.TrimSpace(record.BoundEmail); bound != "" {
			state["bound_email"] = bound
		}
		if len(metaJar) > 0 {
			if encodedMeta, err := json.Marshal(metaJar); err == nil {
				state["meta_cookies"] = string(encodedMeta)
			}
		}
		if len(state) > 0 {
			seed.State = state
		}
		seeds = append(seeds, seed)
	}
	if len(seeds) == 0 {
		return nil, errors.New("没有找到有效的 Muse Cookie（需要包含 hatch_sess）")
	}
	return seeds, nil
}

// isCookieExport recognizes a browser extension export: a JSON array of
// cookie objects (name + value), not of account records.
func isCookieExport(text string) bool {
	if !strings.HasPrefix(text, "[") {
		return false
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &items) != nil || len(items) == 0 {
		return false
	}
	for _, item := range items {
		_, name := item["name"]
		_, value := item["value"]
		_, records := item["cookies"]
		if !name || !value || records {
			return false
		}
	}
	return true
}

// parseCookieHeader turns "a=1; b=2" into cookies with the domains muse.ai
// sets: host-only for __Host- cookies and hatch_native_auth_device, the
// whole site for the rest.
func parseCookieHeader(header string) []cookie {
	header = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(header), "Cookie:"))
	var jar []cookie
	for _, part := range strings.Split(header, ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || name == "" || value == "" {
			continue
		}
		item := cookie{Name: name, Value: value, Domain: ".muse.ai", Path: "/", Secure: true}
		if strings.HasPrefix(name, "__Host-") || name == "hatch_native_auth_device" {
			item.Domain, item.HostOnly = "muse.ai", true
		}
		jar = append(jar, item)
	}
	return jar
}

func outsideMuse(value cookie) bool {
	domain := strings.ToLower(strings.TrimPrefix(value.Domain, "."))
	return value.Name == "" || (value.Domain != "" && domain != "muse.ai" && !strings.HasSuffix(domain, ".muse.ai"))
}

// museCookies keeps only muse.ai cookies, last one wins per name and domain.
func museCookies(jar []cookie) []cookie {
	var out []cookie
	for _, value := range jar {
		if outsideMuse(value) {
			continue
		}
		if value.Domain == "" {
			value.Domain = ".muse.ai"
		}
		if value.Path == "" {
			value.Path = "/"
		}
		out = upsertCookie(out, value)
	}
	return out
}

func upsertCookie(jar []cookie, value cookie) []cookie {
	// A pasted header has no domain metadata. If Muse subsequently sets a
	// host-only login cookie, don't keep sending the old domain value first.
	sessionCookie := slices.Contains(sessionCookieNames[:], value.Name) && value.Path == "/" &&
		(value.Domain == "muse.ai" || value.Domain == ".muse.ai")
	for index, existing := range jar {
		if existing.Name == value.Name && (sessionCookie || existing.HostOnly == value.HostOnly) {
			jar[index] = value
			if sessionCookie {
				tail := slices.DeleteFunc(jar[index+1:], func(c cookie) bool { return c.Name == value.Name })
				jar = jar[:index+1+len(tail)]
			}
			return jar
		}
	}
	return append(jar, value)
}

// A Muse download is not a backup of other providers' login sessions.
// Keep the allowlist independent of future fields added to encrypted state.
func (*Adapter) ExportableCredentialState(state map[string]string) map[string]string {
	return map[string]string{stateBrowser: state[stateBrowser], "bound_email": state["bound_email"]}
}

// MarshalCredentials encodes one JSON line per account. Account downloads
// must apply ExportableCredentialState before passing their seeds here.
func (a *Adapter) MarshalCredentials(values []provider.CredentialSeed) ([]byte, error) {
	var builder strings.Builder
	for _, seed := range values {
		jar, err := decodeMuseJar(seed.RefreshToken)
		if err != nil {
			return nil, err
		}
		var metaJar []cookie
		if raw := seed.State["meta_cookies"]; raw != "" {
			_ = json.Unmarshal([]byte(raw), &metaJar)
		}
		allCookies := append(append([]cookie(nil), jar...), metaJar...)
		encoded, err := json.Marshal(importRecord{
			Cookies: allCookies, Name: seed.Name, Email: seed.Email, Browser: seed.State[stateBrowser],
			FRLToken: seed.State["frl_access_token"], BoundEmail: seed.State["bound_email"],
		})
		if err != nil {
			return nil, err
		}
		builder.Write(encoded)
		builder.WriteByte('\n')
	}
	return []byte(builder.String()), nil
}

// PrepareImportedCredential checks the session with muse.ai before the
// account is stored, keeps the freshly minted hatch_vml and fixes the
// account's browser identity: the imported one, else the existing account's,
// else a random one.
func (a *Adapter) PrepareImportedCredential(ctx context.Context, seed provider.CredentialSeed) (provider.CredentialSeed, error) {
	jar, err := decodeMuseJar(seed.RefreshToken)
	if err != nil || cookieValue(jar, cookieSession) == "" {
		return seed, &provider.CredentialRefreshError{Status: http.StatusBadRequest, Code: "muse_cookie_invalid", Message: "缺少 Muse 登录 Cookie（hatch_sess）"}
	}
	pending := a.pendingCredential(ctx, seed.SourceKey)
	identity, ok := identityByKey(seed.State[stateBrowser])
	switch {
	case ok && isLegacyIdentityKey(identity.Key):
		key := fmt.Sprintf("muse-import:%s:%s", seed.SourceKey, seed.Email)
		if pending.ID != 0 {
			key = fmt.Sprintf("muse-account:%d:%s", pending.ID, identity.Key)
		}
		identity = derivedBrowserIdentity(key)
	case ok:
	case pending.ID != 0:
		identity = a.identityOf(pending)
	default:
		identity = newBrowserIdentity()
	}
	if seed.State == nil {
		seed.State = map[string]string{}
	}
	seed.State[stateBrowser] = identity.Key
	info, jar, expiresAt, err := a.renewSession(ctx, pending, identity, jar)
	if err != nil {
		return seed, err
	}
	encoded, err := encodeJar(jar)
	if err != nil {
		return seed, err
	}
	seed.AccessToken, seed.RefreshToken, seed.ExpiresAt = encoded, encoded, expiresAt
	if info.VMID != "" {
		seed.UserID = info.VMID
	}
	return seed, nil
}

// pendingCredential gives an import without an account row its own sticky
// egress identity; re-importing an existing account keeps its egress.
func (a *Adapter) pendingCredential(ctx context.Context, key string) account.Credential {
	if existing, ok := infraegress.ExistingAccount(ctx); ok && existing.Provider == account.ProviderMuse {
		return existing
	}
	return account.Credential{Provider: account.ProviderMuse, EgressIdentity: "muse_pending_" + security.HashToken(key)[:24]}
}

// --- credential refresh (CredentialRefreshAdapter) ---

// RefreshCredential renews the session jar, including rotated login cookies.
func (a *Adapter) RefreshCredential(ctx context.Context, credential account.Credential) (provider.RefreshedCredential, error) {
	if credential.EncryptedRefreshToken == "" {
		return provider.RefreshedCredential{}, &provider.CredentialRefreshError{Code: "missing_refresh_token", Permanent: true}
	}
	jar, err := a.jar(credential.EncryptedRefreshToken)
	if err != nil {
		return provider.RefreshedCredential{}, err
	}
	_, updated, expiresAt, err := a.renewSession(ctx, credential, a.identityOf(credential), jar)
	if err != nil {
		// An unassigned workspace can still rotate login cookies. Report
		// the saved version so backoff is applied to that version only.
		if updated != nil && !slices.Equal(jar, updated) && credential.ID != 0 {
			if saveErr := a.keepRotation(ctx, &credential, jar, updated); saveErr != nil {
				return provider.RefreshedCredential{}, errors.Join(err, saveErr)
			}
			return provider.RefreshedCredential{
				EncryptedAccessToken: credential.EncryptedAccessToken, EncryptedRefreshToken: credential.EncryptedRefreshToken,
				RefreshTokenRotated: cookieValue(jar, cookieSession) != cookieValue(updated, cookieSession),
			}, err
		}
		return provider.RefreshedCredential{}, err
	}
	encrypted, err := a.encryptJar(updated)
	if err != nil {
		return provider.RefreshedCredential{}, err
	}
	return provider.RefreshedCredential{EncryptedAccessToken: encrypted, EncryptedRefreshToken: encrypted, ExpiresAt: expiresAt, RefreshTokenRotated: cookieValue(jar, cookieSession) != cookieValue(updated, cookieSession)}, nil
}

func (a *Adapter) CredentialMetadata(account.Credential) provider.CredentialMetadata {
	return provider.CredentialMetadata{CredentialKind: "muse-cookie"}
}

// --- account identity (AccountIdentityAdapter) ---

// SyncAccountIdentity reads the account's cloud VM id, the only stable id
// /api/session reports.
func (a *Adapter) SyncAccountIdentity(ctx context.Context, credential account.Credential) (provider.AccountIdentity, error) {
	jar, err := a.jar(credential.EncryptedAccessToken)
	if err != nil {
		return provider.AccountIdentity{}, err
	}
	info, updated, _, err := a.renewSession(ctx, credential, a.identityOf(credential), jar)
	if updated != nil {
		err = errors.Join(err, a.keepRotation(ctx, &credential, jar, updated))
	}
	if err != nil {
		return provider.AccountIdentity{}, err
	}
	return provider.AccountIdentity{UserID: info.VMID}, nil
}

// --- quota (QuotaAdapter) ---

func (a *Adapter) QuotaSyncConcurrency() int { return a.client().quotaConcurrency }

// A failed read leaves the previous snapshot intact.
func (a *Adapter) refreshMuseSession(ctx context.Context, credential account.Credential) (account.Credential, error) {
	if a.cipher == nil || a.egress == nil || strings.TrimSpace(credential.EncryptedState) == "" {
		return credential, errLoggedOut
	}
	plain, err := a.cipher.Decrypt(credential.EncryptedState)
	if err != nil {
		return credential, errLoggedOut
	}
	var state map[string]string
	if json.Unmarshal([]byte(plain), &state) != nil {
		return credential, errLoggedOut
	}
	frl := strings.TrimSpace(state["frl_access_token"])
	if frl == "" {
		return credential, errLoggedOut
	}
	site := strings.TrimSuffix(a.sessionURL, "/api/session")
	registrar := museregister.NewRegistrar(a.egress, museregister.RegisterConfig{SiteURL: site, BootstrapURL: a.bootstrapURL})
	reg, err := registrar.NewAccountState(
		credential, a.cipher, state["browser"], cmp.Or(state["muse_login_lang"], "en-US"), state["muse_login_region"], credential.EgressNodeID, fmt.Sprintf("quota-refresh-%d", credential.ID))
	if err != nil {
		return credential, err
	}
	// Use the same clean first-party bootstrap as a fresh reference client;
	// an expired hatch_sess must not be carried into the refresh attempt.
	reg.Cookies = nil
	reg.FrlAccessToken = frl
	if err := registrar.RefreshMuseSession(ctx, reg, nil); err != nil {
		return credential, err
	}
	jar, _, err := reg.MuseSession()
	if err != nil {
		return credential, err
	}
	encrypted, err := a.cipher.Encrypt(jar)
	if err != nil {
		return credential, err
	}
	updated := credential
	updated.EncryptedAccessToken, updated.EncryptedRefreshToken = encrypted, encrypted
	if a.cookieStore != nil && credential.ID != 0 {
		if err := a.cookieStore.CommitMuseCookieRotation(ctx, credential, encrypted); err != nil {
			return credential, err
		}
	}
	return updated, nil
}

func (a *Adapter) SyncQuota(ctx context.Context, credential account.Credential) (provider.QuotaSnapshot, error) {
	client := a.client()
	var read usage
	readOnce := func(c account.Credential) error {
		return a.withSession(ctx, c, func(ctx context.Context, s session) error {
			var err error
			read, err = client.Usage(ctx, s)
			return err
		})
	}
	err := readOnce(credential)
	if errors.Is(err, errLoggedOut) {
		if refreshed, refreshErr := a.refreshMuseSession(ctx, credential); refreshErr == nil {
			credential = refreshed
			err = readOnce(credential)
		}
	}
	if err != nil {
		return provider.QuotaSnapshot{}, classify(err)
	}
	now := time.Now().UTC()
	windows := []account.QuotaWindow{usageWindow(read, now)}
	if read.ExtraKnown {
		windows = append(windows, account.QuotaWindow{Mode: account.MuseExtra, Remaining: read.ExtraTokens, Source: account.QuotaSourceUpstream, SyncedAt: &now, UpdatedAt: now})
	}
	return provider.QuotaSnapshot{SyncedAt: now, Windows: windows}, nil
}

// usageWindow maps the reported percentage to a 100-point window.
func usageWindow(read usage, now time.Time) account.QuotaWindow {
	used := math.Min(100, math.Max(0, read.UsedPercent))
	window := account.QuotaWindow{
		Mode: quotaModeWeekly, Total: 100, Remaining: int(math.Ceil(100 - used)), UsagePercent: used,
		Source: account.QuotaSourceUpstream, SyncedAt: &now,
	}
	if !read.ResetAt.IsZero() {
		reset := read.ResetAt.UTC()
		window.ResetAt = &reset
	}
	return window
}

// QuotaModeSyncReadsSnapshot: SyncQuotaMode is a filtered SyncQuota, so
// post-request refreshes share the snapshot interval floor.
func (a *Adapter) QuotaModeSyncReadsSnapshot() {}

func (a *Adapter) SyncQuotaMode(ctx context.Context, credential account.Credential, mode string) (account.QuotaWindow, error) {
	if mode != quotaModeWeekly && mode != account.MuseExtra {
		return account.QuotaWindow{}, fmt.Errorf("%w: %s", account.ErrQuotaNotLimited, mode)
	}
	snapshot, err := a.SyncQuota(ctx, credential)
	if err != nil {
		return account.QuotaWindow{}, err
	}
	for _, w := range snapshot.Windows {
		if w.Mode == mode {
			return w, nil
		}
	}
	return account.QuotaWindow{}, account.ErrQuotaNotLimited
}

// ListModels: the catalog is static (models.go) and every account serves it.
func (a *Adapter) ListModels(context.Context, account.Credential) ([]string, error) {
	return nil, nil
}

// --- /api/session ---

type sessionInfo struct {
	Status   string `json:"status"`
	VMID     string `json:"vm_id"`
	VMState  string `json:"vm_state"`
	Endpoint string `json:"endpoint_url"`
}

func (a *Adapter) keepRotation(ctx context.Context, credential *account.Credential, before, after []cookie) error {
	if credential.ID == 0 || slices.Equal(before, after) {
		return nil
	}
	if a.cookieStore == nil {
		return errors.New("Muse Cookie 存储未配置")
	}
	encrypted, err := a.encryptJar(after)
	if err != nil {
		return err
	}
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := a.cookieStore.CommitMuseCookieRotation(persist, *credential, encrypted); err != nil {
		return err
	}
	credential.EncryptedAccessToken, credential.EncryptedRefreshToken = encrypted, encrypted
	return nil
}

// renewSession calls /api/session through the account's egress as the
// account's browser identity. muse.ai answers with a new 48-hour hatch_vml,
// merged into the jar; expiresAt is when it lapses. A 401 means hatch_sess is
// gone: the cookies must be imported again. A cloud VM that is not running is
// woken, so the next request does not wait for it.
func (a *Adapter) renewSession(ctx context.Context, credential account.Credential, identity browserIdentity, jar []cookie) (sessionInfo, []cookie, time.Time, error) {
	version := identity.versionFor(defaultChromeVersion)
	userAgent := identity.userAgent(version)
	lease, err := a.acquireAccount(infraegress.WithUserAgent(ctx, userAgent), credential)
	if err != nil {
		return sessionInfo{}, nil, time.Time{}, err
	}
	defer lease.Release()
	newRequest := func(method, target string, body io.Reader, jar []cookie) (*http.Request, error) {
		return siteRequest(ctx, identity, cmp.Or(lease.UserAgent, userAgent), method, target, body, jar)
	}
	request, err := newRequest(http.MethodGet, a.sessionURL, nil, jar)
	if err != nil {
		return sessionInfo{}, nil, time.Time{}, err
	}
	response, err := lease.Do(request)
	if err != nil {
		a.egress.FeedbackForScope(ctx, scope, lease.NodeID, 0, err)
		return sessionInfo{}, nil, time.Time{}, &transportError{err: err}
	}
	defer response.Body.Close()
	a.egress.FeedbackForScope(ctx, scope, lease.NodeID, response.StatusCode, nil)
	if response.Request != nil && response.Request.URL.String() != request.URL.String() {
		return sessionInfo{}, nil, time.Time{}, &provider.CredentialRefreshError{Code: "muse_session_redirected", Message: "Muse 会话检查被重定向，无法确认登录状态"}
	}
	switch {
	case response.StatusCode == http.StatusUnauthorized:
		a.logSessionCookies(credential.ID, "session_rejected", jar, jar)
		return sessionInfo{}, nil, time.Time{}, &provider.CredentialRefreshError{Status: response.StatusCode, Code: "refresh_token_invalidated", Message: "Muse 会话已失效，请重新导入 Cookie", Permanent: true}
	case response.StatusCode == http.StatusForbidden:
		// 403 is an egress, region or account restriction, not proof the cookies died.
		return sessionInfo{}, nil, time.Time{}, &provider.CredentialRefreshError{Status: response.StatusCode, Code: "muse_session_forbidden", Message: "muse.ai 拒绝了访问，请检查出口地区或账号状态"}
	case response.StatusCode != http.StatusOK:
		return sessionInfo{}, nil, time.Time{}, &provider.CredentialRefreshError{Status: response.StatusCode, Code: "muse_session_failed", Message: fmt.Sprintf("muse.ai /api/session 返回 HTTP %d", response.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return sessionInfo{}, nil, time.Time{}, &transportError{err: err}
	}
	var info sessionInfo
	if json.Unmarshal(body, &info) != nil || info.Status == "" {
		return sessionInfo{}, nil, time.Time{}, &provider.CredentialRefreshError{Status: response.StatusCode, Code: "muse_session_invalid_response", Message: "muse.ai 未返回有效的会话状态"}
	}
	updated := mergeSetCookies(jar, response.Cookies(), time.Now())
	if info.Status != "assigned" {
		a.logSessionCookies(credential.ID, "unassigned", jar, updated)
		unavailable := &provider.CredentialRefreshError{Status: response.StatusCode, Code: "muse_session_unassigned", Message: "muse.ai 暂未分配工作区"}
		// Only existing credential reads may persist partial rotations. An
		// import borrows the account's egress, not permission to replace it.
		return info, updated, time.Time{}, unavailable
	}
	if info.VMID != "" && info.VMState != "RUNNING" && info.VMState != "DISABLED" {
		updated = a.wakeVM(ctx, lease, newRequest, updated, credential.ID, info)
	}
	a.logSessionCookies(credential.ID, "session", jar, updated)
	return info, updated, jarExpiry(updated), nil
}

// wakeVM asks muse.ai to start the account's cloud VM, as the web app does on
// every page load. It is best effort: the next page load wakes it as well.
func (a *Adapter) wakeVM(ctx context.Context, lease *infraegress.Lease, newRequest func(string, string, io.Reader, []cookie) (*http.Request, error), jar []cookie, accountID uint64, info sessionInfo) []cookie {
	body, _ := json.Marshal(map[string]any{"vm_id": info.VMID, "retry_count": 0, "connect_attempt_id": uuid.NewString()})
	request, err := newRequest(http.MethodPost, a.wakeURL, bytes.NewReader(body), jar)
	if err != nil {
		return jar
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := lease.Do(request)
	if err != nil {
		a.log().Warn("muse_vm_wake_failed", "account_id", accountID, "vm_state", info.VMState, "error", err)
		return jar
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		a.log().Warn("muse_vm_wake_failed", "account_id", accountID, "vm_state", info.VMState, "status", response.StatusCode)
		return jar
	}
	a.log().Info("muse_vm_wake_requested", "account_id", accountID, "vm_state", info.VMState)
	return mergeSetCookies(jar, response.Cookies(), time.Now())
}

// mergeSetCookies applies Set-Cookie headers: a cookie without Domain is
// host-only, Max-Age<=0 deletes.
func mergeSetCookies(jar []cookie, updates []*http.Cookie, now time.Time) []cookie {
	jar = append([]cookie(nil), jar...)
	for _, update := range updates {
		item := cookie{Name: update.Name, Value: update.Value, Path: update.Path, HTTPOnly: update.HttpOnly, Secure: update.Secure, Domain: "muse.ai", HostOnly: true}
		if domain := strings.ToLower(strings.TrimPrefix(update.Domain, ".")); domain != "" {
			if domain != "muse.ai" {
				continue
			}
			item.Domain, item.HostOnly = "."+domain, false
		}
		if item.Path == "" {
			item.Path = "/"
		}
		switch update.SameSite {
		case http.SameSiteLaxMode:
			item.SameSite = "lax"
		case http.SameSiteStrictMode:
			item.SameSite = "strict"
		case http.SameSiteNoneMode:
			item.SameSite = "no_restriction"
		}
		if update.MaxAge < 0 || update.Value == "" || (update.MaxAge == 0 && !update.Expires.IsZero() && !update.Expires.After(now)) {
			kept := jar[:0]
			for _, existing := range jar {
				if existing.Name != item.Name || existing.HostOnly != item.HostOnly {
					kept = append(kept, existing)
				}
			}
			jar = kept
			continue
		}
		switch {
		case update.MaxAge > 0:
			item.Expires = float64(now.Add(time.Duration(update.MaxAge) * time.Second).Unix())
		case !update.Expires.IsZero():
			item.Expires = float64(update.Expires.Unix())
		}
		jar = upsertCookie(jar, item)
	}
	return jar
}

// jarExpiry is when hatch_vml lapses; without a dated one the account is
// renewed again within a day.
func jarExpiry(jar []cookie) time.Time {
	for _, value := range jar {
		if value.Name == cookieVML && value.Expires > float64(time.Now().Unix()) {
			return time.Unix(int64(value.Expires), 0).UTC()
		}
	}
	return time.Now().UTC().Add(24 * time.Hour)
}

func siteRequest(ctx context.Context, identity browserIdentity, userAgent, method, target string, body io.Reader, jar []cookie) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Origin", "https://muse.ai")
	request.Header.Set("Referer", "https://muse.ai/thread/new")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("Sec-Fetch-Mode", "cors")
	request.Header.Set("Sec-Fetch-Dest", "empty")
	for name, value := range identity.clientHints(identity.versionFor(defaultChromeVersion)) {
		request.Header.Set(name, value)
	}
	request.Header.Set("Cookie", cookieHeader(jar))
	return request, nil
}
