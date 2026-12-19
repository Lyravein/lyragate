// Package validate implements the two-step Cloud Code account validation flow.
package validate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/config"
	"lyragate/internal/upstream"
)

const loadPath = "/v1internal:loadCodeAssist"
const onboardPath = "/v1internal:onboardUser"

var (
	ErrValidationRequired = errors.New("validate: VALIDATION_REQUIRED")
	ErrInvalidGrant       = errors.New("validate: invalid_grant")
	ErrTOSViolation       = errors.New("validate: TOS_VIOLATION")
	ErrRejected           = errors.New("validate: account rejected")
)

type CallFunc func(context.Context, string, string, any) (upstream.Response, error)
type Result struct {
	OK        bool
	ProjectID string
	Tier      string
	Note      string
}
type Validator struct {
	Call     CallFunc
	Polls    int
	Interval time.Duration
	Sleep    func(context.Context, time.Duration) error
	Now      func() time.Time
}

type loadResponse struct {
	Project  json.RawMessage `json:"cloudaicompanionProject"`
	PaidTier struct {
		ID               string      `json:"id"`
		AvailableCredits json.Number `json:"availableCredits"`
	} `json:"paidTier"`
	CurrentTier struct {
		ID string `json:"id"`
	} `json:"currentTier"`
	AllowedTiers []struct {
		ID        string `json:"id"`
		IsDefault bool   `json:"isDefault"`
	} `json:"allowedTiers"`
}
type operation struct {
	Done     bool `json:"done"`
	Response struct {
		Project json.RawMessage `json:"cloudaicompanionProject"`
	} `json:"response"`
}

// Probe runs only step 1 (loadCodeAssist) without triggering onboardUser.
// Any classified upstream error is wrapped alongside the sentinel validate error.
func (v *Validator) Probe(ctx context.Context, accessToken string) (Result, error) {
	if v.Call == nil || accessToken == "" {
		return Result{}, ErrRejected
	}
	resp, err := v.Call(ctx, loadPath, accessToken, upstream.ValidateLoadBody())
	if err != nil {
		var uerr *accounts.UpstreamError
		if errors.As(err, &uerr) {
			return Result{}, fmt.Errorf("%w: %w", mapError(err), uerr)
		}
		return Result{}, mapError(err)
	}
	if resp.Status < 200 || resp.Status >= 300 {
		classified := accounts.Classify(resp.Status, resp.Body, nil, true)
		if classified != nil {
			return Result{}, fmt.Errorf("%w: %w", mapError(classified), classified)
		}
		return Result{}, ErrRejected
	}
	if classified := accounts.Classify(resp.Status, resp.Body, nil, true); classified != nil {
		return Result{}, fmt.Errorf("%w: %w", mapError(classified), classified)
	}
	var loaded loadResponse
	if json.Unmarshal(resp.Body, &loaded) != nil {
		return Result{}, accounts.ErrInvalidSnapshot
	}
	project := projectID(loaded.Project)
	tier := loaded.CurrentTier.ID
	if loaded.PaidTier.ID != "" {
		tier = loaded.PaidTier.ID
	}
	result := Result{OK: true, ProjectID: project, Tier: tier}
	if project == "" {
		result.Note = accounts.UnprovisionedMessage
	}
	return result, nil
}

func (v *Validator) Validate(ctx context.Context, accessToken string) (Result, error) {
	if v.Call == nil || accessToken == "" {
		return Result{}, ErrRejected
	}
	resp, err := v.Call(ctx, loadPath, accessToken, upstream.ValidateLoadBody())
	if err != nil {
		return Result{}, mapError(err)
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return Result{}, statusError(resp.Status, resp.Body)
	}
	if classified := accounts.Classify(resp.Status, resp.Body, nil, true); classified != nil {
		return Result{}, mapError(classified)
	}
	var loaded loadResponse
	if json.Unmarshal(resp.Body, &loaded) != nil {
		return Result{}, accounts.ErrInvalidSnapshot
	}
	project := projectID(loaded.Project)
	tier := loaded.CurrentTier.ID
	if loaded.PaidTier.ID != "" {
		tier = loaded.PaidTier.ID
	}
	if project != "" {
		return Result{OK: true, ProjectID: project, Tier: tier}, nil
	}
	project, selectedTier, done, err := v.onboard(ctx, accessToken, loaded, tier)
	if err != nil {
		return Result{}, err
	}
	if tier == "" && selectedTier != "" {
		tier = selectedTier
	}
	if done && project == "" {
		follow, ferr := v.Call(ctx, loadPath, accessToken, upstream.ValidateLoadBody())
		var mapped error
		switch {
		case ferr != nil:
			mapped = mapError(ferr)
		case follow.Status < 200 || follow.Status >= 300:
			mapped = statusError(follow.Status, follow.Body)
		default:
			if classified := accounts.Classify(follow.Status, follow.Body, nil, true); classified != nil {
				mapped = mapError(classified)
			}
		}
		if errors.Is(mapped, ErrTOSViolation) || errors.Is(mapped, ErrValidationRequired) || errors.Is(mapped, ErrInvalidGrant) {
			return Result{}, mapped
		}
		if mapped == nil {
			var refreshed loadResponse
			if json.Unmarshal(follow.Body, &refreshed) == nil {
				if p := projectID(refreshed.Project); p != "" {
					project = p
				}
				if refreshed.CurrentTier.ID != "" {
					tier = refreshed.CurrentTier.ID
				}
				if refreshed.PaidTier.ID != "" {
					tier = refreshed.PaidTier.ID
				}
			}
		}
	}
	result := Result{OK: true, ProjectID: project, Tier: tier}
	if project == "" {
		result.Note = accounts.UnprovisionedMessage
	}
	return result, nil
}

func selectOnboardTier(loaded loadResponse, fallback string) string {
	for _, t := range loaded.AllowedTiers {
		if t.IsDefault && strings.TrimSpace(t.ID) != "" {
			return strings.TrimSpace(t.ID)
		}
	}
	if fb := strings.TrimSpace(fallback); fb != "" {
		return fb
	}
	for _, t := range loaded.AllowedTiers {
		if id := strings.TrimSpace(t.ID); id != "" {
			return id
		}
	}
	return "free-tier"
}

func (v *Validator) onboard(ctx context.Context, token string, loaded loadResponse, tier string) (string, string, bool, error) {
	selectedTier := selectOnboardTier(loaded, tier)
	body := map[string]any{"tierId": selectedTier, "metadata": upstream.ValidateLoadBody()["metadata"]}
	max := v.Polls
	if max <= 0 {
		max = config.OnboardMaxPolls
	}
	interval := v.Interval
	if interval <= 0 {
		interval = config.OnboardPollInterval
	}
	sleep := v.Sleep
	if sleep == nil {
		sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	for i := 0; i < max; i++ {
		resp, err := v.Call(ctx, onboardPath, token, body)
		if err != nil {
			return "", selectedTier, false, mapError(err)
		}
		if resp.Status < 200 || resp.Status >= 300 {
			return "", selectedTier, false, statusError(resp.Status, resp.Body)
		}
		var op operation
		if json.Unmarshal(resp.Body, &op) != nil {
			return "", selectedTier, false, accounts.ErrInvalidSnapshot
		}
		if op.Done {
			return projectID(op.Response.Project), selectedTier, true, nil
		}
		if i+1 < max {
			if err := sleep(ctx, interval); err != nil {
				return "", selectedTier, false, errors.New("validate: onboarding interrupted")
			}
		}
	}
	return "", selectedTier, false, nil
}

func projectID(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var value string
	if json.Unmarshal(raw, &value) == nil {
		return value
	}
	var object struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &object) == nil {
		return object.ID
	}
	return ""
}

func (v *Validator) Add(ctx context.Context, registry *accounts.Registry, input accounts.Input) error {
	result, err := v.Validate(ctx, input.Tokens.AccessToken)
	if err != nil {
		return err
	}
	account, err := accounts.NewAccount(input)
	if err != nil {
		return err
	}
	now := time.Now()
	if v.Now != nil {
		now = v.Now()
	}
	evidence := accounts.Evidence{ProbeSucceeded: true, ProjectID: result.ProjectID, Tier: result.Tier, At: now}
	event := accounts.ProbeSucceeded
	if result.ProjectID == "" {
		event = accounts.ValidatedWithoutProject
	}
	if err := account.Transition(event, evidence); err != nil {
		return err
	}
	return registry.AddValidated(account)
}

func statusError(status int, body []byte) error {
	classified := accounts.Classify(status, body, nil, true)
	return mapError(classified)
}
func mapError(err error) error {
	var upstreamErr *accounts.UpstreamError
	if errors.As(err, &upstreamErr) {
		switch upstreamErr.Kind {
		case accounts.KindValidationRequired:
			return ErrValidationRequired
		case accounts.KindInvalidGrant:
			return ErrInvalidGrant
		case accounts.KindTOSViolation:
			return ErrTOSViolation
		}
	}
	return ErrRejected
}
