package muse

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/CoolkHz/muse-protocol-go/hatch"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/pkg/mediafile"
)

// Use the same opt-in Cookie-Editor fixture as the browser tests. Select
// exactly one case so a package test cannot accidentally spend on all of them.
// Only usage runs without MUSE_LIVE_SPEND=1. Never log response bodies,
// signed URLs, credentials, or a transport error containing the request URL.
func TestLiveProtocol(t *testing.T) {
	mode := os.Getenv("MUSE_LIVE_PROTOCOL")
	switch mode {
	case "":
		t.Skip("MUSE_LIVE_PROTOCOL not set")
	case "usage", "chat", "image", "video", "video-limit":
	default:
		t.Fatal("invalid live protocol case")
	}
	input := liveSession(t, mode != "usage")
	a, cred, _ := newTestAdapter(t, &fakeEngine{})
	a.UpdateConfig(Config{})
	a.sessionURL = "https://muse.ai/api/session"
	var err error
	cred.EncryptedAccessToken, err = a.encryptJar(input.Cookies)
	if err != nil {
		t.Fatal("cannot prepare live session")
	}
	cred.EncryptedRefreshToken = cred.EncryptedAccessToken
	ctx := t.Context()
	switch mode {
	case "usage":
		var snapshot provider.QuotaSnapshot
		snapshot, err = a.SyncQuota(ctx, cred)
		if err == nil {
			if len(snapshot.Windows) == 0 || snapshot.Windows[0].Mode != quotaModeWeekly {
				t.Fatal("missing weekly usage")
			}
			w := snapshot.Windows[0]
			t.Logf("weekly used %.2f%%; reset known=%t; extra known=%t", w.UsagePercent, w.ResetAt != nil, len(snapshot.Windows) > 1)
		}
	case "chat":
		turn := chatTurn{
			Prompt: "Read both text attachments. Reply with just their two lines, in order, without quotes.",
			Inputs: []attachment{
				{Name: "first.txt", MIME: "text/plain", Data: []byte("ALPHA-731 out of credits")},
				{Name: "second.txt", MIME: "text/plain", Data: []byte("BETA-946 额度不足"), RequiresFileRef: true},
			},
		}
		err = a.withSession(ctx, cred, func(ctx context.Context, s session) error {
			text, err := a.client().Chat(ctx, s, turn, nil)
			if err == nil && (!strings.Contains(text, "ALPHA-731") || !strings.Contains(text, "BETA-946") || !strings.Contains(text, "out of credits") || !strings.Contains(text, "额度不足")) {
				t.Fatal("reply did not contain both attachment markers and quoted quota phrases")
			}
			return err
		})
	case "image":
		err = a.withSession(ctx, cred, func(ctx context.Context, s session) error {
			f, err := a.client().Generate(ctx, s, mediaJob{Kind: mediaImage, Prompt: "Generate one image of a green leaf on white paper. Reply with the image."})
			if err == nil {
				if len(f.Data) == 0 || f.Width == 0 || f.Height == 0 {
					t.Fatal("empty image")
				}
				t.Logf("image %dx%d %d bytes", f.Width, f.Height, len(f.Data))
				saveLive("protocol-image"+extension(f.MIME), f.Data)
			}
			return err
		})
	case "video", "video-limit":
		store, _ := videoArchive(t)
		a.assets = store
		var result provider.VideoResult
		result, err = a.GenerateVideo(ctx, provider.VideoRequest{Credential: cred, Operation: provider.VideoOperationGenerate, JobID: "live", Duration: 4, Prompt: "A single green leaf gently sways in the breeze against a blue sky."})
		if mode == "video-limit" {
			var limited *videoQuotaError
			if errors.As(err, &limited) && limited.VideoQuotaReason() == account.MuseVideoWeekLimit && !limited.SafeToResubmit() {
				t.Log("weekly video limit; no replay")
				return
			}
			if err == nil {
				t.Fatal("expected video limit but received a video")
			}
		} else if err == nil {
			if result.AssetID == "" {
				t.Fatal("no video archived")
			}
			asset, body, err := store.OpenVideo(ctx, result.AssetID)
			if err != nil {
				t.Fatal("archived video cannot be opened")
			}
			defer body.Close()
			t.Logf("video archived, %s, %ds, %d bytes", result.ContentType, result.Seconds, asset.SizeBytes)
			if os.Getenv("MUSE_LIVE_OUT") != "" {
				data, err := io.ReadAll(body)
				if err != nil {
					t.Fatal("video read failed")
				}
				ext, _ := mediafile.VideoExtension(result.ContentType)
				saveLive("protocol-video"+ext, data)
			}
		}
	}
	if err != nil {
		var he *hatch.HandshakeError
		if errors.As(err, &he) {
			t.Fatalf("gateway handshake status %d (%T)", he.Status, he.Err)
		}
		var known *museError
		if errors.As(classify(err), &known) {
			t.Fatalf("%s: %s (%d)", mode, known.code, known.status)
		}
		t.Fatalf("%s: %T (status %d)", mode, err, provider.ErrorHTTPStatusOrZero(err))
	}
}
