package muse

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// Public Next.js action identifier from the Muse settings page. Deployments
// can override it independently of the browser's runtime discovery.
const subscriptionActionID = "40b8543b16fd341fb0eabb78dda06647b09e0e8472"

func (e protocolEngine) Usage(parent context.Context, s session) (result usage, err error) {
	ctx, cancel := context.WithTimeout(parent, usageTimeout)
	defer cancel()
	site, err := e.openSite(ctx, s)
	if err != nil {
		return usage{}, err
	}
	defer func() { err = errors.Join(timedOut(parent, err), site.commit(ctx)) }()
	const path = "/?activation_view=setup"
	resp, err := site.do(ctx, http.MethodPost, path, strings.NewReader(`[{"includeAgreement":true}]`), map[string]string{
		"Accept":          "text/x-component",
		"Accept-Language": "en-US,en;q=0.9",
		"Content-Type":    "text/plain;charset=UTF-8",
		"Origin":          site.base,
		"Referer":         site.base + path,
		"Priority":        "u=1, i",
		"Next-Action":     cmp.Or(e.subscriptionActionID, subscriptionActionID),
	})
	if err != nil {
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
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		id, body, ok := bytes.Cut(line, []byte(":"))
		if !ok || len(id) == 0 {
			continue
		}
		var row struct {
			Success      bool          `json:"success"`
			Subscription *subscription `json:"subscription"`
		}
		if json.Unmarshal(body, &row) != nil || !row.Success || row.Subscription == nil {
			continue
		}
		if u, ok := row.Subscription.read(); ok {
			return u, nil
		}
	}
	return usage{}, errors.New("Muse 未返回有效的周用量，请检查订阅接口配置")
}
