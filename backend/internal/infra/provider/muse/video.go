package muse

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/pkg/mediafile"
)

// videoCheckpoint records the side chat of a sent video prompt, so a restart
// waits in that thread instead of spending usage on a second video.
type videoCheckpoint struct {
	Thread       string   `json:"thread,omitempty"`
	Submitting   bool     `json:"submitting,omitempty"`
	InputDigests []string `json:"input_digests,omitempty"`
}

// Muse Video 2 is selected by the web agent for both public IDs.
var museVideoRatios = []string{"21:9", "16:9", "4:3", "1:1", "3:4", "9:16"}

func (a *Adapter) NormalizeVideoRequest(options provider.VideoRequestOptions) (provider.VideoRequestOptions, error) {
	options.AspectRatio = cmp.Or(provider.ClosestImageRatio(options.AspectRatio, museVideoRatios), "16:9")
	options.Resolution = "720p"
	options.Duration = min(max(cmp.Or(options.Duration, 6), 4), 30)
	options.ReferenceAudios = 0 // Grok voice IDs are not audio files.
	// Keep legacy truncation for images alone. Never silently drop a numbered
	// attachment in a mixed prompt, including the edit/extension source.
	if options.Operation == provider.VideoOperationGenerate && options.ReferenceVideos == 0 && options.AudioFiles == 0 && options.ReferenceFiles == 0 {
		limit := maxInputAttachments
		if options.HasImage {
			limit--
		}
		options.ReferenceImages = min(options.ReferenceImages, limit)
	}
	return options, nil
}

func (a *Adapter) ValidateVideoRequest(options provider.VideoRequestOptions) error {
	count := options.ReferenceImages + options.ReferenceVideos + options.AudioFiles + options.ReferenceFiles
	switch options.Operation {
	case provider.VideoOperationGenerate:
		if options.HasImage {
			count++
		}
	case provider.VideoOperationEdit, provider.VideoOperationExtend:
		if options.HasImage {
			return fmt.Errorf("%w: 视频编辑或续拍请用 reference_images 而非首帧", provider.ErrVideoParameterInvalid)
		}
		count++ // source video
	default:
		return provider.ErrVideoOperationUnsupported
	}
	if count > maxInputAttachments {
		return fmt.Errorf("%w: Muse 每条消息最多支持 10 个输入附件", provider.ErrVideoParameterInvalid)
	}
	return nil
}

// Number the exact upload order once. Edits must put the base clip first;
// extensions retain image-first ordering and identify the source as @Video1.
func videoReferences(r provider.VideoRequest) []attachmentReference {
	var refs []attachmentReference
	add := func(kind mediaKind, urls ...string) {
		for _, url := range urls {
			refs = append(refs, attachmentReference{Kind: kind, URL: url})
		}
	}
	videos := func() {
		if r.VideoURL != "" {
			add(mediaVideo, r.VideoURL)
		}
		add(mediaVideo, r.ReferenceVideoURLs...)
	}
	if r.Operation == provider.VideoOperationEdit {
		videos()
	}
	if r.ImageURL != "" {
		add(mediaImage, r.ImageURL)
	}
	add(mediaImage, r.ReferenceURLs...)
	if r.Operation != provider.VideoOperationEdit {
		videos()
	}
	add(mediaAudio, r.AudioURLs...)
	return withFiles(refs, r.Files)
}

func (a *Adapter) GenerateVideo(ctx context.Context, request provider.VideoRequest) (provider.VideoResult, error) {
	return a.runVideo(ctx, request)
}

func (a *Adapter) FetchVideoResult(ctx context.Context, c account.Credential, jobID, checkpoint string, progress func(int64, int64)) (provider.VideoResult, error) {
	req := provider.VideoRequest{Credential: c, JobID: jobID, Checkpoint: checkpoint, OnTransfer: progress}
	var cp videoCheckpoint
	if err := req.LoadCheckpoint(&cp, &cp.Thread); err != nil || !threadPath.MatchString(cp.Thread) {
		return provider.VideoResult{}, provider.ErrInvalidVideoSource
	}
	return a.runVideo(ctx, req)
}

func (a *Adapter) runVideo(ctx context.Context, request provider.VideoRequest) (provider.VideoResult, error) {
	var checkpoint videoCheckpoint
	if err := request.LoadCheckpoint(&checkpoint, &checkpoint.Thread); err != nil {
		return provider.VideoResult{}, err
	}
	job := mediaJob{Kind: mediaVideo, OnTransfer: request.OnTransfer, Thread: checkpoint.Thread, InputDigests: checkpoint.InputDigests}
	if request.Progress != nil {
		lastProgress := 0
		job.OnProgress = func(value int) {
			if value > lastProgress {
				lastProgress = value
				request.Progress(value)
			}
		}
	}
	client := a.client()
	sent := false
	if job.Thread == "" {
		if (request.Operation == provider.VideoOperationEdit || request.Operation == provider.VideoOperationExtend) && strings.TrimSpace(request.VideoURL) == "" {
			return provider.VideoResult{}, provider.WrapVideoStage(provider.VideoStagePrepare, 0, badRequest("视频编辑或续拍需要源视频"))
		}
		refs := videoReferences(request)
		var err error
		job.Inputs, err = client.readReferences(ctx, refs)
		if err != nil {
			return provider.VideoResult{}, provider.WrapVideoStage(provider.VideoStagePrepare, 0, err)
		}
		job.Prompt = videoPrompt(request, refs)
		job.InputDigests = inputDigests(job.Inputs)
		markSubmitting := func() error {
			if err := provider.SaveVideoCheckpoint(request, videoCheckpoint{Submitting: true, InputDigests: job.InputDigests}); err != nil {
				return err
			}
			job.Thread, sent = "", false
			return nil
		}
		if request.SaveCheckpoint != nil {
			job.BeforeRetry = markSubmitting
		}
		if err := markSubmitting(); err != nil {
			return provider.VideoResult{}, provider.WrapVideoStage(provider.VideoStagePrepare, 0, err)
		}
		job.OnSent = func() { sent = true }
		job.OnThread = func(path string) error {
			if err := provider.SaveVideoCheckpoint(request, videoCheckpoint{Thread: path, InputDigests: job.InputDigests}); err != nil {
				return err
			}
			job.Thread = path
			return nil
		}
	}
	if store, ok := a.assets.(checkedVideoStore); ok {
		job.storeVideo = streamVideo(store, request.JobID, job)
	}
	var file mediaFile
	err := a.withSession(ctx, request.Credential, func(ctx context.Context, s session) error {
		var err error
		file, err = client.Generate(ctx, s, job)
		return err
	})
	if err != nil {
		err = classify(err)
		var limit *videoQuotaError
		var failure *museError
		rejected := checkpoint.Thread == "" && (errors.Is(err, errPromptRejected) ||
			request.SaveCheckpoint != nil && errors.As(err, &limit) && limit.SafeToResubmit())
		switch {
		case (job.Thread == "" && !sent) || rejected:
			// Nothing was sent or the agent confirmed no output or charge: the
			// job can start over, on another account if the gateway picks one.
			if request.SaveCheckpoint != nil {
				if clearErr := request.SaveCheckpoint(""); clearErr != nil {
					return provider.VideoResult{}, provider.WrapVideoStage(provider.VideoStageSubmitted, 0, errors.Join(err, clearErr))
				}
			}
			return provider.VideoResult{}, provider.WrapVideoStage(provider.VideoStageCreate, 0, err)
		case job.Thread == "" || errors.As(err, &failure) && failure.code == "submission_uncertain":
			// A locally generated thread ID alone does not prove acceptance.
			// Keep the checkpoint and never automatically resend.
			return provider.VideoResult{}, provider.WrapVideoStage(provider.VideoStageSubmitted, 0, err)
		}
		return provider.VideoResult{}, provider.WrapVideoStage(provider.VideoStagePoll, 0, err)
	}
	if file.assetID != "" {
		return provider.VideoResult{AssetID: file.assetID, ContentType: file.MIME, Seconds: file.seconds}, nil
	}
	// Engines returning a byte slice and stores without a staging hook.
	job.reportProgress(90)
	duration, _ := mediafile.VideoDuration(file.Data)
	seconds := outputSeconds(duration)
	contentType := cmp.Or(mediafile.VideoType(file.Data), file.MIME, "video/mp4")
	asset, err := a.assets.SaveVideo(ctx, request.JobID, contentType, bytes.NewReader(file.Data))
	if err != nil {
		return provider.VideoResult{}, provider.NewMediaPostProcessingError(provider.MediaPostProcessingStorage, err)
	}
	return provider.VideoResult{AssetID: asset.ID, ContentType: asset.MIMEType, Seconds: seconds}, nil
}

// Keep unknown or malformed metadata outside the media_jobs.seconds range.
func outputSeconds(duration float64) int {
	if duration > 0 && math.Round(duration) <= 60 {
		return max(1, int(math.Round(duration)))
	}
	return 0
}

type checkedVideoStore interface {
	SaveVideoChecked(context.Context, string, string, io.Reader, func(string, float64) error) (media.Asset, error)
}

var errEchoedVideo = errors.New("muse returned the original attachment")
var errVideoPlaceholder = errors.New("muse viewer has no video yet")

func streamVideo(store checkedVideoStore, jobID string, job mediaJob) videoSink {
	return func(ctx context.Context, header []byte, body io.Reader) (mediaFile, error) {
		mime := mediafile.VideoType(header)
		if mime == "" {
			return mediaFile{}, errVideoPlaceholder
		}
		if r, ok := body.(*blobReader); ok && job.OnTransfer != nil {
			r.report = job.OnTransfer
			r.report(0, int64(r.size))
		}
		var seconds int
		asset, err := store.SaveVideoChecked(ctx, jobID, mime, body, func(digest string, duration float64) error {
			if slices.Contains(job.InputDigests, digest) {
				return errEchoedVideo
			}
			seconds = outputSeconds(duration)
			job.reportProgress(90)
			return ctx.Err()
		})
		if errors.Is(err, errEchoedVideo) {
			return mediaFile{echo: true}, nil
		}
		if err != nil {
			if fatal(ctx, err) || provider.IsMediaPostProcessingError(err) {
				return mediaFile{}, err
			}
			return mediaFile{}, provider.NewMediaPostProcessingError(provider.MediaPostProcessingStorage, err)
		}
		return mediaFile{assetID: asset.ID, MIME: asset.MIMEType, seconds: seconds}, nil
	}
}

// videoPrompt asks for a new video, one that starts from the attached frame,
// or one guided by reference images/videos. Only the explicit ImageURL pins
// a first frame; a reference image must stay a reference when videos accompany it.
func videoPrompt(request provider.VideoRequest, refs []attachmentReference) string {
	shape := map[string]string{"21:9": "21:9 ultra-wide cinematic landscape", "16:9": "16:9 landscape", "9:16": "9:16 portrait", "1:1": "1:1 square", "4:3": "4:3 landscape", "3:4": "3:4 portrait"}[request.AspectRatio]
	specs := " Aspect ratio: " + cmp.Or(shape, "16:9 landscape") + "."
	if request.Duration > 0 {
		specs += fmt.Sprintf(" Duration: %d seconds.", request.Duration)
	}
	lead := "Create a brand-new video from scratch based only on the description below (text to video; do not use earlier images)."
	switch {
	case request.Operation == provider.VideoOperationEdit:
		lead = "Edit @Video1, do not continue it. Follow its action, camera motion and timing except for the requested changes. Use other attachments only as references."
	case request.Operation == provider.VideoOperationExtend:
		lead = "Continue seamlessly from the end of @Video1. Keep characters, scene, lighting and sound consistent. Return only the new continuation, without replaying the source."
	case len(request.ReferenceVideoURLs) > 0 || len(request.AudioURLs) > 0 || len(request.Files) > 0:
		lead = "Create a new video using the files attached to this message as references for the subjects, action, scene and style. Use only these attachments, not earlier media. Do not return an uploaded reference as the result."
		if request.ImageURL != "" {
			lead += " Use the first attached image as the first frame, and the remaining attachments as references."
		}
	case request.ImageURL != "" && len(request.ReferenceURLs) > 0:
		lead = "Create a video that starts from the first image attached to this message as its first frame, uses the other attached images as references for the subjects, scene and style, and follows the description below. Use only the attached images."
	case request.ImageURL != "":
		lead = "Create a video that starts from the image attached to this message as its first frame and follows the description below. Use only the attached image."
	case len(request.ReferenceURLs) > 0:
		lead = "Create a video that uses the images attached to this message as references for the subjects, scene and style and follows the description below. Use only the attached images."
	}
	return lead + specs + " Reply with the video." + referenceLegend(refs) + "\n\n" + request.Prompt
}
