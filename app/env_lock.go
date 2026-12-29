package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"madappgang.com/meroku/filelock"
)

// envLockOwner says who holds an environment's operation lock.
type envLockOwner struct {
	// RunID is empty for an operation that has no run record.
	RunID string `json:"run_id,omitempty"`
	// Surface is where the operation was started: mcp, tui or cli.
	Surface   string    `json:"surface"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
}

// envLock allows one plan, deploy or destroy per environment. The operating
// system frees it when the last process that has it open exits, so it outlives
// its holder for as long as a Terraform it was attached to still runs.
type envLock struct {
	lock *filelock.Lock
}

// envLockedError is an environment that is busy with another operation. Owner
// is zero when the holder could not be read.
type envLockedError struct {
	Env   string
	Owner envLockOwner
}

func (e *envLockedError) Error() string {
	if e.Owner.PID == 0 {
		return fmt.Sprintf("another meroku operation is running on %s; wait for it to finish", e.Env)
	}
	return fmt.Sprintf("another meroku operation is running on %s (%s, PID %d, started %s); wait for it to finish",
		e.Env, envLockSurfaceName(e.Owner.Surface), e.Owner.PID, e.Owner.StartedAt.Local().Format("2006-01-02 15:04"))
}

func (e *envLockedError) Unwrap() error { return filelock.ErrLocked }

func envLockSurfaceName(surface string) string {
	switch surface {
	case "mcp":
		return "MCP server"
	case "tui":
		return "terminal UI"
	case "cli":
		return "command line"
	}
	return surface
}

func envLockPath(root, env string) (string, error) {
	if err := validEnvName(env); err != nil {
		return "", err
	}
	return filepath.Join(root, ".meroku", "locks", env+".lock"), nil
}

// acquireEnvLock takes env's lock, trying for as long as wait, and writes owner
// into it. A missing PID or start time is filled in with this process and now.
// A lock somebody else holds is an *envLockedError.
func acquireEnvLock(root, env string, owner envLockOwner, wait time.Duration) (*envLock, error) {
	path, err := envLockPath(root, env)
	if err != nil {
		return nil, err
	}
	if _, err := ensureMerokuDir(root); err != nil {
		return nil, err
	}
	if owner.PID == 0 {
		owner.PID = os.Getpid()
	}
	if owner.StartedAt.IsZero() {
		owner.StartedAt = time.Now()
	}
	data, err := json.Marshal(owner)
	if err != nil {
		return nil, err
	}

	lock, err := filelock.Acquire(path, wait)
	if errors.Is(err, filelock.ErrLocked) {
		busy := &envLockedError{Env: env}
		if current, held, err := envLockHolder(root, env); err == nil && held {
			busy.Owner = current
		}
		return nil, busy
	}
	if err != nil {
		return nil, err
	}
	// One write, then the cut: a reader sees one whole document, at worst
	// followed by the end of the previous one.
	data = append(data, '\n')
	if _, err = lock.File().WriteAt(data, 0); err == nil {
		err = lock.File().Truncate(int64(len(data)))
	}
	if err != nil {
		_ = lock.Release()
		return nil, fmt.Errorf("writing %s: %w", path, err)
	}
	return &envLock{lock: lock}, nil
}

// heldEnvLock is the lock of the operation this process runs.
var heldEnvLock atomic.Pointer[envLock]

// holdEnvLock makes l the lock that every Terraform child started from now on
// holds too. The returned function ends that; it does not release l.
func holdEnvLock(l *envLock) (stop func()) {
	heldEnvLock.Store(l)
	return func() { heldEnvLock.CompareAndSwap(l, nil) }
}

// currentEnvLock is the lock given to holdEnvLock, or nil.
func currentEnvLock() *envLock { return heldEnvLock.Load() }

// envLockWait is how long an operation started by a person waits for the
// environment. Whoever asks for the holder has the lock for a moment.
const envLockWait = 2 * time.Second

// beginEnvOperation takes env's lock for an operation of the terminal UI or of
// the command line and holds it for this process and its Terraform children
// until end is called.
func beginEnvOperation(root, env string) (end func(), err error) {
	surface := "cli"
	if interactiveTerminal() {
		surface = "tui"
	}
	lock, err := acquireEnvLock(root, env, envLockOwner{Surface: surface}, envLockWait)
	if err != nil {
		return nil, err
	}
	stop := holdEnvLock(lock)
	return func() {
		stop()
		lock.release()
	}, nil
}

// release gives the lock up. A child it was attached to keeps it until that
// child exits.
func (l *envLock) release() {
	if l != nil {
		_ = l.lock.Release()
	}
}

// envLockHolder reports whether env's lock is held and by whom. The owner is
// zero when a held lock has no readable owner, as in the moment between taking
// it and writing it.
func envLockHolder(root, env string) (owner envLockOwner, held bool, err error) {
	path, err := envLockPath(root, env)
	if err != nil {
		return envLockOwner{}, false, err
	}
	for range 3 {
		held, err = filelock.Held(path)
		if err != nil || !held {
			return envLockOwner{}, false, err
		}
		if owner, err = readEnvLockOwner(path); err == nil {
			return owner, true, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return envLockOwner{}, true, nil
}

func readEnvLockOwner(path string) (envLockOwner, error) {
	f, err := os.Open(path)
	if err != nil {
		return envLockOwner{}, err
	}
	defer f.Close()
	var owner envLockOwner
	err = json.NewDecoder(f).Decode(&owner)
	return owner, err
}
