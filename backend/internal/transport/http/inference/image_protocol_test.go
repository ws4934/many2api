package inference

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/gin-gonic/gin"
)

// Measure transport parsing, normalization and redacted parameter capture, not
// provider work. Construct the payload once, outside the measured loop.
func BenchmarkImageEditProtocol(b *testing.B) {
	gin.SetMode(gin.TestMode)
	raw := make([]byte, 4<<20)
	copy(raw, "\x89PNG\r\n\x1a\n")
	var form bytes.Buffer
	w := multipart.NewWriter(&form)
	_ = w.WriteField("model", "m")
	_ = w.WriteField("prompt", "edit")
	file, _ := w.CreateFormFile("image[]", "a.png")
	_, _ = file.Write(raw)
	_ = w.Close()
	body := []byte(`{"model":"m","prompt":"edit","images":[{"image_url":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(raw) + `"}]}`)
	for _, tc := range []struct {
		name, typ string
		data      []byte
	}{{"multipart", w.FormDataContentType(), form.Bytes()}, {"json", "application/json", body}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(tc.data))
				c.Request.Header.Set("Content-Type", tc.typ)
				parsed, ok := readImageRequest(c, true)
				images := parsed.Images
				if !ok || len(images) != 1 || len(images[0]) != base64.StdEncoding.EncodedLen(len(raw))+len("data:image/png;base64,") {
					b.Fatal("invalid edit")
				}
			}
		})
	}
}

func TestImageProtocolMixedReferencesAndOptions(t *testing.T) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("image_url", "https://example.com/first")
	raw, _ := base64.StdEncoding.DecodeString(onePixelPNG)
	b := append(raw, bytes.Repeat([]byte{17}, 32768)...)
	f, _ := w.CreateFormFile("images[]", "second.png")
	_, _ = f.Write(b)
	_ = w.WriteField("image", `[{"url":"https://example.com/third"},{"image_url":{"url":"https://example.com/fourth"}}]`)
	_ = w.WriteField("mask", onePixelPNG)
	_ = w.WriteField("image[]", "https://example.com/fifth")
	for k, v := range map[string]string{"model": " Model ", "prompt": " recolor ", "size": " 512X512 ", "response_format": " B64_JSON ", "output_format": " WebP ", "quality": " HIGH ", "output_compression": " 0 ", "stream": " true ", "partial_images": "4", "n": "5"} {
		_ = w.WriteField(k, v)
	}
	_ = w.Close()
	req := httptest.NewRequest("POST", "/v1/images/edits", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	r, refs, _ := readImageEditForTest(t, req)
	want := []string{"https://example.com/first", "data:image/png;base64," + base64.StdEncoding.EncodeToString(b), "https://example.com/third", "https://example.com/fourth", "https://example.com/fifth"}
	if !slices.Equal(refs, want) {
		t.Fatalf("mixed reference order changed (%d entries)", len(refs))
	}
	in, problem := r.input(true)
	if problem != "" || in.MaskURL != onePixelDataURI || in.PublicModel != "Model" || in.Prompt != "recolor" || in.Size != "512x512" || in.ResponseFormat != "b64_json" || in.OutputFormat != "webp" || in.Quality != "high" || in.OutputCompression == nil || *in.OutputCompression != 0 || !in.Streaming || in.PartialImages != 3 || in.Count != 1 {
		t.Fatal("multipart options or mask not preserved")
	}
	r.Image, r.Images, r.ImageURL, r.Mask = nil, nil, nil, nil
	gen, problem := r.input(false)
	if problem != "" || gen.OutputFormat != in.OutputFormat || gen.Size != in.Size || gen.ResponseFormat != in.ResponseFormat || gen.Count != in.Count || gen.PartialImages != in.PartialImages {
		t.Fatalf("generation options diverge: %+v", gen)
	}
}

func TestImageProtocolRejectsIgnoredInputs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	NewHandler(nil, nil, 1<<20).Register(router.Group("/v1"))
	for _, tc := range []struct{ path, extra, want string }{
		{"generations", `"images":[{"url":"https://example.com/a"}]`, "/v1/images/edits"},
		{"generations", `"mask":"https://example.com/m"`, "/v1/images/edits"},
		{"generations", `"output_format":"GIF","stream":true`, "GIF"},
		{"edits", `"image":"https://example.com/a","output_format":"gif","output_compression":0`, "GIF"},
		{"edits", `"image":{"image_url":{"file_id":"file-1"}}`, "unsupported_parameter"},
		{"edits", `"image":"https://"`, "invalid_request"},
		{"edits", `"image":"data:image/png;base64,"`, "invalid_request"},
	} {
		r := httptest.NewRequest("POST", "/v1/images/"+tc.path, strings.NewReader(`{"model":"m","prompt":"p",`+tc.extra+`}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != 400 || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s: %d %s", tc.extra, w.Code, w.Body.String())
		}
	}
	for _, typ := range []string{"application/json", "multipart/form-data; boundary=x"} {
		req := httptest.NewRequest("POST", "/v1/images/edits", io.MultiReader(strings.NewReader("--x\r\nContent-Disposition: form-data; name=\"image\"; filename=\"a.png\"\r\n\r\n\x89PNG\r\n\x1a\n"), strings.NewReader(strings.Repeat("x", 1<<20))))
		req.Header.Set("Content-Type", typ)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != 413 {
			t.Errorf("chunked %s: %d", typ, w.Code)
		}
	}
}

func TestImageResponseEditProtocol(t *testing.T) {
	f := newImageToolFixture(t)
	f.gateway.UpdateDefaultImageModel("gpt-image-2")
	f.adapter.observed = make(chan provider.ImageJobRequest, 1)
	f.startWorkers(t)
	// A forced tool on a text model must not silently become a text response.
	req := `{"model":"gpt-5","store":false,"tool_choice":"image_generation","input":[{"role":"user","content":[{"type":"input_text","text":"edit"},{"type":"input_image","image_url":{"url":"` + onePixelPNG + `"}}]}],"tools":[{"type":"image_generation","action":"edit","input_image_mask":{"image_url":{"url":"https://example.com/mask.png"}}}]}`
	_, decoded, err := decodeImageResponse([]byte(req), false)
	if err != nil || !slices.Equal(decoded.Images, []string{onePixelDataURI}) {
		t.Fatalf("image input normalization: %v", err)
	}
	code, body := f.call(t, "POST", "/v1/responses", req)
	if code != 200 || body["status"] != "completed" {
		t.Fatalf("edit status=%d body=%v", code, body)
	}
	select {
	case got := <-f.adapter.observed:
		if len(got.ImageURLs) != 1 || !provider.IsInputReference(got.ImageURLs[0]) || got.MaskURL != "https://example.com/mask.png" || got.Prompt != "edit" {
			t.Fatal("worker did not receive staged input, mask and prompt")
		}
	case <-time.After(time.Second):
		t.Fatal("missing image submission")
	}
	for _, bad := range []string{
		strings.Replace(req, onePixelPNG, "http://example.com/source", 1),
		strings.Replace(req, `"image_url":{"url":"https://example.com/mask.png"}`, `"file_id":"file-1"`, 1),
		strings.Replace(req, `"input":[`, `"input":[{"role":"user","content":"prev"},{"role":"user","content":null},`, 1),
	} {
		if c, _ := f.call(t, "POST", "/v1/responses", bad); c != 400 {
			t.Errorf("invalid edit returned %d", c)
		}
	}
}

func TestImageJSONRejectsCorruptBase64Tail(t *testing.T) {
	raw := make([]byte, 4096)
	copy(raw, "\x89PNG\r\n\x1a\n")
	encoded := base64.StdEncoding.EncodeToString(raw)
	for _, value := range []string{encoded + "AAAA", encoded[:len(encoded)-4] + "!AAA", encoded[:len(encoded)-1]} {
		data, _ := json.Marshal(value)
		var image imageSources
		if err := json.Unmarshal(data, &image); err == nil {
			t.Fatal("accepted corrupted image")
		}
	}
}
