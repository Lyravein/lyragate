package accounts

import "time"

// RecordUsage records one dispatched request and its known token usage. A new
// UTC day resets all daily counters; late evidence from an older day is rejected
// rather than rolling the day backward. Counter overflow never silently wraps.
func (r *Registry) RecordUsage(id string, at time.Time, inputTokens, outputTokens uint64) error {
	return r.accountChange(id, func(a *Account) error {
		if at.IsZero() {
			return ErrInvalidAccount
		}
		day := at.UTC().Format(time.DateOnly)
		d := a.data.Daily
		if d.Date > day {
			return ErrInvalidAccount
		}
		if d.Date != day {
			d = DailyUsage{Date: day}
		}
		if d.Requests == ^uint64(0) || inputTokens > ^uint64(0)-d.InputTokens || outputTokens > ^uint64(0)-d.OutputTokens {
			return ErrInvalidAccount
		}
		d.Requests++
		d.InputTokens += inputTokens
		d.OutputTokens += outputTokens
		a.data.Daily = d
		return nil
	})
}

// SetBench persists per-model evidence. It never benches an account or another
// model/family. A model remains excluded until its timestamp or owner clearance.
func (r *Registry) SetBench(id, model string, until time.Time) error {
	return r.accountChange(id, func(a *Account) error {
		if !nonblank(model) || until.IsZero() {
			return ErrInvalidAccount
		}
		if a.data.Bench == nil {
			a.data.Bench = make(map[string]Bench)
		}
		a.data.Bench[model] = Bench{Until: until.UTC()}
		return nil
	})
}

func (r *Registry) ClearBench(id, model string, ownerConfirmed bool) error {
	if !ownerConfirmed {
		return ErrInvalidTransition
	}
	return r.accountChange(id, func(a *Account) error {
		if _, exists := a.data.Bench[model]; !exists {
			return ErrNoChange
		}
		delete(a.data.Bench, model)
		return nil
	})
}
