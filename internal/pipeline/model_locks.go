package pipeline

import (
	"slices"
	"strings"
	"sync"

	"lyragate/internal/catalog"
)

const disabledModelSuffix = "-disabled"

// ParseLockedModels extracts sorted, normalized base model IDs that are locked
// for an account from its fetchAvailableModels IDs. A model is locked only when
// its "-disabled" entry is present and no active entry for the same base ID is
// present; if both appear, active wins.
func ParseLockedModels(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	active := make(map[string]bool, len(ids))
	disabled := make(map[string]bool)
	for _, raw := range ids {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if strings.HasSuffix(lower, disabledModelSuffix) {
			base := catalog.Normalize(trimmed[:len(trimmed)-len(disabledModelSuffix)])
			if base != "" {
				disabled[base] = true
			}
			continue
		}
		base := catalog.Normalize(trimmed)
		if base != "" {
			active[base] = true
		}
	}
	var locked []string
	for base := range disabled {
		if !active[base] {
			locked = append(locked, base)
		}
	}
	slices.Sort(locked)
	return locked
}

// ModelLockRegistry tracks persisted per-account locked base model IDs.
// Accounts with no recorded fetch have an empty lock set.
type ModelLockRegistry struct {
	mu      sync.Mutex
	persist ModelLockPersist
	locks   map[string]map[string]bool
}

// NewModelLockRegistry constructs a registry and restores any persisted locks.
func NewModelLockRegistry(persist ModelLockPersist) (*ModelLockRegistry, error) {
	r := &ModelLockRegistry{
		persist: persist,
		locks:   make(map[string]map[string]bool),
	}
	if persist != nil {
		snap, err := persist.Load()
		if err != nil {
			return nil, err
		}
		for accountID, models := range snap.Accounts {
			if accountID == "" {
				continue
			}
			set := make(map[string]bool, len(models))
			for _, m := range models {
				if norm := catalog.Normalize(m); norm != "" {
					set[norm] = true
				}
			}
			if len(set) > 0 {
				r.locks[accountID] = set
			}
		}
	}
	return r, nil
}

// Replace atomically replaces and persists the locked model set for accountID.
func (r *ModelLockRegistry) Replace(accountID string, locked []string) error {
	if r == nil || accountID == "" {
		return nil
	}
	nextSet := make(map[string]bool, len(locked))
	for _, m := range locked {
		if norm := catalog.Normalize(m); norm != "" {
			nextSet[norm] = true
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.persist != nil {
		snap := ModelLockSnapshot{Accounts: make(map[string][]string, len(r.locks)+1)}
		for id, set := range r.locks {
			if id == accountID {
				continue
			}
			if list := sortedKeys(set); len(list) > 0 {
				snap.Accounts[id] = list
			}
		}
		if list := sortedKeys(nextSet); len(list) > 0 {
			snap.Accounts[accountID] = list
		}
		if err := r.persist.Save(snap); err != nil {
			return err
		}
	}

	if len(nextSet) == 0 {
		delete(r.locks, accountID)
	} else {
		r.locks[accountID] = nextSet
	}
	return nil
}

// IsLocked reports whether model is locked for accountID.
func (r *ModelLockRegistry) IsLocked(accountID, model string) bool {
	if r == nil || accountID == "" {
		return false
	}
	norm := catalog.Normalize(model)
	if norm == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.locks[accountID][norm]
}

// LockedModels returns the sorted locked base model IDs for accountID.
func (r *ModelLockRegistry) LockedModels(accountID string) []string {
	if r == nil || accountID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return sortedKeys(r.locks[accountID])
}

func sortedKeys(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k, ok := range set {
		if ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}
