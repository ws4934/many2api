package muse

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"slices"
	"time"

	_ "golang.org/x/image/webp"

	"github.com/chenyme/grok2api/backend/internal/pkg/mediafile"
)

// Content identity is needed because Muse may echo an uploaded reference under
// a different blob URL. Persist these small identifiers, not the source bytes,
// so recovery never needs to fetch the client's original URL again.
func inputDigests(inputs []attachment) []string {
	var out []string
	for _, input := range inputs {
		out = append(out, mediaDigest(input.Data))
	}
	return out
}

func mediaDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (p *page) waitGeneratedMedia(ctx context.Context, job mediaJob, baseline []string, sentAt time.Time) (mediaFile, error) {
	digests := job.InputDigests
	if len(digests) == 0 {
		digests = inputDigests(job.Inputs)
	}
	if onThread := job.OnThread; onThread != nil {
		reported := false
		job.OnThread = func(path string) error {
			if reported {
				return nil
			}
			err := onThread(path)
			reported = err == nil
			return err
		}
	}
	for {
		found, err := p.waitMedia(ctx, job, baseline, sentAt)
		if err != nil {
			return mediaFile{}, err
		}
		var file mediaFile
		if found.downloaded != nil {
			file = *found.downloaded
		} else {
			file, err = p.fetchMedia(ctx, found.Src, job.storeVideo)
			if err != nil {
				return mediaFile{}, err
			}
			file.Width, file.Height = found.W, found.H
		}
		if job.Kind == mediaImage && found.W > 0 && found.H > 0 && max(found.W, found.H) < 1000 {
			if original, ok := p.viewerOriginal(ctx, found); ok {
				file = original
			} else if ctx.Err() != nil {
				return mediaFile{}, ctx.Err()
			} else {
				p.log.Warn("muse_image_preview_fallback", "width", found.W, "height", found.H)
			}
		}
		if file.echo || (file.assetID == "" && len(digests) > 0 && slices.Contains(digests, mediaDigest(file.Data))) {
			baseline = append(baseline, found.Src)
			job.BeforeRetry = nil // A video turn with an attachment is not confirmed empty.
			// Keep the original context/deadline and submission. Finding an
			// echoed original never starts another generation or timeout.
			continue
		}
		return file, nil
	}
}

// The chat blob can be just a preview. Keep its bytes in hand because opening
// the viewer can revoke the blob URL. The caller still checks the final bytes
// against all uploaded originals, even when the preview was recompressed.
func (p *page) viewerOriginal(parent context.Context, thumb foundMedia) (mediaFile, bool) {
	// Leave time for returning the preview if the caller has a short deadline.
	timeout := 20 * time.Second
	if deadline, ok := parent.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline)-time.Second)
		if timeout <= 0 {
			return mediaFile{}, false
		}
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	key := randomKey()
	defer p.closeViewer(parent, key)
	var opened bool
	if err := p.js(ctx, "openViewer", &opened, thumb.Src, key); err != nil || !opened {
		return mediaFile{}, false
	}
	var last foundMedia
	for {
		var current foundMedia
		if err := p.js(ctx, "viewerImage", &current, key, thumb.W, thumb.H); err != nil {
			return mediaFile{}, false
		}
		if current.Src != "" && current == last {
			file, err := p.download(ctx, current.Src)
			if err != nil {
				return mediaFile{}, false
			}
			config, _, err := image.DecodeConfig(bytes.NewReader(file.Data))
			if err != nil || config.Width <= thumb.W || config.Height <= thumb.H {
				return mediaFile{}, false
			}
			file.Width, file.Height = config.Width, config.Height
			return file, true
		}
		last = current
		if sleep(ctx, 500*time.Millisecond) != nil {
			return mediaFile{}, false
		}
	}
}

func (p *page) closeViewer(parent context.Context, key string) {
	cleanup, stop := context.WithTimeout(context.WithoutCancel(parent), time.Second)
	defer stop()
	_ = p.js(cleanup, "closeViewer", nil, key)
}

// The chat attachment may be only a poster. Wait for a stable video source
// inside its viewer and copy the bytes before Escape can revoke the blob.
// A missing or unready viewer is not a reason to submit another generation.
func (p *page) viewerVideo(parent context.Context, poster string, baseline []string, sink videoSink) (*mediaFile, error) {
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	key := randomKey()
	defer p.closeViewer(parent, key)
	var opened bool
	if err := p.js(ctx, "openViewer", &opened, poster, key, "video"); err != nil || !opened {
		return nil, err
	}
	var last, rejected string
	for {
		var current foundMedia
		if err := p.js(ctx, "viewerVideo", &current, key, baseline); err != nil {
			return nil, err
		}
		if current.Src != "" && current.Src == last && current.Src != rejected {
			// Bound the wait for the player, not the transfer of a large file.
			file, err := p.fetchMedia(parent, current.Src, sink)
			if err != nil && !errors.Is(err, errVideoPlaceholder) {
				return nil, err
			}
			if file.assetID != "" || file.echo {
				return &file, nil
			}
			if mime := mediafile.VideoType(file.Data); mime != "" {
				file.MIME, file.Width, file.Height = mime, current.W, current.H
				return &file, nil
			}
			rejected = current.Src
		}
		last = current.Src
		if err := sleep(ctx, 500*time.Millisecond); err != nil {
			return nil, err
		}
	}
}
