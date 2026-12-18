package muse

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

// A chunk is decoded directly into an exact-size destination. Do not let a
// malformed DevTools reply overflow it, truncate a file or shift later chunks.
type mediaChunk struct {
	dst     []byte
	decoded bool
}

func (c *mediaChunk) UnmarshalJSON(raw []byte) error {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return fmt.Errorf("muse media chunk: expected base64 string")
	}
	src := raw[1 : len(raw)-1]
	if bytes.IndexByte(src, '\\') >= 0 {
		var escaped string
		if err := json.Unmarshal(raw, &escaped); err != nil {
			return err
		}
		src = []byte(escaped)
	}
	want := len(c.dst)
	padding := (3 - want%3) % 3
	if len(src) != base64.StdEncoding.EncodedLen(want) || !bytes.HasSuffix(src, []byte("=="[:padding])) {
		return fmt.Errorf("muse media chunk: expected %d bytes", want)
	}
	n, err := base64.StdEncoding.Decode(c.dst, src)
	if err != nil {
		return fmt.Errorf("muse media chunk: %w", err)
	}
	if n != want {
		return fmt.Errorf("muse media chunk: got %d of %d bytes", n, want)
	}
	c.decoded = true
	return nil
}

// The reader is scoped to one page and consumed synchronously while its viewer
// is open. Each read pulls at most one more chunk; storage drives backpressure.
type blobReader struct {
	page         *page
	ctx          context.Context
	key          string
	size, offset int
	buf, pending []byte
	report       func(int64, int64)
}

func (r *blobReader) chunk(dst []byte) error {
	part := mediaChunk{dst: dst}
	if err := r.page.js(r.ctx, "chunk", &part, r.key, r.offset, len(dst)); err != nil {
		return err
	}
	if !part.decoded {
		return fmt.Errorf("muse media chunk missing at %d", r.offset)
	}
	r.offset += len(dst)
	return nil
}

func (r *blobReader) fill() error {
	if r.offset == r.size {
		return io.EOF
	}
	if r.buf == nil {
		r.buf = make([]byte, min(chunkSize, r.size))
	}
	dst := r.buf[:min(len(r.buf), r.size-r.offset)]
	if err := r.chunk(dst); err != nil {
		if fatal(r.ctx, err) {
			return err
		}
		return provider.NewMediaPostProcessingError(provider.MediaPostProcessingDownload, err)
	}
	r.pending = dst
	return nil
}

func (r *blobReader) Read(dst []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(r.pending) == 0 {
		if err := r.fill(); err != nil {
			return 0, err
		}
	}
	n := copy(dst, r.pending)
	r.pending = r.pending[n:]
	if r.report != nil {
		r.report(int64(r.offset-len(r.pending)), int64(r.size))
	}
	return n, nil
}

type videoSink func(ctx context.Context, header []byte, body io.Reader) (mediaFile, error)

func (p *page) download(ctx context.Context, src string) (mediaFile, error) {
	return p.fetchMedia(ctx, src, nil)
}

func (p *page) fetchMedia(ctx context.Context, src string, sink videoSink) (mediaFile, error) {
	key := randomKey()
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = p.js(cleanup, "drop", nil, key)
	}()
	var meta struct {
		Size  int    `json:"size"`
		Type  string `json:"type"`
		Error string `json:"error"`
	}
	if err := p.js(ctx, "grab", &meta, src, key, media.MaxVideoBytes); err != nil {
		return mediaFile{}, err
	}
	if meta.Error != "" || meta.Size <= 0 || meta.Size > media.MaxVideoBytes {
		return mediaFile{}, fmt.Errorf("muse media fetch failed: %s (size %d)", meta.Error, meta.Size)
	}
	r := blobReader{page: p, ctx: ctx, key: key, size: meta.Size}
	if sink != nil {
		if err := r.fill(); err != nil {
			return mediaFile{}, err
		}
		return sink(ctx, r.pending[:min(512, len(r.pending))], &r)
	}
	// Image callers need the complete bytes to decode or return Base64.
	data := make([]byte, meta.Size)
	for r.offset < r.size {
		if err := r.chunk(data[r.offset:min(r.offset+chunkSize, r.size)]); err != nil {
			return mediaFile{}, err
		}
	}
	if meta.Type == "" {
		meta.Type = http.DetectContentType(data)
	}
	return mediaFile{Data: data, MIME: meta.Type}, nil
}
