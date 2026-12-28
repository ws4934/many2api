package musereg

import (
	"context"
	"time"
)

// One account per tick, so a group that lapsed together is not signed in at
// the same moment.
const loginRecoveryInterval = 30 * time.Second

// recoverLogins restores refused accounts from their remembered device. It
// never requests an email code: that needs the administrator's own action.
func (s *Service) recoverLogins(ctx context.Context) {
	tried := map[uint64]time.Time{}
	ticker := time.NewTicker(loginRecoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.recoverNextLogin(ctx, tried)
		}
	}
}

// recoverNextLogin tries at most one account, and each lapse only once.
func (s *Service) recoverNextLogin(ctx context.Context, tried map[uint64]time.Time) {
	ids, err := s.accounts.RejectedMuseAccounts(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Warn("muse_login_recovery_list_failed", "error", err)
		}
		return
	}
	for _, id := range ids {
		c, _, err := s.accounts.GetCredentialState(ctx, id)
		if err != nil || !c.Enabled || c.ReauthMarkedAt == nil || tried[id].Equal(*c.ReauthMarkedAt) {
			continue
		}
		tried[id] = *c.ReauthMarkedAt
		if err := s.accounts.RecoverMuseLogin(ctx, id); err != nil {
			s.logger.Warn("muse_login_recovery_failed", "account_id", id, "reason", err.Error())
		} else {
			s.logger.Info("muse_login_recovered", "account_id", id)
		}
		return
	}
}
