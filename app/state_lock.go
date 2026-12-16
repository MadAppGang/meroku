package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A Terraform run holds a lock on the state for as long as it runs. A second
// run against the same state fails with "Error acquiring the state lock" and a
// block of lock details. Those details answer the question the operator has —
// is someone still using it — only with a look at the processes on this
// machine, so meroku takes that look.

// stateLock is the lock a failed run reported.
type stateLock struct {
	ID        string
	Path      string
	Operation string
	Who       string // user@host
	Created   string
	Info      string
	// ETag is the lock object's ETag when it was read from S3; it is not
	// part of the lock document.
	ETag string `json:"-"`
}

var lockField = regexp.MustCompile(`(?m)^\s*(?:ERROR:\s*)?(ID|Path|Operation|Who|Created|Info):[ \t]+(.+?)\s*$`)

// parseStateLock reads the lock details out of Terraform's output.
func parseStateLock(output string) (stateLock, bool) {
	if !strings.Contains(output, "Error acquiring the state lock") {
		return stateLock{}, false
	}
	var l stateLock
	for _, m := range lockField.FindAllStringSubmatch(output, -1) {
		switch m[1] {
		case "ID":
			l.ID = m[2]
		case "Path":
			l.Path = m[2]
		case "Operation":
			l.Operation = m[2]
		case "Who":
			l.Who = m[2]
		case "Created":
			l.Created = m[2]
		case "Info":
			l.Info = m[2]
		}
	}
	return l, l.ID != ""
}

// lockLiveness is whether the run holding a lock is known to be running.
// Only lockDead makes a lock stale; the zero value is lockUnknown.
type lockLiveness int

const (
	// lockUnknown: meroku could not check (another host, no process lookup,
	// a lookup that failed, an Info it cannot read, a pid under another
	// name). The lock stays.
	lockUnknown lockLiveness = iota
	// lockAlive: the holder runs on this machine.
	lockAlive
	// lockDead: the lookup ran on this machine and reported no such process.
	lockDead
)

// lockHolder is what meroku found about the run holding a lock.
type lockHolder struct {
	// ThisMachine is true when the lock was taken from this host.
	ThisMachine bool
	// PID is the process still holding the lock on this machine (a terraform
	// in the environment's directory, or a meroku upgrade), or 0 when there
	// is none or it is not known.
	PID int
	// Meroku is true when the lock was written by meroku terraform upgrade.
	Meroku bool
	// Liveness says whether the holder is known to run, known to be gone, or
	// neither.
	Liveness lockLiveness
}

// merokuLockOperation is the Operation of the lock meroku terraform upgrade
// writes.
const merokuLockOperation = "meroku terraform upgrade"

// merokuLockInfo is the Info of a lock meroku writes: the process, the host
// and the executable's base name, which is what the process lookup compares.
func merokuLockInfo(pid int, host, exe string) string {
	return fmt.Sprintf("meroku pid %d host %s exe %s", pid, host, exe)
}

// parseMerokuLockInfo reads "meroku pid <pid> host <hostname> exe <name>".
func parseMerokuLockInfo(info string) (pid int, host, exe string, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(info), "meroku pid ")
	if !found {
		return 0, "", "", false
	}
	pidText, rest, found := strings.Cut(rest, " host ")
	if !found {
		return 0, "", "", false
	}
	host, exe, found = strings.Cut(rest, " exe ")
	if !found || host == "" || exe == "" || strings.Contains(host, " ") {
		return 0, "", "", false
	}
	n, err := strconv.Atoi(pidText)
	if err != nil || n <= 0 {
		return 0, "", "", false
	}
	return n, host, exe, true
}

// isMerokuLock reports a lock written by meroku terraform upgrade.
func isMerokuLock(l stateLock) bool {
	return l.Operation == merokuLockOperation || strings.HasPrefix(strings.TrimSpace(l.Info), "meroku pid ")
}

// sameHost reports whether two host names name this one machine. They are
// compared in full, case-insensitively and without a trailing dot, and must
// be equal: a bare name and a qualified name ("build" and "build.example")
// are two hosts, because a process lookup here says nothing about a machine
// that only shares a first label with this one.
func sameHost(a, b string) bool {
	norm := func(s string) string { return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".") }
	a, b = norm(a), norm(b)
	return a != "" && a == b
}

// processCommandName runs "ps -o comm= -p <pid>" and returns what it wrote
// and its exit code. err is set only when ps could not be run at all. A
// variable so tests can replace it.
var processCommandName = func(pid int) (stdout, stderr string, exitCode int, err error) {
	cmd := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid))
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if runErr := cmd.Run(); runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			return "", "", -1, runErr
		}
		return out.String(), errOut.String(), exitErr.ExitCode(), nil
	}
	return out.String(), errOut.String(), 0, nil
}

// commNameLength is how much of a process name Linux keeps in comm.
const commNameLength = 15

func commPrefix(name string) string {
	if len(name) > commNameLength {
		return name[:commNameLength]
	}
	return name
}

// merokuLockLiveness answers whether the meroku upgrade recorded in a lock's
// Info still runs: alive when this host's process lookup reports the pid
// under the recorded executable name, dead only when the lookup succeeded
// and reported no such pid, unknown otherwise. A variable so tests can
// replace it.
var merokuLockLiveness = func(info string) (int, lockLiveness) {
	pid, host, exe, ok := parseMerokuLockInfo(info)
	if !ok {
		return 0, lockUnknown
	}
	this, _ := os.Hostname()
	if !sameHost(host, this) {
		return pid, lockUnknown
	}
	stdout, stderr, code, err := processCommandName(pid)
	if err != nil || strings.TrimSpace(stderr) != "" {
		return pid, lockUnknown
	}
	name := strings.TrimSpace(stdout)
	switch {
	case code == 1 && name == "":
		return pid, lockDead
	case code == 0 && name != "":
		if commPrefix(filepath.Base(name)) == commPrefix(filepath.Base(exe)) {
			return pid, lockAlive
		}
	}
	return pid, lockUnknown
}

// terraformProcessesIn returns the PIDs of terraform processes whose working
// directory is dir, and whether the lookup itself succeeded: pgrep ran
// (finding processes, or none with its no-match exit) and lsof answered for
// every pid it returned. A terraform running in another directory may hold
// the same state from another checkout or worktree, so that answer is not
// conclusive either. A variable so tests can replace it.
var terraformProcessesIn = func(dir string) ([]int, bool) {
	pgrep := exec.Command("pgrep", "-x", "terraform")
	var out, errOut bytes.Buffer
	pgrep.Stdout = &out
	pgrep.Stderr = &errOut
	if err := pgrep.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 &&
			strings.TrimSpace(out.String()) == "" && strings.TrimSpace(errOut.String()) == "" {
			return nil, true
		}
		return nil, false
	}
	if strings.TrimSpace(errOut.String()) != "" {
		return nil, false
	}
	want, _ := filepath.EvalSymlinks(dir)
	var pids []int
	fields := strings.Fields(out.String())
	for _, field := range fields {
		pid, err := strconv.Atoi(field)
		if err != nil {
			return nil, false
		}
		lsof := exec.Command("lsof", "-a", "-p", field, "-d", "cwd", "-Fn")
		var cwd, lsofErr bytes.Buffer
		lsof.Stdout = &cwd
		lsof.Stderr = &lsofErr
		if err := lsof.Run(); err != nil || strings.TrimSpace(lsofErr.String()) != "" {
			return nil, false
		}
		for _, line := range strings.Split(cwd.String(), "\n") {
			if p, ok := strings.CutPrefix(line, "n"); ok {
				if real, _ := filepath.EvalSymlinks(p); real == want {
					pids = append(pids, pid)
				}
			}
		}
	}
	if len(pids) == 0 && len(fields) > 0 {
		return nil, false
	}
	return pids, true
}

// findLockHolder looks for the run behind lock on this machine. A lock
// meroku's upgrade wrote is judged by the process recorded in its Info,
// before any terraform process search. A lock Terraform wrote records no
// process ID; it is alive when a terraform runs in envDir, dead when it was
// taken on this host and the search ran without error and found none, and
// unknown when the search could not answer.
func findLockHolder(lock stateLock, envDir string) lockHolder {
	h := lockHolder{}
	host, _ := os.Hostname()
	if _, who, ok := strings.Cut(lock.Who, "@"); ok {
		h.ThisMachine = sameHost(who, host)
	}
	if isMerokuLock(lock) {
		h.Meroku = true
		pid, liveness := merokuLockLiveness(lock.Info)
		h.Liveness = liveness
		if liveness == lockAlive {
			h.ThisMachine = true
			h.PID = pid
		}
		if liveness == lockDead {
			h.ThisMachine = true
		}
		return h
	}
	if !h.ThisMachine {
		return h
	}
	pids, ok := terraformProcessesIn(envDir)
	switch {
	case !ok:
		h.Liveness = lockUnknown
	case len(pids) > 0:
		h.PID = pids[0]
		h.Liveness = lockAlive
	default:
		h.Liveness = lockDead
	}
	return h
}

// describeStateLock explains the lock in the operator's terms and names the
// way out.
func describeStateLock(env string, lock stateLock, h lockHolder) []string {
	what := strings.TrimPrefix(strings.ToLower(lock.Operation), "operationtype")
	if what == "" {
		what = "run"
	}
	since := lock.Created
	if t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", lock.Created); err == nil {
		since = fmt.Sprintf("%s (%s ago)", t.Local().Format("15:04"), time.Since(t).Round(time.Minute))
	}
	if h.Meroku {
		return describeMerokuStateLock(env, lock, h, since)
	}
	lines := []string{fmt.Sprintf("🔒 %s's state is locked by a terraform %s started at %s by %s.", env, what, since, lock.Who)}
	switch {
	case h.Liveness == lockAlive && h.PID != 0:
		lines = append(lines,
			fmt.Sprintf("That %s is still running on this machine (terraform PID %d), probably in another meroku window.", what, h.PID),
			"Nothing is wrong with the state. Let that run finish, or press [k] to stop it: terraform",
			"cancels cleanly, releases the lock, and this destroy starts again.")
	case h.ThisMachine && h.Liveness == lockDead:
		lines = append(lines,
			fmt.Sprintf("No terraform is running in env/%s on this machine any more: that run ended without", env),
			"releasing the lock (a closed terminal or a crash). Press [u] to release it; this destroy then starts again.")
	case h.ThisMachine:
		lines = append(lines,
			"meroku could not check whether that run has ended (the search for terraform processes failed),",
			"so the lock stays. If that run has finished or died, release it with:",
			"  "+terraformForceUnlockHint(env, lock.ID))
	default:
		lines = append(lines,
			"It was taken on another machine. If that run has finished or died, release it with:",
			"  "+terraformForceUnlockHint(env, lock.ID))
	}
	return lines
}

// stopLockHolder interrupts the terraform holding the lock and waits for it to
// exit. Terraform treats the first interrupt as "cancel cleanly": it stops
// starting new operations, waits for those in flight, writes the state and
// releases the lock.
func stopLockHolder(pid int, timeout time.Duration) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("finding terraform (PID %d): %w", pid, err)
	}
	if err := proc.Signal(os.Interrupt); err != nil {
		return fmt.Errorf("stopping terraform (PID %d): %w", pid, err)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := proc.Signal(syscall.Signal(0)); err != nil {
			return nil
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("terraform (PID %d) is still finishing after %s; try again shortly", pid, timeout)
}

// describeMerokuStateLock explains a lock held by meroku terraform upgrade.
// It never offers a key to stop the upgrade: an interrupt could land in the
// middle of its state push.
func describeMerokuStateLock(env string, lock stateLock, h lockHolder, since string) []string {
	switch h.Liveness {
	case lockAlive:
		return []string{
			fmt.Sprintf("🔒 %s's state is locked by meroku terraform upgrade, started at %s by %s.", env, since, lock.Who),
			fmt.Sprintf("That upgrade is still running on this machine (meroku PID %d). Let it finish; this destroy can be started again afterwards.", h.PID),
		}
	case lockDead:
		return []string{
			fmt.Sprintf("🔒 %s's state is locked by meroku terraform upgrade, started at %s by %s.", env, since, lock.Who),
			"That upgrade is no longer running on this machine: it ended without releasing the lock.",
			"Press [u] to release it; this destroy then starts again.",
		}
	}
	return []string{"🔒 " + merokuLockUnknownText(env, lock)}
}

// merokuLockUnknownText is the text for a meroku upgrade lock whose holder
// cannot be checked.
func merokuLockUnknownText(env string, lock stateLock) string {
	return fmt.Sprintf("%s's state is locked by meroku terraform upgrade, started %s by %s (%s). "+
		"meroku could not check whether that upgrade is still running, so the lock stays. "+
		"If it has ended, remove the lock with: %s",
		env, lock.Created, lock.Who, lock.Info, terraformForceUnlockHint(env, lock.ID))
}

// terraformForceUnlockHint is the manual command that removes a lock: the
// environment's directory and the Terraform binary this operation resolved
// for it, or a bare terraform when nothing is resolved.
func terraformForceUnlockHint(env, id string) string {
	dir, _ := filepath.Abs(envTerraformDir(env))
	if res, ok := terraformOperationFor(context.Background()).held(terraformKeyFor(terraformDirKey(dir))); ok && res.Install.Binary.Path != "" {
		if res.EnvDir == "" {
			res.EnvDir = dir
		}
		return terraformHintCommand(res, "force-unlock", id)
	}
	return terraformShellCommand(dir, nil, "terraform", "force-unlock", id)
}

// terraformLockChangedError is a lock release that found another lock than
// the one shown: nothing was removed.
type terraformLockChangedError struct {
	EnvName string
	Shown   string // the lock ID the screen showed
	Found   string // the lock ID found at the key
	Lock    stateLock
}

func (e *terraformLockChangedError) Error() string {
	return fmt.Sprintf("The lock on %s's state changed while you were looking at it; nothing was removed.", e.EnvName)
}

// releaseStaleLock removes the lock object at stateLockKey(e) in e's state
// bucket, only while it is still the lock the screen showed (ID id, the
// state's Path), its holder is confirmed gone, and its ETag is the one just
// read. It starts no process. A lock already gone is success; another lock
// is *terraformLockChangedError.
func releaseStaleLock(ctx context.Context, e Env, envDir, id string) error {
	if err := checkTerraformWorkspace(envDir); err != nil {
		return err
	}
	name := e.Env
	if name == "" {
		name = filepath.Base(envDir)
	}
	lock, held, err := stateLockReader(ctx, e)
	if err != nil {
		return err
	}
	if !held {
		return nil
	}
	wantPath := e.StateBucket + "/" + strings.TrimSuffix(stateLockKey(e), ".tflock")
	if lock.ID != id || lock.Path != wantPath {
		return &terraformLockChangedError{EnvName: name, Shown: id, Found: lock.ID, Lock: lock}
	}
	if h := findLockHolder(lock, envDir); h.Liveness != lockDead {
		return fmt.Errorf("meroku could not confirm that the run holding %s's state lock has ended; nothing was removed", name)
	}
	err = stateLockRemover(ctx, e, lock.ETag)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errStateLockChanged) {
		return fmt.Errorf("releasing the state lock %s: %w", id, err)
	}
	again, held, readErr := stateLockReader(ctx, e)
	if readErr == nil && !held {
		return nil
	}
	if readErr != nil {
		return fmt.Errorf("the lock on %s's state was replaced while meroku released it, and it could not be read again; nothing was removed: %w", name, readErr)
	}
	return &terraformLockChangedError{EnvName: name, Shown: id, Found: again.ID, Lock: again}
}
