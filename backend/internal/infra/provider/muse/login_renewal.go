package muse

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

const (
	// The cookie is issued for 30 days, but muse.ai stops accepting it seven
	// days after sign-in, however often /api/session renews hatch_vml.
	loginCookieAge = 30 * 24 * time.Hour
	loginLifetime  = 7 * 24 * time.Hour
	// Scheduled renewals are at most a day apart: two chances before the end.
	loginRenewAge = loginLifetime - 48*time.Hour
	// Transient failures of the login renewal before the account is retired.
	loginRenewRetries = 3
	// Shorter than the daily renewal, so the second chance is not skipped.
	loginRenewInterval = 16 * time.Hour
)

// loginIssuedAt is when the login cookie was issued; zero when unknown.
func loginIssuedAt(jar []cookie) time.Time {
	for _, c := range jar {
		if c.Name == cookieSession && c.Expires > 0 {
			return time.Unix(int64(c.Expires), 0).UTC().Add(-loginCookieAge)
		}
	}
	return time.Time{}
}

// renewCredential renews the workspace cookie, and the login cookie before it
// lapses or once /api/session rejects it.
func (a *Adapter) renewCredential(ctx context.Context, credential account.Credential, jar []cookie) ([]cookie, time.Time, error) {
	identity := a.identityOf(credential)
	attempted := false
	if issued := loginIssuedAt(jar); !issued.IsZero() && time.Since(issued) >= loginRenewAge && a.mayRenewEarly(credential.ID) {
		attempted = true
		if fresh, expiresAt, err := a.replaceLogin(ctx, credential, identity, jar); err == nil {
			return fresh, expiresAt, nil
		} else if fresh != nil || ctx.Err() != nil {
			return fresh, time.Time{}, err
		} else {
			// The current login may still have days left.
			a.log().Warn("muse_login_renewal_failed", "account_id", credential.ID, "reason", err.Error())
		}
	}
	_, updated, expiresAt, err := a.renewSession(ctx, credential, identity, jar)
	if !sessionRejected(err) || attempted {
		return updated, expiresAt, err
	}
	fresh, expiresAt, renewErr := a.replaceLogin(ctx, credential, identity, jar)
	if renewErr == nil || fresh != nil {
		return fresh, expiresAt, renewErr
	}
	a.log().Warn("muse_login_renewal_failed", "account_id", credential.ID, "reason", renewErr.Error())
	if !errors.Is(renewErr, errNoLoginRenewal) && museregister.Retryable(renewErr) && credential.RefreshFailureCount < loginRenewRetries {
		return nil, time.Time{}, &provider.CredentialRefreshError{Code: "muse_login_renewal_failed", Message: "Muse 登录会话已失效，自动续登暂时失败"}
	}
	return nil, time.Time{}, err
}

// mayRenewEarly allows one early login per account and day. A failing session
// check is retried every few minutes and must not repeat the login each time.
func (a *Adapter) mayRenewEarly(id uint64) bool {
	a.earlyMu.Lock()
	defer a.earlyMu.Unlock()
	if last, ok := a.earlyRenewals[id]; ok && time.Since(last) < loginRenewInterval {
		return false
	}
	if a.earlyRenewals == nil {
		a.earlyRenewals = make(map[uint64]time.Time)
	}
	a.earlyRenewals[id] = time.Now()
	return true
}

func sessionRejected(err error) bool {
	var failure *provider.CredentialRefreshError
	return errors.As(err, &failure) && failure.Permanent && failure.Status == http.StatusUnauthorized
}

var errNoLoginRenewal = errors.New("账号没有可用于自动续登的凭据")

// replaceLogin signs in again without an email code and verifies that the new
// session belongs to the same workspace before it can replace the old jar.
func (a *Adapter) replaceLogin(ctx context.Context, credential account.Credential, identity browserIdentity, jar []cookie) ([]cookie, time.Time, error) {
	fresh, method, err := a.signInAgain(ctx, credential, jar)
	if err != nil {
		return nil, time.Time{}, err
	}
	info, updated, expiresAt, err := a.renewSession(ctx, credential, identity, fresh)
	if err != nil && !sessionRejected(err) && sleep(ctx, time.Second) == nil {
		// The new login exists only here until it is verified and saved.
		info, updated, expiresAt, err = a.renewSession(ctx, credential, identity, fresh)
	}
	if err != nil {
		if sessionRejected(err) {
			return nil, time.Time{}, errors.New("新登录会话未通过核验")
		}
		// The old login may already be superseded. The caller saves the new
		// one and retries the check.
		if updated == nil {
			updated = fresh
		}
		return updated, time.Time{}, err
	}
	if credential.UserID != "" && info.VMID != credential.UserID {
		return nil, time.Time{}, &museregister.RegistrationError{Status: http.StatusConflict, Code: "identity_mismatch", Message: "续登返回了其他账号，已保留原凭据"}
	}
	a.log().Info("muse_login_renewed", "account_id", credential.ID, "method", method, "login_expires_at", loginIssuedAt(updated).Add(loginLifetime))
	return updated, expiresAt, nil
}

func (a *Adapter) signInAgain(ctx context.Context, credential account.Credential, jar []cookie) ([]cookie, string, error) {
	var state map[string]string
	if credential.EncryptedState != "" {
		if plain, err := a.cipher.Decrypt(credential.EncryptedState); err == nil {
			_ = json.Unmarshal([]byte(plain), &state)
		}
	}
	registrar := museregister.NewRegistrar(a.egress, museregister.RegisterConfig{SiteURL: strings.TrimSuffix(a.sessionURL, "/api/session"), BootstrapURL: a.bootstrapURL})
	reg, err := registrar.NewAccountState(credential, a.cipher, a.identityOf(credential).Key, cmp.Or(state["muse_login_lang"], "en-US"), state["muse_login_region"], credential.EgressNodeID, fmt.Sprintf("login-renewal-%d", credential.ID))
	if err != nil {
		return nil, "", err
	}
	// Same route as every other request of this account; see acquireAccount.
	if credential.EgressNodeID == 0 && a.accountProxy != nil && credential.ID != 0 {
		encrypted, affinity, err := a.accountProxy(ctx, credential)
		if err != nil {
			return nil, "", err
		}
		if encrypted != "" || affinity == "direct" {
			reg.TaskProxy, reg.EgressAffinity = &museregister.TaskProxy{EncryptedProxyURL: encrypted}, affinity
		}
	}
	method, result := "", errNoLoginRenewal
	if reg.CanOneTap() {
		method, result = "one_tap", registrar.OneTapLogin(ctx, reg)
	}
	if token := strings.TrimSpace(state["frl_access_token"]); result != nil && token != "" && ctx.Err() == nil {
		reg.FrlAccessToken = token
		if err := registrar.RefreshMuseSession(ctx, reg, nil); err != nil {
			result = errors.Join(result, err)
		} else {
			method, result = "meta_session", nil
		}
	}
	if result != nil {
		return nil, "", result
	}
	raw, _, err := reg.MuseSession()
	if err != nil {
		return nil, "", err
	}
	issued, err := decodeMuseJar(raw)
	if err != nil {
		return nil, "", err
	}
	if cookieValue(issued, cookieSession) == cookieValue(jar, cookieSession) {
		return nil, "", errors.New("上游未签发新的登录会话")
	}
	// Keep the remembered device; replace everything the login issued.
	fresh := slices.DeleteFunc(slices.Clone(jar), func(c cookie) bool { return slices.Contains(sessionCookieNames[:], c.Name) })
	for _, c := range issued {
		fresh = upsertCookie(fresh, c)
	}
	return fresh, method, nil
}
