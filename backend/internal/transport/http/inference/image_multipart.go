package inference

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

type imageFormError struct{ field, kind string }

func (e *imageFormError) Error() string { return e.field + " 必须是" + e.kind }

// Read the parts in wire order. ParseMultipartForm splits files and values by
// name and loses the order of @Image1, @Image2 when a client mixes them.
func readImageParts(c *gin.Context, r *imageRequest) error {
	reader, err := c.Request.MultipartReader()
	if err != nil {
		return err
	}
	// Use the request size as a bounded capacity hint once, never per part.
	hint := int(max(0, min(c.Request.ContentLength, 8<<20)))
	fields := url.Values{}
	audit := map[string][]any{}
	for n := 0; ; n++ {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if n >= 1000 {
			return multipart.ErrMessageTooLarge
		}
		name := part.FormName()
		if name == "" {
			continue
		}
		var dest *imageSources
		switch strings.TrimSuffix(name, "[]") {
		case "image", "images", "image_url":
			dest = &r.Images
		case "mask":
			dest = &r.Mask
		}
		if filename := part.FileName(); filename != "" {
			if dest == nil {
				continue
			}
			uri, size, err := readImageFile(part, hint)
			hint = 0
			if err != nil {
				return err
			}
			*dest = append(*dest, uri)
			audit[name] = append(audit[name], map[string]any{"filename": filename, "size_bytes": size, "content_type": part.Header.Get("Content-Type")})
			continue
		}
		var text strings.Builder
		if dest != nil && hint > 0 {
			text.Grow(hint)
			hint = 0
		}
		if _, err := io.Copy(&text, part); err != nil {
			return err
		}
		if dest == nil {
			fields.Add(name, text.String())
			audit[name] = append(audit[name], text.String())
			continue
		}
		audit[name] = append(audit[name], "[MEDIA OMITTED]")
		value := strings.TrimSpace(text.String())
		if strings.HasPrefix(value, "[") || strings.HasPrefix(value, "{") {
			var sources imageSources
			if err := json.Unmarshal([]byte(value), &sources); err != nil {
				return err
			}
			*dest = append(*dest, sources...)
		} else {
			uri, err := imageInputURL(value)
			if err != nil {
				return err
			}
			*dest = append(*dest, uri)
		}
	}
	captureRequestParameters(c, audit)
	r.Model, r.Prompt = fields.Get("model"), fields.Get("prompt")
	r.Size, r.AspectRatio, r.Resolution = fields.Get("size"), fields.Get("aspect_ratio"), fields.Get("resolution")
	r.Quality, r.ResponseFormat, r.OutputFormat = fields.Get("quality"), fields.Get("response_format"), fields.Get("output_format")
	r.Background, r.Complexity = fields.Get("background"), fields.Get("complexity")
	for _, param := range []struct {
		name   string
		target **int
	}{
		{"n", &r.Count}, {"partial_images", &r.PartialImages}, {"frame_count", &r.FrameCount},
		{"frame_duration_ms", &r.FrameDurationMS}, {"output_compression", &r.OutputCompression},
	} {
		if value := strings.TrimSpace(fields.Get(param.name)); value != "" {
			v, err := strconv.Atoi(value)
			if err != nil {
				return &imageFormError{param.name, "整数"}
			}
			*param.target = &v
		}
	}
	if value := strings.TrimSpace(fields.Get("stream")); value != "" {
		if r.Stream, err = strconv.ParseBool(value); err != nil {
			return &imageFormError{"stream", "布尔值"}
		}
	}
	return nil
}

// Keep only the encoded reference, not both the file and a full Base64 copy.
func readImageFile(src io.Reader, hint int) (string, int64, error) {
	var header [512]byte
	n, err := io.ReadFull(src, header[:])
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return "", 0, err
	}
	typ := http.DetectContentType(header[:n])
	if !strings.HasPrefix(typ, "image/") {
		// Surface MaxBytesReader failures even if the prefix isn't an image.
		if _, err := io.Copy(io.Discard, src); err != nil {
			return "", 0, err
		}
		return "", 0, errImageReference
	}
	var out strings.Builder
	out.Grow(base64.StdEncoding.EncodedLen(hint) + 64)
	out.WriteString("data:" + typ + ";base64,")
	encoder := base64.NewEncoder(base64.StdEncoding, &out)
	size, err := io.Copy(encoder, io.MultiReader(bytes.NewReader(header[:n]), src))
	if err != nil {
		return "", 0, err
	}
	if err := encoder.Close(); err != nil {
		return "", 0, err
	}
	return out.String(), size, nil
}
