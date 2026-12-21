package musereg

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	egressdomain "github.com/chenyme/grok2api/backend/internal/domain/egress"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
	"github.com/chenyme/grok2api/backend/internal/infra/runtime/memory"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

func TestConfigReloadAndAdmission(t *testing.T) {
	cfg := Config{MaxConcurrent: 2, InviteCodes: []string{"fixture"}}
	s := NewService(nil, nil, nil, memory.NewDeviceSessionStore(), nil, cfg)
	var wg sync.WaitGroup
	var accepted atomic.Int32
	for range 32 {
		wg.Go(func() {
			s.UpdateRuntime(cfg, nil)
			s.Options()
			if s.reserveStart(t.Context()) == nil {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 2 {
		t.Fatalf("admitted %d", accepted.Load())
	}
	s.releaseStart()
	if err := s.reserveStart(t.Context()); err != nil {
		t.Fatal(err)
	}
	cfg.InviteCodes[0] = "changed"
	loaded, _ := s.snapshot()
	if loaded.InviteCodes[0] != "fixture" {
		t.Fatal("config shared mutable slices")
	}
}

func TestTerminalWriteFailureIsNotSuccess(t *testing.T) {
	s, session, payload := storageFixture(t, unavailableStore{memory.NewDeviceSessionStore()})
	s.active[session.ID] = struct{}{}
	payload.Status = "done"
	_, err := s.finishSession(t.Context(), session, payload)
	if !errors.Is(err, ErrSessionStorage) || len(s.active) > 0 {
		t.Fatal("terminal failure did not release resources and return an error")
	}
}

func TestCheckOwnerBeforeDecrypt(t *testing.T) {
	ctx := t.Context()
	s, session, _ := storageFixture(t, memory.NewDeviceSessionStore())
	session.EncryptedState = "broken"
	if err := s.sessions.Create(ctx, session); err != nil {
		t.Fatal(err)
	}
	for _, adminID := range []uint64{0, 1} {
		for _, fn := range []func(context.Context, string, uint64) (SessionView, error){s.Get, s.Cancel, s.ResendOTP} {
			if _, err := fn(ctx, session.ID, adminID); !errors.Is(err, ErrSessionForbidden) {
				t.Fatalf("ownership check failed: %v", err)
			}
		}
		if _, err := s.SubmitOTP(ctx, session.ID, adminID, ""); !errors.Is(err, ErrSessionForbidden) {
			t.Fatalf("unexpected submission response: %v", err)
		}
	}
	if len(s.locks) != 0 {
		t.Fatal("rejected access left an orphan lock")
	}
	if _, err := s.Get(ctx, session.ID, session.AdminID); err != ErrSessionStorage {
		t.Fatal("invalid state must be a generic storage error")
	}
	if _, err := s.Start(ctx, 0, StartInput{}); err != ErrSessionForbidden {
		t.Fatal("missing administrator accepted")
	}
	if _, err := s.StartRebind(ctx, 0, RebindInput{}); err != ErrSessionForbidden {
		t.Fatal("missing administrator accepted")
	}
}

func TestSessionPrivacy(t *testing.T) {
	const legacy = `{
		"kind":"register","status":"awaiting_otp","accountId":7,
		"reg":{"email":"example@example.invalid","mailbox":"private-marker","csrf":"private-marker","identityKey":"private-marker",
			"frlAccessToken":"private-marker","acs":{"lsd":"private-marker"},"falcoUser":{"data":"private-marker"}},
		"logs":["landing=private-marker"],"errorCode":"private-marker","errorMessage":"private-marker",
		"inviteCodes":["private-marker"],"profile":{"dateOfBirth":"private-marker"},
		"rebindOldEmail":"private-marker","rebindNewEmail":"private-marker"}`
	for _, state := range []string{"cancelled", "blocked", "failed", "done"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			s, session := legacySession(t, legacy)
			_, payload, err := s.loadSession(ctx, session.ID, session.AdminID)
			if err != nil || payload.Reg.CSRFToken == "" || payload.Profile.DateOfBirth == "" {
				t.Fatalf("lost pending state: %v", err)
			}
			if state == "cancelled" {
				_, err = s.Cancel(ctx, session.ID, session.AdminID)
			} else {
				payload.Status = state
				payload.Result = &ResultView{Email: payload.Reg.Email, VMID: "public-vm"}
				_, err = s.finishSession(ctx, session, payload)
			}
			if err != nil {
				t.Fatal(err)
			}
			stored, err := s.sessions.Get(ctx, session.ID, s.now())
			if err != nil {
				t.Fatal(err)
			}
			raw, err := s.cipher.Decrypt(stored.EncryptedState)
			if err != nil || strings.Contains(raw, "private-marker") {
				t.Fatal("terminal state retained private data", err)
			}
			view, err := s.Get(ctx, session.ID, session.AdminID)
			if err != nil || view.State != state || len(view.Logs) != 1 {
				t.Fatalf("unexpected session state: %q, error: %v", view.State, err)
			}
			if state == "done" {
				if view.Result == nil || view.Result.VMID != "public-vm" || view.Result.AccountID != 7 {
					t.Fatal("lost public result")
				}
			} else if view.Result != nil || strings.Contains(raw, "public-vm") {
				t.Fatal("partial result exposed")
			}
		})
	}
}

func TestLegacyResultsAreRedactedOnRead(t *testing.T) {
	for _, raw := range []string{
		`{"status":"done","reg":{},"result":{"email":"public@example.invalid","frlAccessToken":"private-marker","hatchSess":"private-marker","vmEndpoint":"private-marker","inviteTried":[{"code":"private-marker"}]}}`,
		`{"status":"done","reg":{},"rebindResult":{"boundEmail":"public@example.invalid","contactPoints":[{"value":"private-marker"}]}}`,
		`{"status":"failed","reg":{},"logs":["private-marker"],"errorCode":"private-marker","errorMessage":"private-marker","result":{"email":"private-marker"}}`,
	} {
		s, session := legacySession(t, raw)
		view, err := s.Get(t.Context(), session.ID, session.AdminID)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(view)
		if err != nil || strings.Contains(string(data), "private-marker") || !strings.Contains(string(data), `"logs":[]`) {
			t.Fatal("unsafe or malformed response", err)
		}
		if view.State == "done" && (view.Result == nil || view.Result.Email != "public@example.invalid") {
			t.Fatal("legacy summary lost")
		}
		if view.State == "failed" && (view.ErrorMessage == "" || view.Result != nil) {
			t.Fatal("invalid failure summary")
		}
	}
}

type museregEgressStub struct{}

func (museregEgressStub) ListEgressNodes(context.Context, egressdomain.Scope, repository.SortQuery) ([]egressdomain.Node, error) {
	return nil, nil
}
func (museregEgressStub) GetEgressNode(context.Context, uint64) (egressdomain.Node, error) {
	return egressdomain.Node{}, errors.New("not found")
}
func (museregEgressStub) CreateEgressNode(context.Context, egressdomain.Node) (egressdomain.Node, error) {
	return egressdomain.Node{}, errors.New("unsupported")
}
func (museregEgressStub) UpdateEgressNode(context.Context, egressdomain.Node) (egressdomain.Node, error) {
	return egressdomain.Node{}, errors.New("unsupported")
}
func (museregEgressStub) DeleteEgressNode(context.Context, uint64) error {
	return errors.New("unsupported")
}

func TestAutoOTPRegistrationPersistsAndRunsWorker(t *testing.T) {
	ctx := t.Context()
	scopes := egressdomain.ExtensionScopes()
	egressdomain.SetExtensionScopes([]egressdomain.Scope{egressdomain.Scope(account.ProviderMuse)})
	t.Cleanup(func() { egressdomain.SetExtensionScopes(scopes) })
	cipher := sessionTestCipher(t)

	var mu sync.Mutex
	mailbox := ""
	messageCalls := 0
	museServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			_, _ = io.WriteString(w, "<html></html>")
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/native/restart":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"csrf_token":"csrf1","saved_accounts":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/native/send-otp":
			if !strings.Contains(string(body), "@vlcase.com") {
				t.Errorf("send-otp body = %s", body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"flow":"register","has_muse_account":false}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/native/confirm-otp":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"invalidCode"}`)
		default:
			t.Errorf("unexpected Muse request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer museServer.Close()
	mailServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/auth/token":
			_, _ = io.WriteString(w, `{"accessToken":"tok","expiresIn":900}`)
		case "/api/domains":
			_, _ = io.WriteString(w, `{"domains":[{"name":"vlcase.com","isActive":true}]}`)
		case "/api/mailboxes":
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			mu.Lock()
			mailbox, _ = payload["address"].(string)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"mailbox":{}}`)
		case "/api/messages":
			mu.Lock()
			messageCalls++
			call := messageCalls
			box := mailbox
			mu.Unlock()
			if call == 1 {
				_, _ = io.WriteString(w, `{"messages":[]}`)
				return
			}
			payload, _ := json.Marshal(map[string]any{"messages": []map[string]any{{
				"id": "m1", "date": time.Now().UnixMilli(), "subject": "Your confirmation code",
				"preview": "code 654321", "recipients": []string{box},
			}}})
			_, _ = w.Write(payload)
		default:
			t.Errorf("unexpected mail request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mailServer.Close()

	manager := infraegress.NewManager(museregEgressStub{}, cipher)
	registrar := museregister.NewRegistrar(manager, museregister.RegisterConfig{SiteURL: museServer.URL, Lang: "zh-CN", Region: "SG"})
	s := NewService(registrar, nil, nil, memory.NewDeviceSessionStore(), cipher, Config{
		EmailProvider: "omnimail", OmniMailBaseURL: mailServer.URL, OmniMailEmail: "admin@example.com", OmniMailPassword: "pw",
		OTPTimeout: 5 * time.Second, SessionTTL: time.Minute, MaxConcurrent: 2,
	})
	view, err := s.Start(ctx, 1, StartInput{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if view.State != "auto_waiting" || view.SessionID == "" {
		t.Fatalf("start view = %#v", view)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := s.Get(ctx, view.SessionID, 1)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.State == "failed" && got.ErrorCode == "otp_invalid" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	got, _ := s.Get(ctx, view.SessionID, 1)
	t.Fatalf("auto worker did not complete: %#v", got)
}
