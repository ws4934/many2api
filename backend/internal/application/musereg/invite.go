package musereg

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

func (s *Service) accountInviteState(ctx context.Context, accountID uint64) (*museregister.RegistrationState, string, error) {
	cfg, registrar := s.snapshot()
	credential, state, err := s.accounts.GetCredentialState(ctx, accountID)
	if err != nil {
		return nil, "", err
	}
	if credential.Provider != accountdomain.ProviderMuse {
		return nil, "", InputError("只能对 Muse 账号操作邀请")
	}
	email := strings.TrimSpace(state["bound_email"])
	if email == "" {
		email = strings.TrimSpace(credential.Email)
	}
	reg, err := registrar.NewAccountState(credential, s.cipher, state["browser"], cfg.DefaultLang, cfg.DefaultRegion, credential.EgressNodeID, fmt.Sprintf("invite-%d-%d", accountID, time.Now().UnixNano()))
	if err != nil {
		return nil, "", err
	}
	if err := s.applyLoginRoute(ctx, reg, state); err != nil {
		return nil, "", err
	}
	if reg.HasProxy() {
		if err := registrar.CheckAccountProxy(ctx, reg, nil); err != nil {
			return nil, "", classifyProviderFailure(err, "muse_proxy_failed")
		}
	}
	return reg, email, nil
}

func inviteOwnView(raw map[string]any) *InviteOwnView {
	if raw == nil {
		return nil
	}
	code := strings.TrimSpace(strAny(raw["code"]))
	if code == "" {
		return nil
	}
	maxUses := intAny(raw["max_uses"])
	useCount := intAny(raw["use_count"])
	remaining := maxUses - useCount
	if remaining < 0 {
		remaining = 0
	}
	return &InviteOwnView{Code: code, MaxUses: maxUses, UseCount: useCount, Remaining: remaining}
}

func strAny(v any) string {
	s, _ := v.(string)
	return s
}

func intAny(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	}
	return 0
}

func mapAny(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// AccountInvite reads an existing Muse account's invite eligibility and own invite code.
func (s *Service) AccountInvite(ctx context.Context, accountID uint64) (InviteView, error) {
	reg, email, err := s.accountInviteState(ctx, accountID)
	if err != nil {
		return InviteView{}, err
	}
	_, registrar := s.snapshot()
	info, err := registrar.InviteInfo(ctx, reg, discardProviderLog)
	if err != nil {
		var regErr *museregister.RegistrationError
		if errors.As(err, &regErr) && (regErr.Status == http.StatusUnauthorized || regErr.Status == http.StatusForbidden) {
			return InviteView{}, InputError("账号登录会话已失效，请先重新登录")
		}
		return InviteView{}, classifyProviderFailure(err, "muse_invite_unavailable")
	}
	own := inviteOwnView(mapAny(info["own_invite"]))
	if own == nil {
		own = inviteOwnView(info)
	}
	return InviteView{
		AccountID: accountID, Email: email, InviteState: strAny(info["invite_state"]), OwnInvite: own,
	}, nil
}

// AccountRedeemInvites redeems invite codes on an existing Muse account.
func (s *Service) AccountRedeemInvites(ctx context.Context, accountID uint64, codes []string) (InviteRedeemView, error) {
	cleaned := make([]string, 0, len(codes))
	seen := map[string]bool{}
	for _, raw := range codes {
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == '\n' || r == '\r' || r == ',' || r == ';' || r == ' ' || r == '\t' }) {
			code := strings.TrimSpace(part)
			if code != "" && !seen[code] {
				seen[code] = true
				cleaned = append(cleaned, code)
			}
		}
	}
	if len(cleaned) == 0 {
		return InviteRedeemView{}, InputError("请输入邀请码")
	}
	reg, email, err := s.accountInviteState(ctx, accountID)
	if err != nil {
		return InviteRedeemView{}, err
	}
	_, registrar := s.snapshot()
	out, err := registrar.RedeemInvites(ctx, reg, cleaned, discardProviderLog)
	if err != nil {
		var regErr *museregister.RegistrationError
		if errors.As(err, &regErr) && (regErr.Status == http.StatusUnauthorized || regErr.Status == http.StatusForbidden) {
			return InviteRedeemView{}, InputError("账号登录会话已失效，请先重新登录")
		}
		return InviteRedeemView{}, classifyProviderFailure(err, "muse_invite_unavailable")
	}
	return InviteRedeemView{
		AccountID: accountID, Email: email, Tried: out.Tried, InviteCode: out.InviteCode,
		Reason: out.Reason, OwnInvite: inviteOwnView(out.OwnInvite),
	}, nil
}
