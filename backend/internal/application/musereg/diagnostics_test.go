package musereg

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

// New literal protocol errors must have an administrator-safe translation.
func TestProviderErrorCoverage(t *testing.T) {
	files, err := filepath.Glob("../../infra/provider/muse/register/*.go")
	if err != nil || len(files) == 0 {
		t.Fatal("registration sources missing", err)
	}
	set := token.NewFileSet()
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := parser.ParseFile(set, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(src, func(n ast.Node) bool {
			// Accounts Center selects the operation-specific error from a
			// table, rather than passing a literal to regErr.
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && strings.HasPrefix(lit.Value, `"accountscenter_`) && strings.HasSuffix(lit.Value, `_failed"`) {
				if code, err := strconv.Unquote(lit.Value); err != nil || !knownFailure(code) {
					t.Errorf("%v: missing message for %s", set.Position(lit.Pos()), code)
				}
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn, ok := call.Fun.(*ast.Ident)
			if !ok {
				return true
			}
			idx, known := map[string]int{"regErr": 1, "startHTTPError": 2}[fn.Name]
			if !known {
				return true
			}
			lit, ok := call.Args[idx].(*ast.BasicLit)
			if !ok {
				return true
			}
			code, err := strconv.Unquote(lit.Value)
			got := classifyProviderFailure(&register.RegistrationError{Code: code}, "")
			if err != nil || got.Error() == "" {
				t.Errorf("%v: missing message for %s", set.Position(lit.Pos()), code)
			}
			return true
		})
	}
}

func TestBlockedRedirectPreservesOnlyPublicLocation(t *testing.T) {
	ctx := t.Context()
	const want = "https://127.0.0.1/en/welcome?lang=en"
	s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/" {
			t.Error("unexpected request after redirect")
		}
		w.Header().Set("Location", want+"&token=private-marker#private-marker")
		w.WriteHeader(http.StatusTemporaryRedirect)
		return true
	})
	_, err := s.Start(ctx, 1, StartInput{})
	var failure *StartFailure
	if !errors.As(err, &failure) || failure.code != "muse_redirect_unsafe" || failure.Details().Upstream.HTTPStatus() != 307 || failure.Details().Upstream.Location != want {
		t.Fatal("missing or unsafe redirect details")
	}
	page, err := s.Records(ctx, 1, "failed", 1, 10)
	if err != nil || len(page.Items) != 1 || page.Items[0].Upstream != nil {
		t.Fatal("unexpected redirect summary", err)
	}
	row, err := s.Record(ctx, 1, page.Items[0].ID)
	if err != nil || row.Upstream == nil || row.Upstream.Location != want || !strings.Contains(row.ErrorMessage, "307") {
		t.Fatal("missing redirect target in record", err)
	}
}

func TestUpstreamRecordScopeAndRetention(t *testing.T) {
	for _, tc := range []struct {
		name, path, code string
		status           int
		follow           bool
	}{
		{"confirm", "/api/auth/native/confirm-otp", "muse_confirm_otp_failed", 429, false},
		{"bootstrap", "/bootstrap", "muse_bootstrap_failed", 503, false},
		{"auto-rebind", "/ac/", "accountscenter_bootstrap_failed", 403, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != tc.path {
					return false
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, `{"error":{"code":"NOT_AVAILABLE","message":"Temporarily unavailable"},"token":"private-marker"}`)
				return true
			})
			var log bytes.Buffer
			s.logger = slog.New(slog.NewTextHandler(&log, nil))
			var input StartInput
			if tc.follow {
				input.AutoRebind = &RebindInput{EmailProvider: "manual", NewEmail: "new@example.org"}
			}
			view, row := awaitRegistration(t, s, input)
			if row.ErrorCode != tc.code || view.ErrorCode != tc.code || row.Upstream == nil || view.Upstream == nil || *row.Upstream != *view.Upstream ||
				row.Upstream.Status != tc.status || row.Upstream.Code != "NOT_AVAILABLE" || row.Upstream.Message != "Temporarily unavailable" {
				t.Fatal("diagnostic missing or stale", view.ErrorCode, row.ErrorCode)
			}
			if tc.follow && (row.Status != "success" || row.LastStep != "rebind_failed") {
				t.Fatal("follow-up changed registration outcome")
			}
			if !strings.Contains(row.Upstream.Body, "NOT_AVAILABLE") || strings.Contains(row.Upstream.Body, "private-marker") {
				t.Fatal("response lost or contains login credentials")
			}
			ctx := t.Context()
			if _, err := s.Record(ctx, 2, row.ID); err == nil {
				t.Fatal("other admin read the response")
			}
			stored, err := s.sessions.(recordStore).GetRecord(ctx, 1, row.ID)
			if err != nil || stored.EncryptedUpstream == "" {
				t.Fatal("missing sealed response", err)
			}
			page, err := s.Records(ctx, 1, "", 1, 20)
			if err != nil || len(page.Items) != 1 || page.Items[0].Upstream != nil {
				t.Fatal("response leaked into list", err)
			}
			raw, _ := json.Marshal(stored)
			for _, value := range []string{"private-marker", "Temporarily unavailable", "NOT_AVAILABLE"} {
				if strings.Contains(log.String(), value) || bytes.Contains(raw, []byte(value)) {
					t.Fatal("response in log or plaintext storage")
				}
			}
		})
	}
}

func TestLoginAndManualRebindStartDiagnostics(t *testing.T) {
	var reject atomic.Bool
	s, _ := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		if !reject.Load() || (r.URL.Path != "/" && r.URL.Path != "/ac/") {
			return false
		}
		w.WriteHeader(503)
		io.WriteString(w, `{"message":"Service unavailable","authorization":"private-marker"}`)
		return true
	}, false)
	_, row := awaitRegistration(t, s, StartInput{})
	reject.Store(true)
	_, loginErr := s.StartLogin(t.Context(), 1, LoginInput{AccountID: row.AccountID, EmailProvider: "manual"})
	_, rebindErr := s.StartRebind(t.Context(), 1, RebindInput{AccountID: row.AccountID, NewEmail: "new@example.org", EmailProvider: "manual"})
	for _, err := range []error{loginErr, rebindErr} {
		var problem *StartFailure
		if !errors.As(err, &problem) || problem.Details().Upstream == nil || problem.Details().Upstream.Message != "Service unavailable" || !strings.Contains(problem.Error(), "503") {
			t.Fatal("missing diagnostic", err)
		}
	}
}

func TestLocalRebindFailureDoesNotReuseRegistrationResponse(t *testing.T) {
	s, _ := registrationFlowFixture(t, "main_app")
	view, row := awaitRegistration(t, s, StartInput{AutoRebind: &RebindInput{EmailProvider: "manual", NewEmail: "selected@gmail.com"}})
	if view.ErrorCode != "rebind_same_email" || row.ErrorCode != view.ErrorCode || row.Status != "success" || row.LastStep != "rebind_failed" ||
		view.Upstream != nil || row.Upstream != nil {
		t.Fatal("local failure received a stale reply or lost the original result", view.ErrorCode, row.Status, row.LastStep)
	}
}

func TestManualLoginResponseViewer(t *testing.T) {
	ctx := t.Context()
	s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/auth/native/send-otp":
			io.WriteString(w, `{"flow":"login"}`)
		case "/api/auth/native/confirm-otp":
			w.Header().Set("X-Request-Id", "req-123")
			io.WriteString(w, `{"state":{"reason":"pending","flags":[false,null,1234567890123456789]},"request_id":"req-123","csrf_token":"private-marker"}`)
		default:
			return false
		}
		return true
	})
	v, err := s.Start(ctx, 1, StartInput{EmailProvider: "manual", Email: "viewer@gmail.com"})
	if err != nil || v.State != "awaiting_login" {
		t.Fatal(err, v.State)
	}
	id := v.SessionID
	if _, err = s.ContinueLogin(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	v, err = s.SubmitOTP(ctx, id, 1, "123456")
	if err != nil || v.State != "failed" || v.Upstream.HTTPStatus() != 200 {
		t.Fatal(err, v.State)
	}
	again, err := s.Get(ctx, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	row, err := s.Record(ctx, 1, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []*register.UpstreamResponse{v.Upstream, again.Upstream, row.Upstream} {
		if u == nil || !strings.Contains(u.Body, "pending") || !strings.Contains(u.Body, "1234567890123456789") || !strings.Contains(u.Headers, "req-123") || strings.Contains(u.Body, "private-marker") {
			t.Fatal("incomplete stored diagnostic")
		}
	}
}

func TestRegistrationBlockedDisplaysUpstreamReason(t *testing.T) {
	s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/auth/native/register-completion" {
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"detail":"Something went wrong. Please try again later.","display_detail":"Something went wrong. Please try again later.","status":403,"title":"Registration Blocked","type":"registrationBlocked"}`)
		return true
	})
	view, row := awaitRegistration(t, s, StartInput{})
	if view.ErrorCode != "registration_blocked" || row.ErrorCode != "registration_blocked" ||
		!strings.Contains(view.ErrorMessage, "Registration Blocked") || !strings.Contains(view.ErrorMessage, "Something went wrong") ||
		!strings.Contains(row.ErrorMessage, "Registration Blocked") || !strings.Contains(row.ErrorMessage, "Something went wrong") {
		t.Fatalf("blocked reason missing: view=%q record=%q", view.ErrorMessage, row.ErrorMessage)
	}
}
