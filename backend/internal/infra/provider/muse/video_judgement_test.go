package muse

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/hatch"

	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

const quotaBanner = `{"event":"delta.presentation","payload":{"id":"quota-notice-1","kind":"text_with_button","text":"You’ve reached your weekly video generation limit. Upgrade now to create more videos."}}`

func announced(text string) string {
	return fmt.Sprintf(`{"events":[{"event":"message.user","message_id":"m"},{"event":"message.assistant","payload":{"status":"completed","text":%q}}`, text)
}

// Replies observed in production. The files came between 2 and 23 minutes later.
func TestVideoRepliesAreJudgedByOutcome(t *testing.T) {
	nested := func(text string) string {
		return fmt.Sprintf(`,{"event":"message.assistant","payload":{"reply_to_message_id":"r","status":"completed","text":%q}}`, text)
	}
	for _, tc := range []struct {
		name, history string
		failsAfter    time.Duration // 0: keeps waiting
	}{
		{"brief repeated", announced("Got it — animating that stick figure wave from your still, 16:9, 6 seconds, fixed camera."), 0},
		{"brief accepted", announced("On it — 10 seconds, 9:16 portrait, starting from your image."), 0},
		{"chinese", announced("正在生成，停着的车里副驾问、他答这段，10秒竖屏。"), 0},
		{"unfamiliar wording", announced("The scarf figure turns away, six seconds, white background."), neutralVideoGrace},
		{"refusal", announced("I can’t help with that."), 15 * time.Second},
		{"chinese refusal", announced("这段视频我做不出来。要不要换个方向？"), 15 * time.Second},
		{"failure reported later", announced("On it — 10 seconds, 9:16 portrait.") + nested("I couldn't generate the video, so no MP4 was produced."), 15 * time.Second},
		{"later chinese failure", announced("正在生成，10秒竖屏。") + nested("这条没生成出来，稍后可以再试。"), 15 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply, seen, err := readReply([]byte(tc.history+`]}`), "m", mediaVideo)
			if err != nil || !seen {
				t.Fatal(err)
			}
			var wait mediaTextWait
			start := time.Now()
			var failed time.Duration
			for at := time.Duration(0); at <= 29*time.Minute; at += 5 * time.Second {
				if err := wait.protocolFailure(t.Context(), mediaJob{Kind: mediaVideo}, reply, start, start.Add(at)); err != nil {
					failed = at
					break
				}
			}
			if tc.failsAfter == 0 && failed != 0 || tc.failsAfter != 0 && (failed < tc.failsAfter || failed > tc.failsAfter+30*time.Second) {
				t.Fatalf("failed after %s, want %s", failed, tc.failsAfter)
			}
		})
	}
}

func TestWeeklyLimitMovesToAnotherAccountOnlyWithoutFile(t *testing.T) {
	old := denialConfirmation
	denialConfirmation = 3 * time.Second
	t.Cleanup(func() { denialConfirmation = old })
	const file = `,{"event":"delta.presentation","payload":{"kind":"video","data":{"videos":[{"path":"workspace/a.mp4"}]}}}`
	for _, tc := range []struct {
		name, checkpoint string
		late             bool
		wantStage        provider.VideoStage
	}{
		{"denied", "", false, provider.VideoStageCreate},
		{"file arrives beside the banner", "", true, ""},
		{"resumed thread", `{"thread":"/thread/11111111-1111-4111-8111-111111111111"}`, false, provider.VideoStagePoll},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var polls, sends atomic.Int32
			a, c, _ := protocolFixture(t, func(req *hatch.AppRequest) (int, []byte) {
				switch {
				case req.Path == "/chat/stream":
					sends.Add(1)
					return 200, []byte(`{"message_id":"m"}`)
				case strings.HasPrefix(req.Path, "/chat/history?"):
					body := announced("Generating your 6-second square video from the attached image.") + "," + quotaBanner
					if polls.Add(1) > 1 && tc.late {
						body += file
					}
					return 200, []byte(body + `]}`)
				}
				return 200, referenceMP4(6000, "isom")
			})
			checkpoint := tc.checkpoint
			_, err := a.GenerateVideo(t.Context(), provider.VideoRequest{Credential: c, Prompt: "x", JobID: "j", Checkpoint: checkpoint, SaveCheckpoint: func(s string) error { checkpoint = s; return nil }})
			if tc.wantStage == "" {
				if err != nil {
					t.Fatal("delivered file was discarded", err)
				}
				return
			}
			var limit *videoQuotaError
			stage, _ := provider.VideoErrorStage(err)
			if !errors.As(err, &limit) || !limit.weekly || stage != tc.wantStage || limit.safe != (tc.wantStage == provider.VideoStageCreate) || (checkpoint == "") != limit.safe {
				t.Fatalf("stage=%s checkpoint=%q err=%#v", stage, checkpoint, err)
			}
		})
	}
}

func TestVideoWaitReconnectsWithoutResubmitting(t *testing.T) {
	old := videoReconnectDelay
	videoReconnectDelay = 10 * time.Millisecond
	t.Cleanup(func() { videoReconnectDelay = old })
	var polls, sends atomic.Int32
	a, c, _ := protocolFixture(t, func(req *hatch.AppRequest) (int, []byte) {
		switch {
		case req.Path == "/chat/stream":
			sends.Add(1)
			return 200, []byte(`{"message_id":"m"}`)
		case strings.HasPrefix(req.Path, "/chat/history?"):
			switch n := polls.Add(1); {
			case n == 1:
				return 200, []byte(announced("Making your 6-second 16:9 video now.") + `]}`)
			case n <= 5:
				return 503, nil
			}
			return 200, []byte(announced("Making your 6-second 16:9 video now.") + `,{"event":"delta.presentation","payload":{"kind":"video","data":{"videos":[{"path":"workspace/a.mp4"}]}}}]}`)
		}
		return 200, referenceMP4(6000, "isom")
	})
	if _, err := a.GenerateVideo(t.Context(), provider.VideoRequest{Credential: c, Prompt: "x", JobID: "j", SaveCheckpoint: func(string) error { return nil }}); err != nil || sends.Load() != 1 {
		t.Fatalf("sends=%d err=%v", sends.Load(), err)
	}
}

func TestEarlyLoginRenewalIsNotRepeatedByRetries(t *testing.T) {
	var taps atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session":
			w.WriteHeader(http.StatusForbidden)
		case "/api/auth/native/restart":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"csrf_token":"c","saved_accounts":[{"saved_account_id":"s"}]}`)
		case "/api/auth/native/one-tap-login":
			taps.Add(1)
			fmt.Fprint(w, `{"one_tap":"unavailable"}`)
		}
	}))
	defer site.Close()
	a, c, _ := newTestAdapter(t, &fakeEngine{})
	a.sessionURL = site.URL + "/api/session"
	encrypted, err := a.encryptJar([]cookie{
		{Name: cookieSession, Value: "old", Domain: ".muse.ai", Path: "/", Expires: float64(time.Now().Add(loginCookieAge - 6*24*time.Hour).Unix())},
		{Name: "__Host-hatch_one_tap", Value: "d", Domain: "muse.ai", HostOnly: true, Path: "/", Secure: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.EncryptedAccessToken, c.EncryptedRefreshToken = encrypted, encrypted
	for c.RefreshFailureCount = range 10 {
		if _, err := a.RefreshCredential(t.Context(), c); err == nil {
			t.Fatal("403 accepted")
		}
	}
	if taps.Load() != 1 {
		t.Fatalf("one-tap logins = %d", taps.Load())
	}
}
