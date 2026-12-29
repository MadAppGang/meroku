package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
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
	// in the environment's directory, or a meroku), or 0 when there is none or
	// it is not known.
	PID int
	// Meroku is true when meroku itself wrote the lock (holdStateLock).
	Meroku bool
	// Gone is true when the meroku that wrote the lock has ended on this
	// machine. Liveness stays lockUnknown: under its lock meroku runs Terraform
	// with -lock=false, and that Terraform can outlive it.
	Gone bool
	// Liveness says whether the holder is known to run, known to be gone, or
	// neither.
	Liveness lockLiveness
}

// Operations of the locks meroku writes itself (holdStateLock).
const (
	merokuLockOperation = "meroku terraform upgrade"
	neonLockOperation   = "meroku neon release"
)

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

// isMerokuLock reports a lock written by meroku itself.
func isMerokuLock(l stateLock) bool {
	return l.Operation == merokuLockOperation || l.Operation == neonLockOperation ||
		strings.HasPrefix(strings.TrimSpace(l.Info), "meroku pid ")
}

// merokuLockName is the command or operation behind a lock meroku wrote, and
// merokuLockNoun the word for it in a sentence.
func merokuLockName(l stateLock) string {
	if l.Operation == "" {
		return merokuLockOperation
	}
	return l.Operation
}

func merokuLockNoun(l stateLock) string {
	if merokuLockName(l) == merokuLockOperation {
		return "upgrade"
	}
	return "run"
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

// merokuLockLiveness answers whether the meroku recorded in a lock's Info
// still runs: alive when this host's process lookup reports the pid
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
// meroku wrote is judged by the process recorded in its Info,
// before any terraform process search, and is never dead: only a person can
// tell that no Terraform of that run is left. A lock Terraform wrote records no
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
		switch liveness {
		case lockAlive:
			h.ThisMachine, h.PID, h.Liveness = true, pid, lockAlive
		case lockDead:
			h.ThisMachine, h.Gone = true, true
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

// describeMerokuStateLock explains a lock held by meroku itself. It never
// offers a key to stop that meroku: an interrupt could land in the middle of
// its state write.
func describeMerokuStateLock(env string, lock stateLock, h lockHolder, since string) []string {
	if h.Liveness == lockAlive {
		return []string{
			fmt.Sprintf("🔒 %s's state is locked by %s, started at %s by %s.", env, merokuLockName(lock), since, lock.Who),
			fmt.Sprintf("That %s is still running on this machine (meroku PID %d). Let it finish; this destroy can be started again afterwards.", merokuLockNoun(lock), h.PID),
		}
	}
	return []string{"🔒 " + merokuLockUnknownText(env, lock, h)}
}

// merokuLockUnknownText is the text for a lock meroku wrote whose holder is
// gone or cannot be checked.
func merokuLockUnknownText(env string, lock stateLock, h lockHolder) string {
	if h.Gone {
		return fmt.Sprintf("%s's state is locked by %s, started %s by %s (%s). "+
			"That %s has ended without releasing the lock, but a terraform it started can still be writing the state, so the lock stays. "+
			"When no terraform of it is running any more, remove the lock with: %s",
			env, merokuLockName(lock), lock.Created, lock.Who, lock.Info, merokuLockNoun(lock), terraformForceUnlockHint(env, lock.ID))
	}
	return fmt.Sprintf("%s's state is locked by %s, started %s by %s (%s). "+
		"meroku could not check whether that %s is still running, so the lock stays. "+
		"If it has ended, remove the lock with: %s",
		env, merokuLockName(lock), lock.Created, lock.Who, lock.Info, merokuLockNoun(lock), terraformForceUnlockHint(env, lock.ID))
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

// stateLockReleaseTimeout bounds the release of a lock meroku took, which runs
// after errors, signals and a cancelled context too.
const stateLockReleaseTimeout = 15 * time.Second

// errStateLockExists is a conditional create of the lock object that found
// one already there.
var errStateLockExists = errors.New("a state lock exists")

// stateLockWriter creates the lock object at stateLockKey(e) only when none
// exists (PutObject with If-None-Match: *) and returns its ETag. An object
// already there is errStateLockExists. A variable so tests can replace it.
var stateLockWriter = func(ctx context.Context, e Env, body []byte) (string, error) {
	client, err := stateBucketClient(ctx, e)
	if err != nil {
		return "", err
	}
	out, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(e.StateBucket),
		Key:         aws.String(stateLockKey(e)),
		Body:        bytes.NewReader(body),
		ContentType: aws.String("application/json"),
		IfNoneMatch: aws.String("*"),
	})
	if err != nil {
		return "", classifyLockCreateError(err)
	}
	return aws.ToString(out.ETag), nil
}

// classifyLockCreateError maps a conditional create's refusal (412, or 409
// for a concurrent attempt) to errStateLockExists.
func classifyLockCreateError(err error) error {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "PreconditionFailed", "ConditionalRequestConflict":
			return errStateLockExists
		}
	}
	var respErr *awshttp.ResponseError
	if errors.As(err, &respErr) {
		switch respErr.HTTPStatusCode() {
		case 409, 412:
			return errStateLockExists
		}
	}
	return err
}

// stateLockDocument is the lock document meroku writes: the seven
// fields Terraform writes, in its order.
type stateLockDocument struct {
	ID        string
	Operation string
	Info      string
	Who       string
	Version   string
	Created   string
	Path      string
}

// newLockID is a random (version 4) UUID, as Terraform's lock IDs are.
func newLockID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("meroku-%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func newStateLock(operation, version, path string) stateLockDocument {
	host, _ := os.Hostname()
	exe := "meroku"
	if p, err := os.Executable(); err == nil {
		exe = filepath.Base(p)
	}
	name := os.Getenv("USER")
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	return stateLockDocument{
		ID:        newLockID(),
		Operation: operation,
		Info:      merokuLockInfo(os.Getpid(), host, exe),
		Who:       name + "@" + host,
		Version:   version,
		Created:   time.Now().UTC().Format(time.RFC3339Nano),
		Path:      path,
	}
}

// stateLockReadTimeout bounds a read of the lock object outside
// the locked sequence.
const stateLockReadTimeout = 30 * time.Second

// readStateLockBounded reads the lock object with a bounded context.
func readStateLockBounded(ctx context.Context, e Env) (stateLock, bool, error) {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stateLockReadTimeout)
	defer cancel()
	return stateLockReader(readCtx, e)
}

// removeAmbiguousStateLock handles a lock create whose answer
// leaves open whether this attempt's object was stored: an error other than
// "a lock exists", or "a lock exists" after an SDK retry of a request S3 had
// already stored. If the object at the key carries this attempt's ID, it is
// removed conditionally on the object just read. It returns the lock found
// (when it is another's), whether it was this attempt's, and a line to
// print when the lock may be left. hint is the manual removal command.
func removeAmbiguousStateLock(e Env, id string, hint func(id string) string) (found stateLock, own bool, note string) {
	found, held, err := readStateLockBounded(context.Background(), e)
	switch {
	case err != nil:
		return stateLock{}, false, fmt.Sprintf("⚠️  meroku could not check whether its lock (ID %s) was stored at s3://%s/%s: %s. If it is there, remove it with: %s",
			id, e.StateBucket, stateLockKey(e), redactSecrets(err.Error()), hint(id))
	case !held:
		return stateLock{}, false, ""
	case found.ID != id:
		return found, false, ""
	}
	releaseCtx, cancel := context.WithTimeout(context.Background(), stateLockReleaseTimeout)
	defer cancel()
	if err := stateLockRemover(releaseCtx, e, found.ETag); err != nil && !errors.Is(err, errStateLockChanged) {
		return stateLock{}, true, fmt.Sprintf("⚠️  meroku's lock (ID %s) was stored at s3://%s/%s and could not be removed: %s. Remove it with: %s",
			id, e.StateBucket, stateLockKey(e), redactSecrets(err.Error()), hint(id))
	}
	return stateLock{}, true, ""
}

// stateLockRefusedError is a state lock that meroku could not take: nothing
// was changed. With Lock.ID set, somebody else holds it.
type stateLockRefusedError struct {
	EnvName string
	Lock    stateLock
	// URL is the lock object.
	URL           string
	UnlockCommand string
	Err           error
}

func (e *stateLockRefusedError) Error() string {
	if e.Lock.ID == "" {
		return fmt.Sprintf("meroku could not lock %s's state (%s): %s. Nothing was changed.", e.EnvName, e.URL, redactSecrets(e.Err.Error()))
	}
	return fmt.Sprintf("%s's state is locked (%s, %s, %s). Nothing was changed. If that run has ended, remove the lock with: %s",
		e.EnvName, e.Lock.Who, e.Lock.Created, e.Lock.Operation, e.UnlockCommand)
}

func (e *stateLockRefusedError) Unwrap() error { return e.Err }

// stateLockLeftError is a lock of meroku's own that is still in the state
// bucket because its removal failed. Every Terraform run of the environment
// stops on it.
type stateLockLeftError struct {
	EnvName       string
	Lock          stateLock
	URL           string
	UnlockCommand string
	Err           error
}

func (e *stateLockLeftError) Error() string {
	return fmt.Sprintf("meroku could not remove its lock on %s's state (%s, ID %s): %s; remove it with: %s",
		e.EnvName, e.URL, e.Lock.ID, redactSecrets(e.Err.Error()), e.UnlockCommand)
}

func (e *stateLockLeftError) Unwrap() error { return e.Err }

// stateLockRequest is what a lock says about the run that takes it.
type stateLockRequest struct {
	EnvName   string
	Operation string
	// Version is the Terraform version that writes the state.
	Version string
	// UnlockCommand is what a person runs to remove the lock with this ID.
	UnlockCommand func(id string) string
}

// holdStateLock takes the lock that Terraform takes on e's state, only if
// there is none, and runs fn under it. Terraform commands in fn need
// -lock=false. The context of fn also ends on an interrupt or a termination
// signal, so that the lock is removed then too.
//
// The lock is removed on every way out. When that fails, left says so and out
// has the command for it. A lock that was replaced meanwhile is not meroku's
// any more and stays.
func holdStateLock(ctx context.Context, e Env, req stateLockRequest, out io.Writer, fn func(ctx context.Context) error) (left *stateLockLeftError, err error) {
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	key := stateLockKey(e)
	url := "s3://" + e.StateBucket + "/" + key
	doc := newStateLock(req.Operation, req.Version, e.StateBucket+"/"+strings.TrimSuffix(key, ".tflock"))
	body, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	etag, err := stateLockWriter(sigCtx, e, body)
	if err != nil {
		// The create may have reached S3 even though its answer was lost, and
		// an SDK retry of it then finds that object as "a lock exists": a
		// lock with this attempt's ID is this attempt's, and is removed.
		found, own, note := removeAmbiguousStateLock(e, doc.ID, req.UnlockCommand)
		if note != "" {
			fmt.Fprintln(out, note)
		}
		refused := &stateLockRefusedError{EnvName: req.EnvName, URL: url, Err: err}
		if errors.Is(err, errStateLockExists) && !own {
			refused.Lock, refused.UnlockCommand = found, req.UnlockCommand(found.ID)
		}
		return nil, refused
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), stateLockReleaseTimeout)
		defer cancel()
		removeErr := stateLockRemover(releaseCtx, e, etag)
		switch {
		case removeErr == nil:
		case errors.Is(removeErr, errStateLockChanged):
			fmt.Fprintf(out, "⚠️  meroku could not remove its lock on %s's state (%s, ID %s): the lock there is no longer the one meroku wrote; it was left in place\n",
				req.EnvName, url, doc.ID)
		default:
			left = &stateLockLeftError{EnvName: req.EnvName, URL: url, UnlockCommand: req.UnlockCommand(doc.ID), Err: removeErr,
				Lock: stateLock{ID: doc.ID, Path: doc.Path, Operation: doc.Operation, Who: doc.Who, Created: doc.Created, Info: doc.Info}}
			fmt.Fprintf(out, "⚠️  meroku could not remove its lock on %s's state (%s, ID %s): %s\n", req.EnvName, url, doc.ID, redactSecrets(removeErr.Error()))
			fmt.Fprintf(out, "   Remove it with: %s\n", left.UnlockCommand)
		}
	}()
	return nil, fn(sigCtx)
}

// withStateLock runs fn while meroku holds the lock on e's state in the name
// of operation (holdStateLock). A lock that could not be taken is a
// *stateLockRefusedError, and one that could not be removed afterwards is a
// *stateLockLeftError, joined to fn's error.
func withStateLock(ctx context.Context, e Env, operation string, out io.Writer, fn func(ctx context.Context) error) error {
	version := pinnedTerraformVersion
	dir, _ := filepath.Abs(envTerraformDir(e.Env))
	if res, ok := terraformOperationFor(ctx).held(terraformKeyFor(terraformDirKey(dir))); ok && res.Need.Version != "" {
		version = res.Need.Version
	}
	left, err := holdStateLock(ctx, e, stateLockRequest{
		EnvName:       e.Env,
		Operation:     operation,
		Version:       version,
		UnlockCommand: func(id string) string { return terraformForceUnlockHint(e.Env, id) },
	}, out, fn)
	if left != nil {
		return errors.Join(err, left)
	}
	return err
}
