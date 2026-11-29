// Package store persists opaque JSON in a versioned AES-256-GCM envelope.
// Methods serialize goroutines; a lazy Linux flock enforces one writer process.
// Open never writes. Explicit Migrate is required before saving a registered old
// format. A locked Store never recovers automatically and must be replaced.
package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const FormatVersion uint32 = 2

var (
	ErrLocked       = errors.New("store: locked")
	ErrKey          = errors.New("store: invalid key or authentication failed")
	ErrCorrupt      = errors.New("store: unreadable or corrupt data")
	ErrNewerVersion = errors.New("store: newer format is not supported")

	errJSON             = errors.New("store: value is not valid JSON")
	errPersistence      = errors.New("store: persistence failed")
	errEncryption       = errors.New("store: encryption failed")
	errMigration        = errors.New("store: migration failed")
	errMigrationPending = errors.New("store: explicit migration required before saving")
	errOption           = errors.New("store: invalid migration registration")
)

// Store must be opened with Open. Its zero value is permanently locked.
// Formatting deliberately hides every field, including keys, JSON and paths.
// Copies refer to the same synchronized state and share Close/Locked status.
// Load explicitly returns plaintext; the caller owns and must protect that copy.
type Store struct{ state *storeState }

type storeState struct {
	mu         sync.Mutex
	path       string
	key        []byte
	value      json.RawMessage
	locked     bool
	version    uint32
	original   []byte
	migrations map[uint32]migration
	fs         fileOps
	writer     *os.File
	existed    bool
	diskHash   [sha256.Size]byte
}

func (Store) String() string   { return "store.Store [redacted]" }
func (Store) GoString() string { return "store.Store [redacted]" }
func (Store) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte("store.Store [redacted]"))
}

// Open reads and authenticates existing state without modifying any files or
// directories. A missing path returns an empty usable Store. Every other startup
// failure returns a nonnil locked Store as well as a sanitized error.
func Open(path string, key []byte, options ...Option) (*Store, error) {
	state := &storeState{path: path, key: bytes.Clone(key), version: FormatVersion, fs: defaultFileOps()}
	s := &Store{state: state}
	fail := func(err error) (*Store, error) {
		state.lock()
		return s, errors.Join(ErrLocked, err)
	}
	if len(key) != 32 {
		return fail(ErrKey)
	}
	cfg := migrationOptions{steps: make(map[uint32]migration)}
	for _, option := range options {
		if option == nil || option(&cfg) != nil {
			return fail(errOption)
		}
	}
	state.migrations = cfg.steps
	if path == "" || filepath.Base(path) == "." || filepath.Base(path) == string(filepath.Separator) {
		return fail(ErrCorrupt)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return fail(ErrCorrupt)
	}
	path, state.path = absolute, absolute
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return fail(ErrCorrupt)
	}
	if err := checkStateDirectory(filepath.Dir(path)); err != nil {
		return fail(ErrCorrupt)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fail(ErrCorrupt)
	}
	plain, version, err := decode(state.key, data)
	if err != nil {
		return fail(err)
	}
	state.value, state.version = plain, version
	state.existed, state.diskHash = true, sha256.Sum256(data)
	if version < FormatVersion {
		for v := version; v < FormatVersion; v++ {
			if state.migrations[v] == nil {
				return fail(ErrCorrupt)
			}
		}
		state.original = data
	}
	return s, nil
}

// Load returns an independent copy of the exact persisted JSON bytes. It returns
// nil for a new store, and ErrLocked after failed startup, uncertain commit or
// Close. Pending migrations have not transformed the returned old-format JSON.
func (s *Store) Load() (json.RawMessage, error) {
	if s == nil || s.state == nil {
		return nil, ErrLocked
	}
	state := s.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.locked {
		return nil, ErrLocked
	}
	return bytes.Clone(state.value), nil
}

// Save encodes and validates value, then atomically persists it. A RawMessage
// (including surrounding whitespace) is stored byte-for-byte. Other values use
// encoding/json. No caller-provided JSON or error text is included in errors.
// Memory changes only after the file and containing directory are synchronized.
func (s *Store) Save(value any) error {
	if s == nil || s.state == nil {
		return ErrLocked
	}
	state := s.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.locked {
		return ErrLocked
	}
	if state.version != FormatVersion {
		return errMigrationPending
	}
	plain, err := marshalValue(value)
	if err != nil {
		return err
	}
	defer clear(plain)
	data, err := encode(state.key, FormatVersion, plain)
	if err != nil {
		return err
	}
	if err := state.persist(data); err != nil {
		return err
	}
	clear(state.value)
	state.value = bytes.Clone(plain)
	return nil
}

func marshalValue(value any) (plain json.RawMessage, err error) {
	defer func() {
		if recover() != nil {
			clear(plain)
			plain, err = nil, errJSON
		}
	}()
	switch raw := value.(type) {
	case json.RawMessage:
		if raw == nil {
			plain = json.RawMessage("null")
		} else {
			plain = bytes.Clone(raw)
		}
	case *json.RawMessage:
		if raw == nil || *raw == nil {
			plain = json.RawMessage("null")
		} else {
			plain = bytes.Clone(*raw)
		}
	default:
		plain, err = json.Marshal(value)
	}
	if err != nil || !json.Valid(plain) {
		clear(plain)
		return nil, errJSON
	}
	return plain, nil
}

func (state *storeState) persist(data []byte) error {
	if err := state.lockWriter(); err != nil {
		return err
	}
	committed, err := atomicWrite(state.path, data, state.fs)
	if err != nil {
		if committed {
			state.lock()
			return errors.Join(ErrLocked, errPersistence)
		}
		return errPersistence
	}
	state.existed, state.diskHash = true, sha256.Sum256(data)
	return nil
}

// Locked reports whether all reads and writes are refused. No method unlocks it.
func (s *Store) Locked() bool {
	if s == nil || s.state == nil {
		return true
	}
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	return s.state.locked
}

// Close permanently locks this instance, best-effort wipes owned plaintext and
// key bytes, and performs no persistence. It is idempotent. Go cannot guarantee
// erasure of compiler/runtime copies or cipher key schedules.
func (s *Store) Close() error {
	if s == nil || s.state == nil {
		return nil
	}
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	s.state.lock()
	return nil
}

func (state *storeState) lock() {
	state.locked = true
	if state.writer != nil {
		_ = state.writer.Close()
		state.writer = nil
	}
	clear(state.key)
	clear(state.value)
	state.key, state.value, state.original = nil, nil, nil
	state.migrations = nil
}
