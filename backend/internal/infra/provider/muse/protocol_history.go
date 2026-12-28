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
	failureEvent            map[string]any
	eventCount              int
	eventNames              map[string]int // names only, for diagnostics
	followUp                string         // later reply about this turn's media
	quotaNotice             bool           // the denial came from the product banner
}

// lostConnection is a broken socket after the turn was accepted: its thread
// can be followed again, its prompt must not be sent again.
type lostConnection struct{ error }

func (e *lostConnection) Unwrap() error { return e.error }

// Time for a file to appear beside a denial before another account is used.
var denialConfirmation = 10 * time.Second

// freshDenial marks a banner denial as safe to resubmit elsewhere: nothing was
// delivered or is running, and this worker submitted the only prompt.
func freshDenial(err error) error {
	var video *videoQuotaError
	var image *imageQuotaError
	switch {
	case errors.As(err, &video):
		return &videoQuotaError{safe: true, weekly: video.weekly}
	case errors.As(err, &image):
		return &imageQuotaError{safe: true}
	}
	return err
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
	reply := protocolReply{eventCount: len(after), eventNames: make(map[string]int)}
	running := make(map[string]bool)
	for _, ev := range after {
		payload, _ := ev["payload"].(map[string]any)
		name := eventName(ev)
		reply.eventNames[name]++
		nested := str(ev, "reply_to_message_id") != "" || str(payload, "reply_to_message_id") != ""
		if name == "delta.presentation" || kind != "" && name == "message.assistant" && nested {
			text := eventText(ev)
			if data, ok := payload["data"].(map[string]any); ok {
				text += " " + asText(data["text"])
			}
			if err := mediaLimitError(kind, text, false); err != nil {
				reply.denial, reply.failureEvent = err, ev
				reply.quotaNotice = reply.quotaNotice || name == "delta.presentation" && strings.HasPrefix(str(payload, "id"), "quota-notice-")
			} else if reply.denial == nil && name == "delta.presentation" && strings.HasPrefix(str(payload, "id"), "quota-notice-") &&
				protocolQuota.MatchString(text) && !quotaRecovered.MatchString(text) &&
				mediaLimitError(mediaVideo, text, false) == nil && mediaLimitError(mediaImage, text, false) == nil {
				reply.denial, reply.failureEvent = errQuotaExhausted, ev
			}
		}
		switch name {
		case "message.assistant":
			if nested {
				if _, finished := mediaLifecycle(payload); kind != "" && finished {
					reply.followUp = eventText(ev)
				}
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
			reply.failureEvent = ev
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

func (e protocolEngine) follow(ctx context.Context, conn *hatch.Conn, thread string, receipt protocolReceipt, job mediaJob, onText func(string) error) (_ string, _ mediaFile, failure error) {
	limit := 60
	path := func() string {
		return fmt.Sprintf("/chat/history?limit=%d&session_id=%s", limit, url.QueryEscape(thread))
	}
	start := time.Now()
	var last []byte
	var reply protocolReply
	var seen, delivered bool
	var lastResp *hatch.Response
	defer func() {
		if failure != nil && lastResp != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reply.recordTimeout(ctx, lastResp)
		}
	}()
	unconfirmed := func(err error) error {
		if delivered && ctx.Err() == nil && job.Kind == mediaVideo {
			return &lostConnection{err}
		}
		if delivered || receipt.gatewayStatus == 0 || ctx.Err() != nil {
			return err
		}
		return &museError{status: receipt.gatewayStatus, code: "submission_uncertain", requestScoped: true,
			message: fmt.Sprintf("Muse 视频提交返回 HTTP %d，未能从原会话确认是否接单，已停止自动重发", receipt.gatewayStatus)}
	}
	var nextApproval, changed, denied time.Time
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
		if err == nil {
			err = protocolStatus(resp.Status, job.Kind, resp.Body)
			if err != nil {
				recordHatchFailure(ctx, "video_history", http.MethodGet, "/chat/history", resp.Status, resp.Headers, resp.Body, false)
			}
			// A new thread may not be visible yet after a lost submission
			// acknowledgement. Only retry reads, never the original POST.
			var upstream *protocolHTTPError
			missing := !delivered && receipt.gatewayStatus != 0 && errors.As(err, &upstream) && upstream.status == http.StatusNotFound
			if err != nil && !missing && !(job.Kind == mediaVideo && transientGateway(err)) {
				return "", mediaFile{}, err
			}
		}
		if err != nil {
			failures++
			if !conn.Alive() || failures >= 4 || ctx.Err() != nil {
				if transientGateway(err) {
					err = fmt.Errorf("查询视频会话失败：%w", err)
				}
				return "", mediaFile{}, unconfirmed(err)
			}
			if err := sleep(ctx, time.Second); err != nil {
				return "", mediaFile{}, err
			}
			continue
		}
		failures = 0
		if last == nil || !bytes.Equal(resp.Body, last) {
			prev := reply
			reply, seen, err = readReply(resp.Body, receipt.MessageID, job.Kind)
			if err != nil && reply.quotaNotice && job.Thread == "" && !job.retrying && !job.echoObserved {
				// Read once more: a file that did arrive wins over the banner.
				if denied.IsZero() {
					denied = time.Now()
				}
				if reply.active || time.Since(denied) < denialConfirmation {
					last = nil
					if err := sleep(ctx, 2*time.Second); err != nil {
						return "", mediaFile{}, err
					}
					if time.Since(denied) < 6*denialConfirmation {
						continue
					}
				} else {
					err = freshDenial(err)
				}
			}
			if err != nil {
				reply.recordFailure(ctx, resp)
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
			last, lastResp = resp.Body, resp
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
				return "", mediaFile{}, unconfirmed(errNotDelivered)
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
					reply.recordFailure(ctx, resp)
					return "", mediaFile{}, reply.denial
				}
			}
		default:
			if err := textWait.protocolFailure(ctx, job, reply, changed, time.Now()); err != nil {
				reply.recordFailure(ctx, resp)
				return "", mediaFile{}, err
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

const neutralVideoGrace = 5 * time.Minute

// The assistant can finish its message (even its turn) before an asynchronous
// render attaches the video. A start notice is not a final delivery report.
func (w *mediaTextWait) protocolFailure(ctx context.Context, job mediaJob, reply protocolReply, changed, now time.Time) error {
	if !reply.done || reply.active {
		return nil
	}
	quiet := now.Sub(changed)
	// Muse reports the outcome in a later reply. A stated failure there ends
	// the wait; any other wording still has to be followed by the file.
	if mediaFailureText.MatchString(reply.followUp) && !mediaInProgress(reply.followUp) {
		reply.text = reply.followUp
	}
	grace := 45 * time.Second
	if job.Kind == mediaVideo {
		grace = 90 * time.Second
		if !mediaFailureText.MatchString(reply.text) && !mediaQuestion.MatchString(reply.text) && !mediaOutage(reply.text) {
			// Unfamiliar wording is neither a refusal nor a promise.
			grace = neutralVideoGrace
		}
	}
	if quiet < grace && (!reply.completed || grace == neutralVideoGrace) && !mediaFailureText.MatchString(reply.text) && mediaLimitError(job.Kind, reply.text, false) == nil {
		return nil
	}
	state := mediaState{chatState: chatState{MD: reply.text}}
	if err := w.failure(ctx, state, now, job, true); err != nil {
		return err
	}
	if job.Kind == mediaVideo && mediaInProgress(reply.text) {
		return nil
	}
	if (reply.text == "" || reply.completed) && quiet >= grace {
		return errors.New("Muse 会话已结束但未返回媒体文件")
	}
	return nil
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
