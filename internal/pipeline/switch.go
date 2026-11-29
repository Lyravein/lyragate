package pipeline

import (
	"errors"
	"maps"
	"net/http"
	"sort"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/config"
	"lyragate/internal/quota"
)

type switchCandidateError struct {
	uerr      *accounts.UpstreamError
	qctl      *quota.Controller
	preflight *GatewayError
}

func (o *Orchestrator) quotaFor(accountID string) *quota.Controller {
	if o.QuotaFor != nil {
		return o.QuotaFor(accountID)
	}
	if o.Quotas != nil {
		return o.Quotas[accountID]
	}
	return nil
}

func (o *Orchestrator) canSwitchOnError(attempt int, err error) (*accounts.UpstreamError, bool) {
	if !o.SeamlessSwitch || attempt >= config.SwitchMaxRedispatch {
		return nil, false
	}
	var uerr *accounts.UpstreamError
	if !errors.As(err, &uerr) || uerr.Kind != accounts.KindQuotaExhausted || !uerr.Exhausted {
		return nil, false
	}
	return uerr, true
}

func (o *Orchestrator) applyQuotaOverlay(family string, uerr *accounts.UpstreamError, qctl *quota.Controller) time.Duration {
	var retryAfter time.Duration
	if qctl != nil {
		if until, applyErr := qctl.ApplyError(family, uerr); applyErr == nil && !until.IsZero() {
			if d := until.Sub(o.now()); d > retryAfter {
				retryAfter = d
			}
		}
	}
	if uerr != nil && uerr.RetryAfter > retryAfter {
		retryAfter = uerr.RetryAfter
	}
	return retryAfter
}

func (o *Orchestrator) finishQuotaExhausted(dedupKey string, uerr *accounts.UpstreamError, retryAfter time.Duration) *GatewayError {
	if o.Dedup != nil && dedupKey != "" {
		if ttl := o.Dedup.PromoteQuota(dedupKey, retryAfter); ttl > retryAfter {
			retryAfter = ttl
		}
	}
	return &GatewayError{
		HTTPStatus: http.StatusTooManyRequests,
		Message:    uerr.Error(),
		Retryable:  false,
		RetryAfter: retryAfter,
		Cause:      uerr,
	}
}

func (o *Orchestrator) ensureSwitchLoadedLocked() {
	if o.switchLoaded {
		return
	}
	o.switchLoaded = true
	if o.demotedAt == nil {
		o.demotedAt = make(map[string]map[string]time.Time)
	}
	if o.SwitchStore == nil {
		return
	}
	snap, err := o.SwitchStore.Load()
	if err != nil || len(snap.DemotedAt) == 0 {
		return
	}
	for fam, perAcc := range snap.DemotedAt {
		if fam == "" || len(perAcc) == 0 {
			continue
		}
		dst := make(map[string]time.Time, len(perAcc))
		for id, ts := range perAcc {
			if id != "" && !ts.IsZero() {
				dst[id] = ts.UTC()
			}
		}
		if len(dst) > 0 {
			o.demotedAt[fam] = dst
		}
	}
}

func (o *Orchestrator) cloneDemotedLocked() SwitchSnapshot {
	out := SwitchSnapshot{DemotedAt: make(map[string]map[string]time.Time, len(o.demotedAt))}
	for fam, perAcc := range o.demotedAt {
		if len(perAcc) > 0 {
			out.DemotedAt[fam] = maps.Clone(perAcc)
		}
	}
	return out
}

func (o *Orchestrator) recordDemotionLocked(family, demotedID, promotedID string, at time.Time) {
	if o.demotedAt == nil {
		o.demotedAt = make(map[string]map[string]time.Time)
	}
	perFam := o.demotedAt[family]
	if perFam == nil {
		perFam = make(map[string]time.Time)
		o.demotedAt[family] = perFam
	}
	perFam[demotedID] = at.UTC()
	delete(perFam, promotedID)
	if o.SwitchStore != nil {
		if err := o.SwitchStore.Save(o.cloneDemotedLocked()); err != nil && o.Activity != nil {
			o.Activity.Warn("seamless_switch_persist_failed", "family", family, "error", err.Error())
		}
	}
}

func (o *Orchestrator) demotedAtLocked(family, accountID string) time.Time {
	if o.demotedAt == nil {
		return time.Time{}
	}
	return o.demotedAt[family][accountID]
}

// trySeamlessSwitch applies the exhausted overlay on failedID, then promotes an
// eligible standby account for family (respecting SwitchBackMinDwell and quota
// recovery for demoted accounts). Returns the new active account on success.
func (o *Orchestrator) trySeamlessSwitch(
	family string,
	failedID string,
	uerr *accounts.UpstreamError,
	qctl *quota.Controller,
) (string, string, time.Duration, bool) {
	now := o.now()
	var retryAfter time.Duration
	if uerr != nil {
		retryAfter = o.applyQuotaOverlay(family, uerr, qctl)
	} else if qctl != nil {
		if cd := qctl.View(family).Cooldown; !cd.IsZero() && cd.After(now) {
			retryAfter = cd.Sub(now)
		}
	}
	if o.Registry == nil {
		return "", "", retryAfter, false
	}

	o.switchMu.Lock()
	o.ensureSwitchLoadedLocked()
	snap := o.Registry.Snapshot()

	if cur := snap.ActiveByFamily[family]; cur != "" && cur != failedID {
		for _, a := range snap.Accounts {
			if a.ID() == cur && o.accountHealthyForSwitch(a) {
				o.switchMu.Unlock()
				return a.ID(), a.ProjectID(), 0, true
			}
		}
	}

	// Preflight eligible standbys that lack a fresh observation (unpolled,
	// stale beyond QuotaBusyMaxAge, unavailable, or predating demotion).
	var needPoll []*quota.Controller
	for _, a := range snap.Accounts {
		if a.ID() == failedID || a.Roles()[family] != accounts.Standby || !o.accountHealthyForSwitch(a) {
			continue
		}
		demoted := o.demotedAtLocked(family, a.ID())
		if !demoted.IsZero() && now.Before(demoted.Add(config.SwitchBackMinDwell)) {
			continue
		}
		cq := o.quotaFor(a.ID())
		if cq == nil {
			continue
		}
		v := cq.View(family)
		if v.Observed.IsZero() ||
			now.Sub(v.Observed) > config.QuotaBusyMaxAge ||
			v.Unavailable ||
			(!demoted.IsZero() && !v.Observed.After(demoted)) {
			needPoll = append(needPoll, cq)
		}
	}
	if len(needPoll) > 0 {
		o.switchMu.Unlock()
		for _, cq := range needPoll {
			_ = cq.Preflight(family)
		}
		o.switchMu.Lock()
		o.ensureSwitchLoadedLocked()
		now = o.now()
		snap = o.Registry.Snapshot()
		if cur := snap.ActiveByFamily[family]; cur != "" && cur != failedID {
			for _, a := range snap.Accounts {
				if a.ID() == cur && o.accountHealthyForSwitch(a) {
					o.switchMu.Unlock()
					return a.ID(), a.ProjectID(), 0, true
				}
			}
		}
	}
	defer o.switchMu.Unlock()

	if snap.ActiveByFamily[family] != failedID {
		return "", "", retryAfter, false
	}
	cand, ok := o.selectStandbyForSwitchLocked(snap, family, failedID, now)
	if !ok {
		return "", "", retryAfter, false
	}
	if err := o.Registry.AssignRole(cand.ID(), family, accounts.Active); err != nil {
		o.logSwitch("error", family, failedID, cand.ID(), err.Error())
		return "", "", retryAfter, false
	}
	o.recordDemotionLocked(family, failedID, cand.ID(), now)
	o.logSwitch("ok", family, failedID, cand.ID(), "quota_exhausted")
	return cand.ID(), cand.ProjectID(), 0, true
}

func (o *Orchestrator) accountHealthyForSwitch(a accounts.Account) bool {
	if a.State() != accounts.Healthy {
		return false
	}
	if o.Stops != nil && o.Stops.CheckGenerate(a.ID()) != nil {
		return false
	}
	return true
}

type standbyCandidate struct {
	account  accounts.Account
	fraction float64
}

func (o *Orchestrator) selectStandbyForSwitchLocked(
	snap accounts.Snapshot,
	family string,
	failedID string,
	now time.Time,
) (accounts.Account, bool) {
	var eligible []standbyCandidate
	for _, a := range snap.Accounts {
		if a.ID() == failedID || a.Roles()[family] != accounts.Standby || !o.accountHealthyForSwitch(a) {
			continue
		}
		frac, ok := o.standbyQuotaEligibleLocked(a, family, now)
		if !ok {
			continue
		}
		eligible = append(eligible, standbyCandidate{account: a, fraction: frac})
	}
	if len(eligible) == 0 {
		return accounts.Account{}, false
	}
	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].fraction != eligible[j].fraction {
			return eligible[i].fraction > eligible[j].fraction
		}
		return eligible[i].account.ID() < eligible[j].account.ID()
	})
	return eligible[0].account, true
}

func (o *Orchestrator) standbyQuotaEligibleLocked(a accounts.Account, family string, now time.Time) (float64, bool) {
	demoted := o.demotedAtLocked(family, a.ID())
	if !demoted.IsZero() && now.Before(demoted.Add(config.SwitchBackMinDwell)) {
		return 0, false
	}

	if cq := o.quotaFor(a.ID()); cq != nil {
		v := cq.View(family)
		if !v.Available() || v.Observed.IsZero() || now.Sub(v.Observed) > config.QuotaBusyMaxAge {
			return 0, false
		}
		if !demoted.IsZero() && !v.Observed.After(demoted) {
			return 0, false
		}
		if v.Fraction <= config.QuotaWarningFraction {
			return 0, false
		}
		return v.Fraction, true
	}

	q, hasQuota := a.Quotas()[family]
	if !hasQuota || q.ObservedAt.IsZero() || now.Sub(q.ObservedAt) > config.QuotaBusyMaxAge {
		return 0, false
	}
	if !demoted.IsZero() && !q.ObservedAt.After(demoted) {
		return 0, false
	}
	if q.Cooling || q.Exhausted {
		return 0, false
	}
	minFrac := q.RemainingFraction
	if q.WeeklyRemainingFraction < minFrac {
		minFrac = q.WeeklyRemainingFraction
	}
	if minFrac <= config.QuotaWarningFraction {
		return 0, false
	}
	return minFrac, true
}

func (o *Orchestrator) logSwitch(outcome, family, fromID, toID, reason string) {
	if o.Activity == nil {
		return
	}
	o.Activity.Info(
		"seamless_switch",
		"outcome", outcome,
		"family", family,
		"from_account", fromID,
		"to_account", toID,
		"reason", reason,
	)
}
