package adminui_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lyragate/internal/adminui"
)

func TestRenderDashboardExhaustedUnavailableBarsBadgesAndContracts(t *testing.T) {
	r, err := adminui.NewRenderer()
	if err != nil {
		t.Fatalf("NewRenderer failed: %v", err)
	}

	data := adminui.PageData{
		Version:         "1.1.4",
		Status:          "kill_switch",
		ModelsCount:     12,
		TotalAccounts:   4,
		HealthyAccounts: 1,
		SeamlessSwitch:  true,
		KillSwitch:      true,
		KillReason:      "tos_violation",
		GlobalPause:     true,
		PauseReason:     "schema_drift",
		BreakerTripped:  true,
		BreakerLayer:    "L2",
		CSRFToken:       "csrf-secret-check",
		Accounts: []adminui.AccountView{
			{
				ID:            "acc-kampus",
				Label:         "kampus@example.edu",
				State:         "healthy",
				ProjectID:     "proj-kampus",
				Tier:          "standard-tier",
				DailyRequests: 42,
				Roles: []adminui.RoleView{
					{Family: "claude", Role: "standby"},
					{Family: "gemini", Role: "active"},
				},
				RoleOptions:   []string{"claude", "gemini", "other"},
				DefaultFamily: "gemini",
				DefaultRole:   "active",
				LockedModels:  []string{"gemini-4-argon", "gemini-4-carbon"},
				TotalModels:   3,
				ModelGroups: []adminui.FamilyModelsView{
					{
						Family: "claude",
						Models: []adminui.ModelChipView{{ID: "claude-4-sonnet", Locked: false}},
					},
					{
						Family: "gemini",
						Models: []adminui.ModelChipView{
							{ID: "gemini-4-argon", Locked: true},
							{ID: "gemini-4-neon", Locked: false},
						},
					},
				},
				Quotas: []adminui.QuotaView{
					{
						Family:             "gemini",
						FiveHour:           "0%",
						FiveHourPercent:    0,
						FiveHourDashOffset: "125.66",
						FiveHourTone:       "ring-err",
						Weekly:             "20%",
						WeeklyPercent:      20,
						WeeklyDashOffset:   "100.53",
						WeeklyTone:         "ring-err",
						RingCircumference:  "125.66",
						Age:                "12s",
						ResetText:          "2026-12-05 09:32 UTC",
						Exhausted:          true,
						Unavailable:        true,
						Cooling:            true,
						Warning:            true,
					},
					{
						Family:             "claude",
						FiveHour:           "100%",
						FiveHourPercent:    100,
						FiveHourDashOffset: "0.00",
						FiveHourTone:       "ring-ok",
						Weekly:             "90%",
						WeeklyPercent:      90,
						WeeklyDashOffset:   "12.57",
						WeeklyTone:         "ring-ok",
						RingCircumference:  "125.66",
						Age:                "12s",
					},
				},
			},
			{
				ID:            "acc-parked",
				Label:         "parked@example.com",
				State:         "parked",
				RoleOptions:   []string{"claude", "gemini", "other"},
				DefaultFamily: "gemini",
				DefaultRole:   "active",
			},
			{
				ID:            "acc-tos",
				Label:         "tos@example.com",
				State:         "tos_blocked",
				RoleOptions:   []string{"claude", "gemini", "other"},
				DefaultFamily: "gemini",
				DefaultRole:   "active",
			},
			{
				ID:            "acc-unknown",
				Label:         "unknown@example.com",
				State:         "unknown",
				RoleOptions:   []string{"claude", "gemini", "other"},
				DefaultFamily: "gemini",
				DefaultRole:   "active",
			},
		},
		ActivityEntries: []adminui.ActivityEntryView{
			{Time: "21:00:00", Level: "warn", Message: "model_locked_refusal", Detail: "account_id=acc-kampus model=gemini-4-argon"},
		},
	}

	var buf bytes.Buffer
	if err := r.RenderDashboard(&buf, data); err != nil {
		t.Fatalf("RenderDashboard failed: %v", err)
	}
	html := buf.String()

	required := []string{
		"LyraGate Gateway Admin",
		"1.1.4",
		"1 / 4",
		"Seamless Switch",
		`class="pill accent">ON`,
		`htmx-indicator`,
		`name="csrf_token" value="csrf-secret-check"`,
		`hx-post="/admin/accounts/manual"`,
		`hx-post="/admin/oauth/start"`,
		`hx-post="/admin/oauth/callback"`,
		`hx-post="/admin/accounts/probe"`,
		`hx-post="/admin/accounts/park"`,
		`hx-post="/admin/accounts/unpark"`,
		`hx-post="/admin/accounts/role"`,
		`hx-post="/admin/stops/open-kill"`,
		`hx-post="/admin/stops/resume-pause"`,
		`hx-post="/admin/breaker/reset"`,
		`class="pill active">Kill Switch: AKTIF (tos_violation)`,
		`class="pill active">Global Pause: AKTIF (schema_drift)`,
		`class="pill active">Breaker: AKTIF (L2)`,
		`class="badge healthy">healthy`,
		`class="badge parked">parked`,
		`class="badge tos_blocked">tos_blocked`,
		`class="badge unknown">unknown`,
		`class="role-chip active">gemini: active`,
		`class="role-chip standby">claude: standby`,
		`name="family" value="gemini" checked`,
		`name="family" value="claude"`,
		`name="family" value="other"`,
		`name="role" value="active" checked`,
		`name="role" value="standby"`,
		`class="model-chip locked">gemini-4-argon [terkunci]`,
		`class="model-chip available">gemini-4-neon`,
		`class="badge q-exhausted">exhausted`,
		`class="badge q-unavailable">unavailable`,
		`class="badge q-cooling">cooldown`,
		`class="badge q-warning">warning`,
		`class="ring-svg"`,
		`class="ring-arc ring-err" cx="26" cy="26" r="20" stroke-dasharray="125.66" stroke-dashoffset="125.66"`,
		`class="ring-arc ring-ok" cx="26" cy="26" r="20" stroke-dasharray="125.66" stroke-dashoffset="0.00"`,
		`Reset: 2026-12-05 09:32 UTC`,
		`model_locked_refusal`,
		`sr-only`,
	}
	for _, needle := range required {
		if !strings.Contains(html, needle) {
			t.Errorf("rendered dashboard missing %q", needle)
		}
	}

	// Non-exhausted below 25% -> ring-warn; >= 25% -> ring-ok.
	dataWarn := adminui.PageData{
		Accounts: []adminui.AccountView{{
			ID:    "acc-warn",
			State: "healthy",
			Quotas: []adminui.QuotaView{{
				Family:             "gemini",
				FiveHour:           "20%",
				FiveHourPercent:    20,
				FiveHourDashOffset: "100.53",
				FiveHourTone:       "ring-warn",
				Weekly:             "50%",
				WeeklyPercent:      50,
				WeeklyDashOffset:   "62.83",
				WeeklyTone:         "ring-ok",
				RingCircumference:  "125.66",
				Age:                "5s",
			}},
		}},
	}
	var warnBuf bytes.Buffer
	if err := r.RenderPanel(&warnBuf, dataWarn); err != nil {
		t.Fatalf("RenderPanel failed: %v", err)
	}
	panelHTML := warnBuf.String()
	if !strings.Contains(panelHTML, `class="ring-arc ring-warn" cx="26" cy="26" r="20" stroke-dasharray="125.66" stroke-dashoffset="100.53"`) {
		t.Errorf("expected ring-warn for 20%%, got:\n%s", panelHTML)
	}
	if !strings.Contains(panelHTML, `class="ring-arc ring-ok" cx="26" cy="26" r="20" stroke-dasharray="125.66" stroke-dashoffset="62.83"`) {
		t.Errorf("expected ring-ok for 50%%, got:\n%s", panelHTML)
	}
}

func TestRenderLoginAndStaticAssets(t *testing.T) {
	r, err := adminui.NewRenderer()
	if err != nil {
		t.Fatalf("NewRenderer failed: %v", err)
	}
	var buf bytes.Buffer
	if err := r.RenderLogin(&buf, adminui.PageData{Version: "1.1.4", Error: "Kata sandi salah."}); err != nil {
		t.Fatalf("RenderLogin failed: %v", err)
	}
	loginHTML := buf.String()
	for _, needle := range []string{"login-card", "1.1.4", "Kata sandi salah.", `action="/login"`, `name="password"`} {
		if !strings.Contains(loginHTML, needle) {
			t.Errorf("login HTML missing %q", needle)
		}
	}

	h := adminui.StaticHandler()
	cssReq := httptest.NewRequest(http.MethodGet, "/static/style.css", nil)
	cssRec := httptest.NewRecorder()
	h.ServeHTTP(cssRec, cssReq)
	css := cssRec.Body.String()
	if cssRec.Code != http.StatusOK || !strings.Contains(css, "prefers-color-scheme: light") || !strings.Contains(css, "prefers-reduced-motion: reduce") {
		t.Fatalf("expected CSS with light scheme and reduced-motion, got code=%d", cssRec.Code)
	}

	jsReq := httptest.NewRequest(http.MethodGet, "/static/htmx.min.js", nil)
	jsRec := httptest.NewRecorder()
	h.ServeHTTP(jsRec, jsReq)
	if jsRec.Code != http.StatusOK || jsRec.Body.Len() == 0 {
		t.Fatalf("expected non-empty vendored htmx.min.js, got code=%d len=%d", jsRec.Code, jsRec.Body.Len())
	}
}
