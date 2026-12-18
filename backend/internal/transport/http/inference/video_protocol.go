package inference

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	mediadomain "github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/gin-gonic/gin"
)

const (
	videoOpenAI = "openai"
	videoMuse   = "muse"
)

// Protocol belongs to the client, not to a provider or a mutable model name.
// A poll without a selector uses the dialect saved with the task.
func videoProtocol(c *gin.Context, fallback string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(c.Query("protocol"))) {
	case "":
		return fallback, true
	case "xai":
		return "", true
	case videoOpenAI:
		return videoOpenAI, true
	case videoMuse:
		return videoMuse, true
	default:
		writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "protocol 只支持 xai、openai 或 muse")
		return "", false
	}
}

func videoFailure(job mediadomain.Job) (string, string) {
	switch job.Status {
	case mediadomain.StatusCanceled:
		return "canceled", "视频任务已取消"
	case mediadomain.StatusUncertain:
		return "submission_uncertain", "无法确认上游提交结果，已停止自动重发，请先核实原任务"
	}
	if job.ErrorCode == "rate_limited" {
		return "rate_limited", "视频额度或请求频率受限，请稍后重试"
	}
	code := job.ErrorCode
	if code == "" {
		code = "generation_failed"
	}
	return code, provider.LocalizePublicErrorMessage(http.StatusBadGateway, code, job.ErrorMessage)
}

// Compatibility clients read a task object on both creation and polling.
// Only gateway URLs may escape; never expose signed upstream links or checkpoints.
func compatibleVideoResponse(job mediadomain.Job, dialect, playback string) gin.H {
	out := gin.H{"object": "video", "id": job.ID, "task_id": job.ID, "request_id": job.ID, "model": job.Model,
		"status": string(job.Status), "progress": job.DisplayProgress(time.Now()), "created_at": job.CreatedAt.Unix(),
		"error": nil, "completed_at": nil, "expires_at": nil, "remixed_from_video_id": nil,
		"prompt": job.Prompt, "seconds": strconv.Itoa(job.Seconds), "size": videoOutputSize(job),
		"aspect_ratio": job.Size, "resolution": job.Quality}
	if dialect == videoMuse {
		out["object"] = "video.task"
		if job.Status == mediadomain.StatusInProgress {
			out["status"] = "processing"
		}
	}
	switch job.Status {
	case mediadomain.StatusCompleted:
		if job.CompletedAt != nil {
			out["completed_at"] = job.CompletedAt.Unix()
		}
		if job.ResultAssetID == "" && job.UpstreamURL == "" {
			out["status"] = "failed"
			out["error"] = gin.H{"code": "output_unavailable", "message": "任务已完成，但视频文件已过期或不可用"}
			break
		}
		out["url"], out["video_url"] = playback, playback
		video := gin.H{"url": playback}
		if job.Seconds > 0 && (job.Operation == "" || job.Operation == mediadomain.VideoOperationGenerate) {
			video["duration"] = job.Seconds
		}
		out["video"] = video
	case mediadomain.StatusCanceled, mediadomain.StatusUncertain, mediadomain.StatusFailed:
		code, message := videoFailure(job)
		out["status"] = "failed"
		out["error"] = gin.H{"code": code, "message": message}
	}
	return out
}

// Size is derived from the effective request, not a claim of decoded dimensions.
func videoOutputSize(job mediadomain.Job) string {
	w, h := provider.ImagePair(job.Size)
	side, err := strconv.Atoi(strings.TrimSuffix(job.Quality, "p"))
	if err != nil || side <= 0 || w <= 0 || h <= 0 || !strings.HasSuffix(job.Quality, "p") {
		return job.Size
	}
	scale := float64(side) / min(w, h)
	return fmt.Sprintf("%dx%d", int(math.Round(w*scale)), int(math.Round(h*scale)))
}

func videoGenerationResponse(job mediadomain.Job, contentURLs ...string) gin.H {
	switch job.Status {
	case mediadomain.StatusCompleted:
		if job.ResultAssetID == "" && job.UpstreamURL == "" {
			return gin.H{"status": "failed", "error": gin.H{"code": "output_unavailable", "reason": "output_unavailable", "message": "任务已完成，但视频文件已过期或不可用"}}
		}
		videoURL := job.UpstreamURL
		if len(contentURLs) > 0 && contentURLs[0] != "" {
			videoURL = contentURLs[0]
		}
		video := gin.H{"url": videoURL, "respect_moderation": true}
		operation := job.Operation
		if operation == "" {
			operation = mediadomain.VideoOperationGenerate
		}
		if operation == mediadomain.VideoOperationGenerate && job.Seconds > 0 {
			video["duration"] = job.Seconds
		}
		// video_url repeats video.url for clients that read a top-level link,
		// such as the canvas xAI Video plugin.
		return gin.H{
			"status": "done", "model": job.Model, "progress": 100,
			"video": video, "video_url": videoURL,
		}
	case mediadomain.StatusFailed, mediadomain.StatusUncertain, mediadomain.StatusCanceled:
		reason, message := videoFailure(job)
		return gin.H{
			"status": "failed",
			"error":  gin.H{"code": officialVideoErrorCode(reason), "message": message, "reason": reason},
		}
	default:
		return gin.H{"status": "pending", "model": job.Model, "progress": job.DisplayProgress(time.Now())}
	}
}

func officialVideoErrorCode(value string) string {
	switch value {
	case "account_unavailable", "provider_unavailable", "rate_limited", provider.APIKeyRejectedCode:
		return "service_unavailable"
	case "model_not_found", "invalid_request", "invalid_argument", provider.ContentPolicyViolation:
		return "invalid_argument"
	default:
		return "internal_error"
	}
}
