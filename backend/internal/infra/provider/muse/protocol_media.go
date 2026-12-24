package muse

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/CoolkHz/muse-protocol-go/hatch"

	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/pkg/mediafile"
)

var errResultPending = errors.New("Muse 结果文件暂未就绪")

func resultStatus(status int) error {
	if status == 404 || status == 202 || status == 503 {
		return errResultPending
	}
	return fmt.Errorf("Muse 文件下载返回 HTTP %d", status)
}

// A workspace stream exposes headers only after the first chunk.
type hatchReader struct {
	ctx     context.Context
	stream  *hatch.Stream
	path    string
	pending []byte
	total   *int64
}

func (r *hatchReader) Read(dst []byte) (int, error) {
	for len(r.pending) == 0 {
		chunk, err := r.stream.NextChunk(r.ctx)
		if status := r.stream.Status(); status != 0 && status != http.StatusOK {
			if r.path != "" && provider.VideoDiagnosticsFrom(r.ctx) != nil {
				recordStreamFailure(r.ctx, r.stream, chunk, err, "video_download", http.MethodGet, r.path)
			}
			return 0, resultStatus(status)
		}
		if err != nil {
			return 0, err
		}
		if r.total != nil {
			for _, h := range r.stream.Headers() {
				if strings.EqualFold(h.Key, "Content-Length") {
					*r.total, _ = strconv.ParseInt(h.Value, 10, 64)
				}
			}
			r.total = nil
		}
		r.pending = chunk
	}
	n := copy(dst, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

// Both transports stream straight into SaveVideoChecked. A short or oversized
// response must fail before the store commits, even without Content-Length.
type resultReader struct {
	src                    io.Reader
	total, received, limit int64
	report                 func(int64, int64)
}

func (r *resultReader) Read(dst []byte) (int, error) {
	n, err := r.src.Read(dst)
	r.received += int64(n)
	switch {
	case r.total > r.limit || r.received > r.limit:
		err = errors.New("Muse 文件超过下载限制")
	case r.total > 0 && (r.received > r.total || err == io.EOF && r.received != r.total):
		err = io.ErrUnexpectedEOF
	}
	if err != nil && err != io.EOF {
		return 0, provider.NewMediaPostProcessingError(provider.MediaPostProcessingDownload, err)
	}
	if n > 0 && r.report != nil {
		if r.received == int64(n) && r.total > 0 {
			r.report(0, r.total)
		}
		r.report(r.received, r.total)
	}
	return n, err
}

func (e protocolEngine) download(ctx context.Context, conn *hatch.Conn, job mediaJob, ref mediaRef) (mediaFile, error) {
	last := errors.New("Muse 没有可下载的媒体地址")
	limit := int64(32 << 20) // images are buffered for decoding and Base64 responses
	if job.Kind == mediaVideo {
		limit = media.MaxVideoBytes
	}
	if fs.ValidPath(ref.Path) && strings.HasPrefix(ref.Path, "workspace/") {
		escaped := (&url.URL{Path: ref.Path}).EscapedPath()
		for _, prefix := range []string{"/media/raw/", "/fs/raw/"} {
			stream, err := conn.OpenContext(ctx, hatch.Request{Method: http.MethodGet, Path: prefix + escaped})
			if err != nil {
				last = err
				break
			}
			reader := &resultReader{limit: limit, report: job.OnTransfer}
			reader.src = &hatchReader{ctx: ctx, stream: stream, path: prefix, total: &reader.total}
			file, err := readProtocolMedia(ctx, job, reader)
			stream.Close()
			var post *provider.MediaPostProcessingError
			if err == nil || ctx.Err() != nil || errors.As(err, &post) && post.Stage != provider.MediaPostProcessingDownload {
				return file, err
			}
			last = err
		}
	}
	if strings.HasPrefix(ref.URL, "https://") && e.public != nil {
		file, err := e.downloadPublic(ctx, job, ref.URL, limit)
		if err == nil {
			return file, nil
		}
		last = err
	}
	if provider.IsMediaPostProcessingError(last) {
		return mediaFile{}, last
	}
	return mediaFile{}, provider.NewMediaPostProcessingError(provider.MediaPostProcessingDownload, last)
}

// Public, signed CDN URLs are never sent through the account client or
// included in errors. Keep the importer's port restriction on every hop.
func (e protocolEngine) downloadPublic(ctx context.Context, job mediaJob, raw string, limit int64) (mediaFile, error) {
	download, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(download, http.MethodGet, raw, nil)
	if err != nil || !allowedMediaPort(req.URL) {
		return mediaFile{}, errors.New("Muse 外部媒体地址无效")
	}
	resp, err := e.public.Do(req)
	if err != nil {
		return mediaFile{}, errors.New("无法下载 Muse 外部媒体文件")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		recordHTTPFailure(ctx, "video_download", http.MethodGet, "/cdn", resp)
		return mediaFile{}, resultStatus(resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return mediaFile{}, errors.New("Muse 文件超过下载限制")
	}
	return readProtocolMedia(ctx, job, &resultReader{src: resp.Body, total: max(resp.ContentLength, 0), limit: limit, report: job.OnTransfer})
}

func allowedMediaPort(u *url.URL) bool {
	port := u.Port()
	return port == "" || port == "443" || port == "80"
}

func readProtocolMedia(ctx context.Context, job mediaJob, src io.Reader) (mediaFile, error) {
	reader := bufio.NewReader(src)
	head, err := reader.Peek(512)
	if err != nil && !errors.Is(err, io.EOF) {
		return mediaFile{}, err
	}
	if job.Kind == mediaVideo && job.storeVideo != nil {
		return job.storeVideo(ctx, head, reader)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return mediaFile{}, err
	}
	if job.Kind == mediaVideo {
		mime := mediafile.VideoType(data)
		if mime == "" {
			return mediaFile{}, errVideoPlaceholder
		}
		return mediaFile{Data: data, MIME: mime}, nil
	}
	size, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return mediaFile{}, errors.New("Muse 返回了无效的图片")
	}
	return mediaFile{Data: data, MIME: http.DetectContentType(data), Width: size.Width, Height: size.Height}, nil
}
