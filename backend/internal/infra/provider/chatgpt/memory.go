package chatgpt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
)

var errMemory = errors.New("ChatGPT 记忆设置请求失败")

// Never log the upstream response. Only the switch and clear verification
// are returned; the text of saved memories is neither retained nor forwarded.
func (a *Adapter) ManageMemory(ctx context.Context, c account.Credential, action account.MemoryAction) (account.MemoryState, error) {
	state := c.Memory
	if c.Provider != account.ProviderChatGPT || c.AuthStatus != account.AuthStatusActive || strings.TrimSpace(c.TeamID) == "" {
		return state, errMemory
	}
	creds, err := a.decrypt(c)
	if err != nil {
		if action == account.MemoryClear {
			state.ClearStatus = "failed"
		}
		return state, errMemory
	}
	sent, err := a.attempt(ctx, c, nil, func(ctx context.Context) error {
		w, err := wire(ctx, creds)
		if err != nil {
			return err
		}
		call := func(method, path string, body, target any) error {
			headers := map[string]string{"ChatGPT-Account-ID": c.TeamID, "Accept": "application/json"}
			if method == http.MethodGet {
				headers["Oai-Ep-Cache-Bypass"] = "true"
			} else {
				if err := markSubmitted(ctx); err != nil {
					return err
				}
			}
			timeout, stop := context.WithTimeout(ctx, 20*time.Second)
			defer stop()
			resp, err := a.image.do(timeout, method, "/backend-api/"+path, w, body, headers, false)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if target == nil {
				return nil
			}
			data, err := readBounded(resp.Body, 1<<20)
			if err != nil || json.Unmarshal(data, target) != nil {
				return errMemory
			}
			return nil
		}
		switch action {
		case account.MemoryEnable, account.MemoryDisable:
			if err := call(http.MethodPatch, "settings/account_user_setting?feature=m3m&value="+strconv.FormatBool(action == account.MemoryEnable), nil, nil); err != nil {
				return err
			}
		case account.MemoryClear:
			if state.ClearStatus != "pending" || state.ClearAttemptAt == nil {
				now := time.Now().UTC()
				state.ClearAttemptAt, state.ClearStatus = &now, "pending"
			}
			if err := call(http.MethodDelete, "settings/clear_account_user_memory", struct{}{}, nil); err != nil {
				return err
			}
		case account.MemoryCheck:
		default:
			return errMemory
		}
		if action != account.MemoryClear {
			var data map[string]any
			if err := call(http.MethodGet, "settings/user", nil, &data); err != nil {
				if action == account.MemoryCheck && state.ClearStatus != "pending" {
					return err
				}
				state.Enabled, state.CheckedAt = nil, nil
			} else {
				now := time.Now().UTC()
				state.Enabled, state.CheckedAt = memorySwitch(data), &now
			}
		}
		if action == account.MemoryClear || action == account.MemoryCheck && state.ClearStatus == "pending" {
			var data struct {
				Entries []json.RawMessage `json:"memories"`
				Tokens  *int              `json:"memory_num_tokens"`
			}
			if call(http.MethodGet, "memories?include_memory_entries=true", nil, &data) == nil && data.Entries != nil && len(data.Entries) == 0 && data.Tokens != nil && *data.Tokens == 0 {
				now := time.Now().UTC()
				state.ClearStatus, state.ClearedAt = "verified", &now
			}
		}
		return nil
	})
	if err != nil {
		var rejection *upstreamError
		if sent && (!errors.As(err, &rejection) || rejection.Status >= 500 || rejection.Status == http.StatusRequestTimeout) {
			// A lost mutation response is not a license to repeat it.
			if action != account.MemoryClear {
				state.Enabled, state.CheckedAt = nil, nil
			}
			return state, nil
		}
		if action == account.MemoryClear {
			state.ClearStatus = "failed"
		}
		return state, errMemory
	}
	return state, nil
}

// Prefer the shallowest setting. Contradictory or malformed peers are
// unknown, regardless of map iteration order.
func memorySwitch(v any) *bool {
	best := 33
	var result *bool
	var walk func(any, int)
	walk = func(v any, depth int) {
		if depth > 32 || depth > best {
			return
		}
		switch node := v.(type) {
		case map[string]any:
			for k, item := range node {
				if strings.EqualFold(k, "m3m") {
					b := switchValue(item, 0)
					if depth < best {
						best, result = depth, b
					} else if result == nil || b == nil || *result != *b {
						result = nil
					}
				} else if depth < best {
					walk(item, depth+1)
				}
			}
		case []any:
			for _, item := range node {
				walk(item, depth+1)
			}
		}
	}
	walk(v, 0)
	return result
}

func switchValue(v any, depth int) *bool {
	if depth > 8 {
		return nil
	}
	switch val := v.(type) {
	case bool:
		return &val
	case string:
		s := strings.ToLower(strings.TrimSpace(val))
		if s == "true" || s == "false" {
			b := s == "true"
			return &b
		}
	case map[string]any:
		var result *bool
		for key, item := range val {
			switch strings.ToLower(key) {
			case "enabled", "value", "is_enabled":
				b := switchValue(item, depth+1)
				if b == nil || result != nil && *result != *b {
					return nil
				}
				result = b
			}
		}
		return result
	}
	return nil
}
