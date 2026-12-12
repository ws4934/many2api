package middleware

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/chenyme/grok2api/backend/internal/pkg/requestmeta"
	"github.com/gin-gonic/gin"
)

func TestAccessLogLevelAndServiceRequestID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for code, level := range map[int]string{200: "INFO", 400: "WARN", 503: "ERROR"} {
		var logs bytes.Buffer
		router := gin.New()
		router.Use(RequestID(), AccessLog(slog.New(slog.NewJSONHandler(&logs, nil))))
		router.GET("/test/:id", func(c *gin.Context) {
			if requestmeta.RequestID(c.Request.Context()) != "req-42" {
				t.Error("request context lost correlation")
			}
			c.Status(code)
		})
		req := httptest.NewRequest("GET", "/test/42?token=should-not-log", nil)
		req.Header.Set("X-Request-ID", "req-42")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var event map[string]any
		if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		if event["level"] != level || event["path"] != "/test/:id" || event["request_id"] != "req-42" {
			t.Fatalf("event=%v", event)
		}
	}
}

func TestAccessLogDoesNotPromoteUnmatched404sToSystemWarnings(t *testing.T) {
	for _, tc := range []struct {
		path    string
		matched bool
		status  int
		level   string
	}{
		{"/unknown", false, 404, "INFO"},
		{"/assets/random.map", false, 404, "INFO"},
		{"/assets/index.js", false, 404, "WARN"},
		{"/v1/no-such-model", false, 404, "WARN"},
		{"/api/admin/v1/missing", false, 404, "WARN"},
		{"/media/missing", false, 404, "WARN"},
		{"/registered", true, 404, "WARN"},
		{"/unmatched", false, 401, "WARN"},
		{"/unmatched", false, 502, "ERROR"},
	} {
		var logs bytes.Buffer
		r := gin.New()
		r.Use(AccessLog(slog.New(slog.NewJSONHandler(&logs, nil))))
		handle := func(c *gin.Context) { c.Status(tc.status) }
		if tc.matched {
			r.GET(tc.path, handle)
		} else {
			r.NoRoute(handle)
		}
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", tc.path, nil))
		var event map[string]any
		if err := json.Unmarshal(logs.Bytes(), &event); err != nil || event["level"] != tc.level || event["path"] != tc.path {
			t.Errorf("%s: %v %v", tc.path, event, err)
		}
	}
}
