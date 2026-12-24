package muse

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/CoolkHz/muse-protocol-go/hatch"
	"github.com/google/uuid"
)

const inlineBytes = 8 << 20

var unsafeFileChar = regexp.MustCompile(`[^a-zA-Z0-9._-]`)

func uploadPath(name string, index int) string {
	clean := unsafeFileChar.ReplaceAllString(name, "_")
	ext := path.Ext(clean)
	stem := strings.Trim(strings.TrimSuffix(clean, ext), ".")
	if stem == "" || len(stem) > 160 {
		stem = "attachment"
	}
	if len(ext) > 24 {
		ext = ".bin"
	}
	return fmt.Sprintf("workspace/user/files/%s_%d_%s%s", stem, index, uuid.NewString(), ext)
}

type protocolItem struct {
	Type     string `json:"type"`
	MIME     string `json:"mime_type,omitempty"`
	Filename string `json:"filename,omitempty"`
	Data     []byte `json:"data_base64,omitempty"`
	Path     string `json:"path,omitempty"`
	Text     string `json:"text,omitempty"`
}

// Reserve space for images first, but preserve the original item order: the
// prompt's numbered references (including the source clip) depend on it.
func attachmentItems(inputs []attachment) ([]protocolItem, error) {
	items := make([]protocolItem, len(inputs), len(inputs)+1)
	budget := inlineBytes
	for i, input := range inputs {
		mime := strings.ToLower(strings.TrimSpace(input.MIME))
		if err := validateFile(mime, len(input.Data)); err != nil {
			return nil, err
		}
		item := &items[i]
		item.Filename, item.MIME = input.Name, mime
		if imageExtensions[mime] != "" && !input.RequiresFileRef && len(input.Data) <= budget {
			item.Type, item.Data = "image", input.Data
			budget -= len(input.Data)
		}
	}
	for i, input := range inputs {
		item := &items[i]
		if item.Type != "" {
			continue
		}
		if input.RequiresFileRef || strings.HasPrefix(item.MIME, "video/") || len(input.Data) >= inlineBytes || len(input.Data) > budget {
			item.Type, item.Path = "file_ref", uploadPath(input.Name, i+1)
		} else {
			item.Type, item.Data = "file", input.Data
			budget -= len(input.Data)
		}
	}
	return items, nil
}

// Only clean up the files this invocation created. A disconnected submitted
// turn may still be reading its inputs, so leave those for the upstream job.
type turnUploads struct {
	paths []string
	inUse bool
}

func (u *turnUploads) cleanup(ctx context.Context, conn *hatch.Conn) {
	if len(u.paths) == 0 {
		return
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	for _, path := range u.paths {
		if cleanup.Err() != nil || !conn.Alive() {
			break
		}
		_, _ = conn.DoJSON(cleanup, hatch.ServiceDaemon, http.MethodPost, "/fs/delete", map[string]any{"path": path, "recursive": false})
	}
}

func (u *turnUploads) submit(ctx context.Context, conn *hatch.Conn, thread, zone string, job mediaJob) (*hatch.Stream, error) {
	node := uuid.NewString()
	register, cancel := context.WithTimeout(ctx, 15*time.Second)
	_, _ = conn.DoJSON(register, hatch.ServiceDaemon, http.MethodPost, "/api/nodes/register", map[string]any{
		"node_id": node, "display_name": "Web", "platform": "web", "commands_v2": map[string]any{"ping": map[string]string{"description": "Connection liveness check"}},
	})
	cancel()
	items, err := attachmentItems(job.Inputs)
	if err != nil {
		return nil, err
	}
	for i, item := range items {
		if remote := item.Path; remote != "" {
			u.paths = append(u.paths, remote)
			if err := uploadFile(ctx, conn, remote, job.Inputs[i].Data); err != nil {
				return nil, err
			}
		}
	}
	items = append(items, protocolItem{Type: "text", Text: job.Prompt})
	body, err := json.Marshal(map[string]any{"items": items, "message": job.Prompt, "node_id": node, "session_id": thread, "timezone": zone,
		"metadata":     map[string]bool{"thread_is_dictation_used": false},
		"capabilities": []string{"chat_cancel", "delta_stream", "custom_reactions", "custom_reactions_facebook_thumbs_up_v1"}})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	u.inUse = true
	if job.OnSent != nil {
		job.OnSent()
	}
	return conn.OpenContext(ctx, hatch.Request{Method: http.MethodPost, Path: "/chat/stream", Body: body})
}

// Never retry an ambiguous append or send a reference to a partial upload.
func uploadFile(ctx context.Context, conn *hatch.Conn, path string, data []byte) error {
	const chunk = 512 << 10
	for offset := 0; offset < len(data); offset += chunk {
		resp, err := conn.DoJSON(ctx, hatch.ServiceDaemon, http.MethodPost, "/fs/write", map[string]any{
			"path": path, "data_base64": data[offset:min(offset+chunk, len(data))],
			"overwrite": offset == 0, "append": offset > 0, "create_parent": offset == 0,
		})
		if err != nil {
			return err
		}
		if err := protocolStatus(resp.Status, "", resp.Body); err != nil {
			recordHatchFailure(ctx, "video_upload", http.MethodPost, "/fs/write", resp.Status, resp.Headers, resp.Body, false)
			return err
		}
	}
	return nil
}
