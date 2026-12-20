package muse

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/hatch"
	"github.com/gorilla/websocket"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/provider/conversation"
)

// Exercise the actual SDK, including encrypted multiplexing and chunking, on
// loopback. The application handler only sees ordinary decoded RPC requests.
func fakeHatch(t *testing.T, route func(*hatch.AppRequest) (int, []byte)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("auth_token") != "test-token" || r.URL.Query().Get("vm_id") != "test-vm" {
			t.Error("missing VM credentials")
			w.WriteHeader(401)
			return
		}
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		hs := hatch.NewHandshake(false, nil, nil, nil)
		for step := 0; step < 2; step++ {
			_, raw, err := ws.ReadMessage()
			if err != nil {
				t.Error(err)
				return
			}
			if _, err = hs.ReadMessage(raw); err != nil {
				t.Error(err)
				return
			}
			if step == 0 {
				reply, err := hs.WriteMessage(nil)
				if err != nil {
					t.Error(err)
					return
				}
				if err = ws.WriteMessage(websocket.BinaryMessage, reply); err != nil {
					t.Error(err)
					return
				}
			}
		}
		rx, tx := hs.Split()
		var assembler hatch.Reassembler
		for {
			_, packet, err := ws.ReadMessage()
			if err != nil {
				return
			}
			part, err := rx.Decrypt(nil, packet)
			if err != nil {
				t.Error(err)
				return
			}
			msg, err := assembler.Feed(part)
			if err != nil {
				t.Error(err)
				return
			}
			if msg == nil {
				continue
			}
			_, frame, err := hatch.DecodeRequest(msg)
			if err != nil {
				t.Error(err)
				return
			}
			if frame.Request == nil {
				continue
			}
			status, body := route(frame.Request)
			reply := &hatch.Frame{StreamID: frame.StreamID, Response: &hatch.AppResponse{Status: status, Body: body, EndBody: true}}
			for _, piece := range hatch.SplitChunks(hatch.EncodeResponse(reply), 16<<10) {
				if ws.WriteMessage(websocket.BinaryMessage, tx.Encrypt(nil, piece)) != nil {
					return
				}
			}
		}
	}
}

func protocolFixture(t *testing.T, route func(*hatch.AppRequest) (int, []byte), intercept ...func(http.ResponseWriter, *http.Request) bool) (*Adapter, account.Credential, *browserCookieStore) {
	t.Helper()
	adapter, c, _ := newTestAdapter(t, &fakeEngine{})
	adapter.UpdateConfig(Config{})
	store := &browserCookieStore{material: account.CredentialMaterial{Provider: c.Provider, AccountID: c.ID, EncryptedAccessToken: c.EncryptedAccessToken, EncryptedRefreshToken: c.EncryptedRefreshToken}}
	adapter.SetCookieStore(store)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("vm_state") != "live" || !strings.Contains(r.Header.Get("Cookie"), "hatch_sess=sess-1") {
			t.Error("missing session")
			w.WriteHeader(401)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "hatch_vml", Value: "rotated", Path: "/", Secure: true})
		fmt.Fprint(w, `{"status":"assigned","vm_id":"test-vm","vm_state":"UNKNOWN","endpoint_url":"endpoint"}`)
	})
	mux.HandleFunc("/api/hatch/token", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "hatch_vml=rotated") {
			t.Error("rotation not used")
		}
		fmt.Fprint(w, `{"token":"test-token"}`)
	})
	mux.HandleFunc("/v1/noise", fakeHatch(t, func(req *hatch.AppRequest) (int, []byte) {
		switch req.Path {
		case "/api/nodes/register", "/approvals":
			return 200, []byte("{}")
		}
		return route(req)
	}))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, hook := range intercept {
			if hook(w, r) {
				return
			}
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	adapter.sessionURL = server.URL + "/api/session"
	adapter.gatewayURL = "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/noise"
	return adapter, c, store
}

func TestProtocolChatAndFiles(t *testing.T) {
	data := bytes.Repeat([]byte{0, 1, 2, 3, 4}, 120000)
	var uploaded bytes.Buffer
	var remote string
	var sends, polls atomic.Int32
	a, c, store := protocolFixture(t, func(req *hatch.AppRequest) (int, []byte) {
		switch {
		case req.Path == "/fs/delete":
			return 200, nil
		case req.Path == "/fs/write":
			var part struct {
				Path         string
				Chunk        []byte `json:"data_base64"`
				Append       bool
				Overwrite    bool
				CreateParent bool `json:"create_parent"`
			}
			first := uploaded.Len() == 0
			if json.Unmarshal(req.Body, &part) != nil || !strings.HasPrefix(part.Path, "workspace/user/files/report_2_") || !strings.HasSuffix(part.Path, ".xyz") || part.Append == first || part.Overwrite != first || part.CreateParent != first || len(part.Chunk) != min(512<<10, len(data)-uploaded.Len()) {
				t.Error("bad upload")
			}
			if !first && part.Path != remote {
				t.Error("path changed between chunks")
			}
			remote = part.Path
			uploaded.Write(part.Chunk)
			return 200, []byte("{}")
		case req.Path == "/chat/stream":
			sends.Add(1)
			var msg struct {
				Message string
				Items   []map[string]string
			}
			if json.Unmarshal(req.Body, &msg) != nil || msg.Message != "inspect" || len(msg.Items) != 4 || !bytes.Equal(uploaded.Bytes(), data) {
				t.Error("altered prompt, incomplete upload or missing items")
				return 400, nil
			}
			note, ref, img, prompt := msg.Items[0], msg.Items[1], msg.Items[2], msg.Items[3]
			if note["type"] != "file" || note["filename"] != "note.txt" || note["mime_type"] != "text/plain" || note["data_base64"] != "aGVsbG8=" || note["path"] != "" ||
				ref["type"] != "file_ref" || ref["filename"] != "report.xyz" || ref["path"] != remote || ref["data_base64"] != "" ||
				img["type"] != "image" || img["data_base64"] != "iVBORw0KGgo=" || prompt["type"] != "text" || prompt["text"] != "inspect" {
				t.Error("incorrect native attachment items")
			}
			return 200, []byte(`{"message_id":"m"}`)
		case strings.HasPrefix(req.Path, "/chat/history?"):
			text, status := "Hello", "streaming"
			if polls.Add(1) > 1 {
				text, status = "Hello there", "completed"
			}
			return 200, fmt.Appendf(nil, `{"chat_events":[{"event_name":"message.user","message_id":"m"},{"event_name":"message.assistant","payload":{"text":%q,"status":%q}}]}`, text, status)
		}
		t.Errorf("unexpected route: %s", req.Path)
		return 404, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	body := fmt.Sprintf(`{"input":[{"role":"user","content":[{"type":"input_text","text":"inspect"},{"type":"input_file","filename":"note.txt","file_data":"aGVsbG8="},{"type":"input_file","filename":"../report.xyz","file_data":%q,"requires_file_ref":true},{"type":"input_image","image_url":%q}]}]}`, referenceURI("application/octet-stream", data), referenceURI("image/png", []byte("\x89PNG\r\n\x1a\n")))
	resp, err := a.ForwardResponse(ctx, provider.ResponseResourceRequest{Credential: c, Model: modelChat, Operation: conversation.OperationResponses, Method: "POST", Path: "/responses", Body: []byte(body), Streaming: true})
	if err != nil {
		t.Fatal(err)
	}
	result, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || !bytes.Contains(result, []byte("Hello there")) || sends.Load() != 1 || polls.Load() != 2 {
		t.Fatalf("chat: %d %s %v", resp.StatusCode, result, err)
	}
	jar, err := a.jar(store.material.EncryptedRefreshToken)
	if err != nil || store.writes != 1 || cookieValue(jar, cookieVML) != "rotated" {
		t.Fatal("rotation not persisted")
	}
	a.UpdateConfig(Config{UseBrowser: true})
	if a.client().engine != a.browser {
		t.Fatal("browser not selected")
	}
	if _, err := a.SyncQuota(ctx, c); err != nil {
		t.Fatal(err)
	}
}

func TestProtocolMediaAndRecovery(t *testing.T) {
	var sends, writes atomic.Int32
	source := referenceMP4(3000, "isom")
	var imageBytes bytes.Buffer
	if err := png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	video := append(referenceMP4(6000, "isom"), []byte("\x00\x00\x00\x0cmdat1234")...)
	a, c, _ := protocolFixture(t, func(req *hatch.AppRequest) (int, []byte) {
		u, _ := url.Parse(req.Path)
		switch u.Path {
		case "/fs/write":
			writes.Add(1)
			var part struct {
				Data []byte `json:"data_base64"`
			}
			if json.Unmarshal(req.Body, &part) != nil || !bytes.Equal(part.Data, source) {
				t.Error("wrong source video")
			}
			return 200, nil
		case "/fs/delete":
			return 200, nil
		case "/chat/stream":
			n := sends.Add(1)
			var msg struct{ Items []protocolItem }
			if json.Unmarshal(req.Body, &msg) != nil || len(msg.Items) != int(n)+1 || msg.Items[n-1].Type != "file" || string(msg.Items[n-1].Data) != "brief" {
				t.Error("missing file in generation")
			} else if n == 2 && (msg.Items[0].Type != "file_ref" || msg.Items[0].MIME != "video/mp4" || msg.Items[0].Path == "") {
				t.Error("video not referenced")
			}
			return 200, []byte(`{"message_id":"m"}`)
		case "/chat/history":
			if !threadPath.MatchString("/thread/" + u.Query().Get("session_id")) {
				t.Error("invalid thread")
			}
			return 200, []byte(`{"result":{"events":[{"event":"message.user","message_id":"m"},{"event":"delta.presentation","payload":{"images":[{"path":"sandbox://workspace/out/art.png"}],"videos":[{"variants":{"original":"sandbox://workspace/out/movie.mp4"}}]}},{"event":"turn.completed"}]}}`)
		case "/media/raw/workspace/out/art.png":
			return 200, imageBytes.Bytes()
		case "/media/raw/workspace/out/movie.mp4":
			return 404, nil
		case "/fs/raw/workspace/out/movie.mp4":
			return 200, video
		}
		t.Errorf("unexpected route %s", req.Path)
		return 404, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	files := []provider.ReferenceFile{{Filename: "brief.txt", Data: "YnJpZWY="}}
	resp, err := a.GenerateImage(ctx, provider.ImageGenerationRequest{Credential: c, Prompt: "a hill", ResponseFormat: "url", Files: files})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.QuotaUnits != 1 {
		t.Fatalf("image status=%d", resp.StatusCode)
	}
	var cp string
	store, _ := videoArchive(t)
	a.assets = store
	a.fetchRemote = func(_ context.Context, rawURL string, limit int64) ([]byte, error) {
		if rawURL != "https://example.test/brief.txt" || limit != maxInputTotalBytes-int64(len(source)) {
			t.Fatalf("unexpected fetch %s limit=%d", rawURL, limit)
		}
		return []byte("brief"), nil
	}
	result, err := a.GenerateVideo(ctx, provider.VideoRequest{Credential: c, JobID: "first", Prompt: "clouds", ReferenceVideoURLs: []string{referenceURI("video/mp4", source)}, Files: []provider.ReferenceFile{{URL: "https://example.test/brief.txt", Filename: "brief.txt"}}, SaveCheckpoint: func(s string) error { cp = s; return nil }})
	if err != nil || result.Seconds != 6 || result.AssetID == "" || !strings.Contains(cp, "/thread/") {
		t.Fatalf("video=%+v %v, checkpoint=%s", result, err, cp)
	}
	result, err = a.FetchVideoResult(ctx, c, "second", cp, nil)
	if err != nil || result.Seconds != 6 || sends.Load() != 2 || writes.Load() != 1 {
		t.Fatalf("resume=%+v %v sends=%d", result, err, sends.Load())
	}
}

func TestProtocolIncompleteUploadNeverSends(t *testing.T) {
	var cleaned atomic.Bool
	var writes atomic.Int32
	a, c, _ := protocolFixture(t, func(r *hatch.AppRequest) (int, []byte) {
		switch r.Path {
		case "/fs/delete":
			if bytes.Contains(r.Body, []byte("workspace/user/files/doc_1_")) {
				cleaned.Store(true)
			}
			return 200, nil
		case "/fs/write":
			if writes.Add(1) == 1 {
				return 200, nil
			}
			return 500, nil
		}
		t.Errorf("unexpected: %s", r.Path)
		return 400, nil
	})
	err := a.withSession(t.Context(), c, func(ctx context.Context, s session) error {
		_, err := a.client().Chat(ctx, s, chatTurn{Prompt: "read", Inputs: []attachment{{Name: "doc.txt", MIME: "text/plain", Data: make([]byte, (512<<10)+1), RequiresFileRef: true}}, OnSent: func() { t.Error("sent") }}, nil)
		return err
	})
	if !cleaned.Load() || err == nil || writes.Load() != 2 || !strings.Contains(err.Error(), "500") {
		t.Fatalf("got %v", err)
	}
}

func TestProtocolFileBudgets(t *testing.T) {
	for _, tc := range []struct {
		mime  string
		size  int
		valid bool
	}{
		{" ", 1, false}, {"text/plain", 0, false}, {"application/zip", 25 << 20, true}, {"text/plain", (25 << 20) + 1, false},
		{"video/mp4", 100 << 20, true}, {"video/webm", (100 << 20) + 1, false},
	} {
		if (validateFile(tc.mime, tc.size) == nil) != tc.valid {
			t.Errorf("mime=%q size=%d", tc.mime, tc.size)
		}
	}
	buf := make([]byte, 8<<20)
	items, err := attachmentItems([]attachment{
		{Name: "large.zip", MIME: "application/zip", Data: buf[:len(buf)-1]},
		{Name: "small.txt", MIME: "text/plain", Data: buf[:1]},
		{Name: "ref.png", MIME: "image/png", Data: buf[1:]},
		{Name: "motion.webm", MIME: "VIDEO/WEBM", Data: buf[:1]},
	})
	if err != nil || items[0].Type != "file_ref" || items[1].Type != "file" || items[2].Type != "image" || items[3].Type != "file_ref" {
		t.Fatalf("shared budget: %v", err)
	}
	items, err = attachmentItems([]attachment{{Name: "large.zip", MIME: "application/zip", Data: buf}})
	if err != nil || items[0].Type != "file_ref" || items[0].Data != nil {
		t.Fatalf("8 MiB file was inlined: %v", err)
	}
}

func TestProtocolRemoteFileLimitsAndModeSnapshot(t *testing.T) {
	a := &Adapter{}
	data := make([]byte, maxDocumentBytes+1)
	var limit int64
	a.fetchRemote = func(_ context.Context, _ string, maxBytes int64) ([]byte, error) { limit = maxBytes; return data, nil }
	client := a.client()
	a.UpdateConfig(Config{UseBrowser: true})
	files := []attachmentReference{{Kind: mediaAny, URL: "https://example.test/clip.mp4"}}
	if _, err := client.readReferences(t.Context(), files); err == nil || !strings.Contains(err.Error(), "25 MiB") {
		t.Fatalf("oversize document: %v", err)
	}
	copy(data, referenceMP4(3000, "isom"))
	if got, err := client.readReferences(t.Context(), files); err != nil || got[0].MIME != "video/mp4" || limit != 100<<20 {
		t.Fatalf("protocol video: limit=%d err=%v", limit, err)
	}
	if _, err := a.client().readReferences(t.Context(), files); err == nil || limit != 20<<20 {
		t.Fatalf("browser limit=%d err=%v", limit, err)
	}
	if _, err := client.readReferences(t.Context(), []attachmentReference{{Kind: mediaAny, URL: "data:;base64,YQ=="}}); err == nil {
		t.Fatal("accepted empty MIME")
	}
}
