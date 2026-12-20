package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/audit"
	"github.com/chenyme/grok2api/backend/internal/domain/clientkey"
	mediadomain "github.com/chenyme/grok2api/backend/internal/domain/media"
	modeldomain "github.com/chenyme/grok2api/backend/internal/domain/model"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/pkg/requestmeta"
	"github.com/chenyme/grok2api/backend/internal/pkg/requestparams"
)

// ImageInput contains the shared Images API parameters. Only an edit has
// ImageURLs and an optional MaskURL, supplied as data URIs or HTTPS URLs.
type ImageInput struct {
	Files             []provider.ReferenceFile
	Complexity        string
	FrameCount        *int
	FrameDurationMS   *int
	OutputCompression *int

	RequestID      string
	ClientKey      clientkey.Key
	PublicModel    string
	Prompt         string
	ImageURLs      []string
	MaskURL        string
	Count          int
	Size           string
	AspectRatio    string
	Resolution     string
	Quality        string
	ResponseFormat string
	OutputFormat   string
	Background     string
	Streaming      bool
	PartialImages  int
	Method         string
	Path           string
	Headers        map[string][]string
}

// Keep the two existing gateway input names for in-process callers.
type ImageGenerationInput = ImageInput
type ImageEditInput = ImageInput

// ImageRequestRejectedError carries a provider's client-safe rejection of the
// image parameters after every same-name route rejected the request.
type ImageRequestRejectedError struct{ Err error }

func (e *ImageRequestRejectedError) Error() string { return e.Err.Error() }

func (e *ImageRequestRejectedError) Unwrap() error { return e.Err }

type imageProviderSupport func(accountdomain.Provider) bool

type imageExecution func(context.Context, accountdomain.Provider, accountdomain.Credential, string, provider.ImageRequestOptions) (*provider.Response, error)

func (s *Service) UpdateMaxImageCount(limit int) { s.maxImageCount.Store(int32(limit)) }

func (s *Service) GenerateImage(ctx context.Context, input ImageInput) (*Result, error) {
	if len(input.ImageURLs) > 0 || input.MaskURL != "" {
		return nil, &ImageRequestRejectedError{Err: errors.New("参考图和蒙版请使用 /v1/images/edits")}
	}
	return s.runImages(ctx, input, audit.OperationImage, modeldomain.CapabilityImage, func(providerValue accountdomain.Provider) bool {
		_, ok := s.providers.ImageGeneration(providerValue)
		return ok
	}, func(executionCtx context.Context, providerValue accountdomain.Provider, credential accountdomain.Credential, upstream string, effective provider.ImageRequestOptions) (*provider.Response, error) {
		adapter, ok := s.providers.ImageGeneration(providerValue)
		if !ok {
			return nil, ErrNoAvailableAccount
		}
		return adapter.GenerateImage(executionCtx, provider.ImageGenerationRequest{
			Credential: credential, Model: upstream, Prompt: input.Prompt, Files: input.Files, Count: effective.Count,
			Size: effective.Size, AspectRatio: effective.AspectRatio, Resolution: effective.Resolution, Quality: effective.Quality,
			ResponseFormat: effective.ResponseFormat, Streaming: effective.Streaming, PartialImages: effective.PartialImages,
			Complexity: effective.Complexity, FrameCount: effective.FrameCount, FrameDurationMS: effective.FrameDurationMS, OutputCompression: effective.OutputCompression, OutputFormat: effective.OutputFormat, Background: effective.Background,
		})
	})
}

func (s *Service) EditImage(ctx context.Context, input ImageInput) (*Result, error) {
	return s.runImages(ctx, input, audit.OperationImageEdit, modeldomain.CapabilityImageEdit, func(providerValue accountdomain.Provider) bool {
		_, ok := s.providers.ImageEdit(providerValue)
		return ok
	}, func(executionCtx context.Context, providerValue accountdomain.Provider, credential accountdomain.Credential, upstream string, effective provider.ImageRequestOptions) (*provider.Response, error) {
		adapter, ok := s.providers.ImageEdit(providerValue)
		if !ok {
			return nil, ErrNoAvailableAccount
		}
		return adapter.EditImage(executionCtx, provider.ImageEditRequest{
			Credential: credential, Model: upstream, Prompt: input.Prompt, Files: input.Files,
			ImageURLs: input.ImageURLs[:effective.InputImages], Count: effective.Count, Size: effective.Size, AspectRatio: effective.AspectRatio,
			Resolution: effective.Resolution, Quality: effective.Quality, ResponseFormat: effective.ResponseFormat,
			Streaming: effective.Streaming, PartialImages: effective.PartialImages,
			Complexity: effective.Complexity, FrameCount: effective.FrameCount, FrameDurationMS: effective.FrameDurationMS, OutputCompression: effective.OutputCompression, OutputFormat: effective.OutputFormat, Background: effective.Background, MaskURL: input.MaskURL,
		})
	})
}

// Build one option set for both auditing and routing. Each parallel batch
// gets its own count without changing the original requested count.
func (s *Service) runImages(ctx context.Context, in ImageInput, operation audit.Operation, capability modeldomain.Capability, supports imageProviderSupport, execute imageExecution) (result *Result, err error) {
	options := provider.ImageRequestOptions{
		Edit: operation == audit.OperationImageEdit, Count: in.Count, InputImages: len(in.ImageURLs), ReferenceFiles: len(in.Files), HasMask: in.MaskURL != "",
		Size: in.Size, AspectRatio: in.AspectRatio, Resolution: in.Resolution, Quality: in.Quality,
		ResponseFormat: in.ResponseFormat, Complexity: in.Complexity, FrameCount: in.FrameCount, FrameDurationMS: in.FrameDurationMS,
		OutputCompression: in.OutputCompression, OutputFormat: in.OutputFormat, Background: in.Background,
		Streaming: in.Streaming, PartialImages: in.PartialImages,
	}
	params := imageParameters(in.PublicModel, in.Prompt, options)
	if options.Edit {
		params["images"], params["mask"] = in.ImageURLs, in.MaskURL
	}
	ctx = withImageBackground(requestparams.WithClient(ctx, params), in.Background)
	if limit := int(s.maxImageCount.Load()); limit > 0 && in.Count > limit {
		return nil, &ImageRequestRejectedError{Err: fmt.Errorf("单次最多生成 %d 张图片", limit)}
	}
	var admission mediaAdmission
	var history *imageHistory
	if s.mediaJobs != nil {
		history = newImageHistory(ctx, in, options.Edit)
		defer func() {
			history.job.Params.ImageScheduling = admission.stats
			history.attach(s, result, err)
		}()
	}
	draw := func(ctx context.Context, count int, extra bool) (*Result, error) {
		batch := options
		batch.Count = count
		wait := &admission
		if extra {
			wait = nil
		}
		return s.executeImage(ctx, in.RequestID, in.ClientKey, in.PublicModel, in.Prompt, operation, capability, supports, execute, batch, in.Method, in.Path, in.Headers, wait, history)
	}
	if in.Count > 1 && !in.Streaming {
		return s.drawImageBatches(ctx, in.Count, s.fansOutImages(ctx, in.PublicModel), draw)
	}
	return draw(ctx, in.Count, false)
}

func (s *Service) executeImage(
	ctx context.Context,
	requestID string,
	key clientkey.Key,
	publicModel string,
	prompt string,
	operation audit.Operation,
	capability modeldomain.Capability,
	supports imageProviderSupport,
	execute imageExecution,
	options provider.ImageRequestOptions,
	method string,
	path string,
	headers map[string][]string,
	// A nil admission marks an image drawn next to its siblings: it
	// gives up without an audit when no account is free
	// (errImageAccountsBusy), so the next round can draw it later.
	admission *mediaAdmission,
	history *imageHistory,
) (*Result, error) {
	ctx, parameters := requestparams.Start(ctx, imageParameters(publicModel, prompt, options))
	ctx, egressTrace := infraegress.WithTrace(ctx)
	startedAt := time.Now()
	eventID := newAuditEventID()
	streaming := options.Streaming
	routes, err := s.models.GetByPublicIDCandidates(ctx, publicModel)
	if err != nil {
		return nil, ErrModelNotFound
	}
	// Routes whose provider rejects the parameters are dropped; the first
	// rejection surfaces only when no other target remains.
	var rejection error
	effectiveOptions := make(map[uint64]provider.ImageRequestOptions, len(routes))
	eligible := make([]modeldomain.Route, 0, len(routes))
	for _, candidate := range routes {
		if candidate.Capability != capability || !supports(candidate.Provider) {
			continue
		}
		candidateOptions := options
		candidateOptions.UpstreamModel = candidate.UpstreamModel
		normalized, normalizeErr := s.providers.NormalizeImageRequest(candidate.Provider, candidateOptions)
		if normalizeErr != nil {
			if rejection == nil {
				rejection = &ImageRequestRejectedError{Err: normalizeErr}
			}
			continue
		}
		eligible = append(eligible, candidate)
		effectiveOptions[candidate.ID] = normalized
	}
	if len(eligible) == 0 && rejection != nil {
		return nil, rejection
	}
	routes = eligible
	route, preselectedSession, err := s.selectSchedulableMediaRouteWithQuotaMode(ctx, routes, key, capability, true, supports, func(route modeldomain.Route) string {
		if mode := effectiveOptions[route.ID].QuotaMode; mode != "" {
			return mode
		}
		return s.providers.ImageQuotaMode(route.Provider, route.UpstreamModel, options.Edit)
	})
	if err != nil && admission == nil {
		return nil, errImageAccountsBusy
	}
	if err != nil {
		// Preserve the established failure-audit path when every eligible target
		// is currently unschedulable. The request loop will reproduce the
		// selection error for the representative route after auditBase exists.
		route, err = s.selectMediaRoute(routes, key, capability, supports)
		if err != nil {
			if rejection != nil && errors.Is(err, ErrNoAvailableAccount) {
				return nil, rejection
			}
			return nil, err
		}
		preselectedSession = nil
	}
	options = effectiveOptions[route.ID]
	parameters.SetEffective(imageParameters(route.UpstreamModel, prompt, options))
	resolution, quality := options.Resolution, options.Quality
	requestedCount, inputImageCount := options.Count, options.InputImages
	externalModel := modeldomain.ExternalPublicID(route.Provider, route.PublicID)
	auditBase := audit.Record{
		EventID: eventID, RequestID: requestID, ClientKeyID: key.ID, ClientKeyName: key.Name,
		ClientIP:     requestmeta.ClientIP(ctx),
		ModelRouteID: route.ID, ModelPublicID: externalModel, ModelUpstreamModel: modeldomain.DisplayUpstreamModel(route.Provider, route.UpstreamModel),
		Provider: string(route.Provider), Operation: operation, UsageSource: audit.UsageSourceNone, Streaming: streaming,
		RequestMethod: method, RequestPath: path, RequestHeaders: headers,
		RequestParameters: parameters,
	}
	if operation == audit.OperationImageEdit {
		auditBase.MediaInputImages = int64(max(0, inputImageCount))
	}
	if err := s.checkLedgerReady(); err != nil {
		auditBase.ErrorCode = "ledger_unavailable"
		history.observe(auditBase, options, nil, "计费服务不可用")
		return nil, err
	}
	failureAttempts := newFailureAttemptRecorder(method, path)
	writeFailureAudit := func(statusCode int, errorCode string, credential *accountdomain.Credential) {
		record := auditBase
		record.StatusCode = statusCode
		record.ErrorCode = errorCode
		record.Attempts = failureAttempts.snapshot()
		history.observe(record, options, credential, "")
		s.persistFailureAudit(record, startedAt, egressTrace, credential)
	}
	pricingModel := s.providers.PricingModel(route.Provider, route.UpstreamModel)
	pricingResolution, pricingQuality := resolution, quality
	if definition, _ := s.providers.Definition(route.Provider); (definition.Media.ImageGenerationModelPriced && operation == audit.OperationImage) || (definition.Media.ImageEditModelPriced && operation == audit.OperationImageEdit) {
		// The product is selected through the catalog model and only
		// effective image shape/count are forwarded. Do not reserve or record a price tier
		// derived from resolution/quality compatibility fields.
		pricingResolution, pricingQuality = "", ""
	}
	quote := s.pricing.ImageQuote(route.Provider, pricingModel, pricingResolution, pricingQuality, options.Edit, inputImageCount)
	reserved := false
	reservationCount := 0
	reserveBatch := func(count int) error {
		if count == reservationCount {
			return nil
		}
		if reserved {
			// Only pre-submission retries can resize this batch. Release its
			// previous hold before reserving the newly selected account's count.
			if err := s.clientKeys.CancelBilling(ctx, eventID); err != nil {
				return err
			}
			reserved = false
		}
		reservation, priced := quote(count)
		if priced {
			var err error
			reserved, err = s.clientKeys.ReserveBilling(ctx, key, eventID, reservation.CostInUSDTicks, mediaBillingReservationTTL)
			if err != nil {
				return err
			}
		}
		reservationCount = count
		return nil
	}
	finalizationOwnsReservation := false
	releaseQuota := func() {}
	defer func() {
		if !finalizationOwnsReservation {
			releaseQuota()
		}
		if reserved && !finalizationOwnsReservation {
			s.cancelBillingReservation(eventID)
		}
	}()
	quotaMode := options.QuotaMode
	if quotaMode == "" {
		quotaMode = s.providers.ImageQuotaMode(route.Provider, route.UpstreamModel, options.Edit)
	}
	webImage := route.Provider == accountdomain.ProviderChatGPT && quotaMode == provider.ChatGPTWebImageMode
	quotaRefreshGroup := s.providers.QuotaRefreshGroup(route.Provider, route.UpstreamModel)
	attemptPolicy := newRequestRoutingAttemptPolicy(int(s.maxAttempts.Load()), creativeAccountID(ctx) != 0)
	excluded := make(map[uint64]bool)
	authRetried := make(map[uint64]bool)
	selection := preselectedSession
	var lease *accountLease
	var credential accountdomain.Credential
	var response *provider.Response
	var lastCredentialFailure *accountdomain.Credential
	var lastCredentialError error
	var lastUpstreamFailure *UpstreamFailure
	var lastQuotaFailure error
	prepareFailures := 0
	var imageBody *imageResultBody
	batchOptions := options
	releaseAttempt := func() {
		releaseQuota()
		releaseQuota = func() {}
		lease.Release()
	}
	for attempt := 0; attemptPolicy.allows(attempt); attempt++ {
		// A skipped attempt must not leave its error or response to the next one.
		err, response = nil, nil
		if selection == nil {
			selection, err = s.selector.beginSelectionSessionForKey(ctx, route.Provider, route.ID, route.UpstreamModel, quotaMode, "", excluded, false, key.AccountScope())
		}
		if err == nil {
			lease, err = selection.acquireMedia(ctx, excluded, key.AccountScope(), admission)
		}
		if err != nil {
			if admission == nil && attempt == 0 {
				return nil, errImageAccountsBusy
			}
			if errors.Is(lastCredentialError, provider.ErrImagePrepareUnavailable) && ctx.Err() == nil {
				writeFailureAudit(http.StatusBadGateway, provider.ImagePrepareUnavailable, lastCredentialFailure)
				return nil, lastCredentialError
			}
			if lastUpstreamFailure != nil && lastCredentialError == nil {
				writeFailureAudit(lastUpstreamFailure.HTTPStatus, lastUpstreamFailure.Code, lastCredentialFailure)
				return nil, lastUpstreamFailure
			}
			if lastQuotaFailure != nil && lastUpstreamFailure == nil && lastCredentialError == nil {
				writeFailureAudit(http.StatusTooManyRequests, "upstream_quota_exhausted", lastCredentialFailure)
				return nil, lastQuotaFailure
			}
			errorCode := "upstream_unavailable"
			statusCode := http.StatusServiceUnavailable
			var selectionFailure *SelectionUnavailableError
			if ctx.Err() != nil {
				errorCode, statusCode = "request_canceled", 499
			} else if errors.As(err, &selectionFailure) {
				errorCode = selectionFailure.Code()
				statusCode = selectionFailure.HTTPStatus()
			}
			writeFailureAudit(statusCode, errorCode, lastCredentialFailure)
			return nil, fmt.Errorf("%w: %w", ErrNoAvailableAccount, err)
		}
		excluded[lease.Credential.ID] = true
		batchOptions, releaseQuota, err = s.reserveImageQuota(lease, options)
		if err != nil {
			lastQuotaFailure = err
			releaseAttempt()
			attempt-- // A local budget check did not contact the upstream.
			continue
		}
		requestedCount = batchOptions.Count
		parameters.SetEffective(imageParameters(route.UpstreamModel, prompt, batchOptions))
		if err := reserveBatch(requestedCount); err != nil {
			auditBase.ErrorCode = "billing_reservation_failed"
			history.observe(auditBase, batchOptions, &lease.Credential, "图片请求费用预留失败")
			releaseAttempt()
			return nil, err
		}
		attemptStarted := time.Now()
		credential, err = s.accounts.EnsureCredential(ctx, lease.Credential, false)
		if err != nil {
			failureAttempts.captureCredentialFailure(lease.Credential, attemptStarted, false, err)
			s.logger.Error("image_credential_failed", "event_id", eventID, "request_id", requestID, "model", externalModel, "provider", route.Provider, "account_id", lease.Credential.ID, "error", err)
			failedCredential := lease.Credential
			lastCredentialFailure = &failedCredential
			lastCredentialError = err
			releaseAttempt()
			continue
		}
		if webImage && creativeAccountID(ctx) == 0 && !s.selector.webImages.begin(credential.ID, time.Now()) {
			releaseAttempt()
			attempt--
			continue
		}
		lease.markSelectorUpstreamStarted()
		// Assets the provider saves for this attempt carry its provenance.
		originCtx := history.withOutputs(ctx, s, mediadomain.Origin{
			Provider: string(route.Provider), Model: externalModel, UpstreamModel: auditBase.ModelUpstreamModel,
			ClientKeyID: key.ID, ClientKeyName: key.Name, AccountID: credential.ID, AccountName: credential.DisplayName(),
			Operation: string(operation), RequestID: requestID, Prompt: prompt,
		})
		attemptStarted = time.Now()
		response, err = execute(requestmeta.WithRequestID(originCtx, requestID), route.Provider, credential, route.UpstreamModel, batchOptions)
		if webImage {
			success := err == nil && response.StatusCode >= 200 && response.StatusCode < 300
			s.selector.webImages.observe(credential.ID, err, success, !streaming && batchOptions.Background == "transparent", time.Now())
		}
		if err == nil && !streaming && response.StatusCode >= 200 && response.StatusCode < 300 {
			var prepared io.ReadCloser
			prepared, imageBody, err = prefetchImageResult(response.Body, response.InlineImage, requestedCount)
			if err == nil {
				response.Body = prepared
			} else {
				_ = response.Body.Close()
				err = invalidImageResult{cause: err}
			}
		}
		// Failed attempts (errors and non-2xx responses) appear in the request diagnostics.
		_ = failureAttempts.captureResponse(credential, attemptStarted, response, err)
		if err != nil {
			var limit interface {
				ExhaustedImageModels() []string
				SafeToResubmit() bool
			}
			if credential.Provider == accountdomain.ProviderMuse && errors.As(err, &limit) && provider.ErrorHTTPStatusOrZero(err) == http.StatusTooManyRequests {
				failureCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizationTimeout)
				s.selector.blockMuseMedia(failureCtx, lease, accountdomain.MuseImageLimit, limit.ExhaustedImageModels())
				cancel()
				failure := ProviderUpstreamFailure(err, credential.ID, credential.DisplayName())
				failure.Code = accountdomain.MuseImageLimit
				failure.PublicMessage = ImageSchedulingMessage(failure.Code)
				lease.completeSelectorObservation(false)
				releaseAttempt()
				if limit.SafeToResubmit() && attemptPolicy.hasNext(attempt) && ctx.Err() == nil {
					lastUpstreamFailure, lastCredentialError = failure, nil
					failed := credential
					lastCredentialFailure = &failed
					continue
				}
				writeFailureAudit(failure.HTTPStatus, failure.Code, &credential)
				return nil, failure
			}
			// Only a typed failure from prepare, before the create marker,
			// permits changing accounts. Never infer this from a 502 string.
			if webImage && errors.Is(err, provider.ErrImagePrepareUnavailable) {
				prepareFailures++
				s.logImagePreparationFailure(ctx, requestID, externalModel, credential.ID, err)
				failed := credential
				lastCredentialFailure, lastCredentialError = &failed, err
				lease.completeSelectorObservation(false)
				releaseAttempt()
				if prepareFailures < maxImagePreparationAttempts && attemptPolicy.hasNext(attempt) && ctx.Err() == nil {
					continue
				}
				writeFailureAudit(http.StatusBadGateway, provider.ImagePrepareUnavailable, &credential)
				return nil, err
			}
			attrs := []any{"event_id", eventID, "request_id", requestID, "model", externalModel, "provider", route.Provider, "account_id", credential.ID, "error", err}
			var stage *provider.ImageStageError
			if errors.As(err, &stage) {
				attrs = append(attrs, "stage", stage.Stage, "duration_ms", stage.DurationMS)
			}
			if errors.Is(err, provider.ErrImageBackgroundMismatch) {
				s.logger.WarnContext(ctx, provider.ImageBackgroundMismatch, attrs...)
				// A rejected output can still spend the upstream allowance.
				s.accounts.QueueQuotaRefresh(credential.ID, lease.QuotaMode)
			} else {
				s.logger.ErrorContext(ctx, "image_upstream_failed", attrs...)
			}
			if isSSOCredentialRejected(err, credential) {
				s.markSSOCredentialRejected(ctx, credential, fmt.Sprintf("%s SSO credential rejected", credential.Provider))
				failedCredential := credential
				lastCredentialFailure = &failedCredential
				lastCredentialError = provider.ErrUnauthorized
				releaseAttempt()
				continue
			}
			failure := ProviderUpstreamFailure(err, credential.ID, credential.DisplayName())
			if !provider.IsMediaPostProcessingError(err) && !provider.IsRequestScopedError(err) && (failure == nil || (!failure.SafetyRejection && !failure.RequestScopedForbidden)) {
				if failure != nil && failure.HTTPStatus == http.StatusTooManyRequests && s.providers.Failure(credential.Provider).SoftRateLimit {
					// A typed error may follow an accepted generation or a result
					// fetch: cool down and refresh quota, but never replay it.
					s.applyRateLimitReconciliation(ctx, credential, failure.HTTPStatus, failure.RetryAfter, accountapp.RateLimitReconcileInconclusive, nil)
					s.accounts.QueueQuotaRefresh(credential.ID, lease.QuotaMode)
				} else {
					s.selector.MarkFailure(ctx, credential, 0, 0)
				}
			}
			releaseAttempt()
			errorCode := "upstream_unavailable"
			if code := provider.ImageFailureCode(err); code != "" {
				errorCode = code
			} else if provider.IsMediaPostProcessingError(err) {
				errorCode = "media_postprocessing_failed"
			}
			status := http.StatusBadGateway
			if failure != nil && !provider.IsMediaPostProcessingError(err) {
				status, errorCode, err = failure.HTTPStatus, failure.Code, failure
			}
			writeFailureAudit(status, errorCode, &credential)
			return nil, err
		}
		if failure := apiKeyRejectedResponse(response, credential); failure != nil {
			lastUpstreamFailure, lastCredentialError = failure, nil
			failedCredential := credential
			lastCredentialFailure = &failedCredential
			s.selector.MarkFailure(ctx, credential, response.StatusCode, 0)
			_ = response.Body.Close()
			response = nil
			releaseAttempt()
			if !attemptPolicy.hasNext(attempt) {
				writeFailureAudit(failure.HTTPStatus, failure.Code, &credential)
				return nil, failure
			}
			continue
		}
		if response.StatusCode == http.StatusUnauthorized && credential.AuthType == accountdomain.AuthTypeSSO {
			_, _ = readRetryableBody(response.Body)
			s.markSSOCredentialRejected(ctx, credential, fmt.Sprintf("%s SSO credential rejected", credential.Provider))
			failedCredential := credential
			lastCredentialFailure = &failedCredential
			lastCredentialError = provider.ErrUnauthorized
			response = nil
			releaseAttempt()
			continue
		}
		if response.StatusCode == http.StatusUnauthorized && s.providers.SupportsCredentialRefresh(credential.Provider) {
			_, _ = readRetryableBody(response.Body)
			response = nil
			failedCredential := credential
			lastCredentialFailure = &failedCredential
			lastCredentialError = provider.ErrUnauthorized
			releaseAttempt()
			// Image 401s arrive before submission, so one retry on the same account after a forced refresh is safe.
			if s.markPermanentlyUnrefreshableCredentialRejected(ctx, credential) || authRetried[credential.ID] {
				continue
			}
			authRetried[credential.ID] = true
			if _, refreshErr := s.accounts.RenewRejectedCredential(ctx, credential); refreshErr != nil {
				if errors.Is(refreshErr, accountapp.ErrCredentialRefreshPermanent) {
					s.markCredentialRejectedAfterPermanentRefresh(ctx, credential)
				}
				s.selector.MarkRefreshDeferred(ctx, credential, refreshErr)
				continue
			}
			delete(excluded, credential.ID)
			if selection != nil {
				selection.RetryAccount(credential.ID)
			}
			continue
		}
		if s.retireConsoleNoCreditsAccount(ctx, requestID, credential, response) {
			_, _ = readRetryableBody(response.Body)
			failedCredential := credential
			lastCredentialFailure = &failedCredential
			lastCredentialError = fmt.Errorf("%s", consoleNoCreditsReason)
			response = nil
			releaseAttempt()
			continue
		}
		if s.providers.RetryForbiddenAsEgress(credential.Provider) && response.StatusCode == http.StatusForbidden && attempt == 0 && attemptPolicy.hasNext(attempt) {
			_, _ = readRetryableBody(response.Body)
			delete(excluded, credential.ID)
			if selection != nil {
				selection.RetryAccount(credential.ID)
			}
			releaseAttempt()
			continue
		}
		if quotaKind, _ := s.providers.QuotaKind(credential.Provider); quotaKind == provider.QuotaRemoteWindow && response.StatusCode == http.StatusTooManyRequests && lease.QuotaMode != "" {
			retryAfter := parseRetryAfter(response.Header.Get("Retry-After"), time.Now().UTC())
			reconcile := s.accounts.ReconcileRateLimit
			if response.RateLimit != nil && response.RateLimit.Scope == provider.RateLimitScopeQuota {
				reconcile = s.accounts.RecordQuotaExhaustion
				s.logger.WarnContext(ctx, "image_quota_exhausted", "request_id", requestID, "provider", credential.Provider, "account_id", credential.ID, "model", externalModel, "mode", lease.QuotaMode, "upstream_status", response.StatusCode, "retry_after_seconds", int64(retryAfter/time.Second))
			}
			state, reconcileErr := reconcile(ctx, credential.ID, lease.QuotaMode, retryAfter)
			s.applyRateLimitReconciliation(ctx, credential, response.StatusCode, retryAfter, state, reconcileErr)
			if attemptPolicy.hasNext(attempt) && !strings.EqualFold(response.Header.Get("X-Should-Retry"), "false") {
				body, _ := readRetryableBody(response.Body)
				lastUpstreamFailure = newHTTPUpstreamFailure(response.StatusCode, body, credential.ID, credential.DisplayName())
				lastUpstreamFailure.RetryAfter = retryAfter
				failedCredential := credential
				lastCredentialFailure, lastCredentialError = &failedCredential, nil
				response = nil
				releaseAttempt()
				continue
			}
		}
		break
	}
	if response == nil {
		writeFailureAudit(http.StatusServiceUnavailable, "upstream_unavailable", lastCredentialFailure)
		if lastCredentialError == nil {
			lastCredentialError = ErrNoAvailableAccount
		}
		return nil, fmt.Errorf("%w: %w", ErrNoAvailableAccount, lastCredentialError)
	}
	effectiveQuotaMode := lease.QuotaMode
	accountID := credential.ID
	deliveredImages := func(usage Usage) int {
		if streaming {
			return min(requestedCount, max(0, int(usage.OutputImages)))
		}
		if imageBody != nil {
			return min(requestedCount, imageBody.outputCount())
		}
		return 0
	}
	var upstreamOnce sync.Once
	finishUpstream := func(usage Usage, errorCode string) {
		upstreamOnce.Do(func() {
			defer releaseQuota()
			deliveredCount := deliveredImages(usage)
			if !streaming {
				// Reading EOF does not release every adapter's egress lease.
				// Close it before the next batch needs that same exit/account.
				_ = response.Body.Close()
			}
			successful := auditRequestSucceeded(response.StatusCode, errorCode)
			// A fully read JSON batch completed upstream even if its later
			// transfer to the client fails. It still spent the native allowance.
			if !streaming && deliveredCount > 0 {
				successful = auditRequestSucceeded(response.StatusCode, "")
			}
			lease.completeSelectorObservation(successful)
			lease.Release()
			quotaKind, _ := s.providers.QuotaKind(route.Provider)
			refreshMode, decrementMode, availabilityMode := quotaFinalizationModes(effectiveQuotaMode, quotaRefreshGroup)
			if !auditRequestSucceeded(response.StatusCode, "") || quotaKind != provider.QuotaRemoteWindow || refreshMode == "" {
				return
			}
			quotaUnits := response.QuotaUnits
			if streaming {
				quotaUnits = deliveredCount
			}
			quotaOptions := batchOptions
			quotaOptions.Count = deliveredCount
			quotaUnits = s.providers.ImageQuotaDebit(route.Provider, effectiveQuotaMode, quotaOptions, quotaUnits)
			if accountdomain.DebitsRequestUnits(decrementMode) && quotaUnits > 0 {
				budget := newFinalizationBudget(string(operation), string(route.Provider))
				var updated bool
				err := budget.run("quota_decrement", finalizationQuotaBudget, func(stageCtx context.Context) error {
					var decrementErr error
					updated, decrementErr = s.decrementMediaQuota(stageCtx, route.Provider, accountID, decrementMode, quotaUnits)
					return decrementErr
				})
				if err != nil {
					s.logger.Warn("image_quota_decrement_failed", "account_id", accountID, "mode", decrementMode, "units", quotaUnits, "error", err)
				}
				if updated || err != nil {
					s.selector.ConsumeQuota(route.Provider, accountID, decrementMode, quotaUnits)
				}
			}
			s.accounts.QueueQuotaRefresh(accountID, refreshMode)
			if availabilityMode != "" && availabilityMode != refreshMode {
				s.accounts.QueueQuotaRefresh(accountID, availabilityMode)
			}
		})
	}
	var once sync.Once
	finalize := func(usage Usage, _ string, errorCode string) {
		once.Do(func() {
			if webImage && streaming && batchOptions.Background == "transparent" {
				if errorCode == provider.ImageBackgroundMismatch {
					s.selector.webImages.observe(accountID, provider.ErrImageBackgroundMismatch, true, true, time.Now())
				} else if errorCode == "" && usage.OutputImages > 0 {
					s.selector.webImages.observe(accountID, nil, true, true, time.Now())
				}
			}
			finishUpstream(usage, errorCode)
			successful := auditRequestSucceeded(response.StatusCode, errorCode)
			budget := newFinalizationBudget(string(operation), string(route.Provider))
			record := auditBase
			record.AccountID, record.AccountName, record.StatusCode = &accountID, credential.DisplayName(), response.StatusCode
			record.ErrorCode = errorCode
			// Earlier failed attempts (other accounts, rejected responses) stay visible on the final record.
			record.Attempts = failureAttempts.snapshot()
			record.DurationMS, record.CreatedAt = time.Since(startedAt).Milliseconds(), time.Now().UTC()
			applyAuditEgress(&record, egressTrace, route.Provider)
			deliveredCount := deliveredImages(usage)
			billed := successful && deliveredCount > 0
			if streaming {
				// A stream bills the images it forwarded, also when it failed
				// after them: the client and the gallery already have them.
				billed = deliveredCount > 0
			}
			if billed {
				record.MediaOutputImages = int64(max(0, deliveredCount))
				pricing, priced := quote(deliveredCount)
				if priced {
					pricing.Apply(&record)
				}
			}
			history.observe(record, batchOptions, &credential, "")
			if err := budget.run("audit", finalizationAuditBudget, func(stageCtx context.Context) error {
				return s.audits.Create(stageCtx, record)
			}); err != nil {
				s.logger.Error("request_usage_write_failed", "event_id", record.EventID, "request_id", requestID, "error", err)
			}
		})
	}
	finalizationOwnsReservation = true
	return &Result{
		StatusCode: response.StatusCode, Status: response.Status, Header: response.Header,
		Body: &finalizingBody{ReadCloser: response.Body, finalize: func() { finalize(Usage{}, "", "stream_closed") }},
		RecordStreamFailure: func(diagnostic StreamFailureDiagnostic) {
			failureAttempts.captureStreamFailure(credential, startedAt, response, diagnostic)
		},
		Finalize:       finalize,
		imageBatchSize: requestedCount,
		completeImage:  func() { finishUpstream(Usage{}, "") },
		imageOutputCount: func() int {
			if imageBody != nil {
				return imageBody.outputCount()
			}
			return 0
		},
	}, nil
}

// quotaFinalizationModes separates the immediate local consumption fence from
// the authoritative provider refresh. A refresh group may update several
// upstream windows atomically, while the local fence must charge the exact
// window selected for this account so concurrent media requests cannot
// over-allocate during the short refresh delay.
func quotaFinalizationModes(effectiveMode, refreshGroup string) (refreshMode, decrementMode, availabilityMode string) {
	// Availability-only Imagine products on paid Web tiers are governed by the
	// shared weekly pool. Refresh its numeric counter and also re-read the
	// product group so available=false/nextAvailableAt can install an exact
	// product fence that overrides weekly routing.
	if effectiveMode == "weekly" {
		return effectiveMode, effectiveMode, refreshGroup
	}
	refreshMode = effectiveMode
	if refreshGroup != "" {
		refreshMode = refreshGroup
	}
	return refreshMode, effectiveMode, ""
}
