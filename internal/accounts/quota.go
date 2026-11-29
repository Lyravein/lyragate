package accounts

import (
	"bytes"
	"encoding/json"
	"math"
	"time"

	"lyragate/internal/config"
)

// QuotaBucket represents a single quota window (5h or weekly).
type QuotaBucket struct {
	RemainingFraction float64   `json:"remaining_fraction"`
	ResetAt           time.Time `json:"reset_at"`
}

// Quota is the persisted per-family overlay, never a separate account state.
// Crossing a reset timestamp alone does not clear Cooling. Only a strictly newer
// conclusive observation can recover a family; stale/reset-regressing data fails
// closed. Exhausted preserves an explicit upstream exhaustion declaration.
// Both 5-hour and weekly buckets are tracked; cutoff and warning apply to either.
type Quota struct {
	RemainingFraction       float64   `json:"remaining_fraction"`
	ObservedAt              time.Time `json:"observed_at"`
	ResetAt                 time.Time `json:"reset_at"`
	WeeklyRemainingFraction float64   `json:"weekly_remaining_fraction"`
	WeeklyResetAt           time.Time `json:"weekly_reset_at"`
	Cooling                 bool      `json:"cooling"`
	Exhausted               bool      `json:"exhausted"`
}

// QuotaObservation is conclusive polling evidence. Unknown quota is represented
// by an absent family entry, not a fabricated fraction or implicit full reset.
type QuotaObservation struct {
	RemainingFraction float64
	ObservedAt        time.Time
	ResetAt           time.Time
	Weekly            *QuotaBucket
	Exhausted         bool
}

func fractionValid(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 && f <= 1 }

func (q Quota) validate() error {
	if !fractionValid(q.RemainingFraction) || !fractionValid(q.WeeklyRemainingFraction) || q.ObservedAt.IsZero() ||
		(!q.ResetAt.IsZero() && !q.ResetAt.After(q.ObservedAt)) ||
		(!q.WeeklyResetAt.IsZero() && !q.WeeklyResetAt.After(q.ObservedAt)) ||
		q.Cooling != (q.Exhausted || q.RemainingFraction < config.QuotaStopFraction || q.WeeklyRemainingFraction < config.QuotaStopFraction) {
		return ErrInvalidQuota
	}
	return nil
}

// Warning includes the exact warning boundary; the stop cutoff is strict (<).
func (q Quota) Warning() bool {
	return q.RemainingFraction <= config.QuotaWarningFraction || q.WeeklyRemainingFraction <= config.QuotaWarningFraction
}

func (a *Account) updateQuota(family string, observation QuotaObservation) error {
	weeklyFraction := 1.0
	var weeklyReset time.Time
	old, exists := a.data.Quota[family]
	if observation.Weekly != nil {
		weeklyFraction = observation.Weekly.RemainingFraction
		weeklyReset = observation.Weekly.ResetAt.UTC()
	} else if exists {
		if old.WeeklyResetAt.IsZero() || old.WeeklyResetAt.After(observation.ObservedAt.UTC()) {
			weeklyFraction = old.WeeklyRemainingFraction
			weeklyReset = old.WeeklyResetAt
		}
	}
	q := Quota{
		RemainingFraction:       observation.RemainingFraction,
		ObservedAt:              observation.ObservedAt.UTC(),
		ResetAt:                 observation.ResetAt.UTC(),
		WeeklyRemainingFraction: weeklyFraction,
		WeeklyResetAt:           weeklyReset,
		Exhausted:               observation.Exhausted,
		Cooling:                 observation.Exhausted || observation.RemainingFraction < config.QuotaStopFraction || weeklyFraction < config.QuotaStopFraction,
	}
	if !nonblank(family) || q.validate() != nil {
		return ErrInvalidQuota
	}
	if exists {
		tighteningExhaustion := q.Exhausted && !old.Exhausted && q.ObservedAt.Equal(old.ObservedAt) &&
			q.RemainingFraction <= old.RemainingFraction && q.WeeklyRemainingFraction <= old.WeeklyRemainingFraction
		if (!tighteningExhaustion && !q.ObservedAt.After(old.ObservedAt)) || (!old.ResetAt.IsZero() && q.ResetAt.Before(old.ResetAt)) {
			return ErrInvalidQuota
		}
		if observation.Weekly != nil && !old.WeeklyResetAt.IsZero() && q.WeeklyResetAt.Before(old.WeeklyResetAt) {
			return ErrInvalidQuota
		}
	}
	if a.data.Quota == nil {
		a.data.Quota = make(map[string]Quota)
	}
	a.data.Quota[family] = q
	return nil
}

// MigrateV1ToV2 upgrades v1 store JSON (single 5-hour quota bucket) to v2 (5-hour + weekly buckets).
// Existing fields and unrelated store sections are preserved without data loss.
func MigrateV1ToV2(raw json.RawMessage) (json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return raw, nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		return nil, ErrInvalidSnapshot
	}
	rawAccounts, hasAccounts := root["accounts"]
	if !hasAccounts || bytes.Equal(bytes.TrimSpace(rawAccounts), []byte("null")) {
		return raw, nil
	}
	var accs []map[string]json.RawMessage
	if err := json.Unmarshal(rawAccounts, &accs); err != nil {
		return nil, ErrInvalidSnapshot
	}
	for idx, acc := range accs {
		rawQuota, hasQuota := acc["quota"]
		if !hasQuota || bytes.Equal(bytes.TrimSpace(rawQuota), []byte("null")) {
			continue
		}
		var quotaMap map[string]map[string]json.RawMessage
		if err := json.Unmarshal(rawQuota, &quotaMap); err != nil {
			return nil, ErrInvalidSnapshot
		}
		changed := false
		for fam, entry := range quotaMap {
			if _, ok := entry["weekly_remaining_fraction"]; !ok {
				entry["weekly_remaining_fraction"] = json.RawMessage("1")
				changed = true
			}
			if _, ok := entry["weekly_reset_at"]; !ok {
				entry["weekly_reset_at"] = json.RawMessage(`"0001-01-01T00:00:00Z"`)
				changed = true
			}
			quotaMap[fam] = entry
		}
		if changed {
			encodedQuota, err := json.Marshal(quotaMap)
			if err != nil {
				return nil, ErrInvalidSnapshot
			}
			acc["quota"] = encodedQuota
			accs[idx] = acc
		}
	}
	encodedAccounts, err := json.Marshal(accs)
	if err != nil {
		return nil, ErrInvalidSnapshot
	}
	root["accounts"] = encodedAccounts
	return json.Marshal(root)
}
