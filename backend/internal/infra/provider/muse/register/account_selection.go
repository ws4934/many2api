package register

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

// The choice ID is opaque and scoped to this challenge. In particular, "0"
// is a valid selection, not the local account ID or the final FRL identity.
type MetaAccount struct {
	ID       string        `json:"id"`
	Profiles []MetaProfile `json:"profiles"`
}
type MetaProfile struct {
	Name     string `json:"name"`
	Platform string `json:"platform"`
}

func metaAccounts(data map[string]any) []MetaAccount {
	var choices []MetaAccount
	seen := make(map[string]bool)
	for _, item := range asList(data["accounts"]) {
		a := asMap(item)
		id, ok := a["account_id"].(string)
		if !ok || strings.TrimSpace(id) == "" || a["account_status"] != "active" {
			continue
		}
		if seen[id] {
			return nil
		}
		seen[id] = true
		choice := MetaAccount{ID: id, Profiles: []MetaProfile{}}
		for _, raw := range asList(a["profiles"]) {
			profile := asMap(raw)
			name, platform := strField(profile, "display_name"), strField(profile, "platform")
			if name != "" || platform != "" {
				choice.Profiles = append(choice.Profiles, MetaProfile{Name: name, Platform: platform})
			}
		}
		choices = append(choices, choice)
	}
	return choices
}

func (reg *RegistrationState) CanSelectMetaAccount(id string) bool {
	for _, a := range reg.MetaAccounts {
		if id != "" && a.ID == id {
			return true
		}
	}
	return false
}

// SelectAccount continues an already verified challenge. Never replay a code,
// submit registration, or infer a selection from the number of candidates.
func (r *Registrar) SelectAccount(ctx context.Context, reg *RegistrationState, id string) (*RegistrationResult, error) {
	if !reg.CanSelectMetaAccount(id) {
		return nil, regErr(http.StatusBadRequest, "muse_account_select_failed", "无效的账号选择", false)
	}
	reg.MetaAccounts = nil
	payload, _ := json.Marshal(map[string]any{"account_id": id, "remember_device": true, "security_key_related_origins": true})
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/native/select-account", "json", payload, r.authHeaders(reg))
	if err != nil {
		return nil, err
	}
	out := r.jsonBody(unframeJSON(data))
	if resp.StatusCode != http.StatusOK || !validResponse(out) || out["registration_state"] == "account_selection_required" {
		return nil, regErr(http.StatusBadGateway, "muse_account_select_failed", "未能确认账号选择", false).withResponse(resp, data)
	}
	if hasVerificationStep(out["challenge"]) || hasVerificationStep(out["checkpoint"]) {
		return nil, regErr(http.StatusConflict, "muse_confirm_challenge", "需要额外验证", false).withResponse(resp, data)
	}
	if err := reg.captureLogin(out); err != nil {
		return nil, err.withResponse(resp, data)
	}
	return r.FinishLogin(ctx, reg, func(string) {})
}
