package admin

import (
	"testing"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/catalog"
	"lyragate/internal/health"
	"lyragate/internal/quota"
)

func TestBuildPageDataProjectsQuotaNumbersFlagsResetAndAccountRoles(t *testing.T) {
	now := time.Date(2026, 11, 28, 20, 0, 0, 0, time.UTC)
	resetGemini := time.Date(2026, 12, 5, 9, 32, 0, 0, time.UTC)
	resetClaude5h := now.Add(3 * time.Hour)
	resetClaudeWeekly := now.Add(48 * time.Hour)

	acc1, err := accounts.NewAccount(accounts.Input{
		ID:        "acc-kampus",
		Label:     "kampus@example.edu",
		ProjectID: "proj-kampus",
		Tier:      "standard-tier",
		Tokens: accounts.Tokens{
			AccessToken:  "SYNTHETIC_PROJ_ACCESS_1",
			RefreshToken: "SYNTHETIC_PROJ_REFRESH_1",
			ExpiresAt:    now.Add(time.Hour),
		},
		StoredAt: now.Add(-time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = acc1.Transition(accounts.ProbeSucceeded, accounts.Evidence{ProbeSucceeded: true, ProjectID: "proj-kampus", Tier: "standard-tier", At: now})

	acc2, err := accounts.NewAccount(accounts.Input{
		ID:        "acc-delta",
		Label:     "delta@example.edu",
		ProjectID: "proj-delta",
		Tokens: accounts.Tokens{
			AccessToken:  "SYNTHETIC_PROJ_ACCESS_2",
			RefreshToken: "SYNTHETIC_PROJ_REFRESH_2",
			ExpiresAt:    now.Add(time.Hour),
		},
		StoredAt: now.Add(-time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = acc2.Transition(accounts.ProbeSucceeded, accounts.Evidence{ProbeSucceeded: true, ProjectID: "proj-delta", At: now})

	reg, err := accounts.NewRegistry(
		accounts.Snapshot{Accounts: []accounts.Account{acc1, acc2}, ActiveByFamily: map[string]string{}},
		func(accounts.Snapshot) error { return nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.AssignRole("acc-kampus", "gemini", accounts.Active); err != nil {
		t.Fatal(err)
	}
	if err := reg.AssignRole("acc-delta", "gemini", accounts.Standby); err != nil {
		t.Fatal(err)
	}
	if err := reg.AssignRole("acc-delta", "claude", accounts.Active); err != nil {
		t.Fatal(err)
	}
	if err := reg.UpdateQuota("acc-kampus", "gemini", accounts.QuotaObservation{
		RemainingFraction: 0.0,
		ObservedAt:        now.Add(-30 * time.Second),
		ResetAt:           resetGemini,
		Exhausted:         true,
		Weekly:            &accounts.QuotaBucket{RemainingFraction: 0.42, ResetAt: resetGemini},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.UpdateQuota("acc-delta", "claude", accounts.QuotaObservation{
		RemainingFraction: 0.25,
		ObservedAt:        now.Add(-15 * time.Second),
		ResetAt:           resetClaude5h,
		Weekly:            &accounts.QuotaBucket{RemainingFraction: 0.88, ResetAt: resetClaudeWeekly},
	}); err != nil {
		t.Fatal(err)
	}

	hCtl := health.NewHandler(health.Dependencies{
		Version:  "1.1.0",
		Registry: reg,
		Clock:    func() time.Time { return now },
		QuotaFamilies: func(accountID string) map[string]quota.FamilyView {
			if accountID == "acc-delta" {
				return map[string]quota.FamilyView{
					"gemini": {
						Unavailable: true,
					},
				}
			}
			return nil
		},
	})

	cat, err := catalog.Open(
		func(time.Time) ([]string, error) {
			return []string{"gemini-4-neon", "gemini-4-argon", "gemini-4-argon-disabled", "claude-4-sonnet"}, nil
		},
		nil,
		catalog.WithClock(func() time.Time { return now }),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cat.List(true); err != nil {
		t.Fatal(err)
	}

	h, err := NewHandler(Dependencies{
		Version:  "1.1.0",
		Clock:    func() time.Time { return now },
		Registry: reg,
		Catalog:  cat,
		Health:   hCtl,
		LockedModels: func(accountID string) []string {
			if accountID == "acc-kampus" {
				return []string{"gemini-4-argon", "gemini-4-neon"}
			}
			return nil
		},
		SeamlessSwitch: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	pd := h.buildPageData("csrf-1", "", false)
	if !pd.SeamlessSwitch || pd.TotalAccounts != 2 || pd.HealthyAccounts != 2 || pd.ModelsCount != 4 {
		t.Fatalf("unexpected summary projection: switch=%v total=%d healthy=%d models=%d", pd.SeamlessSwitch, pd.TotalAccounts, pd.HealthyAccounts, pd.ModelsCount)
	}
	if len(pd.Accounts) != 2 {
		t.Fatalf("expected 2 accounts, got %d", len(pd.Accounts))
	}

	kampus := pd.Accounts[0]
	if len(kampus.LockedModels) != 2 || kampus.LockedModels[0] != "gemini-4-argon" || kampus.LockedModels[1] != "gemini-4-neon" {
		t.Fatalf("unexpected kampus LockedModels: %+v", kampus.LockedModels)
	}
	if kampus.DefaultFamily != "gemini" || kampus.DefaultRole != "active" || len(kampus.RoleOptions) != 3 {
		t.Fatalf("unexpected kampus role controls: opts=%v def=%s/%s", kampus.RoleOptions, kampus.DefaultFamily, kampus.DefaultRole)
	}
	if kampus.TotalModels != 3 || len(kampus.ModelGroups) != 2 {
		t.Fatalf("expected 3 deduplicated base models across 2 families (disabled collapsed), got total=%d groups=%+v", kampus.TotalModels, kampus.ModelGroups)
	}
	if kampus.ModelGroups[1].Family != "gemini" || !kampus.ModelGroups[1].Models[0].Locked || !kampus.ModelGroups[1].Models[1].Locked {
		t.Fatalf("expected gemini models locked for kampus, got %+v", kampus.ModelGroups)
	}
	if len(kampus.Roles) != 1 || kampus.Roles[0].Family != "gemini" || kampus.Roles[0].Role != "active" {
		t.Fatalf("unexpected kampus roles: %+v", kampus.Roles)
	}
	if len(kampus.Quotas) != 1 {
		t.Fatalf("expected 1 quota for kampus, got %d", len(kampus.Quotas))
	}
	kq := kampus.Quotas[0]
	if kq.Family != "gemini" || kq.FiveHourPercent != 0 || kq.WeeklyPercent != 42 || kq.FiveHour != "0%" || kq.Weekly != "42%" {
		t.Fatalf("unexpected kampus quota percents: %+v", kq)
	}
	if kq.RingCircumference != "125.66" || kq.FiveHourDashOffset != "125.66" || kq.FiveHourTone != "ring-err" || kq.WeeklyTone != "ring-err" {
		t.Fatalf("unexpected kampus ring projection: %+v", kq)
	}
	if !kq.Exhausted || !kq.Cooling || !kq.Warning || kq.Unavailable {
		t.Fatalf("unexpected kampus quota flags: %+v", kq)
	}
	if kq.ResetText != "2026-12-05 09:32 UTC" || kq.Age != "30s" {
		t.Fatalf("unexpected kampus reset/age: reset=%q age=%q", kq.ResetText, kq.Age)
	}

	delta := pd.Accounts[1]
	if len(delta.Roles) != 2 || delta.Roles[0].Family != "claude" || delta.Roles[0].Role != "active" || delta.Roles[1].Family != "gemini" || delta.Roles[1].Role != "standby" {
		t.Fatalf("unexpected sorted delta roles: %+v", delta.Roles)
	}
	if len(delta.Quotas) != 2 {
		t.Fatalf("expected 2 sorted quotas for delta (claude + unavailable gemini), got %+v", delta.Quotas)
	}
	cq := delta.Quotas[0]
	if cq.Family != "claude" || cq.FiveHourPercent != 25 || cq.WeeklyPercent != 88 || !cq.Warning || cq.Exhausted || cq.Cooling {
		t.Fatalf("unexpected claude quota projection: %+v", cq)
	}
	if cq.FiveHourTone != "ring-ok" || cq.WeeklyTone != "ring-ok" || cq.FiveHourDashOffset != "94.25" {
		t.Fatalf("unexpected claude ring projection: %+v", cq)
	}
	if err := reg.UpdateQuota("acc-delta", "claude", accounts.QuotaObservation{
		RemainingFraction: 0.20,
		ObservedAt:        now,
		ResetAt:           resetClaude5h,
		Weekly:            &accounts.QuotaBucket{RemainingFraction: 1.0, ResetAt: resetClaudeWeekly},
	}); err != nil {
		t.Fatal(err)
	}
	pdLow := h.buildPageData("csrf-1", "", false)
	cqLow := pdLow.Accounts[1].Quotas[0]
	if cqLow.FiveHourPercent != 20 || cqLow.FiveHourTone != "ring-warn" || cqLow.FiveHourDashOffset != "100.53" {
		t.Fatalf("expected ring-warn 100.53 for 20%%, got %+v", cqLow)
	}
	if cqLow.WeeklyPercent != 100 || cqLow.WeeklyTone != "ring-ok" || cqLow.WeeklyDashOffset != "0.00" {
		t.Fatalf("expected ring-ok 0.00 for 100%%, got %+v", cqLow)
	}
	if cq.ResetText == "" || cq.Age != "15s" {
		t.Fatalf("expected claude reset text and 15s age, got reset=%q age=%q", cq.ResetText, cq.Age)
	}
	gq := delta.Quotas[1]
	if gq.Family != "gemini" || !gq.Unavailable || gq.Age != "-" {
		t.Fatalf("expected unavailable gemini quota with Age '-', got %+v", gq)
	}
}
