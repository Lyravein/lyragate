// Package config owns the design's locked constants and process environment.
package config

import "time"

// Section 6: these values are policy, not environment overrides.
const (
	MaxInFlightPerAccountFamily = 1
	PacingMinInterval           = 1500 * time.Millisecond
	PacingJitterMin             = time.Duration(0)
	PacingJitterMax             = time.Second
	GenerateRequestsPerMinute   = 20
	GenerateBurst               = 30
	GenerateQueueCapacity       = 5
	GenerateQueueWait           = 120 * time.Second
	QuotaRetries                = 0
	DedupMinTTL                 = 60 * time.Second
	RefreshLead                 = 5 * time.Minute
	RefreshTimeout              = 10 * time.Second

	AgentUnchangedUserLimit = 20
	AgentWindowCallLimit    = 35
	AgentWindow             = 15 * time.Minute
	AgentToolPatternLimit   = 5
	TransportCooldownStart  = 30 * time.Second
	ModelFailureLimit       = 3
	ModelFailureWindow      = time.Hour

	InvalidGrantParkLimit        = 1
	ValidationRequiredParkLimit  = 1
	TOSKillLimit                 = 1
	EntitlementBenchFailureLimit = 1
	ValidationParkHTTPStatus     = 400
	TOSKillHTTPStatus            = 400
	SchemaConsecutiveLimit       = 2
	SchemaWindowLimit            = 3
	SchemaWindow                 = 5 * time.Minute
	Unknown403Limit              = 2
	Unknown403Window             = 10 * time.Minute
	RecentSuccess403Limit        = 1
	RecentGenerateSuccessWindow  = 15 * time.Minute
	ServerErrorLimit             = 3
	ServerErrorWindow            = 2 * time.Minute
	ServerErrorCooldownMin       = 2 * time.Minute
	ServerErrorCooldownMax       = 5 * time.Minute

	QuotaStopFraction         = 0.10
	QuotaWarningFraction      = 0.25
	DailyRequestSoftWarning   = 300
	QuotaPollHighRequestMin   = 15
	QuotaPollHighRequestMax   = 20
	QuotaPollLowRequests      = 5
	QuotaCacheFloor           = 60 * time.Second
	QuotaPollFailureLimit     = 3
	QuotaStaleWarningMin      = 20 * time.Minute
	QuotaStaleWarningMax      = 30 * time.Minute
	QuotaPreflightAge         = 5 * time.Minute
	QuotaBusyMaxAge           = 20 * time.Minute
	SwitchBackMinDwell        = time.Hour
	SwitchMaxRedispatch       = 1
	SeamlessSwitchDefault     = false
	NonStreamTimeout          = 120 * time.Second
	FirstByteTimeout          = 20 * time.Second
	SSEIdleTimeout            = 120 * time.Second
	StreamTotalTimeout        = 10 * time.Minute
	ConversationIdleMin       = 30 * time.Minute
	ConversationIdleMax       = 60 * time.Minute
	UpstreamHost              = "daily-cloudcode-pa.googleapis.com"
	DefaultUpstreamVersion    = "2.24.0"
	DefaultUpstreamChangelist = "1000335682"
	DefaultUpstreamUserAgent  = "antigravity/hub/2.24.0 (aidev_client; os_type=darwin; arch=arm64; cl=1000335682)"
	GenerateClientMetadata    = "ideType=ANTIGRAVITY,platform=MACOS,pluginType=GEMINI"
	GenerateRequestSource     = "local"
	OAuthUserAgent            = "Go-http-client/1.1"
	EnvelopeUserAgent         = "antigravity"
)

// Sections 5, 7, 8 and 9. MB and KB use decimal SI units, unlike MiB.
const (
	OnboardMaxPolls               = 5
	OnboardPollInterval           = 2 * time.Second
	OAuthStateTTL                 = 10 * time.Minute
	CatalogTTL                    = 6 * time.Hour
	EntitlementBenchTTL           = 24 * time.Hour
	MaxAPIRequestBytes      int64 = 10_000_000
	MaxAdminFormBytes       int64 = 64_000
	ActivityLogMaxBytes           = 5_000_000
	ActivityLogMaxAge             = 30 * 24 * time.Hour
	ShutdownDrain                 = 30 * time.Second
	ServiceStopTimeout            = 40 * time.Second
	LockedHTTPStatus              = 503
	AllowLiveSmokeDefault         = false
	AllowLiveMeasureDefault       = false
)
