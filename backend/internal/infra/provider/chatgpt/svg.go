package chatgpt

import (
	"context"
	"errors"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/pkg/mediafile"
)

// SVG is a text conversation, not a raster image conversion. Use the same
// submission fence and never retry a paid turn to repair invalid markup.
func (a *Adapter) generateSVG(ctx context.Context, credential account.Credential, c credentials, job imageJob) (imageOutput, bool, error) {
	prompt := job.prompt + "\n\nReturn only one static SVG document with xmlns=\"http://www.w3.org/2000/svg\" and a numeric viewBox. Use paths, basic shapes, groups, gradients, text and presentation attributes only. No style, scripts, images, links, animations, filters, use, external resources or XML declaration."
	if job.size != "" && job.size != "auto" {
		prompt += " Size: " + job.size + "."
	}
	if job.background != "" {
		prompt += " Background: " + job.background + "."
	}
	var answer strings.Builder
	sent, err := a.attempt(ctx, credential, nil, func(ctx context.Context) error {
		w, err := wire(ctx, c)
		if err != nil {
			return err
		}
		req := wireChatRequest{Model: "auto", Messages: []wireMessage{{Role: "user", Content: prompt}}}
		return NewOpenAIChat(a.image).Stream(ctx, w, req, func(event OpenAIChatEvent) error {
			if answer.Len()+len(event.Text) > mediafile.MaxSVGBytes {
				return provider.NewMediaPostProcessingError(provider.MediaPostProcessingDownload, invalidImageOutput("SVG 内容超过限制"))
			}
			answer.WriteString(event.Text)
			return nil
		})
	})
	if err != nil {
		return imageOutput{}, sent, err
	}
	text := answer.String()
	start, end := strings.Index(text, "<svg"), strings.LastIndex(text, "</svg>")
	if start < 0 || end < start {
		return imageOutput{}, true, invalidSVG()
	}
	data := []byte(text[start : end+len("</svg>")])
	asset, width, height, err := a.saveSVG(context.WithoutCancel(ctx), data)
	if errors.Is(err, mediafile.ErrInvalidSVG) {
		return imageOutput{}, true, invalidSVG()
	}
	if err != nil {
		return imageOutput{}, true, provider.NewMediaPostProcessingError(provider.MediaPostProcessingStorage, err)
	}
	return imageOutput{data: data, asset: asset, width: width, height: height}, true, nil
}

func (a *Adapter) saveSVG(ctx context.Context, data []byte) (media.Asset, int, int, error) {
	if store, ok := a.assets.(interface {
		SaveSVG(context.Context, []byte) (media.Asset, int, int, error)
	}); ok {
		return store.SaveSVG(ctx, data)
	}
	// Third-party stores may only implement ImageAssetStore.
	w, h, ok := mediafile.StaticSVG(data)
	if !ok {
		return media.Asset{}, 0, 0, mediafile.ErrInvalidSVG
	}
	asset, err := a.assets.SaveImage(ctx, data)
	return asset, w, h, err
}

func invalidSVG() error {
	return provider.NewMediaPostProcessingError(provider.MediaPostProcessingDownload, invalidImageOutput("上游未返回安全有效的静态 SVG"))
}
