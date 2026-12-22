package musereg

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

var errInvalidEnvelope = fmt.Errorf("%w: 无效的任务记录", ErrSessionStorage)
var errStaleCheckpoint = fmt.Errorf("%w: 任务状态已更新", ErrSessionStorage)

type loginDecisionStore interface {
	FinishLoginDecision(context.Context, accountdomain.AuthSession, accountdomain.Credential, string) error
}

// Keep the immutable owner, ID and deadline inside the authenticated data as
// well as in the storage index. An intact ciphertext must not be transferable
// to another row or become valid again by extending the outer expiry.
type sessionBinding struct {
	ID        string    `json:"id"`
	AdminID   uint64    `json:"adminId"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (p *sessionPayload) matches(session accountdomain.AuthSession) bool {
	if p == nil || p.Reg == nil {
		return false
	}
	if b := p.Binding; b != nil {
		return b.ID == session.ID && b.AdminID == session.AdminID && b.ExpiresAt.Equal(session.ExpiresAt)
	}
	// Legacy terminal summaries have no registration ID. A subsequent
	// write always upgrades the record to the bound format.
	return p.Reg.ID == "" || p.Reg.ID == session.ID
}

func (s *Service) sealSession(session *accountdomain.AuthSession, p *sessionPayload, now time.Time, summary bool) error {
	if !now.Before(session.ExpiresAt) && !(summary && terminal(p.Status)) {
		return ErrSessionNotFound
	}
	if session.ID == "" || session.AdminID == 0 || session.Provider != accountdomain.ProviderMuse ||
		session.Kind != sessionKind || !p.matches(*session) {
		return ErrSessionStorage
	}
	if _, ok := phases[p.Status]; !ok {
		return ErrSessionStorage
	}
	session.Finished = terminal(p.Status)
	p.UpdatedAt = now
	p.stripPrivateData()
	p.recordEvent()
	p.Binding = &sessionBinding{ID: session.ID, AdminID: session.AdminID, ExpiresAt: session.ExpiresAt}
	data, err := json.Marshal(p)
	if err != nil {
		return ErrSessionStorage
	}
	session.EncryptedState, err = s.cipher.Encrypt(string(data))
	if err != nil {
		return ErrSessionStorage
	}
	return nil
}

func (s *Service) loadSession(ctx context.Context, sessionID string, adminID uint64) (accountdomain.AuthSession, *sessionPayload, error) {
	if adminID == 0 {
		return accountdomain.AuthSession{}, nil, ErrSessionForbidden
	}
	session, err := s.sessions.Get(ctx, sessionID, s.now())
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return accountdomain.AuthSession{}, nil, ErrSessionNotFound
		}
		return accountdomain.AuthSession{}, nil, ErrSessionStorage
	}
	if session.ID != sessionID || session.Provider != accountdomain.ProviderMuse || session.Kind != sessionKind {
		return accountdomain.AuthSession{}, nil, ErrSessionNotFound
	}
	if session.AdminID != adminID {
		return accountdomain.AuthSession{}, nil, ErrSessionForbidden
	}
	row, p, err := s.decodeSession(session)
	if err == nil && !s.now().Before(session.ExpiresAt) && (!row.Finished || !terminal(p.Status)) {
		return accountdomain.AuthSession{}, nil, ErrSessionNotFound
	}
	return row, p, err
}

func (s *Service) decodeSession(session accountdomain.AuthSession) (accountdomain.AuthSession, *sessionPayload, error) {
	plain, err := s.cipher.Decrypt(session.EncryptedState)
	if err != nil {
		return accountdomain.AuthSession{}, nil, ErrSessionStorage
	}
	var payload sessionPayload
	// Legacy summaries lose reg.id during redaction; check it first.
	if err := json.Unmarshal([]byte(plain), &payload); err != nil || !payload.matches(session) {
		return accountdomain.AuthSession{}, nil, ErrSessionStorage
	}
	payload.revision = session.Revision
	payload.persistedStatus = payload.Status
	payload.stripPrivateData()
	return session, &payload, nil
}

func (s *Service) saveSession(ctx context.Context, session accountdomain.AuthSession, payload *sessionPayload) error {
	now := s.now()
	archive, durable := s.sessions.(expiredStore)
	expired := durable && !now.Before(session.ExpiresAt) && terminal(payload.Status)
	timedOut := expired && payload.Status == "failed" && payload.ErrorCode == "session_expired" && !terminal(payload.persistedStatus)
	if !timedOut && !payload.validTransition() {
		return ErrSessionDone
	}
	// Capture ownership before sealSession removes the reservation and
	// login consent. OTP dispatch alone never proves an address is free.
	expected := payload.ExpectedCredential
	recordID, change := payload.RecordID, terminalRecord(payload)
	owner := payload.Reservation
	if terminal(payload.Status) && payload.trackedAccess() && owner == "register:"+session.ID {
		change.MailboxID = payload.PoolID
		change.ReleaseMailbox = payload.LoginApproved && payload.AccountID == 0 &&
			payload.Status == "failed" && payload.ErrorCode == "account_not_found" &&
			payload.Upstream.HTTPStatus() == 200
		if payload.ReleaseBeforeSend && payload.Startup != nil && payload.Startup.SendingAt == 0 && payload.AccountID == 0 {
			change.ReleaseMailbox = true
		}
	}
	if err := s.sealSession(&session, payload, now, expired); err != nil {
		return err
	}
	session.Revision = payload.revision
	session.NextPollAt = time.Time{}
	if payload.Status == "reconciling" {
		session.NextPollAt = payload.UpdatedAt.Add(5 * time.Second)
	}
	var err error
	store, hasRecords := s.sessions.(recordStore)
	if hasRecords && change.Finish {
		change.Event.At = payload.UpdatedAt
		if timedOut {
			change.Event.At = session.ExpiresAt
		}
		change.ErrorCode = payload.ErrorCode
		// The shared upstream error also covers waitlists and identity checks.
		if change.ErrorCode == "geo_blocked" && (change.Result == "waitlist" || accountdomain.MuseOutcomeForResult(change.Result) == accountdomain.MuseCheckpoint) {
			change.ErrorCode = ""
		}
		if change.ErrorCode != "" {
			change.UpstreamStatus = payload.Upstream.HTTPStatus()
			change.EncryptedUpstream = s.sealUpstream(payload.Upstream)
		}
	}
	if hasRecords && change.Finish && change.MailboxID != 0 {
		owner = "" // settled in the same transaction as the terminal state
	}
	if expired {
		err = archive.FinishExpired(ctx, session, now, recordID, change)
	} else if hasRecords && change.Finish {
		err = store.FinishWithRecord(ctx, session, recordID, change)
	} else if store, ok := s.sessions.(loginDecisionStore); ok && payload.Kind == "login" && payload.Status == "done" && payload.Result == nil && expected != nil && payload.AccountID != 0 {
		credential := accountdomain.Credential{
			ID: payload.AccountID, Email: payload.Reg.Email, EncryptedState: expected.State,
			EncryptedAccessToken: expected.Primary, EncryptedRefreshToken: expected.Refresh,
		}
		err = store.FinishLoginDecision(ctx, session, credential, payload.RegistrationResult)
	} else {
		err = s.sessions.Update(ctx, session)
	}
	if err != nil {
		if errors.Is(err, repository.ErrConflict) {
			return errStaleCheckpoint
		}
		if errors.Is(err, repository.ErrNotFound) {
			return ErrSessionNotFound
		}
		return ErrSessionStorage
	}
	payload.revision++
	payload.persistedStatus = payload.Status
	if session.Finished && owner != "" {
		if change.ReleaseMailbox {
			return s.settle(owner, emailpool.Available, 0, "")
		}
		reason := cmp.Or(payload.ErrorCode, payload.RegistrationResult, payload.Status)
		if payload.Status == "blocked" && payload.RegistrationResult != "" {
			reason = payload.RegistrationResult
		}
		return s.settle(owner, emailpool.Review, 0, reason)
	}
	return nil
}

func (s *Service) createSession(ctx context.Context, session accountdomain.AuthSession, payload *sessionPayload) error {
	if err := s.sealSession(&session, payload, s.now(), false); err != nil {
		return ErrNewSessionStorage
	}
	if err := s.sessions.Create(ctx, session); err != nil {
		return ErrNewSessionStorage
	}
	payload.persistedStatus = payload.Status
	return nil
}
