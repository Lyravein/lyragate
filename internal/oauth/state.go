package oauth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"lyragate/internal/config"
)

type OAuthState struct {
	SessionID string
	ExpiresAt time.Time
}

type OAuthStates struct {
	mu     sync.Mutex
	values map[string]OAuthState
	now    func() time.Time
}

func NewOAuthStates() *OAuthStates {
	return &OAuthStates{values: make(map[string]OAuthState), now: time.Now}
}

func (s *OAuthStates) New(sessionID string) (string, error) {
	if strings.TrimSpace(sessionID) == "" {
		return "", errors.New("oauth: invalid session")
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", errors.New("oauth: state generation failed")
	}
	nonce := base64.RawURLEncoding.EncodeToString(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[nonce] = OAuthState{SessionID: sessionID, ExpiresAt: s.now().Add(config.OAuthStateTTL)}
	return nonce, nil
}

func (s *OAuthStates) Consume(nonce, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := s.values[nonce]
	if !ok {
		return errors.New("oauth: invalid state")
	}
	if !s.now().Before(state.ExpiresAt) {
		delete(s.values, nonce)
		return errors.New("oauth: expired state")
	}
	if state.SessionID != sessionID {
		return errors.New("oauth: invalid state")
	}
	delete(s.values, nonce)
	return nil
}

func (s *OAuthStates) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}

type Credentials struct{ ClientID, ClientSecret string }

type Tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
}

type Client struct {
	HTTP        *http.Client
	Credentials Credentials
	TokenURL    string
}

func (c Client) endpoint() string {
	if c.TokenURL != "" {
		return c.TokenURL
	}
	return "https://oauth2.googleapis.com/token"
}

func CredentialsFromEnv() (Credentials, error) {
	id, secret := os.Getenv("AG_GATEWAY_OAUTH_CLIENT_ID"), os.Getenv("AG_GATEWAY_OAUTH_CLIENT_SECRET")
	if strings.TrimSpace(id) == "" || strings.TrimSpace(secret) == "" {
		return Credentials{}, errors.New("oauth: client credentials are not configured")
	}
	return Credentials{ClientID: id, ClientSecret: secret}, nil
}

func (c Client) Exchange(ctx context.Context, code, redirectURI string) (Tokens, error) {
	if c.HTTP == nil || c.Credentials.ClientID == "" || c.Credentials.ClientSecret == "" || code == "" {
		return Tokens{}, errors.New("oauth: exchange unavailable")
	}
	form := url.Values{"code": {code}, "client_id": {c.Credentials.ClientID}, "client_secret": {c.Credentials.ClientSecret}, "redirect_uri": {redirectURI}, "grant_type": {"authorization_code"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, errors.New("oauth: exchange failed")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", config.OAuthUserAgent)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Tokens{}, errors.New("oauth: exchange failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Tokens{}, errors.New("oauth: exchange rejected")
	}
	var tokens Tokens
	if json.NewDecoder(io.LimitReader(resp.Body, 1_000_001)).Decode(&tokens) != nil || tokens.AccessToken == "" || tokens.RefreshToken == "" || tokens.ExpiresIn <= 0 {
		return Tokens{}, errors.New("oauth: exchange response invalid")
	}
	return tokens, nil
}

func (c Client) Refresh(ctx context.Context, refreshToken string) (Tokens, error) {
	if c.HTTP == nil || c.Credentials.ClientID == "" || c.Credentials.ClientSecret == "" || refreshToken == "" {
		return Tokens{}, errors.New("oauth: refresh unavailable")
	}
	form := url.Values{"refresh_token": {refreshToken}, "client_id": {c.Credentials.ClientID}, "client_secret": {c.Credentials.ClientSecret}, "grant_type": {"refresh_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, errors.New("oauth: refresh failed")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", config.OAuthUserAgent)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Tokens{}, errors.New("oauth: refresh failed")
	}
	defer resp.Body.Close()
	var body struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Error        string `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1_000_001)).Decode(&body) != nil {
		return Tokens{}, errors.New("oauth: refresh response invalid")
	}
	if body.Error == "invalid_grant" {
		return Tokens{}, ErrInvalidGrant
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || body.AccessToken == "" || body.ExpiresIn <= 0 {
		return Tokens{}, errors.New("oauth: refresh rejected")
	}
	refresh := body.RefreshToken
	if refresh == "" {
		refresh = refreshToken
	}
	return Tokens{AccessToken: body.AccessToken, RefreshToken: refresh, ExpiresIn: body.ExpiresIn}, nil
}

var ErrInvalidGrant = errors.New("oauth: invalid_grant")
var ErrMissingState = errors.New("oauth: callback URL with code and state is required")

func ParseCallback(value string) (code, state string, err error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", "", errors.New("oauth: empty callback")
	}
	if !strings.Contains(value, "://") {
		return "", "", ErrMissingState
	}
	u, parseErr := url.Parse(value)
	if parseErr != nil || u.Scheme != "http" || u.Host == "" {
		return "", "", errors.New("oauth: invalid callback")
	}
	q := u.Query()
	code, state = q.Get("code"), q.Get("state")
	if code == "" {
		return "", "", errors.New("oauth: invalid callback")
	}
	if state == "" {
		return "", "", ErrMissingState
	}
	return code, state, nil
}
