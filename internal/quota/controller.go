// Package quota owns adaptive per-family quota polling and the read-only view
// used by pacing and dispatch. It never mutates accounts or the store itself:
// an injected Persist (normally an adapter over accounts.Registry.UpdateQuota)
// receives conclusive observations and overlay changes. A probe is conclusive
// only when well-formed; ambiguous, empty or unknown probes never change
// fraction, cooldown or account state.
//
// State model:
//   - Each family has a 5h and a weekly Bucket (fraction plus reset time). A
//     zero reset is an unknown reset, never an implicit full reset.
//   - cooling is derived, not stored: a family cools while its tightest
//     fraction is strictly below 10%, while an explicit upstream exhaustion
//     declaration is active, or during the short RPM cooldown.
//   - Cooling clears only at a reset boundary or when a conclusive observation
//     lands at or above 10%.
//   - unavailable is the hard polling verdict: 3 consecutive failed polls, or
//     data older than 20m during an active session.
package quota

import (
	"math"
	"sync"
	"time"

	"lyragate/internal/config"
)

// Controller tracks one account. Public methods are safe for concurrent use.
type Controller struct {
	account     string
	clock       func() time.Time
	pacing      Pacing
	probe       Probe
	persist     Persist
	maxFails    int
	onPollError func(account, family, reason string, failures int, unavailable bool)

	mu     sync.Mutex
	states map[string]*family
}

// SetOnPollFailure registers an optional callback invoked when a quota poll
// fails or yields an inconclusive observation.
func (c *Controller) SetOnPollFailure(fn func(account, family, reason string, failures int, unavailable bool)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onPollError = fn
}

type family struct {
	FamilyState
	requests int
	failures int
	followUp bool
	gateHeld bool
	lastPoll time.Time
	lastOK   time.Time
	lastBad  error
}

// New builds a controller; a nil snapshot starts empty and nil pacing is Blind.
func New(account string, snapshot Snapshot, clock func() time.Time, pacing Pacing, probe Probe, persist Persist) (*Controller, error) {
	if account == "" || clock == nil || probe == nil || persist == nil {
		return nil, ErrInvalid
	}
	if pacing == nil {
		pacing = Blind{}
	}
	c := &Controller{account: account, clock: clock, pacing: pacing, probe: probe,
		persist: persist, maxFails: config.QuotaPollFailureLimit, states: map[string]*family{}}
	if err := c.restore(snapshot); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Controller) restore(s Snapshot) error {
	states := make(map[string]*family, len(s.Families))
	for name, fs := range s.Families {
		if name == "" || !fs.FiveHour.valid() || !fs.Weekly.valid() ||
			(fs.Exhausted && fs.Bucket != FiveHour && fs.Bucket != Weekly) {
			return ErrInvalid
		}
		states[name] = &family{FamilyState: fs}
	}
	c.states = states
	return nil
}

// Restore replaces in-memory state with a persisted snapshot.
func (c *Controller) Restore(s Snapshot) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.restore(s)
}

// Snapshot returns restorable state, stripping memory-only fields.
func (c *Controller) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := Snapshot{Families: make(map[string]FamilyState, len(c.states))}
	for name, f := range c.states {
		out.Families[name] = f.FamilyState
	}
	return out
}

func (c *Controller) state(name string) *family {
	if f := c.states[name]; f != nil {
		return f
	}
	f := &family{FamilyState: FamilyState{FiveHour: Bucket{Fraction: 1}, Weekly: Bucket{Fraction: 1}}}
	c.states[name] = f
	return f
}

func (c *Controller) now() time.Time { return c.clock().UTC() }

// View reports the effective state. It never polls and never invents a
// declaration.
func (c *Controller) View(name string) View {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	f := c.state(name)
	c.resolveFamily(name, f, now)
	return viewAt(f, now)
}

// Families reports every known family for admin or health output.
func (c *Controller) Families() map[string]FamilyView {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	out := make(map[string]FamilyView, len(c.states))
	for name, f := range c.states {
		c.resolveFamily(name, f, now)
		v := viewAt(f, now)
		out[name] = FamilyView{Fraction: v.Fraction, Warning: v.Warning(), Observed: v.Observed,
			FiveHour: v.FiveHour, Weekly: v.Weekly, Cooling: v.Cooling, Exhausted: v.Exhausted,
			Unavailable: v.Unavailable, Cooldown: v.Cooldown, Available: v.Available()}
	}
	return out
}

func viewAt(f *family, now time.Time) View {
	v := View{FiveHour: f.FiveHour, Weekly: f.Weekly, Observed: f.Observed,
		Exhausted: f.Exhausted, Bucket: f.Bucket, RateUntil: f.RateUntil,
		RetryAt: f.RetryAt, Unavailable: f.Unavailable, Fraction: tightest(f, now)}
	if v.Fraction < 0 && f.Exhausted {
		v.Fraction = 0
	}
	// Overlays report only while still active.
	if f.RetryAt.After(now) {
		v.RetryAt = f.RetryAt
		v.Cooldown = f.RetryAt
	}
	if f.RateUntil.After(now) && f.RateUntil.After(v.Cooldown) {
		v.RateUntil = f.RateUntil
		v.Cooldown = f.RateUntil
	}
	v.Cooling = (f.Exhausted && f.RetryAt.After(now)) || (v.Fraction >= 0 && v.Fraction < config.QuotaStopFraction)
	return v
}

// tightest is the smallest fraction among buckets still open at now.
func tightest(f *family, now time.Time) float64 {
	least := -1.0
	for _, b := range []Bucket{f.FiveHour, f.Weekly} {
		if !b.known() || !b.open(now) {
			continue
		}
		if least < 0 || b.Fraction < least {
			least = b.Fraction
		}
	}
	return least
}

func (f *family) high(now time.Time) bool {
	least := math.Inf(1)
	for _, b := range []Bucket{f.FiveHour, f.Weekly} {
		if !b.known() || !b.open(now) {
			continue
		}
		if b.Fraction < least {
			least = b.Fraction
		}
	}
	return least > config.QuotaWarningFraction
}

func (f *family) tight(now time.Time) BucketName {
	five, week := f.FiveHour, f.Weekly
	if week.known() && week.open(now) && (!five.known() || !five.open(now) || week.Fraction < five.Fraction) {
		return Weekly
	}
	return FiveHour
}

func (f *family) bucket(name BucketName) *Bucket {
	switch name {
	case Weekly:
		return &f.Weekly
	case FiveHour:
		return &f.FiveHour
	}
	return nil
}
