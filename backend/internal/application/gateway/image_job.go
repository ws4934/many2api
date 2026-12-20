package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
	mediaapp "github.com/chenyme/grok2api/backend/internal/application/media"
	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/audit"
	"github.com/chenyme/grok2api/backend/internal/domain/clientkey"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	modeldomain "github.com/chenyme/grok2api/backend/internal/domain/model"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
	diagnosticpkg "github.com/chenyme/grok2api/backend/internal/pkg/diagnostic"
	"github.com/chenyme/grok2api/backend/internal/pkg/requestmeta"
	"github.com/chenyme/grok2api/backend/internal/pkg/requestparams"
	"github.com/chenyme/grok2api/backend/internal/repository"
	_ "golang.org/x/image/webp"
)

const (
	// ImageJobIDPrefix marks image jobs among Responses IDs.
	ImageJobIDPrefix = "resp_img_"
	mediaJobLease    = 2 * time.Minute
	mediaJobRenewal  = 30 * time.Second
	imageJobTimeout  = time.Hour
	// mediaJobMaxClaims stops a job whose workers keep dying mid-run.
	mediaJobMaxClaims    = 5
	imageJobPollInterval = time.Second
	imageResultMaxBytes  = 64 << 20
)

var (
	ErrIdempotencyConflict    = errors.New("Idempotency-Key 已用于不同的请求")
	ErrMediaJobNotCancellable = errors.New("任务已提交上游，无法取消")
	ErrMediaJobNotRetryable   = errors.New("只有结果不确定的任务或上游已生成结果的失败图片任务可以重试")
	ErrImageInputTooLarge     = errors.New("图片输入编码后超过 32 MiB")
	// errJobLost means the claim was canceled or recovered elsewhere.
	errJobLost = errors.New("media job claim lost")
)

// ImageJobInput is a validated asynchronous image request.
type ImageJobInput struct {
	Count           int
	Complexity      string
	FrameCount      *int
	FrameDurationMS *int

	RequestID   string
	ClientKey   clientkey.Key
	PublicModel string
	Prompt      string
	// ImageURLs and MaskURL are data URIs or https URLs; images make it an edit.
	ImageURLs    []string
	MaskURL      string
	Size         string
	Quality      string
	OutputFormat string
	Background   string
	// ResponseModel and ResponseBackground echo the Responses request.
	ResponseModel      string
	ResponseBackground bool
	IdempotencyKey     string
}

// imageJobInputs is the input_json of an image job.
type imageJobInputs struct {
	ImageURLs []string `json:"image_urls,omitempty"`
	MaskURL   string   `json:"mask_url,omitempty"`
}

// ImageJobImage is the delivered image of an image job. Missing marks an image
// whose stored result was removed (capacity cleanup, gallery deletion).
type ImageJobImage struct {
	Data          []byte
	MIMEType      string
	Width, Height int
	Missing       bool
}

type imageOutcome struct {
	status         media.Status
	code           string
	err            error
	upstreamStatus int
	// attempts are the failed upstream calls shown in the request diagnostics.
	attempts []audit.Attempt
}

// imageEventID is the usage event (audit and billing reservation) of an image
// job. A resume re-fetches the image under a fresh event, since the attempt
// that failed it already wrote the first one.
func imageEventID(job media.Job) string {
	if job.ResumeGeneration > 0 {
		return fmt.Sprintf("image_usage_%s_r%d", job.ID, job.ResumeGeneration)
	}
	return "image_usage_" + job.ID
}

// ImageJobResumable reports whether a failed image job can re-fetch, on its
// account, the image the upstream already accepted instead of drawing it again.
func ImageJobResumable(job media.Job) bool {
	if job.Kind != media.KindImage || job.Status != media.StatusFailed || job.ErrorCode == provider.ImageBackgroundMismatch || !job.Submitted || job.AccountID == 0 {
		return false
	}
	var cp provider.ImageCheckpoint
	return json.Unmarshal([]byte(job.Checkpoint), &cp) == nil && cp.Submitted && strings.TrimSpace(cp.UpstreamID) != ""
}

func payloadHash(value any) string {
	data, _ := json.Marshal(value)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func imageJobOperation(job media.Job) audit.Operation {
	if job.Operation == media.VideoOperationEdit {
		return audit.OperationImageEdit
	}
	return audit.OperationImage
}

func imageJobRoute(job media.Job, upstream string) modeldomain.Route {
	capability := modeldomain.CapabilityImage
	if job.Operation == media.VideoOperationEdit {
		capability = modeldomain.CapabilityImageEdit
	}
	return modeldomain.Route{ID: job.ModelRouteID, Provider: accountdomain.Provider(job.Provider), UpstreamModel: upstream, PublicID: job.Model, Capability: capability}
}

// UpdateDefaultImageModel sets the image route of a Responses image_generation
// tool that names no model.
func (s *Service) UpdateDefaultImageModel(model string) {
	model = strings.TrimSpace(model)
	s.defaultImageModel.Store(&model)
}

// ImageToolModel returns the public image model that serves a Responses
// image_generation tool through image jobs, or "" when the request stays on
// the conversation path. A tool without a model uses the top-level model, else
// the configured default when the top-level model belongs to a provider with
// resumable images.
func (s *Service) ImageToolModel(ctx context.Context, toolModel, topModel string) string {
	if toolModel != "" {
		if s.hasAsyncImageRoute(ctx, toolModel, true) {
			return toolModel
		}
		return ""
	}
	if s.hasAsyncImageRoute(ctx, topModel, true) {
		return topModel
	}
	fallback := ""
	if value := s.defaultImageModel.Load(); value != nil {
		fallback = *value
	}
	if fallback == "" || !s.hasAsyncImageRoute(ctx, topModel, false) || !s.hasAsyncImageRoute(ctx, fallback, true) {
		return ""
	}
	return fallback
}

// IsImageJobModel reports whether name is an image route of a provider that
// draws images as jobs.
func (s *Service) IsImageJobModel(ctx context.Context, name string) bool {
	return s.hasAsyncImageRoute(ctx, name, true)
}

// hasAsyncImageRoute reports whether name has a route of a provider with
// resumable images, limited to image routes when imageOnly is set.
func (s *Service) hasAsyncImageRoute(ctx context.Context, name string, imageOnly bool) bool {
	if strings.TrimSpace(name) == "" {
		return false
	}
	routes, err := s.models.GetByPublicIDCandidates(ctx, name)
	if err != nil {
		return false
	}
	for _, route := range routes {
		if imageOnly && route.Capability != modeldomain.CapabilityImage && route.Capability != modeldomain.CapabilityImageEdit {
			continue
		}
		if s.providers.AsyncImageModel(route.Provider, route.UpstreamModel) {
			return true
		}
	}
	return false
}

// idempotentJob returns the job a client key already created under key.
func (s *Service) idempotentJob(ctx context.Context, clientKeyID uint64, key, hash string) (media.Job, bool, error) {
	if key == "" {
		return media.Job{}, false, nil
	}
	job, err := s.mediaJobs.GetMediaJobByIdempotencyKey(ctx, clientKeyID, key)
	if errors.Is(err, repository.ErrNotFound) {
		return media.Job{}, false, nil
	}
	if err != nil {
		return media.Job{}, false, err
	}
	if job.PayloadHash != hash {
		return media.Job{}, false, ErrIdempotencyConflict
	}
	return job, true, nil
}

// CreateImageJob admits a durable request, reserves its full quote and queues it.
func (s *Service) CreateImageJob(ctx context.Context, input ImageJobInput) (media.Job, error) {
	ctx = withImageBackground(ctx, input.Background)
	if s.mediaJobs == nil || s.mediaQueue == nil {
		return media.Job{}, errors.New("图片任务服务未配置")
	}
	if strings.EqualFold(input.OutputFormat, "svg") {
		return media.Job{}, &ImageRequestRejectedError{Err: errors.New("静态 SVG 请使用 /v1/images/generations 同步生成")}
	}
	edit := len(input.ImageURLs) > 0
	operation, capability := media.VideoOperationGenerate, modeldomain.CapabilityImage
	if edit {
		operation, capability = media.VideoOperationEdit, modeldomain.CapabilityImageEdit
	}
	switch {
	case strings.TrimSpace(input.Prompt) == "":
		return media.Job{}, &ImageRequestRejectedError{Err: errors.New("prompt 不能为空")}
	case len(input.Prompt) > 100000:
		return media.Job{}, &ImageRequestRejectedError{Err: errors.New("prompt 过长")}
	}
	inputJSON, err := json.Marshal(imageJobInputs{ImageURLs: input.ImageURLs, MaskURL: input.MaskURL})
	if err != nil {
		return media.Job{}, err
	}
	if len(inputJSON) > media.MaxInputJSONBytes {
		return media.Job{}, ErrImageInputTooLarge
	}
	params := media.JobParams{Complexity: input.Complexity, FrameCount: input.FrameCount, FrameDurationMS: input.FrameDurationMS, OutputFormat: input.OutputFormat, Background: input.Background, ResponseModel: input.ResponseModel, ResponseBackground: input.ResponseBackground, PinnedAccountID: creativeAccountID(ctx)}
	if input.Count < 0 || input.Count > 10 {
		return media.Job{}, &ImageRequestRejectedError{Err: errors.New("n 必须在 1–10 之间")}
	}
	input.Count = max(1, input.Count)
	if input.Count > 1 {
		params.ImageBatch = &media.ImageBatch{ImageResults: media.ImageResults{Requested: input.Count}}
	}
	// The inputs enter as a digest: they can be 32 MiB of data URIs.
	hash := payloadHash(struct {
		Model, Prompt, Size, Quality string
		Input                        [sha256.Size]byte
		Params                       media.JobParams
	}{input.PublicModel, input.Prompt, input.Size, input.Quality, sha256.Sum256(inputJSON), params})
	if existing, found, err := s.idempotentJob(ctx, input.ClientKey.ID, input.IdempotencyKey, hash); err != nil || found {
		return existing, err
	}
	if limit := int(s.maxImageCount.Load()); limit > 0 && input.Count > limit {
		return media.Job{}, &ImageRequestRejectedError{Err: fmt.Errorf("单次最多生成 %d 张图片", limit)}
	}
	routes, err := s.models.GetByPublicIDCandidates(ctx, input.PublicModel)
	if err != nil {
		return media.Job{}, ErrModelNotFound
	}
	// Drop routes whose provider draws jobs but answers this model only
	// synchronously (ChatGPT Codex images).
	routes = slices.DeleteFunc(routes, func(route modeldomain.Route) bool {
		_, async := s.providers.AsyncImages(route.Provider)
		return async && !s.providers.AsyncImageModel(route.Provider, route.UpstreamModel)
	})
	if len(routes) == 0 {
		return media.Job{}, &ImageRequestRejectedError{Err: errors.New("该模型不支持异步生图任务，请使用 Images API")}
	}
	options := provider.ImageRequestOptions{
		Edit: edit, Count: input.Count, InputImages: len(input.ImageURLs), HasMask: input.MaskURL != "",
		Size: input.Size, Quality: input.Quality, Complexity: input.Complexity, FrameCount: input.FrameCount, FrameDurationMS: input.FrameDurationMS, OutputFormat: input.OutputFormat, Background: input.Background,
	}
	clientParameters := imageJobParameters(input)
	var rejection error
	effectiveOptions := make(map[uint64]provider.ImageRequestOptions, len(routes))
	eligible := make([]modeldomain.Route, 0, len(routes))
	supports := func(providerValue accountdomain.Provider) bool {
		_, ok := s.providers.AsyncImages(providerValue)
		return ok
	}
	for _, candidate := range routes {
		if candidate.Capability != capability || !supports(candidate.Provider) {
			continue
		}
		if input.Count > 1 && candidate.Provider != accountdomain.ProviderChatGPT {
			rejection = &ImageRequestRejectedError{Err: errors.New("该模型仅支持单张异步图片任务")}
			continue
		}
		candidateOptions := options
		candidateOptions.UpstreamModel = candidate.UpstreamModel
		normalized, err := s.providers.NormalizeImageRequest(candidate.Provider, candidateOptions)
		if err != nil {
			if rejection == nil {
				rejection = &ImageRequestRejectedError{Err: err}
			}
			continue
		}
		eligible = append(eligible, candidate)
		effectiveOptions[candidate.ID] = normalized
	}
	if len(eligible) == 0 && rejection != nil {
		return media.Job{}, rejection
	}
	routes = eligible
	route, selection, err := s.selectSchedulableMediaRouteWithQuotaMode(ctx, routes, input.ClientKey, capability, true, supports, func(route modeldomain.Route) string {
		return s.providers.ImageQuotaMode(route.Provider, route.UpstreamModel, edit)
	})
	if err != nil {
		if rejection != nil && errors.Is(err, ErrNoAvailableAccount) {
			return media.Job{}, rejection
		}
		return media.Job{}, err
	}
	options = effectiveOptions[route.ID]
	if options.InputImages > media.MaxImageJobInputs {
		return media.Job{}, &ImageRequestRejectedError{Err: fmt.Errorf("图片任务最多存储 %d 张输入图片", media.MaxImageJobInputs)}
	}
	input.ImageURLs = input.ImageURLs[:options.InputImages]
	input.Size, input.Quality = options.Size, options.Quality
	input.OutputFormat, input.Background = options.OutputFormat, options.Background
	params.OutputFormat, params.Background = options.OutputFormat, options.Background
	if err := s.checkLedgerReady(); err != nil {
		return media.Job{}, err
	}
	pricingModel := s.providers.PricingModel(route.Provider, route.UpstreamModel)
	quote := s.pricing.ImageQuote(route.Provider, pricingModel, "", input.Quality, edit, len(input.ImageURLs))
	price, _ := quote(input.Count)
	if batch := params.ImageBatch; batch != nil {
		batch.QuoteTicks = make([]int64, input.Count)
		for i := range batch.QuoteTicks {
			part, _ := quote(i + 1)
			batch.QuoteTicks[i] = part.CostInUSDTicks
		}
	}
	// An available account is only a hint for the worker. A busy pool
	// must not reject a durable request before it can enter the queue.
	var accountID uint64
	var accountName string
	lease, err := selection.Acquire(mediaTry(ctx), nil, false)
	if err == nil {
		accountID, accountName = lease.Credential.ID, lease.Credential.DisplayName()
		lease.Release()
	} else if !isSelectionUnavailable(err, SelectionSaturated) {
		return media.Job{}, fmt.Errorf("%w: %w", ErrNoAvailableAccount, err)
	}
	token, err := security.NewHexToken(16)
	if err != nil {
		return media.Job{}, err
	}
	// Inline data URIs become staged files: the job holds references, not bytes.
	stager := inputStager{service: s}
	created := false
	defer func() {
		if !created {
			stager.abort()
		}
	}()
	stagedImages, err := stager.stageAll(ctx, input.ImageURLs, "image")
	if err != nil {
		return media.Job{}, err
	}
	stagedMask, err := stager.stage(ctx, input.MaskURL, "image")
	if err != nil {
		return media.Job{}, err
	}
	if inputJSON, err = json.Marshal(imageJobInputs{ImageURLs: stagedImages, MaskURL: stagedMask}); err != nil {
		return media.Job{}, err
	}
	now := time.Now().UTC()
	_, parameters := requestparams.Start(ctx, clientParameters)
	parameters.SetEffectiveModel(imageJobParameters(input), route.UpstreamModel)
	job := media.Job{
		ID: ImageJobIDPrefix + token, Kind: media.KindImage, RequestID: input.RequestID,
		ClientKeyID: input.ClientKey.ID, ClientKeyName: input.ClientKey.Name, ClientIP: requestmeta.ClientIP(ctx),
		AccountID: accountID, AccountName: accountName,
		Provider: string(route.Provider), Model: modeldomain.ExternalPublicID(route.Provider, route.PublicID), ModelRouteID: route.ID,
		UpstreamModel: modeldomain.DisplayUpstreamModel(route.Provider, route.UpstreamModel), Operation: operation, Prompt: input.Prompt,
		Size: input.Size, Quality: input.Quality, Status: media.StatusQueued, InputJSON: string(inputJSON), InputImageCount: len(input.ImageURLs),
		RequestParameters: parameters.Freeze(),
		Params:            params, IdempotencyKey: input.IdempotencyKey, PayloadHash: hash, Price: &price, CreatedAt: now, UpdatedAt: now,
	}
	if job.RequestID == "" {
		job.RequestID = job.ID
	}
	eventID := imageEventID(job)
	reserved, err := s.clientKeys.ReserveBilling(ctx, input.ClientKey, eventID, price.CostInUSDTicks, mediaBillingReservationTTL)
	if err != nil {
		return media.Job{}, err
	}
	if err := s.mediaJobs.CreateMediaJob(ctx, job); err != nil {
		if reserved {
			s.cancelBillingReservation(eventID)
		}
		if errors.Is(err, repository.ErrConflict) {
			if existing, found, findErr := s.idempotentJob(ctx, input.ClientKey.ID, input.IdempotencyKey, hash); findErr != nil || found {
				return existing, findErr
			}
		}
		return media.Job{}, err
	}
	created = true
	if !s.enqueueMediaJob(job.ID) {
		s.logger.Warn("image_job_queue_full", "job_id", job.ID)
	}
	return job, nil
}

// runImageJob draws the job's image, resuming it from its checkpoint after a
// crash.
func (s *Service) runImageJob(parent context.Context, job media.Job, route modeldomain.Route) {
	parent = WithCreativeAccount(parent, job.Params.PinnedAccountID)
	adapter, ok := s.providers.AsyncImages(route.Provider)
	if !ok {
		s.endImageJob(parent, &job, media.StatusFailed, "provider_unavailable", ErrNoAvailableAccount, 0)
		return
	}
	ctx, lose := context.WithCancelCause(parent)
	defer lose(nil)
	ctx, cancel := context.WithTimeout(ctx, imageJobTimeout)
	defer cancel()
	ctx, egressTrace := infraegress.WithTrace(ctx)
	// The job's attempts share inputs loaded and checked once.
	if scoped, ok := adapter.(interface {
		WithImageJobScope(context.Context) context.Context
	}); ok {
		ctx = scoped.WithImageJobScope(ctx)
	}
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
	var inputs imageJobInputs
	_ = json.Unmarshal([]byte(job.InputJSON), &inputs)
	if !job.Submitted {
		// A submitted job only polls; ended ones already released their inputs.
		budget := videoInputJSONBaseBytes
		if err := s.validateInputBudget(ctx, append(slices.Clone(inputs.ImageURLs), inputs.MaskURL), "image", &budget); err != nil {
			s.endImageJob(parent, &job, media.StatusFailed, "input_unavailable", err, 0)
			return
		}
	}
	request := provider.ImageJobRequest{
		Count: job.Params.ImageCount(),
		Model: route.UpstreamModel, Prompt: job.Prompt, ImageURLs: inputs.ImageURLs, MaskURL: inputs.MaskURL,
		Size: job.Size, Quality: job.Quality, Complexity: job.Params.Complexity, FrameCount: job.Params.FrameCount, FrameDurationMS: job.Params.FrameDurationMS, OutputFormat: job.Params.OutputFormat, Background: job.Params.Background,
	}
	// A worker that died after delivering the image left only the terminal write.
	if job.ResultAssetID == "" {
		outcome := s.drawImage(ctx, &job, route, adapter, request, egressTrace)
		if errors.Is(outcome.err, errJobLost) || errors.Is(context.Cause(ctx), errJobLost) {
			return
		}
		if parent.Err() != nil {
			// Shutdown: the lease expires and recovery resumes from the checkpoint.
			return
		}
		if outcome.status == "" && outcome.err != nil {
			// The job deadline or a job write interrupted the image.
			outcome.status, outcome.code = media.StatusFailed, "interrupted"
			if job.Submitted {
				outcome.status = media.StatusUncertain
			}
		}
		if outcome.status != "" {
			s.endImageJob(parent, &job, outcome.status, outcome.code, outcome.err, outcome.upstreamStatus, outcome.attempts...)
			return
		}
	}
	s.endImageJob(parent, &job, media.StatusCompleted, "", nil, 0)
}

func (s *Service) renewMediaJobLease(ctx context.Context, job media.Job) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	return s.mediaJobs.RenewMediaJobLease(writeCtx, job, time.Now().UTC().Add(mediaJobLease))
}

// keepMediaJobLease renews the claim until ctx ends; a lost claim stops the
// worker through lose.
func (s *Service) keepMediaJobLease(ctx context.Context, lose context.CancelCauseFunc, job media.Job) {
	ticker := time.NewTicker(mediaJobRenewal)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.renewMediaJobLease(ctx, job); errors.Is(err, repository.ErrNotFound) {
				lose(errJobLost)
				return
			}
		}
	}
}

// saveMediaJob writes job under its claim fence and extends its lease.
func (s *Service) saveMediaJob(ctx context.Context, job *media.Job) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	now := time.Now().UTC()
	leaseUntil := now.Add(mediaJobLease)
	job.UpdatedAt, job.LeaseUntil = now, &leaseUntil
	err := s.mediaJobs.UpdateMediaJob(writeCtx, *job)
	if errors.Is(err, repository.ErrNotFound) {
		return errJobLost
	}
	return err
}

// drawImage draws the job's image. A zero outcome means it was delivered.
func (s *Service) drawImage(ctx context.Context, job *media.Job, route modeldomain.Route, adapter provider.AsyncImageAdapter, request provider.ImageJobRequest, egressTrace *infraegress.Trace) imageOutcome {
	startedAt := time.Now()
	attempts := newFailureAttemptRecorder(http.MethodPost, "/v1/responses")
	var cp provider.ImageCheckpoint
	if (job.Checkpoint != "" && json.Unmarshal([]byte(job.Checkpoint), &cp) != nil) ||
		cp.Submitted != job.Submitted || (!cp.Submitted && (cp.UpstreamID != "" || len(cp.Outputs) > 0)) {
		return imageOutcome{status: media.StatusUncertain, code: "submission_uncertain", err: errors.New("图片任务提交记录不一致，已停止自动重发")}
	}
	save := func(next provider.ImageCheckpoint) error {
		data, err := json.Marshal(next)
		if err != nil {
			return err
		}
		updated := *job
		updated.Checkpoint, updated.Submitted = string(data), next.Submitted
		if err := s.saveMediaJob(ctx, &updated); err != nil {
			return err
		}
		*job = updated
		return nil
	}
	quotaMode := s.providers.ImageQuotaMode(route.Provider, route.UpstreamModel, len(request.ImageURLs) > 0)
	var lease *accountLease
	switch {
	case cp.Submitted && strings.TrimSpace(cp.UpstreamID) == "":
		return imageOutcome{status: media.StatusUncertain, code: "submission_uncertain", err: errors.New("上游可能已接收请求，但未记录上游 ID")}
	case cp.Submitted:
		// Resume on the account that submitted the image.
		credential, err := s.jobCredential(ctx, *job)
		if err != nil {
			return imageOutcome{status: media.StatusUncertain, code: "account_unavailable", err: errors.New("提交任务的账号已不可用，无法恢复上游任务")}
		}
		request.Credential = credential
	default:
		var outcome *imageOutcome
		lease, cp, outcome = s.submitImage(ctx, job, route, adapter, request, save, quotaMode, attempts)
		if outcome != nil {
			return *outcome
		}
		request.Credential = lease.Credential
		quotaMode = lease.QuotaMode
	}
	succeeded := false
	defer func() {
		lease.completeSelectorObservation(succeeded)
		lease.Release()
	}()
	stageStarted := time.Now()
	fail := func(code string, err error) imageOutcome {
		if ctx.Err() != nil {
			return imageOutcome{err: context.Cause(ctx)}
		}
		_ = attempts.captureResponse(request.Credential, stageStarted, nil, err)
		return imageOutcome{status: media.StatusFailed, code: code, err: err, upstreamStatus: provider.ErrorHTTPStatusOrZero(err), attempts: attempts.snapshot()}
	}
	batch := job.Params.ImageBatch
	if batch != nil && batch.Limit > 0 {
		request.Count = batch.Limit
	}
	// Once archiving starts, use the persisted order even if the remote
	// conversation changes while the service restarts.
	var err error
	if batch == nil || batch.Next == 0 {
		cp, err = adapter.PollImage(ctx, request, cp)
	}
	if err != nil {
		return fail("generation_failed", err)
	}
	if err := save(cp); err != nil {
		return imageOutcome{err: err}
	}
	var failure imageOutcome
	operation := imageJobOperation(*job)
	ctx = media.WithImageOutputs(ctx, media.ImageOutputs{Rejected: func(ctx context.Context, data []byte) {
		if job.Params.RejectedImageID == "" {
			job.Params.RejectedImageID = s.saveRejectedImage(ctx, media.JobOrigin(*job, string(operation)), data)
		}
	}})
	first, limit := 0, 1
	if batch != nil {
		first, limit = batch.Next, min(request.Count, len(cp.Outputs))
	}
	for index := first; index < limit; index++ {
		item := cp
		if batch != nil {
			item.Outputs = cp.Outputs[index : index+1]
		}
		stageStarted = time.Now()
		assetID, stage, err := s.archiveJobImage(ctx, job, adapter, request, item, operation)
		if route.Provider == accountdomain.ProviderChatGPT && quotaMode == provider.ChatGPTWebImageMode && request.Background == "transparent" {
			s.selector.webImages.observe(job.AccountID, err, true, true, time.Now())
		}
		if errors.Is(err, provider.ErrImageBackgroundMismatch) {
			stage = provider.ImageBackgroundMismatch
			s.accounts.QueueQuotaRefresh(job.AccountID, quotaMode)
			job.Phase = "validation"
			s.logger.WarnContext(ctx, stage, "provider", job.Provider, "request_id", job.RequestID, "account_id", job.AccountID, "stage", "validation", "model", job.Model, "error", err)
		}
		if err != nil {
			if stage == "" || ctx.Err() != nil {
				return imageOutcome{err: err}
			}
			failure = fail(stage, err)
			continue
		}
		if batch == nil {
			job.ResultAssetID = assetID
		} else {
			batch.AssetIDs = append(batch.AssetIDs, assetID)
			batch.Delivered, batch.Next = len(batch.AssetIDs), index+1
			if err := s.saveMediaJob(ctx, job); err != nil {
				return imageOutcome{err: err}
			}
		}
	}
	ready := *job
	delivered := finalizeImageBatch(&ready)
	if ready.ResultAssetID == "" {
		if failure.err != nil {
			return failure
		}
		return fail("media_download_failed", errors.New("图片任务未返回可用的图片"))
	}
	applyMediaJobEgress(&ready, egressTrace, route.Provider)
	ready.Checkpoint, ready.Submitted = "", false
	ready.Progress = 99
	if err := s.saveMediaJob(ctx, &ready); err != nil {
		return imageOutcome{err: err}
	}
	*job = ready
	succeeded = true
	s.consumeMediaQuota(route, job.AccountID, quotaMode, max(1, delivered))
	if err := s.recordImageAudit(context.WithoutCancel(ctx), *job, http.StatusOK, "", time.Since(startedAt).Milliseconds()); err != nil {
		s.logger.Error("image_usage_record_failed", "job_id", job.ID, "event_id", imageEventID(*job), "error", err)
	}
	return imageOutcome{}
}

// Only publish the first asset as the result once the batch stops collecting
// outputs. Until then recovery must continue at the saved cursor.
func finalizeImageBatch(job *media.Job) int {
	batch := job.Params.ImageBatch
	if batch == nil || len(batch.AssetIDs) == 0 {
		return 0
	}
	batch.Delivered = len(batch.AssetIDs)
	job.ResultAssetID = batch.AssetIDs[0]
	if job.Price != nil && len(batch.QuoteTicks) >= batch.Delivered {
		job.Price.CostInUSDTicks = batch.QuoteTicks[batch.Delivered-1]
	}
	return batch.Delivered
}

func (s *Service) archiveJobImage(ctx context.Context, job *media.Job, adapter provider.AsyncImageAdapter, request provider.ImageJobRequest, cp provider.ImageCheckpoint, operation audit.Operation) (string, string, error) {
	var data []byte
	var err error
	for attempt := 0; attempt < videoOutputAttempts; attempt++ {
		job.Phase = "downloading"
		if attempt > 0 || job.DownloadAttempt == 0 {
			job.DownloadAttempt++
		}
		if err := s.saveMediaJob(ctx, job); err != nil {
			return "", "", err
		}
		if data, err = adapter.FetchImage(ctx, request, cp); err == nil || ctx.Err() != nil || attempt+1 == videoOutputAttempts || isImageOutputFailure(err) || !retryDownload(err) {
			break
		}
		job.Phase = "retrying"
		if e := s.reportTransfer(ctx, job); e != nil {
			return "", "", e
		}
		if waitErr := waitVideoOutputRetry(ctx, attempt); waitErr != nil {
			break
		}
	}
	if err != nil {
		return "", "media_download_failed", err
	}
	job.Phase = "archiving"
	job.DownloadBytes, job.DownloadTotal = int64(len(data)), int64(len(data))
	if e := s.reportTransfer(ctx, job); e != nil {
		return "", "", e
	}
	asset, err := s.mediaAssets.SaveImage(media.WithOrigin(ctx, media.JobOrigin(*job, string(operation))), data)
	if err != nil {
		return "", "media_storage_failed", err
	}
	return asset.ID, "", nil
}

// isImageOutputFailure reports a fetched image that fails the requested output
// (e.g. not transparent): fetching it again returns the same image.
func isImageOutputFailure(err error) bool {
	var output interface{ ImageOutputFailure() bool }
	return errors.As(err, &output) && output.ImageOutputFailure()
}

// submitImage sends the image from the job's account, failing over to
// others while nothing has reached the upstream.
func (s *Service) submitImage(ctx context.Context, job *media.Job, route modeldomain.Route, adapter provider.AsyncImageAdapter, request provider.ImageJobRequest, save func(provider.ImageCheckpoint) error, quotaMode string, attempts *failureAttemptRecorder) (*accountLease, provider.ImageCheckpoint, *imageOutcome) {
	var cp provider.ImageCheckpoint
	stop := func(status media.Status, code string, err error) (*accountLease, provider.ImageCheckpoint, *imageOutcome) {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
			status = ""
		}
		if status == media.StatusFailed && provider.ErrorHTTPStatusOrZero(err) == http.StatusTooManyRequests {
			code = "rate_limited"
		}
		if status == media.StatusFailed && errors.Is(err, provider.ErrImagePrepareUnavailable) {
			code = provider.ImagePrepareUnavailable
			job.Phase = "prepare"
		}
		return nil, cp, &imageOutcome{status: status, code: code, err: err, upstreamStatus: provider.ErrorHTTPStatusOrZero(err), attempts: attempts.snapshot()}
	}
	scope := clientkey.AccountScope{}
	if job.ClientKeyID > 0 {
		key, err := s.clientKeys.Get(ctx, job.ClientKeyID)
		if err != nil {
			return stop(media.StatusFailed, "client_key_unavailable", err)
		}
		scope = key.AccountScope()
	}
	attemptPolicy := newRequestRoutingAttemptPolicy(int(s.maxAttempts.Load()), creativeAccountID(ctx) != 0)
	excluded := map[uint64]bool{}
	retried := map[uint64]bool{}
	admission := mediaAdmission{jobID: job.ID, onWait: func(stats *media.ImageScheduling) error {
		job.Phase = "waiting_account"
		job.AccountID, job.AccountName = 0, ""
		job.Params.ImageScheduling = stats
		return s.saveMediaJob(ctx, job)
	}}
	ctx = withImageBackground(ctx, request.Background)
	webImage := route.Provider == accountdomain.ProviderChatGPT && quotaMode == provider.ChatGPTWebImageMode
	pinned := job.AccountID
	// A queued account hint can predate a capability cooldown. Explicit
	// creative-console pins are honored via the selection context.
	if webImage {
		pinned = 0
	}
	var selection *selectionSession
	var lastErr error
	prepareFailures := 0
	for attempt := 0; attemptPolicy.allows(attempt); attempt++ {
		var lease *accountLease
		var err error
		if pinned > 0 && !excluded[pinned] {
			if lease, err = s.selector.AcquirePinnedForKey(mediaTry(ctx), route.Provider, pinned, route.ID, route.UpstreamModel, quotaMode, true, scope); err != nil {
				if !isSelectionUnavailable(err, SelectionSaturated) {
					excluded[pinned] = true
				}
				lease, err = nil, nil
			}
		}
		pinned = 0
		if lease == nil {
			if selection == nil {
				selection, err = s.selector.beginSelectionSessionForKey(ctx, route.Provider, route.ID, route.UpstreamModel, quotaMode, "", excluded, false, scope)
			}
			if err == nil {
				lease, err = selection.acquireMedia(ctx, excluded, scope, &admission)
			}
		}
		if err != nil {
			if errors.Is(err, errJobLost) {
				return stop("", "", err)
			}
			var unavailable *SelectionUnavailableError
			if lastErr == nil && errors.As(err, &unavailable) {
				job.Phase = "scheduling"
				outLease, outCP, out := stop(media.StatusFailed, unavailable.Code(), err)
				out.upstreamStatus = unavailable.HTTPStatus()
				return outLease, outCP, out
			}
			if lastErr == nil {
				lastErr = err
				job.Phase = "scheduling"
			}
			return stop(media.StatusFailed, "account_unavailable", lastErr)
		}
		if job.Phase == "waiting_account" {
			job.Phase = "generating"
			job.AccountID, job.AccountName = lease.Credential.ID, lease.Credential.DisplayName()
			// Fence cancellation by another process before using a released slot.
			if err := s.saveMediaJob(ctx, job); err != nil {
				lease.Release()
				return stop("", "", err)
			}
		}
		excluded[lease.Credential.ID] = true
		if batch := job.Params.ImageBatch; batch != nil {
			options, release, quotaErr := s.reserveImageQuota(lease, provider.ImageRequestOptions{Count: batch.Requested, UpstreamModel: route.UpstreamModel, Edit: job.Operation == media.VideoOperationEdit, InputImages: job.InputImageCount})
			if quotaErr != nil {
				lease.Release()
				return stop(media.StatusFailed, "upstream_quota_exhausted", quotaErr)
			}
			batch.Limit, request.Count = options.Count, options.Count
			returnSlot := lease.release
			lease.release = func() { release(); returnSlot() }
		}
		attemptStarted := time.Now()
		credential, err := s.accounts.EnsureCredential(ctx, lease.Credential, false)
		if err != nil {
			attempts.captureCredentialFailure(lease.Credential, attemptStarted, false, err)
			lastErr = err
			lease.Release()
			continue
		}
		lease.Credential = credential
		job.AccountID, job.AccountName = credential.ID, credential.DisplayName()
		request.Credential = credential
		if webImage && creativeAccountID(ctx) == 0 && !s.selector.webImages.begin(credential.ID, time.Now()) {
			lease.Release()
			attempt--
			continue
		}
		lease.markSelectorUpstreamStarted()
		attemptStarted = time.Now()
		cp, err = adapter.SubmitImage(ctx, request, save)
		if webImage {
			s.selector.webImages.observe(credential.ID, err, err == nil, false, time.Now())
		}
		if err == nil {
			return lease, cp, nil
		}
		_ = attempts.captureResponse(credential, attemptStarted, nil, err)
		status := provider.ErrorHTTPStatusOrZero(err)
		if errors.Is(err, errJobLost) || ctx.Err() != nil {
			lease.Release()
			return stop("", "", err)
		}
		if failure := ProviderUpstreamFailure(err, credential.ID, credential.DisplayName()); failure != nil && failure.SafetyRejection {
			lease.completeSelectorObservation(false)
			lease.Release()
			return stop(media.StatusFailed, provider.ContentPolicyViolation, err)
		}
		if cp.Submitted {
			switch {
			case status >= http.StatusBadRequest && status < http.StatusInternalServerError:
				lease.completeSelectorObservation(false)
				lease.Release()
				return stop(media.StatusFailed, "upstream_rejected", err)
			case cp.UpstreamID != "":
				// The upstream accepted it before the stream broke: poll it.
				return lease, cp, nil
			default:
				lease.completeSelectorObservation(false)
				lease.Release()
				return stop(media.StatusUncertain, "submission_uncertain", err)
			}
		}
		// Nothing reached the upstream: clear a persisted marker before retrying.
		if job.Submitted {
			if saveErr := save(cp); saveErr != nil {
				lease.Release()
				return stop("", "", saveErr)
			}
		}
		lastErr = err
		lease.completeSelectorObservation(false)
		lease.Release()
		switch {
		case webImage && errors.Is(err, provider.ErrImagePrepareUnavailable):
			s.logImagePreparationFailure(ctx, job.RequestID, job.Model, credential.ID, err)
			prepareFailures++
			if prepareFailures >= maxImagePreparationAttempts {
				return stop(media.StatusFailed, provider.ImagePrepareUnavailable, err)
			}
			continue
		case provider.IsRequestScopedError(err):
			return stop(media.StatusFailed, "invalid_request", err)
		case status == http.StatusUnauthorized && credential.AuthType == accountdomain.AuthTypeSSO:
			s.markSSOCredentialRejected(ctx, credential, fmt.Sprintf("%s SSO credential rejected", credential.Provider))
		case status == http.StatusUnauthorized && s.providers.SupportsCredentialRefresh(credential.Provider):
			// Rejected before submission: one retry on the same account after a forced refresh.
			if s.markPermanentlyUnrefreshableCredentialRejected(ctx, credential) || retried[credential.ID] {
				continue
			}
			retried[credential.ID] = true
			if _, refreshErr := s.accounts.RenewRejectedCredential(ctx, credential); refreshErr != nil {
				if errors.Is(refreshErr, accountapp.ErrCredentialRefreshPermanent) {
					s.markCredentialRejectedAfterPermanentRefresh(ctx, credential)
				}
				s.selector.MarkRefreshDeferred(ctx, credential, refreshErr)
				continue
			}
			delete(excluded, credential.ID)
			pinned = credential.ID
		case status == http.StatusForbidden && s.providers.RetryForbiddenAsEgress(credential.Provider) && !retried[credential.ID]:
			// An egress-scoped 403: the same account once more on a fresh egress.
			retried[credential.ID] = true
			delete(excluded, credential.ID)
			pinned = credential.ID
		case status == http.StatusTooManyRequests && lease.QuotaMode != "":
			if quotaKind, _ := s.providers.QuotaKind(credential.Provider); quotaKind == provider.QuotaRemoteWindow {
				retryAfter := provider.ErrorRetryAfter(err)
				state, reconcileErr := s.accounts.ReconcileRateLimit(ctx, credential.ID, lease.QuotaMode, retryAfter)
				s.applyRateLimitReconciliation(ctx, credential, status, retryAfter, state, reconcileErr)
				continue
			}
			s.selector.MarkFailure(ctx, credential, status, provider.ErrorRetryAfter(err))
		default:
			s.selector.MarkFailure(ctx, credential, status, 0)
		}
	}
	if lastErr == nil {
		lastErr = ErrNoAvailableAccount
	}
	return stop(media.StatusFailed, "generation_failed", lastErr)
}

// consumeMediaQuota applies native units to every mirror of the account's
// remote budget, then queues an authoritative refresh.
func (s *Service) consumeMediaQuota(route modeldomain.Route, accountID uint64, quotaMode string, units int) {
	quotaKind, _ := s.providers.QuotaKind(route.Provider)
	refreshMode, decrementMode, availabilityMode := quotaFinalizationModes(quotaMode, s.providers.QuotaRefreshGroup(route.Provider, route.UpstreamModel))
	if quotaKind != provider.QuotaRemoteWindow || refreshMode == "" || accountID == 0 {
		return
	}
	if accountdomain.DebitsRequestUnits(decrementMode) {
		ctx, cancel := context.WithTimeout(context.Background(), accountStateWriteTimeout)
		updated, err := s.decrementMediaQuota(ctx, route.Provider, accountID, decrementMode, units)
		cancel()
		if err != nil {
			s.logger.Warn("media_quota_decrement_failed", "provider", route.Provider, "account_id", accountID, "mode", decrementMode, "error", err)
		}
		if updated || err != nil {
			s.selector.ConsumeQuota(route.Provider, accountID, decrementMode, units)
		}
	}
	s.accounts.QueueQuotaRefresh(accountID, refreshMode)
	if availabilityMode != "" && availabilityMode != refreshMode {
		s.accounts.QueueQuotaRefresh(accountID, availabilityMode)
	}
}

// endImageJob writes the terminal state, releases the reservations of
// undelivered images and records the remaining audits.
func (s *Service) endImageJob(ctx context.Context, job *media.Job, status media.Status, code string, err error, upstreamStatus int, attempts ...audit.Attempt) {
	// A deadline or an unavailable account can end recovery between files.
	// Settle archived outputs instead of offering to resubmit the whole batch.
	recovered := 0
	if status != media.StatusCompleted && job.ResultAssetID == "" {
		recovered = finalizeImageBatch(job)
	}
	if job.ResultAssetID != "" {
		status, code, err = media.StatusCompleted, "", nil
		job.Checkpoint, job.Submitted = "", false
	}
	if failure := ProviderUpstreamFailure(err, job.AccountID, job.AccountName); failure != nil && failure.SafetyRejection {
		code = provider.ContentPolicyViolation
	}
	if status == media.StatusUncertain && job.ResumeGeneration > 0 {
		// A resumed job still names its upstream result: it stays resumable,
		// never resubmitted (its inputs were compacted when it first failed).
		status = media.StatusFailed
	}
	now := time.Now().UTC()
	job.Status, job.ErrorCode, job.ErrorMessage = status, code, jobErrorMessage(err)
	if status == media.StatusCompleted {
		job.Progress = 100
	}
	job.LeaseUntil, job.UpdatedAt, job.CompletedAt = nil, now, &now
	if writeErr := s.persistVideoJobWithRetry(ctx, *job); writeErr != nil {
		s.logger.Error("image_job_terminal_write_failed", "job_id", job.ID, "error", writeErr)
		return
	}
	if recovered > 0 {
		// Only the worker that won the terminal write may consume quota.
		if upstream, ok := modeldomain.NormalizeUpstreamModel(accountdomain.Provider(job.Provider), job.UpstreamModel); ok {
			route := imageJobRoute(*job, upstream)
			mode := s.providers.ImageQuotaMode(route.Provider, upstream, job.Operation == media.VideoOperationEdit)
			s.consumeMediaQuota(route, job.AccountID, mode, recovered)
		}
	}
	s.releaseJobReservations(*job)
	if auditErr := s.recordImageJobAudits(context.Background(), *job, upstreamStatus, attempts...); auditErr != nil {
		s.logger.Error("image_usage_record_failed", "job_id", job.ID, "error", auditErr)
	}
	if status != media.StatusUncertain {
		s.releaseJobInputs(*job)
	}
}

// jobErrorMessage is err's text as valid UTF-8 cut to the 512-byte column on
// a rune boundary; PostgreSQL rejects a write that splits a rune.
func jobErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	return diagnosticpkg.Truncate(strings.ToValidUTF8(err.Error(), "�"), 512)
}

// recordImageJobAudits writes the audit of the delivered image, or of the
// failure that ended the job; repeated calls are idempotent per event ID.
func (s *Service) recordImageJobAudits(ctx context.Context, job media.Job, upstreamStatus int, attempts ...audit.Attempt) error {
	durationMS := int64(0)
	if job.CompletedAt != nil {
		durationMS = max(int64(0), job.CompletedAt.Sub(job.CreatedAt).Milliseconds())
	}
	switch {
	case job.ResultAssetID != "":
		if err := s.recordImageAudit(ctx, job, http.StatusOK, "", 0); err != nil {
			return err
		}
	case job.Status != media.StatusCompleted && job.Status != media.StatusCanceled:
		// A cancel is no failure.
		statusCode := resolveVideoAuditStatusCode(job, upstreamStatus, nil)
		if err := s.recordImageAudit(ctx, job, statusCode, job.ErrorCode, durationMS, attempts...); err != nil {
			return err
		}
	}
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	return s.mediaJobs.MarkMediaJobUsageRecorded(markCtx, job.ID, time.Now().UTC())
}

// recordImageAudit bills the delivered image at the reserved quote, or records
// the failure that ended the job.
func (s *Service) recordImageAudit(ctx context.Context, job media.Job, statusCode int, errorCode string, durationMS int64, attempts ...audit.Attempt) error {
	createdAt := time.Now().UTC()
	if statusCode != http.StatusOK && job.CompletedAt != nil {
		createdAt = job.CompletedAt.UTC()
	}
	record := audit.Record{
		EventID: imageEventID(job), RequestID: job.RequestID, ClientKeyID: job.ClientKeyID, ClientKeyName: job.ClientKeyName,
		ClientIP: job.ClientIP, ModelRouteID: job.ModelRouteID, ModelPublicID: job.Model, ModelUpstreamModel: job.UpstreamModel,
		Provider: job.Provider, Operation: imageJobOperation(job), UsageSource: audit.UsageSourceNone,
		AccountID: auditAccountID(job.AccountID), AccountName: job.AccountName, StatusCode: statusCode, ErrorCode: errorCode,
		EgressNodeID: job.EgressNodeID, EgressNodeName: job.EgressNodeName, EgressScope: job.EgressScope, EgressMode: audit.EgressMode(job.EgressMode),
		DurationMS: durationMS, CreatedAt: createdAt, RequestMethod: http.MethodPost, RequestPath: "/v1/responses",
		Attempts:          attempts,
		RequestParameters: job.RequestParameters,
	}
	if job.Operation == media.VideoOperationEdit {
		record.MediaInputImages = int64(job.InputImageCount)
	}
	if statusCode == http.StatusOK {
		record.MediaOutputImages = int64(max(1, len(job.ImageAssetIDs())))
		if job.Price != nil && job.Price.Model != "" {
			job.Price.Apply(&record)
		}
	}
	return s.audits.Create(ctx, record)
}

// releaseJobReservations cancels the billing reservations a job will not settle.
func (s *Service) releaseJobReservations(job media.Job) {
	if job.Kind != media.KindImage {
		s.cancelBillingReservation("video_usage_" + job.ID)
		return
	}
	if job.ResultAssetID == "" {
		s.cancelBillingReservation(imageEventID(job))
	}
}

// GetImageJob returns an image job owned by the client key.
func (s *Service) GetImageJob(ctx context.Context, key clientkey.Key, id string) (media.Job, error) {
	if s.mediaJobs == nil || !strings.HasPrefix(id, ImageJobIDPrefix) {
		return media.Job{}, ErrResponseNotFound
	}
	job, err := s.mediaJobs.GetMediaJob(ctx, id, key.ID)
	if errors.Is(err, repository.ErrNotFound) || (err == nil && job.Kind != media.KindImage) {
		return media.Job{}, ErrResponseNotFound
	}
	return job, err
}

// WaitImageJob polls created until it ends, calling tick after every read.
// A caller that gives up cancels the work that has not reached the upstream,
// unless the job has an Idempotency-Key: the client's retry, or a duplicate
// request waiting on the same job, gets its result instead of a cancel.
func (s *Service) WaitImageJob(ctx context.Context, key clientkey.Key, created media.Job, tick func(media.Job)) (media.Job, error) {
	ticker := time.NewTicker(imageJobPollInterval)
	defer ticker.Stop()
	id := created.ID
	giveUp := func(job media.Job) (media.Job, error) {
		if created.IdempotencyKey == "" {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_, _ = s.CancelImageJob(cleanup, key, id)
		}
		return job, ctx.Err()
	}
	for {
		job, err := s.GetImageJob(ctx, key, id)
		if err != nil {
			if ctx.Err() != nil {
				return giveUp(job)
			}
			return job, err
		}
		if tick != nil {
			tick(job)
		}
		if job.Status.Terminal() {
			return job, nil
		}
		select {
		case <-ctx.Done():
			return giveUp(job)
		case <-ticker.C:
		}
	}
}

// CancelImageJob cancels a client's image job unless its image in flight
// already reached the upstream (ErrMediaJobNotCancellable). Ended jobs are
// returned unchanged.
func (s *Service) CancelImageJob(ctx context.Context, key clientkey.Key, id string) (media.Job, error) {
	if !strings.HasPrefix(id, ImageJobIDPrefix) {
		return media.Job{}, ErrResponseNotFound
	}
	return s.cancelMediaJob(ctx, id, key.ID)
}

// CancelMediaJob is the administrator cancel of any media job.
func (s *Service) CancelMediaJob(ctx context.Context, id string) (media.Job, error) {
	return s.cancelMediaJob(ctx, id, 0)
}

func (s *Service) cancelMediaJob(ctx context.Context, id string, clientKeyID uint64) (media.Job, error) {
	if s.mediaJobs == nil {
		return media.Job{}, ErrResponseNotFound
	}
	job, err := s.mediaJobs.CancelMediaJob(ctx, id, clientKeyID, time.Now().UTC())
	switch {
	case errors.Is(err, repository.ErrNotFound):
		return media.Job{}, ErrResponseNotFound
	case errors.Is(err, repository.ErrConflict):
		return job, ErrMediaJobNotCancellable
	case err != nil:
		return media.Job{}, err
	}
	if job.Status == media.StatusCanceled {
		// ponytail: canceled job inputs are left to the 24h input TTL.
		s.releaseJobReservations(job)
		// An image delivered just before the cancel is billed; its audit may not
		// be written yet. Reconciliation retries a failed write.
		if s.selector != nil {
			s.selector.capacityQueue.cancel(job.ID)
		}
		if job.Kind == media.KindImage {
			if err := s.recordImageJobAudits(context.WithoutCancel(ctx), job, 0); err != nil {
				s.logger.Error("image_usage_record_failed", "job_id", job.ID, "error", err)
			}
		}
	}
	return job, nil
}

// RetryMediaJob resubmits an uncertain job as a new job of the same client key, deduplicated by idempotencyKey (default: one
// retry per job). A resumable failed image job is instead resumed in place
// and returned with its own ID.
func (s *Service) RetryMediaJob(ctx context.Context, id, idempotencyKey string) (media.Job, error) {
	if s.mediaJobs == nil {
		return media.Job{}, ErrResponseNotFound
	}
	jobs, err := s.mediaJobs.GetMediaJobsByIDs(ctx, []string{id})
	if err != nil {
		return media.Job{}, err
	}
	if len(jobs) == 0 {
		return media.Job{}, ErrResponseNotFound
	}
	job := jobs[0]
	resumable := ImageJobResumable(job) || job.CanRetryDownload()
	if job.Status != media.StatusUncertain && !resumable {
		return media.Job{}, ErrMediaJobNotRetryable
	}
	key, err := s.clientKeys.Get(ctx, job.ClientKeyID)
	if err != nil || !key.IsAvailable(time.Now()) {
		return media.Job{}, fmt.Errorf("%w: 客户端 Key 不可用", ErrMediaJobNotRetryable)
	}
	if resumable {
		if job.Kind == media.KindVideo && job.UpstreamURL == "" {
			adapter, ok := s.providers.Videos(accountdomain.Provider(job.Provider))
			if _, supported := adapter.(provider.VideoResultFetcher); !ok || !supported {
				return media.Job{}, ErrMediaJobNotRetryable
			}
		}
		return s.resumeMediaDelivery(ctx, job, key)
	}
	inputJSON, err := s.mediaJobs.GetMediaJobInput(ctx, job.ID)
	if err != nil {
		return media.Job{}, err
	}
	if idempotencyKey == "" {
		idempotencyKey = "retry:" + job.ID
	}
	if job.Kind == media.KindImage {
		var inputs imageJobInputs
		_ = json.Unmarshal([]byte(inputJSON), &inputs)
		return s.CreateImageJob(ctx, ImageJobInput{
			Count: job.Params.ImageCount(), RequestID: job.RequestID, ClientKey: key, PublicModel: job.Model, Prompt: job.Prompt,
			ImageURLs: inputs.ImageURLs, MaskURL: inputs.MaskURL,
			Size: job.Size, Quality: job.Quality, Complexity: job.Params.Complexity, FrameCount: job.Params.FrameCount, FrameDurationMS: job.Params.FrameDurationMS, OutputFormat: job.Params.OutputFormat, Background: job.Params.Background,
			ResponseModel: job.Params.ResponseModel, ResponseBackground: job.Params.ResponseBackground, IdempotencyKey: idempotencyKey,
		})
	}
	inputs := decodeVideoInputs(inputJSON)
	return s.CreateVideo(ctx, VideoInput{
		RequestID: job.RequestID, ClientKey: key, PublicModel: job.Model, Operation: job.Operation, Prompt: job.Prompt, VideoProtocol: job.Params.VideoProtocol, VideoPath: job.Params.VideoPath,
		Duration: job.Seconds, AspectRatio: job.Size, Resolution: job.Quality, ImageURL: inputs.imageURL, LastFrameURL: inputs.lastFrameURL,
		ReferenceURLs: inputs.referenceURLs, ReferenceVideoURLs: inputs.referenceVideoURLs, AudioURLs: inputs.audioURLs, Files: inputs.files, ReferenceAudios: inputs.referenceAudios,
		Keyframes: inputs.keyframes, GenerateAudio: inputs.generateAudio,
		VideoURL: inputs.videoURL, IdempotencyKey: idempotencyKey,
	})
}

// A failed delivery already owns a settled failure audit. Reserve only
// the original quote under the new delivery event, never a new generation.
func (s *Service) resumeMediaDelivery(ctx context.Context, job media.Job, key clientkey.Key) (media.Job, error) {
	if err := s.checkLedgerReady(); err != nil {
		return media.Job{}, err
	}
	job.ResumeGeneration = job.Generation
	eventID := imageEventID(job)
	if job.Kind == media.KindVideo {
		eventID = videoEventID(job)
	}
	amount := int64(0)
	if job.Price != nil {
		amount = job.Price.CostInUSDTicks
	}
	reserved, err := s.clientKeys.ReserveBilling(ctx, key, eventID, amount, mediaBillingReservationTTL)
	if err != nil {
		return media.Job{}, err
	}
	resumed, err := s.mediaJobs.ResumeMediaJob(ctx, job.ID, job.Generation, time.Now().UTC())
	if err != nil {
		// A concurrent resume of the same generation shares the event and its
		// reservation: the repeated request resolves to that resume.
		shared := errors.Is(err, repository.ErrConflict) && resumed.ResumeGeneration == job.Generation && !resumed.Status.Terminal()
		if shared {
			return resumed, nil
		}
		if reserved {
			s.cancelBillingReservation(eventID)
		}
		switch {
		case errors.Is(err, repository.ErrConflict):
			return media.Job{}, fmt.Errorf("%w: 任务状态已变化", ErrMediaJobNotRetryable)
		case errors.Is(err, repository.ErrNotFound):
			return media.Job{}, ErrResponseNotFound
		}
		return media.Job{}, err
	}
	if !s.enqueueMediaJob(resumed.ID) {
		s.logger.Warn("media_job_queue_full", "job_id", resumed.ID)
	}
	return resumed, nil
}

// ImageJobAssetIDs checks availability without reading or encoding payloads.
func (s *Service) ImageJobAssetIDs(ctx context.Context, job media.Job) ([]string, error) {
	if job.Status != media.StatusCompleted || job.ResultAssetID == "" {
		return nil, nil
	}
	if s.mediaAssets == nil {
		return nil, errors.New("媒体存储未配置")
	}
	var ids []string
	for _, id := range job.ImageAssetIDs() {
		asset, body, err := s.mediaAssets.OpenImage(ctx, id)
		if errors.Is(err, mediaapp.ErrAssetNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		body.Close()
		ids = append(ids, asset.ID)
	}
	return ids, nil
}

func (s *Service) readJobImage(ctx context.Context, id string, budget int64) (*ImageJobImage, error) {
	result := &ImageJobImage{Missing: true}
	asset, body, err := s.mediaAssets.OpenImage(ctx, id)
	switch {
	case errors.Is(err, mediaapp.ErrAssetNotFound):
		// Still delivered and billed: it stays in the usage estimate at the default size.
	case err != nil:
		return nil, err
	default:
		defer body.Close()
		if asset.SizeBytes > budget {
			return nil, errors.New("图片结果超过读取限制")
		}
		var buf bytes.Buffer
		limit := budget
		if asset.SizeBytes > 0 {
			limit = asset.SizeBytes
			buf.Grow(int(limit) + bytes.MinRead + 1)
		}
		n, err := buf.ReadFrom(io.LimitReader(body, limit+1))
		if err != nil {
			return nil, err
		}
		if n == 0 || n > budget || asset.SizeBytes > 0 && n != asset.SizeBytes {
			return nil, errors.New("图片结果大小异常")
		}
		data := buf.Bytes()
		result = &ImageJobImage{Data: data, MIMEType: asset.MIMEType}
		if config, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
			result.Width, result.Height = config.Width, config.Height
		}
	}
	return result, nil
}

// ImageJobOutputs preserves call order even when a gallery file has expired.
func (s *Service) ImageJobOutputs(ctx context.Context, job media.Job) ([]*ImageJobImage, map[string]any, error) {
	if job.ResultAssetID == "" {
		return nil, nil, nil
	}
	if s.mediaAssets == nil {
		return nil, nil, errors.New("媒体存储未配置")
	}
	var results []*ImageJobImage
	var sizes []image.Point
	budget := int64(imageResultMaxBytes)
	for _, id := range job.ImageAssetIDs() {
		result, err := s.readJobImage(ctx, id, budget)
		if err != nil {
			return nil, nil, err
		}
		budget -= int64(len(result.Data))
		results = append(results, result)
		sizes = append(sizes, image.Pt(result.Width, result.Height))
	}
	var usage map[string]any
	if adapter, ok := s.providers.AsyncImages(accountdomain.Provider(job.Provider)); ok {
		usage = adapter.ImageUsage(job.Prompt, job.InputImageCount, job.Quality, sizes)
	}
	return results, usage, nil
}
