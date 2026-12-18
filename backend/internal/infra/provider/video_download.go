package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/pkg/mediafile"
)

var ErrInvalidVideoSource = errors.New("无效的视频下载地址或内容")

// The downloader requested a whole object. Even an apparently valid
// MP4 header on a 206 response cannot prove delivery of the entire file.
var ErrIncompleteVideo = errors.New("未收到完整视频")

type videoHTTPError int

func (e videoHTTPError) Error() string       { return fmt.Sprintf("下载视频返回 %d", int(e)) }
func (e videoHTTPError) HTTPStatusCode() int { return int(e) }

// VideoDownloadHeaders leaves ownership of the body with the caller.
func VideoDownloadHeaders(resp *http.Response) (string, error) {
	if resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusOK && resp.Header.Get("Content-Range") != "" {
		return "", ErrIncompleteVideo
	}
	if resp.StatusCode != http.StatusOK {
		return "", videoHTTPError(resp.StatusCode)
	}
	mime := strings.ToLower(strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]))
	if mime == "" || mime == "application/octet-stream" {
		mime = "video/mp4"
	}
	if _, ok := mediafile.VideoExtension(mime); !ok {
		return "", fmt.Errorf("%w: Content-Type 不支持", ErrInvalidVideoSource)
	}
	return mime, nil
}

type checkedVideoBody struct {
	io.ReadCloser
	remaining int64
}

func (r *checkedVideoBody) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.remaining -= int64(n)
	if r.remaining < 0 || err == io.EOF && r.remaining != 0 {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func CheckedVideoBody(body io.ReadCloser, size int64) io.ReadCloser {
	if size <= 0 {
		return body
	}
	return &checkedVideoBody{ReadCloser: body, remaining: size}
}

// VideoURLRefresher only reads the existing upstream job. It accepts neither
// a prompt nor a create request, so an expired signature cannot trigger a draw.
type VideoURLRefresher interface {
	RefreshVideoURL(context.Context, account.Credential, string) (string, error)
}

// VideoResultFetcher opens an existing provider result (e.g. a browser
// thread). It must reject absent or ambiguous checkpoints before any I/O.
type VideoResultFetcher interface {
	FetchVideoResult(ctx context.Context, c account.Credential, jobID, checkpoint string, progress func(int64, int64)) (VideoResult, error)
}
