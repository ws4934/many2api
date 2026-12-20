package inference

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/application/gateway"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/pkg/mediafile"
	"github.com/gin-gonic/gin"
)

type videoGenerationImage struct {
	URL    string `json:"url"`
	FileID string `json:"file_id"`
}

// The same reference grammar applies to first frames, keyframes and clips.
// Bound URL nesting and reject ambiguous sources rather than picking a file.
func (v *videoGenerationImage) UnmarshalJSON(data []byte) error {
	*v = videoGenerationImage{}
	for depth := 0; depth < 3; depth++ {
		if json.Unmarshal(data, &v.URL) == nil {
			return nil
		}
		var obj struct {
			URL      string          `json:"url"`
			FileID   string          `json:"file_id"`
			ImageURL json.RawMessage `json:"image_url"`
			VideoURL json.RawMessage `json:"video_url"`
			B64      string          `json:"b64_json"`
			Base64   string          `json:"base64"`
		}
		if err := json.Unmarshal(data, &obj); err != nil {
			return err
		}
		v.FileID = obj.FileID
		count := 0
		for _, value := range []string{obj.URL, obj.B64, obj.Base64} {
			if value != "" {
				count++
				v.URL = value
			}
		}
		var nested json.RawMessage
		for _, value := range []json.RawMessage{obj.ImageURL, obj.VideoURL} {
			if hasJSONValue(value) {
				count++
				nested = value
			}
		}
		if count > 1 || (count > 0 && v.FileID != "") {
			return errors.New("每个素材只能提供一个 url 或 file_id 或 Base64")
		}
		if nested == nil {
			return nil
		}
		data = nested
	}
	return errors.New("素材 URL 嵌套过深")
}

type videoGenerationAudio struct {
	VoiceID string `json:"voice_id"`
}

type videoGenerationKeyframe struct {
	Image            *videoGenerationImage `json:"image"`
	TimestampSeconds float64               `json:"timestamp_s"`
}

type videoGenerationRequest struct {
	Files           []provider.ReferenceFile  `json:"files"`
	Model           string                    `json:"model"`
	Prompt          string                    `json:"prompt"`
	User            *string                   `json:"user"`
	Duration        json.RawMessage           `json:"duration"`
	AspectRatio     string                    `json:"aspect_ratio"`
	Resolution      string                    `json:"resolution"`
	Image           *videoGenerationImage     `json:"image"`
	LastFrame       *videoGenerationImage     `json:"last_frame"`
	Keyframes       []videoGenerationKeyframe `json:"keyframes"`
	GenerateAudio   *bool                     `json:"generate_audio"`
	ReferenceImages []videoGenerationImage    `json:"reference_images"`
	ReferenceAudios []videoGenerationAudio    `json:"reference_audios"`
	ReferenceVideos []videoGenerationImage    `json:"reference_videos"`
	Video           *videoGenerationImage     `json:"video"`
	// Other video APIs' names, mapped onto the xAI fields: seconds (duration),
	// size (aspect ratio and resolution), quality (resolution) and
	// input_reference (first frame).
	ImageURL       *videoGenerationImage  `json:"image_url"`
	ReferenceImage *videoGenerationImage  `json:"reference_image"`
	VideoURL       *videoGenerationImage  `json:"video_url"`
	VideoMode      string                 `json:"video_mode"`
	Images         []videoGenerationImage `json:"images"`
	Videos         []videoGenerationImage `json:"videos"`
	Audios         []videoGenerationImage `json:"audios"`
	Seconds        json.RawMessage        `json:"seconds"`
	Size           string                 `json:"size"`
	Quality        string                 `json:"quality"`
	InputReference *videoGenerationImage  `json:"input_reference"`
}

// adapted maps other video APIs' field names onto the xAI ones the client
// left empty.
func (r videoGenerationRequest) adapted() videoGenerationRequest {
	if r.ReferenceImages == nil {
		r.ReferenceImages = r.Images
	}
	if r.ReferenceVideos == nil {
		r.ReferenceVideos = r.Videos
	}
	if !hasJSONValue(r.Duration) {
		r.Duration = r.Seconds
	}
	if strings.TrimSpace(r.AspectRatio) == "" {
		r.AspectRatio = r.Size
	}
	if strings.TrimSpace(r.Resolution) == "" {
		if w, h := provider.ImagePair(r.Size); w > 0 && strings.ContainsAny(strings.ToLower(r.Size), "x×*") {
			r.Resolution = fmt.Sprintf("%dp", int(min(w, h)))
		} else {
			r.Resolution = r.Quality
		}
	}
	if r.Image == nil {
		r.Image = cmp.Or(r.InputReference, r.ImageURL, r.ReferenceImage)
	}
	if r.Video == nil {
		r.Video = r.VideoURL
	}
	return r
}

// Muse clients use the first reference video as the source for video_mode.
// Normalize to the gateway's existing operations, including job recovery.
func (r *videoGenerationRequest) applyVideoMode() (string, error) {
	var op string
	switch strings.ToLower(strings.TrimSpace(r.VideoMode)) {
	case "", "auto", "generate":
		return gatewayVideoOperationGenerate, nil
	case "edit", "restyle", "编辑":
		op = gatewayVideoOperationEdit
	case "extend", "continue", "续拍", "延长":
		op = gatewayVideoOperationExtend
	default:
		return "", fmt.Errorf("video_mode 只支持 generate、edit 或 extend")
	}
	// An edit has a source clip, not a pinned first frame.
	if r.Image != nil {
		r.ReferenceImages = append([]videoGenerationImage{*r.Image}, r.ReferenceImages...)
		r.Image = nil
	}
	if r.Video == nil {
		if len(r.ReferenceVideos) == 0 {
			return "", fmt.Errorf("video_mode 编辑或续拍需要 video 或 reference_videos")
		}
		r.Video, r.ReferenceVideos = &r.ReferenceVideos[0], r.ReferenceVideos[1:]
	}
	return op, nil
}

func namedVideoRatio(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "ultrawide", "ultra-wide", "cinema", "超宽":
		return "21:9"
	case "landscape", "horizontal", "横屏":
		return "16:9"
	case "portrait", "vertical", "竖屏":
		return "9:16"
	case "square", "正方形", "方形":
		return "1:1"
	}
	return ""
}

// Only bare Base64 needs conversion. Staging still enforces the detected file
// type, size and aggregate input budget for JSON and multipart alike.
func normalizeVideoReference(value string, clip bool) (string, error) {
	if strings.HasPrefix(value, "https://") || strings.HasPrefix(value, "http://") {
		u, err := url.Parse(value)
		if err != nil || u.Hostname() == "" || u.User != nil {
			return "", errors.New("素材 URL 格式无效")
		}
		return value, nil
	}
	if strings.HasPrefix(value, "data:") {
		header, _, ok := strings.Cut(value, ",")
		if !ok || !strings.HasSuffix(header, ";base64") {
			return "", errors.New("data URI 必须使用 Base64")
		}
		return value, nil
	}
	if len(value) > base64.StdEncoding.EncodedLen(media.MaxInputAssetBytes) {
		return "", errors.New("素材超过 20 MiB")
	}
	if !clip {
		return imageInputURL(value)
	}
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return "", errors.New("请提供素材 URL、file_id 或有效 Base64")
	}
	return videoFileURI(raw, true)
}

func videoFileURI(raw []byte, clip bool) (string, error) {
	if len(raw) == 0 || len(raw) > media.MaxInputAssetBytes {
		return "", errors.New("单个素材需非空且不超过 20 MiB")
	}
	if !clip {
		return imageDataURI(raw)
	}
	typ := mediafile.VideoType(raw)
	if typ == "" {
		return "", errors.New("无法识别视频文件类型")
	}
	return "data:" + typ + ";base64," + base64.StdEncoding.EncodeToString(raw), nil
}

func readVideoRequest(c *gin.Context) (videoGenerationRequest, bool) {
	var req videoGenerationRequest
	var err error
	switch {
	case isJSONRequest(c):
		err = decodeRequestJSON(c, &req)
	case isMultipartRequest(c):
		var parts *multipart.Reader
		parts, err = c.Request.MultipartReader()
		if err == nil {
			err = readVideoParts(parts, &req)
		}
	default:
		writeOpenAIError(c, http.StatusUnsupportedMediaType, "invalid_request", "视频请求仅支持 application/json 或 multipart/form-data")
		return req, false
	}
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) || errors.Is(err, multipart.ErrMessageTooLarge) {
			writeOpenAIError(c, http.StatusRequestEntityTooLarge, "request_too_large", "视频请求体或单个文件超过限制")
		} else {
			writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "视频请求无效: "+err.Error())
		}
		return req, false
	}
	return req, true
}

func (input videoGenerationImage) reference(field string) (string, error) {
	urlValue := strings.TrimSpace(input.URL)
	fileID := strings.TrimSpace(input.FileID)
	if (urlValue == "") == (fileID == "") {
		return "", fmt.Errorf("%s 必须且只能提供 url 或 file_id", field)
	}
	if fileID != "" {
		if !media.IsInputAssetID(fileID) {
			return "", fmt.Errorf("%s.file_id 无效", field)
		}
		return gateway.VideoInputFileReference(fileID), nil
	}
	normalized, err := normalizeVideoReference(urlValue, field == "video" || field == "reference_videos")
	if err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	return normalized, nil
}

// Convert client syntax once. Route selection and channel-specific limits stay
// in the gateway and provider registry, including for renamed public models.
func (request videoGenerationRequest) videoInput(operation, label string) (gateway.VideoInput, error) {
	request = request.adapted()
	fromGeneration := operation == gatewayVideoOperationGenerate
	if fromGeneration {
		op, err := request.applyVideoMode()
		if err != nil {
			return gateway.VideoInput{}, err
		}
		operation = op
	}
	model := strings.TrimSpace(request.Model)
	prompt := strings.TrimSpace(request.Prompt)
	if model == "" {
		return gateway.VideoInput{}, errors.New(label + "缺少有效 model")
	}
	imageURL := ""
	lastFrameURL := ""
	var keyframes []media.VideoKeyframe
	referenceURLs := []string{}
	referenceAudios := []string{}
	referenceVideoURLs := []string{}
	videoURL := ""

	// 写法认不出的时长、比例、分辨率按没传处理：取值范围和默认值由路由的 Provider
	// 按模型和操作决定，Provider 把其他值对齐到最接近的可用值。
	duration, err := parseVideoDuration(request.Duration)
	if err != nil {
		duration = 0
	}
	aspectRatio := strings.TrimSpace(request.AspectRatio)
	if strings.EqualFold(aspectRatio, "auto") {
		aspectRatio = "auto"
	} else if w, _ := provider.ImagePair(aspectRatio); w == 0 {
		aspectRatio = namedVideoRatio(aspectRatio)
	}
	resolution := strings.ToLower(strings.TrimSpace(request.Resolution))
	if _, err := strconv.Atoi(resolution); err == nil {
		resolution += "p" // a bare "720" means 720p
	}
	if provider.ImageTierPixels(resolution) == 0 {
		resolution = ""
	}

	if err := normalizeReferenceFiles(request.Files, false); err != nil {
		return gateway.VideoInput{}, err
	}
	var audioURLs []string
	if len(request.Audios) > maxVideoAudioFiles {
		return gateway.VideoInput{}, errors.New("audios 最多 10 个附件")
	}
	for _, audio := range request.Audios {
		raw := strings.TrimSpace(audio.URL)
		u, err := url.Parse(raw)
		if err != nil || !strings.HasPrefix(raw, "https://") || u.Hostname() == "" || u.User != nil || audio.FileID != "" {
			return gateway.VideoInput{}, errors.New("audios 仅支持 HTTPS 音频地址")
		}
		audioURLs = append(audioURLs, raw)
	}
	if fromGeneration {
		// Inputs beyond the gateway's limits are dropped, the first ones kept;
		// the route's provider then keeps what its upstream takes.
		request.ReferenceImages = request.ReferenceImages[:min(len(request.ReferenceImages), media.MaxVideoReferenceImages)]
		request.ReferenceAudios = request.ReferenceAudios[:min(len(request.ReferenceAudios), maxVideoReferenceAudios)]
		request.ReferenceVideos = request.ReferenceVideos[:min(len(request.ReferenceVideos), media.MaxReferenceVideos)]
		referenceURLs = make([]string, 0, len(request.ReferenceImages))
		for _, input := range request.ReferenceImages {
			value, err := input.reference("reference_images")
			if err != nil {
				return gateway.VideoInput{}, err
			}
			referenceURLs = append(referenceURLs, value)
		}
		referenceAudios = make([]string, 0, len(request.ReferenceAudios))
		for i, input := range request.ReferenceAudios {
			voiceID := strings.TrimSpace(input.VoiceID)
			if voiceID == "" {
				return gateway.VideoInput{}, fmt.Errorf("reference_audios[%d].voice_id 不能为空", i)
			}
			referenceAudios = append(referenceAudios, voiceID)
		}
		for _, input := range request.ReferenceVideos {
			value, err := input.reference("reference_videos")
			if err != nil {
				return gateway.VideoInput{}, err
			}
			referenceVideoURLs = append(referenceVideoURLs, value)
		}
	}
	if operation == gatewayVideoOperationGenerate {
		if request.Image != nil {
			value, err := request.Image.reference("image")
			if err != nil {
				return gateway.VideoInput{}, err
			}
			imageURL = value
		}
		if request.LastFrame != nil {
			value, err := request.LastFrame.reference("last_frame")
			if err != nil {
				return gateway.VideoInput{}, err
			}
			lastFrameURL = value
		}
		if len(request.Keyframes) > media.MaxVideoKeyframes {
			return gateway.VideoInput{}, fmt.Errorf("keyframes 最多 %d 个", media.MaxVideoKeyframes)
		}
		for i, frame := range request.Keyframes {
			if frame.Image == nil {
				return gateway.VideoInput{}, fmt.Errorf("keyframes[%d].image 不能为空", i)
			}
			value, err := frame.Image.reference(fmt.Sprintf("keyframes[%d].image", i))
			if err != nil {
				return gateway.VideoInput{}, err
			}
			keyframes = append(keyframes, media.VideoKeyframe{ImageURL: value, TimestampSeconds: frame.TimestampSeconds})
		}
		if (len(referenceVideoURLs) > 0 || len(audioURLs) > 0 || len(request.Files) > 0) && prompt == "" {
			return gateway.VideoInput{}, errors.New("带视频、音频或文件的生成必须提供 prompt")
		}
		hasReferenceMode := len(referenceURLs) > 0 || len(referenceAudios) > 0
		hasPinnedFrame := imageURL != "" || lastFrameURL != "" || len(keyframes) > 0
		if hasReferenceMode && prompt == "" && !hasPinnedFrame {
			return gateway.VideoInput{}, errors.New("参考图/参考音频视频必须提供 prompt")
		}
		if prompt == "" && !hasPinnedFrame && !hasReferenceMode {
			return gateway.VideoInput{}, errors.New("文本生视频必须提供 prompt；图片生视频可以省略 prompt")
		}
		if request.Video != nil {
			return gateway.VideoInput{}, errors.New("视频生成不支持 video 输入")
		}
	} else {
		if prompt == "" {
			return gateway.VideoInput{}, errors.New(label + "必须提供 prompt")
		}
		if request.Video == nil {
			return gateway.VideoInput{}, errors.New(label + "必须提供 video")
		}
		value, err := request.Video.reference("video")
		if err != nil {
			return gateway.VideoInput{}, err
		}
		videoURL = value
		if request.Image != nil || request.LastFrame != nil || len(request.Keyframes) > 0 || request.GenerateAudio != nil || len(request.ReferenceAudios) > 0 {
			return gateway.VideoInput{}, errors.New(label + "不支持 image、last_frame、keyframes、generate_audio 或 reference_audios")
		}
		if !fromGeneration && (len(request.ReferenceImages) > 0 || len(request.ReferenceVideos) > 0 || len(audioURLs) > 0) {
			return gateway.VideoInput{}, errors.New(label + "接口不支持 reference_images、reference_videos 或 audios；Muse 多素材请使用生成接口的 video_mode")
		}
	}

	return gateway.VideoInput{
		PublicModel: model, Operation: provider.VideoOperation(operation),
		Prompt: prompt, Duration: duration, AspectRatio: aspectRatio, Resolution: resolution,
		ImageURL: imageURL, LastFrameURL: lastFrameURL, ReferenceURLs: referenceURLs, ReferenceVideoURLs: referenceVideoURLs,
		Keyframes: keyframes, GenerateAudio: request.GenerateAudio,
		ReferenceAudios: referenceAudios, AudioURLs: audioURLs, VideoURL: videoURL, Files: request.Files,
	}, nil
}

// maxVideoReferenceAudios is the most reference voices the xAI video API takes.
const maxVideoReferenceAudios = 3

// Audio files are independent from the voice ID array.
const maxVideoAudioFiles = 10

// parseVideoDuration 解析可选的 duration；没传时返回 0，由路由的 Provider 取模型默认值。
func parseVideoDuration(durationRaw json.RawMessage) (int, error) {
	duration, hasDuration, err := parseOptionalVideoInteger(durationRaw)
	if err != nil {
		return 0, fmt.Errorf("duration 必须是整数或整数字符串")
	}
	if hasDuration && duration < 1 {
		return 0, fmt.Errorf("duration 必须是正整数")
	}
	return duration, nil
}

func parseOptionalVideoInteger(raw json.RawMessage) (int, bool, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, false, nil
	}
	var number int
	if json.Unmarshal(raw, &number) != nil {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return 0, true, errors.New("必须是整数或整数字符串")
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(text))
		if err != nil {
			return 0, true, errors.New("必须是整数或整数字符串")
		}
		number = parsed
	}
	return number, true, nil
}

func hasJSONValue(value json.RawMessage) bool {
	trimmed := bytes.TrimSpace(value)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}
