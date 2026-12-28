package muse

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/CoolkHz/muse-protocol-go/hatch"

	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

// NextJSON discards non-JSON lines (including plain text/HTML gateway
// failures). Read the original video response before decoding a success.
func videoAck(ctx context.Context, stream *hatch.Stream) ([]byte, bool) {
	first, err := stream.NextChunk(ctx)
	if stream.Status() >= 300 {
		return recordStreamFailure(ctx, stream, first, err, "video_submit", http.MethodPost, "/chat/stream")
	}
	var ack json.RawMessage
	reader := &hatchReader{ctx: ctx, stream: stream, pending: first}
	_ = json.NewDecoder(io.LimitReader(reader, provider.MaxDiagnosticBodyBytes)).Decode(&ack)
	return ack, false
}

func recordStreamFailure(ctx context.Context, stream *hatch.Stream, first []byte, err error, stage, method, path string) ([]byte, bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	const limit = provider.MaxVideoDiagnosticBytes
	data := first[:min(len(first), limit+1)]
	for err == nil && len(data) <= limit {
		var chunk []byte
		chunk, err = stream.NextChunk(ctx)
		data = append(data, chunk[:min(len(chunk), limit+1-len(data))]...)
	}
	truncated := len(data) > limit || !errors.Is(err, io.EOF)
	data = data[:min(len(data), limit)]
	recordHatchFailure(ctx, stage, method, path, stream.Status(), stream.Headers(), data, truncated)
	return data, truncated
}

func recordHatchFailure(ctx context.Context, stage, method, path string, status int, headers []hatch.Header, body []byte, truncated bool) {
	if record := provider.VideoDiagnosticsFrom(ctx); record != nil {
		h := make(http.Header)
		for _, header := range headers {
			h.Add(header.Key, header.Value)
		}
		record(stage, method, path, provider.DiagnosticResponse{StatusCode: status, Header: h, Body: body, BodyTruncated: truncated})
	}
}

func recordHTTPFailure(ctx context.Context, stage, method, path string, resp *http.Response) {
	if record := provider.VideoDiagnosticsFrom(ctx); record != nil {
		const limit = provider.MaxVideoDiagnosticBytes
		data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		body, truncated := data[:min(len(data), limit)], len(data) > limit
		path, _, _ = strings.Cut(path, "?")
		record(stage, method, path, provider.DiagnosticResponse{StatusCode: resp.StatusCode, Header: resp.Header, Body: body, BodyTruncated: truncated || err != nil})
	}
}

// History contains the user's full prompt and inputs. Only retain the
// failing event or the assistant's final reply, never the whole thread.
func (r protocolReply) recordFailure(ctx context.Context, resp *hatch.Response) {
	body := []byte(r.text)
	if r.failureEvent != nil {
		body, _ = json.Marshal(r.failureEvent)
	}
	recordHatchFailure(ctx, "video_reply", http.MethodGet, "/chat/history", resp.Status, resp.Headers, body, false)
}

// A turn can end without a file or an error. Record what kinds of events it
// did produce, so an unrecognized delivery is distinguishable from none.
func (r protocolReply) recordTimeout(ctx context.Context, resp *hatch.Response) {
	body, _ := json.Marshal(map[string]any{"text": r.text, "events": r.eventNames, "media": len(r.media), "active": r.active, "done": r.done, "turn_completed": r.completed})
	recordHatchFailure(ctx, "video_timeout", http.MethodGet, "/chat/history", resp.Status, resp.Headers, body, false)
}
