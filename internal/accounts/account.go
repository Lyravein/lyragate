// Package accounts owns account state and synchronously persisted family roles.
// It performs no network operations. The approved transition contract combines
// the Section 4 table with the explicit events in Sections 6 and 8: TOS blocks
// every nonterminal account permanently, and the owner may manually park any
// nonterminal account. Removing an account is not a state transition.
package accounts

import (
	"errors"
	"log/slog"
	"maps"
	"time"
)

var (
	ErrInvalidAccount    = errors.New("accounts: invalid account data")
	ErrInvalidTransition = errors.New("accounts: transition or evidence rejected")
	ErrInvalidSnapshot   = errors.New("accounts: inconsistent snapshot")
	ErrNotFound          = errors.New("accounts: account not found")
	ErrNoChange          = errors.New("accounts: no change")
	ErrUnavailable       = errors.New("accounts: family unavailable")
	ErrPersistence       = errors.New("accounts: persistence failed")
	ErrInvalidQuota      = errors.New("accounts: invalid quota observation")
)

type State string

const (
	Unknown              State = "unknown"
	Unprovisioned        State = "unprovisioned"
	Healthy              State = "healthy"
	Parked               State = "parked"
	TOSBlocked           State = "tos_blocked"
	UnprovisionedMessage       = "tervalidasi, project belum terprovisioning"
)

type Role string

const (
	Active  Role = "active"
	Standby Role = "standby"
)

// Tokens contains credentials. Only intentional JSON persistence exposes them.
type Tokens struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
}

func (Tokens) String() string         { return "Tokens{[REDACTED]}" }
func (t Tokens) GoString() string     { return t.String() }
func (t Tokens) LogValue() slog.Value { return slog.StringValue(t.String()) }

// Input creates an unprobed account; it cannot set state or family roles.
type Input struct {
	ID        string
	Label     string
	Tokens    Tokens
	ProjectID string
	Tier      string
	StoredAt  time.Time
}

func (Input) String() string         { return "AccountInput{[REDACTED]}" }
func (i Input) GoString() string     { return i.String() }
func (i Input) LogValue() slog.Value { return slog.StringValue(i.String()) }

// Bench records a per-model exclusion until its expiry. A zero expiry is invalid.
type Bench struct {
	Until time.Time `json:"until"`
}

// DailyUsage counts usage on a UTC calendar date, not a quota reset boundary.
type DailyUsage struct {
	Date         string `json:"date"`
	Requests     uint64 `json:"requests"`
	InputTokens  uint64 `json:"input_tokens"`
	OutputTokens uint64 `json:"output_tokens"`
}

// Account is a detached value. Its state and maps are private. Registry methods
// mutate only private copies under its mutex; snapshots cannot change the pool.
// MarshalJSON deliberately includes secrets for the encrypted store. Never use
// JSON for logs or admin views. String, GoString and LogValue redact every field,
// including arbitrary labels, state messages and validation URLs.
type Account struct{ data accountData }

type accountData struct {
	ID            string           `json:"id"`
	Label         string           `json:"label"`
	AccessToken   string           `json:"access_token"`
	RefreshToken  string           `json:"refresh_token"`
	ExpiresAt     time.Time        `json:"expires_at"`
	ProjectID     string           `json:"project_id"`
	Tier          string           `json:"tier"`
	State         State            `json:"state"`
	StateMsg      string           `json:"state_msg"`
	ValidationURL string           `json:"validation_url"`
	Quota         map[string]Quota `json:"quota"`
	Roles         map[string]Role  `json:"roles"`
	Bench         map[string]Bench `json:"bench"`
	StoredAt      time.Time        `json:"stored_at"`
	LastProbeAt   time.Time        `json:"last_probe_at"`
	Daily         DailyUsage       `json:"daily"`
}

func NewAccount(in Input) (Account, error) {
	stored := in.StoredAt.UTC()
	if stored.IsZero() {
		stored = time.Now().UTC()
	}
	a := Account{data: accountData{
		ID: in.ID, Label: in.Label, AccessToken: in.Tokens.AccessToken,
		RefreshToken: in.Tokens.RefreshToken, ExpiresAt: in.Tokens.ExpiresAt.UTC(),
		ProjectID: in.ProjectID, Tier: in.Tier, State: Unknown, StoredAt: stored,
		Quota: make(map[string]Quota), Roles: make(map[string]Role),
		Bench: make(map[string]Bench),
	}}
	if err := a.validate(); err != nil {
		return Account{}, err
	}
	return a, nil
}

func (Account) String() string              { return "Account{[REDACTED]}" }
func (a Account) GoString() string          { return a.String() }
func (a Account) LogValue() slog.Value      { return slog.StringValue(a.String()) }
func (a Account) ID() string                { return a.data.ID }
func (a Account) Label() string             { return a.data.Label }
func (a Account) State() State              { return a.data.State }
func (a Account) ProjectID() string         { return a.data.ProjectID }
func (a Account) Tier() string              { return a.data.Tier }
func (a Account) StoredAt() time.Time       { return a.data.StoredAt }
func (a Account) LastProbeAt() time.Time    { return a.data.LastProbeAt }
func (a Account) Daily() DailyUsage         { return a.data.Daily }
func (a Account) Quotas() map[string]Quota  { return maps.Clone(a.data.Quota) }
func (a Account) Roles() map[string]Role    { return maps.Clone(a.data.Roles) }
func (a Account) Benches() map[string]Bench { return maps.Clone(a.data.Bench) }
func (a Account) Tokens() Tokens {
	return Tokens{a.data.AccessToken, a.data.RefreshToken, a.data.ExpiresAt}
}

// StateMessage and ValidationURL expose sensitive data for an authorized view
// only. They must never be passed to a logger or a client-facing error.
func (a Account) StateMessage() string  { return a.data.StateMsg }
func (a Account) ValidationURL() string { return a.data.ValidationURL }

func (a Account) clone() Account {
	a.data.Quota = maps.Clone(a.data.Quota)
	a.data.Roles = maps.Clone(a.data.Roles)
	a.data.Bench = maps.Clone(a.data.Bench)
	return a
}
