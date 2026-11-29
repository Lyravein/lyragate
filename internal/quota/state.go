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
	"errors"
	"math"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/config"
)

// BucketName identifies one upstream quota window.
type BucketName string

const (
	FiveHour BucketName = "five_hour"
	Weekly   BucketName = "weekly"
)

// Cooldowns for the two failure classes. They are used only when the upstream
// supplied no reset time; a real reset always wins.
const (
	SoftRateLimitCooldown = 2 * time.Second
	ExhaustCooldown       = 60 * time.Second
)

// Bucket is one quota window.
type Bucket struct {
	Fraction float64   `json:"fraction"`
	ResetAt  time.Time `json:"reset_at"`
}

func (b Bucket) valid() bool {
	return !math.IsNaN(b.Fraction) && !math.IsInf(b.Fraction, 0) && b.Fraction >= 0 && b.Fraction <= 1
}

// known reports whether the bucket carries data. A zero fraction with no reset
// is indistinguishable from "not started", so it is not evidence.
func (b Bucket) known() bool { return b.Fraction > 0 || !b.ResetAt.IsZero() }

func (b Bucket) open(now time.Time) bool {
	return now.IsZero() || b.ResetAt.IsZero() || now.Before(b.ResetAt)
}

// Observation is one probe result. At is the observation time; zero means the
// controller clock.
type Observation struct {
	FiveHour Bucket
	Weekly   Bucket
	At       time.Time
}

// Complete reports whether the probe carried usable data.
func (o Observation) Complete() bool {
	if !o.FiveHour.known() && !o.Weekly.known() {
		return false
	}
	if !o.FiveHour.valid() || !o.Weekly.valid() {
		return false
	}
	for _, b := range []Bucket{o.FiveHour, o.Weekly} {
		if !b.ResetAt.IsZero() && !o.At.IsZero() && !b.ResetAt.After(o.At) {
			return false
		}
	}
	return true
}

// FamilyState is the restorable per-account, per-family state.
type FamilyState struct {
	FiveHour  Bucket     `json:"five_hour"`
	Weekly    Bucket     `json:"weekly"`
	Observed  time.Time  `json:"observed"`
	Exhausted bool       `json:"exhausted,omitempty"`
	Bucket    BucketName `json:"bucket,omitempty"`
	RetryAt   time.Time  `json:"retry_at,omitempty"`
	RateUntil time.Time  `json:"rate_until,omitempty"`
	// Unavailable persists the hard polling-failure/staleness verdict.
	Unavailable bool `json:"unavailable,omitempty"`
}

// Snapshot restores a controller. A nil map means no data at all.
type Snapshot struct {
	Families map[string]FamilyState `json:"families"`
}

// View is the effective family state at one instant.
type View struct {
	Fraction    float64
	FiveHour    Bucket
	Weekly      Bucket
	Observed    time.Time
	Exhausted   bool
	Bucket      BucketName
	RateUntil   time.Time
	RetryAt     time.Time
	Cooldown    time.Time
	Cooling     bool
	Unavailable bool
}

// Warning includes the exact 25% boundary.
func (v View) Warning() bool { return v.Fraction >= 0 && v.Fraction <= config.QuotaWarningFraction }

// Available reports whether dispatch may use the family.
func (v View) Available() bool { return !v.Cooling && v.Cooldown.IsZero() && !v.Unavailable }

// FamilyView is the displayed projection of View.
type FamilyView struct {
	Fraction    float64   `json:"fraction"`
	Warning     bool      `json:"warning"`
	Observed    time.Time `json:"observed"`
	FiveHour    Bucket    `json:"five_hour"`
	Weekly      Bucket    `json:"weekly"`
	Cooling     bool      `json:"cooling"`
	Exhausted   bool      `json:"exhausted"`
	Unavailable bool      `json:"unavailable"`
	Cooldown    time.Time `json:"cooldown"`
	Available   bool      `json:"available"`
}

// Persist durably stores one family observation; production wires it to
// accounts.Registry.UpdateQuota, which rejects stale or regressing data.
type Persist interface {
	UpdateQuota(account, family string, observation accounts.QuotaObservation) error
}

// PersistFunc adapts a function to Persist.
type PersistFunc func(account, family string, o accounts.QuotaObservation) error

func (f PersistFunc) UpdateQuota(account, family string, o accounts.QuotaObservation) error {
	return f(account, family, o)
}

// Probe polls one family. Any returned error counts as one failed poll.
type Probe func(account, family string) (Observation, error)

// Pacing serializes control-plane polling with account activity.
type Pacing interface {
	Acquire(account string) bool
	Release(account string)
	Busy(account string) bool
}

// Blind is the no-op Pacing used when pacing is not wired.
type Blind struct{}

func (Blind) Acquire(string) bool { return true }
func (Blind) Release(string)      {}
func (Blind) Busy(string) bool    { return false }

var (
	// ErrCooling and ErrUnavailable are admission failures from Record.
	ErrCooling     = errors.New("quota: cooldown active")
	ErrUnavailable = errors.New("quota: family unavailable")
	// ErrStale means a required preflight poll failed.
	ErrStale = errors.New("quota: data stale, poll required")
	// ErrInvalid means a malformed argument or inconclusive observation.
	ErrInvalid = errors.New("quota: invalid argument")
	// ErrPersist means persistence failed and state was rolled back.
	ErrPersist = errors.New("quota: persistence failed")
)
