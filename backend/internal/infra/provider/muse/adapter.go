package muse

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	egressdomain "github.com/chenyme/grok2api/backend/internal/domain/egress"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
	"github.com/chenyme/grok2api/backend/internal/pkg/netguard"
)

var scope = egressdomain.Scope(account.ProviderMuse)

// RemoteFetcher downloads a client's https attachment (with SSRF protection).
type RemoteFetcher func(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error)

// AssetStore archives generated images and videos where the gateway serves them.
type AssetStore interface {
	provider.ImageAssetStore
	SaveVideo(ctx context.Context, jobID, contentType string, body io.Reader) (media.Asset, error)
}

// Adapter serves Muse chat, images and videos through Hatch or Chrome.
type Adapter struct {
	mu          sync.RWMutex
	cfg         Config
	egress      *infraegress.Manager
	cipher      *security.Cipher
	assets      AssetStore
	fetchRemote RemoteFetcher
	public      *http.Client
	browser     interface {
		engine
		refreshPageLimit()
	}
	logger       *slog.Logger
	cookieStore  CookieStore
	accountProxy func(context.Context, account.Credential) (string, string, error)
	// sessionURL renews the session cookie and wakeURL starts the cloud VM;
	// fields for tests.
	sessionURL, wakeURL, gatewayURL, bootstrapURL string

	earlyMu       sync.Mutex
	earlyRenewals map[uint64]time.Time // last early login renewal per account
}

// NewAdapter builds the Muse adapter. fetchRemote nil accepts only data URI inputs.
func NewAdapter(cfg Config, egress *infraegress.Manager, cipher *security.Cipher, assets AssetStore, fetchRemote RemoteFetcher) *Adapter {
	a := &Adapter{cfg: cfg, egress: egress, cipher: cipher, assets: assets, fetchRemote: fetchRemote, sessionURL: "https://muse.ai/api/session", wakeURL: "https://muse.ai/api/hatch/vm/wake", bootstrapURL: "https://auth.meta.com/hatch/session/bootstrap/"}
	a.browser = newBrowserEngine(a.config, a.log)
	a.public = netguard.NewPublicClient()
	check := a.public.CheckRedirect
	a.public.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !allowedMediaPort(req.URL) {
			return http.ErrUseLastResponse
		}
		return check(req, via)
	}
	return a
}

// CookieStore reads the active account after the page queue and conditionally
// saves rotations without changing authorization, expiry or refresh health.
type CookieStore interface {
	GetCredentialMaterial(context.Context, uint64, account.Provider) (account.CredentialMaterial, error)
	CommitMuseCookieRotation(ctx context.Context, expected account.Credential, encryptedJar string) error
}

func (a *Adapter) SetCookieStore(store CookieStore) { a.cookieStore = store }

func (a *Adapter) Provider() account.Provider { return account.ProviderMuse }

func (a *Adapter) SetLogger(logger *slog.Logger) { a.logger = logger }

func (a *Adapter) log() *slog.Logger {
	if a.logger != nil {
		return a.logger
	}
	return slog.Default()
}

func (a *Adapter) UpdateConfig(cfg Config) {
	a.mu.Lock()
	a.cfg = cfg
	a.mu.Unlock()
	if a.browser != nil {
		a.browser.refreshPageLimit()
	}
}

func (a *Adapter) config() Config {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg
}

// TestBrowser checks that an unsaved DevTools endpoint answers like the engine needs.
func (a *Adapter) TestBrowser(ctx context.Context, endpoint string) error {
	return probeBrowser(ctx, endpoint)
}

// Keep mode selection here. In particular, neither a failed upload nor
// a lost acknowledgement may cause a second send via the other engine.
func (a *Adapter) client() client {
	cfg := a.config()
	if cfg.UseBrowser {
		return client{
			engine: a.browser, fetchRemote: a.fetchRemote,
			fileLimit: media.MaxInputAssetBytes, numberFiles: true,
			quotaConcurrency: max(1, cfg.maxPages()-1), // reserve a foreground page
		}
	}
	return client{
		engine: protocolEngine{
			siteURL:    strings.TrimSuffix(a.sessionURL, "/api/session"),
			gatewayURL: a.gatewayURL, public: a.public, subscriptionActionID: cfg.SubscriptionActionID,
		},
		fetchRemote: a.fetchRemote, fileLimit: maxInputTotalBytes,
		quotaConcurrency: 4,
	}
}

// SetAccountProxy wires the account route lookup once at startup.
func (a *Adapter) SetAccountProxy(resolve func(context.Context, account.Credential) (encryptedURL, affinity string, err error)) {
	a.accountProxy = resolve
}

func (a *Adapter) acquireAccount(ctx context.Context, credential account.Credential) (*infraegress.Lease, error) {
	if credential.EgressNodeID == 0 && a.accountProxy != nil && credential.ID != 0 {
		encrypted, affinity, err := a.accountProxy(ctx, credential)
		if err != nil {
			return nil, err
		}
		if encrypted != "" || affinity == "direct" {
			return a.egress.AcquireStandalone(ctx, scope, affinity, encrypted)
		}
	}
	return a.egress.AcquireCredential(ctx, scope, credential)
}

// Hold the account route through bootstrap, submission and download.
func (a *Adapter) withSession(ctx context.Context, credential account.Credential, fn func(context.Context, session) error) error {
	lease, err := a.acquireAccount(ctx, credential)
	if err != nil {
		return err
	}
	defer lease.Release()
	openProxy := func(ctx context.Context) (string, func(), error) {
		proxy, err := a.egress.AcquireBrowserProxy(ctx, lease)
		if err != nil {
			if ctx.Err() != nil {
				return "", nil, ctx.Err()
			}
			return "", nil, &museError{status: http.StatusServiceUnavailable, code: "browser_proxy_unavailable", message: err.Error(), requestScoped: true}
		}
		return proxy.ProxyServer, proxy.Release, nil
	}
	s := session{lease: lease, AccountID: credential.ID, OpenProxy: openProxy, Timezone: usTimezones[credential.ID%uint64(len(usTimezones))]}
	if a.cookieStore != nil && credential.ID != 0 {
		s.Load = a.loadSession
	} else {
		s.Identity = a.identityOf(credential)
		s.Cookies, err = a.jar(credential.EncryptedAccessToken)
		if err != nil {
			return err
		}
	}
	return fn(ctx, s)
}

// A queued page may start minutes after selection. Each page owns its own
// expected version, updated after each successful rotation.
func (a *Adapter) loadSession(ctx context.Context, s *session) error {
	material, err := a.cookieStore.GetCredentialMaterial(ctx, s.AccountID, account.ProviderMuse)
	if err != nil {
		return err
	}
	current, ok := material.ApplyTo(account.Credential{ID: s.AccountID, Provider: account.ProviderMuse})
	if !ok {
		return account.ErrReauthRequired
	}
	s.Cookies, err = a.jar(current.EncryptedAccessToken)
	if err != nil {
		return err
	}
	s.Identity = a.identityOf(current)
	s.Save = func(ctx context.Context, updated []cookie) error {
		return a.keepRotation(ctx, &current, s.Cookies, updated)
	}
	return nil
}

// identityOf is the browser identity stored with the account. An account
// stored without one gets a stable pick by its ID.
func (a *Adapter) identityOf(credential account.Credential) browserIdentity {
	if credential.EncryptedState != "" {
		if raw, err := a.cipher.Decrypt(credential.EncryptedState); err == nil {
			var state map[string]string
			if json.Unmarshal([]byte(raw), &state) == nil {
				if identity, ok := identityByKey(state[stateBrowser]); ok {
					if isLegacyIdentityKey(identity.Key) && credential.ID != 0 {
						return derivedBrowserIdentity(fmt.Sprintf("muse-account:%d:%s", credential.ID, identity.Key))
					}
					return identity
				}
			}
		}
	}
	if credential.ID != 0 {
		return derivedBrowserIdentity(fmt.Sprintf("muse-account:%d", credential.ID))
	}
	return derivedBrowserIdentity("muse-account:0")
}

// jar decrypts a stored cookie jar.
func (a *Adapter) jar(encrypted string) ([]cookie, error) {
	if encrypted == "" {
		return nil, &museError{status: http.StatusUnauthorized, code: "invalid_credential", message: "Muse 账号没有 Cookie"}
	}
	raw, err := a.cipher.Decrypt(encrypted)
	if err != nil {
		return nil, err
	}
	return decodeMuseJar(raw)
}

// Old records can contain cookies from several sites. Restrict them before
// any header rendering, browser use or export, not only at import time.
func decodeMuseJar(raw string) ([]cookie, error) {
	var jar []cookie
	if err := json.Unmarshal([]byte(raw), &jar); err != nil {
		return nil, fmt.Errorf("decode muse cookie jar: %w", err)
	}
	return slices.DeleteFunc(jar, outsideMuse), nil
}

func encodeJar(jar []cookie) (string, error) {
	data, err := json.Marshal(jar)
	return string(data), err
}

func (a *Adapter) encryptJar(jar []cookie) (string, error) {
	encoded, err := encodeJar(jar)
	if err != nil {
		return "", err
	}
	return a.cipher.Encrypt(encoded)
}

// cookieValue returns the named cookie's value.
func cookieValue(jar []cookie, name string) string {
	for _, value := range jar {
		if value.Name == name {
			return value.Value
		}
	}
	return ""
}

// cookieHeader renders the jar as a Cookie request header.
func cookieHeader(jar []cookie) string {
	parts := make([]string, 0, len(jar))
	now := float64(time.Now().Unix())
	for _, value := range jar {
		if value.Name != "" && value.Value != "" && (value.Expires <= 0 || value.Expires > now) {
			parts = append(parts, value.Name+"="+value.Value)
		}
	}
	return strings.Join(parts, "; ")
}

// transportError is an egress failure: no upstream response arrived.
type transportError struct{ err error }

func (e *transportError) Error() string { return "muse transport error: " + e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }
