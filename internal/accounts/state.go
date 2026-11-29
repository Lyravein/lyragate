package accounts

import (
	"log/slog"
	"time"
)

type Event string

const (
	ProbeSucceeded          Event = "probe_succeeded"
	ValidatedWithoutProject Event = "validated_without_project"
	ValidationRequired      Event = "validation_required"
	InvalidGrant            Event = "invalid_grant"
	ManualPark              Event = "manual_park"
	ManualUnpark            Event = "manual_unpark"
	TOSViolation            Event = "tos_violation"
)

// Evidence carries already-confirmed facts from trusted validation/admin code.
// OwnerConfirmed means an explicit authenticated owner action, not a timer or
// automatic retry. ProbeSucceeded requires a successful authenticated probe.
// For ManualUnpark it also confirms the ordered, serialized refresh/probe flow
// after owner authorization. No network or intermediate serving state exists here.
type Evidence struct {
	OwnerConfirmed bool
	ProbeSucceeded bool
	ProjectID      string
	Tier           string
	At             time.Time
	Message        string
	ValidationURL  string
}

func (Evidence) String() string         { return "Evidence{[REDACTED]}" }
func (e Evidence) GoString() string     { return e.String() }
func (e Evidence) LogValue() slog.Value { return slog.StringValue(e.String()) }

// Transition is the only account-state mutation API. It operates on a detached
// account; Registry.Apply is required to affect the persisted pool. Every event
// on TOSBlocked, including another TOSViolation, is rejected. Section 4 plus the
// approved Sections 6/8 events allow manual park and incoming TOS on all other
// states; no no-op transition is accepted.
func (a *Account) Transition(event Event, evidence Evidence) error {
	if a == nil || a.validate() != nil || a.data.State == TOSBlocked {
		return ErrInvalidTransition
	}
	next := a.clone()
	switch event {
	case ProbeSucceeded:
		if (a.data.State != Unknown && a.data.State != Unprovisioned) || !validProbe(evidence) {
			return ErrInvalidTransition
		}
		next.markHealthy(evidence)
	case ValidatedWithoutProject:
		if a.data.State != Unknown || !evidence.ProbeSucceeded || evidence.ProjectID != "" || evidence.At.IsZero() {
			return ErrInvalidTransition
		}
		next.data.State = Unprovisioned
		next.data.ProjectID = ""
		next.data.Tier = evidence.Tier
		next.data.LastProbeAt = evidence.At.UTC()
		next.data.StateMsg = UnprovisionedMessage
	case ValidationRequired, InvalidGrant:
		if a.data.State != Unknown && a.data.State != Healthy {
			return ErrInvalidTransition
		}
		next.data.State = Parked
		next.data.StateMsg = evidence.Message
		next.data.ValidationURL = ""
		if event == ValidationRequired {
			next.data.ValidationURL = evidence.ValidationURL
		}
	case ManualPark:
		if a.data.State == Parked || !evidence.OwnerConfirmed {
			return ErrInvalidTransition
		}
		next.data.State = Parked
		next.data.StateMsg = evidence.Message
		next.data.ValidationURL = ""
	case ManualUnpark:
		if a.data.State != Parked || !evidence.OwnerConfirmed || !validProbe(evidence) {
			return ErrInvalidTransition
		}
		next.markHealthy(evidence)
	case TOSViolation:
		next.data.State = TOSBlocked
		next.data.StateMsg = evidence.Message
		next.data.ValidationURL = ""
	default:
		return ErrInvalidTransition
	}
	if err := next.validate(); err != nil {
		return ErrInvalidTransition
	}
	*a = next
	return nil
}

func validProbe(e Evidence) bool {
	return e.ProbeSucceeded && nonblank(e.ProjectID) && !e.At.IsZero()
}

func (a *Account) markHealthy(e Evidence) {
	a.data.State = Healthy
	a.data.ProjectID = e.ProjectID
	a.data.Tier = e.Tier
	a.data.LastProbeAt = e.At.UTC()
	a.data.StateMsg = ""
	a.data.ValidationURL = ""
}
