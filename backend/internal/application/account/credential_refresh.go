package account

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/pkg/flight"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"golang.org/x/sync/singleflight"
)

var ErrCredentialRefreshPermanent = errors.New("OAuth refresh token 已永久失效")

const permanentRefreshExpiredReason = "OAuth refresh token 已永久失效且 access token 已过期"

// credentialRenewalFlightTimeout bounds one shared renewal: the wait for a
// peer's lock (TTL 2 minutes) plus the exchange and its writes.
const credentialRenewalFlightTimeout = 3 * time.Minute

// credentialRenewalAccounts is the account storage credential renewal reads and writes.
type credentialRenewalAccounts interface {
	Get(ctx context.Context, id uint64) (accountdomain.Credential, error)
	CommitCredentialRenewal(ctx context.Context, expected accountdomain.Credential, accessToken, refreshToken, state string, expiresAt time.Time, buildBotFlagSource int) (accountdomain.Credential, error)
}

// credentialRefreshProviders is the provider registry subset credential renewal uses.
type credentialRefreshProviders interface {
	SupportsCredentialRefresh(accountdomain.Provider) bool
	CredentialRefresh(accountdomain.Provider) (provider.CredentialRefreshAdapter, bool)
	CredentialMetadata(accountdomain.Credential) provider.CredentialMetadata
}

// credentialRenewer exchanges refresh tokens: one exchange per account across
// concurrent callers (singleflight) and instances (distributed lock), a
// cooldown between forced renewals, and persisted failure backoff.
type credentialRenewer struct {
	refreshes     singleflight.Group
	mu            sync.Mutex
	lastRefreshAt map[uint64]time.Time

	accounts  credentialRenewalAccounts
	providers credentialRefreshProviders
	lock      repository.DistributedLock
	// Hooks into Service state the renewer does not own.
	commitCredentialFailure func(context.Context, accountdomain.Credential, string, *repository.CredentialRefreshFailure) error
	invalidateBotFlags      func()
	wakeScheduler           func()
	logger                  *slog.Logger
	now                     func() time.Time
}

// EnsureCredential 在即将过期时刷新 token，同一账号并发请求只执行一次刷新。
func (s *Service) EnsureCredential(ctx context.Context, value accountdomain.Credential, force bool) (accountdomain.Credential, error) {
	return s.renewer.ensure(ctx, value, ensureCredentialOptions{force: force})
}

type ensureCredentialOptions struct {
	force              bool
	bypassCooldown     bool
	respectSchedule    bool
	retryPermanentOnce bool
	// waitFailedRenewal: after a failed renewal, wait for its scheduled retry.
	waitFailedRenewal bool
}

// RenewRejectedCredential renews a credential the upstream just rejected
// (401). After a failed renewal it waits for the scheduled retry instead of
// spending another OAuth call on every rejected request.
func (s *Service) RenewRejectedCredential(ctx context.Context, value accountdomain.Credential) (accountdomain.Credential, error) {
	return s.renewer.ensure(ctx, value, ensureCredentialOptions{force: true, waitFailedRenewal: true})
}

func (r *credentialRenewer) ensure(ctx context.Context, value accountdomain.Credential, options ensureCredentialOptions) (accountdomain.Credential, error) {
	if value.AuthStatus == accountdomain.AuthStatusReauthRequired {
		return accountdomain.Credential{}, accountdomain.ErrReauthRequired
	}
	if r.providers == nil || !r.providers.SupportsCredentialRefresh(value.Provider) {
		if options.force {
			return accountdomain.Credential{}, ErrUnsupported
		}
		return value, nil
	}
	now := r.now()
	if credential, err, handled := r.resolvePermanentFailure(ctx, value, now, options.force, options.retryPermanentOnce); handled {
		return credential, err
	}
	if !options.force && value.ExpiresAt.IsZero() && value.EncryptedAccessToken != "" {
		return value, nil
	}
	if !options.force && value.EncryptedAccessToken != "" && !value.ExpiresAt.IsZero() && now.Add(credentialRefreshAdvance).Before(value.ExpiresAt) {
		return value, nil
	}
	// After a failed renewal a request waits out the backoff instead of
	// spending another OAuth call; a token still valid keeps serving.
	if !options.force {
		if err := refreshDeferred(value, now); err != nil {
			if value.EncryptedAccessToken != "" && value.ExpiresAt.After(now) {
				return value, nil
			}
			return accountdomain.Credential{}, err
		}
	}
	refreshKey := strconv.FormatUint(value.ID, 10)
	if options.respectSchedule {
		refreshKey += ":scheduled"
	}
	if options.retryPermanentOnce {
		refreshKey += ":manual-retry"
	}
	// One shared renewal per key, detached from every caller: a caller can stop
	// waiting while a started token exchange still completes and is persisted.
	return flight.Do(ctx, &r.refreshes, refreshKey, credentialRenewalFlightTimeout, func(ctx context.Context) (accountdomain.Credential, error) {
		latest, err := r.accounts.Get(ctx, value.ID)
		if err != nil {
			return accountdomain.Credential{}, err
		}
		currentTime := r.now()
		if credential, err, handled := r.resolvePermanentFailure(ctx, latest, currentTime, options.force, options.retryPermanentOnce); handled {
			return credential, err
		}
		if options.respectSchedule && latest.RefreshDueAt != nil && latest.RefreshDueAt.After(currentTime) {
			return latest, nil
		}
		if options.force && latest.EncryptedAccessToken != "" && latest.EncryptedAccessToken != value.EncryptedAccessToken {
			return latest, nil
		}
		if !options.force && latest.EncryptedAccessToken != "" && !latest.ExpiresAt.IsZero() && currentTime.Add(credentialRefreshAdvance).Before(latest.ExpiresAt) {
			return latest, nil
		}
		if options.force && !options.bypassCooldown && r.coolingDown(latest, currentTime) {
			return latest, nil
		}
		if options.waitFailedRenewal {
			if err := refreshDeferred(latest, currentTime); err != nil {
				return accountdomain.Credential{}, err
			}
		}
		release, err := r.acquireLock(ctx, latest.ID)
		if err != nil {
			return accountdomain.Credential{}, err
		}
		if release != nil {
			defer release()
			latest, err = r.accounts.Get(ctx, value.ID)
			if err != nil {
				return accountdomain.Credential{}, err
			}
			currentTime = r.now()
			if credential, err, handled := r.resolvePermanentFailure(ctx, latest, currentTime, options.force, options.retryPermanentOnce); handled {
				return credential, err
			}
			if options.respectSchedule && latest.RefreshDueAt != nil && latest.RefreshDueAt.After(currentTime) {
				return latest, nil
			}
			if options.force && !options.bypassCooldown && r.coolingDown(latest, currentTime) {
				return latest, nil
			}
			if options.waitFailedRenewal {
				if err := refreshDeferred(latest, currentTime); err != nil {
					return accountdomain.Credential{}, err
				}
			}
			if latest.EncryptedAccessToken != "" && latest.EncryptedAccessToken != value.EncryptedAccessToken {
				return latest, nil
			}
			if !options.force && latest.EncryptedAccessToken != "" && !latest.ExpiresAt.IsZero() && currentTime.Add(credentialRefreshAdvance).Before(latest.ExpiresAt) {
				return latest, nil
			}
		}
		adapter, ok := r.providers.CredentialRefresh(latest.Provider)
		if !ok {
			return accountdomain.Credential{}, fmt.Errorf("Provider %s 未注册", latest.Provider)
		}
		// The upstream may consume the old refresh token as soon as the exchange
		// starts; ctx is detached from every caller, so a client disconnect or a
		// caller deadline never drops the rotated token.
		refreshCtx, cancelRefresh := context.WithTimeout(ctx, credentialRefreshTimeout)
		refreshed, err := adapter.RefreshCredential(refreshCtx, latest)
		cancelRefresh()
		if err != nil {
			persistCtx, cancel := context.WithTimeout(ctx, credentialRefreshStateTTL)
			defer cancel()
			var failure *provider.CredentialRefreshError
			if latest.Provider == accountdomain.ProviderChatGPT && options.waitFailedRenewal &&
				errors.As(err, &failure) && failure.Permanent && provider.IsPermanentCredentialRefreshErrorCode(failure.Code) {
				// The access token already returned 401. Do not apply this
				// renewal failure to a replacement imported during the call.
				state := repository.CredentialRefreshFailure{
					Count: latest.RefreshFailureCount + 1, Status: failure.Status, Code: failure.Code,
					Message:  normalizeCredentialRefreshErrorMessage(failure.Message),
					Response: normalizeCredentialRefreshErrorResponse(failure.Response), RetryAt: r.now(), Permanent: true,
				}
				return accountdomain.Credential{}, r.rejectChatGPTCredential(persistCtx, latest, &state)
			}
			if confirmedMuseRejection(latest, err) {
				if writeErr := r.rejectMuseSession(persistCtx, latest, latest.RefreshFailureCount+1); errors.Is(writeErr, repository.ErrConflict) {
					// A newer import or browser rotation won the race with this 401.
					return r.currentMuseSession(persistCtx, latest.ID)
				} else if writeErr != nil {
					return accountdomain.Credential{}, errors.Join(err, writeErr)
				}
				return accountdomain.Credential{}, errors.Join(accountdomain.ErrReauthRequired, err)
			}
			if latest.Provider == accountdomain.ProviderMuse && refreshed.EncryptedRefreshToken != "" {
				// The adapter saved rotated cookies despite an unassigned VM.
				latest.EncryptedAccessToken = refreshed.EncryptedAccessToken
				latest.EncryptedRefreshToken = refreshed.EncryptedRefreshToken
			}
			r.recordFailure(persistCtx, latest, err, !options.retryPermanentOnce, release != nil, refreshed.RefreshTokenRotated)
			return accountdomain.Credential{}, err
		}
		riskCredential := latest
		riskCredential.EncryptedAccessToken = refreshed.EncryptedAccessToken
		botFlagSource := latest.BuildBotFlagSource
		if metadata := r.providers.CredentialMetadata(riskCredential); metadata.BuildBotFlagInspected {
			botFlagSource = metadata.BuildBotFlagSource
		}
		persistCtx, cancelPersist := context.WithTimeout(ctx, credentialStateWriteTimeout)
		updated, err := r.accounts.CommitCredentialRenewal(persistCtx, latest, refreshed.EncryptedAccessToken, refreshed.EncryptedRefreshToken, refreshed.EncryptedState, refreshed.ExpiresAt, botFlagSource)
		cancelPersist()
		if latest.Provider == accountdomain.ProviderMuse && errors.Is(err, repository.ErrConflict) {
			return r.currentMuseSession(ctx, latest.ID)
		}
		if err != nil {
			r.logger.Error("credential_refresh_token_write_failed",
				"account_id", latest.ID,
				"provider", latest.Provider,
				"refresh_token_rotated", refreshed.RefreshTokenRotated,
				"egress_node_id", latest.EgressNodeID,
				"build_api_fallback_marked", latest.BuildAPIFallback,
				"distributed_lock", release != nil,
				"error", err,
			)
			return accountdomain.Credential{}, err
		}
		if updated.AuthStatus == accountdomain.AuthStatusReauthRequired {
			return accountdomain.Credential{}, accountdomain.ErrReauthRequired
		}
		r.invalidateBotFlags()
		r.markSuccess(latest.ID, currentTime)
		r.wakeScheduler()
		return updated, nil
	})
}

// Muse has one cookie jar, not an OAuth access token that can outlive its
// refresh token. Only the session endpoint can conclusively reject it.
func confirmedMuseRejection(c accountdomain.Credential, err error) bool {
	var failure *provider.CredentialRefreshError
	return c.Provider == accountdomain.ProviderMuse && errors.As(err, &failure) &&
		failure.Permanent && failure.Status == http.StatusUnauthorized && failure.Code == "refresh_token_invalidated"
}

func rejectedMuseSession(c accountdomain.Credential) bool {
	return c.Provider == accountdomain.ProviderMuse && c.RefreshPermanent &&
		c.LastRefreshErrorStatus == http.StatusUnauthorized && c.LastRefreshErrorCode == "refresh_token_invalidated"
}

func (r *credentialRenewer) rejectMuseSession(ctx context.Context, c accountdomain.Credential, count int) error {
	failure := repository.CredentialRefreshFailure{
		Count: count, Status: http.StatusUnauthorized, Code: "refresh_token_invalidated",
		Message: accountdomain.LastErrorMuseSessionRejected, RetryAt: r.now(), Permanent: true,
	}
	return r.commitCredentialFailure(ctx, c, failure.Message, &failure)
}

// A failed renewal alone need not invalidate a live OAuth access token.
// Once both are rejected, waiting for the advertised expiry serves no purpose.
func (r *credentialRenewer) rejectChatGPTCredential(ctx context.Context, value accountdomain.Credential, failure *repository.CredentialRefreshFailure) error {
	const reason = "ChatGPT 访问凭据被拒绝且续期凭据已失效，请重新授权"
	if err := r.commitCredentialFailure(ctx, value, reason, failure); err != nil {
		return mapRepositoryError(err)
	}
	r.logger.WarnContext(ctx, "account_credential_rejected", "provider", value.Provider, "account_id", value.ID, "upstream_status", http.StatusUnauthorized, "error", reason)
	return accountdomain.ErrReauthRequired
}

// RejectOAuthCredential applies an upstream rejection to the credential
// used by this request, never to a later login on the same account.
func (s *Service) RejectOAuthCredential(ctx context.Context, value accountdomain.Credential, reason string) error {
	if value.Provider == accountdomain.ProviderMuse {
		// A Muse login page alone is not a session endpoint rejection.
		return nil
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), credentialStateWriteTimeout)
	defer cancel()
	return s.commitCredentialFailure(writeCtx, value, reason, nil)
}

func (s *Service) commitCredentialFailure(ctx context.Context, c accountdomain.Credential, reason string, failure *repository.CredentialRefreshFailure) error {
	err := s.accounts.CommitCredentialFailure(ctx, c, reason, failure)
	if err != nil {
		if !errors.Is(err, repository.ErrConflict) {
			s.logger.Warn("credential_refresh_state_write_failed", "account_id", c.ID, "provider", c.Provider, "error", err)
		}
		return err
	}
	if reason != "" && s.sticky != nil {
		_ = s.sticky.DeleteByAccount(ctx, c.ID)
	}
	return nil
}

func (r *credentialRenewer) currentMuseSession(ctx context.Context, id uint64) (accountdomain.Credential, error) {
	current, err := r.accounts.Get(ctx, id)
	if err != nil {
		return accountdomain.Credential{}, err
	}
	if current.Provider != accountdomain.ProviderMuse || !current.Enabled || current.AuthStatus != accountdomain.AuthStatusActive || rejectedMuseSession(current) {
		return accountdomain.Credential{}, accountdomain.ErrReauthRequired
	}
	return current, nil
}

// acquireLock 在 Redis 模式下等待其他实例完成刷新，锁租约过期后可自动接管。
func (r *credentialRenewer) acquireLock(ctx context.Context, accountID uint64) (func(), error) {
	if r.lock == nil {
		return nil, nil
	}
	key := "credential-refresh:" + strconv.FormatUint(accountID, 10)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		release, acquired, err := r.lock.Acquire(ctx, key, 2*time.Minute)
		if err != nil {
			return nil, err
		}
		if acquired {
			return release, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Service) RefreshToken(ctx context.Context, id uint64) (View, error) {
	value, err := s.accounts.Get(ctx, id)
	if err != nil {
		return View{}, mapRepositoryError(err)
	}
	if _, err := s.renewer.ensure(ctx, value, ensureCredentialOptions{force: true, bypassCooldown: true, retryPermanentOnce: true}); err != nil {
		return View{}, err
	}
	return s.Get(ctx, id)
}

func (r *credentialRenewer) refreshedRecently(accountID uint64, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	last := r.lastRefreshAt[accountID]
	return !last.IsZero() && now.Sub(last) < forcedRefreshMinInterval
}

// ErrCredentialRefreshDeferred: a request-path renewal waits out the backoff
// of a failed one; each request would otherwise spend another OAuth call.
var ErrCredentialRefreshDeferred = errors.New("凭据续期失败，等待下次重试")

// CredentialRefreshDeferredError carries when the next renewal attempt is due.
type CredentialRefreshDeferredError struct{ Until time.Time }

func (e *CredentialRefreshDeferredError) Error() string {
	return fmt.Sprintf("%v（%s）", ErrCredentialRefreshDeferred, e.Until.UTC().Format(time.RFC3339))
}

func (e *CredentialRefreshDeferredError) Unwrap() error { return ErrCredentialRefreshDeferred }

func refreshDeferred(credential accountdomain.Credential, now time.Time) error {
	if credential.RefreshFailureCount == 0 || credential.RefreshDueAt == nil || !credential.RefreshDueAt.After(now) {
		return nil
	}
	return &CredentialRefreshDeferredError{Until: *credential.RefreshDueAt}
}

func (r *credentialRenewer) coolingDown(credential accountdomain.Credential, now time.Time) bool {
	if credential.LastRefreshAt != nil {
		age := now.Sub(*credential.LastRefreshAt)
		if age >= 0 && age < forcedRefreshMinInterval {
			return true
		}
	}
	return r.refreshedRecently(credential.ID, now)
}

func (r *credentialRenewer) markSuccess(accountID uint64, now time.Time) {
	r.mu.Lock()
	r.lastRefreshAt[accountID] = now
	r.mu.Unlock()
}

func (r *credentialRenewer) forget(accountID uint64) {
	r.mu.Lock()
	delete(r.lastRefreshAt, accountID)
	r.mu.Unlock()
}

func (r *credentialRenewer) recordFailure(ctx context.Context, credential accountdomain.Credential, refreshErr error, preservePermanent, distributedLock, rotated bool) {
	if errors.Is(refreshErr, context.Canceled) || errors.Is(refreshErr, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	failureCount := credential.RefreshFailureCount + 1
	errorCode := "oauth_transport_error"
	errorMessage := "OAuth request failed"
	errorStatus := 0
	errorResponse := ""
	permanent := false
	retryAfter := time.Duration(0)
	var typed *provider.CredentialRefreshError
	if errors.As(refreshErr, &typed) {
		errorCode = strings.TrimSpace(typed.Code)
		if errorCode == "" {
			errorCode = "oauth_refresh_error"
		}
		errorStatus = typed.Status
		permanent = typed.Permanent
		retryAfter = typed.RetryAfter
		if message := normalizeCredentialRefreshErrorMessage(typed.Message); message != "" {
			errorMessage = message
		}
		errorResponse = normalizeCredentialRefreshErrorResponse(typed.Response)
	} else if errors.Is(refreshErr, context.DeadlineExceeded) {
		errorCode = "oauth_timeout"
		errorMessage = "OAuth request timed out"
	}
	// Defend against adapters or historical rows that classified every OAuth
	// 400/401 as terminal. Only explicit credential-specific terminal codes may
	// stop future refresh attempts.
	if permanent && !provider.IsPermanentCredentialRefreshErrorCode(errorCode) {
		permanent = false
	}
	// 真正的 OAuth 永久失败（invalid_grant 等）只能由成功换 token 清除。
	// 非终态错误不得被旧的 status-only permanent 分类粘住。
	if preservePermanent && credential.RefreshPermanent && !isRecoverableRefreshErrorCode(credential.LastRefreshErrorCode) && !isRecoverableRefreshErrorCode(errorCode) {
		permanent = true
	}
	now := r.now()
	unclassifiedAuthFailure := provider.IsUnclassifiedCredentialAuthRejection(errorStatus, errorCode)
	configurationError := provider.IsCredentialRefreshConfigurationErrorCode(errorCode)
	unclassifiedAuthFailureCount := 0
	if unclassifiedAuthFailure {
		unclassifiedAuthFailureCount = 1
		if credential.LastRefreshErrorStatus == errorStatus && strings.EqualFold(strings.TrimSpace(credential.LastRefreshErrorCode), strings.TrimSpace(errorCode)) {
			unclassifiedAuthFailureCount = credential.RefreshUnclassifiedAuthCount + 1
		}
	}
	retryAt := now.Add(credentialRefreshBackoff(credential.ID, failureCount, retryAfter))
	if configurationError && retryAt.Before(now.Add(credentialConfigurationRetry)) {
		retryAt = now.Add(credentialConfigurationRetry)
	}
	accessTokenAlive := credential.EncryptedAccessToken != "" && !credential.ExpiresAt.IsZero() && credential.ExpiresAt.After(now)
	requiresReauth := unclassifiedAuthFailure && !accessTokenAlive && unclassifiedAuthFailureCount >= credentialUnclassifiedAuthLimit
	if permanent && accessTokenAlive {
		// refresh token 已永久失效时，提前重试没有意义；到 access token 到期时再完成失效收敛。
		retryAt = credential.ExpiresAt
	} else if permanent {
		retryAt = now
	}
	reason := ""
	switch {
	case permanent && !accessTokenAlive:
		reason = "OAuth refresh failed: " + errorCode
	case requiresReauth:
		reason = "OAuth refresh repeatedly rejected without a classifiable error"
	}
	if err := r.commitCredentialFailure(ctx, credential, reason, &repository.CredentialRefreshFailure{
		Count: failureCount, UnclassifiedAuthFailureCount: unclassifiedAuthFailureCount,
		RetryAt: retryAt, Status: errorStatus, Code: errorCode,
		Message: errorMessage, Response: errorResponse, Permanent: permanent,
	}); err != nil {
		return // No state change: never mark a newer credential by ID.
	}
	r.logger.Warn("credential_refresh_failed",
		"account_id", credential.ID,
		"provider", credential.Provider,
		"http_status", errorStatus,
		"error_code", errorCode,
		"error_message", errorMessage,
		"permanent", permanent,
		"failure_count", failureCount,
		"unclassified_auth_failure", unclassifiedAuthFailure,
		"unclassified_auth_failure_count", unclassifiedAuthFailureCount,
		"configuration_error", configurationError,
		"requires_reauth", reason != "",
		"retry_at", retryAt,
		"access_token_alive", accessTokenAlive,
		"refresh_token_rotated", rotated,
		"egress_node_id", credential.EgressNodeID,
		"build_api_fallback_marked", credential.BuildAPIFallback,
		"distributed_lock", distributedLock,
	)
	if permanent && accessTokenAlive {
		r.logger.Warn("credential_refresh_permanent_but_token_alive", "account_id", credential.ID, "error_code", errorCode, "expires_at", credential.ExpiresAt, "retry_at", retryAt)
		r.wakeScheduler()
		return
	}
	if permanent {
		return
	}
	if requiresReauth {
		r.logger.Warn("credential_refresh_unclassified_reauth_required",
			"account_id", credential.ID,
			"http_status", errorStatus,
			"error_code", errorCode,
			"failure_count", unclassifiedAuthFailureCount,
		)
		return
	}
	r.logger.Warn("credential_refresh_deferred", "account_id", credential.ID, "failure_count", failureCount, "retry_at", retryAt, "error_code", errorCode)
	r.wakeScheduler()
}

func normalizeCredentialRefreshErrorMessage(value string) string {
	value = strings.Map(func(char rune) rune {
		switch char {
		case '\r', '\n', '\t':
			return ' '
		}
		if char < 0x20 || char == 0x7f {
			return -1
		}
		return char
	}, strings.TrimSpace(value))
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) > 512 {
		value = string(runes[:511]) + "…"
	}
	return value
}

func normalizeCredentialRefreshErrorResponse(value string) string {
	value = strings.Map(func(char rune) rune {
		if char < 0x20 || char == 0x7f {
			return ' '
		}
		return char
	}, strings.TrimSpace(value))
	runes := []rune(value)
	if len(runes) > 4096 {
		value = string(runes[:4095]) + "…"
	}
	return value
}

// resolvePermanentFailure 阻止自动链路再次请求已确认失效的 refresh token，
// 并在 access token 到期后收敛账号状态。管理员显式刷新可通过
// retryPermanentOnce 绕过一次；credential_decrypt_failed 等可恢复本地错误不受阻断。
func (r *credentialRenewer) resolvePermanentFailure(ctx context.Context, credential accountdomain.Credential, now time.Time, force, retryPermanentOnce bool) (accountdomain.Credential, error, bool) {
	if credential.AuthStatus == accountdomain.AuthStatusReauthRequired {
		return accountdomain.Credential{}, accountdomain.ErrReauthRequired, true
	}
	if !credential.RefreshPermanent {
		return accountdomain.Credential{}, nil, false
	}
	if isRecoverableRefreshErrorCode(credential.LastRefreshErrorCode) {
		// 允许 force 或到期调度再次尝试解密/刷新；成功后会 clear permanent 标记。
		return accountdomain.Credential{}, nil, false
	}
	if rejectedMuseSession(credential) {
		if err := r.rejectMuseSession(ctx, credential, credential.RefreshFailureCount); err != nil {
			return accountdomain.Credential{}, err, true
		}
		return accountdomain.Credential{}, accountdomain.ErrReauthRequired, true
	}
	if retryPermanentOnce {
		return accountdomain.Credential{}, nil, false
	}
	accessTokenAlive := credential.EncryptedAccessToken != "" && !credential.ExpiresAt.IsZero() && credential.ExpiresAt.After(now)
	if accessTokenAlive && !force {
		return credential, nil, true
	}
	if !accessTokenAlive {
		if err := r.commitCredentialFailure(ctx, credential, permanentRefreshExpiredReason, nil); err != nil {
			return accountdomain.Credential{}, err, true
		}
	}
	if credential.LastRefreshErrorCode == "" {
		return accountdomain.Credential{}, ErrCredentialRefreshPermanent, true
	}
	return accountdomain.Credential{}, fmt.Errorf("%w: %s", ErrCredentialRefreshPermanent, credential.LastRefreshErrorCode), true
}

// isRecoverableRefreshErrorCode 标识“永久标记可被后续成功刷新清除”的本地/临时错误。
func isRecoverableRefreshErrorCode(code string) bool {
	return !provider.IsPermanentCredentialRefreshErrorCode(code)
}

func credentialRefreshBackoff(accountID uint64, failureCount int, retryAfter time.Duration) time.Duration {
	delays := [...]time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute}
	index := max(0, min(failureCount-1, len(delays)-1))
	delay := delays[index]
	if failureCount > 12 {
		// Hours of failures are not a passing outage.
		delay = time.Hour
	}
	if retryAfter > delay {
		delay = min(retryAfter, 30*time.Minute)
	}
	return delay + time.Duration((accountID*37)%16)*time.Second
}

// RefreshAllTokens 续期所有声明支持刷新的 Provider 凭据，不可续期账号会被跳过。
func (s *Service) RefreshAllTokens(ctx context.Context) (int, int, int, error) {
	return s.RefreshAllTokensWithProgress(ctx, nil)
}

func (s *Service) RefreshAllTokensWithProgress(ctx context.Context, progress BatchProgressObserver) (int, int, int, error) {
	if s.providers == nil {
		return 0, 0, 0, fmt.Errorf("Provider 注册表未初始化")
	}
	skipped := 0
	ids := make([]uint64, 0)
	for _, source := range s.refreshableProviders() {
		eligible, n, err := s.accounts.ListMaintenanceAccountIDs(ctx, source, true)
		if err != nil {
			return 0, 0, 0, err
		}
		ids = append(ids, eligible...)
		skipped += n
	}
	succeeded, failed, lateSkipped, err := s.refreshTokens(ctx, ids, progress)
	return succeeded, failed, skipped + lateSkipped, err
}

func (s *Service) refreshTokens(ctx context.Context, ids []uint64, progress BatchProgressObserver) (int, int, int, error) {
	return s.runMaintenanceBatch(ctx, "credential_refresh", ids, s.refreshPool, progress, func(workCtx context.Context, id uint64) error {
		value, err := s.accounts.Get(workCtx, id)
		if err == nil {
			_, err = s.renewer.ensure(workCtx, value, ensureCredentialOptions{force: true, bypassCooldown: true, retryPermanentOnce: true})
		}
		return err
	})
}

// BatchRefreshTokens skips disabled, invalid and non-refreshable accounts.
func (s *Service) BatchRefreshTokens(ctx context.Context, ids []uint64) (int, int, int, error) {
	values, err := normalizeBatchIDs(ids)
	if err != nil {
		return 0, 0, 0, err
	}
	if s.providers == nil {
		return 0, 0, 0, fmt.Errorf("Provider 注册表未初始化")
	}
	refreshableIDs := make([]uint64, 0, len(values))
	for _, id := range values {
		value, getErr := s.accounts.Get(ctx, id)
		if getErr != nil {
			return 0, 0, 0, getErr
		}
		if !s.providers.SupportsCredentialRefresh(value.Provider) || !value.Enabled || value.AuthStatus == accountdomain.AuthStatusReauthRequired || value.EncryptedRefreshToken == "" {
			continue
		}
		refreshableIDs = append(refreshableIDs, id)
	}
	skipped := len(values) - len(refreshableIDs)
	succeeded, failed, lateSkipped, err := s.refreshTokens(ctx, refreshableIDs, nil)
	return succeeded, failed, skipped + lateSkipped, err
}

// refreshableProviders lists the registered providers whose Definition declares credential refresh.
func (s *Service) refreshableProviders() []accountdomain.Provider {
	if s.providers == nil {
		return nil
	}
	var values []accountdomain.Provider
	for _, providerValue := range s.providers.Providers() {
		if s.providers.SupportsCredentialRefresh(providerValue) {
			values = append(values, providerValue)
		}
	}
	return values
}
