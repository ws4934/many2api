package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	mediaapp "github.com/chenyme/grok2api/backend/internal/application/media"
	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

const videoDeliveryTimeout = 10 * time.Minute

func permanentDownloadFailure(err error) bool {
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return false
	}
	return errors.Is(err, provider.ErrInvalidVideoSource) || errors.Is(err, mediaapp.ErrVideoUploadTooLarge) || errors.Is(err, mediaapp.ErrInvalidVideoUpload) || errors.Is(err, mediaapp.ErrInvalidImage) || errors.Is(err, repository.ErrConflict)
}

func retryDownload(err error) bool {
	if permanentDownloadFailure(err) || errors.Is(err, provider.ErrUnauthorized) || errors.Is(err, context.Canceled) || errors.Is(err, errJobLost) {
		return false
	}
	status, ok := provider.ErrorHTTPStatus(err)
	return !ok || status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status == http.StatusTooEarly || status >= 500
}

// transferReader checks the complete response before the staged object can
// become public. Progress updates are time-bounded, not one write per chunk.
type transferReader struct {
	ctx    context.Context
	source io.Reader
	job    *media.Job
	next   time.Time
	report func() error
}

func (r *transferReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.source.Read(p)
	r.job.DownloadBytes += int64(n)
	if expected := r.job.DownloadTotal; expected > 0 && (r.job.DownloadBytes > expected || err == io.EOF && r.job.DownloadBytes != expected) {
		return n, io.ErrUnexpectedEOF
	}
	if err == io.EOF {
		r.job.Phase = "archiving"
	}
	if err == io.EOF || time.Now().After(r.next) {
		r.next = time.Now().Add(2 * time.Second)
		if e := r.report(); e != nil {
			return n, e
		}
	}
	return n, err
}

func (s *Service) reportTransfer(ctx context.Context, job *media.Job) error {
	if s.mediaJobs == nil {
		return nil
	}
	if writer, ok := s.mediaJobs.(interface {
		UpdateMediaTransfer(context.Context, media.Job) error
	}); ok {
		write, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		if err := writer.UpdateMediaTransfer(write, *job); errors.Is(err, repository.ErrNotFound) {
			return errJobLost
		}
		// Reporting a counter is best-effort; never discard a completed download
		// for a transient metrics write. The terminal write is still fenced.
	}
	return nil
}

func (s *Service) persistRemoteVideo(ctx context.Context, job *media.Job, adapter provider.VideoAdapter, credential account.Credential, result provider.VideoResult) (provider.VideoResult, error) {
	if s.mediaAssets == nil {
		return result, provider.NewMediaPostProcessingError(provider.MediaPostProcessingStorage, errors.New("视频媒体存储未配置"))
	}
	downloader, ok := adapter.(provider.VideoContentDownloader)
	if !ok {
		return result, provider.NewMediaPostProcessingError(provider.MediaPostProcessingDownload, errors.New("Provider 不支持视频内容下载"))
	}
	ctx, stop := context.WithTimeout(ctx, videoDeliveryTimeout)
	defer stop()
	refreshed := false
	var lastErr error
	for attempt := 0; attempt < videoOutputAttempts; attempt++ {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		parsed, err := url.Parse(result.URL)
		if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
			return result, provider.ErrInvalidVideoSource
		}
		job.Phase = "downloading"
		job.DownloadAttempt++
		job.DownloadBytes, job.DownloadTotal = 0, 0
		if err = s.reportTransfer(ctx, job); err != nil {
			return result, err
		}
		asset, err := s.downloadVideoAttempt(ctx, job, downloader, credential, result.URL)
		if err == nil {
			result.AssetID, result.ContentType = asset.ID, asset.MIMEType
			return result, nil
		}
		lastErr = err
		if ctx.Err() != nil || attempt+1 == videoOutputAttempts {
			break
		}
		status := provider.ErrorHTTPStatusOrZero(err)
		if status == 403 || status == 404 || status == 410 {
			refresh, ok := adapter.(provider.VideoURLRefresher)
			if refreshed || !ok || !provider.HasVideoCheckpoint(job.Checkpoint) {
				break
			}
			refreshed = true
			check, cancel := context.WithTimeout(ctx, 20*time.Second)
			fresh, e := refresh.RefreshVideoURL(check, credential, job.Checkpoint)
			cancel()
			if e != nil || fresh == "" || fresh == result.URL {
				break
			}
			job.UpstreamURL, result.URL = fresh, fresh
			if s.mediaJobs != nil {
				if e = s.saveMediaJob(ctx, job); e != nil {
					return result, e
				}
			}
			continue
		}
		if !retryDownload(err) {
			break
		}
		job.Phase = "retrying"
		if err = s.reportTransfer(ctx, job); err != nil {
			return result, err
		}
		if err = waitVideoOutputRetry(ctx, attempt); err != nil {
			return result, err
		}
	}
	return result, lastErr
}

func (s *Service) downloadVideoAttempt(ctx context.Context, job *media.Job, downloader provider.VideoContentDownloader, credential account.Credential, rawURL string) (media.Asset, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	body, mime, size, err := downloader.DownloadVideo(ctx, credential, rawURL)
	if err != nil {
		return media.Asset{}, provider.NewMediaPostProcessingError(provider.MediaPostProcessingDownload, err)
	}
	defer body.Close()
	if size > media.MaxVideoBytes {
		return media.Asset{}, mediaapp.ErrVideoUploadTooLarge
	}
	job.DownloadTotal = max(0, size)
	reader := &transferReader{ctx: ctx, source: body, job: job, report: func() error { return s.reportTransfer(ctx, job) }}
	asset, err := s.mediaAssets.SaveVideo(ctx, job.ID, mime, reader)
	if err != nil {
		stage := provider.MediaPostProcessingDownload
		if job.Phase == "archiving" {
			stage = provider.MediaPostProcessingStorage
		}
		return media.Asset{}, provider.NewMediaPostProcessingError(stage, err)
	}
	return asset, nil
}

func (s *Service) videoTransferReporter(ctx context.Context, job *media.Job) func(int64, int64) {
	var next time.Time
	return func(received, total int64) {
		if received == 0 {
			job.DownloadAttempt++
		}
		job.Phase = "downloading"
		job.DownloadBytes, job.DownloadTotal = received, total
		if received == total {
			job.Phase = "archiving"
		}
		if received == 0 || received == total || time.Now().After(next) {
			next = time.Now().Add(2 * time.Second)
			_ = s.reportTransfer(ctx, job)
		}
	}
}
