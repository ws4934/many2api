package chatgpt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/pkg/requestmeta"
)

// imageKeepAlive spaces the SSE comments sent while an image is drawn.
var imageKeepAlive = 15 * time.Second

// imageJob is one Images API request.
type imageJob struct {
	complexity        string
	frameCount        *int
	frameDurationMS   *int
	outputCompression *int
	model             string
	edit              bool
	prompt            string
	count             int
	size              string
	quality           string
	responseFormat    string
	outputFormat      string
	background        string
	inputs            []string
	mask              string
	streaming         bool
	partialImages     int
	aspectRatio       string
	resolution        string
}

func (j imageJob) options() provider.ImageRequestOptions {
	return provider.ImageRequestOptions{
		UpstreamModel: j.model, Complexity: j.complexity, FrameCount: j.frameCount, FrameDurationMS: j.frameDurationMS, OutputCompression: j.outputCompression, Edit: j.edit, Count: j.count, InputImages: len(j.inputs), HasMask: j.mask != "", Size: j.size, AspectRatio: j.aspectRatio,
		Resolution: j.resolution, Quality: j.quality, ResponseFormat: j.responseFormat, OutputFormat: j.outputFormat,
		Background: j.background, Streaming: j.streaming, PartialImages: j.partialImages,
	}
}

// imageOutput is one archived image.
type imageOutput struct {
	data          []byte
	asset         media.Asset
	width, height int
}

func (a *Adapter) GenerateImage(ctx context.Context, request provider.ImageGenerationRequest) (*provider.Response, error) {
	return a.images(ctx, request.Credential, imageJob{
		model: request.Model, prompt: request.Prompt, count: request.Count, size: request.Size, quality: request.Quality, responseFormat: request.ResponseFormat,
		complexity: request.Complexity, frameCount: request.FrameCount, frameDurationMS: request.FrameDurationMS, outputCompression: request.OutputCompression, outputFormat: request.OutputFormat, background: request.Background, streaming: request.Streaming, partialImages: request.PartialImages,
		aspectRatio: request.AspectRatio, resolution: request.Resolution,
	})
}

func (a *Adapter) EditImage(ctx context.Context, request provider.ImageEditRequest) (*provider.Response, error) {
	return a.images(ctx, request.Credential, imageJob{
		model: request.Model, edit: true, prompt: request.Prompt, count: request.Count, size: request.Size, quality: request.Quality, responseFormat: request.ResponseFormat,
		complexity: request.Complexity, frameCount: request.FrameCount, frameDurationMS: request.FrameDurationMS, outputCompression: request.OutputCompression, outputFormat: request.OutputFormat, background: request.Background, inputs: request.ImageURLs, mask: request.MaskURL,
		streaming: request.Streaming, partialImages: request.PartialImages, aspectRatio: request.AspectRatio, resolution: request.Resolution,
	})
}

// ValidateImageRequest applies the ChatGPT Web image limits. Shape, quality
// and static output parameters are adapted (see adapted). GIF requests retain
// their format and animation constraints; partial_images is otherwise accepted
// and ignored because the Web tool sends no intermediate previews.
func (*Adapter) NormalizeImageRequest(o provider.ImageRequestOptions) (provider.ImageRequestOptions, error) {
	if strings.EqualFold(o.OutputFormat, "svg") {
		o.QuotaMode = quotaModeReason
		o.Count = 1
	}
	o.InputImages = min(o.InputImages, 8)
	return o, nil
}

func (a *Adapter) ValidateImageRequest(o provider.ImageRequestOptions) error {
	if strings.EqualFold(o.OutputFormat, "svg") && (len(a.imageCandidates(o.UpstreamModel)) == 0 || o.Edit || o.InputImages != 0 || o.HasMask || o.Streaming || o.PartialImages != 0 || o.OutputCompression != nil) {
		return invalidRequest("静态 SVG 仅支持 ChatGPT Web 同步文生图，不接受参考图、流式预览或压缩参数")
	}
	if err := validateImageOutputRequest(o); err != nil {
		return err
	}
	switch {
	case o.Count < 0 || o.Count > 10:
		return invalidRequest("n must be between 1 and 10")
	case o.ResponseFormat != "" && o.ResponseFormat != "url" && o.ResponseFormat != "b64_json":
		return invalidRequest("response_format must be url or b64_json")
	case o.PartialImages < 0 || o.PartialImages > 3:
		return invalidRequest("partial_images must be between 0 and 3")
	case o.Edit && o.InputImages == 0:
		return invalidRequest("image editing requires an input image")
	case o.InputImages > 8:
		return invalidRequest("at most 8 input images are supported")
	case o.HasMask && (!o.Edit || o.InputImages != 1):
		return invalidRequest("a mask requires exactly one input image")
	}
	return nil
}

// adapted maps the image parameters of other APIs onto the Images API ones
// ChatGPT takes, so a client written for another route still draws: a ratio
// with a resolution tier becomes a size, other quality names map to the
// nearest level, and values with no equivalent are dropped. ChatGPT Web only
// reads the shape from the prompt, so none of this has to be exact.
func (j imageJob) adapted() imageJob {
	lower := func(value string) string { return strings.ToLower(strings.TrimSpace(value)) }
	j.size, j.aspectRatio, j.resolution, j.quality = lower(j.size), lower(j.aspectRatio), lower(j.resolution), lower(j.quality)
	j.outputFormat, j.background, j.complexity = lower(j.outputFormat), lower(j.background), lower(j.complexity)
	switch j.quality {
	case "", "auto", "low", "medium", "high":
	case "hd":
		j.quality = "high"
	case "standard":
		j.quality = "medium"
	case "xhigh", "max":
		// Only the native 2.6 engines draw above high.
		if engine, _ := codexImageEngine(j.model); !strings.HasPrefix(engine, "gpt-image-2.6") {
			j.quality = "high"
		}
	default:
		// A tier such as 2k sent as quality, as some clients do.
		if j.resolution == "" && provider.ImageTierPixels(j.quality) > 0 {
			j.resolution = j.quality
		}
		j.quality = ""
	}
	if _, native := codexImageEngine(j.model); native && j.outputFormat == "gif" {
		return j
	}
	if strings.Contains(j.size, ":") && j.aspectRatio == "" {
		j.aspectRatio, j.size = j.size, ""
	}
	if j.size != "" && j.size != "auto" && !validImageSize(j.size) {
		w, h := provider.ImagePair(j.size)
		j.size = sizeFor(w, h, int(max(w, h)))
	}
	if (j.size == "" || j.size == "auto") && j.aspectRatio != "" && j.aspectRatio != "auto" {
		w, h := provider.ImagePair(j.aspectRatio)
		long := provider.ImageTierPixels(j.resolution)
		if long == 0 {
			long = 1024
		}
		if size := sizeFor(w, h, long); size != "" {
			j.size = size
		}
	}
	if j.outputFormat == "jpg" {
		j.outputFormat = "jpeg"
	}
	if !slices.Contains([]string{"", "png", "jpeg", "webp", "gif", "svg"}, j.outputFormat) {
		j.outputFormat = ""
	}
	if !slices.Contains([]string{"", "auto", "transparent", "opaque"}, j.background) || j.background == "transparent" && j.outputFormat == "jpeg" {
		j.background = ""
	}
	return j
}

// sizeFor is the w:h shape with the given long side, kept within the
// 256–4096 range the Images API takes; "" without a shape.
func sizeFor(w, h float64, long int) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	long = min(max(long, 256), 4096)
	short := max(int(math.Round(float64(long)*min(w, h)/max(w, h)/16))*16, 256)
	if w >= h {
		return fmt.Sprintf("%dx%d", long, short)
	}
	return fmt.Sprintf("%dx%d", short, long)
}

func validImageSize(size string) bool {
	if size == "" || size == "auto" {
		return true
	}
	var w, h int
	_, err := fmt.Sscanf(size, "%dx%d", &w, &h)
	return err == nil && fmt.Sprintf("%dx%d", w, h) == size && w >= 256 && h >= 256 && w <= 4096 && h <= 4096
}

// images submits one batch, then archives only the results received.
// A failure before submission is a Response so the gateway may fail over;
// after submission it is an error so the gateway never resubmits.
func (a *Adapter) images(ctx context.Context, credential account.Credential, job imageJob) (*provider.Response, error) {
	job = job.adapted()
	if err := a.ValidateImageRequest(job.options()); err != nil {
		return errorResponse("", http.StatusBadRequest, "invalid_request", err.Error()), nil
	}
	model := "auto"
	if job.outputFormat != "svg" {
		var err error
		model, err = a.resolveImageModel(ctx, credential, job.model)
		if err != nil {
			return failureResponse("", err)
		}
	}
	if a.assets == nil {
		return nil, provider.NewMediaPostProcessingError(provider.MediaPostProcessingStorage, errors.New("image storage is not configured"))
	}
	if job.count == 0 {
		job.count = 1
	}
	if job.responseFormat == "" {
		job.responseFormat = "b64_json"
	}
	c, err := a.decrypt(credential)
	if err != nil {
		return nil, err
	}
	ctx = a.WithImageJobScope(ctx)
	if job.streaming {
		return a.streamImages(ctx, credential, c, job, model)
	}
	outputs, submitted, err := a.generateImages(ctx, credential, c, job, model, nil)
	if err != nil {
		return imageFailure(err, submitted)
	}
	data, err := json.Marshal(a.imageBody(job, outputs))
	if err != nil {
		return nil, err
	}
	response := jsonResponse(http.StatusOK, data)
	response.QuotaUnits = len(outputs)
	return response, nil
}

func imageFailure(err error, submitted bool) (*provider.Response, error) {
	var upstream *upstreamError
	if submitted || (errors.As(err, &upstream) && upstream.Status >= 500) {
		return nil, err
	}
	response, failure := failureResponse("", err)
	if response != nil && response.StatusCode == http.StatusTooManyRequests && upstream != nil && upstream.QuotaExhausted && strings.HasPrefix(upstream.Endpoint, "/backend-api/codex/images/") {
		response.RateLimit = &provider.RateLimitMetadata{Scope: provider.RateLimitScopeQuota, RetryAfter: upstream.RetryAfterDuration()}
	}
	return response, failure
}

func (a *Adapter) streamImages(ctx context.Context, credential account.Credential, c credentials, job imageJob, model string) (*provider.Response, error) {
	reader, writer := io.Pipe()
	out := &sseWriter{w: writer}
	runCtx, cancel := context.WithCancel(ctx)
	started := make(chan error, 1)
	event := "image_generation.completed"
	if job.edit {
		event = "image_edit.completed"
	}
	go func() {
		defer cancel()
		defer writer.Close()
		var stopKeepAlive func()
		outputs, _, err := a.generateImages(runCtx, credential, c, job, model, func() {
			if stopKeepAlive == nil {
				started <- nil
				stopKeepAlive = out.keepAlive(imageKeepAlive)
			}
		})
		for _, output := range outputs {
			if err = out.send(event, a.imageEvent(job, event, output)); err != nil {
				break
			}
		}
		if stopKeepAlive == nil {
			started <- err
			return
		}
		stopKeepAlive()
		if err != nil && runCtx.Err() == nil {
			// Once SSE starts the gateway no longer receives an adapter error.
			var stage *provider.ImageStageError
			if errors.As(err, &stage) {
				a.log().WarnContext(ctx, "chatgpt_image_stage_failed", "provider", account.ProviderChatGPT, "account_id", credential.ID, "request_id", requestmeta.RequestID(ctx), "stage", stage.Stage, "duration_ms", stage.DurationMS, "error", err)
			}
			code, message := publicFailure(err)
			_ = out.send("error", map[string]any{"type": "error", "error": map[string]any{"type": "server_error", "code": code, "message": message, "param": nil}})
		}
	}()
	if err := <-started; err != nil {
		return imageFailure(err, false)
	}
	header := http.Header{"Content-Type": {"text/event-stream"}, "Cache-Control": {"no-cache"}}
	return &provider.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: header, Body: &streamBody{PipeReader: reader, cancel: cancel}, QuotaUnits: job.count}, nil
}

// generateImages draws a batch. Uploads made before a retried egress failure
// are reused; the generation request itself is sent at most once. onAccepted
// starts downstream keepalives only after the upstream acknowledges the draw.
func (a *Adapter) generateImages(ctx context.Context, credential account.Credential, c credentials, job imageJob, model string, onAccepted func()) ([]imageOutput, bool, error) {
	if job.outputFormat == "svg" {
		output, sent, err := a.generateSVG(ctx, credential, c, job)
		if err != nil {
			return nil, sent, err
		}
		return []imageOutput{output}, sent, nil
	}
	if _, ok := codexImageEngine(job.model); ok {
		return a.generateCodexImages(ctx, credential, c, job, model, onAccepted)
	}
	var inputs []OpenAIImageInput
	var mask *OpenAIImageInput
	prepared := false
	uploads := map[int]openAIImageReference{}
	var outputs []imageOutput
	accepted := false
	accept := func() {
		if !accepted {
			accepted = true
			if onAccepted != nil {
				onAccepted()
			}
		}
	}
	sent, err := a.attempt(ctx, credential, nil, func(ctx context.Context) error {
		var err error
		if !prepared {
			if inputs, mask, err = a.prepareImage(ctx, job); err != nil {
				return err
			}
			prepared = true
		}
		w, err := wire(ctx, c)
		if err != nil {
			return err
		}
		ctx = withConversationObserver(a.image.withTimezone(ctx, w), func(string) error { accept(); return nil })
		started := time.Now()
		id, files, err := a.submitDrawing(ctx, credential.ID, w, job, model, inputs, mask, uploads)
		if err != nil {
			return imageStageFailure("submit", started, err)
		}
		accept()
		// The generation is sent and costs quota: finish it even if the client
		// went away, so the image still lands in the gallery.
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.image.RequestTimeout)
		defer cancel()
		started = time.Now()
		files, err = a.image.pollImageBatch(finishCtx, w, id, files, job.count)
		if err == nil {
			outputs, err = a.archiveBatch(finishCtx, job, len(files), func(i int) (downloadedImage, error) {
				return a.image.downloadImageRef(finishCtx, w, id, files[i])
			})
		}
		if errors.Is(err, provider.ErrImageBackgroundMismatch) {
			return imageStageFailure("validation", started, err)
		}
		return imageStageFailure("result", started, err)
	})
	if err != nil {
		if !accepted && imageSubmissionRejected(err) {
			sent = false
		}
		return nil, sent, err
	}
	return outputs, true, nil
}

// archiveImage applies the requested output format and background, then
// stores the image.
func (a *Adapter) archiveImage(ctx context.Context, job imageJob, download downloadedImage) (imageOutput, error) {
	raw, _, err := (ImageOutputOptions{OutputFormat: job.outputFormat, Background: job.background}).applyDecoded(download)
	if err != nil {
		reportRejectedBackground(ctx, download, err)
		return imageOutput{}, provider.NewMediaPostProcessingError(provider.MediaPostProcessingValidation, err)
	}
	asset, err := a.assets.SaveImage(context.WithoutCancel(ctx), raw)
	if err != nil {
		return imageOutput{}, provider.NewMediaPostProcessingError(provider.MediaPostProcessingStorage, err)
	}
	output := imageOutput{data: raw, asset: asset}
	if config, _, err := image.DecodeConfig(bytes.NewReader(raw)); err == nil {
		output.width, output.height = config.Width, config.Height
	}
	return output, nil
}

type preparedImageKey struct{}

// preparedImage holds the inputs and mask loaded for the images of one request
// or job, so later images neither fetch nor decode them again.
type preparedImage struct {
	mu     sync.Mutex
	done   bool
	inputs []OpenAIImageInput
	mask   *OpenAIImageInput
}

// WithImageJobScope makes the images drawn under ctx (one job) load their
// inputs and mask once.
func (a *Adapter) WithImageJobScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, preparedImageKey{}, &preparedImage{})
}

// forgetPreparedImage drops a job's cached inputs once the upstream accepted
// it, so they are not held while the job polls; a resubmission reloads them.
func forgetPreparedImage(ctx context.Context) {
	if scope, _ := ctx.Value(preparedImageKey{}).(*preparedImage); scope != nil {
		scope.mu.Lock()
		scope.inputs, scope.mask, scope.done = nil, nil, false
		scope.mu.Unlock()
	}
}

// prepareImage loads the inputs and converts the mask before anything is sent.
func (a *Adapter) prepareImage(ctx context.Context, job imageJob) ([]OpenAIImageInput, *OpenAIImageInput, error) {
	scope, _ := ctx.Value(preparedImageKey{}).(*preparedImage)
	if scope == nil {
		scope = &preparedImage{}
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if scope.done {
		return scope.inputs, scope.mask, nil
	}
	var inputs []OpenAIImageInput
	for _, value := range job.inputs {
		input, err := a.loadInput(ctx, value)
		if err != nil {
			return nil, nil, err
		}
		inputs = append(inputs, input)
	}
	var mask *OpenAIImageInput
	if job.mask != "" {
		b, err := a.loadInput(ctx, job.mask)
		if err != nil {
			return nil, nil, err
		}
		selection, err := ParseImageMask(b.Data, inputs)
		if err != nil {
			return nil, nil, invalidRequest(err.Error())
		}
		mask = &OpenAIImageInput{Name: "mask.png", MIME: "image/png", Data: selection.png}
	}
	scope.inputs, scope.mask, scope.done = inputs, mask, true
	return inputs, mask, nil
}

// submitDrawing uploads the inputs and submits the image conversation; it
// returns the conversation ID and any image references the stream carried.
func (a *Adapter) submitDrawing(ctx context.Context, accountID uint64, w wireAccount, job imageJob, model string, inputs []OpenAIImageInput, mask *OpenAIImageInput, uploads map[int]openAIImageReference) (string, []string, error) {
	upload := func(key int, input OpenAIImageInput) (openAIImageReference, error) {
		if ref, ok := uploads[key]; ok {
			return ref, nil
		}
		index := key
		if key < 0 {
			index = len(inputs)
		}
		ref, err := a.image.uploadInputWithPurpose(ctx, w, input, index+1, key < 0)
		if err == nil {
			uploads[key] = ref
		}
		return ref, err
	}
	var refs, masks []openAIImageReference
	for index, input := range inputs {
		ref, err := upload(index, input)
		if err != nil {
			return "", nil, err
		}
		refs = append(refs, ref)
	}
	if mask != nil {
		ref, err := upload(-1, *mask)
		if err != nil {
			return "", nil, err
		}
		masks = append(masks, ref)
	}
	scripts, build, err := a.image.bootstrap(ctx, w)
	if err != nil {
		return "", nil, err
	}
	prompt := job.prompt + (ImageOutputOptions{OutputFormat: job.outputFormat, Background: job.background, Size: job.size, AspectRatio: job.aspectRatio, Resolution: job.resolution, Complexity: job.complexity, FrameCount: job.frameCount, FrameDurationMS: job.frameDurationMS}).promptSuffix()
	if job.count > 1 {
		prompt += fmt.Sprintf("\nGenerate exactly %d separate image files, one variation per file. Do not combine them into a collage, grid, or contact sheet.", job.count)
	}
	// Only a missing token with no reported rejection is retryable here.
	// Reuse uploads, renew requirements, and never repeat start.
	var requirements openAIRequirements
	var conduit string
	for attempt := 0; ; attempt++ {
		requirements, err = a.image.chatRequirements(ctx, w, scripts, build)
		if err != nil {
			return "", nil, err
		}
		conduit, err = a.image.prepare(ctx, w, requirements, prompt, model)
		if err == nil {
			break
		}
		if attempt != 0 || !errors.Is(err, errMissingConduit) {
			return "", nil, err
		}
		// Use the second preparation to try an alternative already enabled
		// for this Web alias. Never change a forced model or retry start.
		model = a.retryImageModel(accountID, job.model, model)
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	quality := job.quality
	if quality == "" {
		quality = "auto"
	}
	id, files, err := a.image.start(ctx, w, requirements, conduit, prompt, model, job.size, quality, refs, masks...)
	if err != nil {
		return "", nil, err
	}
	if id == "" {
		return "", nil, errors.New("upstream submission has no recoverable conversation ID")
	}
	return id, files, nil
}

var errBatchEnd = errors.New("end of image batch")

// Keep successful siblings even if another file was corrupt or unavailable.
// Never draw replacements for an accepted request.
func (a *Adapter) archiveBatch(ctx context.Context, job imageJob, count int, load func(int) (downloadedImage, error)) ([]imageOutput, error) {
	var firstErr error
	var outputs []imageOutput
	for i := 0; i < count && len(outputs) < job.count; i++ {
		download, err := load(i)
		if err == errBatchEnd {
			break
		}
		if err == nil {
			var result imageOutput
			result, err = a.archiveImage(ctx, job, download)
			if err == nil {
				if job.responseFormat == "url" {
					result.data = nil
				}
				outputs = append(outputs, result)
			}
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if len(outputs) > 0 {
		return outputs, nil
	}
	if firstErr == nil {
		firstErr = errors.New("no generated images")
	}
	if !provider.IsMediaPostProcessingError(firstErr) {
		firstErr = provider.NewMediaPostProcessingError(provider.MediaPostProcessingDownload, firstErr)
	}
	return nil, firstErr
}

var _ provider.AsyncImageAdapter = (*Adapter)(nil)

func asyncImageJob(request provider.ImageJobRequest) imageJob {
	return imageJob{
		model: request.Model, edit: len(request.ImageURLs) > 0, prompt: request.Prompt, count: max(1, request.Count), size: request.Size, quality: request.Quality,
		complexity: request.Complexity, frameCount: request.FrameCount, frameDurationMS: request.FrameDurationMS, outputFormat: request.OutputFormat, background: request.Background, inputs: request.ImageURLs, mask: request.MaskURL,
	}.adapted()
}

// SubmitImage runs the sync path's steps up to the generation request for a
// durable image job. A request the upstream refused with a 4xx before it
// started generating is reported unsubmitted, so another account may retry.
func (a *Adapter) SubmitImage(ctx context.Context, request provider.ImageJobRequest, save func(provider.ImageCheckpoint) error) (provider.ImageCheckpoint, error) {
	var cp provider.ImageCheckpoint
	if _, ok := codexImageEngine(request.Model); ok {
		// The Codex Images API answers with the image itself; there is no
		// upstream job to resume.
		return cp, invalidRequest("Codex image models do not support image jobs; use the Images API")
	}
	job := asyncImageJob(request)
	if err := a.ValidateImageRequest(job.options()); err != nil {
		return cp, err
	}
	model, err := a.resolveImageModel(ctx, request.Credential, job.model)
	if err != nil {
		return cp, err
	}
	c, err := a.decrypt(request.Credential)
	if err != nil {
		return cp, err
	}
	if len(request.ImageURLs) > 0 || request.MaskURL != "" {
		// The decoded inputs live only while this submission uploads them.
		release, err := provider.HoldInputs(ctx)
		if err != nil {
			return cp, err
		}
		defer release()
		defer func() {
			if cp.UpstreamID != "" {
				forgetPreparedImage(ctx)
			}
		}()
	}
	var inputs []OpenAIImageInput
	var mask *OpenAIImageInput
	prepared := false
	uploads := map[int]openAIImageReference{}
	_, err = a.attempt(ctx, request.Credential, func() error {
		next := provider.ImageCheckpoint{Submitted: true}
		if err := save(next); err != nil {
			return err
		}
		cp = next
		return nil
	}, func(ctx context.Context) error {
		var err error
		if !prepared {
			if inputs, mask, err = a.prepareImage(ctx, job); err != nil {
				return err
			}
			prepared = true
		}
		w, err := wire(ctx, c)
		if err != nil {
			return err
		}
		ctx = withConversationObserver(a.image.withTimezone(ctx, w), func(id string) error {
			cp.UpstreamID = id
			return save(cp)
		})
		id, files, err := a.submitDrawing(ctx, request.Credential.ID, w, job, model, inputs, mask, uploads)
		if err == nil {
			cp.UpstreamID, cp.Outputs = id, files
		}
		return err
	})
	var upstream *upstreamError
	var terminal *imageTerminalError
	if err != nil && cp.UpstreamID == "" && errors.As(err, &upstream) && (!errors.As(err, &terminal) || terminal.retryable) && upstream.Status >= 400 && upstream.Status < 500 {
		cp.Submitted = false
	}
	return cp, err
}

// PollImage waits for the submitted conversation to produce its image.
func (a *Adapter) PollImage(ctx context.Context, request provider.ImageJobRequest, cp provider.ImageCheckpoint) (provider.ImageCheckpoint, error) {
	if len(cp.Outputs) >= max(1, request.Count) {
		return cp, nil
	}
	if cp.UpstreamID == "" {
		return cp, errors.New("image checkpoint has no conversation ID")
	}
	c, err := a.decrypt(request.Credential)
	if err != nil {
		return cp, err
	}
	_, err = a.attempt(ctx, request.Credential, nil, func(ctx context.Context) error {
		w, err := wire(ctx, c)
		if err != nil {
			return err
		}
		cp.Outputs, err = a.image.pollImageBatch(ctx, w, cp.UpstreamID, cp.Outputs, max(1, request.Count))
		return err
	})
	return cp, err
}

// FetchImage receives the checkpoint scoped to one output by the worker.
func (a *Adapter) FetchImage(ctx context.Context, request provider.ImageJobRequest, cp provider.ImageCheckpoint) ([]byte, error) {
	if len(cp.Outputs) == 0 {
		return nil, errors.New("image checkpoint has no output")
	}
	c, err := a.decrypt(request.Credential)
	if err != nil {
		return nil, err
	}
	var download downloadedImage
	_, err = a.attempt(ctx, request.Credential, nil, func(ctx context.Context) error {
		w, err := wire(ctx, c)
		if err != nil {
			return err
		}
		download, err = a.image.downloadImageRef(ctx, w, cp.UpstreamID, cp.Outputs[0])
		return err
	})
	if err != nil {
		return nil, err
	}
	raw, _, err := (ImageOutputOptions{OutputFormat: request.OutputFormat, Background: request.Background}).applyDecoded(download)
	reportRejectedBackground(ctx, download, err)
	return raw, err
}

func reportRejectedBackground(ctx context.Context, d downloadedImage, err error) {
	if !errors.Is(err, provider.ErrImageBackgroundMismatch) {
		return
	}
	if rejected := media.ImageOutputsFrom(ctx).Rejected; rejected != nil {
		rejected(ctx, d.raw)
	}
}

// ImageUsage estimates official usage for images delivered by a job.
func (a *Adapter) ImageUsage(prompt string, inputImages int, quality string, outputs []image.Point) map[string]any {
	return a.usage(prompt, inputImages, "", quality, outputs)
}

func (a *Adapter) imageItem(job imageJob, output imageOutput) map[string]any {
	if job.responseFormat == "url" {
		return map[string]any{"url": a.assets.PublicImageURL(output.asset.ID)}
	}
	return map[string]any{"b64_json": output.data}
}

// imageBody renders the OpenAI Images response.
func (a *Adapter) imageBody(job imageJob, outputs []imageOutput) map[string]any {
	data := make([]any, 0, len(outputs))
	for _, output := range outputs {
		data = append(data, a.imageItem(job, output))
	}
	body := job.described(outputs[0])
	body["created"], body["data"], body["usage"] = time.Now().Unix(), data, a.imageUsage(job, outputs)
	return body
}

func (a *Adapter) imageEvent(job imageJob, event string, output imageOutput) map[string]any {
	body := job.described(output)
	for key, value := range a.imageItem(job, output) {
		body[key] = value
	}
	body["type"], body["created_at"], body["usage"] = event, time.Now().Unix(), a.imageUsage(job, []imageOutput{output})
	return body
}

// described reports the stored size and the effective output options.
func (j imageJob) described(output imageOutput) map[string]any {
	size, quality, format, background := j.size, j.quality, j.outputFormat, j.background
	if output.width > 0 && output.height > 0 {
		size = fmt.Sprintf("%dx%d", output.width, output.height)
	}
	if quality == "" {
		quality = "auto"
	}
	if format == "" {
		format = "png"
	}
	if background == "" {
		background = "auto"
	}
	return map[string]any{"size": size, "quality": quality, "output_format": format, "background": background}
}

// imageUsage estimates official usage, which the upstream does not report:
// the prompt plus a fixed estimate per input image, and the gpt-image patch
// formula on the stored output sizes.
func (a *Adapter) imageUsage(job imageJob, outputs []imageOutput) map[string]any {
	sizes := make([]image.Point, 0, len(outputs))
	for _, item := range outputs {
		sizes = append(sizes, image.Pt(item.width, item.height))
	}
	return a.usage(job.prompt, len(job.inputs), job.size, job.quality, sizes)
}

func (a *Adapter) usage(prompt string, inputImages int, size, quality string, outputs []image.Point) map[string]any {
	text, _ := countTokens(prompt)
	images := int64(inputImages) * int64(a.config().VisionTokens)
	var output int64
	for _, item := range outputs {
		output += outputImageTokens(item.X, item.Y, size, quality)
	}
	input := text + images
	return map[string]any{
		"input_tokens": input, "output_tokens": output, "total_tokens": input + output,
		"input_tokens_details":  map[string]any{"text_tokens": text, "image_tokens": images, "cached_tokens": 0},
		"output_tokens_details": map[string]any{"text_tokens": 0, "image_tokens": output, "reasoning_tokens": 0},
	}
}

// outputImageTokens: ceil(w/32)*ceil(h/32) patches, times 17/64 for low,
// 65/16 for high and 33/32 otherwise; unknown sizes count as 1024x1024.
func outputImageTokens(w, h int, size, quality string) int64 {
	if w <= 0 || h <= 0 {
		w, h = 1024, 1024
		_, _ = fmt.Sscanf(size, "%dx%d", &w, &h)
	}
	p := int64(max(w, 0)+31) / 32 * (int64(max(h, 0)+31) / 32)
	switch quality {
	case "low":
		return (p*17 + 63) / 64
	case "high", "xhigh", "max": // no published factor above high
		return (p*65 + 15) / 16
	}
	return (p*33 + 31) / 32
}

// sseWriter serializes events and keep-alive comments onto one stream.
type sseWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *sseWriter) write(frame string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := io.WriteString(s.w, frame)
	return err
}

func (s *sseWriter) send(event string, value any) error {
	// Keep the frame atomic with respect to keep-alives without copying the
	// full encoded image into a second string.
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := io.WriteString(s.w, "event: "+event+"\ndata: "); err != nil {
		return err
	}
	if err := json.NewEncoder(s.w).Encode(value); err != nil {
		return err
	}
	_, err := io.WriteString(s.w, "\n")
	return err
}

// keepAlive writes SSE comments until stopped, so idle proxies keep the stream open.
func (s *sseWriter) keepAlive(every time.Duration) func() {
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if s.write(": keep-alive\n\n") != nil {
					return
				}
			}
		}
	}()
	return func() { close(done); <-finished }
}

func imageStageFailure(stage string, started time.Time, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errMissingConduit) {
		stage = "prepare"
	}
	return &provider.ImageStageError{Stage: stage, DurationMS: time.Since(started).Milliseconds(), Cause: err}
}
