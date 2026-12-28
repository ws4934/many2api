package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/audit"
	"github.com/chenyme/grok2api/backend/internal/domain/clientkey"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/domain/model"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	diagnosticpkg "github.com/chenyme/grok2api/backend/internal/pkg/diagnostic"
)

func (s *Service) runVideoJob(parent context.Context, job media.Job, route model.Route) {
	parent = WithCreativeAccount(parent, job.Params.PinnedAccountID)
	ctx, lose := context.WithCancelCause(parent)
	defer lose(nil)
	ctx, cancel := context.WithTimeout(ctx, videoJobTimeout+videoDeliveryTimeout)
	ctx = media.WithClaim(ctx, job)
	ctx, egressTrace := infraegress.WithTrace(ctx)
	// The adapter reads staged inputs from disk only while it uploads them.
	// Set before the heartbeat goroutine captures ctx.
	ctx = provider.WithInputOpener(ctx, s.openStagedInput)
	heartbeat, claim := make(chan struct{}), job
	go func() {
		defer close(heartbeat)
		s.keepMediaJobLease(ctx, lose, claim)
	}()
	defer func() {
		cancel()
		<-heartbeat
	}()
	startedAt := time.Now()
	downloadOnly := job.UpstreamURL != "" || job.ResumeGeneration > 0
	if !downloadOnly {
		job.Phase = "generating"
	}
	job.Progress = max(job.Progress, 1)
	if err := s.saveMediaJob(ctx, &job); err != nil {
		if !errors.Is(err, errJobLost) {
			s.logger.Warn("video_job_progress_write_failed", "job_id", job.ID, "error", err)
		}
		return // No verified claim: leave recovery to the next owner.
	}
	resuming := job.Submitted || downloadOnly
	if !downloadOnly && resuming != provider.HasVideoCheckpoint(job.Checkpoint) {
		s.endVideoJob(parent, job, media.StatusUncertain, "submission_uncertain", errors.New("视频任务提交记录不一致，已停止自动重发"), 0, nil)
		return
	}
	adapter, ok := s.providers.Videos(route.Provider)
	if !ok {
		s.failVideoJob(parent, job, "provider_unavailable", ErrNoAvailableAccount, 0, nil)
		return
	}
	operation := provider.VideoOperation(job.Operation)
	// Recovery only polls or downloads. It needs input metadata for
	// pricing, not the staged files already uploaded by the first worker.
	var inputs videoInputs
	var err error
	if resuming {
		inputs = decodeVideoInputs(job.InputJSON)
	} else {
		inputs, err = s.checkVideoJobInputs(ctx, operation, job.InputJSON)
		if err != nil {
			s.failVideoJob(parent, job, "input_unavailable", err, 0, nil)
			return
		}
	}

	quotaMode := s.providers.VideoQuotaMode(route.Provider, s.providers.QuotaMode(route.Provider, route.UpstreamModel), job.Quality)
	quotaUnits, _ := s.providers.VideoQuotaUnits(route.Provider, quotaMode, videoJobQuotaOptions(job, route.UpstreamModel, inputs))
	// The initial creation path (selectSchedulableEligibleMediaRouteWithQuotaMode,
	// called from CreateVideoJob) always scopes account selection to the
	// requesting client key's AccountScope. A retry here must not silently
	// widen that: falling back to the unscoped account pool would let a key
	// restricted to e.g. free-tier/web-only accounts consume a premium or
	// console/build-only account's quota purely because its originally
	// pinned account had a transient failure.
	accountScope := clientkey.AccountScope{}
	if job.ClientKeyID > 0 {
		key, keyErr := s.clientKeys.Get(ctx, job.ClientKeyID)
		if keyErr != nil {
			if parent.Err() != nil {
				s.deferVideoJob(parent, job)
				return
			}
			s.failVideoJob(ctx, job, "client_key_unavailable", keyErr, 0, nil)
			return
		}
		accountScope = key.AccountScope()
	}
	wait := videoAccountWait
	if route.Provider == account.ProviderMuse {
		wait = museVideoAccountWait
	}
	admission := mediaAdmission{jobID: job.ID, budget: wait, onWait: func(stats *media.ImageScheduling) error {
		job.Phase = "waiting_account"
		job.Progress, job.ProgressStartedAt = 0, nil
		job.AccountID, job.AccountName = 0, ""
		job.Params.ImageScheduling = stats
		return s.saveMediaJob(ctx, &job)
	}}
	attemptPolicy := s.videoAttemptPolicy(ctx)
	excluded := make(map[uint64]bool)
	forbiddenEgressRetried := make(map[uint64]bool)
	var retryPinnedAccountID uint64
	failureAttempts := newFailureAttemptRecorder(http.MethodPost, "/videos/generations")
	var selection *selectionSession
	var lease *accountLease
	var releaseQuota func()
	var slotTimer *time.Timer
	defer func() {
		if slotTimer != nil {
			slotTimer.Stop()
		}
	}()
	// Every return gives the account's concurrency slot back.
	defer func() {
		if releaseQuota != nil {
			releaseQuota()
		}
		lease.Release()
	}()
	var result provider.VideoResult
	var lastErr error
	generationCtx, stopGeneration := context.WithTimeout(ctx, videoJobTimeout)
	defer stopGeneration()

	for attempt := 0; attemptPolicy.allows(attempt); attempt++ {
		attemptStarted := time.Now()
		err = nil
		if releaseQuota != nil {
			releaseQuota()
			releaseQuota = nil
		}
		if slotTimer != nil {
			slotTimer.Stop()
			slotTimer = nil
		}
		if lease != nil {
			lease.Release()
			lease = nil
		}
		// Budget-priced videos reselect just before submission: queued jobs do
		// not own their initial account's balance. Accepted jobs always resume on
		// their submitting account, irrespective of current quota or preference.
		pinnedAccountID := retryPinnedAccountID
		retryPinnedAccountID = 0
		if attempt == 0 && (quotaUnits == 0 || job.Submitted) {
			pinnedAccountID = job.AccountID
		}
		if resuming {
			// The checkpoint belongs to the account that submitted it: resume
			// there without a scheduling slot, or not at all.
			credential, resumeErr := s.jobCredential(ctx, job)
			if resumeErr != nil {
				if parent.Err() != nil {
					s.deferVideoJob(parent, job)
					return
				}
				if downloadOnly {
					s.failVideoJob(parent, job, "download_failed", resumeErr, 0, nil)
					return
				}
				s.endVideoJob(parent, job, media.StatusUncertain, "account_unavailable", errors.New("提交任务的账号已不可用，无法恢复上游任务"), 0, nil)
				return
			}
			lease = &accountLease{Credential: credential, QuotaMode: quotaMode}
		} else if pinnedAccountID > 0 && !excluded[pinnedAccountID] {
			lease, err = s.selector.AcquirePinnedForKey(mediaTry(ctx), route.Provider, pinnedAccountID, route.ID, route.UpstreamModel, quotaMode, true, accountScope)
			if err != nil {
				if !isSelectionUnavailable(err, SelectionSaturated) {
					excluded[pinnedAccountID] = true
				}
				lease, err = nil, nil
			}
		}
		if lease == nil {
			if selection == nil {
				selection, err = s.selector.beginSelectionSessionForKey(ctx, route.Provider, route.ID, route.UpstreamModel, quotaMode, "", excluded, false, accountScope)
				if err == nil {
					selection.quotaUnits = quotaUnits
				}
			}
			if err == nil {
				lease, err = selection.acquireMedia(generationCtx, excluded, accountScope, &admission)
			}
		}
		if err != nil {
			if errors.Is(err, errJobLost) || errors.Is(context.Cause(ctx), errJobLost) {
				return
			}
			if parent.Err() != nil {
				s.deferVideoJob(parent, job)
				return
			}
			var unavailable *SelectionUnavailableError
			if lastErr == nil && errors.As(err, &unavailable) {
				job.Phase = "scheduling"
				s.failVideoJob(parent, job, unavailable.Code(), err, unavailable.HTTPStatus(), nil)
				return
			}
			if lastErr == nil {
				lastErr = err
			}
			var limited interface{ VideoQuotaReason() string }
			if errors.As(lastErr, &limited) {
				s.failVideoJob(parent, job, limited.VideoQuotaReason(), lastErr, http.StatusTooManyRequests, failureAttempts.snapshot())
				return
			}
			if failure := ProviderUpstreamFailure(lastErr, job.AccountID, job.AccountName); failure != nil && failure.APIKeyRejected {
				s.failVideoJob(parent, job, provider.APIKeyRejectedCode, errors.New(provider.APIKeyRejectedMessage), failure.HTTPStatus, failureAttempts.snapshot())
				return
			}
			if stage, ok := provider.VideoErrorStage(lastErr); ok && stage == provider.VideoStageResultRejected {
				s.failVideoJob(parent, job, "video_result_invalid", lastErr, http.StatusBadGateway, failureAttempts.snapshot())
				return
			}
			s.failVideoJob(parent, job, "account_unavailable", lastErr, 0, failureAttempts.snapshot())
			return
		}
		if job.Phase == "waiting_account" {
			// Fence a cancellation (including from another instance) before
			// refreshing credentials or sending anything to the upstream.
			job.Phase = "generating"
			job.AccountID, job.AccountName = lease.Credential.ID, lease.Credential.DisplayName()
			if err := s.saveMediaJob(ctx, &job); err != nil {
				return
			}
		}
		excluded[lease.Credential.ID] = true
		credential := lease.Credential
		if !resuming { // jobCredential already ensured the submitting credential.
			var credErr error
			credential, credErr = s.accounts.EnsureCredential(ctx, credential, false)
			if credErr != nil {
				failureAttempts.captureCredentialFailure(lease.Credential, attemptStarted, false, credErr)
				lastErr = credErr
				if attemptPolicy.hasNext(attempt) {
					continue
				}
				s.failVideoJob(parent, job, "account_unavailable", credErr, 0, failureAttempts.snapshot())
				return
			}
			lease.Credential = credential
		}
		if !job.Submitted && quotaUnits > 0 {
			releaseQuota, err = s.selector.reserveVideoQuota(lease, quotaUnits)
			if err != nil {
				lastErr = err
				// This was a local selection race, not an upstream attempt. The
				// excluded set bounds retries without consuming the API attempt limit.
				attempt--
				continue
			}
		}
		// Only a fresh generation resets display progress. Resuming an accepted
		// upstream task keeps its attempt, even across worker recovery.
		freshGeneration := !job.Submitted
		if freshGeneration {
			progressStartedAt := time.Now().UTC()
			job.ProgressStartedAt = &progressStartedAt
			job.Progress = 1
		}
		if freshGeneration || job.AccountID != credential.ID || job.AccountName != credential.DisplayName() {
			job.AccountID, job.AccountName = credential.ID, credential.DisplayName()
			if err := s.saveMediaJob(ctx, &job); err != nil {
				if !errors.Is(err, errJobLost) {
					s.logger.Warn("video_job_account_write_failed", "job_id", job.ID, "account_id", credential.ID, "error", err)
				}
				return
			}
		}

		lastProgress := job.Progress
		origin := media.JobOrigin(job, string(audit.OperationVideo))
		record := s.videoDiagnostics(failureAttempts, origin)
		originCtx := provider.WithVideoDiagnostics(media.WithOrigin(ctx, origin), record)
		if downloadOnly && job.ResultAssetID != "" && s.mediaAssets != nil {
			// The prior worker may have committed the file immediately before
			// losing its claim. Do not download a second copy.
			asset, reader, openErr := s.mediaAssets.OpenVideo(ctx, job.ResultAssetID)
			if openErr == nil && reader != nil {
				_ = reader.Close()
				result = provider.VideoResult{AssetID: asset.ID, URL: job.UpstreamURL, ContentType: asset.MIMEType}
				break
			}
		}
		if job.UpstreamURL != "" {
			result = provider.VideoResult{URL: job.UpstreamURL, ContentType: job.ContentType}
		} else if downloadOnly {
			fetch, ok := adapter.(provider.VideoResultFetcher)
			if !ok || !job.Submitted || !provider.HasVideoCheckpoint(job.Checkpoint) {
				s.failVideoJob(parent, job, "video_result_invalid", provider.ErrInvalidVideoSource, 0, nil)
				return
			}
			fetchCtx, stop := context.WithTimeout(originCtx, videoDeliveryTimeout)
			result, err = fetch.FetchVideoResult(fetchCtx, lease.Credential, job.ID, job.Checkpoint, s.videoTransferReporter(originCtx, &job))
			stop()
			if status := provider.ErrorHTTPStatusOrZero(err); err != nil && route.Provider == account.ProviderMuse && (status == http.StatusGatewayTimeout || status == http.StatusUnprocessableEntity) {
				// Still no file in the thread: not a transfer problem.
				s.failVideoJob(parent, job, media.VideoResultTimeout, err, status, nil)
				return
			}
			if err != nil {
				err = provider.NewMediaPostProcessingError(provider.MediaPostProcessingDownload, err)
			}
		} else {
			result, err = adapter.GenerateVideo(provider.WithVideoDiagnostics(media.WithOrigin(generationCtx, origin), record), provider.VideoRequest{
				OnTransfer: s.videoTransferReporter(originCtx, &job),
				WaitingUpload: func() {
					job.Phase = "waiting_upload"
					job.Progress = 99
					_ = s.saveMediaJob(ctx, &job)
				},
				Credential: lease.Credential, Billing: lease.Billing, JobID: job.ID, Model: route.UpstreamModel,
				Operation: operation,
				Prompt:    job.Prompt, Duration: job.Seconds, AspectRatio: job.Size, Resolution: job.Quality,
				ImageURL: inputs.imageURL, LastFrameURL: inputs.lastFrameURL, ReferenceURLs: inputs.referenceURLs,
				Keyframes: inputs.keyframes, GenerateAudio: inputs.generateAudio,
				ReferenceVideoURLs: inputs.referenceVideoURLs, AudioURLs: inputs.audioURLs, Files: inputs.files, ReferenceAudios: inputs.referenceAudios, VideoURL: inputs.videoURL,
				Checkpoint: job.Checkpoint,
				SaveCheckpoint: func(value string) error {
					next := job
					next.Checkpoint, next.Submitted = value, value != ""
					if err := s.saveMediaJob(ctx, &next); err != nil {
						return err
					}
					job = next
					if slotTimer == nil && route.Provider == account.ProviderMuse && lease.release != nil && provider.HasVideoCheckpoint(value) {
						// Muse renders accepted videos side by side. A slow one
						// must not keep its account from taking the next job.
						lease.release = sync.OnceFunc(lease.release)
						slotTimer = time.AfterFunc(museVideoSlotHold, lease.release)
					}
					return nil
				},
				Progress: func(value int) {
					value = min(99, max(1, value))
					if value-lastProgress < 5 {
						return
					}
					lastProgress = value
					job.Progress = value
					_ = s.saveMediaJob(ctx, &job)
				},
			})
		}
		if err == nil && result.AssetID == "" && result.URL == "" {
			err = provider.WrapVideoStage(provider.VideoStageSubmitted, 0, errors.New("上游未返回可取回的视频结果"))
		}
		generated := err == nil
		if generated && quotaUnits > 0 && result.Seconds > 0 && result.Seconds != job.Seconds {
			actual := videoJobQuotaOptions(job, route.UpstreamModel, inputs)
			actual.Duration = result.Seconds
			if units, known := s.providers.VideoQuotaUnits(route.Provider, lease.QuotaMode, actual); known {
				quotaUnits = units
			}
		}
		if generated && result.Seconds > 0 && result.Seconds != job.Seconds {
			// Record actual output. A longer-than-requested clip is not permission
			// to increase the client's reserved quote.
			if result.Seconds < job.Seconds {
				if pricing, ok := s.resolveVideoPricing(operation, route.Provider, route.UpstreamModel, job.Quality, result.Seconds, job.InputImageCount); ok && (job.Price == nil || pricing.CostInUSDTicks <= job.Price.CostInUSDTicks) {
					job.Price = &pricing
				}
			}
			job.Seconds = result.Seconds
		}
		if err == nil && result.AssetID == "" && result.URL != "" {
			stopGeneration()
			job.UpstreamURL, job.ContentType, job.Submitted = result.URL, result.ContentType, true
			job.Phase = "downloading"
			// Persist the accepted result before any download. From this
			// point even a crash cannot take the generation branch again.
			if err = s.saveMediaJob(ctx, &job); err != nil {
				s.logger.Warn("video_delivery_checkpoint_failed", "job_id", job.ID, "error", err)
				return
			}
			result, err = s.persistRemoteVideo(originCtx, &job, adapter, lease.Credential, result)
			if err != nil {
				if errors.Is(err, errJobLost) || errors.Is(context.Cause(ctx), errJobLost) {
					return
				}
				if parent.Err() != nil {
					s.deferVideoJob(parent, job)
					return
				}
				code := "download_failed"
				if permanentDownloadFailure(err) {
					code = "video_result_invalid"
				}
				// Delivery errors must not disable a valid API credential,
				// trigger generation failover or charge upstream quota twice.
				if s.endVideoJob(parent, job, media.StatusFailed, code, err, provider.ErrorHTTPStatusOrZero(err), failureAttempts.snapshot()) && job.ResumeGeneration == 0 && quotaUnits > 0 {
					s.consumeMediaQuota(route, job.AccountID, lease.QuotaMode, quotaUnits)
				}
				return
			}
		}
		if err == nil {
			break
		}
		if errors.Is(err, errJobLost) || errors.Is(context.Cause(ctx), errJobLost) {
			// Canceled, or recovered by another worker: the job is no longer ours.
			return
		}
		lastErr = err
		captureVideoAttempt(failureAttempts, lease.Credential, attemptStarted, err)
		if parent.Err() != nil {
			s.deferVideoJob(parent, job)
			return
		}

		failureCtx, failureCancel := context.WithTimeout(context.Background(), finalizationTimeout)
		failureHandled := false
		retriableCreate := false
		stage, hasStage := provider.VideoErrorStage(err)
		// A stage label cannot override a persisted submission. A retry
		// requires a fresh create and a durably cleared checkpoint.
		safeCreateFailure := hasStage && stage == provider.VideoStageCreate && !job.Submitted && !resuming
		status, hasStatus := provider.ErrorHTTPStatus(err)
		classifiedFailure := ProviderUpstreamFailure(err, lease.Credential.ID, lease.Credential.DisplayName())
		var videoQuota interface {
			ExhaustedVideoModels() []string
			VideoQuotaReason() string
			SafeToResubmit() bool
		}
		limited := status == http.StatusTooManyRequests && errors.As(err, &videoQuota)
		if limited {
			s.selector.blockMuseMedia(failureCtx, lease, videoQuota.VideoQuotaReason(), videoQuota.ExhaustedVideoModels())
			retriableCreate = safeCreateFailure && videoQuota.SafeToResubmit()
			failureHandled = true
			if retriableCreate {
				job.Progress = 1
			}
		} else if hasStage && stage == provider.VideoStageResultRejected && !job.Submitted && !resuming {
			s.selector.MarkFailure(failureCtx, lease.Credential, http.StatusBadGateway, 0)
			if lease.QuotaMode != "" {
				s.accounts.QueueQuotaRefresh(lease.Credential.ID, lease.QuotaMode)
			}
			failureHandled, retriableCreate = true, true
			job.Progress = 1
		} else if classifiedFailure != nil && classifiedFailure.APIKeyRejected {
			s.selector.MarkFailure(failureCtx, lease.Credential, status, 0)
			failureHandled, retriableCreate = true, safeCreateFailure
		} else if errors.Is(err, provider.ErrUnauthorized) {
			if lease.Credential.Provider == account.ProviderMuse {
				// Verify the login page without replaying a submitted video.
				_, _ = s.accounts.RenewRejectedCredential(failureCtx, lease.Credential)
			} else if lease.Credential.AuthType == account.AuthTypeSSO {
				s.markSSOCredentialRejected(failureCtx, lease.Credential, fmt.Sprintf("%s SSO credential rejected", lease.Credential.Provider))
			}
			failureHandled = true
			retriableCreate = safeCreateFailure
		} else if hasStatus {
			switch {
			case provider.IsRequestScopedError(err) || (classifiedFailure != nil && classifiedFailure.SafetyRejection):
				// The request itself was refused; any account would be refused the
				// same way, so it neither cools this account down nor fails over.
				failureHandled = true
			case status == http.StatusUnauthorized && lease.Credential.AuthType == account.AuthTypeSSO:
				s.markSSOCredentialRejected(failureCtx, lease.Credential, fmt.Sprintf("%s SSO credential rejected", lease.Credential.Provider))
				failureHandled = true
				retriableCreate = safeCreateFailure
			case status == http.StatusForbidden && s.providers.RetryForbiddenAsEgress(lease.Credential.Provider):
				// Web anti-bot 403 is egress-scoped. Retry the same account once so
				// egress invalidation can rebuild the route, then move on normally.
				failureHandled = true
				if safeCreateFailure {
					if !forbiddenEgressRetried[lease.Credential.ID] {
						forbiddenEgressRetried[lease.Credential.ID] = true
						retryPinnedAccountID = lease.Credential.ID
						delete(excluded, lease.Credential.ID)
					}
					retriableCreate = true
				}
			case status == http.StatusForbidden && s.providers.Failure(lease.Credential.Provider).AuthenticatedForbidden:
				// A paid Build account is entitled to video, so its 403 is request-level.
				if !account.IsBuildSuper(lease.Credential, lease.Billing) {
					s.selector.MarkFailure(failureCtx, lease.Credential, status, 0)
				}
				failureHandled = true
				retriableCreate = safeCreateFailure && !account.IsBuildSuper(lease.Credential, lease.Billing)
			case (status == http.StatusPaymentRequired || status == http.StatusTooManyRequests) && lease.QuotaMode != "":
				state, reconcileErr := s.accounts.ReconcileRateLimit(failureCtx, lease.Credential.ID, lease.QuotaMode, 0)
				s.applyRateLimitReconciliation(failureCtx, lease.Credential, status, 0, state, reconcileErr)
				failureHandled = true
				retriableCreate = safeCreateFailure
			case status == http.StatusTooManyRequests || status == http.StatusPaymentRequired:
				s.selector.MarkFailure(failureCtx, lease.Credential, status, 0)
				failureHandled = true
				retriableCreate = safeCreateFailure
			case status >= http.StatusInternalServerError:
				// A 5xx may be returned after the upstream accepted the job. Never
				// switch accounts without an idempotency guarantee.
				failureHandled = true
				retriableCreate = false
			default:
				s.selector.MarkFailure(failureCtx, lease.Credential, status, 0)
				failureHandled = true
				retriableCreate = false
			}
		}
		if !failureHandled && !provider.IsMediaPostProcessingError(err) {
			s.selector.MarkFailure(failureCtx, lease.Credential, 0, 0)
			retriableCreate = safeCreateFailure
		}
		failureCancel()
		applyMediaJobEgress(&job, egressTrace, route.Provider)
		s.logVideoGenerationFailure(job, lease.Credential, err)

		// Poll/post-processing failures are bound to the already-created upstream job.
		if provider.IsMediaPostProcessingError(err) || (hasStage && stage == provider.VideoStagePoll) || !retriableCreate || !attemptPolicy.hasNext(attempt) {
			// Debit only the worker that commits the terminal state. A
			// shutdown or lost claim leaves this same upstream job resumable.
			finish := func(status media.Status, code string, cause error, upstream int) {
				if s.endVideoJob(parent, job, status, code, cause, upstream, failureAttempts.snapshot()) &&
					quotaUnits > 0 && (generated || job.Submitted) && job.ResumeGeneration == 0 {
					s.consumeMediaQuota(route, job.AccountID, lease.QuotaMode, quotaUnits)
				}
			}
			if _, ok := adapter.(provider.VideoResultFetcher); ok && job.Submitted && provider.HasVideoCheckpoint(job.Checkpoint) && provider.IsMediaPostProcessingError(err) {
				code := "download_failed"
				if permanentDownloadFailure(err) {
					code = "video_result_invalid"
				}
				finish(media.StatusFailed, code, err, provider.ErrorHTTPStatusOrZero(err))
				return
			}
			if hasStage && (stage == provider.VideoStageSubmitted || (stage == provider.VideoStageCreate && !safeCreateFailure)) {
				finish(media.StatusUncertain, "submission_uncertain", err, provider.ErrorHTTPStatusOrZero(err))
				return
			}
			failureCode, publicErr := "generation_failed", err
			upstreamStatus := 0
			if hasStatus {
				upstreamStatus = status
			}
			if hasStage && stage == provider.VideoStageResultRejected {
				failureCode = "video_result_invalid"
			} else if route.Provider == account.ProviderMuse && job.Submitted && status == http.StatusGatewayTimeout {
				failureCode, publicErr = media.VideoResultTimeout, errors.New("Muse 仍未交付视频，可稍后在媒体任务中重新取回，不会再次生成")
			} else if classifiedFailure != nil && classifiedFailure.APIKeyRejected {
				failureCode, publicErr = provider.APIKeyRejectedCode, errors.New(provider.APIKeyRejectedMessage)
			} else if classifiedFailure != nil && classifiedFailure.SafetyRejection {
				failureCode = provider.ContentPolicyViolation
			} else if errors.Is(err, provider.ErrUnauthorized) || (hasStatus && (status == http.StatusUnauthorized || status == http.StatusForbidden)) {
				failureCode, publicErr = "provider_unavailable", errors.New("上游服务暂不可用")
			} else if hasStatus && status == http.StatusServiceUnavailable && provider.IsRequestScopedError(err) {
				failureCode = "provider_unavailable"
				if msg, ok := provider.ErrorPublicMessage(err); ok {
					publicErr = errors.New(msg)
				}
			} else if hasStatus && status == http.StatusTooManyRequests {
				failureCode = "rate_limited"
				if limited {
					failureCode = videoQuota.VideoQuotaReason()
				}
			}
			finish(media.StatusFailed, failureCode, publicErr, upstreamStatus)
			return
		}
		// Explicit refusal or rejected output: switch within the existing attempt budget.
		continue
	}
	if lease == nil {
		s.failVideoJob(parent, job, "account_unavailable", ErrNoAvailableAccount, 0, failureAttempts.snapshot())
		return
	}

	now := time.Now().UTC()
	job.Status, job.Progress, job.UpstreamURL, job.ContentType = media.StatusCompleted, 100, result.URL, result.ContentType
	// 成功终态必须清空历史错误字段，避免管理端/恢复路径把中间失败文案当成最终结果。
	job.ErrorCode, job.ErrorMessage = "", ""
	if result.AssetID != "" {
		job.ResultAssetID = result.AssetID
	}
	applyMediaJobEgress(&job, egressTrace, route.Provider)
	job.LeaseUntil, job.UpdatedAt, job.CompletedAt = nil, now, &now
	if err := s.persistVideoJobWithRetry(parent, job); err != nil {
		s.logger.Error("video_job_terminal_write_failed", "job_id", job.ID, "error", err)
		return
	}
	s.selector.markSuccess(context.Background(), lease.Credential, lease.QuotaProbe)
	if job.ResumeGeneration == 0 {
		s.consumeMediaQuota(route, job.AccountID, lease.QuotaMode, max(1, quotaUnits))
	}
	if err := s.recordVideoAudit(context.Background(), job, time.Since(startedAt).Milliseconds(), http.StatusOK, failureAttempts.snapshot()); err != nil {
		s.logger.Error("video_usage_record_failed", "job_id", job.ID, "event_id", videoEventID(job), "error", err)
	}
	// 输入回收放在账号状态、计费和审计收尾之后，存储抖动不得延迟关键终态逻辑。
	s.releaseJobInputs(job)
}

func waitVideoOutputRetry(ctx context.Context, attempt int) error {
	delays := [...]time.Duration{200 * time.Millisecond, 750 * time.Millisecond}
	timer := time.NewTimer(delays[min(attempt, len(delays)-1)])
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *Service) failVideoJob(ctx context.Context, job media.Job, code string, err error, upstreamStatus int, attempts []audit.Attempt) {
	s.endVideoJob(ctx, job, media.StatusFailed, code, err, upstreamStatus, attempts)
}

// endVideoJob records a failed or uncertain outcome. Uncertain jobs keep
// their inputs so an administrator can retry them. Only the worker that
// persisted the terminal transition should settle the local quota estimate.
func (s *Service) endVideoJob(ctx context.Context, job media.Job, status media.Status, code string, err error, upstreamStatus int, attempts []audit.Attempt) bool {
	if failure := ProviderUpstreamFailure(err, job.AccountID, job.AccountName); failure != nil && failure.SafetyRejection {
		code = provider.ContentPolicyViolation
	}
	now := time.Now().UTC()
	job.Status, job.ErrorCode, job.ErrorMessage = status, code, jobErrorMessage(err)
	if code == "download_failed" {
		// Transport errors can include a signed result URL.
		job.ErrorMessage = "上游已生成视频，但下载或归档失败。可仅重试下载。"
	}
	job.LeaseUntil, job.UpdatedAt, job.CompletedAt = nil, now, &now
	if updateErr := s.persistVideoJobWithRetry(ctx, job); updateErr != nil {
		s.logger.Error("video_job_terminal_write_failed", "job_id", job.ID, "error", updateErr)
		return false
	}
	if auditErr := s.recordVideoAudit(context.Background(), job, max(int64(0), now.Sub(job.CreatedAt).Milliseconds()), upstreamStatus, attempts); auditErr != nil {
		s.logger.Error("video_usage_record_failed", "job_id", job.ID, "event_id", videoEventID(job), "error", auditErr)
	}
	s.cancelBillingReservation(videoEventID(job))
	if status != media.StatusUncertain {
		s.releaseJobInputs(job)
	}
	return true
}

func (s *Service) videoAttemptPolicy(ctx context.Context) routingAttemptPolicy {
	return newRequestRoutingAttemptPolicy(int(s.videoMaxAttempts.Load()), creativeAccountID(ctx) != 0)
}

func (s *Service) logVideoGenerationFailure(job media.Job, credential account.Credential, err error) {
	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	attributes := []any{
		"job_id", job.ID,
		"request_id", job.RequestID,
		"account_id", credential.ID,
		"provider", credential.Provider,
		"model", job.UpstreamModel,
		"egress_scope", job.EgressScope,
		"egress_mode", job.EgressMode,
		"error", diagnosticpkg.Text(err.Error(), 512),
	}
	if status, ok := provider.ErrorHTTPStatus(err); ok {
		attributes = append(attributes, "upstream_status", status)
	}
	if job.EgressNodeID != nil {
		attributes = append(attributes, "egress_node_id", *job.EgressNodeID, "egress_node_name", job.EgressNodeName)
	}
	logger.Warn("video_generation_failed", attributes...)
}

func (s *Service) deferVideoJob(ctx context.Context, job media.Job) {
	now := time.Now().UTC()
	leaseUntil := now.Add(5 * time.Minute)
	job.Status = media.StatusInProgress
	job.LeaseUntil = &leaseUntil
	job.UpdatedAt = now
	job.ErrorCode = ""
	job.ErrorMessage = ""
	if err := s.persistVideoJobWithRetry(ctx, job); err != nil {
		s.logger.Error("video_job_defer_write_failed", "job_id", job.ID, "error", err)
	}
}

// persistVideoJobWithRetry 至少执行一次收尾写入；后续退避可被工作进程关闭信号取消。
func (s *Service) persistVideoJobWithRetry(ctx context.Context, job media.Job) error {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		lastErr = s.mediaJobs.UpdateMediaJob(writeCtx, job)
		cancel()
		if lastErr == nil {
			return nil
		}
		if attempt < 3 {
			timer := time.NewTimer(time.Duration(attempt) * 100 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return errors.Join(lastErr, ctx.Err())
			case <-timer.C:
			}
		}
	}
	return lastErr
}
