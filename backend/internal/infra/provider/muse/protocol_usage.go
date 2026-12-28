package muse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Public Next.js action identifier from the current Muse settings page.
// Deployments can override it independently of the browser's runtime discovery.
const subscriptionActionID = "40c985ea28ddf1a46e03882544f090568fddef8571"

const subscriptionActionCacheTTL = 6 * time.Hour

type subscriptionActionCacheState struct {
	sync.Mutex
	site    string
	id      string
	expires time.Time
}

var subscriptionActionCache subscriptionActionCacheState

func cachedSubscriptionAction(site string) (string, bool) {
	subscriptionActionCache.Lock()
	defer subscriptionActionCache.Unlock()
	if subscriptionActionCache.site != site || subscriptionActionCache.id == "" {
		return "", false
	}
	return subscriptionActionCache.id, subscriptionActionCache.expires.After(time.Now())
}

func storedSubscriptionAction(site string) (string, bool) {
	subscriptionActionCache.Lock()
	defer subscriptionActionCache.Unlock()
	if subscriptionActionCache.site != site || subscriptionActionCache.id == "" {
		return "", false
	}
	return subscriptionActionCache.id, true
}

func storeSubscriptionAction(site, id string) {
	subscriptionActionCache.Lock()
	subscriptionActionCache.site = site
	subscriptionActionCache.id = id
	subscriptionActionCache.expires = time.Now().Add(subscriptionActionCacheTTL)
	subscriptionActionCache.Unlock()
}

var (
	subscriptionScriptRe = regexp.MustCompile(`src="([^"]+\.js[^"]*)"`)
	subscriptionRefRe    = regexp.MustCompile(`(?s)createServerReference\("([0-9a-fA-F]{40,64})".{0,600}?"fetchSubscriptionAction"`)
)

func sameSubscriptionOrigin(a, b *url.URL) bool {
	return a != nil && b != nil && strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func (s *siteSession) fetchDocument(ctx context.Context, path string, headers map[string]string) (*http.Response, []byte, error) {
	req, err := siteRequest(ctx, s.Identity, s.ua, http.MethodGet, s.base+path, nil, s.jar)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := s.lease.Do(req)
	if err != nil {
		return nil, nil, &transportError{err: err}
	}
	if resp.Request != nil && resp.Request.URL.String() != req.URL.String() {
		resp.Body.Close()
		return nil, nil, errors.New("Muse 会话请求被重定向")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, nil, protocolStatus(resp.StatusCode, "", nil)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (2<<20)+1))
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > 2<<20 {
		return nil, nil, errors.New("Muse 页面响应超过大小限制")
	}
	return resp, raw, nil
}

func discoverSubscriptionActionID(ctx context.Context, site *siteSession) (string, error) {
	_, html, err := site.fetchDocument(ctx, "/settings", map[string]string{
		"Accept":         "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Referer":        site.base + "/",
		"Sec-Fetch-Mode": "navigate",
		"Sec-Fetch-Dest": "document",
		"Sec-Fetch-Site": "same-origin",
	})
	if err != nil {
		return "", err
	}
	matches := subscriptionScriptRe.FindAllSubmatch(html, -1)
	if len(matches) == 0 {
		return "", errors.New("Muse 设置页未发现脚本资源")
	}
	base, err := url.Parse(site.base)
	if err != nil {
		return "", err
	}
	scripts := make([]string, 0, len(matches))
	seen := map[string]bool{}
	for _, match := range matches {
		ref := string(match[1])
		parsed, err := url.Parse(ref)
		if err != nil {
			continue
		}
		resolved := base.ResolveReference(parsed)
		if !sameSubscriptionOrigin(base, resolved) || seen[resolved.String()] {
			continue
		}
		seen[resolved.String()] = true
		scripts = append(scripts, resolved.RequestURI())
	}
	if len(scripts) == 0 {
		return "", errors.New("Muse 设置页没有同源脚本")
	}
	searchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	found := make(chan string, 1)
	var wg sync.WaitGroup
	limit := make(chan struct{}, 12)
	var firstErr error
	var errMu sync.Mutex
	for _, script := range scripts {
		wg.Add(1)
		go func(path string) {
			defer wg.Done()
			select {
			case limit <- struct{}{}:
			case <-searchCtx.Done():
				return
			}
			defer func() { <-limit }()
			if searchCtx.Err() != nil {
				return
			}
			_, body, err := site.fetchDocument(searchCtx, path, map[string]string{
				"Accept":         "*/*",
				"Referer":        site.base + "/settings",
				"Sec-Fetch-Mode": "no-cors",
				"Sec-Fetch-Dest": "script",
			})
			if err != nil {
				if searchCtx.Err() == nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
				}
				return
			}
			if match := subscriptionRefRe.FindSubmatch(body); len(match) == 2 {
				select {
				case found <- string(match[1]):
					cancel()
				default:
				}
			}
		}(script)
	}
	go func() { wg.Wait(); close(found) }()
	for id := range found {
		if id != "" {
			return id, nil
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if firstErr != nil {
		return "", firstErr
	}
	return "", errors.New("Muse 设置页未找到订阅 Server Action")
}

func (e protocolEngine) Usage(parent context.Context, s session) (result usage, err error) {
	ctx, cancel := context.WithTimeout(parent, usageTimeout)
	defer cancel()
	site, err := e.openSite(ctx, s)
	if err != nil {
		return usage{}, err
	}
	defer func() { err = errors.Join(timedOut(parent, err), site.commit(ctx)) }()
	actionID := e.subscriptionActionID
	if actionID == "" {
		if id, fresh := cachedSubscriptionAction(site.base); fresh {
			actionID = id
		} else if id, exists := storedSubscriptionAction(site.base); exists {
			refreshCtx, refreshCancel := context.WithTimeout(ctx, 8*time.Second)
			if fresh, refreshErr := discoverSubscriptionActionID(refreshCtx, site); refreshErr == nil && fresh != "" {
				storeSubscriptionAction(site.base, fresh)
				actionID = fresh
			} else {
				actionID = id
			}
			refreshCancel()
		} else {
			actionID = subscriptionActionID
		}
	}
	const path = "/?activation_view=setup"
	request := func(id string) (*http.Response, error) {
		return site.do(ctx, http.MethodPost, path, strings.NewReader(`[{"includeAgreement":true}]`), map[string]string{
			"Accept":          "text/x-component",
			"Accept-Language": "en-US,en;q=0.9",
			"Content-Type":    "text/plain;charset=UTF-8",
			"Origin":          site.base,
			"Referer":         site.base + path,
			"Priority":        "u=1, i",
			"Next-Action":     id,
		})
	}
	resp, err := request(actionID)
	if err != nil && e.subscriptionActionID == "" {
		var statusErr *protocolHTTPError
		if errors.As(err, &statusErr) && statusErr.status == http.StatusConflict {
			refreshCtx, refreshCancel := context.WithTimeout(ctx, 10*time.Second)
			fresh, refreshErr := discoverSubscriptionActionID(refreshCtx, site)
			refreshCancel()
			if refreshErr == nil && fresh != "" && fresh != actionID {
				storeSubscriptionAction(site.base, fresh)
				resp, err = request(fresh)
			}
		}
	}
	if err != nil {
		// The site itself refused the login cookies. The caller verifies them
		// with /api/session before retiring the account.
		var statusErr *protocolHTTPError
		if errors.As(err, &statusErr) && statusErr.status == http.StatusUnauthorized {
			return usage{}, errLoggedOut
		}
		return usage{}, err
	}
	defer resp.Body.Close()
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return usage{}, err
	}
	if len(raw) > limit {
		return usage{}, errors.New("Muse 用量响应超过大小限制")
	}
	return decodeSubscription(raw)
}

// Each RSC row has an ID and a payload. Ignore unrelated rows; an HTML
// fallback or absent percentage must never produce a fresh 100% balance.
func decodeSubscription(raw []byte) (usage, error) {
	recovery := ""
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		id, body, ok := bytes.Cut(line, []byte(":"))
		if !ok || len(id) == 0 {
			continue
		}
		var row struct {
			Success         bool          `json:"success"`
			Subscription    *subscription `json:"subscription"`
			SessionRecovery *struct {
				Reason string `json:"reason"`
			} `json:"sessionRecovery"`
		}
		if json.Unmarshal(body, &row) != nil {
			continue
		}
		if row.SessionRecovery != nil && row.SessionRecovery.Reason != "" {
			recovery = row.SessionRecovery.Reason
		}
		if !row.Success || row.Subscription == nil {
			continue
		}
		if u, ok := row.Subscription.read(); ok {
			return u, nil
		}
	}
	switch recovery {
	case "authentication":
		return usage{}, errLoggedOut
	case "checkpoint":
		return usage{}, &museError{status: http.StatusForbidden, code: "muse_checkpoint_required", message: "Muse 账号需要完成网页安全验证"}
	}
	return usage{}, errors.New("Muse 未返回有效的周用量，请检查订阅接口配置")
}
