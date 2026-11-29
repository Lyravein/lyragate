// Package stops owns the three manual-resume stop states (per-account park,
// global pause, and kill switch), per-account 5xx cooldown, and the ordered
// 403 classification rules from Design Section 6.
package stops

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/config"
)

type Reason string

const (
	ReasonKillSwitch     Reason = "kill_switch"
	ReasonGlobalPause    Reason = "global_pause"
	ReasonParked         Reason = "parked"
	ReasonTOSBlocked     Reason = "tos_blocked"
	ReasonServerCooldown Reason = "server_cooldown"
)

var (
	ErrConfirmationRequired = errors.New("stops: owner confirmation and note required to open kill switch")
	ErrPersist              = errors.New("stops: persistence failed")
	ErrProbeUnavailable     = errors.New("stops: probe function unavailable")
)

// StopError is returned when a stop state or 5xx cooldown blocks a call locally.
type StopError struct {
	Reason        Reason
	HTTPStatus    int
	Retryable     bool
	RetryAfter    time.Duration
	ValidationURL string
}

func (e *StopError) Error() string {
	if e == nil {
		return "stops: blocked"
	}
	return "stops: " + string(e.Reason)
}

// Snapshot is the synchronously persisted global stop state.
type Snapshot struct {
	KillSwitch    bool      `json:"kill_switch"`
	KillReason    string    `json:"kill_reason,omitempty"`
	KillAccountID string    `json:"kill_account_id,omitempty"`
	KilledAt      time.Time `json:"killed_at,omitempty"`
	GlobalPause   bool      `json:"global_pause"`
	PauseReason   string    `json:"pause_reason,omitempty"`
	PausedAt      time.Time `json:"paused_at,omitempty"`
}

// Persist synchronously saves the stops Snapshot before an error is returned.
type Persist interface {
	Load() (Snapshot, error)
	Save(Snapshot) error
}

// Outcome describes how an upstream error was classified and what stop/bench
// action occurred.
type Outcome struct {
	Kind               accounts.UpstreamKind
	EntitlementBenched bool
	Parked             bool
	GlobalPaused       bool
	KillSwitched       bool
	ServerCooldown     bool
	RetryAfter         time.Duration
	FeedModelHealth    bool
}

// Options configures dependencies for Controller.
type Options struct {
	Registry     *accounts.Registry
	Persist      Persist
	Logger       *slog.Logger
	Activity     *slog.Logger
	Clock        func() time.Time
	ServerJitter func() time.Duration // optional 0..(Max-Min) added to ServerErrorCooldownMin
}

// Controller manages stop states, 403 classification, and 5xx cooldowns.
type Controller struct {
	registry     *accounts.Registry
	persist      Persist
	logger       *slog.Logger
	activity     *slog.Logger
	clock        func() time.Time
	serverJitter func() time.Duration

	mu              sync.Mutex
	snap            Snapshot
	schemaConsec    int
	schemaTimes     []time.Time
	unknown403Times []time.Time
	serverFails     map[string][]time.Time
	serverCooldown  map[string]time.Time
	modelSuccesses  map[string]map[string]time.Time // accountID -> model -> lastSuccess
}

// New constructs a stops Controller and restores persisted kill switch / global pause.
func New(opts Options) (*Controller, error) {
	clock := opts.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	jitter := opts.ServerJitter
	if jitter == nil {
		jitter = func() time.Duration { return 0 }
	}
	var snap Snapshot
	if opts.Persist != nil {
		loaded, err := opts.Persist.Load()
		if err != nil {
			return nil, err
		}
		snap = loaded
	}
	return &Controller{
		registry:       opts.Registry,
		persist:        opts.Persist,
		logger:         opts.Logger,
		activity:       opts.Activity,
		clock:          clock,
		serverJitter:   jitter,
		snap:           snap,
		serverFails:    make(map[string][]time.Time),
		serverCooldown: make(map[string]time.Time),
		modelSuccesses: make(map[string]map[string]time.Time),
	}, nil
}

func (c *Controller) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snap
}

func (c *Controller) saveLocked(next Snapshot) error {
	if c.persist != nil {
		if err := c.persist.Save(next); err != nil {
			return ErrPersist
		}
	}
	c.snap = next
	return nil
}

// CheckGenerate verifies whether a generate call for accountID is allowed.
// Priority: kill switch > global pause > account park/tos_blocked > 5xx cooldown.
func (c *Controller) CheckGenerate(accountID string) error {
	if err := c.CheckControl(accountID); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if until, ok := c.serverCooldown[accountID]; ok {
		now := c.clock()
		if now.Before(until) {
			return &StopError{
				Reason:     ReasonServerCooldown,
				HTTPStatus: 503,
				Retryable:  true,
				RetryAfter: until.Sub(now),
			}
		}
		delete(c.serverCooldown, accountID)
	}
	return nil
}

// CheckControl verifies whether a control-plane call (probe, catalog, quota)
// is allowed. Kill switch blocks all accounts; global pause blocks generate and
// polling; park/tos_blocked blocks that account.
func (c *Controller) CheckControl(accountID string) error {
	c.mu.Lock()
	snap := c.snap
	c.mu.Unlock()

	if snap.KillSwitch {
		return &StopError{Reason: ReasonKillSwitch, HTTPStatus: config.TOSKillHTTPStatus}
	}
	if snap.GlobalPause {
		return &StopError{Reason: ReasonGlobalPause, HTTPStatus: 503}
	}
	if accountID != "" && c.registry != nil {
		for _, acc := range c.registry.Snapshot().Accounts {
			if acc.ID() == accountID {
				switch acc.State() {
				case accounts.Parked:
					return &StopError{
						Reason:        ReasonParked,
						HTTPStatus:    config.ValidationParkHTTPStatus,
						ValidationURL: acc.ValidationURL(),
					}
				case accounts.TOSBlocked:
					return &StopError{
						Reason:     ReasonTOSBlocked,
						HTTPStatus: config.TOSKillHTTPStatus,
					}
				}
				break
			}
		}
	}
	return nil
}

// AllowRefresh checks whether a token refresh or userinfo call is allowed.
// Kill switch blocks ALL accounts; parked/tos_blocked blocks that account;
// global pause blocks dispatch (so lazy refresh does not fire during pause).
func (c *Controller) AllowRefresh(accountID string) error {
	return c.CheckControl(accountID)
}

// RecordSuccess records a successful generate call for (accountID, model) and
// resets the consecutive schema failure counter.
func (c *Controller) RecordSuccess(accountID, model string) {
	now := c.clock()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.schemaConsec = 0
	if accountID != "" && model != "" {
		if c.modelSuccesses[accountID] == nil {
			c.modelSuccesses[accountID] = make(map[string]time.Time)
		}
		c.modelSuccesses[accountID][model] = now
	}
}

// RecordNonSchemaOutcome resets the consecutive schema parse failure counter
// when a non-schema result is observed.
func (c *Controller) RecordNonSchemaOutcome() {
	c.mu.Lock()
	c.schemaConsec = 0
	c.mu.Unlock()
}

// RecordUpstreamError classifies an upstream error in strict Design Section 6
// order, updating stop states synchronously before returning.
func (c *Controller) RecordUpstreamError(accountID, model string, isGenerate bool, uerr *accounts.UpstreamError, validationURL string) (Outcome, error) {
	if uerr == nil {
		return Outcome{}, nil
	}
	now := c.clock()
	out := Outcome{Kind: uerr.Kind}

	// (1) Known kind from body first: VALIDATION_REQUIRED, TOS_VIOLATION, invalid_grant.
	switch uerr.Kind {
	case accounts.KindValidationRequired:
		c.RecordNonSchemaOutcome()
		if c.registry != nil && accountID != "" {
			_ = c.registry.Apply(accountID, accounts.ValidationRequired, accounts.Evidence{
				At:            now,
				ValidationURL: validationURL,
				Message:       "validation required",
			})
		}
		out.Parked = true
		return out, nil

	case accounts.KindInvalidGrant:
		c.RecordNonSchemaOutcome()
		if c.registry != nil && accountID != "" {
			_ = c.registry.Apply(accountID, accounts.InvalidGrant, accounts.Evidence{
				At:      now,
				Message: "invalid_grant",
			})
		}
		out.Parked = true
		return out, nil

	case accounts.KindTOSViolation:
		c.RecordNonSchemaOutcome()
		if c.registry != nil && accountID != "" {
			_ = c.registry.Apply(accountID, accounts.TOSViolation, accounts.Evidence{
				At:      now,
				Message: "tos_violation",
			})
		}
		c.mu.Lock()
		next := c.snap
		next.KillSwitch = true
		next.KillReason = "TOS_VIOLATION"
		next.KillAccountID = accountID
		next.KilledAt = now
		err := c.saveLocked(next)
		c.mu.Unlock()
		if err != nil {
			return out, err
		}
		if c.activity != nil {
			c.activity.Info("kill_switch_triggered", "account_id", accountID, "reason", next.KillReason)
		}
		out.KillSwitched = true
		return out, nil
	}

	// Schema parse failure: 2 consecutive OR 3 per 5 minutes -> global pause.
	if uerr.Kind == accounts.KindSchema {
		out.FeedModelHealth = true
		c.mu.Lock()
		c.schemaConsec++
		c.schemaTimes = appendWindow(c.schemaTimes, now, config.SchemaWindow)
		trigger := c.schemaConsec >= config.SchemaConsecutiveLimit || len(c.schemaTimes) >= config.SchemaWindowLimit
		var err error
		if trigger && !c.snap.GlobalPause {
			next := c.snap
			next.GlobalPause = true
			next.PauseReason = "schema parse failure threshold"
			next.PausedAt = now
			err = c.saveLocked(next)
		}
		c.mu.Unlock()
		if err != nil {
			return out, err
		}
		if trigger {
			out.GlobalPaused = true
		}
		return out, nil
	}

	c.RecordNonSchemaOutcome()

	// 5xx: never triggers global pause; per-account cooldown after 3 in 2m.
	if uerr.Kind == accounts.KindServer {
		out.FeedModelHealth = true
		c.mu.Lock()
		c.serverFails[accountID] = appendWindow(c.serverFails[accountID], now, config.ServerErrorWindow)
		if len(c.serverFails[accountID]) >= config.ServerErrorLimit {
			cd := config.ServerErrorCooldownMin + c.clampedServerJitter()
			until := now.Add(cd)
			if existing, ok := c.serverCooldown[accountID]; !ok || until.After(existing) {
				c.serverCooldown[accountID] = until
			}
			out.ServerCooldown = true
			out.RetryAfter = cd
		}
		c.mu.Unlock()
		return out, nil
	}

	// Transport feeds ModelHealth, not stops.
	if uerr.Kind == accounts.KindTransport {
		out.FeedModelHealth = true
		return out, nil
	}

	// 403 classification: (1b) same-model recent success -> instant pause;
	// (2) generate + other-model recent success -> entitlement bench;
	// (3) remaining 403 -> unknown 403 counter (2 per 10m -> pause).
	if uerr.Kind == accounts.KindForbidden {
		c.mu.Lock()
		sameOK, otherOK := c.recentModelSuccessLocked(accountID, model, now)
		if sameOK {
			next := c.snap
			next.GlobalPause = true
			next.PauseReason = "unknown 403 after recent same-model success"
			next.PausedAt = now
			err := c.saveLocked(next)
			c.mu.Unlock()
			if err != nil {
				return out, err
			}
			out.GlobalPaused = true
			return out, nil
		}
		if isGenerate && otherOK {
			c.mu.Unlock()
			if c.registry != nil && accountID != "" && model != "" {
				_ = c.registry.BenchModel(accountID, model, now.Add(config.EntitlementBenchTTL))
			}
			out.EntitlementBenched = true
			return out, nil
		}
		c.unknown403Times = appendWindow(c.unknown403Times, now, config.Unknown403Window)
		trigger := len(c.unknown403Times) >= config.Unknown403Limit
		var err error
		if trigger && !c.snap.GlobalPause {
			next := c.snap
			next.GlobalPause = true
			next.PauseReason = "unknown 403 threshold"
			next.PausedAt = now
			err = c.saveLocked(next)
		}
		c.mu.Unlock()
		if err != nil {
			return out, err
		}
		if trigger {
			out.GlobalPaused = true
		}
		return out, nil
	}

	return out, nil
}

func (c *Controller) recentModelSuccessLocked(accountID, model string, now time.Time) (sameModel, otherModel bool) {
	models := c.modelSuccesses[accountID]
	if len(models) == 0 {
		return false, false
	}
	cutoff := now.Add(-config.RecentGenerateSuccessWindow)
	for m, ts := range models {
		if ts.Before(cutoff) {
			delete(models, m)
			continue
		}
		if m == model && model != "" {
			sameModel = true
		} else {
			otherModel = true
		}
	}
	return sameModel, otherModel
}

func (c *Controller) clampedServerJitter() time.Duration {
	span := config.ServerErrorCooldownMax - config.ServerErrorCooldownMin
	j := c.serverJitter()
	if j < 0 {
		return 0
	}
	if j > span {
		return span
	}
	return j
}

func appendWindow(times []time.Time, now time.Time, window time.Duration) []time.Time {
	cutoff := now.Add(-window)
	kept := times[:0]
	for _, t := range times {
		if !t.Before(cutoff) {
			kept = append(kept, t)
		}
	}
	return append(kept, now)
}

// ResumeGlobalPause manually clears global pause and resets threshold counters.
func (c *Controller) ResumeGlobalPause(ownerConfirmed bool) error {
	if !ownerConfirmed {
		return ErrConfirmationRequired
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.snap
	next.GlobalPause = false
	next.PauseReason = ""
	next.PausedAt = time.Time{}
	if err := c.saveLocked(next); err != nil {
		return err
	}
	c.schemaConsec = 0
	c.schemaTimes = nil
	c.unknown403Times = nil
	if c.activity != nil {
		c.activity.Info("global_pause_resumed")
	}
	return nil
}

// OpenKillSwitch manually opens the kill switch after Finn confirms linked
// family accounts were checked and removed. Does NOT clear tos_blocked on the
// triggering account.
func (c *Controller) OpenKillSwitch(ownerConfirmed bool, confirmationNote string) error {
	if !ownerConfirmed || strings.TrimSpace(confirmationNote) == "" {
		return ErrConfirmationRequired
	}
	c.mu.Lock()
	next := c.snap
	next.KillSwitch = false
	next.KillReason = ""
	next.KillAccountID = ""
	next.KilledAt = time.Time{}
	err := c.saveLocked(next)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if c.logger != nil {
		c.logger.Info("kill_switch_opened", "note", confirmationNote)
	}
	return nil
}

// UnparkResult reports the outcome of the ordered unpark sequence.
type UnparkResult struct {
	ProjectID string
	Tier      string
}

// Unpark executes the strict unpark sequence:
// (1) verify account is parked and kill switch is off,
// (2) run one serialized refresh (invalid_grant keeps/re-parks immediately without retry),
// (3) run probe step 1 (loadCodeAssist),
// (4) transition account to Healthy on success.
func (c *Controller) Unpark(
	ctx context.Context,
	accountID string,
	ownerConfirmed bool,
	refreshFn func(context.Context, string) error,
	probeFn func(context.Context, string) (UnparkResult, error),
) error {
	if !ownerConfirmed {
		return ErrConfirmationRequired
	}
	c.mu.Lock()
	if c.snap.KillSwitch {
		c.mu.Unlock()
		return &StopError{Reason: ReasonKillSwitch, HTTPStatus: config.TOSKillHTTPStatus}
	}
	c.mu.Unlock()

	if c.registry == nil {
		return accounts.ErrNotFound
	}
	var found bool
	var state accounts.State
	for _, acc := range c.registry.Snapshot().Accounts {
		if acc.ID() == accountID {
			found = true
			state = acc.State()
			break
		}
	}
	if !found {
		return accounts.ErrNotFound
	}
	if state != accounts.Parked {
		return accounts.ErrInvalidTransition
	}
	if probeFn == nil {
		return ErrProbeUnavailable
	}

	if refreshFn != nil {
		if err := refreshFn(ctx, accountID); err != nil {
			var uerr *accounts.UpstreamError
			if errors.As(err, &uerr) && uerr.Kind == accounts.KindInvalidGrant {
				// Re-park immediately without retry and clear any stale validation URL.
				if applyErr := c.registry.UpdateParkReason(accountID, "invalid_grant on unpark refresh"); applyErr != nil {
					return applyErr
				}
			}
			return err
		}
	}

	res, err := probeFn(ctx, accountID)
	if err != nil {
		return err
	}
	return c.registry.Apply(accountID, accounts.ManualUnpark, accounts.Evidence{
		OwnerConfirmed: true,
		ProbeSucceeded: true,
		ProjectID:      res.ProjectID,
		Tier:           res.Tier,
		At:             c.clock(),
	})
}
