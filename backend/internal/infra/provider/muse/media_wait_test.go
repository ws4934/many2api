package muse

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

func TestMediaTextWaitReportsAndRefusals(t *testing.T) {
	for _, tc := range []struct {
		text    string
		refusal bool
	}{
		{"Your video is ready.", false},
		{"The video has been generated successfully. Video not found", false},
		{"视频已生成，规格正好：720x1280 竖屏、时长 6 秒。 Video not found", false},
		{"视频生成好了，时长6秒。", false},
		{"已生成，等待附件加载。", false},
		{"已按你本轮上传的那张图作为第一帧生成，未做任何后期处理。已核对：720x1280，9:16 竖屏，时长 10.00 秒。", false},
		{"我已经按照原图用作首帧参考图生成了视频。", false},
		{"已按你上传的那张图作为第一帧生成提示词。", true},
		{"是否已按你上传的那张图作为第一帧生成？", true},
		{"已按你上传的那张图作为第一帧生成，但未能提供视频。", true},
		{"verified generated artifact", false},
		{"Generating your video now.", false},
		{"Your image is ready.", false},
		{"视频没有生成成功，请重新尝试。", true},
		{"The video has not been generated successfully. Please try again.", true},
		{"Your video hasn't been generated. Please try again.", true},
		{"The video could not be generated.", true},
		{"The video couldn't be generated.", true},
		{"No video has been generated.", true},
		{"The video was generated, but the upload failed.", true},
		{"视频已生成，但随后处理失败，无法提供视频。", true},
		{"I can’t help with that.", true},
		{"Here is a description instead.", true},
	} {
		t.Run(tc.text, func(t *testing.T) {
			var wait mediaTextWait
			now := time.Now()
			st := mediaState{chatState: chatState{MD: tc.text}}
			if wait.textOnly(st, now) || wait.textOnly(st, now.Add(14*time.Second)) {
				t.Fatal("rejected before the quiet period")
			}
			for _, delay := range []time.Duration{15 * time.Second, 30 * time.Second, time.Minute} {
				if got := wait.textOnly(st, now.Add(delay)); got != tc.refusal {
					t.Fatalf("after %s: refusal=%v, want %v", delay, got, tc.refusal)
				}
			}
		})
	}
}

func TestMediaTextWaitActivityAndLaterFailure(t *testing.T) {
	now := time.Now()
	var wait mediaTextWait
	st := mediaState{chatState: chatState{MD: "Your video is ready."}}
	wait.textOnly(st, now)
	st.MD = "The upload failed."
	if wait.textOnly(st, now.Add(30*time.Second)) {
		t.Fatal("new text was not given a quiet period")
	}
	st.Stop = true
	if wait.textOnly(st, now.Add(time.Minute)) {
		t.Fatal("stopped while streaming")
	}
	st.Stop, st.Pending = false, 1
	if wait.textOnly(st, now.Add(90*time.Second)) {
		t.Fatal("stopped while attachment pending")
	}
	st.Pending = 0
	if !wait.textOnly(st, now.Add(105*time.Second)) {
		t.Fatal("explicit failure was not returned")
	}
}

func TestMediaOutageRequiresConfirmedNoOutputForRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	for _, tc := range []struct {
		text        string
		busy, retry bool
	}{
		{"没能生成出来，视频服务现在过载了，报了 503，不是规格的问题。", true, true},
		{"这次没生成成功 — 视频生成服务暂时过载（503），没有产出视频文件。", true, true},
		{"视频生成服务暂时不可用，这次没能生成出来。", true, true},
		{"Failed to generate an image: backend is overloaded (503).", true, true},
		{"Sorry, the video service is overloaded right now (503). Please try again later.", true, false},
		{"The upload failed; the service is temporarily unavailable.", true, false},
		{"由于地区限制，视频服务暂时不可用，没能生成。", false, false},
		{"Failed to generate: safety policy (HTTP 503).", false, false},
		{"额度不足，服务繁忙，未能生成。", false, false},
		{"Draw bus 503 instead.", false, false},
		{"The service is overloaded. No video was generated.", true, true},
		{"Service busy. No video was generated yet.", true, false},
		{"视频服务暂时不可用，尚未生成。", true, false},
		{"已生成图片，但下载服务过载，未能生成预览。", true, false},
	} {
		t.Run(tc.text, func(t *testing.T) {
			var w mediaTextWait
			st := mediaState{chatState: chatState{MD: tc.text}}
			start := time.Now()
			job := mediaJob{Kind: mediaImage}
			if err := w.failure(ctx, st, start, job, false); err != nil {
				t.Fatal("no quiet period")
			}
			if tc.retry && w.failure(ctx, st, start.Add(25*time.Second), job, false) != nil {
				t.Fatal("no backoff")
			}
			err := w.failure(ctx, st, start.Add(36*time.Second), job, false)
			var busy *mediaBusyError
			if err == nil || errors.As(err, &busy) != tc.busy || (busy != nil && busy.retry != tc.retry) {
				t.Fatalf("failure=%#v", err)
			}
			resp, err := mediaFailure(err, true)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if tc.busy && resp.StatusCode != 503 || !tc.busy && resp.StatusCode != 422 {
				t.Fatalf("status=%d", resp.StatusCode)
			}
		})
	}
}

func TestBusyTurnStopsAtOneRetryAndHonorsCheckpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	short, stop := context.WithTimeout(ctx, 2*time.Minute)
	defer stop()
	for _, tc := range []struct {
		name                                         string
		resume, reported, checkpoint, pending, short bool
		want                                         int
	}{
		{"fresh", false, true, true, false, false, 2},
		{"resumed", true, true, true, false, false, 1},
		{"unknown thread", false, false, true, false, false, 1},
		{"no checkpoint", false, true, false, false, false, 1},
		{"attachment appeared", false, true, true, true, false, 1},
		{"short budget", false, true, true, false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := ctx
			if tc.short {
				budget = short
			}
			job := mediaJob{Kind: mediaVideo}
			if tc.resume {
				job.Thread = "/thread/existing"
			}
			if tc.checkpoint {
				job.BeforeRetry = func() error { return nil }
			}
			calls := 0
			err := runMediaTurns(budget, job, func(turn mediaJob) error {
				calls++
				var w mediaTextWait
				start := time.Now()
				st := mediaState{chatState: chatState{MD: "视频生成服务暂时过载，未能生成。"}}
				if tc.pending {
					st.Pending = 1
				}
				w.failure(budget, st, start, turn, tc.reported)
				st.Pending = 0
				return w.failure(budget, st, start.Add(time.Minute), turn, tc.reported)
			})
			if calls != tc.want || !provider.IsRequestScopedError(classify(err)) || provider.ErrorHTTPStatusOrZero(classify(err)) != 503 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}
