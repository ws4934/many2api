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

// Public Next.js action identifier from the current Muse settings page.
// Deployments can override it independently of the browser's runtime discovery.
const subscriptionActionID = "40c985ea28ddf1a46e03882544f090568fddef8571"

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
