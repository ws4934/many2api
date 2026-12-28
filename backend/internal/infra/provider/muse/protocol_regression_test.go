package muse

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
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

func TestProtocolVideoStartNoticeWaitsPastGrace(t *testing.T) {
	const history = `{"events":[{"event":"message.user","message_id":"m"},{"event":"message.assistant","payload":{"status":"completed","text":"Making your 30-second cafe clip now."}}`
	for _, end := range []string{"", `,{"event":"turn.completed"}`} {
		reply, seen, err := readReply([]byte(history+end+`]}`), "m", mediaVideo)
		if err != nil || !seen || !reply.done {
			t.Fatalf("reply=%+v err=%v", reply, err)
		}
		var wait mediaTextWait
		start := time.Now()
		job := mediaJob{Kind: mediaVideo}
		for _, sec := range []int{0, 15, 90, 105, 180} {
			if err := wait.protocolFailure(t.Context(), job, reply, start, start.Add(time.Duration(sec)*time.Second)); err != nil {
				t.Fatalf("turn completed=%t after %ds: %v", reply.completed, sec, err)
			}
		}
		reply.text = "I cannot generate that video."
		changed := start.Add(4 * time.Minute)
		if err := wait.protocolFailure(t.Context(), job, reply, changed, changed); err != nil {
			t.Fatal(err)
		}
		var refusal *textOnlyError
		if err := wait.protocolFailure(t.Context(), job, reply, changed, changed.Add(mediaQuietPeriod)); !errors.As(err, &refusal) {
			t.Fatalf("later refusal lost: %v", err)
		}
	}
}

func TestProtocolVideoStartupNotReady(t *testing.T) {
	const cold = `{"ok":false,"error":{"code":"startup_not_ready","message":"chat.stream is not available until daemon startup completes"}}`
	const absent = `{"ok":false,"error":{"code":"not_found","message":"session not found"}}`
	for _, body := range []string{`{"error":{"code":"startup_not_ready"}}`, `{"ok":true,"error":{"code":"startup_not_ready"}}`, `{"ok":false,"message_id":"m","error":{"code":"startup_not_ready"}}`, cold + " broken", "startup_not_ready"} {
		if explicitRejection([]byte(body), "startup_not_ready") {
			t.Fatalf("ambiguous response authorized replay: %s", body)
		}
	}
	for _, tc := range []struct {
		name   string
		status int
		body   string
		sends  int32
	}{
		{"confirmed cold start", 404, absent, 2},
		{"existing thread", 200, `{"events":[{"event":"message.user"}]}`, 1},
		{"unknown 404", 404, "not found", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends, polls, uploads atomic.Int32
			var original []byte
			a, c, _ := protocolFixture(t, func(req *hatch.AppRequest) (int, []byte) {
				switch {
				case req.Path == "/fs/write":
					uploads.Add(1)
					return 200, nil
				case req.Path == "/fs/delete":
					return 200, nil
				case req.Path == "/chat/stream":
					if sends.Add(1) == 1 {
						original = bytes.Clone(req.Body)
						return 502, []byte(cold)
					}
					if !bytes.Equal(original, req.Body) {
						t.Error("changed thread, node, or attachments")
					}
					return 200, []byte(`{"message_id":"m"}`)
				case strings.HasPrefix(req.Path, "/chat/history?"):
					if polls.Add(1) == 1 {
						return tc.status, []byte(tc.body)
					}
					return 200, []byte(`{"events":[{"event":"message.user","message_id":"m"},{"event":"delta.presentation","payload":{"videos":[{"path":"workspace/movie.mp4"}]}},{"event":"turn.completed"}]}`)
				case req.Path == "/media/raw/workspace/movie.mp4":
					return 200, referenceMP4(6000, "isom")
				}
				t.Errorf("unexpected route %s", req.Path)
				return 500, nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			var checkpoints []string
			result, err := a.GenerateVideo(ctx, provider.VideoRequest{Credential: c, Prompt: "cafe", JobID: "startup",
				ReferenceVideoURLs: []string{referenceURI("video/mp4", referenceMP4(3000, "isom"))},
				SaveCheckpoint:     func(s string) error { checkpoints = append(checkpoints, s); return nil }})
			if err != nil || result.Seconds != 6 || sends.Load() != tc.sends || uploads.Load() != 1 || len(checkpoints) != 2 || !strings.Contains(checkpoints[1], "/thread/") {
				t.Fatalf("result=%+v err=%v sends=%d uploads=%d checkpoints=%v", result, err, sends.Load(), uploads.Load(), checkpoints)
			}
		})
	}
}

func TestProtocolVideoGatewayRecovery(t *testing.T) {
	plain := "Bad gateway\n" + strings.Repeat("服务异常", 1700) + "\ntrace-end\n"
	for _, status := range []int{200, 502, 503, 504} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var sends, polls atomic.Int32
			var thread string
			a, c, _ := protocolFixture(t, func(req *hatch.AppRequest) (int, []byte) {
				switch {
				case req.Path == "/chat/stream":
					sends.Add(1)
					var body struct {
						Thread string `json:"session_id"`
					}
					if json.Unmarshal(req.Body, &body) != nil || body.Thread == "" {
						t.Error("missing session id")
					}
					thread = body.Thread
					if status == 502 {
						return status, []byte(plain)
					}
					if status != 200 {
						return status, []byte(`{"message_id":"not-a-receipt"}`)
					}
					return 200, []byte(`{"message_id":"m"}`)
				case strings.HasPrefix(req.Path, "/chat/history?"):
					if !strings.Contains(req.Path, "session_id="+thread) {
						t.Error("polled another thread")
					}
					const history = `{"events":[{"event":"message.user","message_id":"m"},{"event":"message.assistant","payload":{"status":"completed","text":"Making your 30-second cafe clip now."}},{"event":"turn.completed"}`
					switch polls.Add(1) {
					case 1:
						if status == 502 {
							return 404, nil
						}
						return 502, nil
					case 2:
						return 200, []byte(history + `]}`)
					default:
						return 200, []byte(history + `,{"event":"delta.presentation","payload":{"videos":[{"path":"workspace/cafe.mp4"}]}}]}`)
					}
				case req.Path == "/media/raw/workspace/cafe.mp4":
					return 200, referenceMP4(30000, "isom")
				}
				t.Errorf("unexpected path %s", req.Path)
				return 500, nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			var stages []string
			ctx = provider.WithVideoDiagnostics(ctx, func(stage, method, path string, resp provider.DiagnosticResponse) {
				stages = append(stages, stage)
				if stage == "video_submit" && (resp.StatusCode != status || method != "POST" || path != "/chat/stream" ||
					resp.BodyTruncated || status == 502 && string(resp.Body) != plain) {
					t.Errorf("submission status=%d path=%s length=%d truncated=%t", resp.StatusCode, path, len(resp.Body), resp.BodyTruncated)
				}
			})
			var cp string
			result, err := a.GenerateVideo(ctx, provider.VideoRequest{Credential: c, Prompt: "cafe", Duration: 30, JobID: "cafe", SaveCheckpoint: func(s string) error { cp = s; return nil }})
			if err != nil || result.AssetID == "" || result.Seconds != 30 || sends.Load() != 1 || polls.Load() != 3 || !strings.Contains(cp, "/thread/") {
				t.Fatalf("result=%+v err=%v sends=%d polls=%d checkpoint=%q", result, err, sends.Load(), polls.Load(), cp)
			}
			want := "video_history"
			if status != 200 {
				want = "video_submit,video_history"
			}
			if strings.Join(stages, ",") != want {
				t.Fatalf("lost recovered diagnostics: %v", stages)
			}
		})
	}
}

func TestProtocolVideoFailureOnlyRecordsUpstreamEvent(t *testing.T) {
	a, c, _ := protocolFixture(t, func(req *hatch.AppRequest) (int, []byte) {
		if req.Path == "/chat/stream" {
			return 200, []byte(`{"message_id":"m"}`)
		}
		return 200, []byte(`{"events":[{"event":"message.user","message_id":"m","text":"private input"},{"event":"turn.failed","payload":{"error":{"code":"render_failure","details":"failed on frame 123"}}}]}`)
	})
	var body string
	ctx := provider.WithVideoDiagnostics(t.Context(), func(stage, method, path string, resp provider.DiagnosticResponse) {
		if stage != "video_reply" || resp.StatusCode != 200 || method != "GET" || path != "/chat/history" {
			t.Errorf("reply: %s %s %s %d", stage, method, path, resp.StatusCode)
		}
		body = string(resp.Body)
	})
	_, err := a.GenerateVideo(ctx, provider.VideoRequest{Credential: c, Prompt: "private input"})
	if err == nil || strings.Contains(err.Error(), "frame 123") || strings.Contains(body, "private input") ||
		!strings.Contains(body, "render_failure") || !strings.Contains(body, "frame 123") {
		t.Fatalf("err=%v body=%s", err, body)
	}
}

func TestProtocolVideoTimeoutRecordsLastReply(t *testing.T) {
	a, c, _ := protocolFixture(t, func(req *hatch.AppRequest) (int, []byte) {
		if req.Path == "/chat/stream" {
			return 200, []byte(`{"message_id":"m"}`)
		}
		return 200, []byte(`{"events":[{"event":"message.user","message_id":"m","text":"private input"},{"event":"message.assistant","payload":{"status":"completed","text":"Making your clip now."}},{"event":"new.delivery","payload":{"data":"private payload"}}]}`)
	})
	var stage, body string
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ctx = provider.WithVideoDiagnostics(ctx, func(s, _, _ string, resp provider.DiagnosticResponse) { stage, body = s, string(resp.Body) })
	_, err := a.GenerateVideo(ctx, provider.VideoRequest{Credential: c, Prompt: "private input"})
	if err == nil || stage != "video_timeout" || !strings.Contains(body, "Making your clip now.") || !strings.Contains(body, `"new.delivery":1`) || strings.Contains(body, "private") {
		t.Fatalf("stage=%q body=%s err=%v", stage, body, err)
	}
}

func TestProtocolVideoUnconfirmedSubmission(t *testing.T) {
	var sends, polls atomic.Int32
	a, c, _ := protocolFixture(t, func(req *hatch.AppRequest) (int, []byte) {
		switch {
		case req.Path == "/chat/stream":
			sends.Add(1)
			return 502, nil
		case strings.HasPrefix(req.Path, "/chat/history?"):
			polls.Add(1)
			return 503, nil
		}
		t.Errorf("unexpected request %s", req.Path)
		return 500, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var cp string
	_, err := a.GenerateVideo(ctx, provider.VideoRequest{Credential: c, Prompt: "test", SaveCheckpoint: func(s string) error { cp = s; return nil }})
	stage, _ := provider.VideoErrorStage(err)
	if stage != provider.VideoStageSubmitted || !provider.IsRequestScopedError(err) || provider.ErrorHTTPStatusOrZero(err) != 502 ||
		!strings.Contains(cp, "/thread/") || sends.Load() != 1 || polls.Load() != 4 {
		t.Fatalf("stage=%s err=%v checkpoint=%q sends=%d polls=%d", stage, err, cp, sends.Load(), polls.Load())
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
