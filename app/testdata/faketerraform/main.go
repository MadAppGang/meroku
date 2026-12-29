// Command faketerraform stands in for the terraform binary in tests. It keeps
// a state file in Terraform's own format, plans the difference between that
// state and the resources a scenario declares, and applies it, without any
// provider or network.
//
// FAKE_TERRAFORM_SCENARIO names the scenario, a JSON file (see scenario).
// FAKE_TERRAFORM_LOG, when set, gets one JSON line per invocation (see call).
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

// defaultVersion is what a scenario without a version reports. The test build
// sets it with -ldflags.
var defaultVersion = "1.0.0"

// scenario describes the world terraform runs in. Unknown keys are refused, so
// a misspelt one fails the test that wrote it.
type scenario struct {
	Version string `json:"version"`
	// StateFile holds the state, relative to the scenario's directory
	// ("terraform.tfstate" when empty). A missing file is no state.
	StateFile string `json:"state_file"`
	// LockFile, when set, is taken for the length of every command that locks
	// the state, and refuses it while it exists.
	LockFile string `json:"lock_file"`
	// Resources is the configuration.
	Resources []configResource `json:"resources"`
	// Reads are the addresses of data sources the plan reads.
	Reads []string `json:"reads"`
	// Forget are addresses with a removed block that keeps the object.
	Forget []string `json:"forget"`
	// Drift are addresses reported as changed outside Terraform.
	Drift   []string       `json:"drift"`
	Outputs map[string]any `json:"outputs"`
	Rules   []rule         `json:"rules"`
	// LogFiles are files whose content at the start of each command goes into
	// the log, relative to the scenario's directory.
	LogFiles []string `json:"log_files"`
}

type configResource struct {
	Address  string         `json:"address"`
	Provider string         `json:"provider"`
	Values   map[string]any `json:"values"`
	// Sensitive and Unknown are attribute names: marked sensitive, or known
	// only after the apply.
	Sensitive []string `json:"sensitive"`
	Unknown   []string `json:"unknown"`
	// ForceNew are the attributes whose change replaces the resource.
	ForceNew            []string `json:"force_new"`
	CreateBeforeDestroy bool     `json:"create_before_destroy"`
	PreventDestroy      bool     `json:"prevent_destroy"`
	PreviousAddress     string   `json:"previous_address"`
	ImportID            string   `json:"import_id"`
}

// rule changes one command. The first rule that matches applies.
type rule struct {
	// Command is the subcommand: "plan", "apply", "state rm".
	Command string `json:"command"`
	// Nth limits the rule to the nth run of the command, from 1. 0 is every run.
	Nth      int   `json:"nth"`
	Targeted *bool `json:"targeted"`
	Destroy  *bool `json:"destroy"`

	// Stdout and Stderr are printed first. With Exit the process then ends;
	// without it the command goes on as usual.
	Stdout []string `json:"stdout"`
	Stderr []string `json:"stderr"`
	Exit   *int     `json:"exit"`

	// WriteFiles are written into the working directory at the start.
	WriteFiles map[string]string `json:"write_files"`
	// StartedFile is created once the command waits, or starts working when it
	// does not wait. WaitFor is a file to wait for, at the start or, with
	// WaitAt, while that address is applied. Both are relative to the
	// scenario's directory.
	StartedFile     string `json:"started_file"`
	WaitFor         string `json:"wait_for"`
	WaitAt          string `json:"wait_at"`
	SleepMS         int    `json:"sleep_ms"`
	IgnoreInterrupt bool   `json:"ignore_interrupt"`
	// LingerMS is the time between the last output and the exit.
	LingerMS int `json:"linger_ms"`

	// FailAt makes the apply of that address fail with the diagnostic below.
	FailAt      string `json:"fail_at"`
	FailSummary string `json:"fail_summary"`
	FailDetail  string `json:"fail_detail"`
	// FailSaves are the values that the failed resource leaves in the state.
	FailSaves map[string]any `json:"fail_saves"`
	// ErroredState makes an apply unable to save its state: it leaves
	// errored.tfstate in the working directory.
	ErroredState bool `json:"errored_state"`
}

// call is one line of the log. Env has the names of all variables; Values only
// those of variables that are never secret.
type call struct {
	Args   []string          `json:"args"`
	Dir    string            `json:"dir"`
	PID    int               `json:"pid"`
	Env    []string          `json:"env"`
	Values map[string]string `json:"values"`
	// Files has the content of the scenario's LogFiles, without those missing.
	Files map[string]string `json:"files,omitempty"`
}

var loggedValues = []string{"AWS_PROFILE", "AWS_REGION", "AWS_DEFAULT_REGION", "TF_WORKSPACE"}

const (
	exitOK    = 0
	exitError = 1
	exitDiff  = 2
)

const neonCredentials = "TF_VAR_neon_pg_credentials"

type app struct {
	scenario    scenario
	scenarioDir string
	rule        rule
	args        options
	interrupted chan struct{}
}

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "faketerraform:", err)
		os.Exit(125)
	}
	os.Exit(code)
}

func run(argv []string) (int, error) {
	path := os.Getenv("FAKE_TERRAFORM_SCENARIO")
	a := &app{interrupted: make(chan struct{})}
	if path != "" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return 0, err
		}
		a.scenarioDir = filepath.Dir(abs)
		if err := readStrict(abs, &a.scenario); err != nil {
			return 0, err
		}
	}
	if a.scenario.Version == "" {
		a.scenario.Version = defaultVersion
	}
	a.args = parseArgs(argv)
	nth, err := a.logCall(argv)
	if err != nil {
		return 0, err
	}
	a.rule = a.matchRule(nth)
	a.watchInterrupt()
	defer func() { time.Sleep(time.Duration(a.rule.LingerMS) * time.Millisecond) }()

	for name, content := range a.rule.WriteFiles {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return 0, err
		}
		if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
			return 0, err
		}
	}
	for _, l := range a.rule.Stdout {
		fmt.Fprintln(os.Stdout, l)
	}
	for _, l := range a.rule.Stderr {
		fmt.Fprintln(os.Stderr, l)
	}
	if a.rule.WaitAt == "" {
		if !a.pause() {
			return a.fail("operation canceled", ""), nil
		}
	}
	if a.rule.Exit != nil {
		return *a.rule.Exit, nil
	}
	return a.dispatch()
}

func (a *app) dispatch() (int, error) {
	switch a.args.command {
	case "version":
		return a.version()
	case "init":
		return a.init()
	case "plan":
		return a.locked(a.plan)
	case "show":
		return a.show()
	case "apply":
		return a.locked(a.apply)
	case "destroy":
		return a.locked(a.destroy)
	case "import":
		return a.locked(a.importResource)
	case "output":
		return a.output()
	case "state list", "state show", "state pull":
		return a.stateRead()
	case "state rm", "state push":
		return a.locked(a.stateWrite)
	case "force-unlock":
		if a.scenario.LockFile == "" {
			return a.fail("failed to unlock state", "no lock"), nil
		}
		if err := os.Remove(a.path(a.scenario.LockFile)); err != nil {
			return a.fail("failed to unlock state", err.Error()), nil
		}
		fmt.Println("Terraform state has been successfully unlocked!")
		return exitOK, nil
	case "validate", "fmt", "get", "providers lock":
		return exitOK, nil
	}
	return 0, fmt.Errorf("command %q is not supported", a.args.command)
}

// options are the arguments of one invocation.
type options struct {
	command    string
	positional []string
	targets    []string
	replace    []string
	out        string
	json       bool
	destroy    bool
	refresh    bool
	lock       bool
	detailed   bool
}

func parseArgs(argv []string) options {
	o := options{refresh: true, lock: true}
	var words []string
	for _, arg := range argv {
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			words = append(words, arg)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		on := !hasValue || value == "true"
		switch name {
		case "target":
			o.targets = append(o.targets, value)
		case "replace":
			o.replace = append(o.replace, value)
		case "out":
			o.out = value
		case "json":
			o.json = on
		case "destroy":
			o.destroy = on
		case "refresh":
			o.refresh = on
		case "lock":
			o.lock = on
		case "detailed-exitcode":
			o.detailed = on
		case "version":
			words = append(words, "version")
		}
	}
	if len(words) > 0 {
		o.command = words[0]
		words = words[1:]
	}
	if (o.command == "state" || o.command == "providers") && len(words) > 0 {
		o.command += " " + words[0]
		words = words[1:]
	}
	o.positional = words
	return o
}

// logCall appends this invocation to the log and returns which run of its
// command it is.
func (a *app) logCall(argv []string) (int, error) {
	path := os.Getenv("FAKE_TERRAFORM_LOG")
	if path == "" {
		return 1, nil
	}
	nth := 1
	if data, err := os.ReadFile(path); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			var c call
			if json.Unmarshal([]byte(line), &c) == nil && parseArgs(c.Args).command == a.args.command {
				nth++
			}
		}
	}
	dir, err := os.Getwd()
	if err != nil {
		return 0, err
	}
	c := call{Args: argv, Dir: dir, PID: os.Getpid(), Values: map[string]string{}}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		c.Env = append(c.Env, name)
	}
	sort.Strings(c.Env)
	for _, name := range loggedValues {
		if v, ok := os.LookupEnv(name); ok {
			c.Values[name] = v
		}
	}
	for _, name := range a.scenario.LogFiles {
		if data, err := os.ReadFile(a.path(name)); err == nil {
			if c.Files == nil {
				c.Files = map[string]string{}
			}
			c.Files[name] = string(data)
		}
	}
	line, err := json.Marshal(c)
	if err != nil {
		return 0, err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return nth, err
}

func (a *app) matchRule(nth int) rule {
	targeted := len(a.args.targets) > 0
	destroy := a.args.destroy || a.args.command == "destroy"
	for _, r := range a.scenario.Rules {
		if r.Command != a.args.command || (r.Nth != 0 && r.Nth != nth) ||
			(r.Targeted != nil && *r.Targeted != targeted) || (r.Destroy != nil && *r.Destroy != destroy) {
			continue
		}
		return r
	}
	return rule{}
}

func (a *app) watchInterrupt() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ch
		if a.rule.IgnoreInterrupt {
			return
		}
		if !a.args.json {
			fmt.Println("\nInterrupt received.\nPlease wait for Terraform to exit or data loss may occur.\nGracefully shutting down...")
		}
		close(a.interrupted)
	}()
}

func (a *app) stopped() bool {
	select {
	case <-a.interrupted:
		return true
	default:
		return false
	}
}

// pause does the rule's waiting. It reports false when an interrupt ended it.
func (a *app) pause() bool {
	if a.rule.StartedFile != "" {
		_ = os.WriteFile(a.path(a.rule.StartedFile), nil, 0o600)
	}
	if a.rule.SleepMS > 0 {
		select {
		case <-a.interrupted:
			return false
		case <-time.After(time.Duration(a.rule.SleepMS) * time.Millisecond):
		}
	}
	for a.rule.WaitFor != "" {
		if _, err := os.Stat(a.path(a.rule.WaitFor)); err == nil {
			break
		}
		select {
		case <-a.interrupted:
			return false
		case <-time.After(10 * time.Millisecond):
		}
	}
	return !a.stopped()
}

func (a *app) path(name string) string {
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(a.scenarioDir, name)
}

func readStrict(path string, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// fail reports an error the way terraform does and returns its exit code.
func (a *app) fail(summary, detail string) int {
	a.diagnostic(summary, detail, "")
	return exitError
}

func (a *app) diagnostic(summary, detail, address string) {
	if a.args.json && (a.args.command == "plan" || a.args.command == "apply" || a.args.command == "destroy") {
		d := map[string]any{"severity": "error", "summary": summary, "detail": detail}
		if address != "" {
			d["address"] = address
		}
		event("error", "diagnostic", "Error: "+summary, map[string]any{"diagnostic": d})
		return
	}
	fmt.Fprintf(os.Stderr, "\nError: %s\n", summary)
	if address != "" {
		fmt.Fprintf(os.Stderr, "\n  with %s,\n", address)
	}
	if detail != "" {
		fmt.Fprintf(os.Stderr, "\n%s\n", detail)
	}
}

// event prints one line of terraform's -json stream.
func event(level, kind, message string, fields map[string]any) {
	line := map[string]any{
		"@level":     level,
		"@message":   message,
		"@module":    "terraform.ui",
		"@timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"type":       kind,
	}
	for k, v := range fields {
		line[k] = v
	}
	data, err := json.Marshal(line)
	if err != nil {
		panic(err)
	}
	fmt.Println(string(data))
}

func (a *app) version() (int, error) {
	if a.args.json {
		return printJSON(map[string]any{"terraform_version": a.scenario.Version, "platform": "fake", "provider_selections": map[string]any{}, "terraform_outdated": false})
	}
	fmt.Printf("Terraform v%s\non fake\n", a.scenario.Version)
	return exitOK, nil
}

func printJSON(v any) (int, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return 0, err
	}
	fmt.Println(string(data))
	return exitOK, nil
}

const savedBackendFile = ".terraform/terraform.tfstate"

var (
	reBackend = regexp.MustCompile(`(?s)backend\s+"(\w+)"\s*\{(.*?)\n?\s*\}`)
	reSetting = regexp.MustCompile(`(?m)^\s*(\w+)\s*=\s*("(?:[^"\\]|\\.)*"|\w+)\s*(?:#.*)?$`)
)

// configuredBackend reads the backend block of main.tf, or "" when it has none.
func configuredBackend() (kind string, settings map[string]json.RawMessage) {
	data, err := os.ReadFile("main.tf")
	if err != nil {
		return "", nil
	}
	m := reBackend.FindStringSubmatch(string(data))
	if m == nil {
		return "", nil
	}
	settings = map[string]json.RawMessage{}
	for _, s := range reSetting.FindAllStringSubmatch(m[2], -1) {
		settings[s[1]] = json.RawMessage(s[2])
	}
	return m[1], settings
}

func (a *app) init() (int, error) {
	if err := os.MkdirAll(".terraform", 0o755); err != nil {
		return 0, err
	}
	fmt.Println("Initializing the backend...")
	if kind, settings := configuredBackend(); kind != "" {
		data, err := json.MarshalIndent(map[string]any{
			"version":           3,
			"terraform_version": a.scenario.Version,
			"backend":           map[string]any{"type": kind, "config": settings, "hash": 1},
		}, "", "  ")
		if err != nil {
			return 0, err
		}
		if err := os.WriteFile(savedBackendFile, data, 0o644); err != nil {
			return 0, err
		}
		fmt.Printf("\nSuccessfully configured the backend %q! Terraform will automatically\nuse this backend unless the backend configuration changes.\n", kind)
	}
	if err := installModules(); err != nil {
		return 0, err
	}
	fmt.Println("Initializing provider plugins...")
	if err := lockProviders(); err != nil {
		return 0, err
	}
	fmt.Println("\nTerraform has been successfully initialized!")
	return exitOK, nil
}

const (
	lockFile       = ".terraform.lock.hcl"
	moduleManifest = ".terraform/modules/modules.json"
)

var (
	reModule   = regexp.MustCompile(`(?m)^\s*module\s+"([^"]+)"`)
	reProvider = regexp.MustCompile(`source\s*=\s*"([\w-]+/[\w-]+)"\s*\n\s*version\s*=\s*"[^"\d]*([\d.]+)"`)
)

// configuration is every .tf file of the working directory.
func configuration() string {
	var b strings.Builder
	files, _ := filepath.Glob("*.tf")
	for _, f := range files {
		if data, err := os.ReadFile(f); err == nil {
			b.Write(data)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// installModules records the configuration's modules as installed.
func installModules() error {
	found := reModule.FindAllStringSubmatch(configuration(), -1)
	if len(found) == 0 {
		return nil
	}
	modules := []map[string]string{{"Key": "", "Source": "", "Dir": "."}}
	for _, m := range found {
		modules = append(modules, map[string]string{"Key": m[1], "Source": "fake", "Dir": "fake"})
	}
	data, err := json.Marshal(map[string]any{"Modules": modules})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(moduleManifest), 0o755); err != nil {
		return err
	}
	return os.WriteFile(moduleManifest, data, 0o644)
}

// lockProviders adds the providers the configuration requires to the lock
// file. A provider already locked keeps its entry.
func lockProviders() error {
	data, err := os.ReadFile(lockFile)
	if errors.Is(err, fs.ErrNotExist) {
		data = []byte("# This file is maintained automatically by \"terraform init\".\n")
	} else if err != nil {
		return err
	}
	lock := string(data)
	for _, m := range reProvider.FindAllStringSubmatch(configuration(), -1) {
		head := fmt.Sprintf("provider \"registry.terraform.io/%s\"", strings.ToLower(m[1]))
		if strings.Contains(lock, head) {
			continue
		}
		version := m[2]
		for strings.Count(version, ".") < 2 {
			version += ".0"
		}
		lock += fmt.Sprintf("\n%s {\n  version = %q\n}\n", head, version)
	}
	return os.WriteFile(lockFile, []byte(lock), 0o644)
}

// needsInit refuses a directory with a backend that init has not seen.
func (a *app) needsInit() bool {
	kind, _ := configuredBackend()
	if kind == "" {
		return false
	}
	if _, err := os.Stat(savedBackendFile); err == nil {
		return false
	}
	a.fail("Backend initialization required, please run \"terraform init\"",
		fmt.Sprintf("Reason: Initial configuration of the requested backend %q", kind))
	return true
}

// locked runs fn while holding the state lock, unless -lock=false.
func (a *app) locked(fn func() (int, error)) (int, error) {
	if a.scenario.LockFile == "" || !a.args.lock {
		return fn()
	}
	path := a.path(a.scenario.LockFile)
	host, _ := os.Hostname()
	info := map[string]string{
		"ID": randomID(), "Operation": lockOperation(a.args), "Info": "", "Who": "fake@" + host,
		"Version": a.scenario.Version, "Created": time.Now().UTC().String(), "Path": a.scenario.StateFile,
	}
	data, err := json.Marshal(info)
	if err != nil {
		return 0, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		held := map[string]string{}
		if data, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(data, &held)
		}
		return a.fail("Error acquiring the state lock", fmt.Sprintf(
			"Error message: operation error S3: PutObject, PreconditionFailed\nLock Info:\n  ID:        %s\n  Path:      %s\n  Operation: %s\n  Who:       %s\n  Version:   %s\n  Created:   %s\n  Info:      %s",
			held["ID"], held["Path"], held["Operation"], held["Who"], held["Version"], held["Created"], held["Info"])), nil
	}
	if err != nil {
		return 0, err
	}
	if _, err := f.Write(data); err != nil {
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	defer os.Remove(path)
	return fn()
}

func lockOperation(o options) string {
	switch o.command {
	case "plan":
		return "OperationTypePlan"
	case "apply", "destroy":
		return "OperationTypeApply"
	}
	return o.command
}
