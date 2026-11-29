// Package admin implements the operator web/CLI authentication (argon2id
// password and constant-time admin token in admin.hash), session/CSRF
// management, rate limiting, and all administrative account/stop/breaker actions.
package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	argonMemory = 64 * 1024 // 64 MiB
	argonTime   = 3
	argonThread = 2
	argonKeyLen = 32
	saltLen     = 16

	maxAuthFailures = 5
	authFailWindow  = 5 * time.Minute
	sessionTTL      = 12 * time.Hour
)

var (
	ErrInvalidHashFile = errors.New("admin: invalid admin.hash file")
	ErrRateLimited     = errors.New("admin: too many failed authentication attempts")
)

type hashRecord struct {
	PasswordHash string `json:"password_hash,omitempty"`
	TokenHash    string `json:"token_hash,omitempty"`
}

// SetPassword hashes password with argon2id and writes admin.hash atomically
// (mode 0600), preserving any existing admin token hash. Never touches the
// encrypted account store.
func SetPassword(path, password string) error {
	if strings.TrimSpace(password) == "" {
		return errors.New("admin: password cannot be empty")
	}
	encoded, err := hashArgon2id(password)
	if err != nil {
		return err
	}
	rec, _ := readHashFile(path)
	rec.PasswordHash = encoded
	return writeHashFile(path, rec)
}

// SetAdminToken hashes token (or generates a random 32-byte token when empty)
// and writes admin.hash atomically (mode 0600), preserving any existing
// password hash. Returns the plaintext token when generated/provided.
func SetAdminToken(path, token string) (string, error) {
	if token == "" {
		var b [32]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		token = hex.EncodeToString(b[:])
	}
	sum := sha256.Sum256([]byte(token))
	rec, _ := readHashFile(path)
	rec.TokenHash = hex.EncodeToString(sum[:])
	if err := writeHashFile(path, rec); err != nil {
		return "", err
	}
	return token, nil
}

// VerifyPassword reads admin.hash fresh from disk and verifies password in
// constant time. Changes to admin.hash take effect without restarting.
func VerifyPassword(path, password string) bool {
	if password == "" {
		return false
	}
	rec, err := readHashFile(path)
	if err != nil || rec.PasswordHash == "" {
		return false
	}
	return verifyArgon2id(password, rec.PasswordHash)
}

// VerifyAdminToken reads admin.hash fresh from disk and verifies the bearer/header
// admin token in constant time.
func VerifyAdminToken(path, token string) bool {
	if token == "" {
		return false
	}
	rec, err := readHashFile(path)
	if err != nil || rec.TokenHash == "" {
		return false
	}
	expected, err := hex.DecodeString(rec.TokenHash)
	if err != nil || len(expected) != sha256.Size {
		return false
	}
	sum := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(sum[:], expected) == 1
}

func hashArgon2id(password string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThread, argonKeyLen)
	defer clear(dk)
	return fmt.Sprintf("argon2id$m=%d,t=%d,p=%d$%s$%s",
		argonMemory, argonTime, argonThread,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(dk),
	), nil
}

func verifyArgon2id(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "argon2id" {
		return false
	}
	var mem, t uint32
	var p uint8
	for _, kv := range strings.Split(parts[1], ",") {
		pair := strings.SplitN(kv, "=", 2)
		if len(pair) != 2 {
			return false
		}
		v, err := strconv.ParseUint(pair[1], 10, 32)
		if err != nil {
			return false
		}
		switch pair[0] {
		case "m":
			mem = uint32(v)
		case "t":
			t = uint32(v)
		case "p":
			p = uint8(v)
		}
	}
	if mem == 0 || t == 0 || p == 0 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(want) == 0 {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, t, mem, p, uint32(len(want)))
	defer clear(got)
	return subtle.ConstantTimeCompare(got, want) == 1
}

func readHashFile(path string) (hashRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return hashRecord{}, err
	}
	var rec hashRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return hashRecord{}, ErrInvalidHashFile
	}
	return rec, nil
}

func writeHashFile(path string, rec hashRecord) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".admin.hash.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

// RateLimiter tracks failed login/token attempts in a sliding window.
type RateLimiter struct {
	clock func() time.Time
	mu    sync.Mutex
	fails map[string][]time.Time
}

func NewRateLimiter(clock func() time.Time) *RateLimiter {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &RateLimiter{
		clock: clock,
		fails: make(map[string][]time.Time),
	}
}

func (rl *RateLimiter) Allow(key string) bool {
	now := rl.clock()
	cutoff := now.Add(-authFailWindow)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	kept := rl.fails[key][:0]
	for _, t := range rl.fails[key] {
		if !t.Before(cutoff) {
			kept = append(kept, t)
		}
	}
	rl.fails[key] = kept
	return len(kept) < maxAuthFailures
}

func (rl *RateLimiter) RecordFailure(key string) {
	now := rl.clock()
	cutoff := now.Add(-authFailWindow)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	kept := rl.fails[key][:0]
	for _, t := range rl.fails[key] {
		if !t.Before(cutoff) {
			kept = append(kept, t)
		}
	}
	rl.fails[key] = append(kept, now)
}

func (rl *RateLimiter) Reset(key string) {
	rl.mu.Lock()
	delete(rl.fails, key)
	rl.mu.Unlock()
}

type session struct {
	id        string
	csrfToken string
	expiresAt time.Time
}

// SessionManager stores browser admin sessions and per-session CSRF tokens.
type SessionManager struct {
	clock    func() time.Time
	mu       sync.Mutex
	sessions map[string]session
}

func NewSessionManager(clock func() time.Time) *SessionManager {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &SessionManager{
		clock:    clock,
		sessions: make(map[string]session),
	}
}

func (sm *SessionManager) Create() (id string, csrf string, err error) {
	var b1, b2 [32]byte
	if _, err := rand.Read(b1[:]); err != nil {
		return "", "", err
	}
	if _, err := rand.Read(b2[:]); err != nil {
		return "", "", err
	}
	id = hex.EncodeToString(b1[:])
	csrf = hex.EncodeToString(b2[:])
	sm.mu.Lock()
	sm.sessions[id] = session{
		id:        id,
		csrfToken: csrf,
		expiresAt: sm.clock().Add(sessionTTL),
	}
	sm.mu.Unlock()
	return id, csrf, nil
}

func (sm *SessionManager) Get(id string) (csrf string, ok bool) {
	if id == "" {
		return "", false
	}
	now := sm.clock()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	s, exists := sm.sessions[id]
	if !exists {
		return "", false
	}
	if !now.Before(s.expiresAt) {
		delete(sm.sessions, id)
		return "", false
	}
	return s.csrfToken, true
}

func (sm *SessionManager) VerifyCSRF(sessionID, token string) bool {
	csrf, ok := sm.Get(sessionID)
	if !ok || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(csrf), []byte(token)) == 1
}

func (sm *SessionManager) Delete(id string) {
	sm.mu.Lock()
	delete(sm.sessions, id)
	sm.mu.Unlock()
}
