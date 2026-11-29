package quota

import (
	"time"

	"lyragate/internal/config"
)

// resolveFamily resolves resets and persists only when something changed.
func (c *Controller) resolveFamily(name string, f *family, now time.Time) {
	next := *f
	changed := false
	for _, b := range []*Bucket{&next.FiveHour, &next.Weekly} {
		if !b.ResetAt.IsZero() && !now.Before(b.ResetAt) {
			b.Fraction, b.ResetAt = 1, time.Time{}
			changed = true
		}
	}
	if next.Exhausted && !now.Before(next.RetryAt) {
		next.Exhausted, next.Bucket, next.RetryAt = false, "", time.Time{}
		changed = true
	}
	if changed && c.save(name, f, &next) != nil {
		return
	}
}

// refusal maps a failed mandatory poll: a hard verdict wins, otherwise the
// dispatch is refused as stale.
func refusal(f *family) error {
	if f.Unavailable {
		return ErrUnavailable
	}
	return ErrStale
}

func problem(f *family, now time.Time) error {
	v := viewAt(f, now)
	switch {
	case v.Unavailable:
		return ErrUnavailable
	case v.Cooling || !v.Cooldown.IsZero():
		return ErrCooling
	}
	return nil
}

// cacheFresh enforces the 60s floor between actual probes.
func (c *Controller) cacheFresh(f *family, now time.Time) bool {
	return !f.lastPoll.IsZero() && now.Sub(f.lastPoll) < config.QuotaCacheFloor
}
