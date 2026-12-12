package provider

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

type videoStageStatusError struct{ status int }

func (e videoStageStatusError) Error() string       { return http.StatusText(e.status) }
func (e videoStageStatusError) HTTPStatusCode() int { return e.status }

func TestVideoCreateFailureStageIsFailClosed(t *testing.T) {
	if stage := VideoCreateFailureStage(errors.New("connection reset after write")); stage != VideoStageSubmitted {
		t.Fatalf("transport failure stage = %q", stage)
	}
	if stage := VideoCreateFailureStage(fmt.Errorf("wrapped: %w", videoStageStatusError{status: http.StatusTooManyRequests})); stage != VideoStageCreate {
		t.Fatalf("explicit 429 stage = %q", stage)
	}
	if stage := VideoCreateFailureStage(ErrUnauthorized); stage != VideoStageCreate {
		t.Fatalf("explicit unauthorized stage = %q", stage)
	}
	if stage := VideoCreateFailureStage(videoStageStatusError{status: http.StatusInternalServerError}); stage != VideoStageSubmitted {
		t.Fatalf("explicit 500 stage = %q", stage)
	}
}

func TestVideoCreateFailureNeverRetriesWhenCheckpointClearFails(t *testing.T) {
	storageErr := errors.New("checkpoint storage unavailable")
	err := VideoCreateFailed(VideoRequest{SaveCheckpoint: func(string) error { return storageErr }}, videoStageStatusError{status: http.StatusTooManyRequests})
	if stage, _ := VideoErrorStage(err); stage != VideoStageSubmitted || !errors.Is(err, storageErr) {
		t.Fatalf("failed durable clear must remain submitted: %v", err)
	}
}

func TestLoadVideoCheckpointOnlyResumesWithProviderKey(t *testing.T) {
	for _, tc := range []struct {
		raw, want string
		uncertain bool
	}{
		{"", "", false}, {"{}", "", false}, {`{"request_id":"accepted"}`, "accepted", false},
		{`{"submitting":true}`, "", true}, {`{"request_id":"  "}`, "", true}, {`{"thread":"foreign"}`, "", true},
		{`null`, "", true}, {`{"request_id":"accepted",`, "", true},
	} {
		var cp struct {
			ID string `json:"request_id"`
		}
		r := VideoRequest{Checkpoint: tc.raw}
		err := r.LoadCheckpoint(&cp, &cp.ID)
		stage, _ := VideoErrorStage(err)
		if tc.uncertain && stage != VideoStageSubmitted || !tc.uncertain && (err != nil || cp.ID != tc.want) {
			t.Errorf("checkpoint %q: stage=%q id=%q err=%v", tc.raw, stage, cp.ID, err)
		}
	}
}
