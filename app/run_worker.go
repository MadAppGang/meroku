package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"madappgang.com/meroku/filelock"
	"madappgang.com/meroku/yamledit"
)

// The worker process of a run: meroku __run <run id>, started by
// runStore.start in the project root.
//
// It uses the process-wide state the deploy code needs (AWS variables, the
// selected environment), which is why every run has a process of its own. Its
// file descriptors 1 and 2 are the null device: what the code prints goes
// through os.Stdout and os.Stderr, which the worker replaces, and is masked
// before it reaches worker.log.

const (
	runCommand = "__run"

	runProgressInterval = 500 * time.Millisecond
	runCancelInterval   = time.Second
	// runLogWait bounds the wait for the end of the output: a process that the
	// run left behind can hold it open.
	runLogWait = 2 * time.Second
)

// runJob does the work of a run in its worker process. The context ends when
// the run is cancelled.
//
// A nil error is a run that succeeded, also when it was cancelled too late. An
// error after a cancel request gives a cancelled run, unless the state could
// not be saved. A *toolError keeps its code; any other error is internal.
type runJob func(ctx context.Context, r *runHandle) error

// runJobs are the jobs by kind of run.
var runJobs = map[runKind]runJob{}

// errRunCancelled is the cause of a context that a cancel request ended.
var errRunCancelled = errors.New("the run was cancelled")

// launchWorker starts the worker of run id. It is not tied to this process:
// it has its own session and nothing of this process but the environment.
func launchWorker(root, id string) (<-chan struct{}, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, runCommand, id)
	cmd.Dir = root
	cmd.Env = append(childEnv(), "PWD="+root)
	if neonUserKey != "" {
		cmd.Env = append(cmd.Env, neonAPIKeyEnvName+"="+neonUserKey)
	}
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_ = cmd.Wait() // or it stays a zombie
	}()
	return exited, nil
}

// handleRunCommand is meroku __run. It returns the exit code.
func handleRunCommand(args []string) int {
	// Terraform's debug log can hold secrets, and TF_LOG_PATH puts it outside
	// the run directory.
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(strings.ToUpper(name), "TF_LOG") {
			_ = os.Unsetenv(name)
		}
	}
	root, err := os.Getwd()
	if err != nil {
		return 1
	}
	if len(args) != 1 {
		return 2
	}
	return runWorker(newRunStore(root), args[0])
}

// runHandle is a run inside its worker. Its methods can be called from any
// goroutine.
type runHandle struct {
	store *runStore
	dir   string
	mask  *textMask
	lock  *envLock
	log   *runLog

	ctx    context.Context
	cancel context.CancelCauseFunc

	mu      sync.Mutex
	record  runRecord
	savedAt time.Time
	unsaved bool // the record is newer than the file
	settled bool
	ended   bool // the final record is written
}

var errRunEnded = errors.New("the run has ended")

// runWorker does run id and returns the exit code of the process.
//
// A run that is not waiting for a worker is left alone, so an id that is
// started twice does nothing the second time.
func runWorker(store *runStore, id string) int {
	dir, err := store.dir(id)
	if err != nil {
		return 2
	}
	if _, err := store.read(id); err != nil {
		return 1
	}
	alive, err := filelock.Acquire(filepath.Join(dir, runWorkerLockFile), runLockWait)
	if err != nil {
		return 1
	}
	code := runLocked(store, id, dir)
	// Not deferred: a panic runs the deferred calls before the runtime writes
	// its text, and a free lock tells readers that the text is complete.
	alive.Release()
	return code
}

// runLocked is runWorker for the holder of worker.lock.
func runLocked(store *runStore, id, dir string) int {
	// Read again and only now compared with the clock: see runStore.status.
	rec, err := store.read(id)
	if err != nil {
		return 1
	}
	if rec.Status != runStarting || store.now().Sub(rec.StartedAt) >= runStartGrace {
		return 0
	}

	h := &runHandle{store: store, dir: dir, record: rec, mask: newTextMask(nil)}
	h.ctx, h.cancel = context.WithCancelCause(withProfileIdentity(context.Background()))
	// Before the record says running: from then on a signal is a cancel request.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	signal.Ignore(syscall.SIGHUP)
	if rec.Format != runFormat || rec.Version != store.version {
		return h.finish(serverOutdatedError())
	}
	h.lock, err = acquireEnvLock(store.root, rec.Env,
		envLockOwner{RunID: id, Surface: "mcp", StartedAt: rec.StartedAt}, runLockWait)
	if err != nil {
		var busy *envLockedError
		if errors.As(err, &busy) {
			err = operationRunningError(busy)
		}
		return h.finish(err)
	}
	// Terraform children hold the lock as well.
	defer holdEnvLock(h.lock)()
	// The holder before this one may have given the run up.
	if rec, err = store.read(id); err != nil || rec.Status != runStarting {
		h.lock.release()
		return 0
	}
	// Without the file a crash is reported as interrupted.
	_ = captureCrash(dir)
	if err := h.update(func(r *runRecord) { r.Status, r.PID = runRunning, os.Getpid() }); err != nil {
		return h.finish(err)
	}
	return h.finish(h.work(signals))
}

// work prepares the process and runs the job.
func (h *runHandle) work(signals <-chan os.Signal) error {
	cleanErr := h.store.clean(h.record.Env, h.record.ID)
	if err := h.useEnvironment(); err != nil {
		return err
	}
	var err error
	if h.log, err = openRunLog(h.dir, h.mask); err != nil {
		return fmt.Errorf("opening the log of the run: %w", err)
	}
	h.log.capture()
	if cleanErr != nil {
		fmt.Printf("Cleaning up earlier runs: %v\n", cleanErr)
	}

	go h.watch(signals)

	job := runJobs[h.record.Kind]
	if job == nil {
		return fmt.Errorf("no job for a run of kind %q", h.record.Kind)
	}
	registerCustomHelpers()
	return job(h.ctx, h)
}

// useEnvironment loads the secrets of the environment's YAML into the mask and
// makes the environment the one this process works on. It comes before
// anything that could print a value. Its own errors do not quote the file.
func (h *runHandle) useEnvironment() error {
	for _, name := range awsEnvStaticKeys {
		registerSecret(os.Getenv(name))
	}
	env := h.record.Env
	f, err := readProjectEnvFile(h.store.root, env)
	if errors.Is(err, fs.ErrNotExist) {
		return &toolError{Code: codeEnvNotFound, Message: fmt.Sprintf("there is no environment %q in this project", env), NextStep: "Call env_list."}
	}
	if err != nil {
		return err
	}
	if err := h.maskEnvFile(f.Data); err != nil {
		return err
	}
	data, err := loadEnvMapFromBytes(f.Data, env)
	if err != nil {
		return envFileError(env, f.Data)
	}

	selectedEnvironment = env
	selectedAWSProfile, selectedAWSRegion = scalarText(data["aws_profile"]), scalarText(data["region"])
	id := terraformAWSIdentityFor(Env{AWSProfile: selectedAWSProfile, Region: selectedAWSRegion})
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); id.yieldsToProfile(name) {
			_ = os.Unsetenv(name)
		}
	}
	for _, kv := range id.childEnv() {
		name, value, _ := strings.Cut(kv, "=")
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}
	return nil
}

// maskEnvFile makes the run mask the secrets in the text of its environment's
// YAML. The text the run started with is known already.
func (h *runHandle) maskEnvFile(text []byte) error {
	secrets, keep, err := envFileSecrets(text, h.record.Env)
	if err != nil {
		return envFileError(h.record.Env, text)
	}
	h.mask.add(secrets, keep...)
	return nil
}

// envFileError says why an env YAML cannot be read, without quoting it: its
// secrets are not known.
func envFileError(env string, text []byte) error {
	data, err := yamledit.Decode(text)
	var ambiguous *yamledit.AmbiguousError
	switch {
	case errors.As(err, &ambiguous):
		return &toolError{Code: codeYAMLAmbiguous, Message: fmt.Sprintf("%s.yaml is ambiguous at line %d", env, ambiguous.Line),
			Details: map[string]interface{}{"line": ambiguous.Line}, NextStep: "A person has to correct the file."}
	case err == nil && detectSchemaVersion(data) > CurrentSchemaVersion:
		return &toolError{Code: codeSchemaTooNew, Message: checkSchemaNotNewer(env+".yaml", detectSchemaVersion(data)).Error(),
			NextStep: "A person has to upgrade meroku and restart the MCP server."}
	}
	return &toolError{Code: codeValidationFailed, Message: fmt.Sprintf("%s.yaml cannot be read as an environment", env),
		NextStep: fmt.Sprintf("A person can see the reason with: meroku generate %s", env)}
}

// watch ends the context on a cancel request or a signal, and saves progress
// that came too fast to be saved at once.
func (h *runHandle) watch(signals <-chan os.Signal) {
	tick := time.NewTicker(runCancelInterval)
	defer tick.Stop()
	for {
		select {
		case <-signals:
			h.stop()
		case <-tick.C:
			if h.cancelRequested() {
				h.stop()
			}
			h.mu.Lock()
			if h.unsaved && !h.ended {
				_ = h.saveLocked()
			}
			h.mu.Unlock()
		}
	}
}

func (h *runHandle) cancelRequested() bool { return runFileExists(h.dir, runCancelFile) }

// stop ends the context, unless the outcome is settled.
func (h *runHandle) stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.settled {
		h.cancel(errRunCancelled)
	}
}

// settle says that the outcome is decided: a cancel request from now on comes
// too late and changes nothing. A job calls it once its last Terraform has
// ended. What a job still does after a cancelled Terraform needs a context of
// its own, such as context.WithoutCancel gives.
func (h *runHandle) settle() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.settled = true
}

// checkCancel returns errRunCancelled when the run was asked to stop.
func (h *runHandle) checkCancel() error {
	if h.cancelRequested() {
		h.stop()
	}
	if h.ctx.Err() != nil {
		return errRunCancelled
	}
	return nil
}

// info returns the record as it is now.
func (h *runHandle) info() runRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.record
}

// update changes the record and saves it. Free text does not belong in it.
func (h *runHandle) update(change func(*runRecord)) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ended {
		return errRunEnded
	}
	change(&h.record)
	return h.saveLocked()
}

func (h *runHandle) saveLocked() error {
	if err := h.store.write(h.record); err != nil {
		return err
	}
	h.savedAt, h.unsaved = time.Now(), false
	return nil
}

// phase names what the run does now.
func (h *runHandle) phase(name string) error {
	if err := h.update(func(r *runRecord) { r.Phase, r.Progress = name, runProgress{} }); err != nil {
		return err
	}
	return h.event(runEvent{Type: runEventPhase, Phase: name})
}

// progress says how far the run is. current is an address or empty. Calls that
// follow each other quickly are saved together.
func (h *runHandle) progress(done, total int, current string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ended {
		return errRunEnded
	}
	h.record.Progress = runProgress{Done: done, Total: total, Current: h.mask.address(current)}
	if time.Since(h.savedAt) < runProgressInterval {
		h.unsaved = true
		return nil
	}
	return h.saveLocked()
}

// event appends one line to events.jsonl. The time is set here.
func (h *runHandle) event(e runEvent) error {
	e.Time = h.store.now().UTC()
	e.Address = h.mask.address(e.Address)
	e.Message = h.mask.text(stripAnsiEscapeCodes(e.Message))
	if e.Diagnostic != nil {
		d := *e.Diagnostic
		d.Address, d.Summary, d.Detail = h.mask.address(d.Address), h.mask.text(d.Summary), h.mask.text(d.Detail)
		e.Diagnostic = &d
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	f, err := os.OpenFile(filepath.Join(h.dir, runEventsFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

// planFile is where a plan run saves its Terraform plan.
func (h *runHandle) planFile() string { return filepath.Join(h.dir, runPlanFile) }

// saveSummary stores the complete summary of a plan and returns the new
// plan_id. The caller has masked the values in it, with textMask.plan for
// those of a Terraform plan: only it knows which text is an address.
func (h *runHandle) saveSummary(v interface{}) (planID string, err error) {
	data, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	doc := runSummary{PlanID: newPlanID(), Summary: data}
	return doc.PlanID, writeRunJSON(h.dir, runSummaryFile, doc)
}

// saveInputs stores what a plan was made from: paths and checksums.
func (h *runHandle) saveInputs(v interface{}) error {
	return writeRunJSON(h.dir, runInputsFile, v)
}

// terraform returns the options every Terraform child of a run needs. The
// child writes to raw files, so it can finish without this process, is not
// started after a cancel request, and is ended by an interrupt.
func (h *runHandle) terraform() tfChildOptions {
	return tfChildOptions{RawDir: h.dir, Interrupt: true, Start: func(cmd *exec.Cmd) error {
		if err := h.checkCancel(); err != nil {
			return err
		}
		if slices.Contains(cmd.Args, "-out="+h.planFile()) {
			// Terraform keeps the mode of a file that is there, and would
			// create one that everybody can read.
			if err := writePrivateFile(h.planFile(), nil); err != nil {
				return err
			}
		}
		return startRunChild(cmd)
	}}
}

// startRunChild starts a Terraform child of a run.
var startRunChild = (*exec.Cmd).Start

// say prints what Terraform wrote. It takes the whole output at once: a quoted
// credential, or a secret with line breaks, can go over several lines.
func (h *runHandle) say(lines []string) {
	if len(lines) > 0 {
		fmt.Println(h.mask.text(withoutCredentials(stripAnsiEscapeCodes(strings.Join(lines, "\n")))))
	}
}

// consume uses up the plan the run applies. It is called right before the
// first change, after every check that can refuse the plan. Exactly one run
// can consume a plan.
func (h *runHandle) consume() error {
	if err := h.checkCancel(); err != nil {
		return err
	}
	rec := h.info()
	planDir, err := h.store.dir(rec.AppliesRun)
	if err != nil {
		return planNotFound()
	}
	plan, err := h.store.read(rec.AppliesRun)
	if err != nil || plan.Env != rec.Env {
		return planNotFound()
	}
	if err := h.store.checkPlanUsable(plan, rec.Destroy); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(planDir, runConsumedFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return planUsedError(planDir)
	}
	if err != nil {
		return fmt.Errorf("claiming the plan: %w", err)
	}
	_, err = f.WriteString(rec.ID + "\n")
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("claiming the plan: %w", errors.Join(err, removeFile(f.Name())))
	}
	return h.update(func(r *runRecord) { r.Claimed = true })
}

// finish records how the run ended, deletes its secret-bearing files, gives
// the lock up and returns the exit code.
func (h *runHandle) finish(result error) int {
	h.settle()
	if h.log != nil {
		h.log.close()
	}
	rec := h.info()
	rec.Status, rec.Error = h.outcome(result)
	rec.EndedAt = h.store.now().UTC()
	if rec.Kind == runPlan && rec.Status == runSucceeded {
		rec.ExpiresAt = rec.EndedAt.Add(planLifetime)
	}

	var problems []error
	// Without the environment's lock nothing was started.
	if h.lock != nil {
		problems = append(problems, h.store.dropSecretFiles(rec))
	}
	h.mu.Lock()
	h.record, h.ended = rec, true
	problems = append(problems, h.saveLocked())
	h.mu.Unlock()
	problems = append(problems, endCrashCapture(h.dir))
	// Readers take a free lock for a dead worker, so the record comes first.
	h.lock.release()
	if errors.Join(problems...) != nil {
		return 1
	}
	return 0
}

func (h *runHandle) outcome(result error) (runStatus, *toolError) {
	if result == nil {
		return runSucceeded, nil
	}
	var known *toolError
	isKnown := errors.As(result, &known)
	cancelled := h.ctx.Err() != nil || errors.Is(result, errRunCancelled)
	if cancelled && !(isKnown && known.Code == codeStateNotSaved) {
		return runCancelled, nil
	}
	if !isKnown {
		known = &toolError{Code: codeInternal, Message: result.Error()}
	}
	return runFailed, h.mask.toolError(known)
}

// dropSecretFiles deletes what a run that has ended does not need any more:
// Terraform's raw output, a plan that nobody can deploy, and the plan that the
// run used up.
func (s *runStore) dropSecretFiles(rec runRecord) error {
	dir, err := s.dir(rec.ID)
	if err != nil {
		return err
	}
	problems := []error{removeRawFiles(dir)}
	if rec.Status != runSucceeded || rec.Kind != runPlan {
		problems = append(problems, removeFile(filepath.Join(dir, runPlanFile)))
	}
	if rec.AppliesRun != "" {
		if planDir, err := s.dir(rec.AppliesRun); err == nil && runFileExists(planDir, runConsumedFile) {
			problems = append(problems, removeFile(filepath.Join(planDir, runPlanFile)))
		}
	}
	return errors.Join(problems...)
}

// runLog is worker.log and the pipe that feeds it.
type runLog struct {
	pipe *os.File // what os.Stdout and os.Stderr become
	file *os.File
	done chan struct{}
}

func openRunLog(dir string, mask *textMask) (*runLog, error) {
	file, err := os.OpenFile(filepath.Join(dir, runLogFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		file.Close()
		return nil, err
	}
	l := &runLog{pipe: w, file: file, done: make(chan struct{})}
	go func() {
		defer close(l.done)
		defer r.Close()
		out := &maskingWriter{mask: mask, to: file}
		if _, err := io.Copy(out, r); err != nil {
			// A full disk must not stop the run: whoever prints would wait for
			// a reader.
			_, _ = io.Copy(io.Discard, r)
		}
		_ = out.flush()
	}()
	return l, nil
}

// capture sends everything this process prints to the log.
func (l *runLog) capture() {
	os.Stdout, os.Stderr = l.pipe, l.pipe
	log.SetOutput(l.pipe)
	terraformLazyOutput = l.pipe
}

func (l *runLog) close() {
	l.pipe.Close()
	select {
	case <-l.done:
	case <-time.After(runLogWait):
	}
	l.file.Close()
}

// A panic in any goroutine ends a Go process, and only code of that goroutine
// could catch it: not possible for those the AWS SDK starts. So the runtime
// writes the text of a crash to a file, and whoever finds the worker dead takes
// the place in the code from it. The text itself can quote a secret: it is
// never returned or copied, and is deleted once the record says how the run
// ended.

// captureCrash makes the runtime write a crash of this process to crash.raw.
func captureCrash(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, runCrashFile), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close() // the runtime keeps a copy
	return debug.SetCrashOutput(f, debug.CrashOptions{})
}

func endCrashCapture(dir string) error {
	// Windows does not delete a file that is open.
	return errors.Join(debug.SetCrashOutput(nil, debug.CrashOptions{}), removeFile(filepath.Join(dir, runCrashFile)))
}

// crashError is the error of a dead worker that crashed. It is nil when the
// worker left no crash text, as after a kill.
func crashError(dir string) *toolError {
	f, err := os.Open(filepath.Join(dir, runCrashFile))
	if err != nil {
		return nil
	}
	defer f.Close()
	place, crashed := readCrash(f)
	if !crashed {
		return nil
	}
	e := &toolError{Code: codeInternal, Message: "meroku stopped unexpectedly", NextStep: "Call plan, which shows what is left to do."}
	if place != "" {
		e.Message += " at " + place
	}
	return e
}

var (
	reCrashOwnFrame = regexp.MustCompile(`^(created by )?(main\.|madappgang\.com/meroku[./])`)
	reCrashPlace    = regexp.MustCompile(`^\t(\S.*\.go:[0-9]+)`)
)

// readCrash reads the crash text of a Go process to its end. place is the file
// and line of the first frame of meroku's own code in the goroutine that
// crashed, which comes first.
//
// A frame is a line with the function and a line with the place. The runtime
// indents every further line of a panic value, so none can pass for a frame.
func readCrash(r io.Reader) (place string, crashed bool) {
	in := bufio.NewReader(r)
	goroutines, own := 0, false
	for {
		line, err := in.ReadString('\n')
		crashed = crashed || line != ""
		if strings.HasPrefix(line, "goroutine ") {
			goroutines++
		}
		if found := reCrashPlace.FindStringSubmatch(line); found != nil && own && goroutines == 1 && place == "" {
			place = filepath.Base(filepath.ToSlash(found[1]))
		}
		own = reCrashOwnFrame.MatchString(line)
		if err != nil {
			return place, crashed
		}
	}
}
