package muse

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// runtimePage exercises the real CDP transport and page wait/download loops.
// The fixture only supplies DOM observations and media bytes, not a Muse account.
func runtimePage(t *testing.T, eval func(string, []json.RawMessage) any) *page {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"webSocketDebuggerUrl":"ws://localhost/cdp"}`)
	})
	mux.HandleFunc("/cdp", func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		for {
			_, raw, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			var req struct {
				ID     int64 `json:"id"`
				Params struct {
					Expression string `json:"expression"`
				} `json:"params"`
			}
			if json.Unmarshal(raw, &req) != nil {
				return
			}
			expr := req.Params.Expression
			call := expr[strings.LastIndex(expr, ").")+2:]
			fn, args, _ := strings.Cut(call, "(")
			var params []json.RawMessage
			if err := json.Unmarshal([]byte("["+strings.TrimSuffix(args, ")")+"]"), &params); err != nil {
				t.Error(err)
				return
			}
			value := eval(fn, params)
			reply, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{"result": map[string]any{"value": value}}})
			if ws.Write(context.Background(), websocket.MessageText, reply) != nil {
				return
			}
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	conn, err := dialCDP(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.close)
	return &page{conn: conn, session: "fixture", log: slog.Default()}
}

func TestGeneratedMediaSkipsReferencesAndResumes(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprint("resume=", resume), func(t *testing.T) {
			original := []byte("uploaded-reference-video")
			result := []byte("new-generated-video")
			job := mediaJob{Kind: mediaVideo, Inputs: []attachment{{Data: original}}}
			reported := 0
			job.OnThread = func(string) error { reported++; return nil }
			sentAt := time.Now()
			if resume {
				job.Inputs = nil
				job.InputDigests = inputDigests([]attachment{{Data: original}})
				sentAt = time.Time{}
			}
			var selected []byte
			p := runtimePage(t, func(fn string, args []json.RawMessage) any {
				switch fn {
				case "media":
					var baseline []string
					_ = json.Unmarshal(args[1], &baseline)
					src := "blob:echo-under-new-url"
					selected = original
					if slices.Contains(baseline, src) {
						src = "blob:generated"
						selected = result
					}
					return map[string]any{"md": "Your video is ready.", "ready": map[string]any{"src": src}, "path": "/thread/00000000-0000-0000-0000-000000000001"}
				case "grab":
					return map[string]any{"size": len(selected), "type": "video/mp4"}
				case "chunk":
					return base64.StdEncoding.EncodeToString(selected)
				case "drop":
					return true
				default:
					t.Errorf("unexpected helper %s", fn)
					return nil
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			file, err := p.waitGeneratedMedia(ctx, job, nil, sentAt)
			if err != nil || string(file.Data) != string(result) {
				t.Fatalf("delivered=%q err=%v", file.Data, err)
			}
			wantReports := 1
			if resume {
				wantReports = 0
			}
			if reported != wantReports {
				t.Fatalf("checkpoint updates=%d, want %d", reported, wantReports)
			}
		})
	}
}

func TestMediaReportWithoutAttachmentHonorsDeadline(t *testing.T) {
	p := runtimePage(t, func(fn string, _ []json.RawMessage) any {
		if fn != "media" {
			t.Errorf("unexpected helper %s", fn)
		}
		return map[string]any{"md": "Your video is ready.", "path": "/thread/00000000-0000-0000-0000-000000000001"}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := p.waitGeneratedMedia(ctx, mediaJob{Kind: mediaVideo}, nil, time.Now())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("missing attachment: %v", err)
	}
}

func TestViewerOriginalValidatesBytesAndSkipsEchoes(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 100, 120))); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		invalid, echo bool
		wantWidth     int
	}{
		{"full bytes", false, false, 100}, {"invalid content", true, false, 50}, {"echoed reference", false, true, 1200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var selected []byte
			var closed atomic.Bool
			preview := []byte("preview")
			final := []byte("later-result")
			p := runtimePage(t, func(fn string, args []json.RawMessage) any {
				switch fn {
				case "media":
					var base []string
					_ = json.Unmarshal(args[1], &base)
					if slices.Contains(base, "blob:preview") {
						return map[string]any{"ready": foundMedia{Src: "blob:later", W: 1200, H: 1440}}
					}
					return map[string]any{"ready": foundMedia{Src: "blob:preview", W: 50, H: 60}}
				case "openViewer":
					return true
				case "viewerImage":
					return foundMedia{Src: "blob:full", W: 100, H: 120}
				case "closeViewer":
					closed.Store(true)
					return nil
				case "grab":
					var src string
					_ = json.Unmarshal(args[0], &src)
					switch src {
					case "blob:preview":
						selected = preview
					case "blob:later":
						selected = final
					case "blob:full":
						selected = buf.Bytes()
						if tc.invalid {
							selected = []byte("not an image")
						}
					}
					return map[string]any{"size": len(selected), "type": "image/png"}
				case "chunk":
					return base64.StdEncoding.EncodeToString(selected)
				case "drop":
					return true
				default:
					t.Errorf("unexpected helper %s", fn)
					return nil
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			job := mediaJob{Kind: mediaImage}
			want := buf.Bytes()
			if tc.echo {
				job.Inputs = []attachment{{Data: buf.Bytes()}}
				want = final
			}
			if tc.invalid {
				want = preview
			}
			got, err := p.waitGeneratedMedia(ctx, job, nil, time.Now())
			if err != nil || !bytes.Equal(got.Data, want) || got.Width != tc.wantWidth || !closed.Load() {
				t.Fatalf("width=%d size=%d closed=%t err=%v", got.Width, len(got.Data), closed.Load(), err)
			}
		})
	}
}

// Neither a mislabeled placeholder nor an uploaded video under a new URL
// is a deliverable. The next result belongs to the same submission.
func TestViewerVideoWaitsForRealResult(t *testing.T) {
	original := referenceMP4(1000, "isom")
	result := referenceMP4(6000, "isom")
	var selected []byte
	var polls int
	var closed atomic.Int32
	p := runtimePage(t, func(fn string, args []json.RawMessage) any {
		switch fn {
		case "media":
			var baseline []string
			_ = json.Unmarshal(args[1], &baseline)
			poster := "blob:first"
			if slices.Contains(baseline, poster) {
				poster = "blob:second"
			}
			return map[string]any{"poster": poster, "pending": 1, "path": "/thread/00000000-0000-0000-0000-000000000001"}
		case "openViewer":
			if len(args) != 3 || string(args[2]) != `"video"` {
				t.Errorf("wrong viewer: %s", args)
			}
			return true
		case "viewerVideo":
			polls++
			if polls <= 2 {
				return foundMedia{Src: "blob:placeholder"}
			}
			if closed.Load() == 0 {
				return foundMedia{Src: "blob:echo"}
			}
			return foundMedia{Src: "blob:result"}
		case "grab":
			switch string(args[0]) {
			case `"blob:placeholder"`:
				selected = []byte("<html>loading</html>")
			case `"blob:echo"`:
				selected = original
			case `"blob:result"`:
				selected = result
			default:
				t.Errorf("unexpected download: %s", args[0])
			}
			return map[string]any{"size": len(selected), "type": "video/mp4"}
		case "chunk":
			return base64.StdEncoding.EncodeToString(selected)
		case "drop":
			return true
		case "closeViewer":
			closed.Add(1)
			return nil
		default:
			t.Errorf("unexpected helper %s", fn)
			return nil
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reports := 0
	job := mediaJob{Kind: mediaVideo, InputDigests: []string{mediaDigest(original)}, OnThread: func(string) error { reports++; return nil }}
	file, err := p.waitGeneratedMedia(ctx, job, nil, time.Now())
	if err != nil || !bytes.Equal(file.Data, result) || reports != 1 || closed.Load() != 2 {
		t.Fatalf("bytes=%d reports=%d closed=%d err=%v", len(file.Data), reports, closed.Load(), err)
	}
}
