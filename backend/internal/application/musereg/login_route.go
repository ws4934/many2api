package musereg

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

// Retain only the route reference and affinity with the encrypted login,
// never copy proxy credentials or rotation permissions into the account.
func rememberLoginRoute(state map[string]string, reg *museregister.RegistrationState) {
	state["muse_login_lang"] = reg.Lang
	state["muse_login_region"] = reg.Region
	// A one-off node override must not erase the previous login route.
	if reg.TaskProxy == nil {
		return
	}
	delete(state, "muse_login_proxy")
	delete(state, "muse_login_affinity")
	if reg.TaskProxy.GroupID != "" {
		state["muse_login_proxy"] = reg.TaskProxy.GroupID
		state["muse_login_affinity"] = reg.EgressAffinity
	}
}

// Use the same lookup for account actions, background renewals and quota
// reads. History is only a migration source for credentials without a route.
func (s *Service) loginReference(ctx context.Context, accountID uint64, state map[string]string) (string, string, error) {
	group, affinity := state["muse_login_proxy"], state["muse_login_affinity"]
	if group == "" && affinity == "" && accountID != 0 {
		if routes, ok := s.sessions.(interface {
			CurrentMuseLoginRoute(context.Context, uint64) (string, string, error)
		}); ok {
			var err error
			group, affinity, err = routes.CurrentMuseLoginRoute(ctx, accountID)
			if err != nil {
				return "", "", InputError("无法读取登录出口")
			}
		}
	}
	if (group == "") != (affinity == "") {
		return "", "", InputError("账号的登录代理信息不完整，请重新选择代理")
	}
	return group, affinity, nil
}

func (s *Service) savedLoginProxy(ctx context.Context, accountID uint64, state map[string]string) (*museregister.TaskProxy, string, error) {
	group, affinity, err := s.loginReference(ctx, accountID, state)
	if err != nil || group == "" {
		return nil, "", err
	}
	if group == "direct" {
		return &museregister.TaskProxy{GroupID: group}, affinity, nil
	}
	id, err := strconv.ParseUint(group, 10, 64)
	if err != nil || id == 0 {
		return nil, "", InputError("登录代理编号无效")
	}
	route, err := s.taskProxy(ctx, id)
	if err != nil {
		return nil, "", err
	}
	return &route, affinity, nil
}

func (s *Service) applyLoginRoute(ctx context.Context, reg *museregister.RegistrationState, state map[string]string) error {
	if reg.TaskProxy != nil {
		// The caller already owns an immutable snapshot (possibly a new
		// selection). Never re-resolve it or replace it with a different route.
		if reg.TaskProxy.GroupID == state["muse_login_proxy"] && state["muse_login_affinity"] != "" {
			reg.EgressAffinity = state["muse_login_affinity"]
		}
		return nil
	}
	if reg.EgressNodeID != 0 {
		return nil
	}
	route, affinity, err := s.savedLoginProxy(ctx, reg.RebindAccountID, state)
	if err != nil {
		return err
	}
	if route != nil {
		reg.TaskProxy, reg.EgressAffinity = route, affinity
	}
	return nil
}

// AccountProxy reads the same credential version as the caller. Never fetch
// another account's state by email or put a rendered proxy in a credential.
func (s *Service) AccountProxy(ctx context.Context, c account.Credential) (encryptedURL, affinity string, err error) {
	var state map[string]string
	if c.EncryptedState != "" {
		raw, err := s.cipher.Decrypt(c.EncryptedState)
		if err != nil || json.Unmarshal([]byte(raw), &state) != nil {
			return "", "", InputError("无法读取账号的登录代理")
		}
	}
	route, affinity, err := s.savedLoginProxy(ctx, c.ID, state)
	if err != nil || route == nil {
		return "", "", err
	}
	if route.GroupID == "direct" {
		// An explicit direct route must stay direct; returning an empty
		// affinity would make the account adapter fall back to a global node.
		return "", "direct", nil
	}
	return route.EncryptedProxyURL, affinity, nil
}
