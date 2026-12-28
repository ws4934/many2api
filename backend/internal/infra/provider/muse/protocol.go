package muse

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/CoolkHz/muse-protocol-go/hatch"
	"github.com/google/uuid"
)

// Use the SDK's Hatch transport directly: the high-level Generate API cannot
// resume a thread or stream into the checked asset store.
type protocolEngine struct {
	siteURL, gatewayURL  string
	subscriptionActionID string
	public               *http.Client
}

func (e protocolEngine) Chat(ctx context.Context, s session, turn chatTurn, onText func(string) error) (string, error) {
	text, _, err := e.run(ctx, s, mediaJob{Prompt: turn.Prompt, Inputs: turn.Inputs, OnSent: turn.OnSent}, onText)
	return text, timedOut(ctx, err)
}

func (e protocolEngine) Generate(ctx context.Context, s session, job mediaJob) (mediaFile, error) {
	parent := ctx
	if job.Kind == mediaVideo {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, protocolVideoTimeout)
		defer cancel()
	}
	thread := job.Thread
	if onThread := job.OnThread; onThread != nil {
		job.OnThread = func(path string) error {
			thread = path
			return onThread(path)
		}
	}
	for reconnects := 0; ; reconnects++ {
		_, file, err := e.run(ctx, s, job, nil)
		var lost *lostConnection
		var wire *transportError
		if !errors.As(err, &lost) && (reconnects == 0 || !errors.As(err, &wire)) || thread == "" || reconnects >= maxVideoReconnects || ctx.Err() != nil {
			return file, timedOut(parent, err)
		}
		// Only read the accepted thread again; never repeat the submission.
		job.Thread, job.OnThread = thread, nil
		if err := sleep(ctx, min(videoReconnectDelay<<reconnects, time.Minute)); err != nil {
			return mediaFile{}, timedOut(parent, err)
		}
	}
}

const maxVideoReconnects = 8

var videoReconnectDelay = 5 * time.Second

type protocolReceipt struct {
	MessageID     string `json:"message_id"`
	gatewayStatus int    // Missing acknowledgement; only history can confirm submission.
}

func transientGateway(err error) bool {
	var upstream *protocolHTTPError
	return errors.As(err, &upstream) && (upstream.status == http.StatusBadGateway ||
		upstream.status == http.StatusServiceUnavailable || upstream.status == http.StatusGatewayTimeout)
}

func (e protocolEngine) run(parent context.Context, s session, job mediaJob, onText func(string) error) (string, mediaFile, error) {
	timeout := chatTimeout
	switch job.Kind {
	case mediaVideo:
		timeout = protocolVideoTimeout
	case mediaImage:
		timeout = imageTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if job.Thread != "" && !threadPath.MatchString(job.Thread) {
		return "", mediaFile{}, badRequest("无效的 Muse 会话路径")
	}
	site, err := e.openSite(ctx, s)
	if err != nil {
		return "", mediaFile{}, err
	}
	proxy, err := s.lease.LoopbackProxy(ctx)
	if err != nil {
		return "", mediaFile{}, err
	}
	defer proxy.Release()
	conn, err := site.connect(ctx, hatch.Options{URL: e.gatewayURL, UserAgent: site.ua, Proxy: cmp.Or(proxy.ProxyServer, "direct")})
	if err != nil {
		return "", mediaFile{}, err
	}
	defer conn.Close()
	var uploads turnUploads
	var receipt protocolReceipt
	defer func() {
		if !uploads.inUse {
			uploads.cleanup(ctx, conn)
		}
	}()
	thread := strings.TrimPrefix(job.Thread, "/thread/")
	if thread == "" {
		thread = uuid.NewString()
		stream, ack, err := uploads.submit(ctx, conn, thread, s.Timezone, job)
		if err != nil {
			return "", mediaFile{}, err
		}
		defer stream.Close()
		if status := stream.Status(); status >= 300 {
			err := protocolStatus(status, job.Kind, ack)
			// A definite rejection of the submission is distinct from an
			// error reading the history of an already accepted turn.
			if status >= 400 && status < 500 {
				uploads.inUse = false
				if rejected, ok := err.(*museError); ok {
					rejected.cause = errPromptRejected
				}
			}
			if job.Kind != mediaVideo || !transientGateway(err) {
				return "", mediaFile{}, err
			}
			// A gateway error can mask an accepted POST. Treat the saved thread
			// like a resume; don't trust an error body's message ID or replay.
			receipt.gatewayStatus = status
			job.Thread = "/thread/" + thread
		} else if json.Unmarshal(ack, &receipt) != nil {
			receipt.MessageID = ""
		}
		go func() {
			for {
				if _, err := stream.NextJSON(ctx); err != nil {
					return
				}
			}
		}()
	}
	job.reportProgress(20)
	text, file, err := e.follow(ctx, conn, thread, receipt, job, onText)
	var denial interface{ SafeToResubmit() bool }
	if err == nil || errors.As(err, &denial) && denial.SafeToResubmit() {
		uploads.inUse = false
	}
	return text, file, err
}

func protocolStatus(status int, kind mediaKind, body []byte) error {
	if status >= 200 && status < 300 {
		return nil
	}
	if err := mediaLimitError(kind, string(body), false); err != nil {
		return err
	}
	switch status {
	case 413:
		return badRequest("Muse 拒绝了过大的请求，请缩小附件或提示词")
	case 400, 422:
		return badRequest("Muse 未接受请求，请检查附件和提示词")
	case 429:
		if protocolQuota.Match(body) {
			return errQuotaExhausted
		}
		return &museError{status: 503, code: "rate_limited", message: "Muse 请求过于频繁，请稍后重试"}
	}
	// A VM or gateway rejection is not a rejection of the login cookie.
	return &protocolHTTPError{status: status}
}

type protocolHTTPError struct{ status int }

func (e *protocolHTTPError) Error() string {
	return fmt.Sprintf("Muse 协议请求失败 (HTTP %d)", e.status)
}

// siteSession is scoped to one HTTPS operation. Only the VM bootstrap
// proceeds to Hatch; quota refreshes never wake a VM or open a websocket.
type siteSession struct {
	session
	base, ua string
	jar      []cookie
}

func (e protocolEngine) openSite(ctx context.Context, s session) (*siteSession, error) {
	if s.Load != nil {
		if err := s.Load(ctx, &s); err != nil {
			return nil, err
		}
	}
	return &siteSession{session: s, base: e.siteURL, ua: cmp.Or(s.lease.UserAgent, s.Identity.userAgent(s.Identity.versionFor(defaultChromeVersion))), jar: s.Cookies}, nil
}

func (s *siteSession) commit(ctx context.Context) error {
	if s.Save == nil {
		return nil
	}
	return s.Save(ctx, s.jar)
}

func (s *siteSession) do(ctx context.Context, method, path string, body io.Reader, headers map[string]string) (*http.Response, error) {
	req, err := siteRequest(ctx, s.Identity, s.ua, method, s.base+path, body, s.jar)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := s.lease.Do(req)
	if err != nil {
		return nil, &transportError{err: err}
	}
	if resp.Request != nil && resp.Request.URL.String() != req.URL.String() {
		resp.Body.Close()
		return nil, errors.New("Muse 会话请求被重定向")
	}
	if resp.StatusCode >= 400 && path != "/api/hatch/noise-notary-token" {
		recordHTTPFailure(ctx, "video_workspace", method, path, resp)
	}
	if resp.StatusCode == http.StatusUnauthorized && path == "/api/session?vm_state=live" {
		resp.Body.Close()
		return nil, errLoggedOut
	}
	s.jar = mergeSetCookies(s.jar, resp.Cookies(), time.Now())
	if err := protocolStatus(resp.StatusCode, "", nil); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

// A sleeping workspace can issue valid tokens but reject the websocket.
// Retry the handshake only, before any uploads or submission. Persist the
// final cookie rotation once, even if the gateway never becomes ready.
func (s *siteSession) connect(parent context.Context, opts hatch.Options) (conn *hatch.Conn, err error) {
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	defer func() {
		if saveErr := s.commit(ctx); saveErr != nil {
			if conn != nil {
				conn.Close()
				conn = nil
			}
			err = errors.Join(err, saveErr)
		}
	}()
	for attempt := 0; ; attempt++ {
		vm, err := s.bootstrap(ctx)
		if err != nil {
			return nil, err
		}
		conn, err := hatch.Connect(ctx, vm, opts)
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var he *hatch.HandshakeError
		if attempt >= 2 || !errors.As(err, &he) || he.Status != 0 && he.Status < 500 {
			return nil, &transportError{err: err}
		}
		if attempt == 0 {
			s.wake(ctx, vm.VMID)
		}
		if err := sleep(ctx, 1500*time.Millisecond); err != nil {
			return nil, err
		}
	}
}

func (s *siteSession) wake(ctx context.Context, id string) {
	_ = s.call(ctx, "/api/hatch/vm/wake", map[string]any{"vm_id": id, "retry_count": 0, "connect_attempt_id": uuid.NewString(), "wake_trigger": "mount", "open_id": uuid.NewString(), "away_ms": 0}, nil)
}

func (s *siteSession) call(ctx context.Context, path string, in, out any) error {
	method := http.MethodGet
	var body io.Reader
	var headers map[string]string
	if in != nil {
		method = http.MethodPost
		headers = map[string]string{"Content-Type": "application/json"}
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	resp, err := s.do(ctx, method, path, body, headers)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func (s *siteSession) bootstrap(ctx context.Context) (vm *hatch.Session, err error) {
	var info sessionInfo
	var token struct{ Token string }
	var rejected *museError
	for attempt := 0; ; attempt++ {
		info = sessionInfo{}
		if err := s.call(ctx, "/api/session?vm_state=live", nil, &info); err != nil {
			return nil, err
		}
		if info.Status != "assigned" || info.VMID == "" {
			return nil, errors.New("Muse 暂未分配工作区")
		}
		token.Token = ""
		err = s.call(ctx, "/api/hatch/token", map[string]any{"vmName": info.VMID, "vmAddress": info.Endpoint, "force_refresh": true}, &token)
		if err == nil && token.Token != "" {
			break
		}
		if info.VMState == "DISABLED" || attempt >= 30 || errors.As(err, &rejected) {
			if err == nil {
				err = errors.New("Muse 未返回工作区令牌")
			}
			return nil, err
		}
		if attempt == 0 {
			s.wake(ctx, info.VMID)
		}
		if err := sleep(ctx, 2*time.Second); err != nil {
			return nil, err
		}
	}
	vm = &hatch.Session{VMID: info.VMID, Endpoint: info.Endpoint, AuthToken: token.Token}
	var notary struct{ NotaryToken string }
	if s.call(ctx, "/api/hatch/noise-notary-token", map[string]string{"vmName": vm.VMID}, &notary) == nil {
		vm.NotaryToken = notary.NotaryToken
	}
	return vm, nil
}
