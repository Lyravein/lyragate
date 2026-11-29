package quota

import (
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/config"
)

// save persists and then installs next.
func (c *Controller) save(name string, f *family, next *family) error {
	if err := c.persist.UpdateQuota(c.account, name, toAccounts(next)); err != nil {
		return ErrPersist
	}
	*f = *next
	return nil
}

func toAccounts(f *family) accounts.QuotaObservation {
	return accounts.QuotaObservation{
		RemainingFraction: f.FiveHour.Fraction,
		ObservedAt:        f.Observed,
		ResetAt:           f.FiveHour.ResetAt,
		Weekly: &accounts.QuotaBucket{
			RemainingFraction: f.Weekly.Fraction,
			ResetAt:           f.Weekly.ResetAt,
		},
		Exhausted: f.Exhausted,
	}
}

// settle applies a conclusive observation to next and clears completion
// overlays that the new data supersedes. A zero-fraction observation is
// recorded as exhausted with RetryAt from the tightest bucket reset time.
func (f *family) settle(o Observation) {
	f.FiveHour, f.Weekly, f.Observed = o.FiveHour, o.Weekly, o.At.UTC()
	f.Unavailable = false
	f.failures = 0
	least := tightest(f, o.At)
	if least >= config.QuotaStopFraction {
		f.Exhausted, f.Bucket, f.RetryAt = false, "", time.Time{}
		f.RateUntil = time.Time{}
		return
	}
	if least == 0 {
		bucket := f.tight(o.At)
		f.Exhausted = true
		f.Bucket = bucket
		if b := f.bucket(bucket); b != nil && !b.ResetAt.IsZero() && b.ResetAt.After(o.At) {
			f.RetryAt = b.ResetAt.UTC()
		} else {
			f.RetryAt = o.At.UTC().Add(ExhaustCooldown)
		}
	}
}

func (c *Controller) observe(name string, o Observation, now time.Time) error {
	if !o.Complete() {
		return ErrInvalid
	}
	if o.At.IsZero() {
		o.At = now
	}
	f := c.state(name)
	if f.Observed.After(o.At) {
		return ErrInvalid
	}
	next := *f
	next.settle(o)
	return c.save(name, f, &next)
}

// Observe applies a conclusive probe result directly (used by admin probes and
// tests). Inconclusive results change nothing and return ErrInvalid.
func (c *Controller) Observe(name string, o Observation) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.observe(name, o, c.now())
}

// Declare records an upstream QUOTA_EXHAUSTED for the tightest open bucket and
// starts the exhaustion cooldown using that bucket's reset (or the default).
func (c *Controller) Declare(name string) (time.Time, error) {
	return c.DeclareWithHint(name, time.Time{})
}

// DeclareWithHint records an upstream QUOTA_EXHAUSTED, preferring an explicit
// upstream reset hint when valid, then the tightest open bucket's reset, and
// falling back to ExhaustCooldown (60s).
func (c *Controller) DeclareWithHint(name string, resetAt time.Time) (time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	f := c.state(name)
	c.resolveFamily(name, f, now)
	bucket := f.tight(now)
	b := f.bucket(bucket)
	if b == nil {
		return time.Time{}, ErrInvalid
	}
	next := *f
	next.Exhausted, next.Bucket = true, bucket
	switch {
	case !resetAt.IsZero() && resetAt.After(now):
		next.RetryAt = resetAt.UTC()
	case !b.ResetAt.IsZero():
		next.RetryAt = b.ResetAt
	default:
		next.RetryAt = now.Add(ExhaustCooldown)
	}
	if err := c.save(name, f, &next); err != nil {
		return time.Time{}, err
	}
	return next.RetryAt, nil
}

// RateLimit starts the short RPM cooldown.
func (c *Controller) RateLimit(name string) (time.Time, error) {
	return c.RateLimitWithHint(name, time.Time{})
}

// RateLimitWithHint starts the short RPM cooldown using an upstream reset hint
// when valid, falling back to SoftRateLimitCooldown (2s).
func (c *Controller) RateLimitWithHint(name string, resetAt time.Time) (time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	f := c.state(name)
	next := *f
	if !resetAt.IsZero() && resetAt.After(now) {
		next.RateUntil = resetAt.UTC()
	} else {
		next.RateUntil = now.Add(SoftRateLimitCooldown)
	}
	if err := c.save(name, f, &next); err != nil {
		return time.Time{}, err
	}
	return next.RateUntil, nil
}

// ApplyError consumes a classified upstream quota error and applies its reset
// hint (or the class default if no hint was present).
func (c *Controller) ApplyError(name string, err *accounts.UpstreamError) (time.Time, error) {
	if err == nil || err.Kind != accounts.KindQuotaExhausted {
		return time.Time{}, ErrInvalid
	}
	hint := err.ResetAt
	if hint.IsZero() && err.RetryAfter > 0 {
		hint = c.now().Add(err.RetryAfter)
	}
	if err.Exhausted {
		return c.DeclareWithHint(name, hint)
	}
	return c.RateLimitWithHint(name, hint)
}

// Record counts one dispatched request and enforces the adaptive cadence. It
// returns an admission error before dispatch, or ErrStale when a required
// preflight poll failed.
func (c *Controller) Record(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	f := c.state(name)
	c.resolveFamily(name, f, now)
	if p := problem(f, now); p != nil {
		return p
	}
	f.requests++
	if c.needsPoll(f, now) {
		if c.pacing.Busy(c.account) {
			if f.high(now) && now.Sub(f.Observed) <= config.QuotaBusyMaxAge {
				f.followUp = true
				return nil
			}
			if !c.pollLocked(name, f, now) {
				return refusal(f)
			}
		} else if !c.pollLocked(name, f, now) {
			if f.followUp || !f.high(now) || f.Unavailable {
				return refusal(f)
			}
		} else {
			f.followUp = false
		}
	}
	return nil
}

// Preflight forces an on-demand poll (subject to the 60s floor). It is the path
// that can clear a cooldown or an unavailable verdict with newer data.
func (c *Controller) Preflight(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	f := c.state(name)
	c.resolveFamily(name, f, now)
	if c.cacheFresh(f, now) {
		return nil
	}
	f.lastBad = nil
	if !c.pollLocked(name, f, now) {
		if f.lastBad == ErrInvalid {
			return ErrInvalid
		}
		return ErrStale
	}
	return nil
}

// needsPoll: missing data polls once; an observation older than 5m forces a
// preflight (and a failed one turns the family unavailable); otherwise the
// count cadence applies (high: every 20, low: every 5).
func (c *Controller) needsPoll(f *family, now time.Time) bool {
	if f.Observed.IsZero() {
		return true
	}
	if now.Sub(f.Observed) > config.QuotaPreflightAge && f.requests > 0 {
		return true
	}
	// Staleness beyond the hard limit counts as an active session: a family
	// that is being asked to serve cannot keep trusting old data.
	if now.Sub(f.Observed) > config.QuotaStaleWarningMax {
		return true
	}
	if !f.high(now) {
		return f.requests > 0 && f.requests%config.QuotaPollLowRequests == 0
	}
	return f.requests > 0 && f.requests%config.QuotaPollHighRequestMax == 0
}

func (c *Controller) pollLocked(name string, f *family, now time.Time) bool {
	if c.cacheFresh(f, now) {
		return true
	}
	next := *f
	next.lastPoll = now
	o, err := c.probe(c.account, name)
	at := o.At
	if at.IsZero() {
		at = now
	}
	conclusive := err == nil && o.Complete() && !at.Before(f.Observed)
	if !conclusive {
		next.failures++
		reason := "inconclusive observation"
		if err != nil {
			reason = err.Error()
		} else if err == nil {
			next.lastBad = ErrInvalid
			if !o.Complete() {
				reason = "incomplete quota observation"
			} else if at.Before(f.Observed) {
				reason = "stale quota observation timestamp"
			}
		}
		if next.failures >= c.maxFails || (!next.Observed.IsZero() && now.Sub(next.Observed) > config.QuotaBusyMaxAge) {
			next.Unavailable = true
		}
		*f = next
		if c.onPollError != nil {
			c.onPollError(c.account, name, reason, next.failures, next.Unavailable)
		}
		return false
	}
	o.At = at
	next.settle(o)
	next.Unavailable = false
	if c.save(name, f, &next) != nil {
		if c.onPollError != nil {
			c.onPollError(c.account, name, "quota persistence failed", next.failures, next.Unavailable)
		}
		return false
	}
	return true
}

// Wake runs a pending follow-up once pacing is free, never without a mark.
func (c *Controller) Wake(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wake(name, c.now())
}

func (c *Controller) wake(name string, now time.Time) {
	f := c.states[name]
	if f == nil || !f.followUp || c.pacing.Busy(c.account) {
		return
	}
	c.resolveFamily(name, f, now)
	if problem(f, now) != nil {
		return
	}
	if c.pollLocked(name, f, now) {
		f.followUp = false
	}
}

// Acquire marks an activity. A stale family may take a gate-held poll slot now;
// otherwise a failed poll arms a one-shot follow-up.
func (c *Controller) Acquire(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	f := c.state(name)
	c.resolveFamily(name, f, now)
	if problem(f, now) != nil || c.cacheFresh(f, now) || f.followUp || !c.needsPoll(f, now) {
		return
	}
	if c.pacing.Busy(c.account) && c.pacing.Acquire(c.account) {
		f.gateHeld = true
		if !c.pollLocked(name, f, now) {
			c.pacing.Release(c.account)
			f.gateHeld = false
		}
	} else if !c.pollLocked(name, f, now) && f.high(now) {
		f.followUp = true
	}
}

// Busy arms one follow-up for a high family whose data is 5m-20m old.
func (c *Controller) Busy(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	f := c.states[name]
	if f == nil {
		return
	}
	c.resolveFamily(name, f, now)
	if f.high(now) && now.Sub(f.Observed) > config.QuotaPreflightAge && now.Sub(f.Observed) <= config.QuotaBusyMaxAge {
		f.followUp = true
	}
}

// Release ends an activity, releasing a gate-held slot and running a pending
// follow-up once pacing is free.
func (c *Controller) Release(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f := c.states[name]
	if f == nil {
		return
	}
	if f.gateHeld {
		c.pacing.Release(c.account)
		f.gateHeld = false
	}
	c.wake(name, c.now())
}
