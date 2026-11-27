package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// ErrLocked is returned by LockMR when another process holds the lock.
var ErrLocked = errors.New("workspace: merge request is locked by another run")

// LockMR takes an exclusive, non-blocking flock on
// StateDir/locks/<project>!<iid>.lock. It returns ErrLocked if the lock is
// already held. unlock releases it and may be called more than once.
func (m *Manager) LockMR(project string, iid int) (unlock func(), err error) {
	name, err := sanitise(project)
	if err != nil {
		return nil, err
	}
	return m.flock(name + "!" + strconv.Itoa(iid))
}

func (m *Manager) flock(name string) (func(), error) {
	dir := filepath.Join(m.StateDir, "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, name+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("workspace: lock %s: %w", name, err)
	}
	// The file is left in place: removing it would let a third process lock
	// a fresh inode while a second still waits on the old one.
	var once sync.Once
	return func() { once.Do(func() { f.Close() }) }, nil
}

// flockWait is flock that waits, bounded by ctx, while the lock is held.
func (m *Manager) flockWait(ctx context.Context, name string) (func(), error) {
	for {
		unlock, err := m.flock(name)
		if !errors.Is(err, ErrLocked) {
			return unlock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
