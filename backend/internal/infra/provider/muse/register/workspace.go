package register

import (
	"cmp"
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

type workspaceSnapshot struct {
	id, name, endpoint string
	receipt            *UpstreamResponse
}

// A default session read may only describe the assignment inside vms.
// Use one complete identity, never combine fields from different VMs.
func assignedVM(info map[string]any) map[string]any {
	if info["vm_id"] != nil || info["endpoint_url"] != nil || info["vm_name"] != nil {
		return info
	}
	rows := asList(info["vms"])
	var chosen map[string]any
	for _, raw := range rows {
		vm := asMap(raw)
		if len(rows) == 1 || boolField(vm, "is_preferred") {
			if chosen != nil {
				return nil
			}
			chosen = vm
		}
	}
	return chosen
}

func (r *Registrar) readWorkspace(ctx context.Context, reg *RegistrationState) (workspaceSnapshot, error) {
	path := "/api/session?vm_state=live"
	var headers map[string]string
	for {
		resp, data, err := r.do(ctx, reg, http.MethodGet, r.siteURL+path, "get_json", nil, headers)
		if err != nil {
			return workspaceSnapshot{}, err
		}
		info := r.jsonBody(data)
		invalid := regErr(http.StatusBadGateway, "muse_session_failed", "未能确认工作区会话", false)
		if resp.StatusCode != http.StatusOK || !validResponse(info) || info["hasHatchAccess"] == false || nativeDecision(info) != nil ||
			strings.EqualFold(strings.TrimSpace(strField(info, "vm_state")), "disabled") {
			return workspaceSnapshot{}, invalid.withResponse(resp, data)
		}
		switch strField(info, "status") {
		case "assigned":
			vm := assignedVM(info)
			id := strings.TrimSpace(strField(vm, "vm_id"))
			if id == "" || !validResponse(vm) || strings.EqualFold(strings.TrimSpace(strField(vm, "vm_state")), "disabled") {
				return workspaceSnapshot{}, invalid.withResponse(resp, data)
			}
			return workspaceSnapshot{
				id: id, name: strings.TrimSpace(cmp.Or(strField(vm, "vm_name"), strField(vm, "name"))),
				endpoint: strings.TrimSpace(strField(vm, "endpoint_url")),
				receipt:  responseReceipt(resp, data),
			}, nil
		case "none":
			return workspaceSnapshot{}, regErr(http.StatusConflict, "muse_workspace_missing", "尚未分配工作区", false).withResponse(resp, data)
		case "unavailable":
			switch strField(asMap(info["vm_resolution_issue"]), "kind") {
			case "explicit_unavailable":
				return workspaceSnapshot{}, regErr(http.StatusConflict, "muse_workspace_unavailable", "工作区不可用", false).withResponse(resp, data)
			case "retryable":
				// Match the web client's assignment recovery: one uncached
				// default read, without replaying authentication or VM wake.
				delay := max(time.Second, provider.ParseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now()))
				deadline, bounded := ctx.Deadline()
				if headers != nil || delay > 10*time.Second || (bounded && time.Until(deadline) <= delay) {
					return workspaceSnapshot{}, regErr(http.StatusServiceUnavailable, "muse_workspace_retryable", "工作区暂时不可用", false).withResponse(resp, data)
				}
				reg.step("workspace_rechecking")
				select {
				case <-ctx.Done():
					return workspaceSnapshot{}, ctx.Err()
				case <-time.After(delay):
				}
				path, headers = "/api/session", map[string]string{"Cache-Control": "no-store"}
				continue
			}
		}
		return workspaceSnapshot{}, invalid.withResponse(resp, data)
	}
}
