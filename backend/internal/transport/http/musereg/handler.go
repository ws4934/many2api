package musereg

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	museregapp "github.com/chenyme/grok2api/backend/internal/application/musereg"
	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
	"github.com/chenyme/grok2api/backend/internal/shared/response"
	"github.com/chenyme/grok2api/backend/internal/transport/http/middleware"
)

type Handler struct {
	service *museregapp.Service
}

func NewHandler(service *museregapp.Service) *Handler {
	return &Handler{service: service}
}

func (h *Handler) Register(router *gin.RouterGroup) {
	noStore := func(c *gin.Context) { c.Header("Cache-Control", "private, no-store") }
	group := router.Group("/muse/registrations", noStore)
	group.GET("/records", middleware.WithAdminID(h.records))
	group.GET("/records/:recordId", middleware.WithAdminID(h.record))
	group.DELETE("/records/finished", middleware.WithAdminID(h.clearFinished))
	group.GET("/stats", middleware.WithAdminID(h.statistics))
	group.GET("/recent", middleware.WithAdminID(h.recent))
	group.GET("/options", middleware.WithAdminID(h.options))
	group.GET("/omnimail-domains", middleware.WithAdminID(h.omniMailDomains))
	group.POST("", middleware.WithAdminID(h.start))
	group.POST("/rebind", middleware.WithAdminID(h.startRebind))
	group.GET("/:id", middleware.WithAdminID(h.get))
	group.POST("/:id/otp", middleware.WithAdminID(h.submitOTP))
	group.POST("/:id/select-account", middleware.WithAdminID(h.selectAccount))
	group.POST("/:id/login", middleware.WithAdminID(h.continueLogin))
	group.POST("/:id/resend", middleware.WithAdminID(h.resend))
	group.DELETE("/:id", middleware.WithAdminID(h.cancel))

	loginGroup := router.Group("/muse/logins", noStore)
	loginGroup.POST("", middleware.WithAdminID(h.startLogin))
	loginGroup.GET("/:id", middleware.WithAdminID(h.get))
	loginGroup.POST("/:id/otp", middleware.WithAdminID(h.submitOTP))
	loginGroup.POST("/:id/select-account", middleware.WithAdminID(h.selectAccount))
	loginGroup.POST("/:id/resend", middleware.WithAdminID(h.resend))
	loginGroup.DELETE("/:id", middleware.WithAdminID(h.cancel))

	accountGroup := router.Group("/muse/accounts", noStore)
	accountGroup.GET("/:id/binding", middleware.WithAdminID(h.checkBinding))
	accountGroup.POST("/:id/binding/sync", middleware.WithAdminID(h.syncBinding))
	accountGroup.GET("/:id/invite", middleware.WithAdminID(h.accountInvite))
	accountGroup.POST("/:id/invite/redeem", middleware.WithAdminID(h.accountRedeemInvite))

	batchGroup := router.Group("/muse/batches", noStore)
	batchGroup.POST("", middleware.WithAdminID(h.startBatch))
	batchGroup.GET("/:id", middleware.WithAdminID(h.getBatch))
	batchGroup.DELETE("/:id", middleware.WithAdminID(h.cancelBatch))

	poolGroup := router.Group("/muse/email-pool", noStore)
	poolGroup.GET("", middleware.WithAdminID(h.listEmailPool))
	poolGroup.GET("/available", middleware.WithAdminID(h.availableAddresses))
	poolGroup.POST("", middleware.WithAdminID(h.importEmailPool))
	poolGroup.GET("/icloud", middleware.WithAdminID(h.iCloudAliasCounts))
	poolGroup.POST("/icloud/sync", middleware.WithAdminID(h.syncICloudAliases))
	poolGroup.PUT("/:id/disabled", middleware.WithAdminID(h.setDisabled))
	poolGroup.POST("/:id/release", middleware.WithAdminID(h.releaseEmailPool))
	poolGroup.DELETE("/:id", middleware.WithAdminID(h.deleteEmailPool))
	poolGroup.POST("/oauth/gmail/start", middleware.WithAdminID(h.startGmailOAuth))
	poolGroup.POST("/oauth/gmail/complete", middleware.WithAdminID(h.completeGmailOAuth))
}

// RegisterOAuthCallback exposes the Google OAuth callback without admin auth;
// the signed-in administrator is bound by the one-time OAuth state.
func (h *Handler) RegisterOAuthCallback(router *gin.RouterGroup) {
	router.GET("/muse/email-pool/oauth/gmail/callback", h.gmailOAuthCallback)
}

func (h *Handler) writeSession(c *gin.Context, status int, view museregapp.SessionView, err error) {
	if err == nil {
		response.Success(c, status, view)
		return
	}
	var input museregapp.InputError
	var startErr *museregapp.StartFailure
	switch {
	case errors.As(err, &startErr):
		response.ErrorWithDetails(c, http.StatusBadGateway, "museRegistrationStartFailed", startErr.DisplayMessage(), startErr.Details())
	case errors.Is(err, museregapp.ErrStartPending):
		response.Error(c, http.StatusConflict, "museStartPending", museregapp.ErrStartPending.Error())
	case errors.Is(err, museregapp.ErrStartConflict):
		response.Error(c, http.StatusConflict, "museStartConflict", museregapp.ErrStartConflict.Error())
	case errors.Is(err, museregapp.ErrTaskProxy):
		response.Error(c, http.StatusBadGateway, "museProxyFailed", museregapp.ErrTaskProxy.Message)
	case errors.Is(err, museregapp.ErrNewSessionStorage):
		response.Error(c, http.StatusInternalServerError, "museNewSessionStorage", museregapp.ErrNewSessionStorage.Error())
	case errors.Is(err, museregapp.ErrSessionStorage):
		response.Error(c, http.StatusInternalServerError, "museSessionStorage", museregapp.ErrSessionStorage.Error())
	case errors.Is(err, museregapp.ErrSessionNotFound):
		response.Error(c, http.StatusNotFound, "museRegistrationNotFound", "Muse 注册会话不存在或已过期")
	case errors.Is(err, museregapp.ErrSessionForbidden):
		response.Error(c, http.StatusForbidden, "museRegistrationForbidden", "无权访问该注册会话")
	case errors.Is(err, museregapp.ErrSessionDone):
		response.Error(c, http.StatusConflict, "museRegistrationDone", "Muse 注册会话已结束")
	case errors.As(err, &input):
		response.Error(c, http.StatusBadRequest, "museRegistrationInvalid", input.Error())
	default:
		response.Error(c, http.StatusBadGateway, "museRegistrationFailed", "未能确认操作结果，请核对邮箱和账号状态")
	}
}

func (h *Handler) options(c *gin.Context, _ uint64) {
	response.Success(c, http.StatusOK, h.service.Options())
}

func (h *Handler) omniMailDomains(c *gin.Context, _ uint64) {
	var route struct {
		ProxyProfileID uint64 `form:"proxyProfileId"`
		AccountID      uint64 `form:"accountId"`
		EgressNodeID   uint64 `form:"egressNodeId"`
	}
	if err := c.ShouldBindQuery(&route); err != nil {
		response.Error(c, 400, "invalidRequest", "出口参数无效")
		return
	}
	options, err := h.service.OmniMailDomainsFor(c.Request.Context(), route.ProxyProfileID, route.AccountID, route.EgressNodeID)
	if err != nil {
		writeOmniMailError(c, err, "omniMailDomainsFailed", "无法读取 OmniMail 域名，请检查连接和凭据")
		return
	}
	response.Success(c, http.StatusOK, options)
}

// Upstream authorization errors must not trigger an admin session refresh.
func writeOmniMailError(c *gin.Context, err error, code, message string) {
	var input museregapp.InputError
	switch {
	case errors.As(err, &input):
		response.Error(c, http.StatusBadRequest, "omniMailNotConfigured", input.Error())
	case errors.Is(err, emailprovider.ErrOmniMailInvalidKey):
		response.Error(c, http.StatusBadGateway, "omniMailInvalidKey", emailprovider.ErrOmniMailInvalidKey.Error())
	case errors.Is(err, emailprovider.ErrOmniMailForbidden):
		response.Error(c, http.StatusBadGateway, "omniMailForbidden", emailprovider.ErrOmniMailForbidden.Error())
	default:
		response.Error(c, http.StatusBadGateway, code, message)
	}
}

func (h *Handler) start(c *gin.Context, adminID uint64) {
	var input museregapp.StartInput
	if err := c.ShouldBindJSON(&input); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
		return
	}
	input.RequestID = c.GetHeader("Idempotency-Key")
	view, err := h.service.Start(c.Request.Context(), adminID, input)
	h.writeSession(c, http.StatusCreated, view, err)
}

func (h *Handler) startRebind(c *gin.Context, adminID uint64) {
	var input museregapp.RebindInput
	if err := c.ShouldBindJSON(&input); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
		return
	}
	input.RequestID = c.GetHeader("Idempotency-Key")
	view, err := h.service.StartRebind(c.Request.Context(), adminID, input)
	h.writeSession(c, http.StatusCreated, view, err)
}

func (h *Handler) startLogin(c *gin.Context, adminID uint64) {
	var input museregapp.LoginInput
	if err := c.ShouldBindJSON(&input); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
		return
	}
	input.RequestID = c.GetHeader("Idempotency-Key")
	view, err := h.service.StartLogin(c.Request.Context(), adminID, input)
	h.writeSession(c, http.StatusCreated, view, err)
}

func parseAccountID(c *gin.Context) (uint64, bool) {
	id, err := strconv.ParseUint(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id == 0 {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "账号 ID 无效")
		return 0, false
	}
	return id, true
}

func (h *Handler) checkBinding(c *gin.Context, _ uint64) {
	id, ok := parseAccountID(c)
	if !ok {
		return
	}
	var route struct {
		Node uint64 `form:"egressNodeId"`
	}
	if err := c.ShouldBindQuery(&route); err != nil {
		response.Error(c, 400, "invalidRequest", "出口节点无效")
		return
	}
	result, err := h.service.CheckBindingOnNode(c.Request.Context(), id, route.Node)
	if err != nil {
		var problem *museregapp.StartFailure
		if errors.As(err, &problem) {
			h.writeSession(c, http.StatusOK, museregapp.SessionView{}, problem)
			return
		}
		response.Error(c, http.StatusBadGateway, "museBindingUnavailable", "未能确认完整绑定信息，未修改账号或邮箱池")
		return
	}
	response.Success(c, http.StatusOK, result)
}

func (h *Handler) syncBinding(c *gin.Context, _ uint64) {
	id, ok := parseAccountID(c)
	if !ok {
		return
	}
	var req struct {
		LocalEmail   string `json:"localEmail"`
		EgressNodeID uint64 `json:"egressNodeId"`
		NewEmail     string `json:"newEmail"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, 400, "invalidRequest", "请指定要同步的邮箱")
		return
	}
	result, err := h.service.SyncBindingOnNode(c.Request.Context(), id, req.EgressNodeID, req.LocalEmail, req.NewEmail)
	if err != nil {
		h.writeSession(c, 400, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, http.StatusOK, result)
}

func (h *Handler) accountInvite(c *gin.Context, _ uint64) {
	accountID, ok := parseAccountID(c)
	if !ok {
		return
	}
	view, err := h.service.AccountInvite(c.Request.Context(), accountID)
	if err != nil {
		h.writeSession(c, http.StatusOK, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, http.StatusOK, view)
}

func (h *Handler) accountRedeemInvite(c *gin.Context, _ uint64) {
	accountID, ok := parseAccountID(c)
	if !ok {
		return
	}
	var request struct {
		Codes []string `json:"codes"`
		Code  string   `json:"code"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
		return
	}
	codes := append([]string(nil), request.Codes...)
	if strings.TrimSpace(request.Code) != "" {
		codes = append(codes, request.Code)
	}
	view, err := h.service.AccountRedeemInvites(c.Request.Context(), accountID, codes)
	if err != nil {
		h.writeSession(c, http.StatusOK, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, http.StatusOK, view)
}

func (h *Handler) startBatch(c *gin.Context, adminID uint64) {
	var input museregapp.BatchInput
	if err := c.ShouldBindJSON(&input); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
		return
	}
	input.RequestID = c.GetHeader("Idempotency-Key")
	view, err := h.service.StartBatch(c.Request.Context(), adminID, input)
	if err != nil {
		h.writeSession(c, http.StatusOK, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, http.StatusCreated, view)
}

func (h *Handler) getBatch(c *gin.Context, adminID uint64) {
	view, err := h.service.GetBatch(c.Request.Context(), adminID, c.Param("id"))
	if err != nil {
		h.writeSession(c, http.StatusOK, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, http.StatusOK, view)
}

func (h *Handler) cancelBatch(c *gin.Context, adminID uint64) {
	view, err := h.service.CancelBatch(c.Request.Context(), adminID, c.Param("id"))
	if err != nil {
		h.writeSession(c, http.StatusOK, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, http.StatusOK, view)
}

func poolPagination(c *gin.Context) (int, int) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, _ := strconv.Atoi(c.DefaultQuery("pageSize", "20"))
	return page, size
}

func poolSelection(c *gin.Context) (uint64, bool) {
	var id uint64
	if raw, present := c.GetQuery("id"); present {
		var err error
		id, err = strconv.ParseUint(raw, 10, 64)
		if err != nil || id == 0 {
			response.Error(c, http.StatusBadRequest, "invalidRequest", "邮箱池条目 ID 无效")
			return 0, false
		}
	}
	return id, true
}

func (h *Handler) availableAddresses(c *gin.Context, _ uint64) {
	page, size := poolPagination(c)
	id, ok := poolSelection(c)
	if !ok {
		return
	}
	result, err := h.service.AvailableAddresses(c.Request.Context(), id, c.Query("search"), page, size)
	if err != nil {
		h.writeSession(c, http.StatusOK, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, http.StatusOK, result)
}

func (h *Handler) listEmailPool(c *gin.Context, _ uint64) {
	q := c.Request.URL.Query()
	if q.Has("page") || q.Has("pageSize") || q.Has("search") || q.Has("filter") || q.Has("id") {
		page, size := poolPagination(c)
		id, ok := poolSelection(c)
		if !ok {
			return
		}
		result, err := h.service.EmailPoolPage(c.Request.Context(), c.Query("kind"), c.Query("search"), c.Query("filter"), id, page, size)
		if err != nil {
			h.writeSession(c, http.StatusOK, museregapp.SessionView{}, err)
			return
		}
		response.Success(c, http.StatusOK, result)
		return
	}
	items, err := h.service.ListEmailPool(c.Request.Context(), c.Query("kind"))
	if err != nil {
		h.writeSession(c, http.StatusOK, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) importEmailPool(c *gin.Context, _ uint64) {
	var request struct {
		SummaryOnly bool     `json:"summaryOnly"`
		Lines       []string `json:"lines"`
		Text        string   `json:"text"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
		return
	}
	lines := append([]string(nil), request.Lines...)
	if strings.TrimSpace(request.Text) != "" {
		lines = append(lines, strings.Split(request.Text, "\n")...)
	}
	result, err := h.service.ImportPool(c.Request.Context(), lines, !request.SummaryOnly)
	if err != nil {
		h.writeSession(c, http.StatusOK, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, http.StatusOK, result)
}

func (h *Handler) iCloudAliasCounts(c *gin.Context, _ uint64) {
	counts, err := h.service.ICloudAliasCounts(c.Request.Context())
	if err != nil {
		response.Error(c, http.StatusInternalServerError, "iCloudAliasCountsFailed", "读取 iCloud 地址池失败")
		return
	}
	response.Success(c, http.StatusOK, counts)
}

func (h *Handler) syncICloudAliases(c *gin.Context, _ uint64) {
	result, err := h.service.SyncICloudAliases(c.Request.Context())
	if err != nil {
		writeOmniMailError(c, err, "iCloudAliasSyncFailed", "同步 iCloud 地址失败: "+err.Error())
		return
	}
	response.Success(c, http.StatusOK, result)
}

func (h *Handler) releaseEmailPool(c *gin.Context, _ uint64) {
	id, ok := parseAccountID(c)
	if !ok {
		return
	}
	if err := h.service.ReleaseEmailPoolEntry(c.Request.Context(), id); err != nil {
		h.writeSession(c, http.StatusOK, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, http.StatusOK, map[string]any{"released": true})
}

func (h *Handler) deleteEmailPool(c *gin.Context, _ uint64) {
	id, ok := parseAccountID(c)
	if !ok {
		return
	}
	if err := h.service.DeleteEmailPoolEntry(c.Request.Context(), id); err != nil {
		h.writeSession(c, http.StatusOK, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, http.StatusOK, map[string]any{"deleted": true})
}

func requestCallbackURL(c *gin.Context) string {
	scheme := "http"
	if c.Request.TLS != nil || strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := c.Request.Host
	if forwarded := strings.TrimSpace(c.GetHeader("X-Forwarded-Host")); forwarded != "" {
		host = strings.Split(forwarded, ",")[0]
	}
	return scheme + "://" + strings.TrimSpace(host) + "/api/admin/v1/muse/email-pool/oauth/gmail/callback"
}

func (h *Handler) startGmailOAuth(c *gin.Context, adminID uint64) {
	var request museregapp.GmailOAuthStartInput
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&request); err != nil {
			response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
			return
		}
	}
	authorizeURL, err := h.service.StartGmailOAuth(c.Request.Context(), adminID, request, requestCallbackURL(c))
	if err != nil {
		h.writeSession(c, http.StatusOK, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, http.StatusOK, map[string]any{"authorizeUrl": authorizeURL})
}

func (h *Handler) completeGmailOAuth(c *gin.Context, adminID uint64) {
	var request struct {
		CallbackURL string `json:"callbackUrl" binding:"required,max=16384"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请粘贴完整的 Google 授权回调链接")
		return
	}
	entry, err := h.service.CompleteGmailOAuthURL(c.Request.Context(), adminID, request.CallbackURL)
	if err != nil {
		var input museregapp.InputError
		if errors.As(err, &input) {
			response.Error(c, http.StatusBadRequest, "gmailOAuthInvalid", input.Error())
		} else {
			response.Error(c, http.StatusBadGateway, "gmailOAuthFailed", "未能完成 Gmail 授权，请先检查邮箱池再重新授权")
		}
		return
	}
	response.Success(c, http.StatusOK, entry)
}

func (h *Handler) gmailOAuthCallback(c *gin.Context) {
	_, err := h.service.CompleteGmailOAuth(c.Request.Context(), c.Query("state"), c.Query("code"), c.Query("error"))
	writeOAuthResult(c, err)
}

// This is a public page. Never echo account data, provider responses or
// query parameters, including via the Referer header.
func writeOAuthResult(c *gin.Context, err error) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	if errors.Is(err, museregapp.ErrGmailOAuthPasteRequired) {
		c.String(http.StatusOK, "%s", museregapp.ErrGmailOAuthPasteRequired.Error())
		return
	}
	if err != nil {
		c.String(http.StatusBadRequest, "Gmail 授权失败。请关闭此页面并回到后台重试。")
		return
	}
	c.String(http.StatusOK, "Gmail 授权成功。请关闭此页面并回到后台。")
}

func (h *Handler) get(c *gin.Context, adminID uint64) {
	view, err := h.service.Get(c.Request.Context(), c.Param("id"), adminID)
	h.writeSession(c, http.StatusOK, view, err)
}

// Repeated submissions and resends return the current view; cancellation
// during confirmation stays a conflict.
func (h *Handler) writeOTPResponse(c *gin.Context, view museregapp.SessionView, err error) {
	if errors.Is(err, museregapp.ErrSessionDone) {
		err = nil
	}
	h.writeSession(c, http.StatusOK, view, err)
}

func (h *Handler) submitOTP(c *gin.Context, adminID uint64) {
	var request struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
		return
	}
	view, err := h.service.SubmitOTP(c.Request.Context(), c.Param("id"), adminID, request.Code)
	h.writeOTPResponse(c, view, err)
}

func (h *Handler) selectAccount(c *gin.Context, adminID uint64) {
	var req struct {
		MetaAccountID string `json:"metaAccountId" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请选择 Meta 账号")
		return
	}
	view, err := h.service.SelectAccount(c.Request.Context(), c.Param("id"), adminID, req.MetaAccountID)
	h.writeOTPResponse(c, view, err)
}

func (h *Handler) continueLogin(c *gin.Context, adminID uint64) {
	view, err := h.service.ContinueLogin(c.Request.Context(), c.Param("id"), adminID)
	h.writeOTPResponse(c, view, err)
}

func (h *Handler) resend(c *gin.Context, adminID uint64) {
	view, err := h.service.ResendOTP(c.Request.Context(), c.Param("id"), adminID)
	h.writeOTPResponse(c, view, err)
}

func (h *Handler) cancel(c *gin.Context, adminID uint64) {
	view, err := h.service.Cancel(c.Request.Context(), c.Param("id"), adminID)
	h.writeSession(c, http.StatusOK, view, err)
}

func (h *Handler) setDisabled(c *gin.Context, _ uint64) {
	id, ok := parseAccountID(c)
	if !ok {
		return
	}
	var req struct {
		Disabled *bool `json:"disabled" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, 400, "invalidRequest", "请指定启用状态")
		return
	}
	if err := h.service.SetPoolDisabled(c.Request.Context(), id, *req.Disabled); err != nil {
		h.writeSession(c, 400, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, 200, map[string]bool{"disabled": *req.Disabled})
}

func (h *Handler) recent(c *gin.Context, adminID uint64) {
	items, err := h.service.Recent(c.Request.Context(), adminID)
	if err != nil {
		h.writeSession(c, 500, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) statistics(c *gin.Context, _ uint64) {
	report, err := h.service.RegistrationStats(c.Request.Context())
	if err != nil {
		response.Error(c, http.StatusInternalServerError, "museRegistrationStatsFailed", "无法读取注册统计")
		return
	}
	response.Success(c, http.StatusOK, report)
}

func (h *Handler) records(c *gin.Context, admin uint64) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, _ := strconv.Atoi(c.DefaultQuery("pageSize", "20"))
	list, err := h.service.Records(c.Request.Context(), admin, c.Query("status"), page, size)
	if err != nil {
		h.writeSession(c, 500, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, 200, list)
}

func (h *Handler) record(c *gin.Context, admin uint64) {
	item, err := h.service.Record(c.Request.Context(), admin, c.Param("recordId"))
	if err != nil {
		h.writeSession(c, 500, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, 200, item)
}

func (h *Handler) clearFinished(c *gin.Context, admin uint64) {
	deleted, err := h.service.ClearFinishedRecords(c.Request.Context(), admin)
	if err != nil {
		h.writeSession(c, 500, museregapp.SessionView{}, err)
		return
	}
	response.Success(c, 200, map[string]int64{"deleted": deleted})
}
