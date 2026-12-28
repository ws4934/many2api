package gateway

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	mediaapp "github.com/chenyme/grok2api/backend/internal/application/media"
	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/audit"
	"github.com/chenyme/grok2api/backend/internal/domain/clientkey"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/domain/model"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
	"github.com/chenyme/grok2api/backend/internal/pkg/requestmeta"
	"github.com/chenyme/grok2api/backend/internal/pkg/requestparams"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

const (
	videoJobTimeout  = 2 * time.Hour
	videoAccountWait = 5 * time.Minute
	// Muse accounts take one new video at a time, for up to museVideoSlotHold each.
	museVideoAccountWait     = 15 * time.Minute
	videoJobRecoveryInterval = 30 * time.Second
	videoOutputAttempts      = 3
	videoInputJSONBaseBytes  = int64(len(`{}`))
)

// Most videos arrive within two minutes; slower ones took up to 23.
var museVideoSlotHold = 3 * time.Minute

// VideoInputFileReference 将本地临时 file_id 编码为只在 Gateway 内部解释的引用。
func VideoInputFileReference(fileID string) string {
	return media.InputReference(fileID)
}

type VideoInput struct {
	VideoProtocol string
	VideoPath     string
	RequestID     string
	ClientKey     clientkey.Key
	PublicModel   string
	// Operation defaults to generate when empty.
	Operation provider.VideoOperation
	Prompt    string
	// Duration, AspectRatio and Resolution are left zero when the client omits
	// them; the selected route's provider fills its model's defaults.
	Duration    int
	AspectRatio string
	Resolution  string
	// ImageURL is the optional first-frame image (official "image").
	ImageURL string
	// Last-frame pairing is determined by the selected provider/model.
	LastFrameURL  string
	Keyframes     []media.VideoKeyframe
	GenerateAudio *bool
	// ReferenceVideoURLs are optional reference videos for generation.
	ReferenceVideoURLs []string
	// AudioURLs holds HTTPS audio references, separate from preset voice IDs.
	AudioURLs []string
	Files     []provider.ReferenceFile
	// ReferenceURLs are style/content references (official "reference_images").
	ReferenceURLs []string
	// ReferenceAudios are preset voice_ids for reference-to-video.
	ReferenceAudios []string
	// VideoURL is required for edit/extend (official "video").
	VideoURL string
	// IdempotencyKey deduplicates repeated creation of the same job per client key.
	IdempotencyKey string
}

func (s *Service) CreateVideo(ctx context.Context, input VideoInput) (media.Job, error) {
	ctx, parameters := requestparams.Start(ctx, videoParameters(input))
	if s.mediaJobs == nil || s.mediaQueue == nil {
		return media.Job{}, fmt.Errorf("视频任务服务未配置")
	}
	operation := input.Operation
	if operation == "" {
		operation = provider.VideoOperationGenerate
	}
	switch operation {
	case provider.VideoOperationGenerate, provider.VideoOperationEdit, provider.VideoOperationExtend:
	default:
		return media.Job{}, fmt.Errorf("不支持的视频操作")
	}
	// The HTTP handler enforces the input combination rules; RetryMediaJob
	// replays inputs that already passed them.
	if len(input.Prompt) > 100000 {
		return media.Job{}, fmt.Errorf("%w: prompt 过长", ErrVideoParameterInvalid)
	}
	// Retry lookup must precede routing and staging: after a successful job,
	// the original file_id may already have been reclaimed.
	inputs := videoInputs{
		imageURL: input.ImageURL, lastFrameURL: input.LastFrameURL, referenceURLs: input.ReferenceURLs,
		referenceVideoURLs: input.ReferenceVideoURLs, audioURLs: input.AudioURLs, files: input.Files, referenceAudios: input.ReferenceAudios, videoURL: input.VideoURL,
		keyframes: input.Keyframes, generateAudio: input.GenerateAudio,
	}
	// The digest covers the inputs as the client sent them, so a retried
	// request matches its first job although staging names new files.
	inputJSON, err := encodeVideoInputs(inputs)
	if err != nil {
		return media.Job{}, err
	}
	hash := payloadHash(struct {
		Model, Prompt, AspectRatio, Resolution string
		Input                                  [sha256.Size]byte
		Operation                              provider.VideoOperation
		Duration                               int
		PinnedAccountID                        uint64 `json:",omitempty"`
		Protocol                               string `json:",omitempty"`
	}{input.PublicModel, input.Prompt, input.AspectRatio, input.Resolution, sha256.Sum256([]byte(inputJSON)), operation, input.Duration, creativeAccountID(ctx), input.VideoProtocol})
	if existing, found, err := s.idempotentJob(ctx, input.ClientKey.ID, input.IdempotencyKey, hash); err != nil || found {
		return existing, err
	}
	hasLastFrame := strings.TrimSpace(input.LastFrameURL) != ""
	routes, err := s.models.GetByPublicIDCandidates(ctx, input.PublicModel)
	if err != nil {
		return media.Job{}, ErrModelNotFound
	}
	routes, err = s.routesForVideoOperation(routes, operation)
	if err != nil {
		return media.Job{}, err
	}
	providerSupported := func(providerValue account.Provider) bool {
		_, ok := s.providers.Videos(providerValue)
		return ok
	}
	routes, _, err = s.eligibleMediaRoutes(routes, input.ClientKey, model.CapabilityVideo, providerSupported)
	if err != nil {
		return media.Job{}, err
	}
	options := provider.VideoRequestOptions{
		Operation: operation, AspectRatio: input.AspectRatio, Resolution: input.Resolution, HasImage: strings.TrimSpace(input.ImageURL) != "", HasLastFrame: hasLastFrame,
		ReferenceImages: len(input.ReferenceURLs), ReferenceVideos: len(input.ReferenceVideoURLs), ReferenceAudios: len(input.ReferenceAudios), AudioFiles: len(input.AudioURLs), ReferenceFiles: len(input.Files),
		Duration:  input.Duration,
		Keyframes: len(input.Keyframes), GenerateAudio: input.GenerateAudio,
	}
	routes, err = s.routesForVideoParameters(routes, options)
	if err != nil {
		return media.Job{}, err
	}
	// 图像与视频输入共用一个预算。
	budget := videoInputJSONBaseBytes
	if err := s.validateInputBudget(ctx, inputs.imageRefs(), "image", &budget); err != nil {
		return media.Job{}, err
	}
	if err := s.validateInputBudget(ctx, inputs.videoRefs(), "video", &budget); err != nil {
		return media.Job{}, err
	}
	route, selection, err := s.selectSchedulableEligibleMediaRouteWithQuotaMode(ctx, routes, input.ClientKey, true, func(route model.Route) string {
		// The quota product follows the resolution the route renders, not the requested one.
		effective, _ := s.videoRouteOptions(route.Provider, route.UpstreamModel, options)
		return s.providers.VideoQuotaMode(route.Provider, s.providers.QuotaMode(route.Provider, route.UpstreamModel), effective.Resolution)
	})
	if err != nil {
		var refusal *SelectionUnavailableError
		if errors.As(err, &refusal) {
			s.recordVideoRefusal(ctx, input, route, operation, parameters, refusal)
		}
		return media.Job{}, err
	}
	// 选中路由的 Provider 决定实际生成的时长、比例与分辨率；计费和任务记录都用它。
	effective, err := s.videoRouteOptions(route.Provider, route.UpstreamModel, options)
	if err != nil {
		return media.Job{}, err
	}
	input.Duration, input.AspectRatio, input.Resolution = effective.Duration, effective.AspectRatio, effective.Resolution
	if err := s.providers.ValidateVideoKeyframes(route.Provider, inputs.keyframes, effective.Duration); err != nil {
		return media.Job{}, err
	}
	inputs = inputs.fittedTo(effective)
	effectiveParameters := videoParameters(input)
	effectiveParameters["image"], effectiveParameters["last_frame"], effectiveParameters["reference_images"], effectiveParameters["reference_videos"], effectiveParameters["reference_audios"] = inputs.imageURL, inputs.lastFrameURL, inputs.referenceURLs, inputs.referenceVideoURLs, inputs.referenceAudios
	parameters.SetEffectiveModel(effectiveParameters, route.UpstreamModel)
	if err := s.checkLedgerReady(); err != nil {
		return media.Job{}, err
	}
	pricing, priced := s.resolveVideoPricing(operation, route.Provider, route.UpstreamModel, input.Resolution, input.Duration, len(inputs.imageRefs()))
	// A queued job owns no slot. Preserve the initial budget/account hint
	// for priced providers and explicit pins, never reject a busy pool.
	var accountID uint64
	var accountName string
	if route.Provider != account.ProviderMuse || creativeAccountID(ctx) != 0 {
		selection.quotaUnits, _ = s.providers.VideoQuotaUnits(route.Provider, selection.quotaMode, effective)
		lease, acquireErr := selection.Acquire(mediaTry(ctx), nil, false)
		if acquireErr == nil {
			accountID, accountName = lease.Credential.ID, lease.Credential.DisplayName()
			lease.Release()
		} else if !isSelectionUnavailable(acquireErr, SelectionSaturated) {
			var refusal *SelectionUnavailableError
			if errors.As(acquireErr, &refusal) {
				s.recordVideoRefusal(ctx, input, route, operation, parameters, refusal)
			}
			return media.Job{}, fmt.Errorf("%w: %w", ErrNoAvailableAccount, acquireErr)
		}
	}
	externalModel := model.ExternalPublicID(route.Provider, route.PublicID)
	token, err := security.NewOpaqueToken(18)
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
	if inputs, err = stager.stageVideoInputs(ctx, inputs); err != nil {
		return media.Job{}, err
	}
	if inputJSON, err = encodeVideoInputs(inputs); err != nil {
		return media.Job{}, err
	}
	now := time.Now().UTC()
	job := media.Job{
		ID: "video_" + token, AccountID: accountID, AccountName: accountName, Kind: media.KindVideo, RequestID: input.RequestID,
		ClientKeyID: input.ClientKey.ID, ClientKeyName: input.ClientKey.Name,
		ClientIP: requestmeta.ClientIP(ctx),
		Provider: string(route.Provider), Model: externalModel, ModelRouteID: route.ID, UpstreamModel: model.DisplayUpstreamModel(route.Provider, route.UpstreamModel), Operation: operation, Prompt: input.Prompt,
		Seconds: input.Duration, Size: input.AspectRatio, Quality: input.Resolution,
		Status: media.StatusQueued, Progress: 0, InputJSON: inputJSON, InputImageCount: len(inputs.imageRefs()), CreatedAt: now, UpdatedAt: now,
		Price: &pricing, IdempotencyKey: input.IdempotencyKey, PayloadHash: hash,
		Params:            media.JobParams{PinnedAccountID: creativeAccountID(ctx), VideoProtocol: input.VideoProtocol, VideoPath: input.VideoPath},
		RequestParameters: parameters.Freeze(),
	}
	reserved := false
	if priced {
		reserved, err = s.clientKeys.ReserveBilling(ctx, input.ClientKey, "video_usage_"+job.ID, pricing.CostInUSDTicks, mediaBillingReservationTTL)
		if err != nil {
			return media.Job{}, err
		}
	}
	if err := s.mediaJobs.CreateMediaJob(ctx, job); err != nil {
		if reserved {
			s.cancelBillingReservation("video_usage_" + job.ID)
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
		s.logger.Warn("video_job_queue_full", "job_id", job.ID)
	}
	return job, nil
}

// Scheduling refusals are terminal history, not queued work. No inputs are
// staged and no key, reservation or idempotency slot is consumed.
func (s *Service) recordVideoRefusal(ctx context.Context, input VideoInput, route model.Route, operation provider.VideoOperation, params *requestparams.Parameters, refusal *SelectionUnavailableError) {
	if s.audits == nil || route.ID == 0 {
		return
	}
	now := time.Now().UTC()
	job := media.Job{
		ID: "video_" + newAuditEventID(), Kind: media.KindVideo, Status: media.StatusFailed, Transfer: media.Transfer{Phase: "scheduling"},
		Provider: string(route.Provider), Model: model.ExternalPublicID(route.Provider, route.PublicID), ModelRouteID: route.ID, UpstreamModel: model.DisplayUpstreamModel(route.Provider, route.UpstreamModel),
		ClientKeyID: input.ClientKey.ID, ClientKeyName: input.ClientKey.Name, ClientIP: requestmeta.ClientIP(ctx), RequestID: input.RequestID,
		Operation: operation, Size: input.AspectRatio, Quality: input.Resolution, Seconds: input.Duration, InputJSON: "{}", Prompt: input.Prompt,
		ErrorCode: refusal.Code(), ErrorMessage: jobErrorMessage(refusal), CreatedAt: now, UpdatedAt: now, CompletedAt: &now,
		Params: media.JobParams{VideoProtocol: input.VideoProtocol, VideoPath: input.VideoPath}, RequestParameters: params.Freeze(),
	}
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizationAuditBudget)
	defer cancel()
	if err := s.mediaJobs.CreateMediaJob(write, job); err != nil {
		s.logger.Error("video_admission_record_failed", "request_id", input.RequestID, "provider", route.Provider, "error", err)
		return
	}
	if err := s.recordVideoAudit(write, job, 0, refusal.HTTPStatus(), nil); err != nil {
		s.logger.Error("video_usage_record_failed", "request_id", input.RequestID, "job_id", job.ID, "error", err)
	}
}

// routesForVideoParameters removes only routes that cannot accept this request,
// and prefers the routes that keep every reference over those that would drop
// some. Callers must first apply capability, client-key, and Provider
// eligibility: the same public model may aggregate Console, Build, and Web
// routes with different input contracts. options.UpstreamModel is filled per
// route.
func (s *Service) routesForVideoParameters(routes []model.Route, options provider.VideoRequestOptions) ([]model.Route, error) {
	if len(routes) == 0 {
		return routes, nil
	}
	compatible := make([]model.Route, 0, len(routes))
	complete := make([]model.Route, 0, len(routes))
	var firstErr error
	for _, candidate := range routes {
		effective, err := s.videoRouteOptions(candidate.Provider, candidate.UpstreamModel, options)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		compatible = append(compatible, candidate)
		if effective.ReferenceImages == options.ReferenceImages && effective.ReferenceVideos == options.ReferenceVideos && effective.ReferenceAudios == options.ReferenceAudios {
			complete = append(complete, candidate)
		}
	}
	if len(compatible) == 0 && firstErr != nil {
		return nil, firstErr
	}
	if len(complete) > 0 {
		return complete, nil
	}
	return compatible, nil
}

// videoRouteOptions asks the route's provider what it would generate for the
// request, or why it cannot serve it. /v1/videos/generations is asynchronous,
// so a request the upstream must fail is rejected here instead of as a failed
// job; the adapter keeps the same checks at its outbound boundary.
func (s *Service) videoRouteOptions(providerValue account.Provider, upstreamModel string, options provider.VideoRequestOptions) (provider.VideoRequestOptions, error) {
	options.UpstreamModel = upstreamModel
	return s.providers.NormalizeVideoRequest(providerValue, options)
}

// routesForVideoOperation keeps the routes whose provider serves an edit or extension.
func (s *Service) routesForVideoOperation(routes []model.Route, operation provider.VideoOperation) ([]model.Route, error) {
	if operation == provider.VideoOperationGenerate {
		return routes, nil
	}
	compatible := make([]model.Route, 0, len(routes))
	for _, candidate := range routes {
		if s.providers.ValidateVideoRequest(candidate.Provider, provider.VideoRequestOptions{Operation: operation, UpstreamModel: candidate.UpstreamModel}) == nil {
			compatible = append(compatible, candidate)
		}
	}
	if len(compatible) == 0 {
		return nil, ErrVideoOperationUnsupported
	}
	return compatible, nil
}

func (s *Service) resolveVideoPricing(operation provider.VideoOperation, providerValue account.Provider, upstreamModel, resolution string, duration, inputImages int) (audit.PricingResult, bool) {
	if operation == provider.VideoOperationGenerate {
		return s.pricing.QuoteVideo(providerValue, upstreamModel, resolution, duration, inputImages)
	}
	return audit.PricingResult{}, false
}

func (s *Service) getVideoJob(ctx context.Context, id string, key clientkey.Key) (media.Job, error) {
	if s.mediaJobs == nil {
		return media.Job{}, ErrResponseNotFound
	}
	job, err := s.mediaJobs.GetMediaJob(ctx, id, key.ID)
	if err != nil && !errors.Is(err, repository.ErrNotFound) {
		return media.Job{}, err
	}
	if err != nil || job.Kind == media.KindImage {
		return media.Job{}, ErrResponseNotFound
	}
	return job, nil
}

// GetVideo returns the client-facing job state. A result asset is exposed only
// while the local object can still be opened; completed assets are eligible for
// capacity cleanup, and a stale asset ID would otherwise produce a dead public URL.
func (s *Service) GetVideo(ctx context.Context, id string, key clientkey.Key) (media.Job, error) {
	job, err := s.getVideoJob(ctx, id, key)
	if err != nil {
		return media.Job{}, err
	}
	if job.Status != media.StatusCompleted || strings.TrimSpace(job.ResultAssetID) == "" {
		return job, nil
	}
	if s.mediaAssets == nil {
		job.ResultAssetID = ""
		return job, nil
	}
	_, body, openErr := s.mediaAssets.OpenVideo(ctx, job.ResultAssetID)
	if openErr != nil && !errors.Is(openErr, mediaapp.ErrAssetNotFound) {
		return media.Job{}, openErr
	}
	if openErr != nil || body == nil {
		job.ResultAssetID = ""
		return job, nil
	}
	_ = body.Close()
	return job, nil
}

func (s *Service) OpenVideoContent(ctx context.Context, id string, key clientkey.Key) (io.ReadCloser, string, int64, error) {
	job, err := s.getVideoJob(ctx, id, key)
	if err != nil {
		return nil, "", 0, err
	}
	if !job.Status.Terminal() {
		return nil, "", 0, ErrVideoNotReady
	}
	if job.Status != media.StatusCompleted {
		return nil, "", 0, ErrVideoOutputUnavailable
	}
	// 本地资产优先：XAI ZDR 上传完成后不经公网回环下载。
	if job.ResultAssetID != "" && s.mediaAssets != nil {
		asset, body, openErr := s.mediaAssets.OpenVideo(ctx, job.ResultAssetID)
		if openErr == nil {
			return body, asset.MIMEType, asset.SizeBytes, nil
		}
		if job.UpstreamURL == "" && !errors.Is(openErr, mediaapp.ErrAssetNotFound) {
			return nil, "", 0, openErr
		}
	}
	if job.UpstreamURL == "" {
		return nil, "", 0, ErrVideoOutputUnavailable
	}
	adapter, ok := s.providers.Videos(account.Provider(job.Provider))
	if !ok {
		return nil, "", 0, ErrResponseAccountUnavailable
	}
	downloader, ok := adapter.(provider.VideoContentDownloader)
	if !ok {
		return nil, "", 0, ErrResponseAccountUnavailable
	}
	credential, err := s.jobCredential(ctx, job)
	if err != nil {
		return nil, "", 0, err
	}
	return downloader.DownloadVideo(ctx, credential, job.UpstreamURL)
}

// jobCredential loads the account that created a job. Reading or resuming
// its upstream work needs that exact credential, not a scheduling slot.
func (s *Service) jobCredential(ctx context.Context, job media.Job) (account.Credential, error) {
	if job.AccountID == 0 || s.selector == nil || s.selector.accounts == nil || s.accounts == nil {
		return account.Credential{}, ErrResponseAccountUnavailable
	}
	credential, err := s.selector.accounts.Get(ctx, job.AccountID)
	if err != nil || (job.Provider != "" && string(credential.Provider) != job.Provider) {
		return account.Credential{}, ErrResponseAccountUnavailable
	}
	credential, err = s.accounts.EnsureCredential(ctx, credential, false)
	if err != nil {
		return account.Credential{}, ErrResponseAccountUnavailable
	}
	return credential, nil
}
