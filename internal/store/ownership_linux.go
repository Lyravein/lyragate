package store

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// Ownership uses a stable sidecar, never the data inode replaced by rename.
// Open stays read-only. Contention or a changed startup cache permanently locks
// this instance, so a caller must explicitly reopen and restore current state.
func (state *storeState) lockWriter() error {
	if state.writer != nil {
		return nil
	}
	if err := ensureStateDirectory(filepath.Dir(state.path)); err != nil {
		return errPersistence
	}
	fd, err := syscall.Open(state.path+".lock", syscall.O_RDWR|syscall.O_CREAT|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		state.lock()
		return errors.Join(ErrLocked, errPersistence)
	}
	file := os.NewFile(uintptr(fd), "store-lock")
	state.writer = file
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		state.lock()
		return errors.Join(ErrLocked, errPersistence)
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		state.lock()
		return errors.Join(ErrLocked, errPersistence)
	}
	info, err = os.Lstat(state.path)
	if errors.Is(err, os.ErrNotExist) && !state.existed {
		return nil
	}
	if err != nil || !state.existed || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		state.lock()
		return errors.Join(ErrLocked, ErrCorrupt)
	}
	data, err := os.ReadFile(state.path)
	if err != nil || sha256.Sum256(data) != state.diskHash {
		state.lock()
		return errors.Join(ErrLocked, ErrCorrupt)
	}
	return nil
}
