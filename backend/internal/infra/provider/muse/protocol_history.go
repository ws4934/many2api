package muse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/CoolkHz/muse-protocol-go/hatch"

	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

// Match account notices only on the error channel or an upstream quota
// banner. Ordinary assistant prose may quote any of these phrases.
var protocolQuota = regexp.MustCompile(`(?i)insufficient_quota|out of (?:credits|tokens)|credits exhausted|(?:weekly|usage) limit (?:has been )?reached|(?:reached|hit|exceeded) (?:your |the )?(?:weekly |usage ){1,2}(?:limit|quota)|额度不足|积分不足|用量已达|(?:本周|每周)(?:额度|用量)(?:已)?(?:用完|耗尽|达上限)`)

type protocolReply struct {
	text                    string
	active, done, completed bool
	media                   []mediaRef
	denial                  error
	eventCount              int
}

// Some tool progress updates carry an event-specific id as well as
// a stable call id. Match the latter first, including across event types.
func activityKey(ev, payload map[string]any, name string) string {
	for _, key := range []string{"tool_call_id", "call_id", "message_id", "id"} {
		if id := str(payload, key); id != "" {
			return key + ":" + id
		}
		if id := str(ev, key); id != "" {
			return key + ":" + id
		}
	}
	return "event:" + name
}

// Every submission has its own UUID, also used by video checkpoints. Never
// deliver the user's own attachments, older turns or subagent replies.
// A scoped denial can arrive as a banner or a nested reply while the main
// message still says "generating". Only an actual result takes precedence.
func readReply(data []byte, messageID string, kind mediaKind) (protocolReply, bool, error) {
	var root any
	if err := json.Unmarshal(data, &root); err != nil {
		return protocolReply{}, false, err
	}
	events := historyEvents(root)
	anchor := -1
	for i, ev := range events {
		if eventName(ev) == "message.user" && (messageID == "" || str(ev, "message_id") == messageID) {
			anchor = i
			break
		}
		if eventName(ev) == "message.user" && str(ev, "message_id") == "" && anchor < 0 {
			anchor = i // fallback only if no exact match is available
		}
	}
	if anchor < 0 {
		return protocolReply{eventCount: len(events)}, false, nil
	}
	after := events[anchor+1:]
	for i, ev := range after {
		if eventName(ev) == "message.user" {
			after = after[:i]
			break
		}
	}
	reply := protocolReply{eventCount: len(after)}
	running := make(map[string]bool)
	for _, ev := range after {
		payload, _ := ev["payload"].(map[string]any)
		name := eventName(ev)
		nested := str(ev, "reply_to_message_id") != "" || str(payload, "reply_to_message_id") != ""
		if name == "delta.presentation" || kind != "" && name == "message.assistant" && nested {
			text := eventText(ev)
			if data, ok := payload["data"].(map[string]any); ok {
				text += " " + asText(data["text"])
			}
			if err := mediaLimitError(kind, text, false); err != nil {
				reply.denial = err
			} else if reply.denial == nil && name == "delta.presentation" && strings.HasPrefix(str(payload, "id"), "quota-notice-") &&
				protocolQuota.MatchString(text) && !quotaRecovered.MatchString(text) &&
				mediaLimitError(mediaVideo, text, false) == nil && mediaLimitError(mediaImage, text, false) == nil {
				reply.denial = errQuotaExhausted
			}
		}
		switch name {
		case "message.assistant":
			if nested {
				continue
			}
			reply.text = eventText(ev)
			reply.active, reply.done = mediaLifecycle(payload)
			reply.completed = false
		case "turn.failed", "turn.cancelled", "turn.canceled":
			if nested {
				continue
			}
			if reply.denial != nil {
				return reply, true, reply.denial
			}
			failure := &museError{status: http.StatusBadGateway, code: "turn_failed", message: "Muse 生成失败，回复不完整", requestScoped: true}
			if name != "turn.failed" {
				failure.code = "turn_cancelled"
				failure.message = "Muse 已取消本次生成"
			}
			return reply, true, failure
		case "turn.completed":
			if nested {
				continue
			}
			clear(running)
			reply.active, reply.done, reply.completed = false, true, true
		case "message.done", "delta.message_done":
			if kind == "" {
				reply.active, reply.done = false, true
			}
		default:
			if kind == "" {
				continue
			}
			if active, terminal := mediaLifecycle(payload); active {
				running[activityKey(ev, payload, name)] = true
				reply.completed = false
			} else if terminal {
				delete(running, activityKey(ev, payload, name))
			}
		}
	}
	if kind != "" {
		reply.active = reply.active || len(running) != 0
		for _, m := range extractMedia(after) {
			if m.Kind == string(kind) {
				reply.media = append(reply.media, m)
			}
		}
	}
	if len(reply.media) == 0 {
		return reply, true, reply.denial
	}
	return reply, true, nil
}

func (e protocolEngine) follow(ctx context.Context, conn *hatch.Conn, thread, messageID string, job mediaJob, onText func(string) error) (string, mediaFile, error) {
	limit := 60
	path := func() string {
		return fmt.Sprintf("/chat/history?limit=%d&session_id=%s", limit, url.QueryEscape(thread))
	}
	start := time.Now()
	var last []byte
	var reply protocolReply
	var seen, delivered bool
	var nextApproval, changed time.Time
	var textWait mediaTextWait
	if job.Kind != "" && len(job.InputDigests) == 0 {
		job.InputDigests = inputDigests(job.Inputs)
	}
	echoed := map[string]bool{}
	failures, pendingRetries := 0, 0
	for {
		if time.Now().After(nextApproval) {
			denyPending(ctx, conn, thread)
			nextApproval = time.Now().Add(4 * time.Second)
		}
		poll, cancel := context.WithTimeout(ctx, 20*time.Second)
		resp, err := conn.Do(poll, hatch.Request{Method: http.MethodGet, Path: path()})
		cancel()
		if err != nil {
			failures++
			if !conn.Alive() || failures >= 4 || ctx.Err() != nil {
				return "", mediaFile{}, err
			}
			if err := sleep(ctx, time.Second); err != nil {
				return "", mediaFile{}, err
			}
			continue
		}
		failures = 0
		if err := protocolStatus(resp.Status, job.Kind, resp.Body); err != nil {
			return "", mediaFile{}, err
		}
		if last == nil || !bytes.Equal(resp.Body, last) {
			prev := reply
			reply, seen, err = readReply(resp.Body, messageID, job.Kind)
			if err != nil {
				return "", mediaFile{}, err
			}
			// Long-running tools can push the user event out of the window.
			// Never pair a truncated response with the previous turn's data.
			if !seen && reply.eventCount >= limit && limit < 480 {
				limit *= 2
				last = nil
				continue
			}
			delivered = delivered || seen
			last = resp.Body
			// Request ids, timestamps and envelope metadata are not activity.
			if changed.IsZero() || prev.text != reply.text || prev.active != reply.active ||
				prev.done != reply.done || prev.completed != reply.completed || prev.eventCount != reply.eventCount ||
				!slices.Equal(prev.media, reply.media) {
				changed = time.Now()
				textWait = mediaTextWait{}
			}
			if reply.text != "" && prev.text != reply.text {
				job.reportProgress(40)
				if onText != nil {
					if err := onText(reply.text); err != nil {
						return "", mediaFile{}, err
					}
				}
			}
		}
		quiet := time.Since(changed)
		switch {
		case !seen:
			if !delivered && time.Since(start) > time.Minute {
				return "", mediaFile{}, errNotDelivered
			}
		case job.Kind == "":
			if reply.text != "" && !reply.active && (reply.done || quiet >= 2*time.Second) {
				return reply.text, mediaFile{}, nil
			}
		case len(reply.media) > 0:
			job.reportProgress(60)
			if reply.done && !reply.active || quiet >= 25*time.Second || reply.denial != nil {
				file, downloadErr := e.downloadReply(ctx, conn, &job, reply.media, echoed)
				if downloadErr == nil && !file.echo {
					return "", file, nil
				}
				if downloadErr != nil {
					// Presentation events can precede files becoming visible.
					// Refresh history and retry the download, never the prompt.
					if pendingRetries >= 3 || !errors.Is(downloadErr, errResultPending) && !errors.Is(downloadErr, errVideoPlaceholder) {
						return "", mediaFile{}, downloadErr
					}
					pendingRetries++
					if err := sleep(ctx, time.Second<<(pendingRetries-1)); err != nil {
						return "", mediaFile{}, err
					}
					continue
				}
				// An uploaded original is not a delivered result.
				if reply.denial != nil {
					return "", mediaFile{}, reply.denial
				}
			}
		default:
			grace := 45 * time.Second
			if job.Kind == mediaVideo {
				grace = 90 * time.Second
			}
			// A completed assistant message can precede the actual artifact by a minute.
			if reply.done && !reply.active && (reply.completed || quiet >= grace || mediaFailureText.MatchString(reply.text) || mediaLimitError(job.Kind, reply.text, false) != nil) {
				state := mediaState{chatState: chatState{MD: reply.text}}
				if err := textWait.failure(ctx, state, time.Now(), job, true); err != nil {
					return "", mediaFile{}, err
				}
				if (reply.text == "" || reply.completed) && quiet >= grace {
					return "", mediaFile{}, errors.New("Muse 会话已结束但未返回媒体文件")
				}
			}
		}
		delay := 350 * time.Millisecond
		if quiet > 3*time.Second {
			delay = 1500 * time.Millisecond
		}
		if err := sleep(ctx, delay); err != nil {
			return "", mediaFile{}, err
		}
	}
}

// Download the first non-input artifact. An all-echo response is provisional:
// history may still gain a generated file or a product-specific refusal.
func (e protocolEngine) downloadReply(ctx context.Context, conn *hatch.Conn, job *mediaJob, refs []mediaRef, echoed map[string]bool) (mediaFile, error) {
	var downloadErr error
	for _, ref := range refs {
		if echoed[ref.id()] {
			continue
		}
		file, err := e.download(ctx, conn, *job, ref)
		if err != nil {
			var post *provider.MediaPostProcessingError
			if errors.As(err, &post) && post.Stage == provider.MediaPostProcessingStorage {
				return mediaFile{}, err
			}
			downloadErr = err
			continue
		}
		if file.echo || (file.assetID == "" && len(job.InputDigests) > 0 && slices.Contains(job.InputDigests, mediaDigest(file.Data))) {
			echoed[ref.id()] = true
			job.echoObserved = true
			continue
		}
		return file, nil
	}

	return mediaFile{echo: true}, downloadErr
}

// Deny only this thread's pending tool requests. Never grant permissions.
func denyPending(parent context.Context, conn *hatch.Conn, thread string) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	resp, err := conn.DoJSON(ctx, hatch.ServiceSentinel, http.MethodGet, "/approvals", nil)
	if err != nil || resp.Status != 200 {
		return
	}
	var root any
	if resp.JSON(&root) != nil {
		return
	}
	list, _ := root.([]any)
	if m, ok := root.(map[string]any); ok {
		for _, key := range []string{"approvals", "items", "pending", "result"} {
			if list, _ = m[key].([]any); list != nil {
				break
			}
		}
	}
	for _, item := range list {
		m, _ := item.(map[string]any)
		if status := str(m, "status"); status != "" && status != "pending" {
			continue
		}
		scope, _ := m["scope"].(map[string]any)
		if scope == nil {
			scope = m
		}
		if str(scope, "thread_id") != thread && str(scope, "session_scope_id") != thread {
			continue
		}
		id := str(m, "approval_id")
		if id == "" {
			id = str(m, "id")
		}
		if id == "" || strings.ContainsAny(id, "/\\") || id == "." || id == ".." {
			continue
		}
		_, _ = conn.DoJSON(ctx, hatch.ServiceSentinel, http.MethodPost, "/approvals/"+url.PathEscape(id)+"/decide", map[string]string{"approval_id": id, "decision": "deny"})
	}
}
