package pacing

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"lyragate/internal/config"
)

var ErrDuplicate = errors.New("pacing: duplicate request blocked after recent 429")

// DedupError is returned when an identical payload is submitted within the
// active 429 dedup TTL. It is always non-retryable.
type DedupError struct {
	RetryAfter time.Duration
}

func (e *DedupError) Error() string { return ErrDuplicate.Error() }
func (e *DedupError) Unwrap() error { return ErrDuplicate }
func (e *DedupError) Retryable() bool {
	return false
}

// DedupGuard blocks identical semantic payloads for max(60s, upstreamHint)
// ONLY after a 429 or QUOTA_EXHAUSTED upstream result. Memory-only by design.
type DedupGuard struct {
	clock func() time.Time

	mu      sync.Mutex
	entries map[string]dedupEntry
}

type dedupEntry struct {
	until   time.Time
	blocked bool
}

// NewDedupGuard creates an in-memory dedup guard using the provided clock.
func NewDedupGuard(clock func() time.Time) *DedupGuard {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &DedupGuard{
		clock:   clock,
		entries: make(map[string]dedupEntry),
	}
}

// CanonicalHash computes a deterministic SHA-256 hash over meaningful JSON
// payload fields (key-order and whitespace independent).
func CanonicalHash(payload []byte) (string, error) {
	var v any
	dec := json.NewDecoder(strings.NewReader(string(payload)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	canonical, err := marshalCanonical(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

func marshalCanonical(v any) ([]byte, error) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var buf strings.Builder
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, err := json.Marshal(k)
			if err != nil {
				return nil, err
			}
			vb, err := marshalCanonical(x[k])
			if err != nil {
				return nil, err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			buf.Write(vb)
		}
		buf.WriteByte('}')
		return []byte(buf.String()), nil
	case []any:
		var buf strings.Builder
		buf.WriteByte('[')
		for i, elem := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			eb, err := marshalCanonical(elem)
			if err != nil {
				return nil, err
			}
			buf.Write(eb)
		}
		buf.WriteByte(']')
		return []byte(buf.String()), nil
	default:
		return json.Marshal(v)
	}
}

// RegisterDispatch checks whether key is currently blocked by an active 429
// dedup entry, and if not, registers a pending dispatch marker. A pending
// marker does NOT block other requests and only becomes a blocking entry when
// PromoteQuota is called.
func (d *DedupGuard) RegisterDispatch(key string) error {
	if key == "" {
		return nil
	}
	now := d.clock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if e, ok := d.entries[key]; ok {
		if e.blocked && now.Before(e.until) {
			return &DedupError{RetryAfter: e.until.Sub(now)}
		}
		if e.blocked && !now.Before(e.until) {
			delete(d.entries, key)
		}
	}
	if _, exists := d.entries[key]; !exists {
		d.entries[key] = dedupEntry{blocked: false}
	}
	return nil
}

// Check inspects whether key is currently blocked without registering a marker.
func (d *DedupGuard) Check(key string) error {
	if key == "" {
		return nil
	}
	now := d.clock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if e, ok := d.entries[key]; ok && e.blocked {
		if now.Before(e.until) {
			return &DedupError{RetryAfter: e.until.Sub(now)}
		}
		delete(d.entries, key)
	}
	return nil
}

// PromoteQuota promotes a dispatched request's marker into a blocking dedup
// entry for max(60s, upstreamHint). Returns the exact blocking duration.
func (d *DedupGuard) PromoteQuota(key string, upstreamHint time.Duration) time.Duration {
	if key == "" {
		return 0
	}
	ttl := config.DedupMinTTL
	if upstreamHint > ttl {
		ttl = upstreamHint
	}
	now := d.clock()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries[key] = dedupEntry{
		until:   now.Add(ttl),
		blocked: true,
	}
	return ttl
}

// ClearNonQuota removes a pending (non-blocking) marker when a dispatch fails
// with 5xx, transport, local deadline, stream abort, or succeeds.
func (d *DedupGuard) ClearNonQuota(key string) {
	if key == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if e, ok := d.entries[key]; ok && !e.blocked {
		delete(d.entries, key)
	}
}

// RemainingTTL returns the remaining dedup TTL for key, or 0 if not blocked.
func (d *DedupGuard) RemainingTTL(key string) time.Duration {
	if key == "" {
		return 0
	}
	now := d.clock()
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.entries[key]
	if !ok || !e.blocked || !now.Before(e.until) {
		return 0
	}
	return e.until.Sub(now)
}
