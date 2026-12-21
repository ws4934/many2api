package register

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	caaLoginTable = "caa_login_client_events_rl"
	caaAcqTable   = "caa_acquisition_client_events_rl"
)

var falcoUserRe = regexp.MustCompile(`"user"\s*:\s*\{`)

func parseFalcoUser(html string) map[string]any {
	text := rscText(html)
	for _, loc := range falcoUserRe.FindAllStringIndex(text, -1) {
		obj := extractJSONObject(text, loc[1]-1)
		if obj == "" {
			continue
		}
		var user map[string]any
		if json.Unmarshal([]byte(obj), &user) != nil {
			continue
		}
		if user["kind"] == "user" {
			if claims := asList(user["claims"]); len(claims) > 0 {
				return map[string]any{"kind": "user", "identifier": strField(user, "identifier"), "claims": claims}
			}
		}
	}
	return nil
}

// ---------------- CAA funnel ----------------

func (r *Registrar) caaEvent(reg *RegistrationState, table, eventName, category, flow, step string, extra map[string]any) map[string]any {
	e := map[string]any{
		"table": table, "event_name": eventName, "event_category": category, "event_flow": flow,
		"event_step": step, "waterfall_id": reg.WaterfallID, "client_time_ms": time.Now().UnixMilli(),
	}
	for k, v := range extra {
		e[k] = v
	}
	return e
}

func (r *Registrar) sendCAA(ctx context.Context, reg *RegistrationState, events []map[string]any, log func(string)) {
	if !r.cfg.CaaEnabled || len(events) == 0 {
		return
	}
	body, _ := json.Marshal(map[string]any{"events": events})
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/caa-events", "caa", body, nil)
	if err != nil {
		log("caa-events 上报失败: " + err.Error())
		return
	}
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		log(fmt.Sprintf("caa-events 返回 HTTP %d: %s", resp.StatusCode, truncate(string(data), 120)))
	}
}

func (r *Registrar) caaPageShown(ctx context.Context, reg *RegistrationState, log func(string)) {
	r.sendCAA(ctx, reg, []map[string]any{r.caaEvent(reg, caaLoginTable, "contactpoint_page_shown", "contactpoint_page_interaction", "login_manual", "contactpoint", map[string]any{
		"extra_client_data": map[string]any{"is_native": "1"},
	})}, log)
}

func (r *Registrar) caaFocus(ctx context.Context, reg *RegistrationState, log func(string)) {
	r.sendCAA(ctx, reg, []map[string]any{r.caaEvent(reg, caaLoginTable, "contactpoint_focus", "contactpoint_page_interaction", "login_manual", "contactpoint", map[string]any{
		"extra_client_data": map[string]any{"is_native": "1"},
	})}, log)
}

func (r *Registrar) caaContinueClicked(ctx context.Context, reg *RegistrationState, log func(string)) {
	r.sendCAA(ctx, reg, []map[string]any{r.caaEvent(reg, caaLoginTable, "contactpoint_continue_clicked", "contactpoint_page_interaction", "login_manual", "contactpoint", map[string]any{
		"contact_point_type": "EMAIL_ADDRESS", "extra_client_data": map[string]any{"is_native": "1"},
	})}, log)
}

func (r *Registrar) caaRegistrationStart(ctx context.Context, reg *RegistrationState, log func(string)) {
	r.sendCAA(ctx, reg, []map[string]any{
		r.caaEvent(reg, caaLoginTable, "password_saving_start", "impression", "ntm", "otp", map[string]any{
			"extra_client_data": map[string]any{"is_native": "1", "is_checked": "1"},
		}),
		r.caaEvent(reg, caaAcqTable, "registration_flow_state", "registration_funnel", "ntm", "contactpoint", map[string]any{
			"state": "registration_start", "entry_point": "login_home", "contact_point_type": "EMAIL_ADDRESS",
			"extra_client_data": map[string]any{"is_native": "1", "flow_source": "server"},
		}),
		r.caaEvent(reg, caaAcqTable, "confirmation_flow_state", "confirmation_funnel", "ntm", "confirmation", map[string]any{
			"state": "confirmation_start", "entry_point": "login_home", "contact_point_type": "EMAIL_ADDRESS",
			"extra_client_data": map[string]any{"is_native": "1", "flow_source": "server"},
		}),
	}, log)
}

func (r *Registrar) caaOTPTyped(ctx context.Context, reg *RegistrationState, log func(string)) {
	r.sendCAA(ctx, reg, []map[string]any{r.caaEvent(reg, caaAcqTable, "confirmation_flow_state", "confirmation_funnel", "ntm", "confirmation", map[string]any{
		"state": "confirmation_next", "entry_point": "login_home", "contact_point_type": "EMAIL_ADDRESS",
		"extra_client_data": map[string]any{"is_native": "1", "flow_source": "server"},
	})}, log)
}

func (r *Registrar) caaOTPSuccess(ctx context.Context, reg *RegistrationState, log func(string)) {
	r.sendCAA(ctx, reg, []map[string]any{r.caaEvent(reg, caaAcqTable, "confirmation_flow_state", "confirmation_funnel", "ntm", "confirmation", map[string]any{
		"state": "confirmation_success", "entry_point": "login_home", "contact_point_type": "EMAIL_ADDRESS",
		"extra_client_data": map[string]any{"is_native": "1", "flow_source": "server"},
	})}, log)
}

func (r *Registrar) caaBirthdayStart(ctx context.Context, reg *RegistrationState, log func(string)) {
	r.sendCAA(ctx, reg, []map[string]any{r.caaEvent(reg, caaAcqTable, "registration_flow_state", "registration_funnel", "ntm", "birthday", map[string]any{
		"state": "birthday_start", "entry_point": "login_home", "extra_client_data": map[string]any{"is_native": "1"},
	})}, log)
}

func (r *Registrar) caaBirthdayNext(ctx context.Context, reg *RegistrationState, log func(string)) {
	r.sendCAA(ctx, reg, []map[string]any{
		r.caaEvent(reg, caaAcqTable, "registration_flow_state", "registration_funnel", "ntm", "birthday", map[string]any{
			"state": "birthday_next", "entry_point": "login_home", "extra_client_data": map[string]any{"is_native": "1"},
		}),
		r.caaEvent(reg, caaAcqTable, "registration_flow_state", "registration_funnel", "ntm", "account_creation", map[string]any{
			"state": "create_attempt", "entry_point": "login_home", "contact_point_type": "EMAIL_ADDRESS",
			"extra_client_data": map[string]any{"is_native": "1"},
		}),
	}, log)
}

func (r *Registrar) caaCreateSuccess(ctx context.Context, reg *RegistrationState, userID string, log func(string)) {
	r.sendCAA(ctx, reg, []map[string]any{r.caaEvent(reg, caaAcqTable, "registration_flow_state", "registration_funnel", "ntm", "account_creation", map[string]any{
		"state": "create_success", "entry_point": "login_home", "contact_point_type": "EMAIL_ADDRESS",
		"created_user_id": userID, "extra_client_data": map[string]any{"is_native": "1"},
	})}, log)
}

func (r *Registrar) caaLoginSuccess(ctx context.Context, reg *RegistrationState, userID string, log func(string)) {
	r.sendCAA(ctx, reg, []map[string]any{
		r.caaEvent(reg, caaLoginTable, "login_success", "login_success", "ntm", "tos", map[string]any{
			"extra_client_data":    map[string]any{"is_native": "1", "login_source": "Registration", "login_credential_type": "new_account", "is_2fa": "false"},
			"logged_in_identifier": userID,
		}),
		r.caaEvent(reg, caaLoginTable, "password_saving_opt_in", "interaction", "ntm", "otp", map[string]any{
			"extra_client_data": map[string]any{"is_native": "1"},
		}),
	}, log)
}

// ---------------- Falco behavior/performance ----------------

func falcoLocale(reg *RegistrationState) string {
	if reg != nil && strings.TrimSpace(reg.Lang) != "" {
		return strings.TrimSpace(reg.Lang)
	}
	return "en-SG"
}

func (r *Registrar) falcoEvent(reg *RegistrationState, eventName, uri, actionType, actionTarget, traceReferrer string, meta map[string]any, referrer string) map[string]any {
	if meta == nil {
		meta = map[string]any{"surface": "onboarding"}
	}
	metaJSON, _ := json.Marshal(meta)
	payload := map[string]any{
		"metadata": string(metaJSON), "referrer": referrer, "session_id": uuid.NewString(), "uri": uri,
		"action_target": actionTarget, "action_type": actionType, "event_name": eventName,
		"trace_policy_referrer": traceReferrer, "device_locale": falcoLocale(reg), "client_timezone": "America/Los_Angeles",
	}
	raw, _ := json.Marshal(payload)
	return map[string]any{"event": eventName, "timeInMs": time.Now().UnixMilli(), "payload": string(raw), "rate": 1}
}

func (r *Registrar) falcoPerfEvent(reg *RegistrationState, uri string) map[string]any {
	now := time.Now().UnixMilli()
	dur := 1200 + rand.IntN(8000)
	points := []map[string]any{
		{"name": "traceStart", "timeSinceStart": 0},
		{"name": "Render_root", "timeSinceStart": dur / 8},
		{"name": "Mount_root", "timeSinceStart": dur / 4},
		{"name": "hatch_shell_mounted", "timeSinceStart": dur / 3},
		{"name": "hatch_gateway_connected", "timeSinceStart": dur / 2},
		{"name": "hatch_initial_content_settled", "timeSinceStart": dur * 3 / 4},
		{"name": "FCP", "timeSinceStart": dur / 5},
		{"name": "LCP", "timeSinceStart": dur * 4 / 5},
		{"name": "visuallyComplete", "timeSinceStart": dur * 9 / 10},
	}
	ann := map[string]any{
		"tracePolicy": "hatch.chat", "traceType": "INITIAL_LOAD", "uri": uri, "join_id": uuid.NewString(),
		"qpl_join__source_clock": "unreliable", "qpl__source": "client_js", "interactionId": uuid.NewString(),
		"interactionClass": "responsive", "httpProtocol": "h2", "navigationType": "navigate",
		"page_load_id": uuid.NewString(), "boot_last_loading_state": "status_avatar",
		"boot_critical_js_cutoff_source": "shell_mounted", "boot_navigation_type": "navigate",
		"boot_navigation_protocol": "h2", "boot_navigation_transfer_source": "network",
		"boot_history_outcome": "ready", "boot_approval_safety_outcome": "ready",
		"boot_thread_classification_outcome": "ready", "boot_composer_gate_outcome": "ready",
		"boot_composer_gate_failure_source": "none", "boot_initial_content_source": "fresh",
		"boot_primary_content_outcome": "content", "boot_vc_content_source": "fresh",
		"boot_rpc_onboarding_outcome": "success", "boot_rpc_chat_history_outcome": "success",
		"boot_route_chunk_detail": "hatch", "boot_route_chunk_outcome": "success",
		"boot_vm_state": "UNKNOWN", "boot_vm_state_source": "live", "effective_connection_type": "4g",
		"emit_reason": "composer", "session_id": uuid.NewString(), "vm_id": uuid.NewString(),
		"vm_hostname": uuid.NewString() + ".metaaivm.com", "trace_policy": "hatch.chat",
		"web_client_provenance": "standalone_browser",
	}
	annInt := map[string]any{
		"numReactCommit": 0, "navSequence": 1, "endedByHeroComplete": 1, "startTimestamp": 0,
		"revisit": 0, "hidden": 0, "navStartOffset": 0, "redirectCount": 0,
		"documentDOMElementCount": 300 + rand.IntN(800), "mutationRootCount": 1 + rand.IntN(3),
		"mutatedElementCount": 10 + rand.IntN(80), "visualChangeRecordCount": 10 + rand.IntN(80),
		"paintedElementCount": 20 + rand.IntN(60), "height": 868, "width": 915,
		"scrollY": 0, "finalScrollY": 0, "initialScrollY": 0,
		"js_totalCount": 160 + rand.IntN(80), "js_cacheCount": 120 + rand.IntN(60),
		"js_cacheRate": 80 + rand.IntN(20), "js_transferSize": 60000 + rand.IntN(300000),
		"js_encodedBodySize": 2500000 + rand.IntN(3000000), "js_decodedBodySize": 8000000 + rand.IntN(5000000),
		"boot_longtask_count": rand.IntN(4), "boot_longtask_total_ms": rand.IntN(300),
		"boot_longtask_max_ms": rand.IntN(180), "boot_loaf_count": rand.IntN(4),
		"boot_loaf_total_ms": rand.IntN(300), "boot_loaf_max_ms": rand.IntN(180),
		"fcp_ms": dur / 5, "dom_interactive_ms": dur / 3, "dom_content_loaded_ms": dur / 3,
		"load_event_ms": dur / 3, "hardware_concurrency": 8 + rand.IntN(5)*2,
		"page_load_ts": now - int64(dur), "web_client_provenance_version": 1,
	}
	payload := map[string]any{
		"marker_id": 607390249, "action_id": 2, "sample_rate": 1, "duration_ns": int64(dur) * 1e6,
		"annotations": ann, "annotations_int": annInt,
		"annotations_double": map[string]any{"devicePixelRatio": 2, "CLS": 0.01, "device_memory": 16},
		"annotations_bool":   map[string]any{"save_data": false, "is_cvm": false},
		"points":             points, "quicklog_module": "HatchQuickLogModule", "quicklog_event": "INITIAL_LOAD",
		"quicklog_action": "SUCCESS", "instance_id": 1,
	}
	raw, _ := json.Marshal(payload)
	return map[string]any{"event": "perf", "timeInMs": now, "payload": string(raw), "rate": 1}
}

func (r *Registrar) sendFalco(ctx context.Context, reg *RegistrationState, events []map[string]any, log func(string)) {
	if !r.cfg.FalcoEnabled || len(events) == 0 {
		return
	}
	user := reg.FalcoUser
	if user == nil {
		user = map[string]any{"kind": "loggedOut"}
	}
	body, _ := json.Marshal(map[string]any{
		"sessionId": uuid.NewString(), "user": user, "machineId": "not_set", "events": events,
	})
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/falco", "json", body, map[string]string{"Referer": r.siteURL + "/"})
	if err != nil {
		log("falco 上报失败: " + err.Error())
		return
	}
	if resp.StatusCode != http.StatusOK {
		log(fmt.Sprintf("falco 返回 HTTP %d: %s", resp.StatusCode, truncate(string(data), 120)))
	}
}

func (r *Registrar) sendRegistrationTelemetry(ctx context.Context, reg *RegistrationState, log func(string)) {
	if !r.cfg.FalcoEnabled {
		return
	}
	events := []map[string]any{
		r.falcoPerfEvent(reg, r.siteURL+"/"),
		r.falcoEvent(reg, "hatch_web_interaction", r.siteURL+"/", "click", "activation_continue", "", map[string]any{"surface": "onboarding", "vm_type": "standard"}, r.siteURL+"/access/disclosure"),
	}
	r.sendFalco(ctx, reg, events, log)
}
