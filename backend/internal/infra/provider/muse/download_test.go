package muse

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	mediaapp "github.com/chenyme/grok2api/backend/internal/application/media"
	localmedia "github.com/chenyme/grok2api/backend/internal/infra/media"
	"github.com/chenyme/grok2api/backend/internal/infra/persistence/relational"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

func videoArchive(t *testing.T) (*mediaapp.Service, string) {
	t.Helper()
	db, err := relational.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.InitializeSchema(t.Context()); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	objects, err := localmedia.NewLocalStore(root)
	if err != nil {
		t.Fatal(err)
	}
	return mediaapp.NewService(relational.NewMediaAssetRepository(db), relational.NewMediaJobRepository(db), objects, nil, mediaapp.Config{
		MaxImageBytes: 32 << 20, MaxTotalBytes: 1 << 30, CleanupThresholdPercent: 90, CleanupInterval: time.Hour,
	}), root
}

func checkArchiveFiles(t *testing.T, root string, want int) {
	t.Helper()
	n := 0
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			n++
		}
		return err
	})
	if err != nil || n != want {
		t.Fatalf("archive files=%d want=%d err=%v", n, want, err)
	}
}

func TestStreamVideoArchive(t *testing.T) {
	store, root := videoArchive(t)
	original := referenceMP4(1000, "isom")
	// Place moov beyond two chunk boundaries, after the media payload.
	metadata := referenceMP4(12400, "isom")
	payload := bytes.Repeat([]byte{42}, 2*chunkSize+9)
	binary.BigEndian.PutUint32(payload, uint32(len(payload)))
	copy(payload[4:], "mdat")
	clip := append(append(metadata[:16:16], payload...), metadata[16:]...)
	var selected []byte
	var dropped atomic.Int32
	p := runtimePage(t, func(fn string, args []json.RawMessage) any {
		switch fn {
		case "media":
			src := "blob:echo"
			selected = original
			var baseline []string
			_ = json.Unmarshal(args[1], &baseline)
			if slices.Contains(baseline, src) {
				src, selected = "blob:result", clip
			}
			return map[string]any{"ready": map[string]string{"src": src}}
		case "grab":
			return map[string]any{"size": len(selected), "type": "application/octet-stream"}
		case "chunk":
			var off, n int
			_ = json.Unmarshal(args[1], &off)
			_ = json.Unmarshal(args[2], &n)
			if n > chunkSize || off+n > len(selected) {
				t.Errorf("range %d+%d", off, n)
				return nil
			}
			return base64.StdEncoding.EncodeToString(selected[off : off+n])
		case "drop":
			dropped.Add(1)
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	a, c, _ := newTestAdapter(t, &fakeEngine{generate: func(job mediaJob) (mediaFile, error) {
		f, err := p.waitGeneratedMedia(ctx, job, nil, time.Time{})
		if len(f.Data) != 0 {
			t.Error("retained full video")
		}
		return f, err
	}})
	a.assets = store
	var progress []int
	result, err := a.GenerateVideo(ctx, provider.VideoRequest{
		Credential: c, JobID: "job", Checkpoint: jarJSON(videoCheckpoint{Thread: "/thread/v1", InputDigests: inputDigests([]attachment{{Data: original}})}),
		Progress: func(percent int) {
			if percent == 90 && dropped.Load() == 0 {
				t.Error("reported echo as complete")
			}
			progress = append(progress, percent)
		},
	})
	if err != nil || result.Seconds != 12 || result.ContentType != "video/mp4" || dropped.Load() != 2 || !slices.Equal(progress, []int{60, 90}) {
		t.Fatalf("result=%+v progress=%v drops=%d err=%v", result, progress, dropped.Load(), err)
	}
	_, body, err := store.OpenVideo(ctx, result.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil || !bytes.Equal(clip, data) {
		t.Fatalf("archive bytes=%d err=%v", len(data), err)
	}
	checkArchiveFiles(t, root, 1)
}

func TestStreamVideoInterrupted(t *testing.T) {
	store, root := videoArchive(t)
	first := make([]byte, chunkSize)
	copy(first, referenceMP4(6000, "isom"))
	encoded := base64.StdEncoding.EncodeToString(first)
	for _, mode := range []string{"cancel", "bad-padding", "missing"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var dropped atomic.Bool
			p := runtimePage(t, func(fn string, args []json.RawMessage) any {
				switch fn {
				case "grab":
					return map[string]any{"size": chunkSize + 1}
				case "chunk":
					if string(args[1]) == "0" {
						return encoded
					}
					switch mode {
					case "cancel":
						cancel()
					case "bad-padding":
						return "AAAA" // three bytes instead of one
					}
				case "drop":
					dropped.Store(true)
				}
				return nil
			})
			_, err := p.fetchMedia(ctx, "blob:clip", streamVideo(store, "", mediaJob{}))
			var post *provider.MediaPostProcessingError
			if mode == "cancel" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel: %v", err)
				}
			} else if !errors.As(err, &post) || post.Stage != provider.MediaPostProcessingDownload {
				t.Fatalf("download: %v", err)
			}
			if !dropped.Load() {
				t.Error("did not release browser blob")
			}
			checkArchiveFiles(t, root, 0)
		})
	}
}

// Multiple tabs share the socket but must never share a pending decode buffer.
func TestConcurrentMediaChunks(t *testing.T) {
	data := [][]byte{bytes.Repeat([]byte{0x23}, chunkSize), bytes.Repeat([]byte{0xfe}, chunkSize)}
	encoded := []string{base64.StdEncoding.EncodeToString(data[0]), base64.StdEncoding.EncodeToString(data[1])}
	p := runtimePage(t, func(fn string, args []json.RawMessage) any {
		if fn != "chunk" {
			t.Errorf("unexpected helper %q", fn)
			return nil
		}
		if string(args[0]) == `"first"` {
			return encoded[0]
		}
		return encoded[1]
	})
	for i, key := range []string{"first", "second"} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			r := blobReader{ctx: t.Context(), page: p, key: key}
			buf := make([]byte, chunkSize)
			for range 3 {
				if err := r.chunk(buf); err != nil || !bytes.Equal(buf, data[i]) {
					t.Fatalf("corrupted chunk: %v", err)
				}
			}
		})
	}
}
