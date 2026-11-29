// Package refresher refreshes credentials only at upstream dispatch time.
package refresher

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"lyragate/internal/accounts"
	"lyragate/internal/config"
	"lyragate/internal/oauth"
)

type TokenRefresher interface {
	Refresh(context.Context, string) (oauth.Tokens, error)
}

type Refresher struct {
	registry *accounts.Registry
	client   TokenRefresher
	mu       sync.Mutex
	locks    map[string]*sync.Mutex
	now      func() time.Time
}

func New(registry *accounts.Registry, client TokenRefresher) *Refresher {
	return &Refresher{registry: registry, client: client, locks: make(map[string]*sync.Mutex), now: time.Now}
}

func (r *Refresher) accountLock(id string) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	lock := r.locks[id]
	if lock == nil {
		lock = &sync.Mutex{}
		r.locks[id] = lock
	}
	return lock
}

// BeforeDispatch must be called immediately before dispatch, never at enqueue.
func (r *Refresher) BeforeDispatch(ctx context.Context, id string) (string, error) {
	if r.registry == nil || r.client == nil {
		return "", errors.New("refresher: unavailable")
	}
	lock := r.accountLock(id)
	lock.Lock()
	defer lock.Unlock()
	snapshot := r.registry.Snapshot()
	var account accounts.Account
	found := false
	for _, candidate := range snapshot.Accounts {
		if candidate.ID() == id {
			account, found = candidate, true
			break
		}
	}
	if !found {
		return "", accounts.ErrNotFound
	}
	if account.State() != accounts.Healthy || account.ProjectID() == "" {
		return "", accounts.ErrUnavailable
	}
	tokens := account.Tokens()
	if tokens.ExpiresAt.After(r.now().Add(config.RefreshLead)) {
		return tokens.AccessToken, nil
	}
	refreshCtx, cancel := context.WithTimeout(ctx, config.RefreshTimeout)
	defer cancel()
	refreshed, err := r.client.Refresh(refreshCtx, tokens.RefreshToken)
	if err != nil {
		if errors.Is(err, oauth.ErrInvalidGrant) {
			if applyErr := r.registry.Apply(id, accounts.InvalidGrant, accounts.Evidence{At: r.now(), Message: "invalid_grant"}); applyErr != nil {
				return "", fmt.Errorf("%w: %w", applyErr, &accounts.UpstreamError{Kind: accounts.KindInvalidGrant})
			}
			return "", &accounts.UpstreamError{Kind: accounts.KindInvalidGrant}
		}
		if errors.Is(refreshCtx.Err(), context.DeadlineExceeded) {
			return "", context.DeadlineExceeded
		}
		return "", errors.New("refresher: refresh failed")
	}
	next := accounts.Tokens{AccessToken: refreshed.AccessToken, RefreshToken: refreshed.RefreshToken, ExpiresAt: r.now().Add(time.Duration(refreshed.ExpiresIn) * time.Second)}
	if err := r.registry.SetTokens(id, next); err != nil {
		return "", err
	}
	return next.AccessToken, nil
}

// RefreshForUnpark performs one serialized token refresh for a parked account
// during admin unpark. On invalid_grant it returns a typed UpstreamError so
// stops.Unpark can re-park immediately without retrying.
func (r *Refresher) RefreshForUnpark(ctx context.Context, id string) error {
	if r.registry == nil || r.client == nil {
		return errors.New("refresher: unavailable")
	}
	lock := r.accountLock(id)
	lock.Lock()
	defer lock.Unlock()
	snapshot := r.registry.Snapshot()
	var account accounts.Account
	found := false
	for _, candidate := range snapshot.Accounts {
		if candidate.ID() == id {
			account, found = candidate, true
			break
		}
	}
	if !found {
		return accounts.ErrNotFound
	}
	if account.State() == accounts.TOSBlocked {
		return accounts.ErrInvalidTransition
	}
	tokens := account.Tokens()
	refreshCtx, cancel := context.WithTimeout(ctx, config.RefreshTimeout)
	defer cancel()
	refreshed, err := r.client.Refresh(refreshCtx, tokens.RefreshToken)
	if err != nil {
		if errors.Is(err, oauth.ErrInvalidGrant) {
			return &accounts.UpstreamError{Kind: accounts.KindInvalidGrant}
		}
		if errors.Is(refreshCtx.Err(), context.DeadlineExceeded) {
			return context.DeadlineExceeded
		}
		return errors.New("refresher: refresh failed")
	}
	next := accounts.Tokens{AccessToken: refreshed.AccessToken, RefreshToken: refreshed.RefreshToken, ExpiresAt: r.now().Add(time.Duration(refreshed.ExpiresIn) * time.Second)}
	return r.registry.SetTokens(id, next)
}

// EnsureFreshToken returns a valid access token for any non-TOSBlocked account,
// refreshing lazily only if the current token is expired or within RefreshLead.
func (r *Refresher) EnsureFreshToken(ctx context.Context, id string) (string, error) {
	if r.registry == nil || r.client == nil {
		return "", errors.New("refresher: unavailable")
	}
	lock := r.accountLock(id)
	lock.Lock()
	defer lock.Unlock()
	snapshot := r.registry.Snapshot()
	var account accounts.Account
	found := false
	for _, candidate := range snapshot.Accounts {
		if candidate.ID() == id {
			account, found = candidate, true
			break
		}
	}
	if !found {
		return "", accounts.ErrNotFound
	}
	if account.State() == accounts.TOSBlocked {
		return "", accounts.ErrInvalidTransition
	}
	tokens := account.Tokens()
	if tokens.ExpiresAt.After(r.now().Add(config.RefreshLead)) {
		return tokens.AccessToken, nil
	}
	refreshCtx, cancel := context.WithTimeout(ctx, config.RefreshTimeout)
	defer cancel()
	refreshed, err := r.client.Refresh(refreshCtx, tokens.RefreshToken)
	if err != nil {
		if errors.Is(err, oauth.ErrInvalidGrant) {
			return "", &accounts.UpstreamError{Kind: accounts.KindInvalidGrant}
		}
		if errors.Is(refreshCtx.Err(), context.DeadlineExceeded) {
			return "", context.DeadlineExceeded
		}
		return "", errors.New("refresher: refresh failed")
	}
	next := accounts.Tokens{AccessToken: refreshed.AccessToken, RefreshToken: refreshed.RefreshToken, ExpiresAt: r.now().Add(time.Duration(refreshed.ExpiresIn) * time.Second)}
	if err := r.registry.SetTokens(id, next); err != nil {
		return "", err
	}
	return next.AccessToken, nil
}

func (r *Refresher) SetClock(now func() time.Time) { r.mu.Lock(); defer r.mu.Unlock(); r.now = now }
