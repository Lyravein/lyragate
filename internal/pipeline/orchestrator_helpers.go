package pipeline

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/breaker"
	"lyragate/internal/config"
	"lyragate/internal/quota"
)

func (o *Orchestrator) handleUpstreamError(
	accountID string,
	prepared *Prepared,
	dedupKey string,
	qctl *quota.Controller,
	err error,
) error {
	var uerr *accounts.UpstreamError
	if !errors.As(err, &uerr) {
		if o.Dedup != nil {
			o.Dedup.ClearNonQuota(dedupKey)
		}
		return &GatewayError{HTTPStatus: http.StatusBadGateway, Cause: err}
	}

	if uerr.Kind == accounts.KindQuotaExhausted {
		retryAfter := o.applyQuotaOverlay(prepared.QuotaFamily, uerr, qctl)
		return o.finishQuotaExhausted(dedupKey, uerr, retryAfter)
	}

	// Non-quota errors NEVER create a dedup entry.
	if o.Dedup != nil {
		o.Dedup.ClearNonQuota(dedupKey)
	}
	if uerr.Kind == accounts.KindLocalDeadline {
		if o.Breaker != nil {
			o.Breaker.RecordLocalDeadline()
		}
		return &GatewayError{HTTPStatus: http.StatusGatewayTimeout, Message: uerr.Error(), Retryable: true, Cause: uerr}
	}
	if o.RegisterSecret != nil && uerr.ValidationURL != "" {
		o.RegisterSecret(uerr.ValidationURL)
	}
	if o.Stops != nil {
		out, _ := o.Stops.RecordUpstreamError(accountID, prepared.UpstreamModel, true, uerr, uerr.ValidationURL)
		if out.FeedModelHealth && o.Breaker != nil {
			o.Breaker.RecordUpstreamFailure(prepared.UpstreamModel, uerr.Kind)
		}
	} else if o.Breaker != nil && uerr.Kind != accounts.KindClientError {
		o.Breaker.RecordUpstreamFailure(prepared.UpstreamModel, uerr.Kind)
	}

	status := http.StatusBadGateway
	if uerr.Kind == accounts.KindValidationRequired || uerr.Kind == accounts.KindInvalidGrant || uerr.Kind == accounts.KindTOSViolation {
		status = http.StatusBadRequest
	} else if uerr.Kind == accounts.KindClientError {
		if uerr.Status >= 400 && uerr.Status < 500 {
			status = uerr.Status
		} else {
			status = http.StatusBadRequest
		}
	}
	return &GatewayError{
		HTTPStatus: status,
		Message:    uerr.Error(),
		Retryable:  uerr.Retryable,
		Cause:      uerr,
	}
}

func (o *Orchestrator) selectAccount(family string) (string, string, error) {
	if o.Registry == nil {
		return "", "", &GatewayError{HTTPStatus: http.StatusServiceUnavailable, Message: ErrNoActiveAccount.Error(), Cause: ErrNoActiveAccount}
	}
	snap := o.Registry.Snapshot()
	id := snap.ActiveByFamily[family]
	if id == "" {
		return "", "", &GatewayError{HTTPStatus: http.StatusServiceUnavailable, Message: ErrNoActiveAccount.Error(), Cause: ErrNoActiveAccount}
	}
	for _, a := range snap.Accounts {
		if a.ID() == id {
			return a.ID(), a.ProjectID(), nil
		}
	}
	return "", "", &GatewayError{HTTPStatus: http.StatusServiceUnavailable, Message: ErrNoActiveAccount.Error(), Cause: ErrNoActiveAccount}
}

func (o *Orchestrator) tokenForDispatch(ctx context.Context, accountID string) (string, error) {
	if o.Refresher != nil {
		return o.Refresher.BeforeDispatch(ctx, accountID)
	}
	if o.Registry != nil {
		for _, a := range o.Registry.Snapshot().Accounts {
			if a.ID() == accountID {
				return a.Tokens().AccessToken, nil
			}
		}
	}
	return "", accounts.ErrNotFound
}

func isQuotaExhaustionView(v quota.View) bool {
	if v.Unavailable {
		return false
	}
	if v.Exhausted {
		return true
	}
	return !v.Observed.IsZero() && v.Fraction < config.QuotaStopFraction
}

func (o *Orchestrator) admitQuota(accountID, family, dedupKey string, attempt int) (*quota.Controller, *switchCandidateError, *GatewayError) {
	qctl := o.quotaFor(accountID)
	if qctl == nil {
		return nil, nil, nil
	}
	v := qctl.View(family)
	adm := Admit(family, func(string) (quota.View, bool) {
		if v.Observed.IsZero() && !v.Exhausted && !v.Unavailable {
			return v, false
		}
		return v, true
	})
	stale := !v.Observed.IsZero() && o.now().Sub(v.Observed) > config.QuotaBusyMaxAge
	if adm == PollFirst || stale {
		if err := qctl.Preflight(family); err != nil {
			verdictErr := o.honestQuotaVerdict(qctl, family, err)
			gerr := o.quotaGatewayError(qctl, family, dedupKey, verdictErr)
			if o.SeamlessSwitch && attempt < config.SwitchMaxRedispatch && isQuotaExhaustionView(qctl.View(family)) {
				return qctl, &switchCandidateError{qctl: qctl, preflight: gerr}, nil
			}
			if attempt > 0 && o.Dedup != nil {
				if errors.Is(verdictErr, quota.ErrCooling) {
					o.Dedup.PromoteQuota(dedupKey, gerr.RetryAfter)
				} else {
					o.Dedup.ClearNonQuota(dedupKey)
				}
			}
			return qctl, nil, gerr
		}
	} else if adm == Refuse {
		verdictErr := quota.ErrCooling
		if v.Unavailable {
			verdictErr = quota.ErrUnavailable
		}
		gerr := o.quotaGatewayError(qctl, family, dedupKey, verdictErr)
		if o.SeamlessSwitch && attempt < config.SwitchMaxRedispatch && isQuotaExhaustionView(v) {
			return qctl, &switchCandidateError{qctl: qctl, preflight: gerr}, nil
		}
		if attempt > 0 && o.Dedup != nil && errors.Is(verdictErr, quota.ErrCooling) {
			o.Dedup.PromoteQuota(dedupKey, gerr.RetryAfter)
		}
		return qctl, nil, gerr
	}
	if err := qctl.Record(family); err != nil {
		verdictErr := o.honestQuotaVerdict(qctl, family, err)
		gerr := o.quotaGatewayError(qctl, family, dedupKey, verdictErr)
		if o.SeamlessSwitch && attempt < config.SwitchMaxRedispatch && isQuotaExhaustionView(qctl.View(family)) {
			return qctl, &switchCandidateError{qctl: qctl, preflight: gerr}, nil
		}
		if attempt > 0 && o.Dedup != nil {
			if errors.Is(verdictErr, quota.ErrCooling) {
				o.Dedup.PromoteQuota(dedupKey, gerr.RetryAfter)
			} else {
				o.Dedup.ClearNonQuota(dedupKey)
			}
		}
		return qctl, nil, gerr
	}
	return qctl, nil, nil
}

func (o *Orchestrator) honestQuotaVerdict(qctl *quota.Controller, family string, err error) error {
	if errors.Is(err, quota.ErrCooling) || errors.Is(err, quota.ErrUnavailable) {
		return err
	}
	if qctl != nil {
		post := qctl.View(family)
		if post.Unavailable {
			return quota.ErrUnavailable
		}
		if post.Cooling || !post.Cooldown.IsZero() {
			return quota.ErrCooling
		}
	}
	return err
}

func (o *Orchestrator) quotaGatewayError(qctl *quota.Controller, family, dedupKey string, err error) *GatewayError {
	v := qctl.View(family)
	var retryAfter time.Duration
	if !v.Cooldown.IsZero() && v.Cooldown.After(o.now()) {
		retryAfter = v.Cooldown.Sub(o.now())
	} else {
		retryAfter = config.QuotaCacheFloor
	}
	retryAfter = o.clampRetryAfter(dedupKey, retryAfter)
	return &GatewayError{
		HTTPStatus: http.StatusTooManyRequests,
		Message:    err.Error(),
		Retryable:  false,
		RetryAfter: retryAfter,
		Cause:      err,
	}
}

func (o *Orchestrator) clampRetryAfter(dedupKey string, d time.Duration) time.Duration {
	if o.Dedup != nil && dedupKey != "" {
		if rem := o.Dedup.RemainingTTL(dedupKey); rem > d {
			return rem
		}
	}
	return d
}

func extractToolPattern(openAIResp []byte) string {
	var resp struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(openAIResp, &resp) != nil || len(resp.Choices) == 0 {
		return ""
	}
	tcs := resp.Choices[0].Message.ToolCalls
	if len(tcs) == 0 {
		return ""
	}
	b, err := json.Marshal(tcs)
	if err != nil {
		return ""
	}
	return string(b)
}

func breakerGatewayError(err error) *GatewayError {
	var berr *breaker.BreakerError
	if errors.As(err, &berr) {
		status := http.StatusTooManyRequests
		if berr.Retryable {
			status = http.StatusServiceUnavailable
		}
		return &GatewayError{
			HTTPStatus: status,
			Message:    berr.Error(),
			Retryable:  berr.Retryable,
			RetryAfter: berr.RetryAfter,
			Cause:      berr,
		}
	}
	return &GatewayError{HTTPStatus: http.StatusServiceUnavailable, Cause: err}
}

type streamToolCall struct {
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type streamToolAccumulator struct {
	calls []streamToolCall
}

func (a *streamToolAccumulator) consume(chunkData []byte) {
	raw := strings.TrimSpace(string(chunkData))
	raw = strings.TrimPrefix(raw, "data:")
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[DONE]" {
		return
	}
	var payload struct {
		Choices []struct {
			Delta struct {
				ToolCalls []struct {
					Index    int `json:"index"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal([]byte(raw), &payload) != nil || len(payload.Choices) == 0 {
		return
	}
	for _, tc := range payload.Choices[0].Delta.ToolCalls {
		idx := tc.Index
		if idx < 0 {
			idx = 0
		}
		for len(a.calls) <= idx {
			a.calls = append(a.calls, streamToolCall{})
		}
		if tc.Function.Name != "" {
			a.calls[idx].Function.Name += tc.Function.Name
		}
		if tc.Function.Arguments != "" {
			a.calls[idx].Function.Arguments += tc.Function.Arguments
		}
	}
}

func (a *streamToolAccumulator) pattern() string {
	if len(a.calls) == 0 {
		return ""
	}
	b, err := json.Marshal(a.calls)
	if err != nil {
		return ""
	}
	return string(b)
}

func computeLastStepIndex(requestBody []byte) int {
	var req struct {
		Contents []struct {
			Parts []struct {
				FunctionResponse json.RawMessage `json:"functionResponse"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if json.Unmarshal(requestBody, &req) != nil || len(req.Contents) <= 1 {
		return 0
	}
	steps := 0
	for _, entry := range req.Contents[1:] {
		funcResponses := 0
		for _, p := range entry.Parts {
			if len(p.FunctionResponse) > 0 && string(p.FunctionResponse) != "null" {
				funcResponses++
			}
		}
		if funcResponses > 0 {
			steps += funcResponses
		} else {
			steps++
		}
	}
	return steps
}

func formatAgentRequestID(cascadeID string, tsMillis int64, trajectoryID string, lastStepIndex int) string {
	if lastStepIndex < 0 {
		lastStepIndex = 0
	}
	return fmt.Sprintf("agent/%s/%d/%s/%d", cascadeID, tsMillis, trajectoryID, lastStepIndex+1)
}

func newRequestID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "req-" + hex.EncodeToString(b[:])
}
