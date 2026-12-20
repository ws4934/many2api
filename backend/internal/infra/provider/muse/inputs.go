package muse

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"path"
	"strings"
	"unicode"

	"github.com/gabriel-vasile/mimetype"

	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/pkg/mediafile"
)

type attachmentReference struct {
	URL, Name       string
	Kind            mediaKind
	RequiresFileRef bool
}

var audioFormats = map[string]string{
	"mp3": "audio/mpeg", "wav": "audio/wav", "m4a": "audio/mp4",
	"ogg": "audio/ogg", "flac": "audio/flac", "aac": "audio/aac", "opus": "audio/ogg",
}

var imageExtensions = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp", "image/gif": ".gif"}

var referenceExtensions = map[string]string{
	"audio/mpeg": ".mp3", "audio/wav": ".wav", "audio/mp4": ".m4a", "audio/ogg": ".ogg",
	"audio/flac": ".flac", "audio/aac": ".aac",
	"application/pdf": ".pdf", "application/msword": ".doc",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": ".docx",
}

func attachmentLabels(refs []attachmentReference) string {
	labels := make([]string, 0, len(refs))
	for _, ref := range refs {
		labels = append(labels, "["+string(ref.Kind)+"]")
	}
	return strings.Join(labels, " ")
}

// Both forms number each type independently, starting at one.
func referenceLegend(refs []attachmentReference) string {
	if len(refs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(" Attachment order:")
	counts := make(map[mediaKind]int)
	for i, ref := range refs {
		var label, tag string
		switch ref.Kind {
		case mediaImage:
			label, tag = "图", "Image"
		case mediaVideo:
			label, tag = "视频", "Video"
		case mediaAudio:
			label, tag = "音频", "Audio"
		default:
			continue
		}
		counts[ref.Kind]++
		fmt.Fprintf(&b, " [%s%d] / @%s%d = attachment %d.", label, counts[ref.Kind], tag, counts[ref.Kind], i+1)
	}
	return b.String()
}

const (
	maxInputAttachments = 10
	maxInputTotalBytes  = 100 << 20
	maxDocumentBytes    = 25 << 20
)

func validateFile(mime string, size int) error {
	switch {
	case strings.TrimSpace(mime) == "" || size == 0:
		return badRequest("Muse 附件内容和 MIME 类型不能为空")
	case strings.HasPrefix(mime, "video/"):
		if size > maxInputTotalBytes {
			return badRequest("Muse 单个视频不能超过 100 MiB")
		}
	case size > maxDocumentBytes:
		return badRequest("Muse 单个非视频文件不能超过 25 MiB")
	}
	return nil
}

func withFiles(refs []attachmentReference, files []provider.ReferenceFile) []attachmentReference {
	for _, file := range files {
		ref := file.URL
		if file.Data != "" {
			ref = file.Data
			if !strings.HasPrefix(ref, "data:") {
				ref = "data:application/octet-stream;base64," + ref
			}
		}
		refs = append(refs, attachmentReference{Kind: mediaAny, URL: ref, Name: file.Filename, RequiresFileRef: file.RequiresFileRef})
	}
	return refs
}

func imageReferences(images []string) []attachmentReference {
	refs := make([]attachmentReference, len(images))
	for i, url := range images {
		refs[i] = attachmentReference{URL: url, Kind: mediaImage}
	}
	return refs
}

func (a client) readReferences(ctx context.Context, refs []attachmentReference) ([]attachment, error) {
	if len(refs) > maxInputAttachments {
		return nil, badRequest("Muse 每条消息最多支持 10 个输入附件")
	}
	inputs := make([]attachment, 0, len(refs))
	total := 0
	for _, ref := range refs {
		if total == maxInputTotalBytes {
			return nil, badRequest("Muse 输入附件总大小不能超过 100 MiB")
		}
		input, err := a.readAttachment(ctx, ref.URL, ref.Kind, maxInputTotalBytes-total)
		if err != nil {
			return nil, err
		}
		total += len(input.Data)
		input.RequiresFileRef = ref.RequiresFileRef
		if name := strings.TrimSpace(ref.Name); name != "" {
			name = path.Base(strings.ReplaceAll(name, `\`, "/"))
			name = strings.Map(func(r rune) rune {
				if unicode.IsControl(r) {
					return -1
				}
				return r
			}, name)
			if name != "" && name != "." && name != ".." && name != "/" {
				if path.Ext(input.Name) == "" {
					input.Name = name
				} else {
					input.Name = strings.TrimSuffix(name, path.Ext(name)) + path.Ext(input.Name)
				}
			}
		}
		if a.numberFiles || ref.Kind != mediaAny {
			input.Name = fmt.Sprintf("reference-%d-%s", len(inputs)+1, input.Name)
		} else if input.Name == "attachment" {
			switch {
			case strings.HasPrefix(input.MIME, "text/"):
				input.Name += ".txt"
			case input.MIME == "application/json":
				input.Name += ".json"
			default:
				input.Name += ".bin"
			}
		}
		inputs = append(inputs, input)
	}
	return inputs, nil
}

// readAttachment loads a staged job input, a data URI or
// an https URL.
func (a client) readAttachment(ctx context.Context, ref string, kind mediaKind, remaining int) (attachment, error) {
	// An arbitrary file can itself be a video. Determine the final limit
	// from its bytes, never from a caller-supplied Content-Type.
	limit := min(remaining, a.fileLimit)
	switch {
	case kind == mediaImage:
		limit = min(limit, media.MaxInputAssetBytes)
	case kind == mediaAudio:
		limit = min(limit, maxDocumentBytes)
	}
	tooLarge := func() error {
		return badRequest(fmt.Sprintf("Muse 单个素材或附件合计超限，本次最多可读取 %d 字节", limit))
	}
	ref = strings.TrimSpace(ref)
	var data []byte
	switch meta, payload, _ := strings.Cut(ref, ","); {
	case provider.IsInputReference(ref):
		raw, _, err := provider.ReadInput(ctx, ref)
		if err != nil {
			return attachment{}, err
		}
		data = raw
	case strings.HasPrefix(meta, "data:") && strings.HasSuffix(meta, ";base64"):
		if len(payload) > base64.StdEncoding.EncodedLen(limit) {
			return attachment{}, tooLarge()
		}
		if mime, _, _ := strings.Cut(strings.TrimPrefix(meta, "data:"), ";"); kind == mediaAny && strings.TrimSpace(mime) == "" {
			return attachment{}, badRequest("Muse 附件的 data URI 缺少 MIME 类型")
		}
		raw, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return attachment{}, badRequest("输入素材的 data URI 不是有效的 Base64")
		}
		data = raw
	case strings.HasPrefix(ref, "https://") && a.fetchRemote != nil:
		raw, err := a.fetchRemote(ctx, ref, int64(limit))
		if err != nil {
			if ctx.Err() != nil {
				return attachment{}, ctx.Err()
			}
			return attachment{}, badRequest("无法下载输入素材（需可公网访问的 https 地址）")
		}
		data = raw
	default:
		return attachment{}, badRequest("输入素材必须是 Base64 data URI 或 https URL")
	}
	if len(data) > limit {
		return attachment{}, tooLarge()
	}
	if len(data) == 0 {
		return attachment{}, badRequest("输入素材不能为空")
	}
	if kind == mediaAudio || kind == mediaAny {
		detected, _, _ := strings.Cut(mimetype.Detect(data).String(), ";")
		if detected == "audio/x-m4a" {
			detected = "audio/mp4"
		} else if !strings.HasPrefix(detected, "audio/") {
			if video := mediafile.VideoType(data); video != "" {
				detected = video
			}
		}
		if err := validateFile(detected, len(data)); err != nil {
			return attachment{}, err
		}
		if kind == mediaAudio && (!strings.HasPrefix(detected, "audio/") || referenceExtensions[detected] == "") {
			return attachment{}, badRequest("输入音频只支持 MP3、WAV、M4A、Ogg/Opus、FLAC 或 AAC")
		}
		if strings.HasPrefix(ref, "data:application/pdf;") && detected != "application/pdf" {
			return attachment{}, badRequest("输入文件不是有效的 PDF")
		}
		// For arbitrary documents keep the caller's basename and extension.
		// For media and known document types use the content-derived extension.
		ext := referenceExtensions[detected]
		if imageExt := imageExtensions[detected]; imageExt != "" {
			ext = imageExt
		}
		if videoExt, ok := mediafile.VideoExtension(detected); ok {
			ext = videoExt
		}
		return attachment{Name: "attachment" + ext, MIME: detected, Data: data}, nil
	}
	if kind == mediaVideo {
		mime := mediafile.VideoType(data)
		ext, ok := mediafile.VideoExtension(mime)
		if !ok {
			return attachment{}, badRequest("参考视频只支持 MP4、MOV 或 WebM")
		}
		seconds, ok := mediafile.VideoDuration(data)
		if !ok {
			return attachment{}, badRequest("无法读取参考视频时长，请提供包含有效时长信息的视频")
		}
		if seconds > 120 {
			return attachment{}, badRequest("参考视频时长不能超过 120 秒")
		}
		return attachment{Name: "video" + ext, MIME: mime, Data: data}, nil
	}
	mime := http.DetectContentType(data)
	extension := imageExtensions[mime]
	if extension == "" {
		return attachment{}, badRequest("输入素材只支持 PNG、JPEG、WebP 或 GIF")
	}
	return attachment{Name: "image" + extension, MIME: mime, Data: data}, nil
}
