package config

import (
	"os"
	"path/filepath"
	"sync"
)

// Advisory cross-process lock around <configdir>/preflight.lock, so two
// preflight jobs (TUI flows now, a web tier later) cannot interleave
// config rewrites or concurrent transfer runs. The lock is advisory and
// blocking: Lock waits until the holder releases. Locks are reentrant
// within one process (nested Lock calls for the same lockfile only bump
// a counter), so Config.Save can lock internally while a job entry
// already holds the lock.
//
// The flock itself uses golang.org/x/sys (unix.Flock on unix, LockFileEx
// on Windows); see lock_unix.go and lock_windows.go.
var (
	lockMu    sync.Mutex
	lockRefs  = map[string]int{}
	lockFiles = map[string]*os.File{}
)

// LockPath returns the lockfile path for a config file path.
func LockPath(configPath string) string {
	return filepath.Join(filepath.Dir(ExpandPath(configPath)), "preflight.lock")
}

// ConfigLock is one held advisory lock. Callers must call Unlock exactly
// once per Lock; nested locks for the same config path share the hold.
type ConfigLock struct {
	path  string
	stale bool
}

// Lock acquires the advisory lock for the config file's directory,
// blocking until it is available. It is reentrant within this process:
// nested Lock calls for the same lockfile share the hold.
func Lock(configPath string) (*ConfigLock, error) {
	path := LockPath(configPath)
	// The package mutex is held across the blocking flock so two
	// goroutines cannot interleave open/flock on the same path; nested
	// Locks for a held path return early via the refcount below.
	lockMu.Lock()
	defer lockMu.Unlock()
	if lockRefs[path] > 0 {
		lockRefs[path]++
		return &ConfigLock{path: path}, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := flock(file); err != nil {
		_ = file.Close()
		return nil, err
	}
	lockRefs[path] = 1
	lockFiles[path] = file
	return &ConfigLock{path: path}, nil
}

// Unlock releases one hold on the lock; the last hold releases the OS
// lock and closes the file.
func (l *ConfigLock) Unlock() error {
	if l == nil || l.stale {
		return nil
	}
	l.stale = true
	lockMu.Lock()
	defer lockMu.Unlock()
	if lockRefs[l.path] > 1 {
		lockRefs[l.path]--
		return nil
	}
	delete(lockRefs, l.path)
	file, ok := lockFiles[l.path]
	if !ok {
		return nil
	}
	delete(lockFiles, l.path)
	if err := funlock(file); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}
