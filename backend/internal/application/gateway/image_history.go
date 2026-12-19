package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/audit"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/pkg/diagnostic"
	"github.com/chenyme/grok2api/backend/internal/pkg/requestmeta"
)

// One request may fan out across accounts, retry before submission, or
// deliver only some outputs. Only the outer response owns the history row.
type imageHistory struct {
	mu       sync.Mutex
	job      media.Job
	accounts []string
	rejected sync.Once
}

func newImageHistory(ctx context.Context, in ImageInput, edit bool) *imageHistory {
	op := media.VideoOperationGenerate
	if edit {
		op = media.VideoOperationEdit
	}
	return &imageHistory{job: media.Job{
		ID:   "imgreq_" + strings.TrimPrefix(newAuditEventID(), "evt_"),
		Kind: media.KindImage, Operation: op, RequestID: in.RequestID,
		ClientKeyID: in.ClientKey.ID, ClientKeyName: in.ClientKey.Name, ClientIP: requestmeta.ClientIP(ctx),
		Prompt: diagnostic.Truncate(strings.ReplaceAll(in.Prompt, "\x00", ""), 100000), CreatedAt: time.Now().UTC(),
		Params: media.JobParams{SyncImage: &media.ImageResults{Requested: max(1, in.Count)}},
	}}
}

func (h *imageHistory) withOutputs(ctx context.Context, s *Service, origin media.Origin) context.Context {
	if h != nil {
		origin.JobID = h.job.ID
		outputs := media.ImageOutputs{Saved: func(id string) {
			h.mu.Lock()
			defer h.mu.Unlock()
			result := h.job.Params.SyncImage
			if len(result.AssetIDs) < result.Requested && !slices.Contains(result.AssetIDs, id) {
				result.AssetIDs = append(result.AssetIDs, id)
			}
		}}
		if s.mediaAssets != nil {
			outputs.Rejected = func(ctx context.Context, data []byte) {
				h.rejected.Do(func() {
					id := s.saveRejectedImage(ctx, origin, data)
					h.mu.Lock()
					h.job.Params.RejectedImageID = id
					h.mu.Unlock()
				})
			}
			outputs.Archive = func(ctx context.Context, data []byte) {
				// A missing preview must not turn an already generated inline
				// response into a failed request or trigger a second drawing.
				if _, err := s.mediaAssets.SaveImage(ctx, data); err != nil {
					s.logger.Warn("image_history_archive_failed", "job_id", origin.JobID, "request_id", origin.RequestID, "error", err)
				}
			}
		}
		ctx = media.WithImageOutputs(ctx, outputs)
	}
	return media.WithOrigin(ctx, origin)
}

// A single rejected frame is retained privately under the existing input
// size/capacity/expiry limits. It must never count as an output.
func (s *Service) saveRejectedImage(ctx context.Context, origin media.Origin, data []byte) string {
	if s.mediaAssets == nil || len(data) == 0 {
		return ""
	}
	origin.Operation = "image_validation"
	origin.Prompt = ""
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizationAuditBudget)
	defer cancel()
	asset, err := s.mediaAssets.SaveInputImage(media.WithOrigin(save, origin), data)
	if err != nil {
		s.logger.Debug("image_diagnostic_unavailable", "request_id", origin.RequestID, "error", err)
		return ""
	}
	return asset.ID
}

// observe runs at the same boundary as each existing audit, not per attempt.
func (h *imageHistory) observe(r audit.Record, options provider.ImageRequestOptions, credential *account.Credential, message string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	j := &h.job
	out := j.Params.SyncImage
	success := auditRequestSucceeded(r.StatusCode, r.ErrorCode) && r.MediaOutputImages > 0
	if out.Delivered == 0 {
		j.Provider, j.ModelRouteID, j.Model, j.UpstreamModel = r.Provider, r.ModelRouteID, r.ModelPublicID, r.ModelUpstreamModel
		j.Size, j.Quality = options.Size, options.Quality
		if j.Size == "" {
			j.Size = strings.TrimSpace(options.Resolution + " " + options.AspectRatio)
		}
		j.Size, j.Quality = diagnostic.Truncate(j.Size, 32), diagnostic.Truncate(j.Quality, 32)
		j.InputImageCount = min(options.InputImages, media.MaxImageJobInputs)
		j.AccountID, j.AccountName = 0, ""
		if credential != nil {
			j.AccountID, j.AccountName = credential.ID, credential.DisplayName()
		}
	}
	out.Delivered += int(r.MediaOutputImages)
	if success {
		j.Status = media.StatusCompleted
	}
	if credential != nil && !slices.Contains(h.accounts, credential.DisplayName()) {
		h.accounts = append(h.accounts, credential.DisplayName())
	}
	if !success && j.ErrorCode == "" {
		j.ErrorCode = diagnostic.Truncate(r.ErrorCode, 100)
		if j.ErrorCode == "" {
			j.ErrorCode = "image_generation_failed"
		}
		if reason := ImageSchedulingMessage(j.ErrorCode); reason != "" {
			j.Phase, message = "scheduling", reason
		} else if message == "" {
			switch {
			case r.ErrorCode == provider.ImageBackgroundMismatch:
				j.Phase, message = "validation", "上游已出图，但图片背景不符合请求，未交付或计费"
			case r.ErrorCode == provider.ImagePrepareUnavailable:
				j.Phase, message = "prepare", "图片会话准备失败，尚未提交生成"
			case r.ErrorCode == "media_postprocessing_failed":
				message = "图片已生成，但下载或保存失败"
			case r.ErrorCode == "request_canceled":
				j.Phase, message = "scheduling", "图片请求在等待账号时已取消"
			case r.StatusCode >= 400:
				var body []byte
				if n := len(r.Attempts); n > 0 {
					last := r.Attempts[n-1]
					if last.UpstreamStatusCode != nil && *last.UpstreamStatusCode == r.StatusCode {
						body = last.ResponseBody
					}
				}
				code, reason := ClassifyUpstreamHTTPError(r.StatusCode, body)
				if j.ErrorCode == "upstream_error" || j.ErrorCode == "image_generation_failed" {
					j.ErrorCode = code
				}
				message = fmt.Sprintf("%s（HTTP %d）", reason, r.StatusCode)
			case r.ErrorCode != "":
				message = "图片响应传输中断"
			default:
				message = "未获得可用图片"
			}
		}
		j.ErrorMessage = diagnostic.Text(message, 512)
	}
}

func (h *imageHistory) attach(s *Service, result *Result, err error) {
	if result == nil {
		h.save(s, err)
		return
	}
	finalize := result.Finalize
	var once sync.Once
	result.Finalize = func(usage Usage, responseID, code string) {
		once.Do(func() {
			finalize(usage, responseID, code)
			h.save(s, nil)
		})
	}
	result.Body = &finalizingBody{ReadCloser: result.Body, finalize: func() {
		result.Finalize(Usage{}, "", "stream_closed")
	}}
}

func (h *imageHistory) save(s *Service, err error) {
	h.mu.Lock()
	j := h.job
	out := *j.Params.SyncImage
	out.AssetIDs = slices.Clone(out.AssetIDs)
	j.Params.SyncImage = &out
	accounts := slices.Clone(h.accounts)
	h.mu.Unlock()
	// Validation and unknown-model rejections are not generation attempts.
	if j.ModelRouteID == 0 {
		return
	}
	if len(accounts) > 1 {
		slices.Sort(accounts)
		j.AccountID, j.AccountName = 0, strings.Join(accounts, ", ")
	}
	if j.Status == media.StatusCompleted {
		j.Progress = 100
		if out.Delivered >= out.Requested {
			j.ErrorCode, j.ErrorMessage = "", ""
		}
	} else {
		j.Status = media.StatusFailed
		var post *provider.MediaPostProcessingError
		if errors.As(err, &post) {
			j.Phase = "downloading"
			if post.Stage == provider.MediaPostProcessingValidation {
				j.Phase = "validation"
			}
			if post.Stage == provider.MediaPostProcessingStorage {
				j.Phase = "archiving"
			}
		} else if failure := ProviderUpstreamFailure(err, j.AccountID, j.AccountName); failure != nil && failure.PublicMessage != "" {
			j.ErrorMessage = diagnostic.Text(failure.PublicMessage, 512)
		} else if message, ok := provider.ErrorPublicMessage(err); ok {
			j.ErrorMessage = diagnostic.Text(message, 512)
		}
	}
	now := time.Now().UTC()
	// Never enqueue or settle the row. The normal Images path exclusively
	// owns billing and audit, even when audit persistence itself fails.
	j.UpdatedAt, j.CompletedAt, j.UsageRecordedAt = now, &now, &now
	ctx, cancel := context.WithTimeout(context.Background(), finalizationAuditBudget)
	defer cancel()
	if err := s.mediaJobs.CreateMediaJob(ctx, j); err != nil {
		s.logger.Error("image_history_write_failed", "request_id", j.RequestID, "job_id", j.ID, "error", err)
	}
}

// ImageSchedulingMessage handles historical rows as well: those stored a
// generic HTTP 503 message even though no image generation had started.
func ImageSchedulingMessage(code string) string {
	switch code {
	case account.MuseImageLimit:
		return "Muse 图片生成额度已用完，请稍后重试"
	case "upstream_saturated":
		return "可用账号均达到并发上限，等待空位超时，请稍后重试"
	case "upstream_cooling":
		return "可用账号正在冷却"
	case "upstream_model_cooling":
		return "可用账号的目标模型正在冷却"
	case "upstream_quota_exhausted":
		return "可用账号额度等待恢复"
	case "upstream_model_unavailable":
		return "当前账号池不支持该模型"
	case "upstream_pinned_account_unavailable":
		return "指定账号不可用"
	case "client_key_account_scope_unavailable":
		return "密钥限定范围内没有可用账号"
	}
	return ""
}
