package muse

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/model"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

func TestV2CatalogAndShape(t *testing.T) {
	routes := Routes()
	for _, id := range []string{"muse-image", "muse-image-2.0", "muse-video", "muse-video-2.0"} {
		seen := map[model.Capability]bool{}
		for _, r := range routes {
			if r.UpstreamModel == id && r.PublicID == "muse/"+id && r.Enabled {
				seen[r.Capability] = true
			}
		}
		if strings.Contains(id, "image") {
			if !seen[model.CapabilityImage] || !seen[model.CapabilityImageEdit] {
				t.Fatalf("%s: %v", id, seen)
			}
		} else if !seen[model.CapabilityVideo] {
			t.Fatalf("%s missing", id)
		}
	}
	a := &Adapter{}
	registry := provider.NewRegistry(a)
	for _, tc := range []struct {
		size, ratio string
		dur, want   int
	}{
		{"2560x1080", "21:9", 45, 30}, {"16:9", "16:9", 0, 6}, {"1080x1920", "9:16", 2, 4}, {"3:2", "4:3", 25, 25}, {"900x1200", "3:4", 4, 4}, {"900x900", "1:1", 30, 30},
	} {
		for _, id := range []string{modelVideo, modelVideo2} {
			for _, op := range []provider.VideoOperation{provider.VideoOperationGenerate, provider.VideoOperationEdit, provider.VideoOperationExtend} {
				got, err := registry.NormalizeVideoRequest(a.Provider(), provider.VideoRequestOptions{Operation: op, UpstreamModel: id, AspectRatio: tc.size, Duration: tc.dur})
				if err != nil || got.Duration != tc.want || got.AspectRatio != tc.ratio || got.Resolution != "720p" {
					t.Fatalf("%s %s: %+v %v", id, op, got, err)
				}
			}
		}
	}
	if _, err := registry.NormalizeVideoRequest(a.Provider(), provider.VideoRequestOptions{Operation: provider.VideoOperationEdit, ReferenceImages: 9, AudioFiles: 1}); !errors.Is(err, provider.ErrVideoParameterInvalid) {
		t.Fatalf("missing source from limit: %v", err)
	}
}

func TestV2MixedEditAndExtension(t *testing.T) {
	var job mediaJob
	a, c, _ := newTestAdapter(t, &fakeEngine{generate: func(got mediaJob) (mediaFile, error) {
		job = got
		return mediaFile{Data: []byte("result"), MIME: "video/mp4"}, nil
	}})
	a.fetchRemote = func(context.Context, string, int64) ([]byte, error) { return referenceWAV(), nil }
	img := referenceURI("image/png", []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"))
	clip := referenceURI("video/mp4", referenceMP4(6000, "isom"))
	r := provider.VideoRequest{Credential: c, Model: modelVideo2, Operation: provider.VideoOperationEdit, VideoURL: clip, ReferenceURLs: []string{img}, AudioURLs: []string{"https://example.test/a.wav"}, Duration: 25, AspectRatio: "21:9", Prompt: "match @Audio1"}
	if _, err := a.GenerateVideo(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if len(job.Inputs) != 3 || job.Inputs[0].MIME != "video/mp4" || job.Inputs[1].MIME != "image/png" || !strings.HasPrefix(job.Inputs[2].MIME, "audio/") {
		t.Fatalf("wrong edit upload order: %v", job.Inputs)
	}
	for _, s := range []string{"Edit @Video1, do not continue it", "21:9 ultra-wide", "25 seconds", "@Video1 = attachment 1", "@Image1 = attachment 2", "@Audio1 = attachment 3"} {
		if !strings.Contains(job.Prompt, s) {
			t.Fatalf("missing %q in %s", s, job.Prompt)
		}
	}
	r.Operation = provider.VideoOperationExtend
	if _, err := a.GenerateVideo(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if job.Inputs[0].MIME != "image/png" || !strings.Contains(job.Prompt, "Continue seamlessly from the end of @Video1") || !strings.Contains(job.Prompt, "@Video1 = attachment 2") {
		t.Fatal(job.Prompt)
	}
	r.VideoURL = ""
	if _, err := a.GenerateVideo(t.Context(), r); err == nil {
		t.Fatal("missing source accepted")
	}
	if _, err := a.EditImage(t.Context(), provider.ImageEditRequest{Credential: c, ImageURLs: []string{img, img}, Prompt: "combine"}); err != nil || !strings.Contains(job.Prompt, "[图2] / @Image2 = attachment 2") {
		t.Fatalf("edit prompt %q %v", job.Prompt, err)
	}
}

func TestVideoDailyQuotaDoesNotBlockWeeklyUsage(t *testing.T) {
	for _, text := range []string{"通道仍返回滚动 24 小时视频额度已耗尽，没有成片文件返回。", "当前视频额度已用完，额度恢复后自动生成并交付这一版。", "Sorry, your rolling 24h video quota is exhausted.", "Daily video limit reached."} {
		var w mediaTextWait
		now := time.Now()
		st := mediaState{chatState: chatState{MD: text}}
		job := mediaJob{Kind: mediaVideo}
		if err := w.failure(t.Context(), st, now, job, true); err != nil {
			t.Fatal(err)
		}
		err := classify(w.failure(t.Context(), st, now.Add(mediaQuietPeriod), job, true))
		var limited *videoQuotaError
		if !errors.As(err, &limited) || provider.ErrorHTTPStatusOrZero(err) != 429 || len(limited.ExhaustedVideoModels()) != 2 {
			t.Fatalf("%s: %v", text, err)
		}
	}
	if videoQuotaText.MatchString("滚动 24 小时视频额度已恢复，视频已生成，等待附件加载。") {
		t.Fatal("quota recovery mistaken for rejection")
	}
}

func TestDeliveredVideoDurationFromContainer(t *testing.T) {
	for _, tc := range []struct {
		ticks uint32
		want  int
	}{{15000, 15}, {6004, 6}, {0, 0}, {90000, 0}} {
		a, c, _ := newTestAdapter(t, &fakeEngine{generate: func(job mediaJob) (mediaFile, error) {
			return mediaFile{Data: referenceMP4(tc.ticks, "isom"), MIME: "application/octet-stream"}, nil
		}})
		got, err := a.GenerateVideo(t.Context(), provider.VideoRequest{Credential: c, JobID: "clip", Prompt: "test", Duration: 10})
		if err != nil || got.Seconds != tc.want || got.ContentType != "video/mp4" {
			t.Fatalf("ticks=%d result=%+v err=%v", tc.ticks, got, err)
		}
	}
}
