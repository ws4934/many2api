// Event decoding adapted from CoolkHz/muse-protocol-go, MIT (see protocol.LICENSE).
package muse

import (
	"cmp"
	"regexp"
	"strings"
)

type mediaRef struct {
	Kind string
	Path string
	URL  string
}

func (m mediaRef) id() string { return cmp.Or(m.Path, m.URL) }

func str(m map[string]any, key string) string { v, _ := m[key].(string); return v }

func mediaLifecycle(payload map[string]any) (active, completed bool) {
	md, _ := payload["metadata"].(map[string]any)
	if streaming, _ := md["streaming"].(bool); streaming {
		return true, false
	}
	state := str(payload, "status")
	if state == "" {
		state = str(payload, "state")
	}
	switch state {
	case "pending", "queued", "running", "in_progress", "streaming":
		return true, false
	case "completed", "done", "failed", "cancelled", "canceled", "error", "success", "succeeded":
		return false, true
	default:
		return false, false // An unknown status is not proof of completion.
	}
}

func eventName(ev map[string]any) string {
	if n := str(ev, "event_name"); n != "" {
		return n
	}
	return str(ev, "event")
}

func asText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var b strings.Builder
		for _, it := range t {
			b.WriteString(asText(it))
		}
		return b.String()
	case map[string]any:
		for _, k := range []string{"text", "display_text", "content"} {
			if x, ok := t[k]; ok {
				return asText(x)
			}
		}
	}
	return ""
}

func eventText(ev map[string]any) string {
	for _, k := range []string{"display_text", "text"} {
		if t := asText(ev[k]); t != "" {
			return t
		}
	}
	if p, ok := ev["payload"].(map[string]any); ok {
		for _, k := range []string{"display_text", "text", "content", "delta"} {
			if t := asText(p[k]); t != "" {
				return t
			}
		}
	}
	return ""
}

func historyEvents(data any) []map[string]any {
	m, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	if r, ok := m["result"].(map[string]any); ok {
		m = r
	}
	for _, k := range []string{"chat_events", "events", "history"} {
		if list, ok := m[k].([]any); ok {
			out := make([]map[string]any, 0, len(list))
			for _, it := range list {
				if ev, ok := it.(map[string]any); ok {
					out = append(out, ev)
				}
			}
			return out
		}
	}
	return nil
}

var (
	videoExtRe = regexp.MustCompile(`\.(mp4|webm|mov)(\?|$)`)
	sandboxRe  = regexp.MustCompile(`sandbox://[^\s)"'\]]+`)
	imageExtRe = regexp.MustCompile(`\.(png|jpe?g|webp|gif)(\?|$)`)
)

// extractMedia walks events for image/video artifacts (paths in the VM
// workspace or URLs).
func extractMedia(events []map[string]any) []mediaRef {
	seen := map[string]bool{}
	var out []mediaRef
	add := func(m mediaRef) {
		if m.id() != "" && !seen[m.id()] {
			seen[m.id()] = true
			out = append(out, m)
		}
	}
	var walk func(v any, hint string)
	walk = func(v any, hint string) {
		switch t := v.(type) {
		case map[string]any:
			kind := hint
			if k := str(t, "kind"); k == "image" || k == "video" {
				kind = k
			}
			path := str(t, "path")
			if path == "" {
				path = str(t, "image_path")
			}
			if path == "" {
				path = str(t, "video_path")
			}
			u := ""
			if vs, ok := t["variants"].(map[string]any); ok {
				u = str(vs, "original")
			}
			if u == "" {
				u = str(t, "url")
			}
			mime := str(t, "mime")
			if mime == "" {
				mime = str(t, "mime_type")
			}
			if mime == "" {
				mime = str(t, "mimeType")
			}
			mk := kind
			if strings.HasPrefix(mime, "video/") {
				mk = "video"
			} else if strings.HasPrefix(mime, "image/") {
				mk = "image"
			}
			if mk == "" {
				if p := strings.ToLower(path + u); videoExtRe.MatchString(p) {
					mk = "video"
				} else if imageExtRe.MatchString(p) {
					mk = "image"
				}
			}
			if strings.HasPrefix(u, "sandbox://") {
				path, u = u, ""
			}
			if (path != "" || u != "") && (mk == "image" || mk == "video") {
				add(mediaRef{Kind: mk, Path: normPath(path), URL: u})
			}
			for k, x := range t {
				switch k {
				case "path", "image_path", "video_path", "url", "variants", "mime", "mime_type", "mimeType":
					continue
				}
				walk(x, kind)
			}
		case []any:
			for _, x := range t {
				walk(x, hint)
			}
		case string:
			for _, m := range sandboxRe.FindAllString(t, -1) {
				walk(map[string]any{"path": m}, hint)
			}
		}
	}
	for _, ev := range events {
		p, _ := ev["payload"].(map[string]any)
		if str(ev, "reply_to_message_id") != "" || str(p, "reply_to_message_id") != "" {
			continue
		}
		hint := ""
		if k := str(p, "kind"); k == "image" || k == "video" {
			hint = k
		}
		if eventName(ev) == "delta.presentation" || p["images"] != nil || p["videos"] != nil {
			walk(p, hint)
		}
		if r, ok := ev["resources"]; ok {
			walk(r, hint)
		}
		if eventName(ev) == "message.assistant" {
			walk(eventText(ev), hint)
		}
	}
	return out
}

func normPath(p string) string {
	p = strings.TrimPrefix(strings.TrimSpace(p), "sandbox://")
	p = strings.ReplaceAll(p, "\\", "/")
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	return strings.TrimLeft(p, "/")
}
