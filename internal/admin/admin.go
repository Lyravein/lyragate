package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/adminui"
	"lyragate/internal/breaker"
	"lyragate/internal/catalog"
	"lyragate/internal/config"
	"lyragate/internal/health"
	"lyragate/internal/oauth"
	"lyragate/internal/pipeline"
	"lyragate/internal/stops"
	"lyragate/internal/validate"
	"lyragate/internal/variants"
)

const (
	sessionCookieName = "aegis_session"
	adminTokenHeader  = "X-Admin-Token"
)

var oauthScopes = []string{
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
	"https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/experimentsandconfigs",
}

// Dependencies wires all admin actions to their owning packages.
type Dependencies struct {
	Version            string
	Locked             bool
	LockError          string
	AdminHashPath      string
	ActivityLogPath    string
	ListenPort         string
	Clock              func() time.Time
	Logger             *slog.Logger
	Activity           *slog.Logger
	Registry           *accounts.Registry
	Validator          *validate.Validator
	OAuthClient        *oauth.Client
	OAuthCreds         oauth.Credentials
	OAuthStates        *oauth.OAuthStates
	UserInfoEmail      func(ctx context.Context, accessToken string) (string, error)
	Stops              *stops.Controller
	Breaker            *breaker.Controller
	Catalog            *catalog.Catalog
	Health             *health.Handler
	RefreshAccount     func(ctx context.Context, accountID string) error
	ProbeAccount       func(ctx context.Context, accountID string) (stops.UnparkResult, error)
	ReprovisionAccount func(ctx context.Context, accountID string) (stops.UnparkResult, error)
	RefreshCatalog     func(ctx context.Context) error
	LockedModels       func(accountID string) []string
	HiddenModels       *pipeline.HiddenModelsRegistry
	SeamlessSwitch     bool
}

// Handler serves the admin UI, authentication, and action endpoints.
type Handler struct {
	deps     Dependencies
	ui       *adminui.Renderer
	sessions *SessionManager
	limiter  *RateLimiter
}

// NewHandler creates an admin Handler.
func NewHandler(deps Dependencies) (*Handler, error) {
	if deps.Clock == nil {
		deps.Clock = func() time.Time { return time.Now().UTC() }
	}
	if deps.OAuthStates == nil {
		deps.OAuthStates = oauth.NewOAuthStates()
	}
	if deps.ListenPort == "" {
		deps.ListenPort = "8790"
	}
	ui, err := adminui.NewRenderer()
	if err != nil {
		return nil, err
	}
	return &Handler{
		deps:     deps,
		ui:       ui,
		sessions: NewSessionManager(deps.Clock),
		limiter:  NewRateLimiter(deps.Clock),
	}, nil
}

// OAuthReady reports whether all OAuth and validation dependencies are wired.
func (h *Handler) OAuthReady() bool {
	return h != nil &&
		h.deps.Registry != nil &&
		h.deps.OAuthClient != nil &&
		h.deps.OAuthClient.HTTP != nil &&
		h.deps.Validator != nil &&
		h.deps.Validator.Call != nil &&
		h.deps.UserInfoEmail != nil
}

// Register attaches all admin routes and static assets to mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.Handle("/static/", adminui.StaticHandler())
	mux.HandleFunc("/", h.handleRoot)
	mux.HandleFunc("/login", h.handleLogin)
	mux.HandleFunc("/logout", h.handleLogout)
	mux.HandleFunc("/admin", h.handleDashboard)
	mux.HandleFunc("/admin/accounts/manual", h.withWriteAuth(h.handleManualAdd))
	mux.HandleFunc("/admin/oauth/start", h.withWriteAuth(h.handleOAuthStart))
	mux.HandleFunc("/admin/oauth/callback", h.withWriteAuth(h.handleOAuthCallback))
	mux.HandleFunc("/admin/accounts/probe", h.withWriteAuth(h.handleProbe))
	mux.HandleFunc("/admin/accounts/reprovision", h.withWriteAuth(h.handleReprovision))
	mux.HandleFunc("/admin/accounts/role", h.withWriteAuth(h.handleAssignRole))
	mux.HandleFunc("/admin/accounts/switch", h.withWriteAuth(h.handleForceSwitch))
	mux.HandleFunc("/admin/accounts/park", h.withWriteAuth(h.handlePark))
	mux.HandleFunc("/admin/accounts/unpark", h.withWriteAuth(h.handleUnpark))
	mux.HandleFunc("/admin/stops/resume-pause", h.withWriteAuth(h.handleResumePause))
	mux.HandleFunc("/admin/stops/open-kill", h.withWriteAuth(h.handleOpenKillSwitch))
	mux.HandleFunc("/admin/stops/test-force", h.withWriteAuth(h.handleTestForceStop))
	mux.HandleFunc("/admin/breaker/reset", h.withWriteAuth(h.handleResetBreaker))
	mux.HandleFunc("/admin/catalog/refresh", h.withWriteAuth(h.handleRefreshCatalog))
	mux.HandleFunc("/admin/models/hide", h.withWriteAuth(h.handleHideModel))
	mux.HandleFunc("/admin/models/unhide", h.withWriteAuth(h.handleUnhideModel))
}

func (h *Handler) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		_ = h.ui.RenderLogin(w, adminui.PageData{Version: h.deps.Version})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	key := "pw:" + clientKey(r)
	if !h.limiter.Allow(key) {
		w.WriteHeader(http.StatusTooManyRequests)
		_ = h.ui.RenderLogin(w, adminui.PageData{Version: h.deps.Version, Error: "Terlalu banyak percobaan login gagal. Coba lagi nanti."})
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	password := r.FormValue("password")
	if !VerifyPassword(h.deps.AdminHashPath, password) {
		h.limiter.RecordFailure(key)
		if h.deps.Logger != nil {
			h.deps.Logger.Warn("admin login failed", "remote", clientKey(r))
		}
		h.logActivity("admin_login_failed", "error", "remote", clientKey(r), "reason", "invalid_password")
		w.WriteHeader(http.StatusUnauthorized)
		_ = h.ui.RenderLogin(w, adminui.PageData{Version: h.deps.Version, Error: "Kata sandi salah."})
		return
	}
	h.limiter.Reset(key)
	sid, _, err := h.sessions.Create()
	if err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if sid, _, ok := h.authenticateSession(r); ok {
		if err := r.ParseForm(); err == nil && h.sessions.VerifyCSRF(sid, r.FormValue("csrf_token")) {
			h.sessions.Delete(sid)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (h *Handler) authenticateSession(r *http.Request) (sid, csrf string, ok bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return "", "", false
	}
	csrf, ok = h.sessions.Get(c.Value)
	if !ok {
		return "", "", false
	}
	return c.Value, csrf, true
}

func (h *Handler) authenticateTokenHeader(r *http.Request) (matched bool, rateLimited bool, attempted bool) {
	tok := r.Header.Get(adminTokenHeader)
	if tok == "" {
		return false, false, false
	}
	key := "tok:" + clientKey(r)
	if !h.limiter.Allow(key) {
		return false, true, true
	}
	if !VerifyAdminToken(h.deps.AdminHashPath, tok) {
		h.limiter.RecordFailure(key)
		if h.deps.Logger != nil {
			h.deps.Logger.Warn("admin token auth failed", "remote", clientKey(r))
		}
		h.logActivity("admin_token_auth_failed", "error", "remote", clientKey(r), "reason", "invalid_token")
		return false, false, true
	}
	h.limiter.Reset(key)
	return true, false, true
}

func (h *Handler) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	_, csrf, ok := h.authenticateSession(r)
	if !ok {
		tokOK, limited, attempted := h.authenticateTokenHeader(r)
		if limited {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		if attempted && !tokOK {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !tokOK {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
	}
	data := h.buildPageData(csrf, "", false)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = h.ui.RenderDashboard(w, data)
}

func (h *Handler) writeAuthError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `<div class="banner err">%s. <a href="/login">Login ulang</a></div>`, templateHTMLEscape(msg))
		return
	}
	http.Error(w, msg, status)
}

func (h *Handler) withWriteAuth(next func(w http.ResponseWriter, r *http.Request, sessionID, csrf string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseForm(); err != nil {
			h.writeAuthError(w, r, http.StatusBadRequest, "bad form")
			return
		}
		sid, csrf, sessOK := h.authenticateSession(r)
		if sessOK {
			formCSRF := r.FormValue("csrf_token")
			if formCSRF == "" {
				formCSRF = r.Header.Get("X-CSRF-Token")
			}
			if !h.sessions.VerifyCSRF(sid, formCSRF) {
				h.writeAuthError(w, r, http.StatusForbidden, "Sesi atau token CSRF tidak valid")
				return
			}
		} else {
			tokOK, limited, _ := h.authenticateTokenHeader(r)
			if limited {
				h.writeAuthError(w, r, http.StatusTooManyRequests, "Terlalu banyak percobaan autentikasi")
				return
			}
			if !tokOK {
				h.writeAuthError(w, r, http.StatusUnauthorized, "Sesi tidak valid atau kedaluwarsa")
				return
			}
		}
		if h.deps.Locked {
			h.respondPanel(w, r, csrf, "Mode terkunci (hanya-baca): aksi tulis ditolak.", true, http.StatusForbidden)
			return
		}
		next(w, r, sid, csrf)
	}
}

func (h *Handler) logActivity(action, outcome string, attrs ...any) {
	if h.deps.Activity == nil {
		return
	}
	args := make([]any, 0, len(attrs)+2)
	args = append(args, "outcome", outcome)
	args = append(args, attrs...)
	h.deps.Activity.Info(action, args...)
}

func (h *Handler) respondPanel(w http.ResponseWriter, r *http.Request, csrf, banner string, isErr bool, status int) {
	isHX := r.Header.Get("HX-Request") == "true"
	data := h.buildPageData(csrf, banner, isErr)
	data.OOBSync = isHX
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if isHX {
		w.WriteHeader(http.StatusOK)
		_ = h.ui.RenderPanel(w, data)
		return
	}
	if status != 0 {
		w.WriteHeader(status)
	}
	_ = h.ui.RenderDashboard(w, data)
}

func (h *Handler) buildPageData(csrf, banner string, bannerErr bool) adminui.PageData {
	now := h.deps.Clock()
	data := adminui.PageData{
		Version:        h.deps.Version,
		Locked:         h.deps.Locked,
		LockError:      h.deps.LockError,
		Status:         "ok",
		OAuthReady:     h.OAuthReady(),
		SeamlessSwitch: h.deps.SeamlessSwitch,
		CSRFToken:      csrf,
		Banner:         banner,
		BannerError:    bannerErr,
	}
	var quotaAges map[string]health.QuotaAge
	if h.deps.Health != nil {
		st := h.deps.Health.Build()
		data.Status = st.Status
		data.ModelsCount = st.Models
		data.TotalAccounts = st.Accounts.Total
		data.HealthyAccounts = st.Accounts.Healthy
		data.KillSwitch = st.Stops.KillSwitch
		data.KillReason = st.Stops.KillReason
		data.GlobalPause = st.Stops.GlobalPause
		data.PauseReason = st.Stops.PauseReason
		data.BreakerTripped = st.Breaker.Tripped
		data.BreakerLayer = st.Breaker.Layer
		quotaAges = st.QuotaAges
	}
	var catModels []catalog.Model
	if h.deps.Catalog != nil {
		catModels = h.deps.Catalog.Snapshot()
	}
	groupedModels := variants.GroupCatalogModels(catModels)
	if h.deps.HiddenModels != nil {
		data.HiddenPatterns = h.deps.HiddenModels.Patterns()
	}
	visGroups, visTotal := projectVisibilityModels(groupedModels, h.deps.HiddenModels)
	data.VisibilityGroups = visGroups
	data.VisibilityTotal = visTotal
	if h.deps.Catalog != nil {
		data.ModelsCount = 0
		for _, g := range groupedModels {
			if h.deps.HiddenModels == nil || !h.deps.HiddenModels.IsHidden(g.ID) {
				data.ModelsCount++
			}
		}
	}
	if h.deps.Registry != nil {
		today := now.UTC().Format("2006-01-02")
		for _, a := range h.deps.Registry.Snapshot().Accounts {
			daily := a.Daily()
			var dailyReqs uint64
			if daily.Date == today {
				dailyReqs = daily.Requests
			}
			rolesMap := a.Roles()
			roleOpts, defFamily, defRole := projectRoleControls(rolesMap)
			var locked []string
			if h.deps.LockedModels != nil {
				locked = h.deps.LockedModels(a.ID())
			}
			modelGroups, totalModels := projectAccountModels(groupedModels, locked, h.deps.HiddenModels)
			av := adminui.AccountView{
				ID:            a.ID(),
				Label:         a.Label(),
				State:         string(a.State()),
				ProjectID:     a.ProjectID(),
				Tier:          a.Tier(),
				ValidationURL: a.ValidationURL(),
				DailyRequests: dailyReqs,
				DailyWarning:  dailyReqs >= config.DailyRequestSoftWarning,
				Roles:         projectAccountRoles(rolesMap),
				RoleOptions:   roleOpts,
				DefaultFamily: defFamily,
				DefaultRole:   defRole,
				LockedModels:  locked,
				ModelGroups:   modelGroups,
				TotalModels:   totalModels,
				Quotas:        projectAccountQuotas(a.ID(), a.Quotas(), quotaAges, now),
			}
			data.Accounts = append(data.Accounts, av)
		}
		if h.deps.Health == nil {
			data.TotalAccounts = len(data.Accounts)
			for _, av := range data.Accounts {
				if av.State == string(accounts.Healthy) {
					data.HealthyAccounts++
				}
			}
		}
	}
	if h.deps.ActivityLogPath != "" {
		if raw, err := os.ReadFile(h.deps.ActivityLogPath); err == nil {
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if len(lines) > 20 {
				lines = lines[len(lines)-20:]
			}
			data.ActivityLines = lines
			data.ActivityEntries = parseActivityEntries(lines)
		}
	}
	return data
}

func projectRoleControls(roles map[string]accounts.Role) (options []string, defFamily, defRole string) {
	famSet := map[string]struct{}{
		"gemini": {},
		"claude": {},
		"other":  {},
	}
	for fam := range roles {
		if strings.TrimSpace(fam) != "" {
			famSet[fam] = struct{}{}
		}
	}
	options = make([]string, 0, len(famSet))
	for fam := range famSet {
		options = append(options, fam)
	}
	slices.Sort(options)

	for _, fam := range options {
		if roles[fam] == accounts.Active {
			return options, fam, string(accounts.Active)
		}
	}
	return options, "gemini", string(accounts.Active)
}

func projectAccountModels(grouped []variants.GroupedModel, locked []string, hidden *pipeline.HiddenModelsRegistry) ([]adminui.FamilyModelsView, int) {
	if len(grouped) == 0 {
		return nil, 0
	}
	lockedSet := make(map[string]bool, len(locked))
	for _, id := range locked {
		if norm := catalog.Normalize(id); norm != "" {
			lockedSet[norm] = true
		}
	}
	byFamily := make(map[string][]adminui.ModelChipView)
	for _, g := range grouped {
		fam := pipeline.FamilyOf(g.ID)
		isLocked := lockedSet[g.ID]
		if !isLocked && len(g.MemberIDs) > 0 {
			allLocked := true
			for _, m := range g.MemberIDs {
				if !lockedSet[m] {
					allLocked = false
					break
				}
			}
			isLocked = allLocked
		}
		var hiddenBy string
		var isHidden bool
		if hidden != nil {
			hiddenBy, isHidden = hidden.MatchPattern(g.ID)
		}
		byFamily[fam] = append(byFamily[fam], adminui.ModelChipView{
			ID:        g.ID,
			Levels:    g.ThinkingLevels,
			LevelText: strings.Join(g.ThinkingLevels, "/"),
			Locked:    isLocked,
			Hidden:    isHidden,
			HiddenBy:  hiddenBy,
		})
	}
	return sortFamilyModelGroups(byFamily)
}

func projectVisibilityModels(grouped []variants.GroupedModel, hidden *pipeline.HiddenModelsRegistry) ([]adminui.FamilyModelsView, int) {
	if len(grouped) == 0 {
		return nil, 0
	}
	byFamily := make(map[string][]adminui.ModelChipView)
	for _, g := range grouped {
		fam := pipeline.FamilyOf(g.ID)
		var hiddenBy string
		var isHidden bool
		if hidden != nil {
			hiddenBy, isHidden = hidden.MatchPattern(g.ID)
		}
		byFamily[fam] = append(byFamily[fam], adminui.ModelChipView{
			ID:        g.ID,
			Levels:    g.ThinkingLevels,
			LevelText: strings.Join(g.ThinkingLevels, "/"),
			Hidden:    isHidden,
			HiddenBy:  hiddenBy,
		})
	}
	return sortFamilyModelGroups(byFamily)
}

func sortFamilyModelGroups(byFamily map[string][]adminui.ModelChipView) ([]adminui.FamilyModelsView, int) {
	families := make([]string, 0, len(byFamily))
	for fam := range byFamily {
		families = append(families, fam)
	}
	slices.Sort(families)
	groups := make([]adminui.FamilyModelsView, 0, len(families))
	total := 0
	for _, fam := range families {
		chips := byFamily[fam]
		slices.SortFunc(chips, func(a, b adminui.ModelChipView) int {
			return strings.Compare(a.ID, b.ID)
		})
		total += len(chips)
		groups = append(groups, adminui.FamilyModelsView{
			Family: fam,
			Models: chips,
		})
	}
	return groups, total
}

func parseActivityEntries(lines []string) []adminui.ActivityEntryView {
	out := make([]adminui.ActivityEntryView, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(line), &obj) != nil || obj == nil {
			out = append(out, adminui.ActivityEntryView{Level: "info", Raw: line})
			continue
		}
		var entry adminui.ActivityEntryView
		if ts, ok := obj["time"].(string); ok {
			if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
				entry.Time = parsed.UTC().Format("15:04:05")
			} else {
				entry.Time = ts
			}
		}
		if lvl, ok := obj["level"].(string); ok {
			entry.Level = strings.ToLower(lvl)
		} else {
			entry.Level = "info"
		}
		if msg, ok := obj["msg"].(string); ok {
			entry.Message = msg
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			if k == "time" || k == "level" || k == "msg" {
				continue
			}
			keys = append(keys, k)
		}
		slices.Sort(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%v", k, obj[k]))
		}
		entry.Detail = strings.Join(parts, " ")
		out = append(out, entry)
	}
	return out
}

func projectAccountRoles(roles map[string]accounts.Role) []adminui.RoleView {
	if len(roles) == 0 {
		return nil
	}
	families := make([]string, 0, len(roles))
	for fam := range roles {
		families = append(families, fam)
	}
	slices.Sort(families)
	out := make([]adminui.RoleView, 0, len(families))
	for _, fam := range families {
		out = append(out, adminui.RoleView{
			Family: fam,
			Role:   string(roles[fam]),
		})
	}
	return out
}

func projectAccountQuotas(accountID string, quotas map[string]accounts.Quota, quotaAges map[string]health.QuotaAge, now time.Time) []adminui.QuotaView {
	famSet := make(map[string]struct{}, len(quotas))
	for fam := range quotas {
		famSet[fam] = struct{}{}
	}
	prefix := accountID + ":"
	for k := range quotaAges {
		if strings.HasPrefix(k, prefix) {
			famSet[strings.TrimPrefix(k, prefix)] = struct{}{}
		}
	}
	if len(famSet) == 0 {
		return nil
	}
	families := make([]string, 0, len(famSet))
	for fam := range famSet {
		families = append(families, fam)
	}
	slices.Sort(families)
	out := make([]adminui.QuotaView, 0, len(families))
	for _, fam := range families {
		q, hasQ := quotas[fam]
		qa, hasQA := quotaAges[prefix+fam]
		var (
			fiveHourFrac float64
			weeklyFrac   float64
			observedAt   time.Time
			exhausted    bool
			unavailable  bool
			cooling      bool
			warning      bool
			cooldownPtr  *time.Time
		)
		if hasQA {
			fiveHourFrac = qa.FiveHourFrac
			weeklyFrac = qa.WeeklyFrac
			observedAt = qa.ObservedAt
			exhausted = qa.Exhausted
			unavailable = qa.Unavailable
			cooling = qa.Cooling
			warning = qa.Warning
			cooldownPtr = qa.Cooldown
		} else if hasQ {
			fiveHourFrac = q.RemainingFraction
			weeklyFrac = q.WeeklyRemainingFraction
			observedAt = q.ObservedAt
			exhausted = q.Exhausted
			cooling = q.Cooling
			warning = q.Warning()
		}
		fivePct := fractionToPercent(fiveHourFrac)
		weeklyPct := fractionToPercent(weeklyFrac)
		ageStr := "-"
		if !observedAt.IsZero() {
			age := now.Sub(observedAt).Round(time.Second)
			if age < 0 {
				age = 0
			}
			ageStr = age.String()
		}
		var reset5h, resetWeekly time.Time
		if hasQ {
			reset5h = q.ResetAt
			resetWeekly = q.WeeklyResetAt
		}
		out = append(out, adminui.QuotaView{
			Family:             fam,
			FiveHour:           fmt.Sprintf("%d%%", fivePct),
			FiveHourPercent:    fivePct,
			FiveHourDashOffset: ringDashOffset(fivePct),
			FiveHourTone:       ringToneClass(fivePct, exhausted),
			Weekly:             fmt.Sprintf("%d%%", weeklyPct),
			WeeklyPercent:      weeklyPct,
			WeeklyDashOffset:   ringDashOffset(weeklyPct),
			WeeklyTone:         ringToneClass(weeklyPct, exhausted),
			RingCircumference:  fmt.Sprintf("%.2f", quotaRingCircumference),
			Age:                ageStr,
			ResetText:          formatResetText(reset5h, resetWeekly, cooldownPtr),
			Exhausted:          exhausted,
			Unavailable:        unavailable,
			Cooling:            cooling,
			Warning:            warning,
		})
	}
	return out
}

const quotaRingCircumference = 2 * math.Pi * 20

func ringDashOffset(pct int) string {
	if pct <= 0 {
		return fmt.Sprintf("%.2f", quotaRingCircumference)
	}
	if pct >= 100 {
		return "0.00"
	}
	offset := quotaRingCircumference * (1.0 - float64(pct)/100.0)
	return fmt.Sprintf("%.2f", offset)
}

func ringToneClass(pct int, exhausted bool) string {
	if exhausted {
		return "ring-err"
	}
	if pct < 25 {
		return "ring-warn"
	}
	return "ring-ok"
}

func fractionToPercent(f float64) int {
	if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0
	}
	if f >= 1 {
		return 100
	}
	pct := int(math.Round(f * 100))
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func formatResetText(reset5h, resetWeekly time.Time, cooldown *time.Time) string {
	const layout = "2006-01-02 15:04 UTC"
	has5h := !reset5h.IsZero()
	hasWeekly := !resetWeekly.IsZero()
	switch {
	case has5h && hasWeekly && !resetWeekly.Equal(reset5h):
		return "5h: " + reset5h.UTC().Format(layout) + " | W: " + resetWeekly.UTC().Format(layout)
	case has5h:
		return reset5h.UTC().Format(layout)
	case hasWeekly:
		return "W: " + resetWeekly.UTC().Format(layout)
	case cooldown != nil && !cooldown.IsZero():
		return cooldown.UTC().Format(layout)
	default:
		return ""
	}
}

func (h *Handler) handleManualAdd(w http.ResponseWriter, r *http.Request, _, csrf string) {
	label := strings.TrimSpace(r.FormValue("label"))
	access := strings.TrimSpace(r.FormValue("access_token"))
	refresh := strings.TrimSpace(r.FormValue("refresh_token"))
	if label == "" || access == "" || refresh == "" {
		h.logActivity("admin_manual_add", "error", "reason", "missing_fields")
		h.respondPanel(w, r, csrf, "Label, access token, dan refresh token wajib diisi.", true, http.StatusBadRequest)
		return
	}
	if h.deps.Validator == nil || h.deps.Registry == nil {
		h.logActivity("admin_manual_add", "error", "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Validator atau registry tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	in := accounts.Input{
		ID:       newAccountID(),
		Label:    label,
		Tokens:   accounts.Tokens{AccessToken: access, RefreshToken: refresh, ExpiresAt: h.deps.Clock().Add(time.Hour)},
		StoredAt: h.deps.Clock(),
	}
	if err := h.deps.Validator.Add(r.Context(), h.deps.Registry, in); err != nil {
		h.logActivity("admin_manual_add", "error", "label", label, "error", err.Error())
		h.respondPanel(w, r, csrf, "Validasi akun gagal: "+err.Error(), true, http.StatusBadRequest)
		return
	}
	h.logActivity("admin_manual_add", "ok", "label", label)
	h.respondPanel(w, r, csrf, "Akun "+label+" berhasil divalidasi dan disimpan.", false, http.StatusOK)
}

func (h *Handler) handleOAuthStart(w http.ResponseWriter, r *http.Request, sid, _ string) {
	if strings.TrimSpace(h.deps.OAuthCreds.ClientID) == "" || strings.TrimSpace(h.deps.OAuthCreds.ClientSecret) == "" {
		h.logActivity("admin_oauth_start", "error", "reason", "missing_credentials")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Header.Get("HX-Request") == "true" {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_, _ = fmt.Fprint(w, `<div class="banner err">Kredensial OAuth client (AG_GATEWAY_OAUTH_CLIENT_ID / AG_GATEWAY_OAUTH_CLIENT_SECRET) belum dipasang.</div>`)
		return
	}
	if sid == "" {
		sid = "token-session"
	}
	nonce, err := h.deps.OAuthStates.New(sid)
	if err != nil {
		h.logActivity("admin_oauth_start", "error", "reason", "state_error")
		http.Error(w, "oauth state error", http.StatusInternalServerError)
		return
	}
	redirectURI := fmt.Sprintf("http://localhost:%s/oauth-callback", h.deps.ListenPort)
	q := url.Values{}
	q.Set("client_id", h.deps.OAuthCreds.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", strings.Join(oauthScopes, " "))
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	q.Set("state", nonce)
	authURL := "https://accounts.google.com/o/oauth2/v2/auth?" + q.Encode()
	h.logActivity("admin_oauth_start", "ok")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<div>URL Otorisasi (berlaku 10 menit): <input readonly value="%s" style="width:100%%"></div>`, templateHTMLEscape(authURL))
}

func (h *Handler) handleOAuthCallback(w http.ResponseWriter, r *http.Request, sid, csrf string) {
	if sid == "" {
		sid = "token-session"
	}
	if h.deps.OAuthClient == nil || h.deps.OAuthClient.HTTP == nil || h.deps.Validator == nil || h.deps.Validator.Call == nil || h.deps.Registry == nil {
		h.logActivity("admin_oauth_callback", "error", "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Layanan OAuth atau validator tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	rawCallback := strings.TrimSpace(r.FormValue("callback"))
	code, state, err := oauth.ParseCallback(rawCallback)
	if err != nil {
		h.logActivity("admin_oauth_callback", "error", "reason", "invalid_callback")
		msg := "Format callback OAuth tidak valid."
		if errors.Is(err, oauth.ErrMissingState) {
			msg = "Tempel URL callback penuh (harus memuat parameter code dan state)."
		}
		h.respondPanel(w, r, csrf, msg, true, http.StatusBadRequest)
		return
	}
	if err := h.deps.OAuthStates.Consume(state, sid); err != nil {
		h.logActivity("admin_oauth_callback", "error", "reason", "invalid_state")
		h.respondPanel(w, r, csrf, "State OAuth tidak cocok, kedaluwarsa, atau sudah dipakai.", true, http.StatusBadRequest)
		return
	}
	redirectURI := fmt.Sprintf("http://localhost:%s/oauth-callback", h.deps.ListenPort)
	toks, err := h.deps.OAuthClient.Exchange(r.Context(), code, redirectURI)
	if err != nil {
		h.logActivity("admin_oauth_callback", "error", "reason", "exchange_failed", "error", err.Error())
		h.respondPanel(w, r, csrf, "Penukaran kode OAuth gagal: "+err.Error(), true, http.StatusBadRequest)
		return
	}
	label := strings.TrimSpace(r.FormValue("label"))
	if label == "" && h.deps.UserInfoEmail != nil {
		if email, err := h.deps.UserInfoEmail(r.Context(), toks.AccessToken); err == nil && email != "" {
			label = email
		}
	}
	if label == "" {
		label = "oauth-account"
	}
	expiresIn := time.Duration(toks.ExpiresIn) * time.Second
	if expiresIn <= 0 {
		expiresIn = time.Hour
	}
	in := accounts.Input{
		ID:       newAccountID(),
		Label:    label,
		Tokens:   accounts.Tokens{AccessToken: toks.AccessToken, RefreshToken: toks.RefreshToken, ExpiresAt: h.deps.Clock().Add(expiresIn)},
		StoredAt: h.deps.Clock(),
	}
	if err := h.deps.Validator.Add(r.Context(), h.deps.Registry, in); err != nil {
		h.logActivity("admin_oauth_callback", "error", "label", label, "error", err.Error())
		h.respondPanel(w, r, csrf, "Validasi akun OAuth gagal: "+err.Error(), true, http.StatusBadRequest)
		return
	}
	h.logActivity("admin_oauth_callback", "ok", "label", label)
	h.respondPanel(w, r, csrf, "Akun OAuth "+label+" berhasil divalidasi dan disimpan.", false, http.StatusOK)
}

func (h *Handler) handleProbe(w http.ResponseWriter, r *http.Request, _, csrf string) {
	id := strings.TrimSpace(r.FormValue("account_id"))
	if id == "" {
		h.logActivity("admin_probe", "error", "reason", "missing_account_id")
		h.respondPanel(w, r, csrf, "ID akun wajib diisi.", true, http.StatusBadRequest)
		return
	}
	if h.deps.ProbeAccount == nil {
		h.logActivity("admin_probe", "error", "account_id", id, "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Layanan probe tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	res, err := h.deps.ProbeAccount(r.Context(), id)
	if err != nil {
		h.logActivity("admin_probe", "error", "account_id", id, "error", err.Error())
		h.respondPanel(w, r, csrf, "Probe gagal: "+err.Error(), true, http.StatusBadRequest)
		return
	}
	if h.deps.Registry != nil {
		if err := h.deps.Registry.RecordProbe(id, res.ProjectID, res.Tier, h.deps.Clock()); err != nil {
			h.logActivity("admin_probe", "error", "account_id", id, "error", err.Error())
			h.respondPanel(w, r, csrf, "Gagal menyimpan hasil probe: "+err.Error(), true, http.StatusInternalServerError)
			return
		}
	}
	h.logActivity("admin_probe", "ok", "account_id", id, "project_id", res.ProjectID, "tier", res.Tier)
	h.respondPanel(w, r, csrf, "Probe akun "+id+" selesai.", false, http.StatusOK)
}

func (h *Handler) handleReprovision(w http.ResponseWriter, r *http.Request, _, csrf string) {
	id := strings.TrimSpace(r.FormValue("account_id"))
	if id == "" {
		h.logActivity("admin_reprovision", "error", "reason", "missing_account_id")
		h.respondPanel(w, r, csrf, "ID akun wajib diisi.", true, http.StatusBadRequest)
		return
	}
	if h.deps.ReprovisionAccount == nil || h.deps.Registry == nil {
		h.logActivity("admin_reprovision", "error", "account_id", id, "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Layanan provisioning atau registry tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	res, err := h.deps.ReprovisionAccount(r.Context(), id)
	if err != nil {
		h.logActivity("admin_reprovision", "error", "account_id", id, "error", err.Error())
		h.respondPanel(w, r, csrf, "Provisioning ulang gagal: "+err.Error(), true, http.StatusBadRequest)
		return
	}
	if res.ProjectID == "" {
		h.logActivity("admin_reprovision", "error", "account_id", id, "reason", "no_project_id")
		h.respondPanel(w, r, csrf, "Provisioning ulang akun "+id+" belum menghasilkan project_id.", true, http.StatusBadRequest)
		return
	}
	if err := h.deps.Registry.RecordProbe(id, res.ProjectID, res.Tier, h.deps.Clock()); err != nil {
		h.logActivity("admin_reprovision", "error", "account_id", id, "error", err.Error())
		h.respondPanel(w, r, csrf, "Gagal menyimpan hasil provisioning: "+err.Error(), true, http.StatusInternalServerError)
		return
	}
	h.logActivity("admin_reprovision", "ok", "account_id", id, "project_id", res.ProjectID)
	h.respondPanel(w, r, csrf, "Provisioning ulang akun "+id+" selesai.", false, http.StatusOK)
}

func (h *Handler) handleAssignRole(w http.ResponseWriter, r *http.Request, _, csrf string) {
	id := r.FormValue("account_id")
	family := strings.TrimSpace(r.FormValue("family"))
	role := accounts.Role(r.FormValue("role"))
	if h.deps.Registry == nil {
		h.logActivity("admin_assign_role", "error", "account_id", id, "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Registry tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	if err := h.deps.Registry.AssignRole(id, family, role); err != nil {
		h.logActivity("admin_assign_role", "error", "account_id", id, "family", family, "role", string(role), "error", err.Error())
		h.respondPanel(w, r, csrf, "Gagal menetapkan peran: "+err.Error(), true, http.StatusBadRequest)
		return
	}
	h.logActivity("admin_assign_role", "ok", "account_id", id, "family", family, "role", string(role))
	h.respondPanel(w, r, csrf, fmt.Sprintf("Peran %s pada family %s ditetapkan ke %s.", id, family, role), false, http.StatusOK)
}

func (h *Handler) handleForceSwitch(w http.ResponseWriter, r *http.Request, _, csrf string) {
	id := r.FormValue("account_id")
	family := strings.TrimSpace(r.FormValue("family"))
	if h.deps.Registry == nil {
		h.logActivity("admin_force_switch", "error", "account_id", id, "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Registry tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	if err := h.deps.Registry.AssignRole(id, family, accounts.Active); err != nil {
		h.logActivity("admin_force_switch", "error", "account_id", id, "family", family, "error", err.Error())
		h.respondPanel(w, r, csrf, "Switch manual gagal: "+err.Error(), true, http.StatusBadRequest)
		return
	}
	h.logActivity("admin_force_switch", "ok", "account_id", id, "family", family)
	h.respondPanel(w, r, csrf, fmt.Sprintf("Switch manual family %s ke %s berhasil.", family, id), false, http.StatusOK)
}

func (h *Handler) handlePark(w http.ResponseWriter, r *http.Request, _, csrf string) {
	id := r.FormValue("account_id")
	if h.deps.Registry == nil {
		h.logActivity("admin_park", "error", "account_id", id, "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Registry tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	if err := h.deps.Registry.Apply(id, accounts.ManualPark, accounts.Evidence{
		OwnerConfirmed: true,
		At:             h.deps.Clock(),
		Message:        "manual park by admin",
	}); err != nil {
		h.logActivity("admin_park", "error", "account_id", id, "error", err.Error())
		h.respondPanel(w, r, csrf, "Gagal park akun: "+err.Error(), true, http.StatusBadRequest)
		return
	}
	h.logActivity("admin_park", "ok", "account_id", id)
	h.respondPanel(w, r, csrf, "Akun "+id+" di-park.", false, http.StatusOK)
}

func (h *Handler) handleUnpark(w http.ResponseWriter, r *http.Request, _, csrf string) {
	id := r.FormValue("account_id")
	if h.deps.Stops == nil {
		h.logActivity("admin_unpark", "error", "account_id", id, "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Stops controller tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	if err := h.deps.Stops.Unpark(r.Context(), id, true, h.deps.RefreshAccount, h.deps.ProbeAccount); err != nil {
		h.logActivity("admin_unpark", "error", "account_id", id, "error", err.Error())
		status := http.StatusBadRequest
		if errors.Is(err, stops.ErrProbeUnavailable) {
			status = http.StatusServiceUnavailable
		}
		h.respondPanel(w, r, csrf, "Unpark gagal: "+err.Error(), true, status)
		return
	}
	h.logActivity("admin_unpark", "ok", "account_id", id)
	h.respondPanel(w, r, csrf, "Akun "+id+" berhasil di-unpark.", false, http.StatusOK)
}

func (h *Handler) handleResumePause(w http.ResponseWriter, r *http.Request, _, csrf string) {
	if h.deps.Stops == nil {
		h.logActivity("admin_resume_pause", "error", "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Stops controller tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	if err := h.deps.Stops.ResumeGlobalPause(true); err != nil {
		h.logActivity("admin_resume_pause", "error", "error", err.Error())
		h.respondPanel(w, r, csrf, "Gagal resume global pause.", true, http.StatusBadRequest)
		return
	}
	h.logActivity("admin_resume_pause", "ok")
	h.respondPanel(w, r, csrf, "Global pause dibuka kembali.", false, http.StatusOK)
}

func (h *Handler) handleOpenKillSwitch(w http.ResponseWriter, r *http.Request, _, csrf string) {
	confirmed := r.FormValue("confirm_family_checked") == "on"
	note := strings.TrimSpace(r.FormValue("confirmation_note"))
	if h.deps.Stops == nil {
		h.logActivity("admin_open_kill_switch", "error", "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Stops controller tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	if err := h.deps.Stops.OpenKillSwitch(confirmed, note); err != nil {
		h.logActivity("admin_open_kill_switch", "error", "error", err.Error())
		h.respondPanel(w, r, csrf, "Konfirmasi akun tertaut keluarga dan catatan wajib diisi.", true, http.StatusBadRequest)
		return
	}
	h.logActivity("admin_open_kill_switch", "ok", "note", note)
	h.respondPanel(w, r, csrf, "Kill switch dibuka (akun tos_blocked tetap terminal).", false, http.StatusOK)
}

func (h *Handler) handleTestForceStop(w http.ResponseWriter, r *http.Request, _, csrf string) {
	if h.deps.Stops == nil {
		h.logActivity("admin_test_force_stop", "error", "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Stops controller tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	kind := r.FormValue("kind")
	switch kind {
	case "global_pause":
		if _, err := h.deps.Stops.RecordUpstreamError("", "ui-test", false, &accounts.UpstreamError{Kind: accounts.KindSchema}, ""); err != nil {
			h.logActivity("admin_test_force_stop", "error", "kind", kind, "error", err.Error())
			h.respondPanel(w, r, csrf, "Gagal memicu uji global pause: "+err.Error(), true, http.StatusInternalServerError)
			return
		}
		if _, err := h.deps.Stops.RecordUpstreamError("", "ui-test", false, &accounts.UpstreamError{Kind: accounts.KindSchema}, ""); err != nil {
			h.logActivity("admin_test_force_stop", "error", "kind", kind, "error", err.Error())
			h.respondPanel(w, r, csrf, "Gagal memicu uji global pause: "+err.Error(), true, http.StatusInternalServerError)
			return
		}
		h.logActivity("admin_test_force_stop", "ok", "kind", kind)
		h.respondPanel(w, r, csrf, "[UJI] Global pause dipicu untuk pengujian tampilan.", false, http.StatusOK)
	case "kill_switch":
		if _, err := h.deps.Stops.RecordUpstreamError("", "ui-test", false, &accounts.UpstreamError{Kind: accounts.KindTOSViolation}, ""); err != nil {
			h.logActivity("admin_test_force_stop", "error", "kind", kind, "error", err.Error())
			h.respondPanel(w, r, csrf, "Gagal memicu uji kill switch: "+err.Error(), true, http.StatusInternalServerError)
			return
		}
		h.logActivity("admin_test_force_stop", "ok", "kind", kind)
		h.respondPanel(w, r, csrf, "[UJI] Kill switch dipicu untuk pengujian tampilan.", false, http.StatusOK)
	default:
		h.logActivity("admin_test_force_stop", "error", "kind", kind, "reason", "unknown_kind")
		h.respondPanel(w, r, csrf, "[UJI] Jenis uji tidak dikenal.", true, http.StatusBadRequest)
	}
}

func (h *Handler) handleResetBreaker(w http.ResponseWriter, r *http.Request, _, csrf string) {
	if h.deps.Breaker == nil {
		h.logActivity("admin_reset_breaker", "error", "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Breaker controller tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	if err := h.deps.Breaker.Resume(true); err != nil {
		h.logActivity("admin_reset_breaker", "error", "error", err.Error())
		h.respondPanel(w, r, csrf, "Gagal reset breaker.", true, http.StatusBadRequest)
		return
	}
	h.logActivity("admin_reset_breaker", "ok")
	h.respondPanel(w, r, csrf, "Breaker di-reset.", false, http.StatusOK)
}

func (h *Handler) handleRefreshCatalog(w http.ResponseWriter, r *http.Request, _, csrf string) {
	if h.deps.RefreshCatalog == nil {
		h.logActivity("admin_refresh_catalog", "error", "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Layanan refresh katalog tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	if err := h.deps.RefreshCatalog(r.Context()); err != nil {
		h.logActivity("admin_refresh_catalog", "error", "error", err.Error())
		h.respondPanel(w, r, csrf, "Refresh katalog gagal: "+err.Error(), true, http.StatusBadRequest)
		return
	}
	h.logActivity("admin_refresh_catalog", "ok")
	h.respondPanel(w, r, csrf, "Katalog model berhasil diperbarui.", false, http.StatusOK)
}

func (h *Handler) handleHideModel(w http.ResponseWriter, r *http.Request, _, csrf string) {
	if h.deps.HiddenModels == nil {
		h.logActivity("model_visibility_updated", "error", "action", "hide", "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Pengaturan visibilitas model tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	pattern := strings.TrimSpace(r.FormValue("pattern"))
	if err := h.deps.HiddenModels.Add(pattern); err != nil {
		h.logActivity("model_visibility_updated", "error", "action", "hide", "pattern", pattern, "error", err.Error())
		h.respondPanel(w, r, csrf, "Pola model tidak valid: "+err.Error(), true, http.StatusBadRequest)
		return
	}
	h.logActivity("model_visibility_updated", "ok", "action", "hide", "pattern", strings.ToLower(pattern))
	h.respondPanel(w, r, csrf, "Model/pola disembunyikan dari /v1/models: "+strings.ToLower(pattern), false, http.StatusOK)
}

func (h *Handler) handleUnhideModel(w http.ResponseWriter, r *http.Request, _, csrf string) {
	if h.deps.HiddenModels == nil {
		h.logActivity("model_visibility_updated", "error", "action", "unhide", "reason", "unavailable")
		h.respondPanel(w, r, csrf, "Pengaturan visibilitas model tidak tersedia.", true, http.StatusServiceUnavailable)
		return
	}
	pattern := strings.TrimSpace(r.FormValue("pattern"))
	if err := h.deps.HiddenModels.Remove(pattern); err != nil {
		h.logActivity("model_visibility_updated", "error", "action", "unhide", "pattern", pattern, "error", err.Error())
		h.respondPanel(w, r, csrf, "Pola model tidak valid: "+err.Error(), true, http.StatusBadRequest)
		return
	}
	h.logActivity("model_visibility_updated", "ok", "action", "unhide", "pattern", strings.ToLower(pattern))
	h.respondPanel(w, r, csrf, "Model/pola ditampilkan kembali di /v1/models: "+strings.ToLower(pattern), false, http.StatusOK)
}

func templateHTMLEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")
	return r.Replace(s)
}

func newAccountID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "acc-" + hex.EncodeToString(b[:])
}

var _ = json.Valid
