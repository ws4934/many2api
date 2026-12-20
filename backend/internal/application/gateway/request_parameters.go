package gateway

import "github.com/chenyme/grok2api/backend/internal/infra/provider"

func imageParameters(model, prompt string, o provider.ImageRequestOptions) map[string]any {
	values := map[string]any{
		"model": model, "prompt": prompt, "n": o.Count, "size": o.Size, "aspect_ratio": o.AspectRatio,
		"resolution": o.Resolution, "quality": o.Quality, "response_format": o.ResponseFormat,
		"output_format": o.OutputFormat, "background": o.Background, "stream": o.Streaming, "partial_images": o.PartialImages,
		"complexity": o.Complexity, "frame_count": o.FrameCount, "frame_duration_ms": o.FrameDurationMS, "output_compression": o.OutputCompression,
		"input_images": o.InputImages, "has_mask": o.HasMask,
	}
	if o.ReferenceFiles > 0 {
		values["reference_files"] = o.ReferenceFiles
	}
	return values
}

func videoParameters(input VideoInput) map[string]any {
	values := map[string]any{"model": input.PublicModel, "prompt": input.Prompt, "operation": input.Operation, "duration": input.Duration, "aspect_ratio": input.AspectRatio, "resolution": input.Resolution, "image": input.ImageURL, "last_frame": input.LastFrameURL, "reference_images": input.ReferenceURLs, "reference_videos": input.ReferenceVideoURLs, "reference_audios": input.ReferenceAudios, "video": input.VideoURL}
	if len(input.Files) > 0 {
		values["reference_files"] = len(input.Files)
	}
	if len(input.AudioURLs) > 0 {
		values["audio_files"] = len(input.AudioURLs)
	}
	if len(input.Keyframes) > 0 {
		values["keyframes"] = input.Keyframes
	}
	if input.GenerateAudio != nil {
		values["generate_audio"] = *input.GenerateAudio
	}
	return values
}

func imageJobParameters(input ImageJobInput) map[string]any {
	return map[string]any{"model": input.PublicModel, "prompt": input.Prompt, "n": max(1, input.Count), "size": input.Size, "quality": input.Quality, "complexity": input.Complexity, "frame_count": input.FrameCount, "frame_duration_ms": input.FrameDurationMS, "output_format": input.OutputFormat, "background": input.Background, "images": input.ImageURLs, "mask": input.MaskURL}
}
