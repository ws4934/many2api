package musereg

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	museregapp "github.com/chenyme/grok2api/backend/internal/application/musereg"
	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/admin"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/infra/persistence/relational"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
	"github.com/chenyme/grok2api/backend/internal/transport/http/middleware"
)

func TestICloudAliasRoutes(t *testing.T) {
	db, err := relational.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "pool.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InitializeSchema(t.Context()); err != nil {
		t.Fatal(err)
	}
	inbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer om_sk_revoked" {
			http.Error(w, "private-marker", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/api/auth/token" {
			_, _ = w.Write([]byte(`{"accessToken":"tok","expiresIn":900}`))
			return
		}
		_, _ = w.Write([]byte(`{"aliases":[{"email":"one@icloud.com","active":true}]}`))
	}))
	defer inbox.Close()
	configured := museregapp.Config{OmniMailBaseURL: inbox.URL, OmniMailEmail: "a@example.com", OmniMailPassword: "pw", ICloudAccountID: "one"}
	for _, tc := range []struct {
		cfg          museregapp.Config
		method, path string
		status       int
		want         string
	}{
		{museregapp.Config{}, "POST", "/sync", 400, "omniMailNotConfigured"},
		{museregapp.Config{OmniMailBaseURL: inbox.URL, OmniMailPassword: "om_sk_revoked"}, "POST", "/sync", 502, "omniMailInvalidKey"},
		{configured, "POST", "/sync", 200, `"added":1`},
		{configured, "GET", "", 200, `"available":1`},
	} {
		router := gin.New()
		router.Use(func(c *gin.Context) { c.Set(middleware.AdminKey, admin.Admin{ID: 1}) })
		NewHandler(museregapp.NewService(nil, relational.NewEmailPoolRepository(db), nil, nil, nil, nil, tc.cfg)).Register(router.Group(""))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(tc.method, "/muse/email-pool/icloud"+tc.path, nil))
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.want) || strings.Contains(rec.Body.String(), "private-marker") {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, rec.Code, rec.Body)
		}
	}
}

func TestPoolPaginationAndPicker(t *testing.T) {
	ctx := t.Context()
	db, err := relational.OpenSQLite(ctx, filepath.Join(t.TempDir(), "pool.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	pool := relational.NewEmailPoolRepository(db)
	for _, email := range []string{"first@example.test", "second@example.test"} {
		if err := pool.AddEmailPoolEntry(ctx, emailpool.Entry{Kind: "gmail", Email: email, Metadata: "enc:private-marker"}); err != nil {
			t.Fatal(err)
		}
	}
	router := gin.New()
	var adminID uint64
	router.Use(func(c *gin.Context) { c.Set(middleware.AdminKey, admin.Admin{ID: adminID}) })
	NewHandler(museregapp.NewService(nil, pool, nil, nil, nil, nil, museregapp.Config{})).Register(router.Group(""))
	for _, tc := range []struct {
		id         uint64
		url        string
		status     int
		want, omit string
	}{
		{0, "/available", 401, "", "@example.test"},
		{1, "?kind=gmail", 200, "second@example.test", `"page"`},
		{1, "?kind=gmail&page=2&pageSize=1", 200, "second@example.test", "first@example.test"},
		{1, "/available?search=FiRsT", 200, `"total":1`, `"hasCredential"`},
		{1, "/available?id=0", 400, "", "@example.test"},
		{1, "/available?pageSize=101", 400, "", "@example.test"},
		{1, "?page=0", 400, "", "@example.test"},
	} {
		adminID = tc.id
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest("GET", "/muse/email-pool"+tc.url, nil))
		body := rec.Body.String()
		if rec.Code != tc.status || !strings.Contains(body, tc.want) || strings.Contains(body, tc.omit) || strings.Contains(body, "private-marker") || rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("%s: status=%d or incorrect projection", tc.url, rec.Code)
		}
	}

	var waitID string
	for _, reason := range []string{"waitlist", "face"} {
		entry, err := pool.ClaimRegistrationEmail(ctx, "gmail", 0, reason)
		if err != nil {
			t.Fatal(err)
		}
		if err := pool.SettleReservation(ctx, reason, emailpool.Review, 0, reason); err != nil {
			t.Fatal(err)
		}
		if reason == "waitlist" {
			waitID = strconv.FormatUint(entry.ID, 10)
		}
	}
	check := func(url string, code int, fields ...string) {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest("GET", "/muse/email-pool"+url, nil))
		body := rec.Body.String()
		if rec.Code != code || strings.Contains(body, "private-marker") {
			t.Fatalf("%s: unexpected response %d", url, rec.Code)
		}
		for _, field := range fields {
			if !strings.Contains(body, field) {
				t.Fatalf("%s missing %s: %s", url, field, body)
			}
		}
	}
	check("/available", 200, `"total":0`)
	check("?kind=gmail&filter=reviewable&pageSize=1&page=2", 200, `"total":2`, "second@example.test")
	check("?kind=gmail&filter=reviewable&id="+waitID, 200, `"total":1`, `"canReview":true`, `"lastError":"waitlist"`)
	check("?kind=gmail&filter=waitlist&search=FIRST", 200, `"total":1`, "first@example.test")
	check("?kind=gmail&filter=verification", 200, `"total":1`, `"lastError":"face"`)
	check("?kind=gmail&filter=review", 200, `"total":0`)
	check("?kind=gmail&filter=other", 400)
	check("?kind=gmail&filter=reviewable&id=0", 400)
	id, _ := strconv.ParseUint(waitID, 10, 64)
	if _, err := pool.ClaimReviewLogin(ctx, id, "active"); err != nil {
		t.Fatal(err)
	}
	check("?kind=gmail&filter=waitlist", 200, `"total":0`)
	check("?kind=gmail&filter=reserved", 200, `"total":1`, "first@example.test")
}

func TestSessionErrorsAreRedacted(t *testing.T) {
	private := errors.New("private storage error")
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{museregapp.ErrStartPending, http.StatusConflict, "museStartPending"},
		{museregapp.ErrStartConflict, http.StatusConflict, "museStartConflict"},
		{museregapp.ErrNewSessionStorage, http.StatusInternalServerError, "museNewSessionStorage"},
		{museregapp.ErrTaskProxy, http.StatusBadGateway, "museProxyFailed"},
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
	svc := museregapp.NewService(nil, nil, nil, nil, nil, nil, museregapp.Config{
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

func TestRegistrationProxySelectionReachesService(t *testing.T) {
	// A missing library must reject explicit IDs, not silently use direct.
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set(middleware.AdminKey, admin.Admin{ID: 42}) })
	NewHandler(museregapp.NewService(nil, nil, nil, nil, nil, nil, museregapp.Config{})).Register(router.Group(""))
	for _, tc := range []struct{ path, body, reason string }{
		{"/muse/registrations", `{"proxyProfileId":"9007199254740995"}`, "代理地址库不可用"},
		{"/muse/batches", `{"proxyProfileId":"2","usePool":true}`, "代理地址库不可用"},
		{"/muse/registrations/rebind", `{"accountId":1,"proxyProfileId":"0","egressNodeId":3}`, "不能同时指定"},
		{"/muse/registrations", `{"proxyProfileId":"invalid"}`, "invalidRequest"},
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.reason) {
			t.Errorf("%s returned HTTP %d: %s", tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestOAuthResultIsPrivate(t *testing.T) {
	for status, err := range map[int]error{http.StatusOK: nil, http.StatusBadRequest: errors.New("private-marker")} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		writeOAuthResult(c, err)
		if rec.Code != status || strings.Contains(rec.Body.String(), "private-marker") ||
			rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("unsafe public callback response: HTTP %d", rec.Code)
		}
	}
}

func TestOmniMailDomainsArePrivateAndOnlyExposeEnabledNames(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/token":
			_, _ = w.Write([]byte(`{"accessToken":"private-marker","expiresIn":900}`))
		case "/api/domains":
			if r.Header.Get("Authorization") != "Bearer private-marker" {
				t.Error("expected OmniMail authorization")
			}
			_, _ = w.Write([]byte(`{"domains":[{"name":"A.example","isActive":true,"mailboxCount":10},{"name":"b.example","isActive":true},{"name":"a.example","isActive":true},{"name":"hidden.example","isActive":false}]}`))
		default:
			t.Error("unexpected OmniMail request")
		}
	}))
	defer server.Close()
	svc := museregapp.NewService(nil, nil, nil, nil, nil, nil, museregapp.Config{
		OmniMailBaseURL: server.URL, OmniMailEmail: "owner@example.org", OmniMailPassword: "private-marker",
	})
	for id, status := range map[uint64]int{0: http.StatusUnauthorized, 42: http.StatusOK} {
		router := gin.New()
		router.Use(func(c *gin.Context) { c.Set(middleware.AdminKey, admin.Admin{ID: id}) })
		NewHandler(svc).Register(router.Group(""))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/muse/registrations/omnimail-domains", nil))
		body := rec.Body.String()
		if rec.Code != status || rec.Header().Get("Cache-Control") != "private, no-store" || strings.Contains(body, "private-marker") || strings.Contains(body, "hidden.example") || strings.Contains(body, "mailboxCount") {
			t.Fatalf("unexpected or unsafe response: HTTP %d", rec.Code)
		}
		if id != 0 && !strings.Contains(body, `"domains":["a.example","b.example"]`) {
			t.Fatal("wrong domain options")
		}
	}
}

func TestGmailCallbackPasteIsAuthenticatedAndRedacted(t *testing.T) {
	svc := museregapp.NewService(nil, nil, nil, nil, nil, nil, museregapp.Config{})
	for id, status := range map[uint64]int{0: http.StatusUnauthorized, 9: http.StatusBadRequest} {
		router := gin.New()
		router.Use(func(c *gin.Context) { c.Set(middleware.AdminKey, admin.Admin{ID: id}) })
		NewHandler(svc).Register(router.Group(""))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/muse/email-pool/oauth/gmail/complete", strings.NewReader(`{"callbackUrl":"http://127.0.0.1/?code=private-marker&state=unknown"}`)))
		if rec.Code != status || rec.Header().Get("Cache-Control") != "private, no-store" || strings.Contains(rec.Body.String(), "private-marker") {
			t.Fatalf("bad paste response: HTTP %d", rec.Code)
		}
	}
}

func TestRegistrationRecordsArePrivate(t *testing.T) {
	ctx := t.Context()
	db, err := relational.OpenSQLite(ctx, filepath.Join(t.TempDir(), "records.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	cipher, err := security.NewCipher("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	if err != nil {
		t.Fatal(err)
	}
	email, err := cipher.Encrypt("owner@example.org")
	if err != nil {
		t.Fatal(err)
	}
	store := relational.NewMuseTaskStore(db)
	now := time.Now()
	if err := store.CreateRecords(ctx, []account.MuseRegistrationRecord{{
		ID: "record-1", AdminID: 1, EncryptedEmail: email, Status: "failed",
		CreatedAt: now, FinishedAt: &now, LastStep: "failed", Timeline: `[{"step":"failed","at":"2026-01-01T00:00:00Z"}]`,
	}}); err != nil {
		t.Fatal(err)
	}
	svc := museregapp.NewService(nil, nil, nil, nil, store, cipher, museregapp.Config{})
	var id uint64
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set(middleware.AdminKey, admin.Admin{ID: id}) })
	NewHandler(svc).Register(router.Group(""))
	for _, tc := range []struct {
		admin        uint64
		method, path string
		status       int
		want         string
	}{
		{0, "GET", "", 401, ""},
		{2, "GET", "", 200, `"total":0`},
		{2, "GET", "/record-1", 404, ""},
		{2, "DELETE", "/finished", 200, `"deleted":0`},
		{1, "GET", "?status=unknown", 400, ""},
		{1, "GET", "?pageSize=101", 400, ""},
		{1, "GET", "?status=failed", 200, "owner@example.org"},
		{1, "GET", "/record-1", 200, `"step":"failed"`},
		{1, "DELETE", "/finished", 200, `"deleted":1`},
		{1, "GET", "/record-1", 404, ""},
	} {
		id = tc.admin
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(tc.method, "/muse/registrations/records"+tc.path, nil))
		body := rec.Body.String()
		if rec.Code != tc.status || !strings.Contains(body, tc.want) || rec.Header().Get("Cache-Control") != "private, no-store" ||
			strings.Contains(body, email) || (id != 1 && strings.Contains(body, "owner@example.org")) ||
			(tc.path != "/record-1" && strings.Contains(body, `"timeline"`)) {
			t.Fatalf("admin %d %s %s: unexpected HTTP %d response", id, tc.method, tc.path, rec.Code)
		}
	}
}

func TestRegistrationStatsAuthenticatedSiteWide(t *testing.T) {
	ctx := t.Context()
	db, err := relational.OpenSQLite(ctx, filepath.Join(t.TempDir(), "stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	store := relational.NewMuseTaskStore(db)
	if err := store.RecordRegistration(ctx, account.MuseRegistrationSample{TaskID: "private-marker", GroupID: "12", GroupName: "example", FinishedAt: time.Now(), Outcome: account.MuseProduct}); err != nil {
		t.Fatal(err)
	}
	svc := museregapp.NewService(nil, nil, nil, nil, store, nil, museregapp.Config{})
	for _, id := range []uint64{0, 1, 2} {
		router := gin.New()
		router.Use(func(c *gin.Context) { c.Set(middleware.AdminKey, admin.Admin{ID: id}) })
		NewHandler(svc).Register(router.Group(""))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/muse/registrations/stats", nil))
		if id == 0 {
			if rec.Code != 401 {
				t.Fatal("anonymous access")
			}
			continue
		}
		if rec.Code != 200 || rec.Header().Get("Cache-Control") != "private, no-store" || !strings.Contains(rec.Body.String(), `"totals":{"total":1,"successes":1,"unsuccessful":0,"failures":0`) || !strings.Contains(rec.Body.String(), `"successRate":100`) || strings.Contains(rec.Body.String(), "private-marker") {
			t.Fatal("unexpected stats response", rec.Code, rec.Body.String())
		}
	}
}

func TestAccountBindingRequiresAdmin(t *testing.T) {
	router := gin.New()
	var id uint64
	router.Use(func(c *gin.Context) { c.Set(middleware.AdminKey, admin.Admin{ID: id}) })
	NewHandler(nil).Register(router.Group(""))
	for _, tc := range []struct {
		admin  uint64
		path   string
		status int
	}{
		{0, "/muse/accounts/1/binding", 401}, {42, "/muse/accounts/0/binding", 400},
	} {
		id = tc.admin
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest("GET", tc.path, nil))
		if rec.Code != tc.status || rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatal(rec.Code)
		}
	}
}

func TestSelectMetaAccountRoutes(t *testing.T) {
	ctx := t.Context()
	db, err := relational.OpenSQLite(ctx, filepath.Join(t.TempDir(), "choose.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set(middleware.AdminKey, admin.Admin{ID: 1}) })
	NewHandler(museregapp.NewService(nil, nil, nil, nil, relational.NewMuseTaskStore(db), nil, museregapp.Config{})).Register(router.Group(""))
	for _, group := range []string{"logins", "registrations"} {
		for _, tc := range []struct {
			body   string
			status int
		}{
			{`{"metaAccountId":"0"}`, http.StatusNotFound},
			{`{"metaAccountId":0}`, http.StatusBadRequest},
			{`{}`, http.StatusBadRequest},
		} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/muse/"+group+"/unknown/select-account", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status || rec.Header().Get("Cache-Control") != "private, no-store" || tc.status == 404 && !strings.Contains(rec.Body.String(), "museRegistrationNotFound") {
				t.Fatal(group, rec.Code, rec.Body.String())
			}
		}
	}
}

func TestStartEndpointsValidateRequestKeyBeforeDispatch(t *testing.T) {
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set(middleware.AdminKey, admin.Admin{ID: 1}) })
	NewHandler(museregapp.NewService(nil, nil, nil, nil, nil, nil, museregapp.Config{})).Register(router.Group(""))
	for _, path := range []string{"registrations", "registrations/rebind", "logins", "batches"} {
		req := httptest.NewRequest(http.MethodPost, "/muse/"+path, strings.NewReader(`{"asyncStart":true}`))
		req.Header.Set("Idempotency-Key", "invalid key")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "请求标识") {
			t.Fatal(path, rec.Code, rec.Body.String())
		}
	}
}
