package musereg

import (
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/infra/runtime/memory"
)

// A repeated click received while a mutation is in flight must observe its
// checkpoint, not queue behind the HTTP request and apply to the next prompt.
func TestCommandInFlight(t *testing.T) {
	for _, phase := range []string{"resending", "confirming"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			entered, release := make(chan struct{}), make(chan struct{})
			var sends, confirms atomic.Int32
			s, _ := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/auth/native/send-otp":
					if sends.Add(1) == 2 {
						close(entered)
						<-release
					}
					w.WriteHeader(201)
					io.WriteString(w, `{"registration_state":"otp_sent","flow":"register"}`)
				case "/api/auth/native/confirm-otp":
					if confirms.Add(1) == 1 {
						close(entered)
						<-release
					}
					io.WriteString(w, selectionReply)
				default:
					return false
				}
				return true
			})
			initial, err := s.Start(ctx, 1, StartInput{EmailProvider: "manual", Email: "command@gmail.com"})
			if err != nil || initial.State != "awaiting_otp" {
				t.Fatal(initial.State, err)
			}
			send := func() (SessionView, error) {
				if phase == "resending" {
					return s.ResendOTP(ctx, initial.SessionID, 1)
				}
				return s.SubmitOTP(ctx, initial.SessionID, 1, "123456")
			}
			type reply struct {
				v   SessionView
				err error
			}
			run := func() <-chan reply {
				c := make(chan reply, 1)
				go func() { v, err := send(); c <- reply{v, err} }()
				return c
			}
			first := run()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				close(release)
				t.Fatal("mutation not started")
			}
			second := run()
			var duplicate reply
			select {
			case duplicate = <-second:
				close(release)
			case <-time.After(time.Second):
				close(release)
				duplicate = <-second
				t.Error("duplicate queued behind the upstream operation")
			}
			primary := <-first
			if !errors.Is(duplicate.err, ErrSessionDone) || duplicate.v.State != phase || len(duplicate.v.Actions) > 0 {
				t.Errorf("duplicate: %s %v, sends=%d confirms=%d", duplicate.v.State, duplicate.err, sends.Load(), confirms.Load())
			}
			if primary.err != nil || sends.Load()+confirms.Load() != 2 {
				t.Fatal(primary.v.State, primary.err, sends.Load(), confirms.Load())
			}
			if _, err := s.Cancel(ctx, initial.SessionID, 1); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// An older poll may deliver a code or time out after a resend has restored
// exactly the same phase. Neither result belongs to the new revision.
func TestLateWorkerCannotConsumeResentPrompt(t *testing.T) {
	ctx := t.Context()
	s, session, p := storageFixture(t, memory.NewDeviceSessionStore())
	p.Status = "auto_waiting"
	if err := s.createSession(ctx, session, p); err != nil {
		t.Fatal(err)
	}
	old := p.revision
	for _, step := range []string{"resending", "auto_waiting"} {
		p.Status = step
		if err := s.saveSession(ctx, session, p); err != nil {
			t.Fatal(err)
		}
	}
	s.endPolling(session.ID, session.AdminID, old, "otp_timeout")
	view, err := s.executeCommand(ctx, session.ID, session.AdminID, sessionCommand{action: submitCode, value: "123456", automatic: true, revision: old})
	if !errors.Is(err, ErrSessionDone) || view.State != "auto_waiting" || view.ManualFallback {
		t.Fatal(view.State, err)
	}
	s.endPolling(session.ID, session.AdminID, p.revision, "otp_timeout")
	view, err = s.Get(ctx, session.ID, session.AdminID)
	if err != nil || !view.ManualFallback || view.State != "awaiting_otp" {
		t.Fatal(view.State, err)
	}
}
