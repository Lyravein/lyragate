// Package health builds the rich, secret-free JSON status payload for /health.
package health

import (
	"encoding/json"
	"net/http"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/breaker"
	"lyragate/internal/catalog"
	"lyragate/internal/config"
	"lyragate/internal/quota"
	"lyragate/internal/stops"
	"lyragate/internal/variants"
)

// AccountSummary counts accounts by state without exposing credentials or URLs.
type AccountSummary struct {
	Total         int `json:"total"`
	Healthy       int `json:"healthy"`
	Unknown       int `json:"unknown"`
	Unprovisioned int `json:"unprovisioned"`
	Parked        int `json:"parked"`
	TOSBlocked    int `json:"tos_blocked"`
}

// BreakerSummary reports breaker trip status and local deadline counts.
type BreakerSummary struct {
	Tripped        bool      `json:"tripped"`
	Layer          string    `json:"layer,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	TrippedAt      time.Time `json:"tripped_at,omitempty"`
	LocalDeadlines uint64    `json:"local_deadlines"`
}

// StopsSummary reports global stop states.
type StopsSummary struct {
	KillSwitch  bool   `json:"kill_switch"`
	KillReason  string `json:"kill_reason,omitempty"`
	GlobalPause bool   `json:"global_pause"`
	PauseReason string `json:"pause_reason,omitempty"`
}

// QuotaAge reports per-account per-family quota freshness without secrets.
type QuotaAge struct {
	ObservedAt   time.Time  `json:"observed_at"`
	AgeSeconds   int64      `json:"age_seconds"`
	FiveHourFrac float64    `json:"five_hour_fraction"`
	WeeklyFrac   float64    `json:"weekly_fraction"`
	Cooling      bool       `json:"cooling"`
	Warning      bool       `json:"warning"`
	Exhausted    bool       `json:"exhausted"`
	Unavailable  bool       `json:"unavailable"`
	Cooldown     *time.Time `json:"cooldown,omitempty"`
}

// Status is the complete /health response payload.
type Status struct {
	Status        string              `json:"status"`
	Version       string              `json:"version"`
	UptimeSeconds int64               `json:"uptime_seconds"`
	Locked        bool                `json:"locked"`
	LockError     string              `json:"lock_error,omitempty"`
	Models        int                 `json:"models"`
	Breaker       BreakerSummary      `json:"breaker"`
	Accounts      AccountSummary      `json:"accounts"`
	Stops         StopsSummary        `json:"stops"`
	QuotaAges     map[string]QuotaAge `json:"quota_ages,omitempty"`
	DailyWarnings []string            `json:"daily_warnings,omitempty"`
}

// Dependencies provides read-only access to gateway state for /health.
type Dependencies struct {
	Version       string
	StartedAt     time.Time
	Clock         func() time.Time
	Locked        bool
	LockError     string
	Registry      *accounts.Registry
	Catalog       *catalog.Catalog
	Stops         *stops.Controller
	Breaker       *breaker.Controller
	QuotaFamilies func(accountID string) map[string]quota.FamilyView
	HiddenModels  func(id string) bool
}

// Handler serves GET /health.
type Handler struct {
	deps Dependencies
}

// NewHandler creates a /health HTTP handler.
func NewHandler(deps Dependencies) *Handler {
	if deps.Clock == nil {
		deps.Clock = func() time.Time { return time.Now().UTC() }
	}
	if deps.StartedAt.IsZero() {
		deps.StartedAt = deps.Clock()
	}
	if deps.Version == "" {
		deps.Version = "dev"
	}
	return &Handler{deps: deps}
}

// Build constructs the secret-free Status snapshot.
func (h *Handler) Build() Status {
	now := h.deps.Clock()
	uptime := int64(now.Sub(h.deps.StartedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}
	st := Status{
		Status:        "ok",
		Version:       h.deps.Version,
		UptimeSeconds: uptime,
		Locked:        h.deps.Locked,
	}
	if h.deps.Locked {
		st.Status = "locked"
		if h.deps.LockError != "" {
			st.LockError = h.deps.LockError
		} else {
			st.LockError = "store locked: invalid key or unreadable store"
		}
		return st
	}

	if h.deps.Catalog != nil {
		for _, g := range variants.GroupCatalogModels(h.deps.Catalog.Snapshot()) {
			if h.deps.HiddenModels != nil && h.deps.HiddenModels(g.ID) {
				continue
			}
			st.Models++
		}
	}

	if h.deps.Breaker != nil {
		trip := h.deps.Breaker.TripState()
		st.Breaker = BreakerSummary{
			Tripped:        trip.Tripped,
			Layer:          string(trip.Layer),
			Reason:         trip.Reason,
			TrippedAt:      trip.TrippedAt,
			LocalDeadlines: h.deps.Breaker.LocalDeadlines(),
		}
		if trip.Tripped {
			st.Status = "breaker_open"
		}
	}

	if h.deps.Stops != nil {
		snap := h.deps.Stops.Snapshot()
		st.Stops = StopsSummary{
			KillSwitch:  snap.KillSwitch,
			KillReason:  snap.KillReason,
			GlobalPause: snap.GlobalPause,
			PauseReason: snap.PauseReason,
		}
		switch {
		case snap.KillSwitch:
			st.Status = "kill_switch"
		case snap.GlobalPause:
			st.Status = "paused"
		}
	}

	if h.deps.Registry != nil {
		snap := h.deps.Registry.Snapshot()
		st.Accounts.Total = len(snap.Accounts)
		today := now.UTC().Format("2006-01-02")
		quotaAges := make(map[string]QuotaAge)
		for _, a := range snap.Accounts {
			if d := a.Daily(); d.Date == today && d.Requests >= config.DailyRequestSoftWarning {
				st.DailyWarnings = append(st.DailyWarnings, a.ID())
			}
			switch a.State() {
			case accounts.Healthy:
				st.Accounts.Healthy++
			case accounts.Unknown:
				st.Accounts.Unknown++
			case accounts.Unprovisioned:
				st.Accounts.Unprovisioned++
			case accounts.Parked:
				st.Accounts.Parked++
			case accounts.TOSBlocked:
				st.Accounts.TOSBlocked++
			}
			for fam, q := range a.Quotas() {
				age := int64(now.Sub(q.ObservedAt).Seconds())
				if age < 0 {
					age = 0
				}
				qa := QuotaAge{
					ObservedAt:   q.ObservedAt,
					AgeSeconds:   age,
					FiveHourFrac: q.RemainingFraction,
					WeeklyFrac:   q.WeeklyRemainingFraction,
					Cooling:      q.Cooling,
					Warning:      q.Warning(),
					Exhausted:    q.Exhausted,
				}
				if q.Exhausted {
					cd := q.ResetAt
					if q.WeeklyRemainingFraction < q.RemainingFraction && !q.WeeklyResetAt.IsZero() {
						cd = q.WeeklyResetAt
					}
					if cd.After(now) {
						cdUTC := cd.UTC()
						qa.Cooldown = &cdUTC
					}
				}
				quotaAges[a.ID()+":"+fam] = qa
			}
			if h.deps.QuotaFamilies != nil {
				for fam, fv := range h.deps.QuotaFamilies(a.ID()) {
					if fv.Observed.IsZero() && !fv.Exhausted && !fv.Unavailable && fv.Cooldown.IsZero() {
						continue
					}
					var age int64
					if !fv.Observed.IsZero() {
						age = int64(now.Sub(fv.Observed).Seconds())
						if age < 0 {
							age = 0
						}
					}
					qa := QuotaAge{
						ObservedAt:   fv.Observed,
						AgeSeconds:   age,
						FiveHourFrac: fv.FiveHour.Fraction,
						WeeklyFrac:   fv.Weekly.Fraction,
						Cooling:      fv.Cooling,
						Warning:      fv.Warning,
						Exhausted:    fv.Exhausted,
						Unavailable:  fv.Unavailable,
					}
					if !fv.Cooldown.IsZero() && fv.Cooldown.After(now) {
						cd := fv.Cooldown.UTC()
						qa.Cooldown = &cd
					}
					quotaAges[a.ID()+":"+fam] = qa
				}
			}
		}
		if len(quotaAges) > 0 {
			st.QuotaAges = quotaAges
		}
	}

	return st
}

// ServeHTTP writes the JSON /health response.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(h.Build())
}
