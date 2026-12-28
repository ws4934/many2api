package media

import (
	"slices"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/audit"
	"github.com/chenyme/grok2api/backend/internal/pkg/requestparams"
)

type Status string

const (
	StatusQueued     Status = "queued"
	StatusInProgress Status = "in_progress"
	StatusCompleted  Status = "completed"
	StatusFailed     Status = "failed"
	StatusCanceled   Status = "canceled"
	// StatusUncertain means a request was sent upstream but no upstream ID was
	// recorded, so it can neither be resumed nor safely resubmitted.
	StatusUncertain Status = "uncertain"
)

// Terminal reports whether no worker will touch the job again.
func (s Status) Terminal() bool {
	return s != StatusQueued && s != StatusInProgress
}

// Kind separates the job executors.
type Kind string

const (
	KindVideo Kind = "video"
	KindImage Kind = "image"
)

// MaxInputJSONBytes is the persisted media_jobs.input_json ceiling (32 MiB).
// Keep the relational CHECK constraint and gateway encode guard aligned with this value.
const MaxInputJSONBytes = 32 << 20

// MaxImageJobInputs is a persistence safety ceiling, not a provider capability.
// Each provider normalizes its native reference budget before inputs are staged.
const MaxImageJobInputs = 20

// MaxVideoReferenceImages admits the largest supported video reference set.
const MaxVideoReferenceImages = 14

const MaxVideoKeyframes = 4

// MaxVideoInputImages includes references, first/last frames and interior pins.
const MaxVideoInputImages = MaxVideoReferenceImages + 2 + MaxVideoKeyframes

// VideoKeyframe pins an image at a time inside a generated clip. ImageURL can
// be an HTTPS/data URL or a staged input reference, like the endpoint frames.
type VideoKeyframe struct {
	ImageURL         string  `json:"image_url"`
	TimestampSeconds float64 `json:"timestamp_s"`
}

// MaxReferenceVideos is the maximum number of reference videos accepted for a video job.
const MaxReferenceVideos = 10

// MaxInputAssetBytes limits each temporary image or video input to 20 MiB.
const MaxInputAssetBytes = 20 << 20

// VideoOperation is the job operation; image jobs use generate and edit.
type VideoOperation string

const (
	VideoOperationGenerate VideoOperation = "generate"
	VideoOperationEdit     VideoOperation = "edit"
	VideoOperationExtend   VideoOperation = "extend"
)

// ImageResults keeps delivery counts even when an archived file expires.
type ImageResults struct {
	Requested int      `json:"requested"`
	Delivered int      `json:"delivered"`
	AssetIDs  []string `json:"asset_ids,omitempty"`
}

// ImageScheduling describes the last saturated pool in the request's scope.
// WaitMS is cumulative across pre-submission retries, never generation time.
type ImageScheduling struct {
	WaitMS       int64 `json:"waitMs"`
	Busy         int   `json:"busy"`
	Cooling      int   `json:"cooling"`
	QuotaBlocked int   `json:"quotaBlocked"`
}

// ImageBatch stores the output cursor for crash recovery. QuoteTicks[n-1]
// is the submission-time quote for n delivered images, including edit inputs.
type ImageBatch struct {
	ImageResults
	Limit      int     `json:"limit,omitempty"`
	Next       int     `json:"next,omitempty"`
	QuoteTicks []int64 `json:"quote_ticks,omitempty"`
}

func (p JobParams) ImageResults() *ImageResults {
	if p.ImageBatch != nil {
		return &p.ImageBatch.ImageResults
	}
	return p.SyncImage
}
func (p JobParams) ImageCount() int {
	if p.ImageBatch != nil {
		return max(1, p.ImageBatch.Requested)
	}
	return 1
}

func (j Job) ImageAssetIDs() []string {
	if result := j.Params.ImageResults(); result != nil {
		return result.AssetIDs
	}
	if j.ResultAssetID != "" {
		return []string{j.ResultAssetID}
	}
	return nil
}

// JobParams groups execution options and image output metadata.
type JobParams struct {
	RejectedImageID string           `json:"rejected_image_id,omitempty"`
	ImageBatch      *ImageBatch      `json:"image_batch,omitempty"`
	ImageScheduling *ImageScheduling `json:"image_scheduling,omitempty"`
	SyncImage       *ImageResults    `json:"sync_image,omitempty"`
	// Empty on existing xAI jobs. Polling must retain the creation dialect after restart.
	VideoProtocol string `json:"video_protocol,omitempty"`
	VideoPath     string `json:"video_path,omitempty"`

	Complexity      string `json:"complexity,omitempty"`
	FrameCount      *int   `json:"frame_count,omitempty"`
	FrameDurationMS *int   `json:"frame_duration_ms,omitempty"`

	// PinnedAccountID is set only by administrator creative-console requests.
	// Persist it so a queued/recovered job never switches to another account.
	PinnedAccountID uint64 `json:"pinned_account_id,omitempty"`
	OutputFormat    string `json:"output_format,omitempty"`
	Background      string `json:"background,omitempty"`
	// ResponseModel and ResponseBackground echo the Responses request that created the job.
	ResponseModel      string `json:"response_model,omitempty"`
	ResponseBackground bool   `json:"response_background,omitempty"`
}

// Transfer records the most recent delivery attempt. Only the worker owning
// the job may publish these counters. The upstream URL stays server-side.
type Transfer struct {
	Phase           string
	DownloadAttempt int
	DownloadBytes   int64
	DownloadTotal   int64
}

// VideoResultTimeout ends a video the upstream accepted but has not delivered.
const VideoResultTimeout = "result_timeout"

// LateVideoCodes are failures after which an accepted Muse thread can still
// receive its file: the wait ended, not necessarily the generation.
var LateVideoCodes = []string{VideoResultTimeout, "generation_failed"}

func (j Job) CanRetryDownload() bool {
	late := j.Provider == "muse" && j.Submitted && slices.Contains(LateVideoCodes, j.ErrorCode)
	return j.Kind == KindVideo && j.Status == StatusFailed && (j.ErrorCode == "download_failed" || late) && (j.UpstreamURL != "" || j.Submitted && j.Checkpoint != "" && j.Checkpoint != "{}") && j.AccountID != 0 && !j.UsagePending()
}

// Job 表示异步媒体任务或同步图片请求的终态记录。
type Job struct {
	Transfer
	ResultMissing     bool
	ID                string
	Kind              Kind
	RequestID         string
	ClientKeyID       uint64
	ClientKeyName     string
	ClientIP          string
	AccountID         uint64
	AccountName       string
	EgressNodeID      *uint64
	EgressNodeName    string
	EgressScope       string
	EgressMode        string
	Provider          string
	Model             string
	ModelRouteID      uint64
	UpstreamModel     string
	Operation         VideoOperation
	Prompt            string
	Seconds           int
	Size              string
	Quality           string
	Status            Status
	Progress          int
	InputJSON         string
	InputImageCount   int
	RequestParameters *requestparams.Parameters
	UpstreamURL       string
	// ProgressStartedAt anchors display estimates for the current video generation.
	// A fresh attempt resets it; resuming an accepted task preserves it.
	ProgressStartedAt *time.Time

	// ResultAssetID is the job's result in local media storage: the video, or
	// the image once delivered.
	ResultAssetID string
	// Checkpoint is provider-owned JSON of the upstream task in flight, saved before
	// and after irreversible upstream sends so recovery resumes instead of resubmitting.
	Checkpoint string
	// Submitted marks that the task in flight may have reached the upstream.
	Submitted bool
	Params    JobParams
	// IdempotencyKey and PayloadHash deduplicate client retries per client key.
	IdempotencyKey string
	PayloadHash    string
	// Price is the quote reserved at submission for the whole job; settlement
	// bills from it. Nil on jobs created before price snapshots.
	Price *audit.PricingResult
	// Generation counts claims; fenced writes require the current one.
	Generation      int
	ContentType     string
	ErrorCode       string
	ErrorMessage    string
	LeaseUntil      *time.Time
	ClaimToken      string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	CompletedAt     *time.Time
	UsageRecordedAt *time.Time

	// ResumeGeneration is the generation the latest administrator resume of an
	// job started from (0: never resumed).
	ResumeGeneration int
}

// UsagePending keeps terminal jobs available for durable audit settlement.
// A canceled video was never submitted and has no billable outcome.
func (j Job) UsagePending() bool {
	return j.Status.Terminal() && j.UsageRecordedAt == nil && !(j.Status == StatusCanceled && j.Kind != KindImage)
}
