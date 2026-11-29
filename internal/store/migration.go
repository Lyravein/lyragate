package store

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

type migration func(json.RawMessage) (json.RawMessage, error)

type migrationOptions struct{ steps map[uint32]migration }

// Option registers schema knowledge; it cannot change the supported version,
// filesystem durability, cipher, nonce source or startup's read-only behavior.
type Option func(*migrationOptions) error

// WithMigration registers an explicit conversion from from to from+1. Nothing
// runs at Open: Migrate must be called explicitly. No historical schema or
// identity conversion is built in. Invalid or duplicate registrations fail Open
// closed. Callbacks run serially under the Store mutex and must not reenter it.
func WithMigration(from uint32, fn func(json.RawMessage) (json.RawMessage, error)) Option {
	return func(options *migrationOptions) error {
		if from >= FormatVersion || fn == nil || options.steps[from] != nil {
			return errOption
		}
		options.steps[from] = fn
		return nil
	}
}

// Migrate is an explicit write operation, separate from read-only startup. It
// durably saves the original encrypted envelope to .v<old>.<random>.bak BEFORE
// invoking any conversion. Errors before the final rename leave the original
// store intact. An uncertain post-rename durability error locks this instance;
// the original remains available in its encrypted backup. No automatic retry or
// unlocking occurs. Load returns old JSON until migration succeeds, and Save
// refuses a pending migration. Current/new stores require no migration writes.
func (s *Store) Migrate() error {
	if s == nil || s.state == nil {
		return ErrLocked
	}
	state := s.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.locked {
		return ErrLocked
	}
	if state.version == FormatVersion {
		return nil
	}
	if len(state.original) == 0 {
		return errMigration
	}
	if err := state.lockWriter(); err != nil {
		return err
	}
	backup, err := backupPath(state.path, state.version)
	if err != nil {
		return errMigration
	}
	if _, err := atomicWrite(backup, state.original, state.fs); err != nil {
		return errMigration
	}
	plain := bytes.Clone(state.value)
	defer func() { clear(plain) }()
	for version := state.version; version < FormatVersion; version++ {
		next, err := applyMigration(state.migrations[version], plain)
		if err != nil {
			return err
		}
		clear(plain)
		plain = next
	}
	data, err := encode(state.key, FormatVersion, plain)
	if err != nil {
		return err
	}
	if err := state.persist(data); err != nil {
		return err
	}
	clear(state.value)
	state.value, state.version = bytes.Clone(plain), FormatVersion
	state.original = nil
	return nil
}

func applyMigration(fn migration, plain json.RawMessage) (next json.RawMessage, err error) {
	input := bytes.Clone(plain)
	defer clear(input)
	defer func() {
		if recover() != nil {
			clear(next)
			next, err = nil, errMigration
		}
	}()
	if fn == nil {
		return nil, errMigration
	}
	value, err := fn(input)
	if err != nil || !json.Valid(value) {
		return nil, errMigration
	}
	return bytes.Clone(value), nil
}

func backupPath(path string, version uint32) (string, error) {
	var suffix [16]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", errMigration
	}
	name := fmt.Sprintf("%s.v%d.%s.bak", path, version, hex.EncodeToString(suffix[:]))
	if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		return "", errMigration
	}
	return name, nil
}
