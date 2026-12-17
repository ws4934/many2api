package inference

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/domain/media"
)

// Read parts in wire order so mixing file uploads with URLs cannot renumber
// @ImageN / @VideoN. Never persist multipart filenames as local paths.
func readVideoParts(reader *multipart.Reader, r *videoGenerationRequest) error {
	single := map[string]**videoGenerationImage{
		"image": &r.Image, "input_reference": &r.InputReference, "image_url": &r.ImageURL, "reference_image": &r.ReferenceImage,
		"last_frame": &r.LastFrame, "video": &r.Video, "video_url": &r.VideoURL,
	}
	lists := map[string]*[]videoGenerationImage{"images": &r.Images, "reference_images": &r.ReferenceImages, "videos": &r.Videos, "reference_videos": &r.ReferenceVideos, "audios": &r.Audios}
	fields := map[string]*string{"model": &r.Model, "prompt": &r.Prompt, "size": &r.Size, "quality": &r.Quality, "aspect_ratio": &r.AspectRatio, "resolution": &r.Resolution, "video_mode": &r.VideoMode}
	for n := 0; ; n++ {
		part, err := reader.NextPart()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if n >= 128 {
			return multipart.ErrMessageTooLarge
		}
		name := strings.TrimSuffix(part.FormName(), "[]")
		file := part.FileName() != ""
		limit := int64(media.MaxInputJSONBytes)
		if file {
			limit = media.MaxInputAssetBytes
		}
		data, err := io.ReadAll(io.LimitReader(part, limit+1))
		if err != nil {
			return err
		}
		if int64(len(data)) > limit {
			return multipart.ErrMessageTooLarge
		}
		if file && ((single[name] == nil && lists[name] == nil) || name == "audios") {
			return fmt.Errorf("%s 不支持文件上传", name)
		}
		if target := fields[name]; target != nil {
			*target = string(data)
			continue
		}
		switch name {
		case "duration", "seconds":
			raw, _ := json.Marshal(strings.TrimSpace(string(data)))
			if name == "duration" {
				r.Duration = raw
			} else {
				r.Seconds = raw
			}
			continue
		case "generate_audio":
			if err := json.Unmarshal(data, &r.GenerateAudio); err != nil {
				return errors.New("generate_audio 必须是布尔值")
			}
			continue
		case "reference_audios":
			if err := json.Unmarshal(data, &r.ReferenceAudios); err != nil {
				return errors.New("reference_audios 需要 JSON 数组")
			}
			continue
		case "keyframes":
			if err := json.Unmarshal(data, &r.Keyframes); err != nil {
				return errors.New("keyframes 需要 JSON 数组")
			}
			continue
		}
		if single[name] == nil && lists[name] == nil {
			continue
		}
		var values []videoGenerationImage
		if file {
			uri, err := videoFileURI(data, name == "video" || name == "video_url" || name == "videos" || name == "reference_videos")
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			values = []videoGenerationImage{{URL: uri}}
		} else {
			text := strings.TrimSpace(string(data))
			switch {
			case strings.HasPrefix(text, "["):
				if err := json.Unmarshal(data, &values); err != nil {
					return fmt.Errorf("%s 素材列表无效", name)
				}
			case strings.HasPrefix(text, "{"):
				var value videoGenerationImage
				if err := json.Unmarshal(data, &value); err != nil {
					return fmt.Errorf("%s 素材无效", name)
				}
				values = []videoGenerationImage{value}
			default:
				values = []videoGenerationImage{{URL: text}}
			}
		}
		if target := single[name]; target != nil {
			if *target != nil || len(values) != 1 {
				return fmt.Errorf("%s 只能提供一个素材", name)
			}
			*target = &values[0]
		} else {
			target := lists[name]
			*target = append(*target, values...)
		}
	}
}
