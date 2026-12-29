// Package filelock takes exclusive locks that the operating system frees when
// the last process holding them exits.
package filelock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// ErrLocked is returned when another holder kept the lock for the whole wait.
var ErrLocked = errors.New("locked by another process")

const retryInterval = 20 * time.Millisecond

// Lock is a held lock.
type Lock struct {
	file *os.File
}

// Acquire takes the exclusive lock on the file at path, creating the file and
// its directory when they are missing. It tries for as long as wait, and once
// when wait is 0. The content of the file is left alone.
//
// A second Acquire in the same process waits like one in another process.
func Acquire(path string, wait time.Duration) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	deadline := time.Now().Add(wait)
	for {
		l, err := tryAcquire(path)
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, ErrLocked) {
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("%s: %w", path, ErrLocked)
		}
		time.Sleep(min(retryInterval, remaining))
	}
}

func tryAcquire(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := tryLock(f, true); err != nil {
		f.Close()
		return nil, err
	}
	// A lock on a file that was deleted after it was opened excludes nobody.
	held, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	current, err := os.Stat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		f.Close()
		return nil, err
	}
	if err != nil || !os.SameFile(held, current) {
		f.Close()
		return nil, ErrLocked
	}
	return &Lock{file: f}, nil
}

// File returns the locked file. Its content may be read and written while the
// lock is held. On macOS and Linux a child process that gets it in
// exec.Cmd.ExtraFiles holds the lock too, until the child exits; no other child
// inherits it.
func (l *Lock) File() *os.File { return l.file }

// Release closes the file. The lock is free once every process that shares it
// has closed the file or exited.
func (l *Lock) Release() error { return l.file.Close() }

// Held reports whether somebody holds the lock on the file at path. It never
// creates the file, and a missing file is not held. Two calls at once do not
// see each other, but an Acquire without a wait can fail while a call runs.
func Held(path string) (bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	err = tryLock(f, false)
	if errors.Is(err, ErrLocked) {
		return true, nil
	}
	return false, err
}
