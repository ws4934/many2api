package inference

import (
	"net/http"
	"slices"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/application/gateway"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/gin-gonic/gin"
)

type imageRequest struct {
	Files             []provider.ReferenceFile `json:"files"`
	Complexity        string                   `json:"complexity"`
	FrameCount        *int                     `json:"frame_count"`
	FrameDurationMS   *int                     `json:"frame_duration_ms"`
	OutputCompression *int                     `json:"output_compression"`

	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	Count          *int   `json:"n"`
	PartialImages  *int   `json:"partial_images"`
	Size           string `json:"size"`
	AspectRatio    string `json:"aspect_ratio"`
	Resolution     string `json:"resolution"`
	Quality        string `json:"quality"`
	ResponseFormat string `json:"response_format"`
	OutputFormat   string `json:"output_format"`
	Background     string `json:"background"`
	Stream         bool   `json:"stream"`

	Image    imageSources `json:"image"`
	Images   imageSources `json:"images"`
	ImageURL imageSources `json:"image_url"`
	Mask     imageSources `json:"mask"`
}

func (h *Handler) generateImage(c *gin.Context) { h.handleImage(c, false) }
func (h *Handler) editImage(c *gin.Context)     { h.handleImage(c, true) }

func (h *Handler) handleImage(c *gin.Context, edit bool) {
	if c.Request.ContentLength > h.maxBodyBytes {
		writeOpenAIError(c, http.StatusRequestEntityTooLarge, "request_too_large", "请求体超过限制")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, h.maxBodyBytes)
	r, ok := readImageRequest(c, edit)
	if !ok {
		return
	}
	input, problem := r.input(edit)
	if problem != "" {
		writeOpenAIError(c, http.StatusBadRequest, "invalid_request", problem)
		return
	}
	key, id, ok := requestIdentity(c)
	if !ok {
		return
	}
	input.ClientKey, input.RequestID = key, id
	input.Method, input.Path, input.Headers = c.Request.Method, c.Request.URL.Path, c.Request.Header.Clone()
	draw := h.gateway.GenerateImage
	if edit {
		draw = h.gateway.EditImage
	}
	result, err := draw(c.Request.Context(), input)
	if err != nil {
		writeGatewayError(c, err)
		return
	}
	h.writeResult(c, result, r.Stream, streamProtocolImage)
}

func (r imageRequest) input(edit bool) (gateway.ImageInput, string) {
	in := gateway.ImageInput{
		PublicModel: strings.TrimSpace(r.Model), Prompt: strings.TrimSpace(r.Prompt),
		Size: normalizeImageOption(r.Size), AspectRatio: normalizeImageOption(r.AspectRatio),
		Resolution: normalizeImageOption(r.Resolution), Quality: normalizeImageOption(r.Quality),
		ResponseFormat: normalizeImageOption(r.ResponseFormat), OutputFormat: normalizeImageOption(r.OutputFormat),
		Complexity: normalizeImageOption(r.Complexity), Background: normalizeImageOption(r.Background),
		FrameCount: r.FrameCount, FrameDurationMS: r.FrameDurationMS, OutputCompression: r.OutputCompression, Streaming: r.Stream,
	}
	// Keep the JSON field precedence and let the selected model set its own
	// image limit. Multipart references are already ordered by the sender.
	in.ImageURLs = slices.Concat(r.Image, r.Images, r.ImageURL)
	if err := normalizeReferenceFiles(r.Files, true); err != nil {
		return in, err.Error()
	}
	in.Files = r.Files
	if len(r.Mask) > 0 {
		in.MaskURL = r.Mask[0]
	}
	switch {
	case !edit && (len(in.ImageURLs) > 0 || in.MaskURL != ""):
		return in, "参考图和蒙版请使用 /v1/images/edits"
	case edit && len(in.ImageURLs) == 0:
		return in, "图片编辑需要至少一张 image"
	case in.PublicModel == "" || in.Prompt == "":
		return in, "图片请求缺少有效 model 或 prompt"
	case invalidGIFOptions(in.OutputFormat, r.Stream, r.PartialImages, in.MaskURL != "", r.OutputCompression):
		return in, errGIFOptions.Error()
	}
	in.Count, in.PartialImages = imageCounts(r.Count, r.PartialImages, r.Stream)
	return in, ""
}

func invalidGIFOptions(format string, stream bool, partial *int, mask bool, compression *int) bool {
	return normalizeImageOption(format) == "gif" && (stream || partial != nil && *partial != 0 || mask || compression != nil)
}

// imageCounts maps n and partial_images into the ranges the routes take
// instead of refusing them: n to 1–10 (1 when streaming), partial images to
// 0–3 and only when streaming.
func imageCounts(n, partial *int, streaming bool) (int, int) {
	count, partialImages := 1, 0
	if n != nil {
		count = min(max(*n, 1), 10)
	}
	if streaming {
		count = 1
		if partial != nil {
			partialImages = min(max(*partial, 0), 3)
		}
	}
	return count, partialImages
}

// normalizeImageOption trims and lowercases an enum-like image parameter;
// providers validate the values.
func normalizeImageOption(value string) string { return strings.ToLower(strings.TrimSpace(value)) }
