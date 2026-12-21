package musereg

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	museregapp "github.com/chenyme/grok2api/backend/internal/application/musereg"
	"github.com/chenyme/grok2api/backend/internal/domain/admin"
	"github.com/chenyme/grok2api/backend/internal/transport/http/middleware"
)

func TestSessionErrorsAreRedacted(t *testing.T) {
	private := errors.New("private storage error")
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{museregapp.ErrNewSessionStorage, http.StatusInternalServerError, "museNewSessionStorage"},
		{museregapp.ErrSessionStorage, http.StatusInternalServerError, "museSessionStorage"},
		{museregapp.ErrSessionNotFound, http.StatusNotFound, "museRegistrationNotFound"},
		{museregapp.ErrSessionForbidden, http.StatusForbidden, "museRegistrationForbidden"},
		{museregapp.InputError("请输入邮箱"), http.StatusBadRequest, "请输入邮箱"},
		{nil, http.StatusBadGateway, "museRegistrationFailed"},
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		NewHandler(nil).writeSession(c, http.StatusOK, museregapp.SessionView{}, errors.Join(tc.err, private))
		if rec.Code != tc.status || strings.Contains(rec.Body.String(), private.Error()) || !strings.Contains(rec.Body.String(), tc.code) {
			t.Errorf("unsafe or wrong response for %q: HTTP %d", tc.code, rec.Code)
		}
	}
}

func TestOptionsAuthenticatedAndUncached(t *testing.T) {
	svc := museregapp.NewService(nil, nil, nil, nil, nil, museregapp.Config{
		OmniMailPassword: "private-marker", ICloudForward: "private-marker", OmniMailDomain: "private-marker",
	})
	for id, status := range map[uint64]int{0: http.StatusUnauthorized, 42: http.StatusOK} {
		router := gin.New()
		router.Use(func(c *gin.Context) { c.Set(middleware.AdminKey, admin.Admin{ID: id}) })
		NewHandler(svc).Register(router.Group(""))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest("GET", "/muse/registrations/options", nil))
		if rec.Code != status || rec.Header().Get("Cache-Control") != "private, no-store" || strings.Contains(rec.Body.String(), "private-marker") {
			t.Fatalf("options returned HTTP %d or exposed private fields", rec.Code)
		}
	}
}
