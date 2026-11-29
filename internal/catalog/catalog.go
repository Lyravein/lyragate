// Package catalog owns the dynamic model list fetched from available models
// per active account. It never holds a local model list: IDs, upstream metadata,
// context/output limits and thinking levels come only from the injected source.
// The catalog is fetched lazily, cached for a fixed TTL, persisted through an
// injected Store, and restored on construction. Expired models stay in history
// but are excluded from the served listing.
package catalog

import (
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"lyragate/internal/config"
)

var errFetch = errors.New("catalog: no fetch function")

// Status classifies a model against the last seen upstream set.
type Status string

const (
	Active  Status = "active"
	New     Status = "new"
	Expired Status = "expired"
)

// FetchFunc returns the model IDs the active account's upstream reports.
type FetchFunc func(now time.Time) ([]string, error)

// Entry is one persisted model. Status and metadata survive a restart so the
// served listing and `/v1/models` metadata match the pre-restart view.
type Entry struct {
	ID       string   `json:"id"`
	Status   Status   `json:"status"`
	Metadata Metadata `json:"metadata"`
}

// Store persists the known model set and the moment it was fetched.
type Store interface {
	Load() ([]Entry, time.Time, bool, error)
	Save([]Entry, time.Time) error
}

// Health is the slice of per-model ModelHealth the catalog needs.
type Health interface {
	Benched(model string, now time.Time) bool
}

// Variant is one upstream-named thinking variant for a model.
type Variant struct {
	ID     string `json:"id"`
	Level  string `json:"level"`
	Budget int    `json:"budget,omitempty"`
}

// Metadata is optional upstream data for one model. Zero context/output and
// nil thinking mean "not provided"; nothing is ever defaulted.
type Metadata struct {
	InputTokens  int64     `json:"input_tokens,omitempty"`
	OutputTokens int64     `json:"output_tokens,omitempty"`
	Thinking     []string  `json:"thinking,omitempty"`
	Variants     []Variant `json:"variants,omitempty"`
}

// MetadataSource supplies optional upstream metadata per model.
type MetadataSource interface {
	ModelMetadata(id string) (Metadata, bool)
}

// Model is the catalog's public value for one model.
type Model struct {
	ID           string
	Status       Status
	InputTokens  int64
	OutputTokens int64
	Thinking     []string
	Variants     []Variant
}

// Catalog serializes fetch, cache and persistence. Construction restores the
// persisted cache and never fetches; fetching happens lazily on List.
type Catalog struct {
	mu        sync.Mutex
	fetch     FetchFunc
	store     Store
	health    Health
	meta      MetadataSource
	now       func() time.Time
	models    []Entry
	seen      map[string]bool // normalized IDs from the last fetch
	fetchedAt time.Time
	valid     bool
}

// Option configures a Catalog.
type Option func(*Catalog)

// WithClock injects the clock used for TTL and health decisions.
func WithClock(now func() time.Time) Option {
	return func(c *Catalog) {
		if now != nil {
			c.now = now
		}
	}
}

// WithHealth injects per-model health. Nil means nothing is benched.
func WithHealth(h Health) Option { return func(c *Catalog) { c.health = h } }

// WithMetadata injects optional upstream metadata. Nil means no metadata.
func WithMetadata(m MetadataSource) Option { return func(c *Catalog) { c.meta = m } }

// Open constructs a catalog and restores any persisted cache. A restore failure
// yields an empty, fetchable catalog; the error is returned for reporting.
func Open(fetch FetchFunc, store Store, options ...Option) (*Catalog, error) {
	c := &Catalog{fetch: fetch, store: store, now: time.Now, seen: make(map[string]bool)}
	for _, option := range options {
		if option != nil {
			option(c)
		}
	}
	return c, c.restore()
}

func (c *Catalog) restore() error {
	if c.store == nil {
		return nil
	}
	entries, fetchedAt, ok, err := c.store.Load()
	if err != nil {
		return err
	}
	if !ok || fetchedAt.IsZero() {
		return nil
	}
	c.fetchedAt, c.valid = fetchedAt.UTC(), true
	var ids []string
	for _, e := range entries {
		key := normalize(e.ID)
		if key == "" || c.contains(key) {
			continue
		}
		status := e.Status
		if status != New && status != Expired {
			status = Active
		}
		c.models = append(c.models, Entry{ID: strings.TrimSpace(e.ID), Status: status, Metadata: cleanMeta(e.Metadata)})
		ids = append(ids, e.ID)
	}
	c.remember(ids)
	return nil
}

// List returns served models (active and new) after an optional lazy fetch.
// It fetches only when no valid cache exists or the cache is at least TTL old.
// A failed fetch keeps the existing cache and returns its error alongside it.
func (c *Catalog) List(force bool) ([]Model, error) {
	if c == nil {
		return nil, nil
	}
	if err := c.update(force); err != nil {
		return c.served(), err
	}
	return c.served(), nil
}

func (c *Catalog) update(force bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if force || !c.valid || !c.now().UTC().Before(c.fetchedAt.Add(config.CatalogTTL)) {
		return c.refresh()
	}
	return nil
}

// History returns every known model, expired and benched included.
func (c *Catalog) History() []Model {
	if c == nil {
		return nil
	}
	return c.snapshot(true)
}

// Snapshot returns every model as it would be served (benched excluded).
func (c *Catalog) Snapshot() []Model {
	if c == nil {
		return nil
	}
	return c.snapshot(false)
}

// Supports reports whether the served listing contains model, using the same
// case-insensitive, date-suffix-stripped match applied to fetched IDs.
func (c *Catalog) Supports(model string) bool {
	if c == nil {
		return false
	}
	key := normalize(model)
	if key == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.seen[key] {
		return false
	}
	for _, m := range c.models {
		if normalize(m.ID) == key {
			return !c.benched(m.ID)
		}
	}
	return false
}

func (c *Catalog) benched(id string) bool {
	return c.health != nil && c.health.Benched(id, c.now().UTC())
}

func (c *Catalog) served() []Model {
	return c.snapshot(false)
}

func (c *Catalog) snapshot(history bool) []Model {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Model, 0, len(c.models))
	for _, m := range c.models {
		status := m.Status
		if !history && (status == Expired || c.benched(m.ID)) {
			continue
		}
		out = append(out, Model{
			ID:           m.ID,
			Status:       status,
			InputTokens:  m.Metadata.InputTokens,
			OutputTokens: m.Metadata.OutputTokens,
			Thinking:     append([]string(nil), m.Metadata.Thinking...),
			Variants:     append([]Variant(nil), m.Metadata.Variants...),
		})
	}
	return out
}

// refresh fetches the live set, stamps new models, retains expired ones, then
// persists. Must be called with c.mu held.
func (c *Catalog) refresh() error {
	if c.fetch == nil {
		return errFetch
	}
	now := c.now().UTC()
	ids, err := c.fetch(now)
	if err != nil {
		return err
	}
	baseline := !c.valid && len(c.models) == 0 // no prior set to compare against
	for _, id := range ids {
		key := normalize(id)
		if key == "" {
			continue
		}
		if c.seen[key] || c.contains(key) {
			c.promote(key)
			continue
		}
		status := New
		if baseline {
			status = Active
		}
		c.models = append(c.models, Entry{ID: strings.TrimSpace(id), Status: status, Metadata: c.lookup(id)})
	}
	c.remember(ids)
	c.expire()
	c.fetchedAt, c.valid = now, true
	if c.store != nil {
		return c.store.Save(c.entries(), c.fetchedAt)
	}
	return nil
}

// remember records the last fetched set, adopts upstream spelling, and moves
// every model seen in an earlier fetch from new to active.
func (c *Catalog) remember(ids []string) {
	next := make(map[string]bool, len(ids))
	for _, id := range ids {
		key := normalize(id)
		if key == "" {
			continue
		}
		next[key] = true
		// Adopt the fetched spelling, matching case and date suffix.
		for i, m := range c.models {
			if normalize(m.ID) == key {
				c.models[i].ID = strings.TrimSpace(id)
				break
			}
		}
	}
	c.seen = next
}

// expire marks every served-but-absent model expired. Callers pass it only a
// live upstream fetch, never a restored cache, so a restart cannot re-expire
// history.
func (c *Catalog) expire() {
	for i := range c.models {
		if !c.seen[normalize(c.models[i].ID)] {
			c.models[i].Status = Expired
		}
	}
}

// promote marks a model listed in an earlier fetch as active.
func (c *Catalog) promote(key string) {
	for i, m := range c.models {
		if normalize(m.ID) == key {
			c.models[i].Status = Active
			return
		}
	}
}

func (c *Catalog) contains(key string) bool {
	for _, m := range c.models {
		if normalize(m.ID) == key {
			return true
		}
	}
	return false
}

// entries copies the persisted model list. Must be called with c.mu held.
func (c *Catalog) entries() []Entry {
	out := make([]Entry, len(c.models))
	for i, m := range c.models {
		out[i] = Entry{ID: m.ID, Status: m.Status, Metadata: cleanMeta(m.Metadata)}
	}
	return out
}

func (c *Catalog) lookup(id string) Metadata {
	if c.meta == nil {
		return Metadata{}
	}
	m, ok := c.meta.ModelMetadata(id)
	if !ok {
		return Metadata{}
	}
	return cleanMeta(m)
}

func cleanMeta(m Metadata) Metadata {
	if m.InputTokens < 0 {
		m.InputTokens = 0
	}
	if m.OutputTokens < 0 {
		m.OutputTokens = 0
	}
	m.Thinking = cleanLevels(m.Thinking)
	if len(m.Variants) > 0 {
		cleaned := make([]Variant, 0, len(m.Variants))
		for _, v := range m.Variants {
			lvl := strings.TrimSpace(v.Level)
			if lvl == "" {
				continue
			}
			cleaned = append(cleaned, Variant{
				ID:     strings.TrimSpace(v.ID),
				Level:  lvl,
				Budget: v.Budget,
			})
		}
		if len(cleaned) == 0 {
			m.Variants = nil
		} else {
			m.Variants = cleaned
		}
	}
	return m
}

func cleanLevels(levels []string) []string {
	out := make([]string, 0, len(levels))
	seen := make(map[string]bool, len(levels))
	for _, level := range levels {
		level = strings.TrimSpace(level)
		if level == "" || seen[level] {
			continue
		}
		seen[level] = true
		out = append(out, level)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

var dateSuffix = regexp.MustCompile(`-\d{8}$`)

// Normalize makes an ID comparison-safe: trimmed, lowercased, date suffix
// (e.g. -20251127) removed.
func Normalize(id string) string {
	return normalize(id)
}

// normalize makes an ID comparison-safe: trimmed, lowercased, date suffix
// (e.g. -20251127) removed.
func normalize(id string) string {
	return dateSuffix.ReplaceAllString(strings.ToLower(strings.TrimSpace(id)), "")
}
