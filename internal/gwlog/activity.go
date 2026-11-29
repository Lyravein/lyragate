package gwlog

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"lyragate/internal/config"
)

func New(output io.Writer, redactor *Redactor) *slog.Logger {
	if redactor == nil {
		redactor = NewRedactor()
	}
	return slog.New(handler{next: slog.NewJSONHandler(output, nil), redactor: redactor})
}

type activityEntry struct {
	at   time.Time
	line []byte
}

// Activity is a bounded JSON-lines writer. Its only background work is local
// expiry maintenance; it never polls accounts, credentials or the network.
type Activity struct {
	mu             sync.Mutex
	path           string
	entries        []activityEntry
	now            func() time.Time
	limit          int
	age            time.Duration
	wake           chan struct{}
	stop           chan struct{}
	done           chan struct{}
	closed         bool
	maintenanceErr error
}

func OpenActivity(path string) (*Activity, error) {
	return openActivity(path, time.Now, config.ActivityLogMaxBytes, config.ActivityLogMaxAge)
}

func openActivity(path string, now func() time.Time, limit int, age time.Duration) (*Activity, error) {
	a := &Activity{path: path, now: now, limit: limit, age: age, wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	f, err := os.Open(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, errors.New("activity log: read failed")
	}
	if err == nil {
		info, statErr := f.Stat()
		if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			f.Close()
			return nil, errors.New("activity log: unsafe file permissions or type")
		}
		data, readErr := io.ReadAll(io.LimitReader(f, int64(limit)+1))
		closeErr := f.Close()
		if readErr != nil || closeErr != nil || len(data) > limit {
			return nil, errors.New("activity log: invalid or oversized file")
		}
		for _, line := range bytes.Split(data, []byte{'\n'}) {
			if len(line) == 0 {
				continue
			}
			var header struct {
				Time time.Time `json:"time"`
			}
			if json.Unmarshal(line, &header) != nil || header.Time.IsZero() {
				return nil, errors.New("activity log: invalid record")
			}
			a.entries = append(a.entries, activityEntry{header.Time, append(append([]byte(nil), line...), '\n')})
		}
		before := len(a.entries)
		a.trim()
		if before != len(a.entries) {
			if err := a.persist(); err != nil {
				return nil, err
			}
		}
	}
	go a.maintain()
	return a, nil
}

func (a *Activity) Write(data []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0, errors.New("activity log: closed")
	}
	if a.maintenanceErr != nil {
		return 0, a.maintenanceErr
	}
	var incoming []activityEntry
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var header struct {
			Time time.Time `json:"time"`
		}
		if json.Unmarshal(line, &header) != nil || header.Time.IsZero() || len(line)+1 > a.limit {
			return 0, errors.New("activity log: invalid or oversized record")
		}
		incoming = append(incoming, activityEntry{header.Time, append(append([]byte(nil), line...), '\n')})
	}
	previous := append([]activityEntry(nil), a.entries...)
	a.entries = append(a.entries, incoming...)
	a.trim()
	if err := a.persist(); err != nil {
		a.entries = previous
		a.maintenanceErr = err
		return 0, err
	}
	select {
	case a.wake <- struct{}{}:
	default:
	}
	return len(data), nil
}

func (a *Activity) trim() {
	cutoff := a.now().Add(-a.age)
	kept := a.entries[:0]
	total := 0
	for _, e := range a.entries {
		if e.at.After(cutoff) {
			kept = append(kept, e)
			total += len(e.line)
		}
	}
	for total > a.limit && len(kept) > 0 {
		total -= len(kept[0].line)
		kept = kept[1:]
	}
	a.entries = kept
}

func (a *Activity) persist() error {
	dir := filepath.Dir(a.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return errors.New("activity log: directory unavailable")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return errors.New("activity log: directory permissions failed")
	}
	f, err := os.CreateTemp(dir, ".activity-*")
	if err != nil {
		return errors.New("activity log: temporary file failed")
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := f.Chmod(0600); err != nil {
		return errors.New("activity log: permissions failed")
	}
	for _, e := range a.entries {
		if _, err := f.Write(e.line); err != nil {
			return errors.New("activity log: write failed")
		}
	}
	if f.Sync() != nil || f.Close() != nil {
		return errors.New("activity log: sync failed")
	}
	if os.Rename(f.Name(), a.path) != nil {
		return errors.New("activity log: replace failed")
	}
	d, err := os.Open(dir)
	if err != nil {
		return errors.New("activity log: directory sync failed")
	}
	defer d.Close()
	if d.Sync() != nil {
		return errors.New("activity log: directory sync failed")
	}
	return nil
}

func (a *Activity) maintain() {
	defer close(a.done)
	for {
		a.mu.Lock()
		var wait time.Duration = config.ActivityLogMaxAge
		for _, e := range a.entries {
			if remaining := e.at.Add(a.age).Sub(a.now()); remaining < wait {
				wait = remaining
			}
		}
		if wait < 0 {
			wait = 0
		}
		a.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-a.stop:
			timer.Stop()
			return
		case <-a.wake:
			timer.Stop()
		case <-timer.C:
			a.mu.Lock()
			before := len(a.entries)
			a.trim()
			if len(a.entries) != before {
				a.maintenanceErr = a.persist()
			}
			a.mu.Unlock()
		}
	}
}

func (a *Activity) Close() error {
	a.mu.Lock()
	if !a.closed {
		a.closed = true
		close(a.stop)
	}
	a.mu.Unlock()
	<-a.done
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.maintenanceErr
}
