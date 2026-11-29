package store

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

type atomicFile interface {
	io.Writer
	Sync() error
	Close() error
	Chmod(os.FileMode) error
	Name() string
}

type syncCloser interface {
	Sync() error
	Close() error
}

// Per-store hooks permit deterministic I/O failures without global mutable state
// or a public option that could weaken encryption or durability.
type fileOps struct {
	createTemp func(string, string) (atomicFile, error)
	openDir    func(string) (syncCloser, error)
	rename     func(string, string) error
	remove     func(string) error
}

func defaultFileOps() fileOps {
	return fileOps{
		createTemp: func(dir, pattern string) (atomicFile, error) { return os.CreateTemp(dir, pattern) },
		openDir:    func(path string) (syncCloser, error) { return os.Open(path) },
		rename:     os.Rename,
		remove:     os.Remove,
	}
}

func checkStateDirectory(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return errPersistence
	}
	return checkDirectoryChain(dir)
}

func checkDirectoryChain(dir string) error {
	for {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return errPersistence
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

func ensureStateDirectory(dir string) error {
	missing := []string{}
	current := dir
	for {
		info, err := os.Lstat(current)
		if err == nil {
			if !info.IsDir() || checkDirectoryChain(current) != nil {
				return errPersistence
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return errPersistence
		}
		missing = append(missing, current)
		parent := filepath.Dir(current)
		if parent == current {
			return errPersistence
		}
		current = parent
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0700); err != nil {
			return errPersistence
		}
		// Newly-created directories need a synchronized parent entry as well.
		parent, err := os.Open(filepath.Dir(missing[i]))
		if err != nil {
			return errPersistence
		}
		syncErr, closeErr := parent.Sync(), parent.Close()
		if syncErr != nil || closeErr != nil {
			return errPersistence
		}
	}
	return checkStateDirectory(dir)
}

// atomicWrite returns committed=true only after a successful rename. Any later
// failure has uncertain crash durability and the owner must refuse further Save.
func atomicWrite(path string, data []byte, ops fileOps) (committed bool, err error) {
	dir := filepath.Dir(path)
	if ensureStateDirectory(dir) != nil {
		return false, errPersistence
	}
	if info, statErr := os.Lstat(path); statErr == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return false, errPersistence
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return false, errPersistence
	}
	directory, openErr := ops.openDir(dir)
	if openErr != nil {
		return false, errPersistence
	}
	directoryClosed := false
	defer func() {
		if !directoryClosed {
			_ = directory.Close()
		}
	}()
	file, createErr := ops.createTemp(dir, ".aegis-store-*")
	if createErr != nil {
		return false, errPersistence
	}
	fileClosed := false
	defer func() {
		if !fileClosed {
			_ = file.Close()
		}
		if !committed {
			if removeErr := ops.remove(file.Name()); removeErr != nil {
				err = errPersistence
			}
		}
	}()
	if file.Chmod(0600) != nil {
		return false, errPersistence
	}
	n, writeErr := file.Write(data)
	if writeErr != nil || n != len(data) {
		return false, errPersistence
	}
	if file.Sync() != nil {
		return false, errPersistence
	}
	closeErr := file.Close()
	fileClosed = true
	if closeErr != nil {
		return false, errPersistence
	}
	if ops.rename(file.Name(), path) != nil {
		return false, errPersistence
	}
	committed = true
	if directory.Sync() != nil {
		return true, errPersistence
	}
	closeErr = directory.Close()
	directoryClosed = true
	if closeErr != nil {
		return true, errPersistence
	}
	return true, nil
}
