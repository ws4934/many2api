package inference

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/application/gateway"
	clientkeydomain "github.com/chenyme/grok2api/backend/internal/domain/clientkey"
	mediadomain "github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/transport/http/middleware"
	"github.com/gin-gonic/gin"
)

// OpenAI's asynchronous image API is the Responses API: POST /v1/responses
// with the image_generation tool (optionally background: true), then
// GET /v1/responses/{id} and POST /v1/responses/{id}/cancel. Routes whose
// provider draws resumable images run it as an image job. Web supports
// the optional tool.n extension; default responses remain single-image.

// imageKeepAlive spaces the SSE comments sent while an image is drawn.
var imageKeepAlive = 15 * time.Second

type imageGenerationTool struct {
	Count             *int   `json:"n,omitempty"`
	Complexity        string `json:"complexity,omitempty"`
	FrameCount        *int   `json:"frame_count,omitempty"`
	FrameDurationMS   *int   `json:"frame_duration_ms,omitempty"`
	OutputCompression *int   `json:"output_compression,omitempty"`

	Type          string `json:"type"`
	Model         string `json:"model"`
	Size          string `json:"size"`
	Quality       string `json:"quality"`
	Background    string `json:"background"`
	OutputFormat  string `json:"output_format"`
	PartialImages *int   `json:"partial_images"`
	Moderation    string `json:"moderation"`
	Action        string `json:"action"`
	Mask          *struct {
		ImageURL imageURLValue `json:"image_url"`
		FileID   string        `json:"file_id"`
	} `json:"input_image_mask"`
}

type imageResponseRequest struct {
	Model        string            `json:"model"`
	Input        json.RawMessage   `json:"input"`
	Instructions string            `json:"instructions"`
	Tools        []json.RawMessage `json:"tools"`
	ToolChoice   json.RawMessage   `json:"tool_choice"`
	Background   bool              `json:"background"`
	Store        *bool             `json:"store"`
	Stream       bool              `json:"stream"`
}

type imageResponseInput struct {
	Prompt string
	Images []string
	Tool   imageGenerationTool
}

// decodeImageResponse reads an image request. Strict, it refuses options the
// image job does not use, which tells a plain image request from a
// conversation that merely offers the tool; otherwise those options (other
// Responses fields, moderation…) are ignored.
func decodeImageResponse(data []byte, strict bool) (imageResponseRequest, imageResponseInput, error) {
	var r imageResponseRequest
	var out imageResponseInput
	strictJSON := func(raw []byte, value any) error {
		return decodeSingleJSON(bytes.NewReader(raw), value, strict)
	}
	if err := strictJSON(data, &r); err != nil {
		return r, out, fmt.Errorf("unsupported or invalid parameter: %v", err)
	}
	if r.Stream && r.Background {
		return r, out, errors.New("background image responses cannot be streamed; poll GET /v1/responses/{id}")
	}
	if len(r.Tools) != 1 || strictJSON(r.Tools[0], &out.Tool) != nil || out.Tool.Type != "image_generation" {
		return r, out, errors.New("exactly one image_generation tool with supported options is required")
	}
	t := out.Tool
	if t.Count != nil && (*t.Count < 1 || *t.Count > 10) {
		return r, out, errors.New("image_generation.n must be between 1 and 10")
	}
	if invalidGIFOptions(t.OutputFormat, r.Stream, t.PartialImages, t.Mask != nil, t.OutputCompression) {
		return r, out, errGIFOptions
	}
	if strict && t.OutputCompression != nil {
		return r, out, errors.New("output_compression is not supported for image jobs")
	}
	if strict && t.PartialImages != nil && (*t.PartialImages < 0 || *t.PartialImages > 3) {
		return r, out, errors.New("partial_images must be 0-3")
	}
	if strict && t.Moderation != "" && t.Moderation != "auto" {
		return r, out, errors.New("only moderation=auto is supported")
	}
	if len(r.ToolChoice) > 0 && string(r.ToolChoice) != "null" {
		var choice string
		var forced struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(r.ToolChoice, &choice) == nil {
			if choice != "auto" && choice != "required" && choice != "image_generation" {
				return r, out, errors.New("tool_choice must be auto, required or image_generation")
			}
		} else if strictJSON(r.ToolChoice, &forced) != nil || forced.Type != "image_generation" {
			return r, out, errors.New("tool_choice must be auto, required or image_generation")
		}
	}
	texts := []string{}
	if strings.TrimSpace(r.Instructions) != "" {
		texts = append(texts, r.Instructions)
	}
	var text string
	var items []struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(r.Input, &text) == nil {
		texts = append(texts, text)
	} else if strictJSON(r.Input, &items) != nil {
		return r, out, errors.New("input must be text or messages")
	}
	for _, item := range items {
		if item.Type != "" && item.Type != "message" {
			return r, out, errors.New("only message input items are supported")
		}
		if item.Role != "user" && item.Role != "system" && item.Role != "developer" {
			return r, out, errors.New("only user, system and developer messages are supported")
		}
		if bytes.Equal(item.Content, []byte("null")) {
			return r, out, errors.New("invalid message content")
		}
		if json.Unmarshal(item.Content, &text) == nil {
			texts = append(texts, text)
			continue
		}
		var parts []struct {
			Type     string        `json:"type"`
			Text     string        `json:"text"`
			ImageURL imageURLValue `json:"image_url"`
			FileID   string        `json:"file_id"`
			Detail   string        `json:"detail"`
		}
		if strictJSON(item.Content, &parts) != nil {
			return r, out, errors.New("invalid message content")
		}
		for _, p := range parts {
			switch {
			case p.Type == "input_text":
				texts = append(texts, p.Text)
			case p.Type == "input_image" && p.FileID != "":
				return r, out, errImageFileID
			case p.Type == "input_image" && p.ImageURL != "" && (!strict || p.Detail == "" || p.Detail == "auto"):
				ref, err := imageInputURL(string(p.ImageURL))
				if err != nil {
					return r, out, err
				}
				out.Images = append(out.Images, ref)
			default:
				return r, out, errors.New("unsupported content part; use input_text or input_image with image_url")
			}
		}
	}
	out.Prompt = strings.TrimSpace(strings.Join(texts, "\n\n"))
	switch {
	case t.Action == "generate" && len(out.Images) > 0:
		return r, out, errors.New("action=generate does not take input images")
	case t.Action == "edit" && len(out.Images) == 0:
		return r, out, errors.New("action=edit requires an input image")
	case t.Action != "" && t.Action != "auto" && t.Action != "generate" && t.Action != "edit":
		return r, out, errors.New("action must be auto, generate or edit")
	case t.Mask != nil && t.Mask.FileID != "":
		return r, out, errImageFileID
	case t.Mask != nil && strings.TrimSpace(string(t.Mask.ImageURL)) == "":
		return r, out, errors.New("input_image_mask requires image_url")
	case t.Mask != nil:
		ref, err := imageInputURL(string(t.Mask.ImageURL))
		if err != nil {
			return r, out, err
		}
		t.Mask.ImageURL = imageURLValue(ref)
	}
	return r, out, nil
}

// handleImageResponse serves POST /v1/responses carrying the image_generation
// tool as an image job. It returns false, leaving the request untouched, when
// no image route with resumable images matches.
func (h *Handler) handleImageResponse(c *gin.Context, body []byte, key clientkeydomain.Key, requestID string) bool {
	if !bytes.Contains(body, []byte(`"image_generation"`)) {
		return false
	}
	var head struct {
		Model string `json:"model"`
		Tools []struct {
			Type  string `json:"type"`
			Model string `json:"model"`
		} `json:"tools"`
		ToolChoice json.RawMessage `json:"tool_choice"`
	}
	if json.Unmarshal(body, &head) != nil {
		return false
	}
	found, toolModel := false, ""
	for _, tool := range head.Tools {
		if tool.Type == "image_generation" {
			found, toolModel = true, strings.TrimSpace(tool.Model)
		}
	}
	if !found {
		return false
	}
	ctx := c.Request.Context()
	topModel := strings.TrimSpace(head.Model)
	model := h.gateway.ImageToolModel(ctx, toolModel, topModel)
	if model == "" {
		return false
	}
	// An image model or a forced image tool takes the image path, which ignores
	// options the job does not use. A text model that merely offers the tool
	// (next to other tools, in a conversation, with store=false...) stays on
	// the conversation path: only a request with nothing but image options
	// passes the strict decode.
	imagePath := h.gateway.IsImageJobModel(ctx, topModel) || forcesImageTool(head.ToolChoice, len(head.Tools))
	request, in, err := decodeImageResponse(body, !imagePath)
	if !imagePath && (err != nil || (request.Store != nil && !*request.Store)) {
		return false
	}
	if err != nil {
		writeOpenAIError(c, http.StatusBadRequest, "unsupported_parameter", err.Error())
		return true
	}
	idempotencyKey, validKey := readIdempotencyKey(c)
	if !validKey {
		return true
	}
	tool := in.Tool
	mask := ""
	if tool.Mask != nil {
		mask = string(tool.Mask.ImageURL)
	}
	count := 1
	if tool.Count != nil {
		count = *tool.Count
	}
	job, err := h.gateway.CreateImageJob(ctx, gateway.ImageJobInput{
		Count:     count,
		RequestID: requestID, ClientKey: key, PublicModel: model, Prompt: in.Prompt, ImageURLs: in.Images, MaskURL: mask,
		Size: normalizeImageOption(tool.Size), Quality: normalizeImageOption(tool.Quality),
		Complexity: normalizeImageOption(tool.Complexity), FrameCount: tool.FrameCount, FrameDurationMS: tool.FrameDurationMS, OutputFormat: normalizeImageOption(tool.OutputFormat), Background: normalizeImageOption(tool.Background),
		ResponseModel: request.Model, ResponseBackground: request.Background, IdempotencyKey: idempotencyKey,
	})
	if err != nil {
		writeGatewayError(c, err)
		return true
	}
	switch {
	case request.Stream:
		h.streamImageResponse(c, key, job)
	case request.Background:
		h.writeImageResponse(c, job)
	default:
		// A disconnect cancels only unsubmitted work of a job without an
		// Idempotency-Key; the response stays readable.
		if job, err = h.gateway.WaitImageJob(ctx, key, job, nil); err != nil {
			if ctx.Err() == nil {
				writeGatewayError(c, err)
			}
			return true
		}
		h.writeImageResponse(c, job)
	}
	return true
}

// forcesImageTool reports a tool_choice that leaves the model no option but
// the image_generation tool.
func forcesImageTool(choice json.RawMessage, tools int) bool {
	var name string
	if json.Unmarshal(choice, &name) == nil {
		return name == "image_generation" || name == "required" && tools == 1
	}
	var forced struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(choice, &forced) == nil && forced.Type == "image_generation"
}

func requestClientKey(c *gin.Context) (clientkeydomain.Key, bool) {
	value, exists := c.Get(middleware.ClientKey)
	key, ok := value.(clientkeydomain.Key)
	return key, exists && ok
}

// getImageResponse serves GET /v1/responses/{id} for an image job.
func (h *Handler) getImageResponse(c *gin.Context, id string) {
	key, ok := requestClientKey(c)
	if !ok {
		writeOpenAIError(c, http.StatusUnauthorized, "invalid_api_key", "客户端 API Key 无效")
		return
	}
	if c.Query("stream") == "true" {
		writeOpenAIError(c, http.StatusBadRequest, "unsupported_parameter", "Streaming image responses are unsupported; poll without stream")
		return
	}
	job, err := h.gateway.GetImageJob(c.Request.Context(), key, id)
	if err != nil {
		writeGatewayError(c, err)
		return
	}
	if c.Query("view") == "status" {
		h.writeImageStatus(c, job)
		return
	}
	h.writeImageResponse(c, job)
}

func missingImageError() gin.H {
	return gin.H{"code": "result_unavailable", "type": "server_error", "param": nil, "message": "生成的图片已从存储中移除，无法返回。"}
}

// Only explicitly requested status views omit the standard Responses output.
func (h *Handler) writeImageStatus(c *gin.Context, job mediadomain.Job) {
	if job.Status != mediadomain.StatusCompleted {
		response := imageResponseObject(job, nil, nil)
		c.JSON(http.StatusOK, gin.H{"id": job.ID, "status": response["status"], "error": response["error"]})
		return
	}
	ids, err := h.gateway.ImageJobAssetIDs(c.Request.Context(), job)
	if err != nil {
		writeOpenAIError(c, http.StatusServiceUnavailable, "result_unavailable", "Image result unavailable")
		return
	}
	if len(ids) == 0 {
		c.JSON(http.StatusOK, gin.H{"id": job.ID, "status": "failed", "error": missingImageError()})
		return
	}
	view := gin.H{"id": job.ID, "status": "completed", "asset_id": ids[0]}
	if job.Params.ImageBatch != nil {
		view["asset_ids"] = ids
	}
	c.JSON(http.StatusOK, view)
}

// cancelResponse serves POST /v1/responses/{id}/cancel. Only image jobs can be
// cancelled, and only before their image reached the upstream; a finished
// response is returned unchanged.
func (h *Handler) cancelResponse(c *gin.Context) {
	key, ok := requestClientKey(c)
	if !ok {
		writeOpenAIError(c, http.StatusUnauthorized, "invalid_api_key", "客户端 API Key 无效")
		return
	}
	id := strings.TrimSpace(c.Param("responseId"))
	job, err := h.gateway.CancelImageJob(c.Request.Context(), key, id)
	if err != nil {
		writeGatewayError(c, err)
		return
	}
	h.writeImageResponse(c, job)
}

func (h *Handler) writeImageResponse(c *gin.Context, job mediadomain.Job) {
	result, usage, err := h.gateway.ImageJobOutputs(c.Request.Context(), job)
	if err != nil {
		writeOpenAIError(c, http.StatusServiceUnavailable, "result_unavailable", "Image result unavailable")
		return
	}
	c.JSON(http.StatusOK, imageResponseObject(job, result, usage))
}

func imageCallID(job mediadomain.Job) string {
	return "ig_" + strings.TrimPrefix(job.ID, gateway.ImageJobIDPrefix)
}

// imageResponseObject renders a job as an OpenAI Response with its
// image_generation_call; result is nil until the image is delivered.
func imageResponseObject(job mediadomain.Job, results []*gateway.ImageJobImage, usage map[string]any) gin.H {
	status := "failed"
	switch job.Status {
	case mediadomain.StatusQueued:
		status = "queued"
	case mediadomain.StatusInProgress:
		status = "in_progress"
	case mediadomain.StatusCompleted:
		status = "completed"
	case mediadomain.StatusCanceled:
		status = "cancelled"
	}
	params := job.Params
	format, background, quality := params.OutputFormat, params.Background, job.Quality
	if format == "" {
		format = "png"
	}
	if background == "" {
		background = "auto"
	}
	if quality == "" {
		quality = "auto"
	}
	output := []any{}
	for index, result := range results {
		output = append(output, imageOutputItem(job, result, index, format, background, quality))
	}
	var call gin.H
	if len(results) == 0 && job.Status != mediadomain.StatusQueued && job.Status != mediadomain.StatusCanceled {
		call = imageOutputItem(job, nil, 0, format, background, quality)
		output = append(output, call)
	}
	var problem any
	if status == "failed" {
		code := "server_error"
		message := provider.LocalizePublicErrorMessage(http.StatusBadGateway, job.ErrorCode, job.ErrorMessage)
		switch job.ErrorCode {
		case provider.ImageBackgroundMismatch:
			code, message = job.ErrorCode, "生成图片不符合请求的背景要求，未交付或计费"
		case provider.ImagePrepareUnavailable:
			code, message = job.ErrorCode, "图片会话准备失败，尚未提交生成，请稍后重试"
		case "invalid_request":
			code, message = "invalid_prompt", provider.LocalizePublicErrorMessage(http.StatusBadRequest, job.ErrorCode, job.ErrorMessage)
		case provider.ContentPolicyViolation:
			code, message = "image_content_policy_violation", provider.ContentPolicyMessage
			if call != nil {
				call["error"] = gin.H{"code": provider.ContentPolicyViolation, "type": "invalid_request_error", "message": message, "param": nil}
			}
		case "submission_uncertain":
			message = "上游可能已接收图片生成请求，但结果暂时无法确认，请查询任务状态，避免重复提交。"
		case "rate_limited":
			code, message = "rate_limit_exceeded", provider.LocalizePublicErrorMessage(http.StatusTooManyRequests, job.ErrorCode, job.ErrorMessage)
		}
		problem = gin.H{"code": code, "message": message}
	}
	model := params.ResponseModel
	if model == "" {
		model = job.Model
	}
	var usageValue any
	if status == "completed" && usage != nil {
		usageValue = usage
	}
	tool := gin.H{"type": "image_generation", "model": job.Model, "size": job.Size, "quality": job.Quality, "background": params.Background, "output_format": params.OutputFormat}
	if params.ImageBatch != nil {
		tool["n"] = params.ImageCount()
	}
	if params.Complexity != "" {
		tool["complexity"] = params.Complexity
	}
	for name, value := range map[string]*int{"frame_count": params.FrameCount, "frame_duration_ms": params.FrameDurationMS} {
		if value != nil {
			tool[name] = *value
		}
	}
	return gin.H{
		"id": job.ID, "object": "response", "created_at": job.CreatedAt.Unix(), "status": status,
		"background": params.ResponseBackground, "error": problem, "incomplete_details": nil, "instructions": nil,
		"metadata": gin.H{}, "model": model, "output": output, "parallel_tool_calls": false,
		"tool_choice": gin.H{"type": "image_generation"}, "store": true, "usage": usageValue,
		"tools": []any{tool},
	}
}

func imageOutputItem(job mediadomain.Job, result *gateway.ImageJobImage, index int, format, background, quality string) gin.H {
	id := imageCallID(job)
	if index > 0 {
		id = fmt.Sprintf("%s_%d", id, index)
	}
	call := gin.H{"id": id, "type": "image_generation_call", "status": "failed", "result": nil}
	switch {
	case result != nil && result.Missing:
		call["error"] = missingImageError()
	case result != nil:
		// The provider may deliver a different format from the requested one.
		switch result.MIMEType {
		case "image/jpeg", "image/png", "image/webp", "image/gif":
			format = strings.TrimPrefix(result.MIMEType, "image/")
		}
		size := job.Size
		if result.Width > 0 && result.Height > 0 {
			size = fmt.Sprintf("%dx%d", result.Width, result.Height)
		}
		call["status"], call["result"] = "completed", result.Data
		call["output_format"], call["background"], call["quality"], call["size"] = format, background, quality, size
	case job.Status == mediadomain.StatusInProgress:
		call["status"] = "in_progress"
		if job.Submitted {
			call["status"] = "generating"
		}
	}
	return call
}

// Additional calls start only once the number of delivered images is known.
func (h *Handler) streamImageResponse(c *gin.Context, key clientkeydomain.Key, job mediadomain.Job) {
	ctx := c.Request.Context()
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Status(http.StatusOK)
	sequence, lastWrite := 0, time.Now()
	send := func(name string, body gin.H) {
		body["type"], body["sequence_number"] = name, sequence
		sequence++
		_, _ = c.Writer.WriteString("event: " + name + "\ndata: ")
		_ = json.NewEncoder(c.Writer).Encode(body)
		_, _ = c.Writer.WriteString("\n")
		c.Writer.Flush()
		lastWrite = time.Now()
	}
	head := imageResponseObject(job, nil, nil)
	head["status"], head["output"] = "in_progress", []any{}
	send("response.created", gin.H{"response": head})
	send("response.in_progress", gin.H{"response": head})
	id := imageCallID(job)
	send("response.output_item.added", gin.H{"output_index": 0, "item": gin.H{"id": id, "type": "image_generation_call", "status": "in_progress", "result": nil}})
	send("response.image_generation_call.in_progress", gin.H{"output_index": 0, "item_id": id})
	generating := false
	markGenerating := func() {
		if !generating {
			generating = true
			send("response.image_generation_call.generating", gin.H{"output_index": 0, "item_id": id})
		}
	}
	job, err := h.gateway.WaitImageJob(ctx, key, job, func(job mediadomain.Job) {
		if job.Submitted {
			markGenerating()
		}
		if time.Since(lastWrite) >= imageKeepAlive {
			_, _ = c.Writer.WriteString(": keep-alive\n\n")
			c.Writer.Flush()
			lastWrite = time.Now()
		}
	})
	if ctx.Err() != nil {
		return
	}
	var final gin.H
	if err == nil {
		var results []*gateway.ImageJobImage
		var usage map[string]any
		if results, usage, err = h.gateway.ImageJobOutputs(ctx, job); err == nil {
			final = imageResponseObject(job, results, usage)
		}
	}
	if err != nil {
		send("error", gin.H{"code": "result_unavailable", "message": "Image result unavailable", "param": nil})
		return
	}
	output, _ := final["output"].([]any)
	if final["status"] != "completed" || len(output) == 0 {
		send("response.failed", gin.H{"response": final})
		return
	}
	markGenerating()
	// A result removed from storage leaves the call failed inside a completed response.
	for index, raw := range output {
		item := raw.(gin.H)
		callID := item["id"]
		if index > 0 {
			send("response.output_item.added", gin.H{"output_index": index, "item": gin.H{"id": callID, "type": "image_generation_call", "status": "in_progress", "result": nil}})
			send("response.image_generation_call.in_progress", gin.H{"output_index": index, "item_id": callID})
			send("response.image_generation_call.generating", gin.H{"output_index": index, "item_id": callID})
		}
		if item["status"] == "completed" {
			send("response.image_generation_call.completed", gin.H{"output_index": index, "item_id": callID})
		}
		send("response.output_item.done", gin.H{"output_index": index, "item": item})
	}
	send("response.completed", gin.H{"response": final})
}
