package pipeline

import (
	"errors"
	"path"
	"slices"
	"strings"
	"sync"

	"lyragate/internal/catalog"
)

var (
	errEmptyHiddenPattern   = errors.New("pipeline: pola model tidak boleh kosong")
	errInvalidHiddenPattern = errors.New("pipeline: pola glob model tidak valid")
)

// HiddenModelsRegistry tracks exact model IDs and glob patterns hidden from
// /v1/models. It never rejects /v1/chat/completions requests.
type HiddenModelsRegistry struct {
	mu       sync.Mutex
	persist  HiddenModelsPersist
	patterns map[string]bool
}

// NewHiddenModelsRegistry constructs a registry and restores any persisted
// hidden model patterns.
func NewHiddenModelsRegistry(persist HiddenModelsPersist) (*HiddenModelsRegistry, error) {
	r := &HiddenModelsRegistry{
		persist:  persist,
		patterns: make(map[string]bool),
	}
	if persist != nil {
		snap, err := persist.Load()
		if err != nil {
			return nil, err
		}
		for _, p := range snap.Patterns {
			norm, err := normalizeHiddenPattern(p)
			if err != nil {
				continue
			}
			r.patterns[norm] = true
		}
	}
	return r, nil
}

func normalizeHiddenPattern(raw string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if norm == "" {
		return "", errEmptyHiddenPattern
	}
	if _, err := path.Match(norm, ""); err != nil {
		return "", errInvalidHiddenPattern
	}
	return norm, nil
}

// Patterns returns a sorted copy of all configured hidden model patterns.
func (r *HiddenModelsRegistry) Patterns() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return sortedKeys(r.patterns)
}

// MatchPattern returns the matching hidden pattern for modelID, preferring an
// exact match over a glob pattern.
func (r *HiddenModelsRegistry) MatchPattern(modelID string) (string, bool) {
	if r == nil {
		return "", false
	}
	norm := catalog.Normalize(modelID)
	if norm == "" {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.patterns[norm] {
		return norm, true
	}
	keys := sortedKeys(r.patterns)
	for _, pat := range keys {
		if ok, err := path.Match(pat, norm); err == nil && ok {
			return pat, true
		}
	}
	return "", false
}

// IsHidden reports whether modelID matches any configured hidden model pattern.
func (r *HiddenModelsRegistry) IsHidden(modelID string) bool {
	_, ok := r.MatchPattern(modelID)
	return ok
}

// Add persists and activates a new hidden model ID or glob pattern.
func (r *HiddenModelsRegistry) Add(pattern string) error {
	if r == nil {
		return nil
	}
	norm, err := normalizeHiddenPattern(pattern)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.patterns[norm] {
		return nil
	}
	next := cloneSet(r.patterns)
	next[norm] = true
	if r.persist != nil {
		if err := r.persist.Save(HiddenModelsSnapshot{Patterns: sortedKeys(next)}); err != nil {
			return err
		}
	}
	r.patterns = next
	return nil
}

// Remove deletes and persists removal of an exact hidden model ID or pattern.
func (r *HiddenModelsRegistry) Remove(pattern string) error {
	if r == nil {
		return nil
	}
	norm := strings.ToLower(strings.TrimSpace(pattern))
	if norm == "" {
		return errEmptyHiddenPattern
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.patterns[norm] {
		return nil
	}
	next := cloneSet(r.patterns)
	delete(next, norm)
	if r.persist != nil {
		if err := r.persist.Save(HiddenModelsSnapshot{Patterns: sortedKeys(next)}); err != nil {
			return err
		}
	}
	r.patterns = next
	return nil
}

// Replace atomically replaces all hidden model patterns.
func (r *HiddenModelsRegistry) Replace(patterns []string) error {
	if r == nil {
		return nil
	}
	next := make(map[string]bool, len(patterns))
	for _, p := range patterns {
		norm, err := normalizeHiddenPattern(p)
		if err != nil {
			return err
		}
		next[norm] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.persist != nil {
		list := sortedKeys(next)
		slices.Sort(list)
		if err := r.persist.Save(HiddenModelsSnapshot{Patterns: list}); err != nil {
			return err
		}
	}
	r.patterns = next
	return nil
}

func cloneSet(src map[string]bool) map[string]bool {
	out := make(map[string]bool, len(src)+1)
	for k, v := range src {
		if v {
			out[k] = true
		}
	}
	return out
}
