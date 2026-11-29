// Package pacing implements the per-account upstream dispatch gate (in-flight
// limits, minimum interval with jitter, generate token bucket, bounded queue)
// and the 429-only semantic deduplication guard.
package pacing

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"sync"
	"time"

	"lyragate/internal/config"
)

var (
	ErrQueueFull    = errors.New("pacing: account queue full")
	ErrQueueTimeout = errors.New("pacing: queue wait timeout")
	ErrInvalid      = errors.New("pacing: invalid account or family")
)

// Error is returned when pacing rejects a request locally.
type Error struct {
	Err        error
	Retryable  bool
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e == nil || e.Err == nil {
		return "pacing error"
	}
	return e.Err.Error()
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Options configures injectable time and randomness for deterministic testing.
type Options struct {
	Clock  func() time.Time
	Jitter func() time.Duration
	After  func(time.Duration) <-chan time.Time
}

// Gate enforces per-account pacing across all upstream calls (generate and
// control plane).
type Gate struct {
	clock  func() time.Time
	jitter func() time.Duration
	after  func(time.Duration) <-chan time.Time

	mu       sync.Mutex
	accounts map[string]*accountGate
}

type accountGate struct {
	mu          sync.Mutex
	inFlightFam map[string]int
	totalGen    int
	controlBusy bool
	lastStart   time.Time
	nextAllowed time.Time
	tokens      float64
	lastRefill  time.Time
	queued      int
	waiters     []*waiter
	notifyCh    chan struct{}
}

type waiter struct {
	id   uint64
	done bool
}

// NewGate constructs a pacing Gate. Nil options use wall clock and crypto/rand jitter.
func NewGate(opts Options) *Gate {
	clock := opts.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	jitter := opts.Jitter
	if jitter == nil {
		jitter = cryptoJitter
	}
	return &Gate{
		clock:    clock,
		jitter:   jitter,
		after:    opts.After,
		accounts: make(map[string]*accountGate),
	}
}

func cryptoJitter() time.Duration {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0
	}
	span := uint64(config.PacingJitterMax - config.PacingJitterMin)
	if span == 0 {
		return config.PacingJitterMin
	}
	v := binary.LittleEndian.Uint64(b[:]) % (span + 1)
	return config.PacingJitterMin + time.Duration(v)
}

func (g *Gate) account(id string) *accountGate {
	g.mu.Lock()
	defer g.mu.Unlock()
	ag := g.accounts[id]
	if ag == nil {
		ag = &accountGate{
			inFlightFam: make(map[string]int),
			tokens:      float64(config.GenerateBurst),
			lastRefill:  g.clock(),
			notifyCh:    make(chan struct{}),
		}
		g.accounts[id] = ag
	}
	return ag
}

func (ag *accountGate) broadcastLocked() {
	close(ag.notifyCh)
	ag.notifyCh = make(chan struct{})
}

func (ag *accountGate) refillLocked(now time.Time) {
	if ag.lastRefill.IsZero() {
		ag.lastRefill = now
		return
	}
	if elapsed := now.Sub(ag.lastRefill); elapsed > 0 {
		rate := float64(config.GenerateRequestsPerMinute) / 60.0
		ag.tokens += elapsed.Seconds() * rate
		if ag.tokens > float64(config.GenerateBurst) {
			ag.tokens = float64(config.GenerateBurst)
		}
		ag.lastRefill = now
	}
}

// AcquireGenerate waits in the per-account bounded queue until the request can
// be dispatched, the 120s queue wait expires, or ctx is canceled.
// On success it returns a release function that must be called when the
// upstream call finishes.
func (g *Gate) AcquireGenerate(ctx context.Context, account, family string) (func(), error) {
	if account == "" || family == "" {
		return nil, ErrInvalid
	}
	ag := g.account(account)
	deadline := g.clock().Add(config.GenerateQueueWait)

	ag.mu.Lock()
	if ag.queued >= config.GenerateQueueCapacity {
		ag.mu.Unlock()
		return nil, &Error{Err: ErrQueueFull, Retryable: false}
	}
	ag.queued++
	defer func() {
		ag.mu.Lock()
		ag.queued--
		ag.broadcastLocked()
		ag.mu.Unlock()
	}()

	for {
		now := g.clock()
		ag.refillLocked(now)

		if !ag.controlBusy &&
			ag.inFlightFam[family] < config.MaxInFlightPerAccountFamily &&
			ag.tokens >= 1.0 &&
			(ag.nextAllowed.IsZero() || !now.Before(ag.nextAllowed)) {
			ag.tokens -= 1.0
			ag.inFlightFam[family]++
			ag.totalGen++
			ag.lastStart = now
			ag.nextAllowed = now.Add(config.PacingMinInterval + g.clampedJitter())
			ch := ag.notifyCh
			_ = ch
			ag.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					ag.mu.Lock()
					if ag.inFlightFam[family] > 0 {
						ag.inFlightFam[family]--
					}
					if ag.totalGen > 0 {
						ag.totalGen--
					}
					ag.broadcastLocked()
					ag.mu.Unlock()
				})
			}, nil
		}

		if !now.Before(deadline) {
			retryAfter := config.PacingMinInterval
			if !ag.nextAllowed.IsZero() && ag.nextAllowed.After(now) {
				retryAfter = ag.nextAllowed.Sub(now)
			}
			ag.mu.Unlock()
			return nil, &Error{Err: ErrQueueTimeout, Retryable: true, RetryAfter: retryAfter}
		}

		waitFor := deadline.Sub(now)
		if !ag.nextAllowed.IsZero() && ag.nextAllowed.After(now) {
			if d := ag.nextAllowed.Sub(now); d < waitFor {
				waitFor = d
			}
		}
		if ag.tokens < 1.0 {
			rate := float64(config.GenerateRequestsPerMinute) / 60.0
			need := time.Duration(((1.0 - ag.tokens) / rate) * float64(time.Second))
			if need <= 0 {
				need = time.Millisecond
			}
			if need < waitFor {
				waitFor = need
			}
		}
		ch := ag.notifyCh
		ag.mu.Unlock()

		var timer *time.Timer
		var tickCh <-chan time.Time
		if g.after != nil {
			tickCh = g.after(waitFor)
		} else {
			timer = time.NewTimer(waitFor)
			tickCh = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return nil, ctx.Err()
		case <-ch:
			if timer != nil {
				timer.Stop()
			}
		case <-tickCh:
		}
		ag.mu.Lock()
	}
}

// AcquireControl acquires the per-account gate for a control-plane call (probe,
// catalog, quota). It shares the 1.5s + jitter interval and never runs
// concurrently with generate calls on the same account.
func (g *Gate) AcquireControl(ctx context.Context, account string) (func(), error) {
	if account == "" {
		return nil, ErrInvalid
	}
	ag := g.account(account)
	ag.mu.Lock()
	for {
		now := g.clock()
		if !ag.controlBusy && ag.totalGen == 0 && (ag.nextAllowed.IsZero() || !now.Before(ag.nextAllowed)) {
			ag.controlBusy = true
			ag.lastStart = now
			ag.nextAllowed = now.Add(config.PacingMinInterval + g.clampedJitter())
			ag.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					ag.mu.Lock()
					ag.controlBusy = false
					ag.broadcastLocked()
					ag.mu.Unlock()
				})
			}, nil
		}
		waitFor := 25 * time.Millisecond
		if !ag.nextAllowed.IsZero() && ag.nextAllowed.After(now) {
			waitFor = ag.nextAllowed.Sub(now)
		}
		ch := ag.notifyCh
		ag.mu.Unlock()

		var timer *time.Timer
		var tickCh <-chan time.Time
		if g.after != nil {
			tickCh = g.after(waitFor)
		} else {
			timer = time.NewTimer(waitFor)
			tickCh = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return nil, ctx.Err()
		case <-ch:
			if timer != nil {
				timer.Stop()
			}
		case <-tickCh:
		}
		ag.mu.Lock()
	}
}

func (g *Gate) clampedJitter() time.Duration {
	j := g.jitter()
	if j < config.PacingJitterMin {
		return config.PacingJitterMin
	}
	if j > config.PacingJitterMax {
		return config.PacingJitterMax
	}
	return j
}

// Busy reports whether any generate or control-plane call is active for account.
// Implements quota.Pacing.
func (g *Gate) Busy(account string) bool {
	if account == "" {
		return false
	}
	g.mu.Lock()
	ag := g.accounts[account]
	g.mu.Unlock()
	if ag == nil {
		return false
	}
	ag.mu.Lock()
	defer ag.mu.Unlock()
	return ag.totalGen > 0 || ag.controlBusy
}

// Acquire implements quota.Pacing for non-blocking control-plane slot checks.
func (g *Gate) Acquire(account string) bool {
	if account == "" {
		return false
	}
	ag := g.account(account)
	ag.mu.Lock()
	defer ag.mu.Unlock()
	now := g.clock()
	if ag.controlBusy || ag.totalGen > 0 || (!ag.nextAllowed.IsZero() && now.Before(ag.nextAllowed)) {
		return false
	}
	ag.controlBusy = true
	ag.lastStart = now
	ag.nextAllowed = now.Add(config.PacingMinInterval + g.clampedJitter())
	return true
}

// Release implements quota.Pacing.
func (g *Gate) Release(account string) {
	if account == "" {
		return
	}
	g.mu.Lock()
	ag := g.accounts[account]
	g.mu.Unlock()
	if ag == nil {
		return
	}
	ag.mu.Lock()
	ag.controlBusy = false
	ag.broadcastLocked()
	ag.mu.Unlock()
}
