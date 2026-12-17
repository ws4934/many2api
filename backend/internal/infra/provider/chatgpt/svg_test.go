package chatgpt

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

func TestWebStaticSVG(t *testing.T) {
	const doc = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 240 120"><circle cx="40" cy="40" r="12" fill="red"/></svg>`
	text, _ := json.Marshal("Here:\n" + doc)
	stream := fmt.Sprintf("data: {\"message\":{\"author\":{\"role\":\"assistant\"},\"channel\":\"final\",\"content\":{\"content_type\":\"text\",\"parts\":[%s]}}}\n\ndata: [DONE]\n\n", text)
	payloads := make(chan map[string]any, 1)
	server := answerUpstream(t, payloads, stream)
	defer server.Close()
	a, assets := newTestAdapter(t, server)
	o, err := provider.NewRegistry(a).NormalizeImageRequest(a.Provider(), provider.ImageRequestOptions{OutputFormat: "svg", UpstreamModel: "gpt-image-2.6"})
	if err != nil || o.QuotaMode != "reason" {
		t.Fatal("wrong quota", err)
	}
	c := testCredential(t, a, credentials{AccessToken: "fixture"})
	resp, err := a.GenerateImage(t.Context(), provider.ImageGenerationRequest{Credential: c, Model: "gpt-image-2.6", OutputFormat: "svg", Prompt: "red circle"})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("SVG response: %v %v", resp, err)
	}
	body := decodeBody(t, resp)
	if assets.saved != 1 || body["size"] != "240x120" || body["output_format"] != "svg" || body["data"].([]any)[0].(map[string]any)["b64_json"] != base64.StdEncoding.EncodeToString([]byte(doc)) {
		t.Fatal("wrong SVG output")
	}
	if (<-payloads)["model"] != "auto" {
		t.Fatal("not a text turn")
	}
	for _, bad := range []provider.ImageRequestOptions{{Edit: true, InputImages: 1, UpstreamModel: "gpt-image-2"}, {Streaming: true, UpstreamModel: "gpt-image-2"}, {UpstreamModel: "codex-gpt-image-2.6-flare"}} {
		bad.OutputFormat = "svg"
		if a.ValidateImageRequest(bad) == nil {
			t.Error("accepted unsupported SVG option")
		}
	}
}
