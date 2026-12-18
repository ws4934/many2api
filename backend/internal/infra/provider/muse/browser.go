package muse

import (
	"cmp"
	"container/list"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

const (
	chatTimeout  = 5 * time.Minute
	imageTimeout = 4 * time.Minute
	videoTimeout = 10 * time.Minute
	usageTimeout = time.Minute
	readyTimeout = time.Minute
	// pageWait bounds the wait for a free page; the request's own timeout
	// starts after it.
	pageWait = 2 * time.Minute
)

// browserEngine drives muse.ai in the shared headless Chrome. Every call gets
// its own browser context (cookies, proxy), disposed when the call ends.
type browserEngine struct {
	cfg    func() Config
	logger func() *slog.Logger

	connMu sync.Mutex
	conn   *cdpConn

	slotMu            sync.Mutex
	active            int
	foreground, quota list.List
}

func newBrowserEngine(cfg func() Config, logger func() *slog.Logger) *browserEngine {
	return &browserEngine{cfg: cfg, logger: logger}
}

func (e *browserEngine) Chat(ctx context.Context, s session, turn chatTurn, onText func(string) error) (string, error) {
	var reply string
	err := e.withPage(ctx, chatTimeout, s, "/thread/new", func(ctx context.Context, p *page) error {
		if err := p.attach(ctx, turn.Inputs); err != nil {
			return err
		}
		sentAt, err := p.send(ctx, turn.Prompt, len(turn.Inputs), turn.OnSent)
		if err != nil {
			return err
		}
		reply, err = p.waitReply(ctx, sentAt, onText)
		return err
	})
	return reply, err
}

func (e *browserEngine) Generate(ctx context.Context, s session, job mediaJob) (mediaFile, error) {
	timeout := imageTimeout
	if job.Kind == mediaVideo {
		timeout = videoTimeout
	}
	path := job.Thread
	switch {
	case path == "":
		path = "/thread/new"
	case !threadPath.MatchString(path):
		return mediaFile{}, fmt.Errorf("invalid muse thread path %q", path)
	}
	var file mediaFile
	err := e.withSlot(ctx, timeout, s, false, func(ctx context.Context, proxy string) error {
		return runMediaTurns(ctx, job, func(turn mediaJob) error {
			return e.openAndRun(ctx, s, path, proxy, func(ctx context.Context, p *page) error {
				var err error
				file, err = p.generateTurn(ctx, turn)
				return err
			})
		})
	})
	return file, err
}

// An outage retry gets a clean page, not another lease, deadline or account.
func runMediaTurns(ctx context.Context, job mediaJob, run func(mediaJob) error) error {
	err := run(job)
	var busy *mediaBusyError
	if !errors.As(err, &busy) || !busy.retry || job.Thread != "" || !hasRetryBudget(ctx) {
		return err
	}
	job.retrying = true
	retryErr := run(job)
	// Preserve the confirmed outage when the additional turn just runs out
	// of time. A caller cancellation or a more specific second failure wins.
	if errors.Is(retryErr, context.DeadlineExceeded) || errors.Is(retryErr, errTimeout) {
		return err
	}
	return retryErr
}

func (p *page) generateTurn(ctx context.Context, job mediaJob) (mediaFile, error) {
	var baseline []string
	var sentAt time.Time
	if job.Thread == "" {
		if err := p.attach(ctx, job.Inputs); err != nil {
			return mediaFile{}, err
		}
		if err := p.js(ctx, "sources", &baseline); err != nil {
			return mediaFile{}, err
		}
		if job.retrying {
			if !hasRetryBudget(ctx) {
				return mediaFile{}, &mediaBusyError{}
			}
			if job.BeforeRetry != nil {
				if err := job.BeforeRetry(); err != nil {
					return mediaFile{}, err
				}
			}
			p.log.Warn("muse_media_busy_retry", "kind", job.Kind)
		}
		var err error
		if sentAt, err = p.send(ctx, job.Prompt, len(job.Inputs), job.OnSent); err != nil {
			return mediaFile{}, err
		}
	}
	job.reportProgress(20)
	return p.waitGeneratedMedia(ctx, job, baseline, sentAt)
}

func (e *browserEngine) Usage(ctx context.Context, s session) (usage, error) {
	// The panel shows the reset date in the page's timezone.
	location := time.UTC
	if loaded, err := time.LoadLocation(s.Timezone); s.Timezone != "" && err == nil {
		location = loaded
	}
	var u usage
	err := e.withSlot(ctx, usageTimeout, s, true, func(ctx context.Context, proxy string) error {
		return e.openAndRun(ctx, s, "/thread/new", proxy, func(ctx context.Context, p *page) error {
			var err error
			u, err = p.readUsage(ctx, location)
			return err
		})
	})
	return u, err
}

// timedOut reports the engine's own deadline as errTimeout; the caller's
// cancellation or deadline stays a context error.
func timedOut(parent context.Context, err error) error {
	if err != nil && errors.Is(err, context.DeadlineExceeded) && parent.Err() == nil {
		return fmt.Errorf("%w: %v", errTimeout, err)
	}
	return err
}

// withPage waits for a free page slot, opens a logged-in muse.ai page at path
// and runs work within timeout, which starts once the slot is taken; the page's
// browser context is always disposed.
func (e *browserEngine) withPage(parent context.Context, timeout time.Duration, s session, path string, work func(context.Context, *page) error) error {
	return e.withSlot(parent, timeout, s, false, func(ctx context.Context, proxy string) error {
		return e.openAndRun(ctx, s, path, proxy, work)
	})
}

func (e *browserEngine) withSlot(parent context.Context, timeout time.Duration, s session, quota bool, work func(context.Context, string) error) error {
	if err := e.acquire(parent, quota); err != nil {
		return err
	}
	defer e.release()
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	proxyServer := ""
	if s.OpenProxy != nil {
		server, release, err := s.OpenProxy(ctx)
		if err != nil {
			return timedOut(parent, err)
		}
		defer release()
		proxyServer = server
	}
	return timedOut(parent, work(ctx, proxyServer))
}

func (e *browserEngine) openAndRun(ctx context.Context, s session, path, proxyServer string, work func(context.Context, *page) error) error {
	if s.Load != nil {
		if err := s.Load(ctx, &s); err != nil {
			return err
		}
	}
	conn, err := e.connect(ctx)
	if err != nil {
		return err
	}
	// Created under a detached context so a cancellation racing the reply
	// cannot leave a context behind that nobody disposes.
	setup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	var bc struct {
		BrowserContextID string `json:"browserContextId"`
	}
	params := map[string]any{"disposeOnDetach": true}
	if proxyServer != "" {
		params["proxyServer"] = proxyServer
		params["proxyBypassList"] = "<-loopback>"
	}
	err = conn.call(setup, "", "Target.createBrowserContext", params, &bc)
	cancel()
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := conn.call(cleanup, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": bc.BrowserContextID}, nil); err != nil {
			e.logger().Warn("muse browser context dispose failed", "error", err)
		}
	}()

	var target struct {
		TargetID string `json:"targetId"`
	}
	if err := conn.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": bc.BrowserContextID}, &target); err != nil {
		return err
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := conn.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &attached); err != nil {
		return err
	}
	p := &page{conn: conn, session: attached.SessionID, log: e.logger().With("account_id", s.AccountID, "provider", "muse")}
	if s.Identity.Key != "" {
		var version struct {
			Product string `json:"product"`
		}
		if err := conn.call(ctx, "", "Browser.getVersion", nil, &version); err != nil {
			return err
		}
		_, full, _ := strings.Cut(version.Product, "/")
		if err := p.cmd(ctx, "Emulation.setUserAgentOverride", s.Identity.override(cmp.Or(full, defaultChromeVersion)), nil); err != nil {
			return err
		}
	}
	if s.Timezone != "" {
		if err := p.cmd(ctx, "Emulation.setTimezoneOverride", map[string]any{"timezoneId": s.Timezone}, nil); err != nil {
			return err
		}
	}
	if err := p.cmd(ctx, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 1440, "height": 1000, "deviceScaleFactor": 1, "mobile": false}, nil); err != nil {
		return err
	}
	if err := p.cmd(ctx, "Network.setCookies", map[string]any{"cookies": cdpCookies(s.Cookies)}, nil); err != nil {
		return err
	}
	var nav struct {
		ErrorText string `json:"errorText"`
	}
	if err := p.cmd(ctx, "Page.navigate", map[string]any{"url": "https://muse.ai" + path}, &nav); err != nil {
		return err
	}
	if nav.ErrorText != "" {
		return fmt.Errorf("muse page load failed: %s", nav.ErrorText)
	}
	started := time.Now()
	if err := p.waitReady(ctx); err != nil {
		return err
	}
	// Save login rotation before a potentially long generation and again
	// before disposal, even if the caller disconnected during work.
	if s.Save != nil {
		p.captureCookies(ctx, &s)
		defer p.captureCookies(ctx, &s)
	}
	e.logger().Debug("muse page ready", "path", path, "elapsed", time.Since(started))
	return work(ctx, p)
}

// Only the granted waiter wakes. Manual quota reads queue behind generation;
// scheduled reads yield immediately instead of tying up shared workers.
func (e *browserEngine) acquire(ctx context.Context, quota bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.slotMu.Lock()
	queue := &e.foreground
	limit := e.cfg().maxPages()
	if quota {
		queue = &e.quota
		limit = max(1, limit-1)
	}
	// Do not allocate a waiter or a timer for an immediate grant or a
	// deferred maintenance read. Existing waiters always go first.
	if e.active < limit && queue.Len() == 0 && e.foreground.Len() == 0 {
		e.active++
		e.slotMu.Unlock()
		return nil
	}
	if quota && provider.IsBackgroundQuota(ctx) {
		e.slotMu.Unlock()
		return provider.ErrQuotaDeferred
	}
	ready := make(chan struct{})
	entry := queue.PushBack(ready)
	e.slotMu.Unlock()

	wait, cancel := context.WithTimeout(ctx, pageWait)
	defer cancel()
	select {
	case <-ready:
		if wait.Err() == nil {
			return nil
		}
	case <-wait.Done():
	}
	e.slotMu.Lock()
	select {
	case <-ready:
		// Cancellation raced a grant. Return the reserved slot.
		e.active--
	default:
		queue.Remove(entry)
	}
	e.grantPages()
	e.slotMu.Unlock()
	if errors.Is(wait.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: waited for a free page (limit %d)", errBrowserBusy, e.cfg().maxPages())
	}
	return wait.Err()
}

// Caller holds slotMu. A single-page installation still refreshes when idle.
func (e *browserEngine) grantPages() {
	limit := e.cfg().maxPages()
	for e.active < limit {
		queue := &e.foreground
		if queue.Len() == 0 {
			if e.active >= max(1, limit-1) || e.quota.Len() == 0 {
				return
			}
			queue = &e.quota
		}
		e.active++
		close(queue.Remove(queue.Front()).(chan struct{}))
	}
}

func (e *browserEngine) release() {
	e.slotMu.Lock()
	e.active--
	e.grantPages()
	e.slotMu.Unlock()
}

// connect returns the live browser connection, dialing on first use, after
// the socket died or when the configured endpoint changed (which drops the
// pages still open on the old one).
func (e *browserEngine) connect(ctx context.Context) (*cdpConn, error) {
	endpoint := e.cfg().browserURL()
	e.connMu.Lock()
	defer e.connMu.Unlock()
	if e.conn != nil && e.conn.alive() && e.conn.endpoint == endpoint {
		return e.conn, nil
	}
	if e.conn != nil {
		e.conn.close()
		e.conn = nil
	}
	c, err := dialCDP(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	e.conn = c
	return c, nil
}

// cdpCookie is Network.CookieParam.
type cdpCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	URL      string  `json:"url,omitempty"`
	Domain   string  `json:"domain,omitempty"`
	Path     string  `json:"path"`
	Secure   bool    `json:"secure,omitempty"`
	HTTPOnly bool    `json:"httpOnly,omitempty"`
	SameSite string  `json:"sameSite,omitempty"`
	Expires  float64 `json:"expires,omitempty"`
}

// cdpCookies maps Cookie-Editor cookies to CDP. Host-only cookies (including
// __Host- ones) must be set by URL, since any domain makes them domain cookies.
func cdpCookies(jar []cookie) []cdpCookie {
	out := make([]cdpCookie, 0, len(jar))
	for _, c := range jar {
		p := cdpCookie{Name: c.Name, Value: c.Value, Path: c.Path, Secure: c.Secure, HTTPOnly: c.HTTPOnly, Expires: c.Expires}
		if p.Path == "" {
			p.Path = "/"
		}
		host := strings.TrimPrefix(c.Domain, ".")
		switch {
		case host == "":
			p.URL = "https://muse.ai/"
		case c.HostOnly:
			p.URL = "https://" + host + "/"
		default:
			p.Domain = c.Domain
		}
		switch strings.ToLower(c.SameSite) {
		case "lax":
			p.SameSite = "Lax"
		case "strict":
			p.SameSite = "Strict"
		case "no_restriction", "none":
			p.SameSite = "None"
		}
		out = append(out, p)
	}
	return out
}
