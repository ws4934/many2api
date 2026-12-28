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
		{"Making your 30-second cafe clip now.", false},
		{"I’m making your 30-second vertical café video now.", false},
		{"Got it — animating that stick figure wave from your still, 16:9, 6 seconds, fixed camera.", false},
		{"Got it — making your 6-second 16:9 clip from that still, static camera on white with the scarf figure hugging the pillow tighter, glancing back, then turning away while the other keeps scrolling.", false},
		{"Making your 6-second 16:9 video from that frame — colleague sets the box on top, stack wobbles, scarf figure balancing with trembling knees and that awkward smile, all on pure white with a locked-off camera.", false},
		{"Making your 6-second 16:9 video from that frame — scarf figure shaking its pointing finger angrily while the outlined people flinch and lean back, locked-off on pure white.", false},
		{"Got it — animating that figure from your still. The render failed.", true},
		{"Animating this still would need a clearer source.", true},
		{"Making a video of real people is against my guidelines.", true},
		{"Making a video script from that frame.", true},
		{"Making your clip now. The render failed.", true},
		{"Making your clip now. Sorry, I can't make the clip.", true},
		{"Making your clip now. Do you want subtitles?", true},
		{"I can help with making a video script instead.", true},
		{"Making your video script now.", true},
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

func TestMediaRefusalMessage(t *testing.T) {
	const reply = "I can't make this clip."
	err := classify(&textOnlyError{Text: reply})
	if err.Error() != "Muse 没有生成文件，回复："+reply || provider.ErrorHTTPStatusOrZero(err) != 422 {
		t.Fatalf("unexpected refusal: %v", err)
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

func TestMuseMediaLimitAndLateAttachment(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		text                       string
		image, limited, safe, wait bool
	}{
		{"已按纯文本全新生成启动：16:9 横屏、严格 5 秒、720p。生成完成后我会核验尺寸和时长，再把成品文件发给你。", false, false, false, true},
		{"已开始使用内置视频通道生成，预计需要 2 分钟。", false, false, false, true},
		{"这条现在还是生成不了：内置视频通道的滚动 24 小时额度仍在耗尽周期内，我没有重复探额度。", false, true, false, false},
		{"按 brief 纯文本全新生成：16:9 横屏。", false, false, false, true},
		{"按 brief 纯文本全新生成：请确认是否开始？", false, false, false, false},
		{"按 brief 纯文本全新生成：但生成失败。", false, false, false, false},
		{"视频额度已用完，未生成视频，未扣费。", false, true, true, false},
		{"视频额度已用完，恢复后自动生成。", false, true, false, false},
		{"图片额度已用完，未生成图片，未扣费。", true, true, true, false},
		{"You've reached your daily image generation limit.", true, true, false, false},
		{"Daily image limit reached. No image was generated and no credits were charged.", true, true, true, false},
		{"圖片額度已用完。", true, true, false, false},
		{"图片额度已用完。", false, false, false, false},
		{"每周额度已用完。", true, false, false, false},
	} {
		t.Run(tc.text, func(t *testing.T) {
			var w mediaTextWait
			st := mediaState{chatState: chatState{MD: tc.text}}
			job := mediaJob{Kind: mediaVideo}
			if tc.image {
				job.Kind = mediaImage
			}
			if err := w.failure(t.Context(), st, now, job, true); err != nil {
				t.Fatal(err)
			}
			err := w.failure(t.Context(), st, now.Add(2*time.Minute), job, true)
			var q interface{ SafeToResubmit() bool }
			if (err == nil) != tc.wait || errors.As(err, &q) != tc.limited || tc.limited && (q.SafeToResubmit() != tc.safe || provider.ErrorHTTPStatusOrZero(err) != 429) {
				t.Fatalf("error=%v, quota=%#v", err, q)
			}
			if !tc.safe {
				return
			}
			job.Thread = "/thread/resumed"
			if err = w.failure(t.Context(), st, now.Add(3*time.Minute), job, true); !errors.As(err, &q) || q.SafeToResubmit() {
				t.Fatalf("resumed %v", err)
			}
			st.Poster = "video-preview"
			if err = w.failure(t.Context(), st, now.Add(4*time.Minute), job, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMuseQuotaRetryRequiresClearedCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		safe, failSave, resume bool
		want                   provider.VideoStage
	}{
		{true, false, false, provider.VideoStageCreate}, {false, false, false, provider.VideoStagePoll}, {true, true, false, provider.VideoStageSubmitted}, {true, false, true, provider.VideoStagePoll},
	} {
		fake := &fakeEngine{generate: func(job mediaJob) (mediaFile, error) {
			if job.Thread == "" {
				job.OnSent()
				if err := job.OnThread("/thread/v1"); err != nil {
					return mediaFile{}, err
				}
			}
			return mediaFile{}, &videoQuotaError{safe: tc.safe}
		}}
		adapter, c, _ := newTestAdapter(t, fake)
		saved := ""
		if tc.resume {
			saved = `{"thread":"/thread/v1"}`
		}
		_, err := adapter.GenerateVideo(t.Context(), provider.VideoRequest{Credential: c, Prompt: "test", JobID: "job", Checkpoint: saved, SaveCheckpoint: func(cp string) error {
			if tc.failSave && cp == "" {
				return errors.New("write failed")
			}
			saved = cp
			return nil
		}})
		if stage, _ := provider.VideoErrorStage(err); stage != tc.want || (saved == "") != (tc.want == provider.VideoStageCreate) {
			t.Fatalf("%+v: %s saved=%q err=%v", tc, stage, saved, err)
		}
	}
}

func TestMuseVideoWeekDenials(t *testing.T) {
	for _, text := range []string{
		"403 提示近7天额度用完", "内置视频通道的近 7 天额度已耗尽", "视频生成近7天额度已用完",
		"You've reached your video generation limit for the past 7 days.", "403: weekly video limit reached.",
		"Your 7 day video limit has been reached.", "过去 7 天视频生成上限已达到。",
	} {
		err := mediaLimitError(mediaVideo, text, false)
		var q *videoQuotaError
		if !errors.As(err, &q) || !q.weekly || q.SafeToResubmit() || q.VideoQuotaReason() != "muse_video_7d_limit" || provider.ErrorHTTPStatusOrZero(err) != 429 {
			t.Fatalf("%q: %#v", text, err)
		}
		if mediaLimitError(mediaImage, text, false) != nil {
			t.Fatal("video blocked images")
		}
	}
	for _, text := range []string{"403 Forbidden", "403 地区限制", "近7天额度已恢复，视频已生成", "最近7天视频已生成 3 次", "图片近7天额度已用完", "本周额度已用完", "Your weekly account limit has been reached."} {
		if err := mediaLimitError(mediaVideo, text, false); err != nil {
			t.Fatalf("%q: %v", text, err)
		}
	}
}

func TestMuseWeeklyBannerAfterImageSendDisallowsReplay(t *testing.T) {
	r, err := mediaFailure(errQuotaExhausted, true)
	if err != nil || r == nil || r.StatusCode != 429 || r.Header.Get("X-Should-Retry") != "false" {
		t.Fatalf("response=%v err=%v", r, err)
	}
	r.Body.Close()
}
