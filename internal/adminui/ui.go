// Package adminui embeds and renders the server-side HTML templates, hand-written
// CSS, and vendored HTMX asset for the admin interface. It contains no business logic.
package adminui

import (
	"embed"
	"html/template"
	"io"
	"net/http"
)

//go:embed static/htmx.min.js static/style.css templates/*.html
var assets embed.FS

// RoleView is the display projection of an account's role for one family.
type RoleView struct {
	Family string
	Role   string
}

// ModelChipView is one normalized base model shown inside an account card or
// the global /v1/models visibility section.
type ModelChipView struct {
	ID        string
	Levels    []string
	LevelText string
	Locked    bool
	Hidden    bool
	HiddenBy  string
}

// FamilyModelsView groups normalized catalog base models under one family.
type FamilyModelsView struct {
	Family string
	Models []ModelChipView
}

// ActivityEntryView is one formatted activity log line for display.
type ActivityEntryView struct {
	Time    string
	Level   string
	Message string
	Detail  string
	Raw     string
}

// QuotaView is the display projection of one family's cached quota.
type QuotaView struct {
	Family             string
	FiveHour           string
	FiveHourPercent    int
	FiveHourDashOffset string
	FiveHourTone       string
	Weekly             string
	WeeklyPercent      int
	WeeklyDashOffset   string
	WeeklyTone         string
	RingCircumference  string
	Age                string
	ResetText          string
	Exhausted          bool
	Unavailable        bool
	Cooling            bool
	Warning            bool
}

// AccountView is the secret-free display projection of one account.
type AccountView struct {
	ID            string
	Label         string
	State         string
	ProjectID     string
	Tier          string
	ValidationURL string
	DailyRequests uint64
	DailyWarning  bool
	Roles         []RoleView
	RoleOptions   []string
	DefaultFamily string
	DefaultRole   string
	LockedModels  []string
	ModelGroups   []FamilyModelsView
	TotalModels   int
	Quotas        []QuotaView
}

// PageData holds all template fields for login, dashboard, and HTMX partials.
type PageData struct {
	Version          string
	Locked           bool
	LockError        string
	Status           string
	OOBSync          bool
	OAuthReady       bool
	ModelsCount      int
	TotalAccounts    int
	HealthyAccounts  int
	SeamlessSwitch   bool
	KillSwitch       bool
	KillReason       string
	GlobalPause      bool
	PauseReason      string
	BreakerTripped   bool
	BreakerLayer     string
	CSRFToken        string
	Banner           string
	BannerError      bool
	Error            string
	Accounts         []AccountView
	HiddenPatterns   []string
	VisibilityGroups []FamilyModelsView
	VisibilityTotal  int
	ActivityLines    []string
	ActivityEntries  []ActivityEntryView
}

// Renderer renders embedded admin HTML templates and serves static assets.
type Renderer struct {
	loginTmpl     *template.Template
	dashboardTmpl *template.Template
}

// NewRenderer parses the embedded templates.
func NewRenderer() (*Renderer, error) {
	loginTmpl, err := template.ParseFS(assets, "templates/login.html")
	if err != nil {
		return nil, err
	}
	dashboardTmpl, err := template.ParseFS(assets, "templates/dashboard.html", "templates/partials.html")
	if err != nil {
		return nil, err
	}
	return &Renderer{
		loginTmpl:     loginTmpl,
		dashboardTmpl: dashboardTmpl,
	}, nil
}

// RenderLogin writes the login page.
func (r *Renderer) RenderLogin(w io.Writer, data PageData) error {
	return r.loginTmpl.Execute(w, data)
}

// RenderDashboard writes the full admin dashboard page.
func (r *Renderer) RenderDashboard(w io.Writer, data PageData) error {
	return r.dashboardTmpl.ExecuteTemplate(w, "dashboard.html", data)
}

// RenderPanel writes only the HTMX partial panel.
func (r *Renderer) RenderPanel(w io.Writer, data PageData) error {
	return r.dashboardTmpl.ExecuteTemplate(w, "panel", data)
}

// StaticHandler serves the embedded HTMX JS and CSS assets.
func StaticHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/static/htmx.min.js":
			data, _ := assets.ReadFile("static/htmx.min.js")
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			_, _ = w.Write(data)
		case "/static/style.css":
			data, _ := assets.ReadFile("static/style.css")
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			_, _ = w.Write(data)
		default:
			http.NotFound(w, r)
		}
	})
}
