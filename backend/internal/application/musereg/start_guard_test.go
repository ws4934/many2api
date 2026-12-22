package musereg

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestCreateRetriesJoinOneSession(t *testing.T) {
	ctx := t.Context()
	for _, kind := range []string{"register", "domain", "account", "rebind"} {
		t.Run(kind, func(t *testing.T) {
			var sends atomic.Int32
			s, adds := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/api/auth/native/send-otp" {
					sends.Add(1)
				}
				return false
			}, false)
			var aid uint64
			if kind == "account" || kind == "rebind" {
				_, row := awaitRegistration(t, s, StartInput{})
				aid = row.AccountID
			}
			sends.Store(0)
			start := func(server *Service, key string, admin uint64) (SessionView, error) {
				switch kind {
				case "register":
					return server.Start(ctx, admin, StartInput{RequestID: key, AsyncStart: true, EmailProvider: "manual", Email: "manual@gmail.com"})
				case "domain":
					return server.StartLogin(ctx, admin, LoginInput{RequestID: key, AsyncStart: true, EmailProvider: "manual", Email: "demo@example.org"})
				case "account":
					return server.StartLogin(ctx, admin, LoginInput{RequestID: key, AsyncStart: true, EmailProvider: "manual", AccountID: aid})
				default:
					return server.StartRebind(ctx, admin, RebindInput{RequestID: key, AsyncStart: true, EmailProvider: "manual", AccountID: aid, NewEmail: "new@example.org"})
				}
			}
			// Two processes share only the database, never their in-memory locks.
			other := NewService(s.registrar, s.pool, s.profiles, s.accounts, s.sessions, s.cipher, s.cfg)
			type reply struct {
				v   SessionView
				err error
			}
			results := make(chan reply, 4)
			for i, srv := range []*Service{s, other, s, other} {
				key := "same-click"
				if i > 1 {
					key = "other-window"
				}
				go func() { v, err := start(srv, key, 1); results <- reply{v, err} }()
			}
			var id string
			for range 4 {
				result := <-results
				if result.err != nil || result.v.SessionID == "" || id != "" && id != result.v.SessionID {
					t.Fatalf("duplicate or failed creation: %q != %q, %v", id, result.v.SessionID, result.err)
				}
				id = result.v.SessionID
			}
			waitStart(t, s, id, func(v SessionView) bool { return v.State == "awaiting_otp" })
			if adds.Load()+sends.Load() != 1 {
				t.Fatal("duplicate upstream operation", sends.Load(), adds.Load())
			}
			if aid != 0 {
				if _, err := start(other, "other-admin", 2); !errors.Is(err, ErrStartConflict) {
					t.Fatal("different admin shared the task", err)
				}
			}
			if _, err := s.Start(ctx, 1, StartInput{RequestID: "same-click", AsyncStart: true, EmailProvider: "manual", Email: "other@gmail.com"}); !errors.Is(err, ErrStartConflict) {
				t.Fatal("request ID accepted changed parameters", err)
			}
			if _, err := s.Cancel(ctx, id, 1); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"same-click", "other-window"} {
				got, err := start(other, key, 1)
				if err != nil || got.SessionID != id || got.State != "cancelled" {
					t.Fatal("retry after cancellation", err, got.State)
				}
			}
			if adds.Load()+sends.Load() != 1 {
				t.Fatal("replayed after cancel")
			}
		})
	}
}

func TestBatchStartReplayKeepsCompletedBatch(t *testing.T) {
	ctx := t.Context()
	var sends atomic.Int32
	s, _ := registrationFixtureWithOverride(t, "waitlist", func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/api/auth/native/send-otp" {
			sends.Add(1)
		}
		return false
	})
	input := BatchInput{RequestID: "batch-key", UsePool: true}
	v, err := s.StartBatch(ctx, 1, input)
	if err != nil {
		t.Fatal(err)
	}
	other := NewService(s.registrar, s.pool, s.profiles, s.accounts, s.sessions, s.cipher, s.cfg)
	replay, err := other.StartBatch(ctx, 1, input)
	if err != nil || replay.ID != v.ID {
		t.Fatal(err)
	}
	waitBatch(t, s, v.ID)
	replay, err = other.StartBatch(ctx, 1, input)
	if err != nil || replay.ID != v.ID || replay.State != "done" || sends.Load() != 1 {
		t.Fatal("replayed completed batch", err, replay.State, sends.Load())
	}
}

func TestStartClaimFailureAndRelease(t *testing.T) {
	s, _ := registrationFlowFixture(t, "main_app")
	ctx := t.Context()
	input := StartInput{AsyncStart: true, RequestID: "bad key", EmailProvider: "manual", Email: "invalid"}
	if _, err := s.Start(ctx, 1, input); err == nil {
		t.Fatal("invalid idempotency key")
	}
	input.RequestID = "request"
	if _, err := s.Start(ctx, 1, input); err == nil {
		t.Fatal("expected validation error")
	}
	input.Email = "new@gmail.com"
	v, err := s.Start(ctx, 1, input)
	if err != nil {
		t.Fatal("validation failure held the key", err)
	}
	waitStart(t, s, v.SessionID, func(v SessionView) bool { return v.State == "awaiting_otp" })
	if _, err := s.Cancel(ctx, v.SessionID, 1); err != nil {
		t.Fatal(err)
	}
	input.RequestID = "new-request"
	next, err := s.Start(ctx, 1, input)
	if err != nil || next.SessionID == v.SessionID {
		t.Fatal("explicit new start not allowed", err)
	}
	waitStart(t, s, next.SessionID, func(v SessionView) bool { return v.State == "awaiting_otp" })
	_, _ = s.Cancel(ctx, next.SessionID, 1)
}

func TestStartRetryAfterReceiptExpired(t *testing.T) {
	ctx := t.Context()
	var sends atomic.Int32
	s, _ := registrationFixtureWithOverride(t, "main_app", func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/api/auth/native/send-otp" {
			sends.Add(1)
		}
		return false
	})
	input := StartInput{AsyncStart: true, RequestID: "lost-reply", EmailProvider: "manual", Email: "lost@gmail.com"}
	first, err := s.Start(ctx, 1, input)
	if err != nil {
		t.Fatal(err)
	}
	waitStart(t, s, first.SessionID, func(v SessionView) bool { return v.State == "awaiting_otp" })
	if _, err = s.Cancel(ctx, first.SessionID, 1); err != nil {
		t.Fatal(err)
	}
	other := NewService(s.registrar, s.pool, s.profiles, s.accounts, s.sessions, s.cipher, s.cfg)
	other.now = func() time.Time { return first.ExpiresAt.Add(time.Minute) }
	if err = other.recoverTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = other.Start(ctx, 1, input); !errors.Is(err, ErrSessionNotFound) || sends.Load() != 1 {
		t.Fatal("expired task must not replay or report pending", err, sends.Load())
	}
}
