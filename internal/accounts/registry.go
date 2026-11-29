package accounts

import (
	"encoding/json"
	"log/slog"
	"maps"
	"sync"
	"time"
)

// Snapshot contains credentials for encrypted persistence, never for logging.
type Snapshot struct {
	Accounts       []Account         `json:"accounts"`
	ActiveByFamily map[string]string `json:"active_by_family"`
}

func (Snapshot) String() string         { return "AccountSnapshot{[REDACTED]}" }
func (s Snapshot) GoString() string     { return s.String() }
func (s Snapshot) LogValue() slog.Value { return slog.StringValue(s.String()) }

// MarshalJSON validates role/map consistency before writing secret-bearing data.
func (s Snapshot) MarshalJSON() ([]byte, error) {
	if err := validateSnapshot(s); err != nil {
		return nil, err
	}
	type wire Snapshot
	b, err := json.Marshal(wire(s))
	if err != nil {
		return nil, ErrInvalidSnapshot
	}
	return b, nil
}

// UnmarshalJSON restores into a fresh snapshot only, rejecting ambiguous JSON
// and contradictory assignments before publishing any decoded account. Other
// top-level store modules are ignored; the store owner must preserve their raw
// fields when merging this snapshot. Account objects remain strictly decoded.
func (s *Snapshot) UnmarshalJSON(b []byte) error {
	if s == nil || len(s.Accounts) != 0 || len(s.ActiveByFamily) != 0 {
		return ErrInvalidSnapshot
	}
	var fields map[string]json.RawMessage
	if strictJSON(b, &fields) != nil {
		return ErrInvalidSnapshot
	}
	if _, exists := fields["accounts"]; !exists {
		return ErrInvalidSnapshot
	}
	if _, exists := fields["active_by_family"]; !exists {
		return ErrInvalidSnapshot
	}
	var next Snapshot
	if json.Unmarshal(fields["accounts"], &next.Accounts) != nil ||
		json.Unmarshal(fields["active_by_family"], &next.ActiveByFamily) != nil {
		return ErrInvalidSnapshot
	}
	if err := validateSnapshot(next); err != nil {
		return err
	}
	*s = cloneSnapshot(next)
	return nil
}

// PersistFunc must synchronously durably store the entire supplied snapshot or
// return an error. It must not call this Registry (the mutex remains held), retain
// mutable aliases for concurrent use during the call, or partially commit on
// error. Its argument is detached, and its errors are deliberately not wrapped:
// store diagnostics may contain secrets. Nil persistence is rejected.
type PersistFunc func(Snapshot) error

// Registry serializes copy-on-write mutations and persistence. A candidate is
// never published until persistence succeeds; errors leave the old pool intact.
type Registry struct{ state *registryState }

type registryState struct {
	mu       sync.Mutex
	snapshot Snapshot
	persist  PersistFunc
}

func NewRegistry(snapshot Snapshot, persist PersistFunc) (*Registry, error) {
	if persist == nil {
		return nil, ErrPersistence
	}
	if err := validateSnapshot(snapshot); err != nil {
		return nil, err
	}
	return &Registry{state: &registryState{snapshot: cloneSnapshot(snapshot), persist: persist}}, nil
}

func cloneSnapshot(s Snapshot) Snapshot {
	next := Snapshot{Accounts: make([]Account, len(s.Accounts)), ActiveByFamily: maps.Clone(s.ActiveByFamily)}
	if next.ActiveByFamily == nil {
		next.ActiveByFamily = make(map[string]string)
	}
	for i, a := range s.Accounts {
		next.Accounts[i] = a.clone()
	}
	return next
}

func validateSnapshot(s Snapshot) error {
	ids := make(map[string]bool)
	active := make(map[string]string)
	for _, a := range s.Accounts {
		if a.validate() != nil || ids[a.ID()] {
			return ErrInvalidSnapshot
		}
		ids[a.ID()] = true
		for family, role := range a.data.Roles {
			if role == Active {
				if _, exists := active[family]; exists {
					return ErrInvalidSnapshot
				}
				active[family] = a.ID()
			}
		}
	}
	if len(active) != len(s.ActiveByFamily) {
		return ErrInvalidSnapshot
	}
	for family, id := range s.ActiveByFamily {
		if !nonblank(family) || !ids[id] || active[family] != id {
			return ErrInvalidSnapshot
		}
	}
	return nil
}

func (r *Registry) Snapshot() Snapshot {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	return cloneSnapshot(r.state.snapshot)
}

func accountIndex(s *Snapshot, id string) int {
	for i := range s.Accounts {
		if s.Accounts[i].ID() == id {
			return i
		}
	}
	return -1
}

func (r *Registry) change(change func(*Snapshot) error) error {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	next := cloneSnapshot(r.state.snapshot)
	if err := change(&next); err != nil {
		return err
	}
	if err := validateSnapshot(next); err != nil {
		return err
	}
	if err := r.state.persist(cloneSnapshot(next)); err != nil {
		return ErrPersistence
	}
	r.state.snapshot = next
	return nil
}

func (r *Registry) accountChange(id string, change func(*Account) error) error {
	return r.change(func(s *Snapshot) error {
		i := accountIndex(s, id)
		if i < 0 {
			return ErrNotFound
		}
		return change(&s.Accounts[i])
	})
}

// Add accepts only newly created, unprobed accounts. Startup restoration uses
// NewRegistry instead; setting a state through JSON is not an onboarding path.
func (r *Registry) Add(a Account) error {
	copy := a.clone()
	return r.change(func(s *Snapshot) error {
		if copy.validate() != nil || copy.State() != Unknown || len(copy.data.Roles) != 0 {
			return ErrInvalidAccount
		}
		if accountIndex(s, copy.ID()) >= 0 {
			return ErrInvalidSnapshot
		}
		s.Accounts = append(s.Accounts, copy)
		return nil
	})
}

// AddValidated persists an account only after validation has established a
// serving state. Its state can only have been produced by Account.Transition.
func (r *Registry) AddValidated(a Account) error {
	copy := a.clone()
	return r.change(func(s *Snapshot) error {
		if copy.validate() != nil || (copy.State() != Healthy && copy.State() != Unprovisioned) || len(copy.data.Roles) != 0 {
			return ErrInvalidAccount
		}
		if accountIndex(s, copy.ID()) >= 0 {
			return ErrInvalidSnapshot
		}
		s.Accounts = append(s.Accounts, copy)
		return nil
	})
}

// UpdateParkReason overwrites the park reason and clears any stale
// validation URL on an already-parked account.
func (r *Registry) UpdateParkReason(id, message string) error {
	return r.accountChange(id, func(a *Account) error {
		if a.data.State != Parked {
			return ErrInvalidTransition
		}
		a.data.StateMsg = message
		a.data.ValidationURL = ""
		return nil
	})
}

func (r *Registry) Apply(id string, event Event, evidence Evidence) error {
	return r.accountChange(id, func(a *Account) error { return a.Transition(event, evidence) })
}

// RecordProbe persists the outcome of a step-1 loadCodeAssist probe,
// updating metadata for healthy/unprovisioned accounts or transitioning unknown
// accounts without running onboarding step 2.
func (r *Registry) RecordProbe(id, projectID, tier string, at time.Time) error {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	return r.accountChange(id, func(a *Account) error {
		switch a.data.State {
		case Unknown, Unprovisioned:
			if projectID != "" {
				return a.Transition(ProbeSucceeded, Evidence{
					ProbeSucceeded: true,
					ProjectID:      projectID,
					Tier:           tier,
					At:             at,
				})
			}
			if a.data.State == Unknown {
				return a.Transition(ValidatedWithoutProject, Evidence{
					ProbeSucceeded: true,
					Tier:           tier,
					At:             at,
				})
			}
			if tier != "" {
				a.data.Tier = tier
			}
			a.data.LastProbeAt = at.UTC()
			return nil
		case Healthy:
			if projectID != "" {
				a.data.ProjectID = projectID
			}
			if tier != "" {
				a.data.Tier = tier
			}
			a.data.LastProbeAt = at.UTC()
			return nil
		default:
			return ErrInvalidTransition
		}
	})
}

// SetTokens synchronously persists refreshed credentials before a caller can
// dispatch another upstream request with them.
func (r *Registry) SetTokens(id string, tokens Tokens) error {
	return r.accountChange(id, func(a *Account) error {
		if !nonblank(tokens.AccessToken) || !nonblank(tokens.RefreshToken) || tokens.ExpiresAt.IsZero() {
			return ErrInvalidAccount
		}
		a.data.AccessToken = tokens.AccessToken
		a.data.RefreshToken = tokens.RefreshToken
		a.data.ExpiresAt = tokens.ExpiresAt.UTC()
		return nil
	})
}

// AssignRole is an explicit assignment, not automatic selection or failover.
// Assigning Active demotes the previous active to Standby for this family only.
// Blocked accounts may retain assignments but SelectActive always rejects them.
func (r *Registry) AssignRole(id, family string, role Role) error {
	return r.change(func(s *Snapshot) error {
		if !nonblank(family) || (role != Active && role != Standby) {
			return ErrInvalidAccount
		}
		i := accountIndex(s, id)
		if i < 0 {
			return ErrNotFound
		}
		if s.Accounts[i].data.Roles[family] == role {
			return ErrNoChange
		}
		if role == Active {
			if previous := s.ActiveByFamily[family]; previous != "" {
				j := accountIndex(s, previous)
				s.Accounts[j].data.Roles[family] = Standby
			}
			s.ActiveByFamily[family] = id
		} else if s.ActiveByFamily[family] == id {
			delete(s.ActiveByFamily, family)
		}
		if s.Accounts[i].data.Roles == nil {
			s.Accounts[i].data.Roles = make(map[string]Role)
		}
		s.Accounts[i].data.Roles[family] = role
		return nil
	})
}

// Remove requires an explicit owner action, even for terminal accounts, and also
// removes every family reference. Removal does not revive or transition a state.
func (r *Registry) Remove(id string, ownerConfirmed bool) error {
	if !ownerConfirmed {
		return ErrInvalidTransition
	}
	return r.change(func(s *Snapshot) error {
		i := accountIndex(s, id)
		if i < 0 {
			return ErrNotFound
		}
		for family, active := range s.ActiveByFamily {
			if active == id {
				delete(s.ActiveByFamily, family)
			}
		}
		s.Accounts = append(s.Accounts[:i], s.Accounts[i+1:]...)
		return nil
	})
}

func (r *Registry) UpdateQuota(id, family string, observation QuotaObservation) error {
	return r.accountChange(id, func(a *Account) error { return a.updateQuota(family, observation) })
}

// BenchModel records a per-model entitlement/health bench until the given expiry.
func (r *Registry) BenchModel(id, model string, until time.Time) error {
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

// SelectActive returns a detached account only when the explicitly assigned
// family is usable. Merely passing the upstream reset time never assumes quota
// recovery: an expired observation needs a new conclusive poll.
func (r *Registry) SelectActive(family string) (Account, error) {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	i := accountIndex(&r.state.snapshot, r.state.snapshot.ActiveByFamily[family])
	if i < 0 {
		return Account{}, ErrUnavailable
	}
	a := r.state.snapshot.Accounts[i]
	q, known := a.data.Quota[family]
	if a.State() != Healthy || !nonblank(a.ProjectID()) || a.data.Roles[family] != Active ||
		!known || q.validate() != nil || q.Cooling ||
		(!q.ResetAt.IsZero() && !time.Now().Before(q.ResetAt)) ||
		(!q.WeeklyResetAt.IsZero() && !time.Now().Before(q.WeeklyResetAt)) {
		return Account{}, ErrUnavailable
	}
	return a.clone(), nil
}

// MarshalJSON on Registry is intentionally unsupported: use Snapshot explicitly
// so persistence cannot accidentally serialize mutex/internal implementation.
func (Registry) MarshalJSON() ([]byte, error) { return nil, ErrInvalidSnapshot }

func (Registry) String() string         { return "AccountRegistry{[REDACTED]}" }
func (r Registry) GoString() string     { return r.String() }
func (r Registry) LogValue() slog.Value { return slog.StringValue(r.String()) }
