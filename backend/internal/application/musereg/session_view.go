package musereg

import (
	"slices"
	"time"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

// Provider diagnostics can contain signed URLs, raw responses and contact
// details. Only local state transitions belong in the admin session history.
func discardProviderLog(string) {}

type sessionEvent struct {
	At     time.Time `json:"at"`
	State  string    `json:"state"`
	Reason string    `json:"reason,omitempty"`
}

var eventLabels = map[string]string{
	"proxy_check":                "正在检测代理出网",
	"proxy_sid_retry":            "已更换 SID，重新检测代理出网",
	"proxy_ready":                "代理出网正常",
	"proxy_unavailable":          "代理出网预检未通过",
	"home_eof_sid_retry":         "Muse 首页连接提前关闭（EOF），已更换 SID",
	"home_sid_retry":             "Muse 首页超时，已更换 SID",
	"home_retry":                 "Muse 首页超时，使用原代理重试",
	"access_unavailable":         "权限页未返回状态，正在核对工作区会话",
	"loading_terms":              "读取当前服务条款",
	"terms_row_v0":               "使用已核对的中文版条款文案（HATCH_ROW_v0）",
	"accepting_terms":            "正在接受服务条款",
	"terms":                      "已确认服务条款",
	"access_rechecked":           "已复核产品访问状态",
	"workspace_initializing":     "正在初始化工作区",
	"workspace_rechecking":       "工作区暂时不可用，正在重新查询分配状态",
	"session_ready":              "已验证工作区会话",
	"waitlist_verification":      "Muse 仍要求额外验证（CCV），未放行",
	"starting":                   "正在准备登录会话和邮箱",
	"sending_otp":                "正在发送验证码",
	"account_not_found":          "已确认此邮箱未注册 Muse 账号",
	"opening_verification":       "加载邮箱验证表单",
	"verifying_target":           "提交新邮箱验证码",
	"checking_target":            "核对新旧邮箱的验证状态",
	"target_verified":            "已确认新邮箱",
	"removing_original":          "请求移除原邮箱",
	"removal_acknowledged":       "账号中心已确认本次移除请求",
	"binding_by_receipt":         "账号中心会话已结束，按已验证的新邮箱和移除回执同步",
	"checking_again":             "等待绑定状态更新，再次读取邮箱列表",
	"binding_review":             "未能确认最终绑定，需核对邮箱",
	"reconciling":                "正在自动核对最终绑定，不会重复换绑",
	"binding_recovered":          "已核对绑定并同步到本地",
	"checking_final":             "复核最终绑定列表",
	"original_removed":           "已确认原邮箱移除",
	"binding_verified":           "已核实邮箱绑定",
	"awaiting_login":             "等待选择登录并检查权限或取消",
	"account_selection_required": "Muse 要求选择账号，原会话已结束",
	"awaiting_account_selection": "验证码已确认，等待选择 Meta 账号",
	"selecting_account":          "正在使用所选 Meta 账号登录",
	"auto_selecting_account":     "验证码已确认，自动使用唯一可用的 Meta 账号登录",
	"login_approved":             "已选择登录并检查权限",
	"manual_required":            "自动收码未完成，等待手动输入",
	"resending":                  "重发验证码",
	"rebind_pending":             "账号已保存，等待换绑",
	"rebind_starting":            "正在发起换绑",
	"awaiting_otp":               "等待验证码",
	"auto_waiting":               "等待验证码",
	"confirming":                 "正在确认",
	"done":                       "会话已完成",
	"waitlist":                   "等待放行，未更新登录凭据",
	"age":                        "需要年龄验证，未更新登录凭据",
	"face":                       "需要人脸验证，未更新登录凭据",
	"checkpoint":                 "需要进一步验证，未更新登录凭据",
	"cancelled":                  "会话已取消",
	"blocked":                    "请求被拒绝",
	"failed":                     "会话失败",
	"muse_resend_failed":         "验证码重发失败",
}

var errorMessages = map[string]string{
	"rebind_account_missing":    "所选 Muse 账号已不存在，请重新选择账号",
	"rebind_no_session":         "账号登录信息不完整，请核对账号状态",
	"rebind_no_email":           "账号缺少当前绑定邮箱",
	"login_no_email":            "账号未保存邮箱，请填写该账号的登录邮箱",
	"rebind_same_email":         "新邮箱不能与原邮箱相同",
	"rebind_target_occupied":    "目标邮箱已占用或停用",
	"rebind_domain_unavailable": emailprovider.ErrDomainUnavailable.Error(),
	"rebind_no_domains":         emailprovider.ErrNoActiveDomains.Error(),
	"rebind_create_mailbox":     "OmniMail 未能创建邮箱，请检查域名状态和邮箱配额",
	"rebind_prepare_mailbox":    "未能初始化换绑邮箱，请检查邮箱配置",
	"rebind_read_mailbox":       "无法读取换绑邮箱的收件箱",

	"muse_register_no_frl":            "Muse 未返回账号登录凭据，未能确认注册结果",
	"muse_missing_frl":                "缺少建立登录会话所需的凭据",
	"muse_bootstrap_failed":           "Muse 登录会话初始化失败",
	"muse_bootstrap_redirect":         "Muse 登录会话跳转地址无效",
	"accountscenter_login_required":   "账号中心要求重新登录。请使用原账号登录并检查权限，再核对邮箱绑定。",
	"accountscenter_callback_failed":  "账号中心登录回调未完成，未读取或修改邮箱绑定。请重新登录该账号后再核对",
	"accountscenter_bootstrap_failed": "账号中心初始化失败，未能读取邮箱绑定",
	"saved_account_unavailable":       "未能唯一匹配已保存账号，请改用邮箱登录",
	"muse_one_tap_missing":            "账号没有免密登录凭据，请用邮箱登录",
	"muse_one_tap_unavailable":        "Muse 不接受免密登录，请用邮箱登录",
	"muse_one_tap_no_session":         "免密登录未返回新的登录会话",
	"muse_one_tap_failed":             "免密登录请求失败",
	"muse_proxy_probe_socks_network":  "SOCKS 代理未能连接预检站点，请检查出口网络",
	"muse_proxy_exit_unknown":         "无法核实代理出口 IP 和国家，已停止请求",
	"muse_proxy_probe_failed":         "代理出网预检失败，请检查所选代理",
	"muse_proxy_probe_timeout":        "代理出网预检超时",
	"muse_proxy_probe_eof":            "代理出网预检时连接提前关闭（EOF）",
	"muse_proxy_probe_reset":          "代理出网预检时连接被重置",
	"muse_proxy_probe_dns_failed":     "代理出网预检时域名解析失败",
	"muse_proxy_probe_tls_failed":     "代理出网预检未通过证书验证，请核对代理配置",
	"muse_proxy_timeout":              "通过所选代理请求 Muse 超时",
	"muse_proxy_dns_failed":           "通过所选代理请求 Muse 时域名解析失败",
	"muse_proxy_tls_failed":           "通过所选代理请求 Muse 时证书验证失败",
	"muse_proxy_refused":              "连接所选代理时被拒绝，请核对代理地址和端口",
	"muse_proxy_unreachable":          "无法连接所选代理，网络或主机不可达",
	"muse_proxy_reset":                "通过代理请求 Muse 时连接被重置或断开",
	"muse_proxy_eof":                  "通过代理请求 Muse 时连接提前关闭，未收到完整响应（EOF）",
	"muse_proxy_tls_protocol":         "代理链路的 TLS 握手异常，请核对代理协议和端口",
	"muse_proxy_socks_auth":           "SOCKS5 代理认证失败，请核对代理用户名和密码",
	"muse_proxy_socks_method":         "SOCKS5 代理不接受当前认证方式",
	"muse_proxy_socks_protocol":       "代理未返回有效的 SOCKS5 握手响应，请核对协议和端口",
	"muse_proxy_socks_failed":         "SOCKS 代理未能建立到目标站点的连接",
	"start_failed":                    "无法启动注册会话，请先核对邮箱和账号状态",
	"muse_home_failed":                "无法打开 Muse 首页",
	"muse_redirect_missing":           "页面要求跳转，但未返回目标地址",
	"muse_redirect_invalid":           "页面返回的跳转地址无效",
	"muse_redirect_external":          "跳转地址超出允许的站点范围，已停止访问",
	"muse_redirect_unsafe":            "跳转目标必须是公网 HTTPS 地址（端口 443）",
	"muse_redirect_nonpublic":         "本机 DNS 未给跳转域名返回可用的公网地址",
	"muse_redirect_loop":              "页面出现循环跳转，已停止访问",
	"muse_redirect_limit":             "页面跳转超过次数上限，已停止访问",
	"muse_restart_failed":             "Muse 未能建立注册会话",
	"muse_restart_invalid":            "Muse 返回的注册会话信息不完整",
	"muse_connection_failed":          "连接 Muse 失败，未收到完整响应",
	"muse_connection_timeout":         "连接 Muse 超时，未收到完整响应",
	"muse_dns_failed":                 "连接 Muse 时域名解析失败",
	"muse_tls_failed":                 "连接 Muse 时证书验证失败",
	"muse_mailbox_prepare_failed":     "Gmail 邮箱初始化失败",
	"muse_reservation_failed":         "未能确认邮箱占用状态，注册已停止",
	"muse_new_session_storage":        ErrNewSessionStorage.Error(),
	"accountscenter_rejected":         "账号中心拒绝了请求，已停止操作。请核对邮箱绑定状态。",
	"accountscenter_review_failed":    "账号中心未确认联系方式复核，未发送换绑验证码",
	"accountscenter_list_incomplete":  "账号中心未返回完整的联系方式列表，无法确认绑定状态。",
	"accountscenter_receipt_mismatch": "账号中心回执中的邮箱或请求编号与本次操作不符，未更新本地绑定。请核对绑定邮箱。",
	"accountscenter_incomplete":       "账号中心返回的数据不完整，未释放原邮箱，请核对绑定状态",
	"accountscenter_graphql_failed":   "无法读取账号中心结果，未释放原邮箱，请核对绑定状态",
	"rebind_session_invalid":          "无法确认换绑后的会话，已保留原凭据和邮箱占用，请核对绑定状态",
	interruptedDispatch:               "Muse 已确认发码，但原会话在收码前结束。请重新开始并使用新验证码。",
	"muse_send_otp_failed":            "未能确认验证码已发送，请核对邮箱",
	"muse_account_select_failed":      "Muse 未确认所选账号的登录会话，未保存账号。",
	"muse_account_selection_required": "Muse 要求选择 Meta 账号，但本次会话无法继续。请重新登录并选择账号。",
	"muse_confirm_conflict":           "Muse 返回的登录状态互相冲突，未创建或覆盖账号。",
	"muse_dispatch_rejected":          "Muse 已拒绝发码请求，未发送验证码。",
	"muse_request_blocked":            "Muse 拒绝了本次请求，未创建或更新账号。",
	"muse_confirm_challenge":          "Muse 要求额外验证，请在官网完成验证后重新登录。",
	"muse_confirm_redirect":           "验证码确认返回了跳转，但没有登录会话。请在 Muse 官网检查是否需要额外验证。",
	"muse_confirm_incomplete":         "Muse 未返回登录会话或继续注册的明确状态，未保存账号。",
	"muse_confirm_unexpected":         "验证码确认响应异常，请核对账号状态",
	"muse_confirm_otp_failed":         "未能确认验证码，请核对账号状态",
	"muse_register_completion_failed": "上游未确认账号创建结果，请先核对，不要重复提交",
	"muse_login_access_failed":        "无法确认产品访问权限，已保留原登录凭据",
	"muse_login_session_failed":       "无法验证工作区会话，已保留原登录凭据",
	"mailbox_unavailable":             "无法读取 Gmail 收件箱，邮箱暂时冷却",
	"invalid_credentials":             "邮箱凭据无效，请重新导入",
	"oauth_config":                    "请检查 Gmail 授权应用设置",
	"authorization_failed":            "Gmail 授权已失效，请核对邮箱绑定状态后重新授权",
	"identity_mismatch":               "登录结果与原账号身份不一致，未替换凭据",
	"contact_mismatch":                "未能确认目标邮箱，请检查 Accounts Center 的实际绑定状态",
	"accountscenter_add_failed":       "未能添加新邮箱",
	"accountscenter_verify_failed":    "新邮箱验证失败",
	"accountscenter_delete_failed":    "未能移除原邮箱，请核对绑定状态",
	"already_registered":              "邮箱已有 Muse 账号，已停止注册。可在邮箱池中登录复查",
	"followup_failed":                 "账号已保存，自动换绑未完成，请核对邮箱后单独换绑",
	"session_expired":                 "会话已过期，未重新发码或提交，请重新开始。",
	"interrupted":                     "操作被中断，结果尚未确认，请先核对账号和邮箱状态",
	"pool_conflict":                   "邮箱占用已变化，请核对实际绑定状态",

	ErrTaskProxy.Code:            ErrTaskProxy.Message,
	"otp_invalid":                "验证码无效或已过期",
	"otp_timeout":                "等待验证码超时",
	"geo_blocked":                "账号未通过地区或年龄验证",
	"registration_blocked":       "Muse 拒绝了注册请求",
	"invalid_request":            "账号资料未通过验证",
	"account_state_failed":       "账号状态已变更或无法读取，请核对账号信息",
	"account_save_failed":        "本地账号保存失败，请先核对账号状态，不要重复提交",
	"muse_resend_failed":         "未能确认验证码是否重发，请先核对邮箱",
	"muse_registration_failed":   "未能完成注册，请先核对账号状态",
	"muse_disclosure_http":       "读取 Muse 服务条款失败，未提交确认",
	"muse_disclosure_redirect":   "Muse 跳转到了其他页面，未提交条款。请查看原始响应中的页面路径",
	"muse_disclosure_missing":    "未能从 Muse 页面确认条款内容和版本，未提交确认",
	"muse_accept_tos_failed":     "Muse 未确认接受条款，已停止初始化",
	"muse_access_failed":         "无法确认产品访问状态，未保存账号或换绑邮箱",
	"muse_workspace_retryable":   "Muse 工作区暂时不可用，请稍后登录复查。未更新账号凭据。",
	"muse_workspace_missing":     "Muse 尚未分配工作区，请在官网核对首次设置是否已完成。",
	"muse_workspace_unavailable": "Muse 明确返回工作区不可用，已停止自动重试。",
	"muse_session_failed":        "未能验证工作区会话，未保存账号或换绑邮箱",
	"followup_unverified":        "未确认账号已开通，已停止自动换绑",
	"muse_invite_unavailable":    "无法确认邀请状态，请核对账号状态",
	"muse_rebind_failed":         "未能确认换绑结果，请先核对账号的绑定邮箱",
	"account_not_found":          "该邮箱尚未注册 Muse 账号，请使用注册功能",
	"muse_login_failed":          "重新登录失败，请先核对账号状态",
	"muse_login_no_frl":          "登录响应缺少会话信息，请重试或重新导入账号",
}

// Apply the same allowlist on read (including old encrypted records) and
// before storage. No partial result is exposed if the account write failed.
func (p *sessionPayload) stripPrivateData() {
	if !p.ManualFallback || manualReasons[p.ManualReason] == "" {
		p.ManualReason = ""
	}
	known := knownFailure(p.ErrorCode)
	accessReceipt := false
	if p.Status == "done" && (p.Kind == "login" || p.Kind == "register") && p.Upstream.HTTPStatus() == 200 {
		switch p.Upstream.Source {
		case "GET /access", "GET /", "GET /access/disclosure", "GET /access/terms", "GET /access/verification", "GET /access/waitlist":
			accessReceipt = true
		case "GET /api/session":
			accessReceipt = p.Result != nil && p.AccountID != 0
		}
	}
	if p.Status == "cancelled" || (!accessReceipt && (p.Status == "done" || (!known && p.Status != "awaiting_account_selection"))) {
		p.Upstream = nil
	} else {
		p.Upstream = p.Upstream.Safe()
		p.Upstream.RecoverVerification(p.ErrorCode)
	}
	if p.Status == "cancelled" || p.Status == "done" {
		p.ErrorCode = ""
	} else if !known && (p.ErrorCode != "" || p.Status == "failed" || p.Status == "blocked") {
		p.ErrorCode = "muse_registration_failed"
		switch p.Kind {
		case "rebind":
			p.ErrorCode = "muse_rebind_failed"
		case "login":
			p.ErrorCode = "muse_login_failed"
		}
	}
	if !terminal(p.Status) {
		p.Result, p.RebindResult = nil, nil
		return
	}

	summary := sessionPayload{
		revision: p.revision, Binding: p.Binding, Startup: p.Startup, RegistrationResult: p.RegistrationResult,
		Kind: p.Kind, Status: p.Status, AccountID: p.AccountID, EmailProvider: p.EmailProvider,
		Reg:       &museregister.RegistrationState{Email: p.Reg.Email},
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt, Events: p.Events, ErrorCode: p.ErrorCode, Upstream: p.Upstream,
	}
	if p.Status == "done" {
		summary.Result = p.Result
		summary.NextSessionID = p.NextSessionID
		if summary.Result == nil && p.RebindResult != nil {
			summary.Result = p.RebindResult
			summary.Result.Email = p.RebindResult.BoundEmail
		}
		if summary.Result != nil {
			summary.Result.AccountID = p.AccountID
			summary.Result.AccountCreated = p.AccountCreated || summary.Result.AccountCreated
		}
	}
	*p = summary
}

func (p *sessionPayload) recordEvent() {
	state := p.Status
	if state == "confirming" && p.Reg != nil && len(p.Reg.MetaAccounts) != 0 {
		state = "selecting_account"
	}
	// Timing snapshots are not new starts.
	if state == "starting" && p.Startup != nil && len(p.Events) != 0 {
		return
	}
	if state == "starting" && p.Kind == "rebind" {
		state = "rebind_starting"
	}
	if (state == "done" || state == "blocked") && p.RegistrationResult != "" && p.RegistrationResult != "success" {
		state = p.RegistrationResult
	}
	if state == "awaiting_otp" && p.ManualFallback {
		state = "manual_required"
	}
	if p.ErrorCode == "muse_resend_failed" {
		state = p.ErrorCode
	}
	if eventLabels[state] == "" || (len(p.Events) > 0 && p.Events[len(p.Events)-1].State == state) {
		return
	}
	event := sessionEvent{At: p.UpdatedAt, State: state}
	if state == "manual_required" {
		event.Reason = p.ManualReason
	}
	p.Events = append(p.Events, event)
	if len(p.Events) > 200 {
		p.Events = p.Events[len(p.Events)-200:]
	}
}

// A lost confirmation response or an uncommitted local save needs a read-only check.
func (p *sessionPayload) bindingReview() bool {
	if p.Kind != "rebind" || (p.Status != "failed" && p.Status != "blocked") {
		return false
	}
	for i := len(p.Events) - 1; i >= 0; i-- {
		switch p.Events[i].State {
		case "reconciling":
			return true
		case "confirming":
			return p.ErrorCode == "interrupted"
		case "binding_verified":
			return p.ErrorCode == "account_save_failed"
		case "checking_final":
			return true
		}
	}
	return false
}

func (s *Service) view(session accountdomain.AuthSession, p *sessionPayload) SessionView {
	bindingReview := p.bindingReview()
	reply := p.Upstream.Safe()
	reply.RecoverVerification(p.ErrorCode)
	code := receiptCode(p.ErrorCode, reply)
	status, result := p.Status, p.RegistrationResult
	if code == "muse_confirm_challenge" && p.ErrorCode != code && p.Status == "failed" {
		status, result = failureDecision(code)
	}
	if status == "reconciling" {
		code = ""
	}
	if code == "muse_account_selection_required" {
		status = "blocked"
	}
	logs := make([]string, 0, len(p.Events))
	for _, event := range p.Events {
		state := event.State
		if (state == "failed" || state == "blocked") && code == "muse_account_selection_required" {
			state = "account_selection_required"
		}
		if state == "failed" && bindingReview {
			state = "binding_review"
		}
		if state == "failed" && p.ErrorCode == "account_not_found" {
			state = "account_not_found"
		}
		if label := eventLabels[state]; label != "" {
			if (state == "checkpoint" || state == "failed" || state == "blocked") && code == "muse_confirm_challenge" && reply != nil && reply.Verification.Kind == "web" {
				label = "需要在 Meta 完成网页安全验证"
			} else if state == "checkpoint" && reply != nil && reply.Verification.Kind == "ccv" {
				label = "需要 CCV 验证，未更新登录凭据"
			}
			if state == "proxy_unavailable" {
				if reason := failureMessage(event.Reason, 0); reason != "" {
					label = reason
				}
			} else if reason := manualReasons[event.Reason]; reason != "" {
				label += "：" + reason
			}
			logs = append(logs, "["+event.At.Format("15:04:05")+"] "+label)
		}
	}
	next := ""
	if p.Status == "done" {
		next = p.NextSessionID
	}
	var startup *StartupTiming
	if p.Startup != nil {
		timing := *p.Startup
		timing.ProxyChecks = slices.Clone(timing.ProxyChecks)
		if code == interruptedDispatch {
			timing.Sent, timing.DispatchPending = true, false
		}
		timing.ObservedAt = s.now().UnixMilli()
		startup = &timing
	}
	var choices []museregister.MetaAccount
	if status == "awaiting_account_selection" {
		choices = p.Reg.MetaAccounts
	}
	verificationKind := ""
	if result == "age" || result == "face" {
		verificationKind = result
	} else if reply != nil {
		verificationKind = reply.Verification.Kind
	}
	message := failureMessageWithUpstream(code, p.Upstream.HTTPStatus(), reply)
	if n := len(p.Events); n >= 2 && maskedSetupReceipt(code, p.Upstream, p.Events[n-2].State, p.Events[n-1].State) {
		message = missingSetupReceipt
	}
	return SessionView{Actions: p.actions(), MetaAccounts: choices, BindingReview: bindingReview, Startup: startup, Upstream: reply, ManualReason: manualReasons[p.ManualReason], ManualFallback: p.ManualFallback && p.Status == "awaiting_otp", RegistrationResult: result, VerificationKind: verificationKind, MailRoute: emailprovider.MailRoute(p.EmailProvider), NextSessionID: next,
		SessionID: session.ID, Kind: p.Kind, AccountID: p.AccountID, State: status, EgressNodeID: p.Reg.EgressNodeID,
		Email: p.Reg.Email, Mailbox: p.Reg.Mailbox, EmailProvider: p.EmailProvider,
		ExpiresAt: session.ExpiresAt, Logs: logs, Result: p.Result,
		ErrorCode: code, ErrorMessage: message,
	}
}
