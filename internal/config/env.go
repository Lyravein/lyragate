package config

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Secret prevents accidental formatting, JSON or slog disclosure.
type Secret struct{ value []byte }

func NewSecret(value []byte) Secret         { return Secret{append([]byte(nil), value...)} }
func (s Secret) Bytes() []byte              { return append([]byte(nil), s.value...) }
func (Secret) String() string               { return "[REDACTED]" }
func (Secret) GoString() string             { return "[REDACTED]" }
func (Secret) LogValue() slog.Value         { return slog.StringValue("[REDACTED]") }
func (Secret) MarshalJSON() ([]byte, error) { return json.Marshal("[REDACTED]") }

type Config struct {
	StateDir           string
	StorePath          string
	AdminHashPath      string
	ActivityLogPath    string
	ListenAddr         string
	APIKeyHash         [32]byte
	HasAPIKey          bool
	UpstreamVersion    string
	UpstreamChangelist string
	UpstreamUserAgent  string
	AllowLiveSmoke     bool
	AllowLiveMeasure   bool
	SeamlessSwitch     bool
	StoreKey           Secret
	StoreKeyError      error
}

// FormatUpstreamUserAgent builds the parenthesized Antigravity Hub User-Agent
// expected by the upstream generate and catalog gates.
func FormatUpstreamUserAgent(version, changelist string) string {
	version = strings.TrimSpace(version)
	if version == "" {
		version = DefaultUpstreamVersion
	}
	changelist = strings.TrimSpace(changelist)
	if changelist == "" {
		changelist = DefaultUpstreamChangelist
	}
	return fmt.Sprintf("antigravity/hub/%s (aidev_client; os_type=darwin; arch=arm64; cl=%s)", version, changelist)
}

// Load reads local configuration only. A missing/unreadable key is retained as a
// locked-startup error, rather than preventing the future read-only surfaces.
// Credential store.key takes precedence over the separate environment source;
// an invalid credential never silently falls back to the environment.
func Load() (Config, error) {
	stateDir := os.Getenv("AG_GATEWAY_STATE_DIR")
	if stateDir == "" {
		stateDir = strings.Split(os.Getenv("STATE_DIRECTORY"), ":")[0]
	}
	if stateDir == "" {
		stateDir = "state"
	}
	listenAddr := os.Getenv("AG_GATEWAY_LISTEN")
	if listenAddr == "" {
		listenAddr = "127.0.0.1:8790"
	}
	cfg := Config{
		StateDir: stateDir, StorePath: filepath.Join(stateDir, "accounts.store"),
		AdminHashPath:      filepath.Join(stateDir, "admin.hash"),
		ActivityLogPath:    filepath.Join(stateDir, "activity.jsonl"),
		ListenAddr:         listenAddr,
		UpstreamVersion:    DefaultUpstreamVersion,
		UpstreamChangelist: DefaultUpstreamChangelist,
		UpstreamUserAgent:  FormatUpstreamUserAgent(DefaultUpstreamVersion, DefaultUpstreamChangelist),
	}
	if rawHash := strings.TrimSpace(os.Getenv("AG_GATEWAY_API_KEY_HASH")); rawHash != "" {
		decoded, err := hex.DecodeString(rawHash)
		if err != nil || len(decoded) != sha256.Size {
			return Config{}, errors.New("config: AG_GATEWAY_API_KEY_HASH must be 64 hex chars")
		}
		copy(cfg.APIKeyHash[:], decoded)
		cfg.HasAPIKey = true
	} else if rawKey := os.Getenv("AG_GATEWAY_API_KEY"); rawKey != "" {
		cfg.APIKeyHash = sha256.Sum256([]byte(rawKey))
		cfg.HasAPIKey = true
	}
	var err error
	cfg.AllowLiveSmoke, err = envBool("AG_GATEWAY_ALLOW_LIVE_SMOKE", AllowLiveSmokeDefault)
	if err != nil {
		return Config{}, err
	}
	cfg.AllowLiveMeasure, err = envBool("AG_GATEWAY_ALLOW_LIVE_MEASURE", AllowLiveMeasureDefault)
	if err != nil {
		return Config{}, err
	}
	cfg.SeamlessSwitch, err = envBool("AG_GATEWAY_SEAMLESS_SWITCH", SeamlessSwitchDefault)
	if err != nil {
		return Config{}, err
	}
	if ver := strings.TrimSpace(os.Getenv("AG_GATEWAY_UPSTREAM_VERSION")); ver != "" {
		if strings.ContainsAny(ver, "\r\n\x00 \t") {
			return Config{}, errors.New("config: invalid upstream version")
		}
		cfg.UpstreamVersion = ver
	}
	if cl := strings.TrimSpace(os.Getenv("AG_GATEWAY_UPSTREAM_CHANGELIST")); cl != "" {
		if strings.ContainsAny(cl, "\r\n\x00 \t;()") {
			return Config{}, errors.New("config: invalid upstream changelist")
		}
		cfg.UpstreamChangelist = cl
	}
	cfg.UpstreamUserAgent = FormatUpstreamUserAgent(cfg.UpstreamVersion, cfg.UpstreamChangelist)
	if ua := os.Getenv("AG_GATEWAY_UPSTREAM_USER_AGENT"); ua != "" {
		if strings.ContainsAny(ua, "\r\n\x00") {
			return Config{}, errors.New("config: invalid upstream user agent")
		}
		cfg.UpstreamUserAgent = ua
	}
	cfg.StoreKey, cfg.StoreKeyError = loadKey()
	return cfg, nil
}

func envBool(name string, fallback bool) (bool, error) {
	value, ok := os.LookupEnv(name)
	if !ok {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("config: invalid boolean %s", name)
	}
	return parsed, nil
}

func loadKey() (Secret, error) {
	encoded := os.Getenv("AG_GATEWAY_STORE_KEY")
	if dir := os.Getenv("CREDENTIALS_DIRECTORY"); dir != "" {
		data, err := os.ReadFile(filepath.Join(dir, "store.key"))
		if err != nil {
			return Secret{}, errors.New("config: store key credential unreadable")
		}
		encoded = strings.TrimSpace(string(data))
	}
	key, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(key) != 32 {
		return Secret{}, errors.New("config: store key must be base64 encoding of 32 bytes")
	}
	secret := NewSecret(key)
	clear(key)
	return secret, nil
}
