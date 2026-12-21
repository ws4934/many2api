package register

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
)

// A failed refresh must not leave an earlier PRODUCT or waitlist decision
// available to the terminal record.
func (r *Registrar) checkRegistrationAccess(ctx context.Context, reg *RegistrationState, afterTerms bool) error {
	reg.Outcome, reg.Checkpoint = account.MuseFail, ""
	resp, body, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/access", "html_same", nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return regErr(http.StatusBadGateway, "muse_access_failed", "无法读取产品访问状态", false)
	}
	dest, status := parseAccessStatus(string(body))
	dest = strings.ToLower(strings.TrimSpace(dest))
	if isGeoBlocked(dest, status) {
		reg.Outcome, reg.Checkpoint = accessOutcome(dest, status), checkpointType(dest, status)
		return regErr(http.StatusForbidden, "geo_blocked", "账号访问受限", true)
	}
	if !validAccessSnapshot(dest, status) {
		return regErr(http.StatusBadGateway, "muse_access_failed", "无法确认产品访问状态", false)
	}
	outcome := accessOutcome(dest, status)
	if outcome == account.MuseCheckpoint {
		reg.Outcome, reg.Checkpoint = outcome, checkpointType(dest, status)
		return nil
	}
	if !afterTerms {
		// Activation and waitlist may still change. Neither grants product access.
		return nil
	}
	if accepted, present := status["isTosAccepted"]; present && accepted != true {
		return regErr(http.StatusBadGateway, "muse_accept_tos_failed", "服务条款状态未确认", false)
	}
	if outcome == account.MuseFail {
		return regErr(http.StatusBadGateway, "muse_access_failed", "未能确认最终产品访问状态", false)
	}
	reg.Outcome = outcome
	return nil
}

func validAccessSnapshot(dest string, status map[string]any) bool {
	if !validResponse(status) || dest == "" {
		return false
	}
	for _, key := range []string{"hasHatchAccess", "isGeoGated", "isTosAccepted", "isAgeGated", "isFaceVerificationRequired"} {
		if v, present := status[key]; present {
			if _, ok := v.(bool); !ok {
				return false
			}
		}
	}
	for _, key := range []string{"waitlistStatus", "ccvStatus", "checkpointType"} {
		if v := status[key]; v != nil {
			if _, ok := v.(string); !ok {
				return false
			}
		}
	}
	switch dest {
	case "product", "main_app":
		return boolField(status, "hasHatchAccess") || checkpointType(dest, status) != ""
	case "activation", "waitlist", "waitlist_joined":
		return true
	default:
		return checkpointType(dest, status) != ""
	}
}

func (r *Registrar) wakeAndReadSession(ctx context.Context, reg *RegistrationState, log func(string)) error {
	invalid := regErr(http.StatusBadGateway, "muse_session_failed", "未能确认工作区会话", false)
	read := func() (map[string]any, error) {
		resp, data, err := r.do(ctx, reg, http.MethodGet, r.siteURL+"/api/session?vm_state=live", "get_json", nil, nil)
		if err != nil {
			return nil, err
		}
		info := r.jsonBody(data)
		if resp.StatusCode != http.StatusOK || !validResponse(info) || strField(info, "status") != "assigned" || strings.TrimSpace(strField(info, "vm_id")) == "" || strings.EqualFold(strField(info, "vm_state"), "disabled") {
			return nil, invalid
		}
		return info, nil
	}
	initial, err := read()
	if err != nil {
		return err
	}
	id := strField(initial, "vm_id")
	wakeBody, _ := json.Marshal(map[string]any{
		"vm_id": id, "retry_count": 0, "connect_attempt_id": uuid.NewString(),
		"wake_trigger": "mount", "open_id": uuid.NewString(), "away_ms": 0,
	})
	resp, body, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/hatch/vm/wake", "json", wakeBody, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || (len(body) > 0 && !validResponse(r.jsonBody(body))) {
		return invalid
	}
	// Take all fields from one fresh response. Never fill a missing field
	// from a stale snapshot, or accept an identity change during confirmation.
	info, err := read()
	if err != nil {
		return err
	}
	name := strings.TrimSpace(strField(info, "vm_name"))
	endpoint := strings.TrimSpace(strField(info, "endpoint_url"))
	address, err := url.Parse(endpoint)
	if err != nil || address.Scheme != "wss" || address.Hostname() == "" || address.User != nil || name == "" || strField(info, "vm_id") != id {
		return invalid
	}
	tokenBody, _ := json.Marshal(map[string]any{"vmAddress": endpoint, "vmName": name, "force_refresh": true})
	resp, body, err = r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/hatch/token", "json", tokenBody, nil)
	if err != nil {
		return err
	}
	token := r.jsonBody(body)
	if resp.StatusCode != http.StatusOK || !validResponse(token) || strings.TrimSpace(strField(token, "token")) == "" {
		return regErr(http.StatusBadGateway, "muse_session_failed", "工作区会话不可用", false)
	}
	if strings.TrimSpace(cookieValue(museCookies(reg.Cookies), cookieSession)) == "" {
		return invalid
	}
	reg.VMID, reg.VMName, reg.VMEndpoint = id, name, endpoint
	reg.step("session_ready")
	log("session OK")
	return nil
}

// Some Muse APIs return business errors in HTTP 200 JSON objects.
func validResponse(data map[string]any) bool {
	if len(data) == 0 || data["error"] != nil || data["errors"] != nil {
		return false
	}
	success, present := data["success"]
	return !present || success == true
}
