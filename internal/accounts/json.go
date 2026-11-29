package accounts

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"time"
)

// MarshalJSON is for encrypted persistence, not logging: it includes tokens,
// validation_url and state_msg. Formatting the Account instead is redacted.
func (a Account) MarshalJSON() ([]byte, error) {
	if err := a.validate(); err != nil {
		return nil, ErrInvalidAccount
	}
	b, err := json.Marshal(a.data)
	if err != nil {
		return nil, ErrInvalidAccount
	}
	return b, nil
}

// UnmarshalJSON restores only into a fresh Account and validates its complete
// state before assignment. It cannot overwrite an initialized account, including
// a terminal account. Invalid input leaves the receiver unchanged. Persisted
// healthy states require project/probe evidence; unknown state values fail closed.
func (a *Account) UnmarshalJSON(b []byte) error {
	if a == nil || a.data.State != "" {
		return ErrInvalidAccount
	}
	var d accountData
	if err := strictJSON(b, &d); err != nil {
		return ErrInvalidAccount
	}
	// Do not let encoding/json's null-to-zero or missing-field behavior forge
	// otherwise plausible state evidence. These are the canonical persisted keys.
	var fields map[string]json.RawMessage
	if json.Unmarshal(b, &fields) != nil {
		return ErrInvalidAccount
	}
	for _, key := range []string{"id", "label", "access_token", "refresh_token", "expires_at", "project_id", "tier", "state", "state_msg", "validation_url", "stored_at", "last_probe_at", "daily"} {
		value, exists := fields[key]
		if !exists || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return ErrInvalidAccount
		}
	}
	for _, key := range []string{"quota", "roles", "bench"} {
		if _, exists := fields[key]; !exists {
			return ErrInvalidAccount
		}
	}
	next := Account{data: d}
	if err := next.validate(); err != nil {
		return ErrInvalidAccount
	}
	next.data.ExpiresAt = next.data.ExpiresAt.UTC()
	next.data.StoredAt = next.data.StoredAt.UTC()
	next.data.LastProbeAt = next.data.LastProbeAt.UTC()
	*a = next.clone()
	return nil
}

func nonblank(s string) bool { return strings.TrimSpace(s) != "" }

func (a Account) validate() error {
	d := a.data
	if !nonblank(d.ID) || !nonblank(d.AccessToken) || !nonblank(d.RefreshToken) || d.StoredAt.IsZero() {
		return ErrInvalidAccount
	}
	switch d.State {
	case Unknown:
		if !d.LastProbeAt.IsZero() || d.StateMsg != "" {
			return ErrInvalidAccount
		}
	case Unprovisioned:
		if d.ProjectID != "" || d.LastProbeAt.IsZero() || d.StateMsg != UnprovisionedMessage {
			return ErrInvalidAccount
		}
	case Healthy:
		if !nonblank(d.ProjectID) || d.LastProbeAt.IsZero() || d.StateMsg != "" {
			return ErrInvalidAccount
		}
	case Parked, TOSBlocked:
	default:
		return ErrInvalidAccount
	}
	if d.State != Parked && d.ValidationURL != "" {
		return ErrInvalidAccount
	}
	for family, q := range d.Quota {
		if !nonblank(family) || q.validate() != nil {
			return ErrInvalidAccount
		}
	}
	for family, role := range d.Roles {
		if !nonblank(family) || (role != Active && role != Standby) {
			return ErrInvalidAccount
		}
	}
	for model, bench := range d.Bench {
		if !nonblank(model) || bench.Until.IsZero() {
			return ErrInvalidAccount
		}
	}
	if d.Daily.Date == "" {
		if d.Daily.Requests != 0 || d.Daily.InputTokens != 0 || d.Daily.OutputTokens != 0 {
			return ErrInvalidAccount
		}
	} else if date, err := time.Parse(time.DateOnly, d.Daily.Date); err != nil || date.Format(time.DateOnly) != d.Daily.Date {
		return ErrInvalidAccount
	}
	return nil
}

// strictJSON rejects ambiguous duplicate keys, unknown fields, null roots and
// trailing values without ever returning parser diagnostics containing input.
func strictJSON(b []byte, target any) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ErrInvalidAccount
	}
	d := json.NewDecoder(bytes.NewReader(b))
	if err := uniqueValue(d); err != nil {
		return ErrInvalidAccount
	}
	if _, err := d.Token(); err != io.EOF {
		return ErrInvalidAccount
	}
	d = json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return ErrInvalidAccount
	}
	return nil
}

func uniqueValue(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return ErrInvalidAccount
	}
	delim, composite := token.(json.Delim)
	if !composite {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]bool)
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			name = strings.ToLower(name)
			if err != nil || !ok || seen[name] {
				return ErrInvalidAccount
			}
			seen[name] = true
			if err := uniqueValue(d); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := uniqueValue(d); err != nil {
				return err
			}
		}
	default:
		return ErrInvalidAccount
	}
	_, err = d.Token()
	return err
}
