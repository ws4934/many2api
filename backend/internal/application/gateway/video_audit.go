package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/audit"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	diagnosticpkg "github.com/chenyme/grok2api/backend/internal/pkg/diagnostic"
)

func (s *Service) reconcileMediaUsage(ctx context.Context) error {
	jobs, err := s.mediaJobs.ListUnrecordedTerminalMediaJobs(ctx, 200)
	if err != nil {
		return err
	}
	var result error
	for _, job := range jobs {
		if job.Kind == media.KindImage {
			if err := s.recordImageJobAudits(ctx, job, 0); err != nil {
				result = firstError(result, fmt.Errorf("任务 %s: %w", job.ID, err))
			}
			continue
		}
		durationMS := int64(0)
		if job.CompletedAt != nil {
			durationMS = max(int64(0), job.CompletedAt.Sub(job.CreatedAt).Milliseconds())
		}
		if err := s.recordVideoAudit(ctx, job, durationMS, 0, nil); err != nil {
			result = firstError(result, fmt.Errorf("任务 %s: %w", job.ID, err))
		}
	}
	return result
}

func videoEventID(job media.Job) string {
	if job.ResumeGeneration > 0 {
		return fmt.Sprintf("video_usage_%s_r%d", job.ID, job.ResumeGeneration)
	}
	return "video_usage_" + job.ID
}

func (s *Service) recordVideoAudit(ctx context.Context, job media.Job, durationMS int64, upstreamStatus int, attempts []audit.Attempt) error {
	var accountID *uint64
	if job.AccountID > 0 {
		value := job.AccountID
		accountID = &value
	}
	createdAt := time.Now().UTC()
	if job.CompletedAt != nil && !job.CompletedAt.IsZero() {
		createdAt = job.CompletedAt.UTC()
	}
	statusCode := resolveVideoAuditStatusCode(job, upstreamStatus, attempts)
	path := job.Params.VideoPath
	if path == "" {
		path = "/v1/videos/generations"
	}
	record := audit.Record{
		EventID: videoEventID(job), RequestID: job.RequestID, ClientKeyID: job.ClientKeyID, ClientKeyName: job.ClientKeyName,
		ClientIP:     job.ClientIP,
		ModelRouteID: job.ModelRouteID, ModelPublicID: job.Model, ModelUpstreamModel: job.UpstreamModel,
		Provider: job.Provider, Operation: audit.OperationVideo, UsageSource: audit.UsageSourceNone,
		AccountID: accountID, AccountName: job.AccountName, StatusCode: statusCode, ErrorCode: job.ErrorCode,
		EgressNodeID: job.EgressNodeID, EgressNodeName: job.EgressNodeName, EgressScope: job.EgressScope, EgressMode: audit.EgressMode(job.EgressMode),
		MediaInputImages: int64(job.InputImageCount),
		DurationMS:       durationMS, AttemptCount: len(attempts), Attempts: append([]audit.Attempt(nil), attempts...), CreatedAt: createdAt,
		RequestMethod: http.MethodPost, RequestPath: path,
		RequestParameters: job.RequestParameters,
	}
	if job.Status == media.StatusCompleted && job.Seconds > 0 {
		record.MediaOutputSeconds = int64(max(0, job.Seconds))
	}
	operation := provider.VideoOperation(job.Operation)
	if operation == "" {
		operation = provider.VideoOperationGenerate
	}
	// Settle at the quote reserved at submission.
	if job.Status == media.StatusCompleted && operation == provider.VideoOperationGenerate && job.Price != nil && job.Price.Model != "" {
		job.Price.Apply(&record)
	}
	if err := s.audits.Create(ctx, record); err != nil {
		return err
	}
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	return s.mediaJobs.MarkMediaJobUsageRecorded(markCtx, job.ID, time.Now().UTC())
}

func resolveVideoAuditStatusCode(job media.Job, upstreamStatus int, attempts []audit.Attempt) int {
	if job.Status == media.StatusCompleted {
		return http.StatusOK
	}
	if upstreamStatus >= 400 && upstreamStatus <= 599 {
		return upstreamStatus
	}
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].UpstreamStatusCode != nil {
			status := *attempts[i].UpstreamStatusCode
			if status >= 400 && status <= 599 {
				return status
			}
		}
	}
	if status := parseUpstreamStatusFromMessage(job.ErrorMessage); status >= 400 {
		return status
	}
	switch job.ErrorCode {
	case "upstream_cooling", "upstream_model_cooling", "upstream_quota_exhausted":
		return http.StatusTooManyRequests
	case "account_unavailable", "provider_unavailable", "upstream_saturated", "upstream_unavailable", "upstream_model_unavailable", "upstream_pinned_account_unavailable", "client_key_account_scope_unavailable":
		return http.StatusServiceUnavailable
	case "model_not_found":
		return http.StatusNotFound
	case "rate_limited":
		return http.StatusTooManyRequests
	case provider.ContentPolicyViolation:
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

func parseUpstreamStatusFromMessage(message string) int {
	message = strings.TrimSpace(message)
	if message == "" {
		return 0
	}
	// Console/Web summaries commonly look like: "Console 媒体上游返回 429: ..."
	for _, token := range []string{"返回 ", "status ", "Status ", "HTTP "} {
		if idx := strings.Index(message, token); idx >= 0 {
			rest := strings.TrimSpace(message[idx+len(token):])
			n := 0
			for i := 0; i < len(rest); i++ {
				ch := rest[i]
				if ch < '0' || ch > '9' {
					break
				}
				n = n*10 + int(ch-'0')
				if n > 599 {
					return 0
				}
			}
			if n >= 100 && n <= 599 {
				return n
			}
		}
	}
	return 0
}

// Record each exchange before a retry or error translation loses its body.
// Never derive these diagnostics from the public job error (a short summary).
func (s *Service) videoDiagnostics(recorder *failureAttemptRecorder, origin media.Origin) provider.VideoDiagnostics {
	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	return func(stage, method, path string, response provider.DiagnosticResponse) {
		status := response.StatusCode
		headers := sanitizeDiagnosticHeaders(response.Header)
		path = sanitizeRequestPath(path)
		// Keep an individual system log useful even after other exchanges
		// consumed the per-request audit budget.
		body, truncated := diagnosticBody(response.Body, response.BodyTruncated, provider.MaxVideoDiagnosticBytes)
		detail := string(body)
		auditBody := diagnosticpkg.Truncate(detail, min(diagnosticBodyLimit, recorder.remainingBodyBudget))
		recorder.remainingBodyBudget -= len(auditBody)
		recorder.append(audit.Attempt{
			Source: audit.AttemptSourceUpstreamHTTP, Stage: stage, StartedAt: time.Now().UTC(),
			AccountID: auditAccountID(origin.AccountID), AccountName: origin.AccountName,
			Method: method, RequestPath: path, UpstreamStatusCode: &status, UpstreamStatus: http.StatusText(status),
			ResponseHeaders: headers, ResponseBody: []byte(auditBody), ResponseBodyTruncated: truncated || len(auditBody) < len(body),
		})
		// Redact before splitting: secrets can span a log entry boundary.
		for part := 1; ; part++ {
			chunk := diagnosticpkg.Truncate(detail, diagnosticBodyLimit)
			detail = detail[len(chunk):]
			logger.Warn("video_upstream_error", "provider", origin.Provider, "account_id", origin.AccountID,
				"job_id", origin.JobID, "request_id", origin.RequestID, "model", origin.UpstreamModel,
				"attempt", len(recorder.attempts), "stage", stage, "method", method, "path", path,
				"upstream_status", status, "upstream_headers", headers, "upstream_body", chunk,
				"body_part", part, "body_more", detail != "", "body_truncated", truncated)
			if detail == "" {
				break
			}
		}
	}
}

func captureVideoAttempt(recorder *failureAttemptRecorder, credential account.Credential, startedAt time.Time, err error) {
	if recorder == nil || err == nil {
		return
	}
	status, hasStatus := provider.ErrorHTTPStatus(err)
	stage := "upstream_response"
	if videoStage, ok := provider.VideoErrorStage(err); ok {
		stage = "video_" + string(videoStage)
	}
	attempt := audit.Attempt{
		Source:         audit.AttemptSourceUpstreamHTTP,
		Stage:          stage,
		AccountID:      auditAccountID(credential.ID),
		AccountName:    credential.DisplayName(),
		Method:         recorder.method,
		RequestPath:    recorder.path,
		StartedAt:      startedAt.UTC(),
		DurationMS:     time.Since(startedAt).Milliseconds(),
		TransportError: diagnosticpkg.Text(err.Error(), diagnosticTextLimit),
		ErrorChain:     errorFrames(err),
	}
	if hasStatus {
		value := status
		attempt.UpstreamStatusCode = &value
		attempt.UpstreamStatus = http.StatusText(status)
		body := []byte(diagnosticpkg.Text(err.Error(), diagnosticTextLimit))
		attempt.ResponseBody = body
	}
	var diagnosticError provider.UpstreamDiagnosticError
	if errors.As(err, &diagnosticError) {
		url, response := diagnosticError.UpstreamDiagnostic()
		if response.StatusCode > 0 {
			value := response.StatusCode
			attempt.UpstreamStatusCode = &value
			attempt.UpstreamStatus = response.Status
		}
		attempt.UpstreamURL = diagnosticpkg.URL(url)
		attempt.ResponseHeaders = sanitizeDiagnosticHeaders(response.Header)
		attempt.ResponseBody, attempt.ResponseBodyTruncated = recorder.captureBody(response.Body, response.BodyTruncated)
	}
	recorder.append(attempt)
}
