package musereg

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/domain/egress"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

var manualReasons = map[string]string{
	"otp_timeout":          "自动收码超时",
	"authorization_failed": "收件箱授权已失效",
	"mailbox_unavailable":  "暂时无法读取收件箱",
}

// The summary is safe for logs. The projected reply is only for the
// administrator who owns the task, never a list, log or CSV field.
type StartFailure struct {
	phases   []egress.ConnectionPhase
	code     string
	upstream *museregister.UpstreamResponse
}

func (e *StartFailure) Error() string {
	return failureMessage(e.code, e.upstream.HTTPStatus())
}

// DisplayMessage includes a sanitized upstream reason for the administrator
// response while Error stays safe for logs.
func (e *StartFailure) DisplayMessage() string {
	return failureMessageWithUpstream(e.code, e.upstream.HTTPStatus(), e.upstream)
}

type FailureDetails struct {
	Phases    []egress.ConnectionPhase       `json:"phases,omitempty"`
	ErrorCode string                         `json:"errorCode"`
	Upstream  *museregister.UpstreamResponse `json:"upstream,omitempty"`
}

func (e *StartFailure) Details() FailureDetails {
	return FailureDetails{ErrorCode: e.code, Phases: e.phases, Upstream: e.upstream.Safe()}
}

func knownFailure(code string) bool {
	return errorMessages[code] != "" || museregister.ProxyConnectStatus(code) != 0
}

func withUpstreamMessage(base, upstream string) string {
	upstream = strings.TrimSpace(upstream)
	if base == "" || upstream == "" || strings.Contains(base, upstream) {
		return base
	}
	return base + "：" + upstream
}

func failureMessageWithUpstream(code string, status int, upstream *museregister.UpstreamResponse) string {
	message := failureMessage(code, status)
	if upstream != nil {
		message = withUpstreamMessage(message, upstream.Message)
	}
	return message
}

func failureMessage(code string, status int) string {
	if proxyStatus := museregister.ProxyConnectStatus(code); proxyStatus != 0 {
		reason := "代理未能建立到目标站点的隧道"
		switch proxyStatus {
		case http.StatusProxyAuthRequired:
			reason = "代理认证未通过，请核对代理凭据或 IP 白名单"
		case http.StatusForbidden:
			reason = "代理拒绝连接目标站点"
		case http.StatusTooManyRequests:
			reason = "代理限制了请求频率"
		case http.StatusServiceUnavailable:
			reason = "代理服务暂不可用"
		case http.StatusGatewayTimeout:
			reason = "代理连接目标站点超时"
		}
		return fmt.Sprintf("%s（代理 CONNECT：HTTP %d）", reason, proxyStatus)
	}
	message := errorMessages[code]
	if message != "" && status >= 300 && status <= 599 {
		return fmt.Sprintf("%s（HTTP %d）", message, status)
	}
	return message
}

func classifyStartFailure(err error, sendAttempted bool) *StartFailure {
	fallback := "muse_connection_failed"
	if sendAttempted {
		fallback = "muse_send_otp_failed"
	}
	return classifyProviderFailure(err, fallback)
}

func classifyProviderFailure(err error, fallback string) *StartFailure {
	var start *StartFailure
	if errors.As(err, &start) {
		return start
	}
	if errors.Is(err, ErrNewSessionStorage) {
		return &StartFailure{code: "muse_new_session_storage"}
	}
	var wire *museregister.ConnectionFailure
	var phases []egress.ConnectionPhase
	if errors.As(err, &wire) {
		phases = wire.Phases
	}
	var upstream *museregister.RegistrationError
	if errors.As(err, &upstream) && upstream != nil {
		code := upstream.Code
		if code == "muse_account_not_found" {
			code = "account_not_found"
		}
		if knownFailure(code) {
			return &StartFailure{code: code, phases: phases, upstream: upstream.Upstream.Safe()}
		}
	}
	if code := museregister.ConnectionErrorCode(err, false); code != "" {
		return &StartFailure{code: code, phases: phases}
	}
	return &StartFailure{code: fallback, phases: phases}
}

func (p *sessionPayload) failProvider(err error, fallback string) {
	cause := classifyProviderFailure(err, fallback)
	p.ErrorCode, p.Upstream = cause.code, cause.upstream
	p.Status, _ = failureDecision(cause.code)
	if p.Registered != nil {
		p.Status = "failed"
	} // Follow-up failure cannot reclassify registration.
	p.failedPhases = cause.phases
}

// Diagnostic storage is best effort: an unavailable preview must never undo
// a committed outcome, prevent cleanup, or log the response body.
func (s *Service) sealUpstream(upstream *museregister.UpstreamResponse) string {
	safe := upstream.Safe()
	if safe == nil || s.cipher == nil {
		return ""
	}
	data, err := json.Marshal(safe)
	if err == nil {
		var sealed string
		sealed, err = s.cipher.Encrypt(string(data))
		if err == nil {
			return sealed
		}
	}
	s.logger.Warn("muse_diagnostic_seal_failed")
	return ""
}

func (s *Service) openUpstream(sealed string) *museregister.UpstreamResponse {
	if sealed == "" || s.cipher == nil {
		return nil
	}
	data, err := s.cipher.Decrypt(sealed)
	var safe museregister.UpstreamResponse
	if err != nil || json.Unmarshal([]byte(data), &safe) != nil {
		return nil
	}
	return safe.Safe()
}

// Older tasks could replace a failed disclosure lookup with the previous
// workspace receipt. Explain its provenance without changing saved evidence.
const missingSetupReceipt = "任务停在读取服务条款。旧版本未保存条款页回执，原始响应来自前一步工作区查询。"

func maskedSetupReceipt(code string, reply *museregister.UpstreamResponse, previous, final string) bool {
	return (code == "muse_workspace_retryable" || code == "muse_workspace_missing") &&
		previous == "loading_terms" && final == "failed" &&
		reply.HTTPStatus() == http.StatusOK && reply.Source == "GET /api/session"
}

const interruptedDispatch = "muse_dispatch_interrupted"

// Older sessions may have stopped on a valid dispatch or account-selection
// receipt. Explain the original outcome without replaying or reopening it.
func receiptCode(code string, reply *museregister.UpstreamResponse) string {
	if code == "muse_accept_tos_failed" && reply != nil && reply.Source == "POST /api/hatch/accept-tos" &&
		reply.Verification.Kind == "web" {
		return "muse_confirm_challenge"
	}
	if code == "muse_send_otp_failed" && reply.ConfirmsOTPDispatch() {
		return interruptedDispatch
	}
	if code != "muse_confirm_incomplete" || reply.HTTPStatus() != 200 || reply.Format != "json" {
		return code
	}
	var body struct {
		State string `json:"registration_state"`
	}
	if json.Unmarshal([]byte(reply.Body), &body) == nil && body.State == "account_selection_required" {
		return "muse_account_selection_required"
	}
	return code
}
