package pipeline

import (
	"bytes"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"lyragate/internal/breaker"
	"lyragate/internal/catalog"
	"lyragate/internal/stops"
)

// Document owns top-level store sections. Each section is read and written as
// raw JSON so a module never rewrites or drops another module's data.
// When Mu is non-nil, all read-modify-write cycles serialize under it.
type Document struct {
	Mu   *sync.Mutex
	Load func() (json.RawMessage, error)
	Save func(json.RawMessage) error
}

var errDocument = errors.New("pipeline: store document unavailable")

// read returns the section, or nil when it is absent or empty.
func (d Document) read(section string) (json.RawMessage, error) {
	if d.Load == nil {
		return nil, errDocument
	}
	if d.Mu != nil {
		d.Mu.Lock()
		defer d.Mu.Unlock()
	}
	raw, err := d.Load()
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var sections map[string]json.RawMessage
	if json.Unmarshal(raw, &sections) != nil {
		return nil, errDocument
	}
	return sections[section], nil
}

// write merges one section into the current document, preserving every other
// key byte-for-byte.
func (d Document) write(section string, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return d.Merge(map[string]json.RawMessage{section: encoded})
}

// Merge atomically reads the current document, updates the given top-level
// sections, and saves the merged document while preserving all other sections.
func (d Document) Merge(updates map[string]json.RawMessage) error {
	if d.Load == nil || d.Save == nil {
		return errDocument
	}
	if d.Mu != nil {
		d.Mu.Lock()
		defer d.Mu.Unlock()
	}
	raw, err := d.Load()
	if err != nil {
		return err
	}
	sections := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(raw)) > 0 && json.Unmarshal(raw, &sections) != nil {
		return errDocument
	}
	for section, encoded := range updates {
		sections[section] = encoded
	}
	merged, err := json.Marshal(sections)
	if err != nil {
		return err
	}
	return d.Save(merged)
}

// CatalogSection is the persisted catalog cache section name.
const CatalogSection = "catalog_cache"

type catalogCache struct {
	Models    []catalog.Entry `json:"models"`
	FetchedAt time.Time       `json:"fetched_at"`
}

// CatalogStore adapts Document to catalog.Store. Persisting the cache is what
// lets /v1/models answer immediately after a restart without an upstream call.
func CatalogStore(doc Document) catalog.Store { return catalogStore{doc} }

type catalogStore struct{ doc Document }

func (s catalogStore) Load() ([]catalog.Entry, time.Time, bool, error) {
	raw, err := s.doc.read(CatalogSection)
	if err != nil || len(raw) == 0 {
		return nil, time.Time{}, false, err
	}
	var cache catalogCache
	if json.Unmarshal(raw, &cache) != nil {
		return nil, time.Time{}, false, errDocument
	}
	if cache.FetchedAt.IsZero() {
		return nil, time.Time{}, false, nil
	}
	return cache.Models, cache.FetchedAt, true, nil
}

func (s catalogStore) Save(entries []catalog.Entry, fetchedAt time.Time) error {
	return s.doc.write(CatalogSection, catalogCache{Models: entries, FetchedAt: fetchedAt})
}

// StopsSection is the persisted stops section name.
const StopsSection = "stops"

// StopsStore adapts Document to stops.Persist.
func StopsStore(doc Document) stops.Persist { return stopsStore{doc} }

type stopsStore struct{ doc Document }

func (s stopsStore) Load() (stops.Snapshot, error) {
	raw, err := s.doc.read(StopsSection)
	if err != nil || len(raw) == 0 {
		return stops.Snapshot{}, err
	}
	var snap stops.Snapshot
	if json.Unmarshal(raw, &snap) != nil {
		return stops.Snapshot{}, errDocument
	}
	return snap, nil
}

func (s stopsStore) Save(snap stops.Snapshot) error {
	return s.doc.write(StopsSection, snap)
}

// BreakerSection is the persisted agent-loop breaker trip section name.
const BreakerSection = "breaker"

// BreakerStore adapts Document to breaker.Persist.
func BreakerStore(doc Document) breaker.Persist { return breakerStore{doc} }

type breakerStore struct{ doc Document }

func (s breakerStore) Load() (breaker.TripSnapshot, error) {
	raw, err := s.doc.read(BreakerSection)
	if err != nil || len(raw) == 0 {
		return breaker.TripSnapshot{}, err
	}
	var trip breaker.TripSnapshot
	if json.Unmarshal(raw, &trip) != nil {
		return breaker.TripSnapshot{}, errDocument
	}
	return trip, nil
}

func (s breakerStore) Save(trip breaker.TripSnapshot) error {
	return s.doc.write(BreakerSection, trip)
}

// SwitchSection is the persisted seamless-switch demotion dwell section name.
const SwitchSection = "seamless_switch"

// SwitchSnapshot persists per-family demotion timestamps for SwitchBackMinDwell.
type SwitchSnapshot struct {
	DemotedAt map[string]map[string]time.Time `json:"demoted_at,omitempty"`
}

// SwitchPersist loads and saves seamless-switch dwell state.
type SwitchPersist interface {
	Load() (SwitchSnapshot, error)
	Save(SwitchSnapshot) error
}

// SwitchStore adapts Document to SwitchPersist.
func SwitchStore(doc Document) SwitchPersist { return switchStore{doc} }

type switchStore struct{ doc Document }

func (s switchStore) Load() (SwitchSnapshot, error) {
	raw, err := s.doc.read(SwitchSection)
	if err != nil || len(raw) == 0 {
		return SwitchSnapshot{}, err
	}
	var snap SwitchSnapshot
	if json.Unmarshal(raw, &snap) != nil {
		return SwitchSnapshot{}, errDocument
	}
	return snap, nil
}

func (s switchStore) Save(snap SwitchSnapshot) error {
	return s.doc.write(SwitchSection, snap)
}

// ModelLockSection is the persisted per-account model lock section name.
const ModelLockSection = "model_locks"

// ModelLockSnapshot persists disabled base model IDs per account.
type ModelLockSnapshot struct {
	Accounts map[string][]string `json:"accounts,omitempty"`
}

// ModelLockPersist loads and saves per-account model lock sets.
type ModelLockPersist interface {
	Load() (ModelLockSnapshot, error)
	Save(ModelLockSnapshot) error
}

// ModelLockStore adapts Document to ModelLockPersist.
func ModelLockStore(doc Document) ModelLockPersist { return modelLockStore{doc} }

type modelLockStore struct{ doc Document }

func (s modelLockStore) Load() (ModelLockSnapshot, error) {
	raw, err := s.doc.read(ModelLockSection)
	if err != nil || len(raw) == 0 {
		return ModelLockSnapshot{}, err
	}
	var snap ModelLockSnapshot
	if json.Unmarshal(raw, &snap) != nil {
		return ModelLockSnapshot{}, errDocument
	}
	return snap, nil
}

func (s modelLockStore) Save(snap ModelLockSnapshot) error {
	return s.doc.write(ModelLockSection, snap)
}

// HiddenModelsSection is the persisted /v1/models visibility filter section.
const HiddenModelsSection = "hidden_models"

// HiddenModelsSnapshot persists exact model IDs or glob patterns hidden from
// /v1/models.
type HiddenModelsSnapshot struct {
	Patterns []string `json:"patterns,omitempty"`
}

// HiddenModelsPersist loads and saves hidden model patterns.
type HiddenModelsPersist interface {
	Load() (HiddenModelsSnapshot, error)
	Save(HiddenModelsSnapshot) error
}

// HiddenModelsStore adapts Document to HiddenModelsPersist.
func HiddenModelsStore(doc Document) HiddenModelsPersist { return hiddenModelsStore{doc} }

type hiddenModelsStore struct{ doc Document }

func (s hiddenModelsStore) Load() (HiddenModelsSnapshot, error) {
	raw, err := s.doc.read(HiddenModelsSection)
	if err != nil || len(raw) == 0 {
		return HiddenModelsSnapshot{}, err
	}
	var snap HiddenModelsSnapshot
	if json.Unmarshal(raw, &snap) != nil {
		return HiddenModelsSnapshot{}, errDocument
	}
	return snap, nil
}

func (s hiddenModelsStore) Save(snap HiddenModelsSnapshot) error {
	return s.doc.write(HiddenModelsSection, snap)
}
