package register

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
)

const unavailableWorkspace = `{"status":"unavailable","vm_resolution_issue":{"kind":"retryable"}}`
const assignedWorkspace = `{"status":"assigned","vm_id":"fixture","vm_name":"demo","endpoint_url":"wss://demo.example.org"}`

func TestWorkspaceResolution(t *testing.T) {
	for _, tc := range []struct {
		name                string
		status              int
		initial, next, code string
	}{
		{"assigned", 200, assignedWorkspace, "", ""},
		{"recovered", 200, unavailableWorkspace, assignedWorkspace, ""},
		{"retry exhausted", 200, unavailableWorkspace, unavailableWorkspace, "muse_workspace_retryable"},
		{"now none", 200, unavailableWorkspace, `{"status":"none"}`, "muse_workspace_missing"},
		{"preferred VM", 200, `{"status":"assigned","vms":[{"vm_id":"other","name":"other","endpoint_url":"wss://other.example.org"},{"is_preferred":true,"vm_id":"fixture","name":"demo","endpoint_url":"wss://demo.example.org"}]}`, "", ""},
		{"ambiguous", 200, `{"status":"assigned","vms":[{"vm_id":"a","name":"a","endpoint_url":"wss://a.example.org"},{"vm_id":"b","name":"b","endpoint_url":"wss://b.example.org"}]}`, "", "muse_session_failed"},
		{"explicit", 200, `{"status":"unavailable","vm_resolution_issue":{"kind":"explicit_unavailable"}}`, "", "muse_workspace_unavailable"},
		{"unknown", 200, `{"status":"unavailable"}`, "", "muse_session_failed"},
		{"business failure", 200, `{"status":"unavailable","vm_resolution_issue":{"kind":"retryable"},"success":false}`, "", "muse_session_failed"},
		{"challenge", 200, `{"status":"unavailable","vm_resolution_issue":{"kind":"retryable"},"checkpoint":true}`, "", "muse_session_failed"},
		{"denied", 403, unavailableWorkspace, "", "muse_session_failed"},
		{"rate limited", 429, unavailableWorkspace, "", "muse_session_failed"},
		{"bad gateway", 502, unavailableWorkspace, "", "muse_session_failed"},
		{"long backoff", 200, unavailableWorkspace, "", "muse_workspace_retryable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
				n := reads.Add(1)
				if req.Method != "GET" || req.URL.Path != "/api/session" {
					t.Error("unexpected side effect")
				}
				if n == 1 {
					if req.URL.RawQuery != "vm_state=live" {
						t.Error("missing live read")
					}
					if tc.name == "long backoff" {
						w.Header().Set("Retry-After", "300")
					}
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.initial)
					return
				}
				if n != 2 || tc.next == "" || req.URL.RawQuery != "" || req.Header.Get("Cache-Control") != "no-store" {
					t.Error("incorrect recovery")
				}
				io.WriteString(w, tc.next)
			})
			reg := r.NewRegistration("workspace", "", "", "", TaskProxy{})
			w, err := r.readWorkspace(t.Context(), reg)
			wantReads := int32(1)
			if tc.next != "" {
				wantReads++
			}
			if reads.Load() != wantReads {
				t.Fatalf("got %d reads, want %d", reads.Load(), wantReads)
			}
			if tc.code == "" {
				if err != nil || w.id != "fixture" || w.name != "demo" || w.endpoint != "wss://demo.example.org" {
					t.Fatal("workspace not recovered", err)
				}
				return
			}
			var problem *RegistrationError
			if !errors.As(err, &problem) || problem.Code != tc.code || problem.Upstream == nil || problem.Upstream.Source != "GET /api/session" || problem.Upstream.HTTPStatus() != tc.status {
				t.Fatal(tc.code, err)
			}
		})
	}
}

func TestWorkspaceRetryCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	r := pageTestRegistrar(t, func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); io.WriteString(w, unavailableWorkspace) })
	reg := r.NewRegistration("cancel", "", "", "", TaskProxy{})
	reg.Progress = func(step string) {
		if step == "workspace_rechecking" {
			cancel()
		}
	}
	if _, err := r.readWorkspace(ctx, reg); !errors.Is(err, context.Canceled) || calls.Load() != 1 {
		t.Fatal("cancelled retry", err, calls.Load())
	}
}

func TestHomeVMIDFallbackReadsOnboardingPage(t *testing.T) {
	var seen string
	r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
		seen = req.URL.Path + "?" + req.URL.RawQuery
		if req.Method != http.MethodGet || req.URL.Path != "/" || req.URL.RawQuery != "aymh_complete=1" {
			t.Error("unexpected fallback request", req.Method, req.URL.String())
			return
		}
		_, _ = io.WriteString(w, `<script>self.__next_f.push([1,"{\"vmId\":\"123e4567-e89b-12d3-a456-426614174000\"}"])</script>`)
	})
	reg := r.NewRegistration("home-vm", "", "", "", TaskProxy{})
	id, err := r.readHomeVMID(t.Context(), reg)
	if err != nil || id != "123e4567-e89b-12d3-a456-426614174000" || seen == "" {
		t.Fatalf("id=%q err=%v seen=%q", id, err, seen)
	}
}
