package main

// tf_run.go runs terraform init, plan, show, apply and destroy as child
// processes and hands their output to callbacks. Nothing here prints, prompts
// or knows whether a screen is watching.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	// tfRunOutputLines is how many of the last output lines a run keeps.
	tfRunOutputLines = 100
	// tfPipeWait bounds the wait for the output of a run that was killed: a
	// process it left behind can hold the pipe open.
	tfPipeWait = 5 * time.Second

	tfStdoutRawFile = "tf.stdout.raw"
	tfStderrRawFile = "tf.stderr.raw"
	rawTailInterval = 100 * time.Millisecond

	defaultPlanFile = "tfplan"
)

// tfLine is one line a Terraform child wrote, without its line ending.
type tfLine struct {
	Text   string
	Stderr bool
}

// tfRun is what a Terraform child did.
type tfRun struct {
	// ExitCode is -1 when the child did not start or was killed by a signal.
	ExitCode int
	// Output is the end of stdout and stderr, as lines in order of arrival. It
	// and Stderr stop where Terraform quotes credentials.
	Output []string
	// Stderr is the end of stderr, as written.
	Stderr string
	// Errors are the error diagnostics of a -json stream.
	Errors []DiagnosticInfo
}

// tfChildOptions are the options every kind of run has. The zero value gives a
// child that writes to a pipe and is killed when the context ends.
type tfChildOptions struct {
	// Env is added to the child's environment, after everything else.
	Env []string
	// RawDir makes the child write to tf.stdout.raw and tf.stderr.raw in that
	// directory instead of a pipe, so it can finish without this process. The
	// files are appended to, hold whatever Terraform prints, and stay: the
	// caller deletes them.
	RawDir string
	// Interrupt ends the child with an interrupt when the context ends, which
	// Terraform answers by finishing what it is doing and releasing the state
	// lock. Where a process cannot be interrupted it is killed.
	Interrupt bool
	// Start starts the child in place of cmd.Start. An error means it did not
	// start.
	Start func(cmd *exec.Cmd) error
}

// planOptions shape one terraform plan.
type planOptions struct {
	Dir      string
	PlanFile string // defaults to tfplan
	Targets  []string
	Destroy  bool
	// NoRefresh plans against the state as it is.
	NoRefresh bool
	// JSON prints Terraform's machine-readable stream instead of text.
	JSON bool
	tfChildOptions
}

func (o planOptions) args() []string {
	args := []string{"plan"}
	if o.JSON {
		args = append(args, "-json", "-input=false")
	} else {
		args = append(args, "-no-color")
	}
	args = append(args, "-out="+planFileOrDefault(o.PlanFile))
	if o.Destroy {
		args = append(args, "-destroy")
	}
	if o.NoRefresh {
		args = append(args, "-refresh=false")
	}
	for _, t := range o.Targets {
		args = append(args, "-target="+t)
	}
	return args
}

func planFileOrDefault(name string) string {
	if name == "" {
		return defaultPlanFile
	}
	return name
}

// runPlanProcess runs terraform plan and saves the plan. The error is nil only
// when Terraform exited with 0; a run that failed gives an *exec.ExitError.
func runPlanProcess(ctx context.Context, o planOptions, onLine func(tfLine)) (tfRun, error) {
	if !o.JSON {
		return runTerraformChild(ctx, tfConfig, o.Dir, o.args(), o.tfChildOptions, onLine)
	}
	var found []DiagnosticInfo
	run, err := runTerraformChild(ctx, tfConfig, o.Dir, o.args(), o.tfChildOptions, func(l tfLine) {
		if !l.Stderr {
			found = appendErrorDiagnostic(found, decodeTerraformEvent(l.Text))
		}
		if onLine != nil {
			onLine(l)
		}
	})
	run.Errors = found
	return run, err
}

// showPlanJSON is terraform show -json of a saved plan. It holds every value
// of the plan, sensitive ones included.
func showPlanJSON(ctx context.Context, dir, planFile string) ([]byte, error) {
	cmd, err := newTerraformCmd(ctx, tfState, dir, "show", "-json", planFileOrDefault(planFile))
	if err != nil {
		return nil, fmt.Errorf("reading the plan %s: %w", planFileOrDefault(planFile), err)
	}
	data, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(withoutCredentials(stripAnsiEscapeCodes(string(exit.Stderr)))))
		}
		return nil, fmt.Errorf("reading the plan %s: %w", planFileOrDefault(planFile), err)
	}
	return data, nil
}

// readPlan reads a saved plan. Sensitive values are masked, and the parts that
// hold values outside the changes (variables, planned values) are left out.
func readPlan(ctx context.Context, dir, planFile string) (TerraformPlanVisual, error) {
	data, err := showPlanJSON(ctx, dir, planFile)
	if err != nil {
		return TerraformPlanVisual{}, err
	}
	return decodePlan(data, planFileOrDefault(planFile))
}

// decodePlan is readPlan for the output of terraform show -json. name is for
// errors.
func decodePlan(data []byte, name string) (TerraformPlanVisual, error) {
	var plan TerraformPlanVisual
	if err := json.Unmarshal(data, &plan); err != nil {
		return TerraformPlanVisual{}, fmt.Errorf("parsing the plan %s: %w", name, err)
	}
	plan.Variables = nil
	plan.PlannedValues.RootModule.Resources = nil
	for _, changes := range [][]ResourceChange{plan.ResourceChanges, plan.ResourceDrift} {
		for i := range changes {
			// Two masked values look equal, so the comparison comes first.
			changes[i].Change.Changed = changedAttributes(changes[i])
			changes[i].Change.Containers = containersOf(changes[i])
			maskPlanSensitive(&changes[i])
		}
	}
	return plan, nil
}

// applyOptions shape one terraform apply.
type applyOptions struct {
	Dir      string
	PlanFile string // defaults to tfplan
	// Replace are addresses to replace. Terraform then makes a new plan, so
	// PlanFile is not used.
	Replace []string
	// OnStarted is called once the child runs.
	OnStarted func()
	// OnRawLine gets each line of stdout before it is decoded.
	OnRawLine func(string)
	tfChildOptions
}

func (o applyOptions) args() []string {
	args := []string{"apply", "-json", "-auto-approve"}
	for _, address := range o.Replace {
		args = append(args, "-replace="+address)
	}
	if len(o.Replace) == 0 {
		args = append(args, planFileOrDefault(o.PlanFile))
	}
	return args
}

// tfEventText is the Type of a line of an apply that was not JSON. Terraform
// has no event of that name.
const tfEventText = "text"

func decodeTerraformEvent(line string) TerraformJSONMessage {
	var msg TerraformJSONMessage
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return TerraformJSONMessage{Type: tfEventText, Level: "info", Message: line}
	}
	return msg
}

func appendErrorDiagnostic(list []DiagnosticInfo, msg TerraformJSONMessage) []DiagnosticInfo {
	if msg.Type == "diagnostic" && msg.Diagnostic != nil && msg.Diagnostic.Severity == "error" {
		list = append(list, *msg.Diagnostic)
	}
	return list
}

// runApplyProcess runs terraform apply and calls onEvent for every line of its
// stream. gate, when given, decides whether the child may still start and
// learns when it has ended. The error is nil only when Terraform exited with 0.
//
// An apply is never killed here: when ctx ends it gets one interrupt.
func runApplyProcess(ctx context.Context, o applyOptions, gate *applyRunGate, onEvent func(TerraformJSONMessage)) (tfRun, error) {
	child := o.tfChildOptions
	start := child.Start
	if start == nil {
		start = (*exec.Cmd).Start
	}
	if gate != nil {
		start = gate.start
	}
	var started *exec.Cmd
	child.Start = func(cmd *exec.Cmd) error {
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
		cmd.WaitDelay = 0
		if err := start(cmd); err != nil {
			return err
		}
		started = cmd
		if o.OnStarted != nil {
			o.OnStarted()
		}
		return nil
	}

	var found []DiagnosticInfo
	run, err := runTerraformChild(ctx, tfConfig, o.Dir, o.args(), child, func(l tfLine) {
		if l.Stderr {
			return
		}
		if o.OnRawLine != nil {
			o.OnRawLine(l.Text)
		}
		msg := decodeTerraformEvent(l.Text)
		found = appendErrorDiagnostic(found, msg)
		if onEvent != nil {
			onEvent(msg)
		}
	})
	run.Errors = found
	if gate != nil && started != nil {
		gate.reaped(started)
	}
	return run, err
}

// initOptions shape one terraform init.
type initOptions struct {
	Flags []string
	tfChildOptions
}

// runInitProcess runs terraform init in dir.
func runInitProcess(ctx context.Context, dir string, o initOptions, onLine func(tfLine)) (tfRun, error) {
	return runTerraformChild(ctx, tfState, dir, append([]string{"init"}, o.Flags...), o.tfChildOptions, onLine)
}

// runDestroyProcess destroys everything in dir's state without a saved plan.
// It does not refresh: reading an object that is already gone would stop it.
// The error is nil only when Terraform exited with 0.
func runDestroyProcess(ctx context.Context, dir string, o tfChildOptions, onLine func(tfLine)) (tfRun, error) {
	return runTerraformChild(ctx, tfConfig, dir, []string{"destroy", "-auto-approve", "-no-color", "-refresh=false"}, o, onLine)
}

// runTerraformChild runs one command to its end. onLine is called for one line
// at a time, and never after the return.
func runTerraformChild(ctx context.Context, purpose tfPurpose, dir string, args []string, o tfChildOptions, onLine func(tfLine)) (tfRun, error) {
	run := tfRun{ExitCode: -1}
	cmd, err := newTerraformCmd(ctx, purpose, dir, args...)
	if err != nil {
		return run, err
	}
	cmd.Env = append(cmd.Env, o.Env...)
	if o.Interrupt {
		cmd.Cancel = func() error { return interruptProcess(cmd.Process) }
	} else {
		cmd.WaitDelay = tfPipeWait
	}

	var mu sync.Mutex
	var both, onlyErr outputTail
	lines := func(stderr bool) *lineSplitter {
		return &lineSplitter{emit: func(text string) {
			mu.Lock()
			defer mu.Unlock()
			both.add(text)
			if stderr {
				onlyErr.add(text)
			}
			if onLine != nil {
				onLine(tfLine{Text: text, Stderr: stderr})
			}
		}}
	}
	outLines, errLines := lines(false), lines(true)
	errTail := newTailBuffer(maxBriefingErrorOutput)
	stdout, stderr := io.Writer(outLines), io.MultiWriter(errTail, errLines)

	var follow *rawFollower
	if o.RawDir == "" {
		cmd.Stdout, cmd.Stderr = stdout, stderr
	} else {
		follow, err = followRawFiles(o.RawDir, stdout, stderr)
		if err != nil {
			return run, err
		}
		cmd.Stdout, cmd.Stderr = follow.stdout.write, follow.stderr.write
	}

	start := o.Start
	if start == nil {
		start = (*exec.Cmd).Start
	}
	if err := start(cmd); err != nil {
		if follow != nil {
			_ = follow.finish()
		}
		return run, err
	}
	err = cmd.Wait()
	if follow != nil {
		if readErr := follow.finish(); readErr != nil && err == nil {
			run.ExitCode = cmd.ProcessState.ExitCode()
			return run, fmt.Errorf("reading Terraform's output: %w", readErr)
		}
	}
	outLines.flush()
	errLines.flush()
	run.Output, run.Stderr = both.lines, errTail.String()
	if onlyErr.ended {
		run.Stderr = strings.Join(onlyErr.lines, "\n")
	}
	run.ExitCode = cmd.ProcessState.ExitCode()
	if cmd.ProcessState.Success() {
		// Wait also reports a context that ended while the child was already
		// finishing its work.
		return run, nil
	}
	return run, err
}

// interruptProcess asks p to stop, and kills it on a system that has no
// interrupt to send.
func interruptProcess(p *os.Process) error {
	if runtime.GOOS == "windows" {
		return p.Kill()
	}
	return p.Signal(os.Interrupt)
}

// outputTail is the last lines of an output, without credentials. It looks at
// every line, because the text that shows that credentials follow can be further
// up than the lines that are kept. Where they end is not known, so the output
// ends there.
type outputTail struct {
	lines []string
	ended bool
}

func (t *outputTail) add(line string) {
	if t.ended {
		return
	}
	t.lines = append(t.lines, line)
	from := max(0, len(t.lines)-2) // the text can be wrapped
	last := strings.Join(t.lines[from:], "\n")
	if clean := withoutCredentials(last); clean != last {
		t.lines, t.ended = append(t.lines[:from], strings.Split(clean, "\n")...), true
	}
	if over := len(t.lines) - tfRunOutputLines; over > 0 {
		t.lines = append([]string(nil), t.lines[over:]...)
	}
}

// lineSplitter is an io.Writer that calls emit for each complete line, of any
// length.
type lineSplitter struct {
	emit func(string)
	buf  []byte
}

func (s *lineSplitter) Write(p []byte) (int, error) {
	n := len(p)
	for {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			s.buf = append(s.buf, p...)
			return n, nil
		}
		line := append(s.buf, p[:i]...)
		s.emit(string(bytes.TrimSuffix(line, []byte("\r"))))
		s.buf = s.buf[:0]
		p = p[i+1:]
	}
}

// flush emits a last line that has no line ending.
func (s *lineSplitter) flush() {
	if len(s.buf) > 0 {
		s.emit(string(bytes.TrimSuffix(s.buf, []byte("\r"))))
		s.buf = nil
	}
}

// rawFile is a file a child writes to and this process reads as it grows.
type rawFile struct {
	write *os.File
	read  *os.File
	to    io.Writer
}

// openRawFile opens name for appending and starts reading at its current end.
func openRawFile(dir, name string, to io.Writer) (*rawFile, error) {
	path := filepath.Join(dir, name)
	w, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	r, err := os.Open(path)
	if err != nil {
		w.Close()
		return nil, err
	}
	if _, err := r.Seek(0, io.SeekEnd); err != nil {
		w.Close()
		r.Close()
		return nil, err
	}
	return &rawFile{write: w, read: r, to: to}, nil
}

func (f *rawFile) copyNew() error {
	_, err := io.Copy(f.to, f.read)
	return err
}

func (f *rawFile) close() {
	f.write.Close()
	f.read.Close()
}

// rawFollower passes on what a child writes to its two raw files.
type rawFollower struct {
	stdout, stderr *rawFile
	stop           chan struct{}
	stopped        chan struct{}
}

func followRawFiles(dir string, stdout, stderr io.Writer) (*rawFollower, error) {
	out, err := openRawFile(dir, tfStdoutRawFile, stdout)
	if err != nil {
		return nil, err
	}
	errs, err := openRawFile(dir, tfStderrRawFile, stderr)
	if err != nil {
		out.close()
		return nil, err
	}
	f := &rawFollower{stdout: out, stderr: errs, stop: make(chan struct{}), stopped: make(chan struct{})}
	go func() {
		defer close(f.stopped)
		tick := time.NewTicker(rawTailInterval)
		defer tick.Stop()
		for {
			select {
			case <-f.stop:
				return
			case <-tick.C:
				// A read error shows again in finish, which reports it.
				_ = f.copyNew()
			}
		}
	}()
	return f, nil
}

func (f *rawFollower) copyNew() error {
	return errors.Join(f.stdout.copyNew(), f.stderr.copyNew())
}

// finish passes on the rest and closes the files.
func (f *rawFollower) finish() error {
	close(f.stop)
	<-f.stopped
	defer f.stdout.close()
	defer f.stderr.close()
	return f.copyNew()
}
