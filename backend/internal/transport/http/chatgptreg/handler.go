package chatgptreg

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	chatgptregapp "github.com/chenyme/grok2api/backend/internal/application/chatgptreg"
	"github.com/chenyme/grok2api/backend/internal/shared/response"
	"github.com/chenyme/grok2api/backend/internal/transport/http/middleware"
)

type Handler struct {
	service *chatgptregapp.Service
}

func NewHandler(service *chatgptregapp.Service) *Handler {
	return &Handler{service: service}
}

func (h *Handler) Register(router *gin.RouterGroup) {
	noStore := func(c *gin.Context) { c.Header("Cache-Control", "private, no-store") }
	group := router.Group("/chatgpt/registrations", noStore)
	group.GET("/options", middleware.WithAdminID(h.options))
	group.GET("/batches", middleware.WithAdminID(h.listBatches))
	group.POST("/batches", middleware.WithAdminID(h.startBatch))
	group.GET("/batches/:id", middleware.WithAdminID(h.getBatch))
	group.DELETE("/batches/:id", middleware.WithAdminID(h.cancelBatch))
	group.GET("/auto-replenish", middleware.WithAdminID(h.getAutoReplenish))
	group.PUT("/auto-replenish", middleware.WithAdminID(h.updateAutoReplenish))
	group.DELETE("/records/finished", middleware.WithAdminID(h.clearRecords))
	group.GET("", middleware.WithAdminID(h.list))
	group.POST("", middleware.WithAdminID(h.start))
	group.POST("/relogin", middleware.WithAdminID(h.relogin))
	group.GET("/:id", middleware.WithAdminID(h.get))
	group.DELETE("/:id", middleware.WithAdminID(h.cancel))
	group.POST("/:id/otp", middleware.WithAdminID(h.submitOTP))
}

func (h *Handler) options(c *gin.Context, _ uint64) {
	response.Success(c, http.StatusOK, h.service.Options())
}

func (h *Handler) list(c *gin.Context, _ uint64) {
	response.Success(c, http.StatusOK, map[string]any{"items": h.service.List()})
}

func (h *Handler) start(c *gin.Context, adminID uint64) {
	var input chatgptregapp.StartInput
	if err := c.ShouldBindJSON(&input); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
		return
	}
	view, err := h.service.Start(c.Request.Context(), adminID, input)
	if err != nil {
		response.Error(c, http.StatusBadRequest, "chatgptRegistrationStartFailed", err.Error())
		return
	}
	response.Success(c, http.StatusCreated, view)
}

func (h *Handler) get(c *gin.Context, _ uint64) {
	view, err := h.service.Get(c.Param("id"))
	if err != nil {
		if errors.Is(err, chatgptregapp.ErrSessionNotFound) {
			response.Error(c, http.StatusNotFound, "chatgptRegistrationNotFound", "注册任务不存在或已过期")
			return
		}
		response.Error(c, http.StatusInternalServerError, "chatgptRegistrationFailed", "读取注册任务失败")
		return
	}
	response.Success(c, http.StatusOK, view)
}

func (h *Handler) cancel(c *gin.Context, _ uint64) {
	if err := h.service.Cancel(c.Param("id")); err != nil {
		if errors.Is(err, chatgptregapp.ErrSessionNotFound) {
			response.Error(c, http.StatusNotFound, "chatgptRegistrationNotFound", "注册任务不存在或已过期")
			return
		}
		response.Error(c, http.StatusInternalServerError, "chatgptRegistrationCancelFailed", "取消注册任务失败")
		return
	}
	response.Success(c, http.StatusOK, map[string]bool{"cancelled": true})
}

func (h *Handler) submitOTP(c *gin.Context, _ uint64) {
	var input struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&input); err != nil || input.Code == "" {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "验证码不能为空")
		return
	}
	if err := h.service.SubmitOTP(c.Param("id"), input.Code); err != nil {
		response.Error(c, http.StatusBadRequest, "chatgptRegistrationOTPFailed", err.Error())
		return
	}
	response.Success(c, http.StatusOK, map[string]bool{"submitted": true})
}

func (h *Handler) startBatch(c *gin.Context, adminID uint64) {
	var input chatgptregapp.StartInput
	if err := c.ShouldBindJSON(&input); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
		return
	}
	view, err := h.service.StartBatch(c.Request.Context(), adminID, input, false)
	if err != nil {
		response.Error(c, http.StatusBadRequest, "chatgptRegistrationStartFailed", err.Error())
		return
	}
	response.Success(c, http.StatusCreated, view)
}

func (h *Handler) listBatches(c *gin.Context, _ uint64) {
	response.Success(c, http.StatusOK, map[string]any{"items": h.service.ListBatches()})
}

func (h *Handler) getBatch(c *gin.Context, _ uint64) {
	view, err := h.service.GetBatch(c.Param("id"))
	if err != nil {
		if errors.Is(err, chatgptregapp.ErrBatchNotFound) {
			response.Error(c, http.StatusNotFound, "chatgptRegistrationBatchNotFound", "注册批次不存在或已过期")
			return
		}
		response.Error(c, http.StatusInternalServerError, "chatgptRegistrationBatchFailed", "读取注册批次失败")
		return
	}
	response.Success(c, http.StatusOK, view)
}

func (h *Handler) cancelBatch(c *gin.Context, _ uint64) {
	if err := h.service.CancelBatch(c.Param("id")); err != nil {
		if errors.Is(err, chatgptregapp.ErrBatchNotFound) {
			response.Error(c, http.StatusNotFound, "chatgptRegistrationBatchNotFound", "注册批次不存在或已过期")
			return
		}
		response.Error(c, http.StatusInternalServerError, "chatgptRegistrationBatchCancelFailed", "取消注册批次失败")
		return
	}
	response.Success(c, http.StatusOK, map[string]bool{"cancelled": true})
}

func (h *Handler) getAutoReplenish(c *gin.Context, _ uint64) {
	status, err := h.service.AutoReplenishState(c.Request.Context())
	if err != nil {
		response.Error(c, http.StatusBadGateway, "chatgptAutoReplenishStatusFailed", "读取自动补号状态失败")
		return
	}
	response.Success(c, http.StatusOK, status)
}

func (h *Handler) updateAutoReplenish(c *gin.Context, _ uint64) {
	var input chatgptregapp.AutoReplenishSettings
	if err := c.ShouldBindJSON(&input); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
		return
	}
	status, err := h.service.UpdateAutoReplenish(c.Request.Context(), input)
	if err != nil {
		response.Error(c, http.StatusBadRequest, "chatgptAutoReplenishInvalid", err.Error())
		return
	}
	response.Success(c, http.StatusOK, status)
}

func (h *Handler) clearRecords(c *gin.Context, _ uint64) {
	deleted, err := h.service.ClearFinished(c.Request.Context())
	if err != nil {
		response.Error(c, http.StatusInternalServerError, "chatgptRecordsClearFailed", "清理任务记录失败")
		return
	}
	response.Success(c, http.StatusOK, map[string]int64{"deleted": deleted})
}

func (h *Handler) relogin(c *gin.Context, adminID uint64) {
	var input chatgptregapp.ReloginInput
	if err := c.ShouldBindJSON(&input); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
		return
	}
	view, err := h.service.StartRelogin(c.Request.Context(), adminID, input)
	if err != nil {
		response.Error(c, http.StatusBadRequest, "chatgptRegistrationReloginFailed", err.Error())
		return
	}
	response.Success(c, http.StatusCreated, view)
}
