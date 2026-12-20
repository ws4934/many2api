package inference

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/gin-gonic/gin"
)

var (
	errGIFOptions     = errors.New("GIF 输出不支持流式传输、partial_images、蒙版或 output_compression")
	errImageFileID    = errors.New("当前暂不支持 file_id 图片引用，请改用 image_url、url 或 Base64")
	errImageReference = errors.New("图片必须是 Base64 图片 data URI、https URL、Base64 字符串，或包含 image_url、url、b64_json 的对象")
)

// Only synchronous requests may carry raw document bytes. Queued video
// jobs persist URLs, like audios, rather than storing documents in job JSON.
func normalizeReferenceFiles(files []provider.ReferenceFile, allowData bool) error {
	for i := range files {
		f := &files[i]
		f.URL, f.Data = strings.TrimSpace(f.URL), strings.TrimSpace(f.Data)
		if allowData && f.Data != "" && f.URL == "" {
			continue
		}
		u, err := url.Parse(f.URL)
		if f.Data != "" || err != nil || !strings.HasPrefix(f.URL, "https://") || u.Hostname() == "" || u.User != nil {
			if allowData {
				return fmt.Errorf("files[%d] 必须且只能提供 HTTPS file_url 或 Base64 file_data", i)
			}
			return fmt.Errorf("files[%d] 仅支持 HTTPS file_url", i)
		}
	}
	return nil
}

func readImageRequest(c *gin.Context, edit bool) (imageRequest, bool) {
	var r imageRequest
	var err error
	switch {
	case isJSONRequest(c):
		// Decode a single JSON value directly from the captured body. A second
		// json.Decoder buffer would duplicate all inline reference images.
		var buf bytes.Buffer
		if n := c.Request.ContentLength; n > 0 {
			buf.Grow(int(min(n, 8<<20)) + bytes.MinRead)
		}
		if _, err = buf.ReadFrom(c.Request.Body); err == nil {
			captureRequestParameters(c, buf.Bytes())
			err = json.Unmarshal(buf.Bytes(), &r)
		}
	case edit && isMultipartRequest(c):
		err = readImageParts(c, &r)
	default:
		message := "图片生成仅支持 application/json"
		if edit {
			message = "图片编辑仅支持 application/json 或 multipart/form-data"
		}
		writeOpenAIError(c, http.StatusUnsupportedMediaType, "invalid_request", message)
		return r, false
	}
	if err == nil {
		return r, true
	}
	var tooLarge *http.MaxBytesError
	var param *imageFormError
	switch {
	case errors.As(err, &tooLarge) || errors.Is(err, multipart.ErrMessageTooLarge):
		writeOpenAIError(c, http.StatusRequestEntityTooLarge, "request_too_large", "请求体超过限制")
	case errors.Is(err, errImageFileID):
		writeOpenAIError(c, http.StatusBadRequest, "unsupported_parameter", errImageFileID.Error())
	case errors.As(err, &param):
		writeOpenAIError(c, http.StatusBadRequest, "invalid_parameter", param.Error())
	case errors.Is(err, errImageReference):
		writeOpenAIError(c, http.StatusBadRequest, "invalid_request", errImageReference.Error())
	default:
		writeOpenAIError(c, http.StatusBadRequest, "invalid_request", "图片请求格式无效")
	}
	return r, false
}

func isMultipartRequest(c *gin.Context) bool {
	mediaType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	return err == nil && strings.EqualFold(mediaType, "multipart/form-data")
}

// A field may contain a single reference or a flat list. Decode directly into
// normalized strings rather than copying each inline image into RawMessages.
type imageSources []string

func (s *imageSources) UnmarshalJSON(raw []byte) error {
	if bytes.Equal(raw, []byte("null")) {
		*s = nil
		return nil
	}
	if len(raw) > 0 && raw[0] == '[' {
		var items []imageSource
		if err := json.Unmarshal(raw, &items); err != nil {
			return err
		}
		*s = make(imageSources, 0, len(items))
		for _, item := range items {
			if item != "" {
				*s = append(*s, string(item))
			}
		}
		return nil
	}
	var item imageSource
	if err := item.UnmarshalJSON(raw); err != nil {
		return err
	}
	*s = imageSources{string(item)}
	return nil
}

// Both Images and Responses clients send image_url as a string or {url}.
type imageURLValue string

func (u *imageURLValue) UnmarshalJSON(raw []byte) error {
	if raw[0] == '{' {
		var object struct {
			URL    string `json:"url"`
			FileID string `json:"file_id"`
		}
		if err := json.Unmarshal(raw, &object); err != nil {
			return errImageReference
		}
		if object.FileID != "" {
			return errImageFileID
		}
		*u = imageURLValue(object.URL)
		return nil
	}
	return json.Unmarshal(raw, (*string)(u))
}

type imageSource string

func (s *imageSource) UnmarshalJSON(raw []byte) error {
	var value string
	switch raw[0] {
	case 'n':
		return nil
	case '"':
		if err := json.Unmarshal(raw, &value); err != nil {
			return errImageReference
		}
	case '{':
		var object struct {
			ImageURL imageURLValue `json:"image_url"`
			URL      string        `json:"url"`
			B64JSON  string        `json:"b64_json"`
			Base64   string        `json:"base64"`
			FileID   string        `json:"file_id"`
		}
		if err := json.Unmarshal(raw, &object); err != nil {
			return err
		}
		if object.FileID != "" {
			return errImageFileID
		}
		value = cmp.Or(object.B64JSON, object.Base64, object.URL, string(object.ImageURL))
	default:
		return errImageReference
	}
	normalized, err := imageInputURL(value)
	*s = imageSource(normalized)
	return err
}

// Providers fetch remote references and enforce their own content and size limits.
func imageInputURL(value string) (string, error) {
	value = strings.TrimSpace(value)
	switch {
	case len(value) >= 8 && strings.EqualFold(value[:8], "https://"):
		u, err := url.Parse(value)
		if err != nil || u.Hostname() == "" {
			return "", errImageReference
		}
		return value, nil
	case len(value) >= 5 && strings.EqualFold(value[:5], "data:"):
		header, payload, ok := strings.Cut(value, ",")
		header = strings.ToLower(header)
		if !ok || strings.TrimSpace(payload) == "" || !strings.HasPrefix(header, "data:image/") || !strings.HasSuffix(header, ";base64") {
			return "", errImageReference
		}
		return value, nil
	}
	// Validate the whole encoding but retain only the MIME sniffing prefix.
	if strings.ContainsAny(value, "\r\n") {
		value = strings.ReplaceAll(strings.ReplaceAll(value, "\r", ""), "\n", "")
	}
	if len(value) < 4 || len(value)%4 != 0 || strings.Contains(value[:len(value)-2], "=") {
		return "", errImageReference
	}
	decoder := base64.NewDecoder(base64.StdEncoding, strings.NewReader(value))
	var header [512]byte
	n, err := io.ReadFull(decoder, header[:])
	if err != nil && err != io.ErrUnexpectedEOF {
		return "", errImageReference
	}
	typ := http.DetectContentType(header[:n])
	if !strings.HasPrefix(typ, "image/") {
		return "", errImageReference
	}
	if _, err = io.Copy(io.Discard, decoder); err != nil {
		return "", errImageReference
	}
	return "data:" + typ + ";base64," + value, nil
}

func imageDataURI(raw []byte) (string, error) {
	typ := http.DetectContentType(raw)
	if !strings.HasPrefix(typ, "image/") {
		return "", errImageReference
	}
	return "data:" + typ + ";base64," + base64.StdEncoding.EncodeToString(raw), nil
}
