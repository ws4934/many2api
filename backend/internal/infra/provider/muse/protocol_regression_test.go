package muse

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/hatch"

	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/provider/conversation"
)

func TestProtocolChatRejectionAndQuota(t *testing.T) {
	const answer = "out of credits 的中文翻译是“额度不足”。"
	for _, tc := range []struct {
		name            string
		submit, history int
		event           string
		status          int
		contains        string
	}{
		{"translation", 200, 200, `{"event":"message.assistant","payload":{"status":"completed","text":"` + answer + `"}}`, 200, answer},
		{"weekly banner", 200, 200, `{"event":"delta.presentation","payload":{"id":"quota-notice-3","data":{"text":"You've reached your weekly usage limit."}}}`, 429, "usage_limit_reached"},
		{"rejected prompt", 400, 0, "", 400, "invalid_request"},
		{"large payload", 413, 0, "", 400, "过大"},
		{"invalid payload", 422, 0, "", 400, "invalid_request"},
		{"history refusal", 200, 413, "", 502, "submission_uncertain"},
		{"gateway error", 502, 0, "", 502, "submission_uncertain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			a, c, _ := protocolFixture(t, func(req *hatch.AppRequest) (int, []byte) {
				if req.Path == "/chat/stream" {
					sends.Add(1)
					return tc.submit, []byte(`{"message_id":"m"}`)
				}
				if strings.HasPrefix(req.Path, "/chat/history?") && tc.history != 0 {
					return tc.history, []byte(`{"events":[{"event":"message.user","message_id":"m"},` + tc.event + `]}`)
				}
				t.Errorf("unexpected path %s", req.Path)
				return 500, nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			for _, stream := range []bool{false, true} {
				r, err := a.ForwardResponse(ctx, provider.ResponseResourceRequest{Credential: c, Model: modelChat, Operation: conversation.OperationResponses, Method: "POST", Path: "/responses", Body: []byte(`{"input":"翻译 out of credits"}`), Streaming: stream})
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(r.Body)
				r.Body.Close()
				if err != nil || r.StatusCode != tc.status || !bytes.Contains(data, []byte(tc.contains)) || (r.Header.Get("X-Should-Retry") == "false") != (tc.status == 502) {
					t.Errorf("stream=%t got %d %s err=%v", stream, r.StatusCode, data, err)
				}
			}
			if sends.Load() != 2 {
				t.Fatalf("submission count %d", sends.Load())
			}
		})
	}
}

func TestProtocolRejectedVideoClearsCheckpoint(t *testing.T) {
	a, c, _ := protocolFixture(t, func(req *hatch.AppRequest) (int, []byte) {
		if req.Path != "/chat/stream" {
			t.Errorf("unexpected: %s", req.Path)
		}
		return 413, nil
	})
	var checkpoint string
	_, err := a.GenerateVideo(t.Context(), provider.VideoRequest{Credential: c, Prompt: "test", SaveCheckpoint: func(cp string) error { checkpoint = cp; return nil }})
	if stage, _ := provider.VideoErrorStage(err); stage != provider.VideoStageCreate || checkpoint != "" || !provider.IsRequestScopedError(err) || provider.ErrorHTTPStatusOrZero(err) != 400 {
		t.Fatalf("rejected video: checkpoint=%q err=%v", checkpoint, err)
	}
}

func TestProtocolToolLifecycle(t *testing.T) {
	const root = `{"event":"message.assistant","payload":{"text":"I cannot generate that video.","status":"completed"}}`
	tool := func(id, state string) string {
		return fmt.Sprintf(`{"event":"tool.progress","payload":{"tool_call_id":%q,"state":%q}}`, id, state)
	}
	a, b := tool("a", "running"), tool("b", "queued")
	for _, tc := range []struct {
		events []string
		active bool
	}{
		{[]string{root, a, tool("a", "failed")}, false},
		{[]string{root, a, b, tool("a", "completed")}, true},
		{[]string{a, b, tool("a", "completed"), root}, true},
		{[]string{root, a, b, tool("a", "completed"), tool("b", "cancelled")}, false},
		{[]string{root, a, b, `{"event":"turn.completed"}`}, false},
		{[]string{root, a, `{"event":"message.done"}`}, true},
	} {
		data := []byte(`{"events":[{"event":"message.user","message_id":"m"},` + strings.Join(tc.events, ",") + `]}`)
		r, seen, err := readReply(data, "m", mediaVideo)
		if err != nil || !seen || !r.done || r.active != tc.active {
			t.Errorf("events %v got %+v %v", tc.events, r, err)
		}
	}
}

func TestProtocolRecoverSleepingWorkspaceAndTruncatedHistory(t *testing.T) {
	var attempts, wakes, sends atomic.Int32
	a, c, store := protocolFixture(t, func(req *hatch.AppRequest) (int, []byte) {
		switch {
		case req.Path == "/chat/stream":
			sends.Add(1)
			return 200, []byte(`{"message_id":"m"}`)
		case strings.HasPrefix(req.Path, "/chat/history?limit=60&"):
			return 200, []byte(`{"events":[` + strings.Repeat("{},", 59) + `{"event":"turn.completed"}]}`)
		case strings.HasPrefix(req.Path, "/chat/history?limit=120&"):
			return 200, []byte(`{"events":[{"event":"message.user"},{"event":"message.assistant","text":"wrong"},{"event":"message.user","message_id":"m"},{"event":"message.assistant","text":"yes"},{"event":"turn.completed"}]}`)
		}
		t.Errorf("unexpected %s", req.Path)
		return 500, nil
	}, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/hatch/vm/wake":
			wakes.Add(1)
			http.SetCookie(w, &http.Cookie{Name: cookieVML, Value: "woken", Path: "/", Secure: true})
			return true
		case "/v1/noise":
			if attempts.Add(1) == 1 {
				w.WriteHeader(503)
				return true
			}
		}
		return false
	})
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	err := a.withSession(ctx, c, func(ctx context.Context, s session) error {
		reply, err := a.client().Chat(ctx, s, chatTurn{Prompt: "ping"}, nil)
		if reply != "yes" {
			t.Errorf("incorrect reply %q", reply)
		}
		return err
	})
	if err != nil || attempts.Load() != 2 || wakes.Load() != 1 || sends.Load() != 1 || store.writes != 1 {
		t.Fatalf("attempts %d wakes %d sends %d writes %d: %v", attempts.Load(), wakes.Load(), sends.Load(), store.writes, err)
	}
}

type resultRoundTrip func(*http.Request) (*http.Response, error)

func (fn resultRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestProtocolExternalVideoStreaming(t *testing.T) {
	store, _ := videoArchive(t)
	const payload = 21 << 20
	meta := referenceMP4(4000, "isom")
	box := make([]byte, 8)
	binary.BigEndian.PutUint32(box, payload+8)
	copy(box[4:], "mdat")
	// A valid large mdat followed by the moov metadata. No large test fixture.
	total := int64(len(meta) + len(box) + payload)
	var received int64
	job := mediaJob{Kind: mediaVideo, OnTransfer: func(n, size int64) {
		received = n
		if size != total {
			t.Errorf("total=%d", size)
		}
	}}
	sink := streamVideo(store, "public-video", job)
	job.storeVideo = func(ctx context.Context, head []byte, r io.Reader) (mediaFile, error) {
		if received >= total {
			t.Fatal("entire video buffered before storage")
		}
		return sink(ctx, head, r)
	}
	engine := protocolEngine{public: &http.Client{Transport: resultRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Fatal("credential sent to CDN")
		}
		src := io.MultiReader(bytes.NewReader(meta[:16]), bytes.NewReader(box), io.LimitReader(zeroBytes{}, payload), bytes.NewReader(meta[16:]))
		return &http.Response{StatusCode: 200, ContentLength: total, Body: io.NopCloser(src)}, nil
	})}}
	f, err := engine.download(t.Context(), nil, job, mediaRef{URL: "https://cdn.example.test/clip.mp4"})
	if err != nil || f.assetID == "" || f.seconds != 4 || received != total {
		t.Fatalf("asset=%s seconds=%d received=%d error=%v", f.assetID, f.seconds, received, err)
	}
}

type zeroBytes struct{}

func (zeroBytes) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestProtocolResultLength(t *testing.T) {
	for _, tc := range []struct {
		total, limit int64
		valid        bool
	}{
		{0, 4, true}, {4, 4, true}, {0, 3, false}, {5, 8, false}, {3, 8, false}, {media.MaxVideoBytes + 1, media.MaxVideoBytes, false},
	} {
		reader := &resultReader{src: strings.NewReader("data"), total: tc.total, limit: tc.limit}
		_, err := io.Copy(io.Discard, reader)
		var post *provider.MediaPostProcessingError
		if (err == nil) != tc.valid || err != nil && (!errors.As(err, &post) || post.Stage != provider.MediaPostProcessingDownload) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestProtocolPendingArtifactDoesNotResubmit(t *testing.T) {
	var sends, polls atomic.Int32
	a, c, _ := protocolFixture(t, func(req *hatch.AppRequest) (int, []byte) {
		switch {
		case req.Path == "/chat/stream":
			sends.Add(1)
			return 200, []byte(`{"message_id":"m"}`)
		case strings.HasPrefix(req.Path, "/chat/history?"):
			polls.Add(1)
			return 200, []byte(`{"events":[{"event":"message.user","message_id":"m"},{"event":"delta.presentation","payload":{"videos":[{"path":"workspace/video.mp4"}]}},{"event":"turn.completed"}]}`)
		case req.Path == "/media/raw/workspace/video.mp4" && polls.Load() > 1:
			return 200, referenceMP4(4000, "isom")
		}
		return 404, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := a.GenerateVideo(ctx, provider.VideoRequest{Credential: c, Prompt: "draw", JobID: "pending"})
	if err != nil || result.AssetID == "" || polls.Load() != 2 || sends.Load() != 1 {
		t.Fatalf("result %+v polls %d sends %d err %v", result, polls.Load(), sends.Load(), err)
	}
}

func TestFailedTurnCannotReturnPartialSuccess(t *testing.T) {
	for _, event := range []string{"turn.failed", "turn.cancelled", "turn.canceled"} {
		for _, text := range []string{"", "partial"} {
			data := fmt.Appendf(nil, `{"events":[{"event":"message.user","message_id":"m"},{"event":"message.assistant","text":%q},{"event":%q}]}`, text, event)
			if _, seen, err := readReply(data, "m", ""); !seen || err == nil || !provider.IsRequestScopedError(err) {
				t.Fatalf("event=%q err=%v", event, err)
			}
		}
	}
}
