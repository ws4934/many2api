package musereg

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

type registrationHistory interface {
	RecordRegistration(context.Context, account.MuseRegistrationSample) error
	RegistrationHistory(context.Context) ([]account.MuseRegistrationSample, map[account.MuseOutcome]int64, error)
}

type RegistrationReport struct {
	Totals RegistrationTotals  `json:"totals"`
	Groups []RegistrationGroup `json:"groups"`
}

type RegistrationTotals struct {
	Total        int64 `json:"total"`
	Successes    int64 `json:"successes"`
	Unsuccessful int64 `json:"unsuccessful"`
	Failures     int64 `json:"failures"`
	Blocked      int64 `json:"blocked"`
	Checkpoints  int64 `json:"checkpoints"`
	Waitlisted   int64 `json:"waitlisted"`
	SuccessRate  int64 `json:"successRate"`
}

func registrationTotals(counts map[account.MuseOutcome]int64) RegistrationTotals {
	totals := RegistrationTotals{Successes: counts[account.MuseProduct], Blocked: counts[account.MuseBlocked], Failures: counts[account.MuseFail], Checkpoints: counts[account.MuseCheckpoint], Waitlisted: counts[account.MuseWaitlist]}
	totals.Unsuccessful = totals.Blocked + totals.Failures + totals.Checkpoints + totals.Waitlisted
	totals.Total = totals.Successes + totals.Unsuccessful
	if totals.Total != 0 {
		totals.SuccessRate = (100*totals.Successes + totals.Total/2) / totals.Total
	}
	return totals
}

type RegistrationCell struct {
	Outcome    account.MuseOutcome `json:"outcome"`
	FinishedAt time.Time           `json:"finishedAt"`
}

type RegistrationGroup struct {
	ID          string             `json:"id"`
	Name        string             `json:"name"`
	Successes   int                `json:"successes"`
	SuccessRate int                `json:"successRate"`
	Results     []RegistrationCell `json:"results"`
}

// Fallback for sessions started before private registration records existed.
func (s *Service) recordRegistration(id string, reg *museregister.RegistrationState, saved bool) {
	if reg != nil {
		s.recordOutcome(id, reg, recordResult(reg, saved))
	}
}

func (s *Service) recordOutcome(id string, reg *museregister.RegistrationState, result string) {
	store, ok := s.sessions.(registrationHistory)
	if !ok || reg.TaskProxy == nil || reg.TaskProxy.GroupID == "" {
		return
	}
	outcome := account.MuseOutcomeForResult(result)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := store.RecordRegistration(ctx, account.MuseRegistrationSample{
		TaskID: id, GroupID: reg.TaskProxy.GroupID, GroupName: reg.TaskProxy.GroupName, Outcome: outcome, FinishedAt: s.now(),
	}); err != nil {
		s.logger.Error("muse_registration_statistics_write_failed")
	}
}

func (s *Service) RegistrationStats(ctx context.Context) (RegistrationReport, error) {
	store, ok := s.sessions.(registrationHistory)
	if !ok {
		return RegistrationReport{}, errors.New("注册统计存储不可用")
	}
	rows, counts, err := store.RegistrationHistory(ctx)
	if err != nil {
		return RegistrationReport{}, err
	}
	groups := make([]RegistrationGroup, 0)
	index := make(map[string]int)
	for _, row := range rows {
		if row.GroupID == "" {
			continue
		}
		i, ok := index[row.GroupID]
		if !ok {
			i = len(groups)
			index[row.GroupID] = i
			groups = append(groups, RegistrationGroup{ID: row.GroupID, Name: row.GroupName})
		}
		g := &groups[i]
		if len(g.Results) >= account.MuseOutcomeWindow {
			continue
		}
		g.Results = append(g.Results, RegistrationCell{Outcome: row.Outcome, FinishedAt: row.FinishedAt})
		if row.Outcome == account.MuseProduct {
			g.Successes++
		}
	}
	for i := range groups {
		g := &groups[i]
		slices.Reverse(g.Results)
		n := len(g.Results)
		g.SuccessRate = (100*g.Successes + n/2) / n
	}
	return RegistrationReport{Groups: groups, Totals: registrationTotals(counts)}, nil
}
