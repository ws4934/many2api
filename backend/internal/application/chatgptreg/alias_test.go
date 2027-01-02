package chatgptreg

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/persistence/relational"
	chatgptregister "github.com/chenyme/grok2api/backend/internal/infra/provider/chatgpt/register"
)

func aliasService(t *testing.T, baseURL string) *Service {
	t.Helper()
	db, err := relational.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "alias.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.InitializeSchema(t.Context()); err != nil {
		t.Fatal(err)
	}
	return NewService(chatgptregister.NewRegistrar(), relational.NewEmailPoolRepository(db), nil, nil, infraegress.NewManager(nil, nil), Config{
		OmniMailBaseURL: baseURL, OmniMailEmail: "a@example.com", OmniMailPassword: "pw", ICloudForward: "f@example.com", ICloudAccountID: "one",
	})
}

func TestSettleAlias(t *testing.T) {
	for name, tc := range map[string]struct {
		committed bool
		accountID uint64
		want      emailpool.AliasCounts
		settled   bool
	}{
		"before submission": {false, 0, emailpool.AliasCounts{Available: 1}, false},
		"outcome unknown":   {true, 0, emailpool.AliasCounts{Used: 1, Review: 1}, true},
		"account saved":     {true, 9, emailpool.AliasCounts{Used: 1}, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := aliasService(t, "http://127.0.0.1:1")
			ctx := t.Context()
			if _, err := s.pool.SyncICloudAliases(ctx, []string{"one@icloud.com"}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.pool.ClaimICloudAlias(ctx, "task"); err != nil {
				t.Fatal(err)
			}
			if err := s.pool.ProtectReservation(ctx, "task", time.Now().UTC().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			// A running task keeps exclusive ownership of its address.
			if settled, err := s.aliasSettled(ctx, "one@icloud.com"); err != nil || settled {
				t.Fatalf("running: settled=%v err=%v", settled, err)
			}
			s.settleAlias("task", tc.committed, tc.accountID)
			if got, err := s.pool.ICloudAliasCounts(ctx); err != nil || got != tc.want {
				t.Fatalf("counts = %+v err=%v", got, err)
			}
			if settled, err := s.aliasSettled(ctx, "One@iCloud.com"); err != nil || settled != tc.settled {
				t.Fatalf("settled = %v err=%v", settled, err)
			}
		})
	}
}

func TestFailureBeforeSubmissionReleasesAlias(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/token":
			_, _ = w.Write([]byte(`{"accessToken":"tok","expiresIn":900}`))
		case "/api/icloud/aliases":
			_, _ = w.Write([]byte(`{"aliases":[{"email":"one@icloud.com","active":true}]}`))
		default:
			w.WriteHeader(http.StatusInternalServerError) // inbox baseline fails
		}
	}))
	defer server.Close()
	s := aliasService(t, server.URL)
	view, err := s.Start(t.Context(), 1, StartInput{EmailProvider: "icloud"})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		active := s.active
		s.mu.Unlock()
		if active == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("task did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := s.Get(view.ID)
	if got.State != "failed" || got.Email != "one@icloud.com" {
		t.Fatalf("task = %+v", got)
	}
	if counts, err := s.pool.ICloudAliasCounts(t.Context()); err != nil || counts != (emailpool.AliasCounts{Available: 1}) {
		t.Fatalf("counts = %+v err=%v", counts, err)
	}
}
