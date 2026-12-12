package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	domainegress "github.com/chenyme/grok2api/backend/internal/domain/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

type quotaExit struct{ node, account uint64 }

// Only sanitized classifications are exposed. Never attach the response body,
// cookies or proxy URL to an error passed to the account logger.
type quotaHTTPError struct {
	mode, kind string
	node       uint64
	status     int
	retry      time.Duration
	cause      error
}

func (e *quotaHTTPError) Unwrap() error                     { return e.cause }
func (e *quotaHTTPError) HTTPStatusCode() int               { return e.status }
func (e *quotaHTTPError) RetryAfterDuration() time.Duration { return e.retry }
func (e *quotaHTTPError) Error() string {
	exit := "直连"
	if e.node != 0 {
		exit = fmt.Sprintf("出口 #%d", e.node)
	}
	if e.status == 0 {
		return fmt.Sprintf("Grok Web %s 额度同步暂停（%s，Cloudflare 冷却中）", e.mode, exit)
	}
	return fmt.Sprintf("Grok Web %s 额度接口返回 %d（%s，%s）", e.mode, e.status, exit, e.kind)
}

func stopQuotaSync(err error) bool {
	return errors.Is(err, provider.ErrUnauthorized) || errors.Is(err, provider.ErrEgressBlocked) ||
		errors.Is(err, context.Canceled) || provider.ErrorRetryAfter(err) > 0
}

func joinQuotaErrors(first, second error) error {
	a, ok := first.(*quotaHTTPError)
	b, other := second.(*quotaHTTPError)
	if ok && other && a.status == b.status && a.node == b.node && a.kind == b.kind {
		combined := *a
		combined.mode = a.mode + "/" + b.mode
		return &combined
	}
	return errors.Join(first, second)
}

func (a *Adapter) readQuota(ctx context.Context, c account.Credential, mode, path string, payload []byte) ([]byte, error) {
	cfg := a.config()
	token, err := a.cipher.Decrypt(c.EncryptedAccessToken)
	if err != nil {
		return nil, err
	}
	lease, err := a.egress.AcquireCredential(ctx, domainegress.ScopeWeb, c)
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	exit := quotaExit{node: lease.NodeID}
	if lease.IsProxyPool() {
		exit.account = c.ID
	}
	now := a.quotaNow()
	if until, ok := a.quotaPauses.Get(exit, now); ok && until.After(now) {
		return nil, &quotaHTTPError{mode: mode, node: lease.NodeID, retry: until.Sub(now), cause: provider.ErrEgressBlocked}
	}
	requestCtx, cancel := context.WithTimeout(ctx, time.Duration(cfg.QuotaTimeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, cfg.BaseURL+path, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	contentType, referer := "application/json", cfg.BaseURL+"/"
	if mode == account.QuotaGroupWebImagine {
		referer += "imagine"
	}
	if mode == weeklyQuotaMode {
		contentType = "application/grpc-web+proto"
	}
	req.Header = buildHeaders(token, lease, contentType)
	applyAppHeaders(req.Header, cfg.BaseURL, referer)
	if mode == weeklyQuotaMode {
		req.Header.Del("x-xai-request-id")
		req.Header.Set("x-grpc-web", "1")
		req.Header.Set("x-user-agent", "connect-es/2.1.1")
	}
	resp, err := lease.DoDeferredForbidden(req)
	if err != nil {
		a.egress.Feedback(ctx, lease.NodeID, 0, err)
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	status := resp.StatusCode
	if status >= 200 && status < 300 {
		a.egress.Feedback(ctx, lease.NodeID, status, nil)
		return body, nil
	}

	now = a.quotaNow()
	failure := &quotaHTTPError{mode: mode, node: lease.NodeID, status: status, kind: classifyWebMediaDiagnosticBody(body), retry: provider.ParseRetryAfterHeader(resp.Header.Get("Retry-After"), now)}
	switch status {
	case http.StatusUnauthorized:
		failure.kind, failure.cause = "登录凭据被拒绝", provider.ErrUnauthorized
	case http.StatusForbidden:
		switch {
		case provider.IsDefinitiveAccountBlockBody(body):
			failure.kind, failure.cause = "账号被封禁", provider.ErrUnauthorized
		case quotaChallenge(resp.Header, body, failure.kind):
			// Pause only quota reads. A challenge on this endpoint is not
			// proof of either an invalid account or an unusable chat route.
			failure.kind, failure.cause = "Cloudflare 拦截", provider.ErrEgressBlocked
			failure.retry = max(failure.retry, 2*time.Minute)
			a.quotaPauses.Set(exit, now.Add(failure.retry), now)
			lease.InvalidateClearance()
		default:
			failure.kind = "访问被拒绝，" + failure.kind
		}
	case http.StatusTooManyRequests:
		failure.kind = "请求过于频繁"
		failure.retry = max(failure.retry, time.Minute)
	default:
		a.egress.Feedback(ctx, lease.NodeID, status, nil)
	}
	return nil, failure
}

func quotaChallenge(header http.Header, body []byte, kind string) bool {
	if strings.EqualFold(header.Get("CF-Mitigated"), "challenge") {
		return true
	}
	if kind != "html" && kind != "text" {
		return false
	}
	text := strings.ToLower(string(body))
	return isCloudflareChallengeBody(body) || strings.Contains(text, "attention required! | cloudflare") || strings.Contains(text, "cf-error-details")
}
