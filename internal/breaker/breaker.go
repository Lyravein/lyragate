// Package breaker implements the two-layer plus stagnation agent-loop circuit
// breaker, the per-gateway transport breaker, per-model ModelHealth benching,
// and the separate local-deadline abort counter from Design Section 6.
package breaker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/config"
)

type Layer string

const (
	LayerUnchangedUser Layer = "unchanged_user_20"
	LayerRollingWindow Layer = "rolling_window_35_15m"
	LayerToolStagnate  Layer = "tool_stagnation_5"
	LayerTransport     Layer = "transport_breaker"
)

var (
	ErrConfirmationRequired = errors.New("breaker: owner confirmation required to resume")
	ErrPersist              = errors.New("breaker: persistence failed")
)

// BreakerError is returned when the agent-loop breaker or transport breaker
// rejects a request locally.
type BreakerError struct {
	Layer      Layer
	Retryable  bool
	RetryAfter time.Duration
	Reason     string
}

func (e *BreakerError) Error() string {
	if e == nil {
		return "breaker: open"
	}
	return "breaker: " + string(e.Layer)
}

// TripSnapshot persists ONLY the agent-loop trip flag; all counters remain in
// memory by design.
type TripSnapshot struct {
	Tripped   bool      `json:"tripped"`
	Layer     Layer     `json:"layer,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	TrippedAt time.Time `json:"tripped_at,omitempty"`
}

// Persist synchronously stores TripSnapshot.
type Persist interface {
	Load() (TripSnapshot, error)
	Save(TripSnapshot) error
}

// CallSignal summarizes the user-message and tool-call features of a request
// for agent-loop detection.
type CallSignal struct {
	LastUserHash     string
	UserMessageCount int
}

// ExtractCallSignal extracts the last user message SHA-256 hash and user message
// count from an OpenAI Chat Completions JSON body.
func ExtractCallSignal(openAIBody []byte) CallSignal {
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(openAIBody, &req) != nil {
		return CallSignal{}
	}
	var count int
	var lastRaw json.RawMessage
	for _, m := range req.Messages {
		if strings.EqualFold(m.Role, "user") {
			count++
			lastRaw = m.Content
		}
	}
	if count == 0 {
		return CallSignal{}
	}
	sum := sha256.Sum256(lastRaw)
	return CallSignal{
		LastUserHash:     hex.EncodeToString(sum[:]),
		UserMessageCount: count,
	}
}

// Options configures a breaker Controller.
type Options struct {
	Persist Persist
	Clock   func() time.Time
}

// Controller manages agent-loop breaker, transport breaker, ModelHealth, and
// local deadline accounting.
type Controller struct {
	persist Persist
	clock   func() time.Time

	mu                sync.Mutex
	trip              TripSnapshot
	lastUserKey       string
	consecUnchanged   int
	windowCalls       []time.Time
	lastToolPattern   string
	consecToolPattern int

	transportFails int
	transportUntil time.Time

	modelFails   map[string][]time.Time
	modelBenched map[string]time.Time

	localDeadlines uint64
}

// New constructs a breaker Controller, restoring any persisted agent-loop trip.
func New(opts Options) (*Controller, error) {
	clock := opts.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	var trip TripSnapshot
	if opts.Persist != nil {
		loaded, err := opts.Persist.Load()
		if err != nil {
			return nil, err
		}
		trip = loaded
	}
	return &Controller{
		persist:      opts.Persist,
		clock:        clock,
		trip:         trip,
		modelFails:   make(map[string][]time.Time),
		modelBenched: make(map[string]time.Time),
	}, nil
}

func (c *Controller) TripState() TripSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.trip
}

func (c *Controller) LocalDeadlines() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.localDeadlines
}

func (c *Controller) saveTripLocked(next TripSnapshot) error {
	if c.persist != nil {
		if err := c.persist.Save(next); err != nil {
			return ErrPersist
		}
	}
	c.trip = next
	return nil
}

// Check verifies that neither the agent-loop breaker nor the transport breaker
// is currently open.
func (c *Controller) Check() error {
	now := c.clock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.trip.Tripped {
		return &BreakerError{
			Layer:     c.trip.Layer,
			Retryable: false,
			Reason:    c.trip.Reason,
		}
	}
	if !c.transportUntil.IsZero() && now.Before(c.transportUntil) {
		return &BreakerError{
			Layer:      LayerTransport,
			Retryable:  true,
			RetryAfter: c.transportUntil.Sub(now),
			Reason:     "upstream transport cooldown active",
		}
	}
	return nil
}

// BeforeDispatch checks the breakers and updates layers (a) and (b) of the
// agent-loop circuit breaker. If a layer trips, it persists synchronously
// before returning *BreakerError.
func (c *Controller) BeforeDispatch(sig CallSignal) error {
	now := c.clock()
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.trip.Tripped {
		return &BreakerError{Layer: c.trip.Layer, Retryable: false, Reason: c.trip.Reason}
	}
	if !c.transportUntil.IsZero() && now.Before(c.transportUntil) {
		return &BreakerError{
			Layer:      LayerTransport,
			Retryable:  true,
			RetryAfter: c.transportUntil.Sub(now),
			Reason:     "upstream transport cooldown active",
		}
	}

	// Layer (a): 20 consecutive calls without change in (lastUserHash, userCount).
	userKey := fmt.Sprintf("%d:%s", sig.UserMessageCount, sig.LastUserHash)
	if userKey == c.lastUserKey && c.lastUserKey != "" {
		c.consecUnchanged++
	} else {
		c.lastUserKey = userKey
		c.consecUnchanged = 1
	}
	if c.consecUnchanged >= config.AgentUnchangedUserLimit {
		next := TripSnapshot{
			Tripped:   true,
			Layer:     LayerUnchangedUser,
			Reason:    "20 consecutive calls without user message change",
			TrippedAt: now,
		}
		if err := c.saveTripLocked(next); err != nil {
			return err
		}
		return &BreakerError{Layer: next.Layer, Retryable: false, Reason: next.Reason}
	}

	// Layer (b): 35 calls per 15-minute rolling window.
	cutoff := now.Add(-config.AgentWindow)
	kept := c.windowCalls[:0]
	for _, t := range c.windowCalls {
		if !t.Before(cutoff) {
			kept = append(kept, t)
		}
	}
	c.windowCalls = append(kept, now)
	if len(c.windowCalls) >= config.AgentWindowCallLimit {
		next := TripSnapshot{
			Tripped:   true,
			Layer:     LayerRollingWindow,
			Reason:    "35 calls in 15-minute rolling window",
			TrippedAt: now,
		}
		if err := c.saveTripLocked(next); err != nil {
			return err
		}
		return &BreakerError{Layer: next.Layer, Retryable: false, Reason: next.Reason}
	}

	return nil
}

// RecordToolPattern records the tool-call pattern signature from a model
// response (empty string means no tool calls, which resets stagnation).
// Trips layer (c) on 5 consecutive identical non-empty patterns.
func (c *Controller) RecordToolPattern(pattern string) error {
	now := c.clock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if pattern == "" {
		c.lastToolPattern = ""
		c.consecToolPattern = 0
		return nil
	}
	if pattern == c.lastToolPattern {
		c.consecToolPattern++
	} else {
		c.lastToolPattern = pattern
		c.consecToolPattern = 1
	}
	if c.consecToolPattern >= config.AgentToolPatternLimit && !c.trip.Tripped {
		next := TripSnapshot{
			Tripped:   true,
			Layer:     LayerToolStagnate,
			Reason:    "5 repeated tool-call patterns",
			TrippedAt: now,
		}
		if err := c.saveTripLocked(next); err != nil {
			return err
		}
		return &BreakerError{Layer: next.Layer, Retryable: false, Reason: next.Reason}
	}
	return nil
}

// RecordSuccess resets the transport breaker on a successful upstream response.
func (c *Controller) RecordSuccess() {
	c.mu.Lock()
	c.transportFails = 0
	c.transportUntil = time.Time{}
	c.mu.Unlock()
}

// RecordLocalDeadline records a gateway-imposed deadline abort (first-byte,
// total, SSE idle, stream total). It never feeds transport breaker or ModelHealth.
func (c *Controller) RecordLocalDeadline() {
	c.mu.Lock()
	c.localDeadlines++
	c.mu.Unlock()
}

// RecordUpstreamFailure feeds transport breaker (for KindTransport) and
// ModelHealth (for KindTransport, KindServer, KindSchema).
func (c *Controller) RecordUpstreamFailure(model string, kind accounts.UpstreamKind) {
	now := c.clock()
	c.mu.Lock()
	defer c.mu.Unlock()

	if kind == accounts.KindTransport {
		c.transportFails++
		shift := c.transportFails - 1
		if shift > 4 {
			shift = 4
		}
		cd := config.TransportCooldownStart << shift
		c.transportUntil = now.Add(cd)
	} else {
		// Non-transport upstream responses prove host reachability.
		c.transportFails = 0
		c.transportUntil = time.Time{}
	}

	if model != "" && (kind == accounts.KindTransport || kind == accounts.KindServer || kind == accounts.KindSchema) {
		cutoff := now.Add(-config.ModelFailureWindow)
		fails := c.modelFails[model][:0]
		for _, t := range c.modelFails[model] {
			if !t.Before(cutoff) {
				fails = append(fails, t)
			}
		}
		fails = append(fails, now)
		c.modelFails[model] = fails
		if len(fails) >= config.ModelFailureLimit {
			c.modelBenched[model] = now.Add(config.ModelFailureWindow)
		}
	}
}

// Benched implements catalog.Health.
func (c *Controller) Benched(model string, now time.Time) bool {
	if model == "" {
		return false
	}
	if now.IsZero() {
		now = c.clock()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.modelBenched[model]
	if !ok {
		return false
	}
	if !now.Before(until) {
		delete(c.modelBenched, model)
		return false
	}
	return true
}

// Resume manually clears the persisted agent-loop trip flag and resets all
// in-memory loop counters.
func (c *Controller) Resume(ownerConfirmed bool) error {
	if !ownerConfirmed {
		return ErrConfirmationRequired
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.saveTripLocked(TripSnapshot{}); err != nil {
		return err
	}
	c.lastUserKey = ""
	c.consecUnchanged = 0
	c.windowCalls = nil
	c.lastToolPattern = ""
	c.consecToolPattern = 0
	return nil
}
