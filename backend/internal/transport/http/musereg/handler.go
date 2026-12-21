package musereg

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	museregapp "github.com/chenyme/grok2api/backend/internal/application/musereg"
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
	group := router.Group("/muse/registrations", func(c *gin.Context) {
		c.Header("Cache-Control", "private, no-store")
	})
	group.GET("/options", middleware.WithAdminID(h.options))
	group.POST("", middleware.WithAdminID(h.start))
	group.POST("/rebind", middleware.WithAdminID(h.startRebind))
	group.GET("/:id", middleware.WithAdminID(h.get))
	group.POST("/:id/otp", middleware.WithAdminID(h.submitOTP))
	group.POST("/:id/resend", middleware.WithAdminID(h.resend))
	group.DELETE("/:id", middleware.WithAdminID(h.cancel))
}

func (h *Handler) writeSession(c *gin.Context, status int, view museregapp.SessionView, err error) {
	if err == nil {
		response.Success(c, status, view)
		return
	}
	var input museregapp.InputError
	switch {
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

func (h *Handler) start(c *gin.Context, adminID uint64) {
	var input museregapp.StartInput
	if err := c.ShouldBindJSON(&input); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
		return
	}
	view, err := h.service.Start(c.Request.Context(), adminID, input)
	h.writeSession(c, http.StatusCreated, view, err)
}

func (h *Handler) startRebind(c *gin.Context, adminID uint64) {
	var input museregapp.RebindInput
	if err := c.ShouldBindJSON(&input); err != nil {
		response.Error(c, http.StatusBadRequest, "invalidRequest", "请求参数无效")
		return
	}
	view, err := h.service.StartRebind(c.Request.Context(), adminID, input)
	h.writeSession(c, http.StatusCreated, view, err)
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

func (h *Handler) resend(c *gin.Context, adminID uint64) {
	view, err := h.service.ResendOTP(c.Request.Context(), c.Param("id"), adminID)
	h.writeOTPResponse(c, view, err)
}

func (h *Handler) cancel(c *gin.Context, adminID uint64) {
	view, err := h.service.Cancel(c.Request.Context(), c.Param("id"), adminID)
	h.writeSession(c, http.StatusOK, view, err)
}
