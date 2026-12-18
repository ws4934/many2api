package gateway

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

const maxImagePreparationAttempts = 3

func (s *Service) logImagePreparationFailure(ctx context.Context, requestID, model string, accountID uint64, err error) {
	attrs := []any{"request_id", requestID, "provider", account.ProviderChatGPT, "account_id", accountID, "model", model, "stage", "prepare", "error", err}
	var stage *provider.ImageStageError
	if errors.As(err, &stage) {
		attrs = append(attrs, "duration_ms", stage.DurationMS)
	}
	s.logger.WarnContext(ctx, provider.ImagePrepareUnavailable, attrs...)
}

// Web image preparation and alpha output are independent of login health,
// Codex and chat. Only actual image work probes recovery; no synthetic draws.
type webImageHealth struct {
	mu      sync.Mutex
	states  map[uint64]webImageState
	pruneAt time.Time
}
type webImageState struct {
	prepareFailures, alphaFailures           int
	blockedUntil, deprioritizeUntil, updated time.Time
	probing                                  bool
}
type transparentImageKey struct{}

func withImageBackground(ctx context.Context, background string) context.Context {
	if background == "transparent" {
		return context.WithValue(ctx, transparentImageKey{}, true)
	}
	return ctx
}

func (h *webImageHealth) filter(ctx context.Context, s *selectionSession, now time.Time) (int, time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.states) == 0 {
		return 0, time.Time{}
	}
	transparent := ctx.Value(transparentImageKey{}) == true
	n := 0
	var next time.Time
	var lower []int
	eligible := s.normalCandidates[:0]
	for _, i := range s.normalCandidates {
		state := h.states[s.values[i].Credential.ID]
		switch {
		case now.Before(state.blockedUntil) || state.probing:
			n++
			next = earlierFuture(next, state.blockedUntil, now)
		case transparent && now.Before(state.deprioritizeUntil):
			lower = append(lower, i)
		default:
			eligible = append(eligible, i)
		}
	}
	// Output quality is a preference, not an entitlement restriction.
	if len(eligible) == 0 {
		eligible = lower
	}
	s.normalCandidates = eligible
	return n, next
}

// Check again under the lease: another concurrent request may have opened
// the circuit since selection. Only one worker gets the first recovery try.
func (h *webImageHealth) begin(id uint64, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	state := h.states[id]
	if state.probing || now.Before(state.blockedUntil) {
		return false
	}
	if !state.blockedUntil.IsZero() {
		state.probing = true
		h.states[id] = state
	}
	return true
}

func (h *webImageHealth) observe(id uint64, err error, accepted, transparent bool, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if now.After(h.pruneAt) {
		for key, v := range h.states {
			if now.Sub(v.updated) > time.Hour {
				delete(h.states, key)
			}
		}
		h.pruneAt = now.Add(15 * time.Minute)
	}
	state := h.states[id]
	state.probing = false
	if now.Sub(state.updated) > 30*time.Minute {
		state = webImageState{}
	}
	switch {
	case errors.Is(err, provider.ErrImagePrepareUnavailable):
		state.prepareFailures++
		if state.prepareFailures >= 2 {
			delay := min(15*time.Minute, 2*time.Minute<<min(state.prepareFailures-2, 3))
			state.blockedUntil = now.Add(delay)
		}
	case accepted || errors.Is(err, provider.ErrImageBackgroundMismatch):
		state.prepareFailures = 0
		state.blockedUntil = time.Time{}
		if transparent {
			if errors.Is(err, provider.ErrImageBackgroundMismatch) {
				state.alphaFailures++
				if state.alphaFailures >= 2 {
					state.deprioritizeUntil = now.Add(10 * time.Minute)
				}
			} else if err == nil {
				state.alphaFailures = 0
				state.deprioritizeUntil = time.Time{}
			}
		}
	}
	if state.prepareFailures == 0 && state.alphaFailures == 0 {
		delete(h.states, id)
		return
	}
	state.updated = now
	if h.states == nil {
		h.states = make(map[uint64]webImageState)
	}
	h.states[id] = state
}
