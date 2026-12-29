package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"madappgang.com/meroku/filelock"
)

// Runs.
//
// A plan or a deploy that is started from a server runs in a process of its
// own (run_worker.go), so it survives the server. What is known about it is in
// <project root>/.meroku/runs/<run id>/, which any later server can read.
//
// Whether a run is alive is decided by two file locks and never by a process
// id: worker.lock in the run directory, held by its worker, and the
// environment's lock, which a Terraform the worker started holds as well.

const (
	runFormat = 1

	runsKept     = 20
	planLifetime = 24 * time.Hour
	// unmaskedOutputKept is how long a person can read output that could not be
	// masked. It is deleted at the first cleanup after that: when a run of its
	// environment or the server starts.
	unmaskedOutputKept = 24 * time.Hour
	runPollInterval    = 100 * time.Millisecond
	// runStartGrace is how long a run may take from its creation until its
	// worker holds worker.lock. A worker that is later ends without doing
	// anything, so readers can call an older run without a worker dead.
	runStartGrace = 10 * time.Second
	// runLockWait is how long a worker tries to get a lock. A reader that
	// probes a lock holds it for a moment.
	runLockWait = 2 * time.Second

	runRecordFile     = "run.json"
	runEventsFile     = "events.jsonl"
	runLogFile        = "worker.log"
	runSummaryFile    = "summary.json"
	runInputsFile     = "inputs.json"
	runWorkerLockFile = "worker.lock"
	runPlanFile       = "plan.tfplan"
	runConsumedFile   = "consumed"
	runCancelFile     = "cancel"
	// runCrashFile can hold secrets, like the raw output of Terraform.
	runCrashFile = "crash.raw"
)

type runKind string

const (
	runPlan   runKind = "plan"
	runDeploy runKind = "deploy"
)

type runStatus string

const (
	runStarting    runStatus = "starting"
	runRunning     runStatus = "running"
	runSucceeded   runStatus = "succeeded"
	runFailed      runStatus = "failed"
	runCancelled   runStatus = "cancelled"
	runInterrupted runStatus = "interrupted"
)

// ended reports a status that does not change any more.
func (s runStatus) ended() bool { return s != runStarting && s != runRunning }

// planStage is the part of a deploy that one plan covers.
type planStage string

const (
	stageStateBackend  planStage = "state_backend"
	stageDNSZoneImport planStage = "dns_zone_import"
	stageDNSZone       planStage = "dns_zone"
	stageNeonProjects  planStage = "neon_projects"
	stageNeonRelease   planStage = "neon_release"
	stageMain          planStage = "main"
	stageDestroy       planStage = "destroy"
)

// planFingerprint identifies everything a plan was made from. The first group
// are SHA-256 sums.
type planFingerprint struct {
	YAML           string `json:"yaml,omitempty"`
	Generated      string `json:"generated,omitempty"`
	Infrastructure string `json:"infrastructure,omitempty"`
	Custom         string `json:"custom,omitempty"`
	LockFile       string `json:"lock_file,omitempty"`
	PlanFile       string `json:"plan_file,omitempty"`
	Archives       string `json:"archives,omitempty"`

	AccountID   string `json:"account_id,omitempty"`
	Region      string `json:"region,omitempty"`
	Workspace   string `json:"workspace,omitempty"`
	StateBucket string `json:"state_bucket,omitempty"`
	StateKey    string `json:"state_key,omitempty"`
	Endpoints   string `json:"endpoints,omitempty"`

	StateExists  bool   `json:"state_exists"`
	StateSerial  int64  `json:"state_serial"`
	StateLineage string `json:"state_lineage,omitempty"`
	// TerraformVersion is the version the environment needs.
	TerraformVersion string `json:"terraform_version,omitempty"`
	// Items is the SHA-256 of the item list of a stage without a plan file.
	Items         string `json:"items,omitempty"`
	MerokuVersion string `json:"meroku_version,omitempty"`
}

type runProgress struct {
	Done  int `json:"done"`
	Total int `json:"total"`
	// Current is the address of the resource in hand.
	Current string `json:"current,omitempty"`
}

// runRecord is run.json. While a worker lives it is the only writer.
type runRecord struct {
	Format int     `json:"format"`
	ID     string  `json:"id"`
	Env    string  `json:"env"`
	Kind   runKind `json:"kind"`
	// Destroy is the intent, kept through every stage of a destroy.
	Destroy bool `json:"destroy,omitempty"`
	// AllowCommentLoss lets a plan write a migration that drops comments.
	AllowCommentLoss bool `json:"allow_comment_loss,omitempty"`
	// Confirmed: a person has agreed to what the plan replaces, deletes or
	// releases.
	Confirmed bool      `json:"confirmed,omitempty"`
	Status    runStatus `json:"status"`
	Stage     planStage `json:"stage,omitempty"`
	// AppliesRun is the run of the plan that a deploy applies.
	AppliesRun string `json:"applies_run,omitempty"`
	// Claimed is set once a deploy has used up its plan, right before its
	// first change. A run that failed without it has changed nothing.
	Claimed   bool        `json:"claimed,omitempty"`
	Version   string      `json:"meroku_version"`
	PID       int         `json:"pid,omitempty"`
	StartedAt time.Time   `json:"started_at"`
	EndedAt   time.Time   `json:"ended_at,omitzero"`
	ExpiresAt time.Time   `json:"expires_at,omitzero"`
	Phase     string      `json:"phase,omitempty"`
	Progress  runProgress `json:"progress"`

	Fingerprint planFingerprint `json:"fingerprint"`
	// NeonPhase is which release a neon_release stage makes: before_projects,
	// after_projects or destroy.
	NeonPhase string `json:"neon_phase,omitempty"`
	// NeonConnections are the connections whose credentials the apply needs.
	NeonConnections []NeonConnectionState `json:"neon_connections,omitempty"`

	Error *toolError `json:"error,omitempty"`
}

// runState is a run as a reader sees it.
type runState struct {
	runRecord
	// TerraformRunning: the worker is gone, and the Terraform it started is
	// still finishing. Always false on Windows, where that cannot be told.
	TerraformRunning bool
	CancelRequested  bool
}

// runEvent is one line of events.jsonl.
type runEvent struct {
	Time time.Time    `json:"time"`
	Type runEventType `json:"type"`
	// Phase, Address, Action and State are written as they are. Address loses
	// a for_each key that is a secret.
	Phase   string           `json:"phase,omitempty"`
	Address string           `json:"address,omitempty"`
	Action  string           `json:"action,omitempty"`
	State   runResourceState `json:"state,omitempty"`
	// Message is free text and is masked.
	Message    string         `json:"message,omitempty"`
	Diagnostic *runDiagnostic `json:"diagnostic,omitempty"`
}

type runEventType string

const (
	runEventPhase      runEventType = "phase"
	runEventResource   runEventType = "resource"
	runEventDiagnostic runEventType = "diagnostic"
	runEventNote       runEventType = "note"
)

type runResourceState string

const (
	runResourceStarted runResourceState = "started"
	runResourceDone    runResourceState = "done"
	runResourceFailed  runResourceState = "failed"
)

// appliedResource is a change that a run has made.
type appliedResource struct {
	Address string `json:"address"`
	Action  string `json:"action"`
}

// toolError is a failure a caller can act on.
type toolError struct {
	Code     string                 `json:"code"`
	Message  string                 `json:"message"`
	Details  map[string]interface{} `json:"details,omitempty"`
	NextStep string                 `json:"next_step,omitempty"`
}

func (e *toolError) Error() string { return e.Message }

const (
	codeEnvNotFound         = "env_not_found"
	codeInternal            = "internal_error"
	codeOperationRunning    = "operation_running"
	codePlanExpired         = "plan_expired"
	codePlanNotFound        = "plan_not_found"
	codePlanUsed            = "plan_used"
	codeRunNotFound         = "run_not_found"
	codeRunsDirTracked      = "runs_dir_tracked"
	codeSchemaTooNew        = "schema_too_new"
	codeServerOutdated      = "server_outdated"
	codeStateNotSaved       = "state_not_saved"
	codeUnsupportedPlatform = "unsupported_platform"
	codeValidationFailed    = "validation_failed"
	codeWrongPlanKind       = "wrong_plan_kind"
	codeYAMLAmbiguous       = "yaml_ambiguous"
)

func operationRunningError(busy *envLockedError) *toolError {
	e := &toolError{
		Code:     codeOperationRunning,
		Message:  busy.Error(),
		Details:  map[string]interface{}{"surface": busy.Owner.Surface, "run_id": nil},
		NextStep: "Wait until the other operation has ended, then try again.",
	}
	if busy.Owner.PID != 0 {
		e.Details["pid"] = busy.Owner.PID
		e.Details["started_at"] = busy.Owner.StartedAt.UTC().Format(time.RFC3339)
	}
	if busy.Owner.RunID != "" {
		e.Details["run_id"] = busy.Owner.RunID
		e.NextStep = fmt.Sprintf("Call run_status with run_id %q to follow the other operation, then try again.", busy.Owner.RunID)
	}
	return e
}

// runStore reads and starts the runs of one project.
type runStore struct {
	root    string // project root, absolute
	version string
	now     func() time.Time
	// launch starts the worker of a run. exited is closed when it has ended.
	launch func(root, id string) (exited <-chan struct{}, err error)
}

func newRunStore(root string) *runStore {
	return &runStore{root: root, version: version, now: time.Now, launch: launchWorker}
}

func (s *runStore) runsDir() string { return filepath.Join(s.root, ".meroku", "runs") }

var (
	reRunID  = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]{0,63})-([0-9]{8}-[0-9]{6})-[0-9a-f]{6}$`)
	rePlanID = regexp.MustCompile(`^plan-[0-9a-f]{32}$`)
)

const runIDTime = "20060102-150405"

func newRunID(env string, at time.Time) string {
	return fmt.Sprintf("%s-%s-%s", env, at.UTC().Format(runIDTime), randomHex(3))
}

func newPlanID() string { return "plan-" + randomHex(16) }

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

// parseRunID returns the environment and the creation time in a run id.
func parseRunID(id string) (env string, at time.Time, ok bool) {
	parts := reRunID.FindStringSubmatch(id)
	if parts == nil || validEnvName(parts[1]) != nil {
		return "", time.Time{}, false
	}
	at, err := time.Parse(runIDTime, parts[2])
	return parts[1], at, err == nil
}

func runNotFound(id string) *toolError {
	return &toolError{Code: codeRunNotFound, Message: fmt.Sprintf("there is no run %q in this project", id),
		NextStep: "Call run_status with env to get the latest run of an environment."}
}

func planNotFound() *toolError {
	return &toolError{Code: codePlanNotFound, Message: "there is no plan with this plan_id in this project", NextStep: "Call plan."}
}

// dir returns the directory of run id, which need not exist.
func (s *runStore) dir(id string) (string, error) {
	if _, _, ok := parseRunID(id); !ok {
		return "", runNotFound(id)
	}
	return filepath.Join(s.runsDir(), id), nil
}

// read returns the record of run id as it is on disk.
func (s *runStore) read(id string) (runRecord, error) {
	dir, err := s.dir(id)
	if err != nil {
		return runRecord{}, err
	}
	data, err := os.ReadFile(filepath.Join(dir, runRecordFile))
	if errors.Is(err, fs.ErrNotExist) {
		return runRecord{}, runNotFound(id)
	}
	if err != nil {
		return runRecord{}, err
	}
	var rec runRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return runRecord{}, fmt.Errorf("reading the record of run %s: %w", id, err)
	}
	if rec.ID != id {
		return runRecord{}, fmt.Errorf("the record of run %s names run %q", id, rec.ID)
	}
	return rec, nil
}

func (s *runStore) write(rec runRecord) error {
	dir, err := s.dir(rec.ID)
	if err != nil {
		return err
	}
	return writeRunJSON(dir, runRecordFile, rec)
}

// writeRunJSON replaces a file of a run directory in one step.
func writeRunJSON(dir, name string, v interface{}) (err error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+name+".tmp-*") // mode 0600
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	if _, err = tmp.Write(append(data, '\n')); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return replaceFile(tmp.Name(), filepath.Join(dir, name))
}

// replaceFile renames from to to. Windows refuses that while a reader has the
// file open.
func replaceFile(from, to string) error {
	err := os.Rename(from, to)
	for i := 0; err != nil && runtime.GOOS == "windows" && i < 50; i++ {
		time.Sleep(20 * time.Millisecond)
		err = os.Rename(from, to)
	}
	return err
}

// status returns run id with its state decided by the locks.
func (s *runStore) status(id string) (runState, error) {
	rec, err := s.read(id)
	if err != nil {
		return runState{}, err
	}
	dir, err := s.dir(id)
	if err != nil {
		return runState{}, err
	}
	st := runState{runRecord: rec, CancelRequested: runFileExists(dir, runCancelFile)}
	if rec.Status.ended() {
		if rec.Status == runInterrupted || rec.Error != nil && rec.Error.Code == codeInternal {
			st.TerraformRunning, err = s.terraformOutlivesWorker(rec)
		}
		return st, err
	}

	// The age is taken before the lock is probed. A worker does it the other
	// way round, so one that this read calls dead cannot start afterwards.
	tooOld := s.now().Sub(rec.StartedAt) >= runStartGrace
	alive, err := filelock.Held(filepath.Join(dir, runWorkerLockFile))
	if err != nil {
		return st, fmt.Errorf("probing the lock of run %s: %w", id, err)
	}
	if alive || rec.Status == runStarting && !tooOld {
		return st, nil
	}
	// The crash text is deleted after the end is recorded, so it is read before
	// the record. The worker may also have ended, or got its lock and ended,
	// since the first read.
	crash := crashError(dir)
	if rec, err = s.read(id); err != nil {
		return runState{}, err
	}
	if rec.Status.ended() {
		st.runRecord = rec
		return st, nil
	}
	rec.endDead(crash)
	st.runRecord = rec
	st.TerraformRunning, err = s.terraformOutlivesWorker(rec)
	return st, err
}

// endDead gives a run whose worker is dead its last status. crash is what
// crashError returned.
func (r *runRecord) endDead(crash *toolError) {
	r.Status = runInterrupted
	if crash != nil {
		r.Status, r.Error = runFailed, crash
	}
}

// terraformOutlivesWorker reports whether the environment's lock is held in the
// name of a run whose worker is gone. Only a process the worker started can
// hold it then.
func (s *runStore) terraformOutlivesWorker(rec runRecord) (bool, error) {
	if runtime.GOOS == "windows" {
		return false, nil
	}
	// The next holder needs a moment to write its name over the old one.
	for i := 0; ; i++ {
		owner, held, err := envLockHolder(s.root, rec.Env)
		if err != nil || !held || owner.RunID != rec.ID {
			return false, err
		}
		if i == 2 {
			return true, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ids are the run ids of env, newest first. An empty env means all.
func (s *runStore) ids(env string) ([]string, error) {
	entries, err := os.ReadDir(s.runsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	type run struct {
		id string
		at time.Time
	}
	var runs []run
	for _, e := range entries {
		of, at, ok := parseRunID(e.Name())
		if !ok || !e.IsDir() || env != "" && of != env {
			continue
		}
		// The id has whole seconds only.
		if rec, err := s.read(e.Name()); err == nil {
			at = rec.StartedAt
		}
		runs = append(runs, run{e.Name(), at})
	}
	slices.SortFunc(runs, func(a, b run) int {
		if c := b.at.Compare(a.at); c != 0 {
			return c
		}
		return strings.Compare(b.id, a.id)
	})
	ids := make([]string, len(runs))
	for i, r := range runs {
		ids[i] = r.id
	}
	return ids, nil
}

// runs returns the runs of env, newest first. Runs that were refused because
// the environment was busy, and records that cannot be read, are left out.
func (s *runStore) runs(env string) ([]runState, error) {
	if err := validEnvName(env); err != nil {
		return nil, err
	}
	ids, err := s.ids(env)
	if err != nil {
		return nil, err
	}
	var out []runState
	for _, id := range ids {
		st, err := s.status(id)
		if err != nil || neverHadTheEnv(st.runRecord) {
			continue
		}
		out = append(out, st)
	}
	return out, nil
}

// latest returns the newest run of env.
func (s *runStore) latest(env string) (runState, error) {
	runs, err := s.runs(env)
	if err != nil {
		return runState{}, err
	}
	if len(runs) == 0 {
		return runState{}, &toolError{Code: codeRunNotFound, Message: fmt.Sprintf("environment %s has no run", env), NextStep: "Call plan."}
	}
	return runs[0], nil
}

func neverHadTheEnv(rec runRecord) bool {
	return rec.Error != nil && rec.Error.Code == codeOperationRunning
}

// applied returns the changes run id has made, in order.
func (s *runStore) applied(id string) ([]appliedResource, error) {
	events, err := s.events(id)
	if err != nil {
		return nil, err
	}
	var out []appliedResource
	for _, e := range events {
		if e.Type == runEventResource && e.State == runResourceDone {
			out = append(out, appliedResource{Address: e.Address, Action: e.Action})
		}
	}
	return out, nil
}

func (s *runStore) events(id string) ([]runEvent, error) {
	dir, err := s.dir(id)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, runEventsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []runEvent
	lines := bufio.NewScanner(bytes.NewReader(data))
	lines.Buffer(nil, len(data)+1)
	for lines.Scan() {
		var e runEvent
		// The last line can be half written.
		if json.Unmarshal(lines.Bytes(), &e) == nil {
			out = append(out, e)
		}
	}
	return out, lines.Err()
}

type runSummary struct {
	PlanID  string          `json:"plan_id"`
	Summary json.RawMessage `json:"summary"`
}

// summary decodes the summary of a plan into v and returns the plan's id. The
// id proves that its holder has seen the complete summary, so it is returned
// to a caller only together with that summary.
func (s *runStore) summary(id string, v interface{}) (planID string, err error) {
	var doc runSummary
	if err := s.readJSON(id, runSummaryFile, &doc); err != nil {
		return "", err
	}
	if v != nil {
		if err := json.Unmarshal(doc.Summary, v); err != nil {
			return "", fmt.Errorf("reading the summary of run %s: %w", id, err)
		}
	}
	return doc.PlanID, nil
}

// inputs decodes what a plan was made from into v.
func (s *runStore) inputs(id string, v interface{}) error {
	return s.readJSON(id, runInputsFile, v)
}

func (s *runStore) readJSON(id, name string, v interface{}) error {
	dir, err := s.dir(id)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return fmt.Errorf("reading %s of run %s: %w", name, id, err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("reading %s of run %s: %w", name, id, err)
	}
	return nil
}

// planFile is the path of the saved Terraform plan of run id.
func (s *runStore) planFile(id string) (string, error) {
	dir, err := s.dir(id)
	return filepath.Join(dir, runPlanFile), err
}

// findPlan returns the finished plan with the given plan_id.
func (s *runStore) findPlan(planID string) (runState, error) {
	if !rePlanID.MatchString(planID) {
		return runState{}, planNotFound()
	}
	ids, err := s.ids("")
	if err != nil {
		return runState{}, err
	}
	for _, id := range ids {
		found, err := s.summary(id, nil)
		if err != nil || found != planID {
			continue
		}
		st, err := s.status(id)
		if err != nil {
			return runState{}, err
		}
		if st.Status == runSucceeded {
			return st, nil
		}
	}
	return runState{}, planNotFound()
}

// checkPlanUsable refuses a plan that a deploy (or, with destroy set, a
// destroy) cannot use: one of the other kind, one that was used, and one that
// is too old.
func (s *runStore) checkPlanUsable(plan runRecord, destroy bool) error {
	if plan.Kind != runPlan || plan.Status != runSucceeded {
		return planNotFound()
	}
	if plan.Destroy != destroy {
		made, tool := "without destroy", "deploy"
		if plan.Destroy {
			made, tool = "to destroy the environment", "destroy"
		}
		return &toolError{Code: codeWrongPlanKind, Message: "this plan was made " + made,
			NextStep: fmt.Sprintf("Call %s with this plan_id, or make another plan.", tool)}
	}
	dir, err := s.dir(plan.ID)
	if err != nil {
		return err
	}
	if runFileExists(dir, runConsumedFile) {
		return planUsedError(dir)
	}
	if s.planExpired(plan) {
		return planExpiredError(plan)
	}
	return nil
}

func (s *runStore) planExpired(plan runRecord) bool {
	return !plan.ExpiresAt.IsZero() && !s.now().Before(plan.ExpiresAt)
}

func planExpiredError(plan runRecord) *toolError {
	return &toolError{Code: codePlanExpired, NextStep: planAgain(plan),
		Message: fmt.Sprintf("this plan expired at %s", plan.ExpiresAt.UTC().Format(time.RFC3339))}
}

func planUsedError(planDir string) *toolError {
	e := &toolError{Code: codePlanUsed, Message: "this plan was already deployed; a plan can be used once", NextStep: "Call plan again."}
	if data, err := os.ReadFile(filepath.Join(planDir, runConsumedFile)); err == nil {
		if id := strings.TrimSpace(string(data)); reRunID.MatchString(id) {
			e.Details = map[string]interface{}{"run_id": id}
		}
	}
	return e
}

func planAgain(plan runRecord) string {
	if plan.Destroy {
		return fmt.Sprintf("Call plan with env %q and destroy true.", plan.Env)
	}
	return fmt.Sprintf("Call plan with env %q.", plan.Env)
}

// runRequest is what a caller wants to run.
type runRequest struct {
	Env     string
	Kind    runKind
	Destroy bool
	// AllowCommentLoss is runRecord.AllowCommentLoss.
	AllowCommentLoss bool
	// Confirmed is runRecord.Confirmed.
	Confirmed bool
	// AppliesRun is the run of the plan to deploy.
	AppliesRun string
}

// start starts a run in a worker process and returns when the worker holds the
// environment's lock or has ended, at the latest after runStartGrace. The run
// is then still starting and status follows it. An environment that is busy is
// an operation_running error, and leaves no run behind.
//
// The end of ctx ends the waiting and not the run.
func (s *runStore) start(ctx context.Context, req runRequest) (runState, error) {
	if err := validEnvName(req.Env); err != nil {
		return runState{}, err
	}
	switch req.Kind {
	case runPlan:
	case runDeploy:
		if !applySurvivesWorker {
			return runState{}, &toolError{Code: codeUnsupportedPlatform,
				Message:  "deploy and destroy are not available through this server on Windows",
				NextStep: "A person can run meroku in a terminal and deploy from there."}
		}
		if _, err := s.read(req.AppliesRun); err != nil {
			return runState{}, planNotFound()
		}
	default:
		return runState{}, fmt.Errorf("unknown kind of run %q", req.Kind)
	}
	if err := s.prepareRunsDir(ctx); err != nil {
		return runState{}, err
	}

	now := s.now()
	rec := runRecord{
		Format: runFormat, ID: newRunID(req.Env, now), Env: req.Env, Kind: req.Kind, Destroy: req.Destroy,
		AllowCommentLoss: req.AllowCommentLoss, Confirmed: req.Confirmed, AppliesRun: req.AppliesRun,
		Status: runStarting, Version: s.version, StartedAt: now.UTC(),
	}
	if _, _, ok := parseRunID(rec.ID); !ok {
		return runState{}, fmt.Errorf("the environment name %q is too long for a run", req.Env)
	}
	dir, err := s.dir(rec.ID)
	if err != nil {
		return runState{}, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return runState{}, fmt.Errorf("creating the run directory: %w", err)
	}
	err = writePrivateFile(filepath.Join(dir, runWorkerLockFile), nil)
	if err == nil {
		err = s.write(rec)
	}
	if err != nil {
		os.RemoveAll(dir)
		return runState{}, err
	}
	exited, err := s.launch(s.root, rec.ID)
	if err != nil {
		os.RemoveAll(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return runState{}, serverOutdatedError()
		}
		return runState{}, fmt.Errorf("starting the worker process: %w", err)
	}
	st, err := s.waitForStart(ctx, rec.ID, exited)
	if err == nil && neverHadTheEnv(st.runRecord) {
		os.RemoveAll(dir)
		return runState{}, st.Error
	}
	return st, err
}

func serverOutdatedError() *toolError {
	return &toolError{Code: codeServerOutdated, Message: "meroku was upgraded while this server was running",
		NextStep: "Restart the MCP server, then try again."}
}

func (s *runStore) waitForStart(ctx context.Context, id string, exited <-chan struct{}) (runState, error) {
	limit := time.NewTimer(runStartGrace)
	defer limit.Stop()
	tick := time.NewTicker(runPollInterval / 4)
	defer tick.Stop()
	for {
		st, err := s.status(id)
		if err != nil || st.Status != runStarting {
			return st, err
		}
		select {
		case <-ctx.Done():
			return st, nil
		case <-limit.C:
			return st, nil
		case <-exited:
			return s.recordFailedStart(id)
		case <-tick.C:
		}
	}
}

// recordFailedStart ends a run whose worker process has exited. The worker has
// normally written how it ended.
func (s *runStore) recordFailedStart(id string) (runState, error) {
	dir, err := s.dir(id)
	if err != nil {
		return runState{}, err
	}
	// Whoever still writes the record holds the lock.
	lock, err := filelock.Acquire(filepath.Join(dir, runWorkerLockFile), runLockWait)
	if err != nil {
		return s.status(id)
	}
	defer lock.Release()
	rec, err := s.read(id)
	if err != nil {
		return runState{}, err
	}
	if !rec.Status.ended() {
		crash := crashError(dir)
		if crash == nil && rec.Status == runStarting {
			crash = &toolError{Code: codeInternal, Message: "the worker process ended before it began", NextStep: "Try again."}
		}
		rec.endDead(crash)
		rec.EndedAt = s.now().UTC()
		if err := s.write(rec); err != nil {
			return runState{}, err
		}
		_ = removeFile(filepath.Join(dir, runCrashFile)) // or clean does it
	}
	return s.status(id)
}

// wait follows run id until it has ended, for at most limit, and returns its
// last state. poll, when given, gets every state that is read. The end of ctx
// ends the waiting and not the run.
func (s *runStore) wait(ctx context.Context, id string, limit time.Duration, poll func(runState)) (runState, error) {
	end := time.NewTimer(limit)
	defer end.Stop()
	tick := time.NewTicker(runPollInterval)
	defer tick.Stop()
	for {
		st, err := s.status(id)
		if err != nil {
			return st, err
		}
		if poll != nil {
			poll(st)
		}
		if st.Status.ended() {
			return st, nil
		}
		select {
		case <-ctx.Done():
			return st, nil
		case <-end.C:
			return st, nil
		case <-tick.C:
		}
	}
}

// cancel asks run id to stop. requested is false for a run that has ended.
func (s *runStore) cancel(id string) (st runState, requested bool, err error) {
	st, err = s.status(id)
	if err != nil || st.Status.ended() {
		return st, false, err
	}
	dir, err := s.dir(id)
	if err != nil {
		return st, false, err
	}
	if err := os.WriteFile(filepath.Join(dir, runCancelFile), nil, 0o600); err != nil {
		return st, false, err
	}
	st, err = s.status(id)
	return st, true, err
}

// prepareRunsDir makes the directory of the runs ready for files that hold
// secrets.
func (s *runStore) prepareRunsDir(ctx context.Context) error { return s.preparePrivateDir(ctx, "runs") }

// preparePrivateDir creates the directory name in .meroku, makes git ignore it,
// and refuses to go on when git already tracks something in it.
func (s *runStore) preparePrivateDir(ctx context.Context, name string) error {
	if _, err := ensureMerokuDir(s.root); err != nil {
		return err
	}
	dir, shown := filepath.Join(s.root, ".meroku", name), ".meroku/"+name
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	ignore := filepath.Join(dir, ".gitignore")
	if data, err := os.ReadFile(ignore); err != nil || string(data) != "*\n" {
		if err := writePrivateFile(ignore, []byte("*\n")); err != nil {
			return fmt.Errorf("writing %s: %w", ignore, err)
		}
	}

	ctx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	cmd := exec.CommandContext(ctx, "git", "ls-files", "--", shown)
	cmd.Dir = s.root
	cmd.Env = childEnv()
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.Is(err, exec.ErrNotFound) || errors.As(err, &exit) && ctx.Err() == nil {
		return nil // no git, or not a repository
	}
	if err != nil {
		return fmt.Errorf("asking git whether it tracks %s: %w", dir, err)
	}
	if files := strings.Fields(string(out)); len(files) > 0 {
		return &toolError{
			Code:     codeRunsDirTracked,
			Message:  fmt.Sprintf("git tracks %d file(s) in %s, where meroku keeps files that hold secrets", len(files), shown),
			NextStep: "A person has to run this in the project directory and commit the result: git rm -r --cached " + shown,
		}
	}
	return nil
}

// cleanIdle cleans up the runs of every environment on which nothing runs.
func (s *runStore) cleanIdle() error {
	ids, err := s.ids("")
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var problems []error
	for _, id := range ids {
		env, _, _ := parseRunID(id)
		if seen[env] {
			continue
		}
		seen[env] = true
		lock, err := acquireEnvLock(s.root, env, envLockOwner{Surface: "mcp"}, 0)
		if errors.Is(err, filelock.ErrLocked) {
			continue
		}
		if err == nil {
			err = s.clean(env, "")
			lock.release()
		}
		problems = append(problems, err)
	}
	return errors.Join(problems...)
}

// clean records how the dead runs of env ended, deletes the files that hold
// secrets once nothing needs them, and removes old runs. The caller holds the
// environment's lock, for run current if that is not empty. The plan that
// current applies is kept.
func (s *runStore) clean(env, current string) error {
	ids, err := s.ids(env)
	if err != nil {
		return err
	}
	needed := map[string]bool{current: true}
	if rec, err := s.read(current); err == nil {
		needed[rec.AppliesRun] = true
	}
	var problems []error
	kept, havePlan := 0, false
	for _, id := range ids {
		dir, err := s.dir(id)
		if err != nil {
			continue
		}
		if id != current {
			lock, err := filelock.Acquire(filepath.Join(dir, runWorkerLockFile), 0)
			if err != nil {
				kept++
				continue // its worker is starting or has just ended
			}
			usable, remove, err := s.cleanRun(id, dir)
			lock.Release()
			problems = append(problems, err)
			// The newest plan that can be deployed outlives any number of
			// refused deploys.
			if usable && !havePlan {
				havePlan, needed[id] = true, true
			}
			if remove || kept >= runsKept && !needed[id] {
				problems = append(problems, os.RemoveAll(dir))
				continue
			}
		}
		kept++
	}
	return errors.Join(append(problems, s.dropUnmaskedOutput(env))...)
}

// cleanRun cleans up one run whose worker is not alive. usable reports a plan
// that can still be deployed, remove a run that says nothing.
func (s *runStore) cleanRun(id, dir string) (usable, remove bool, err error) {
	if err := removeRawFiles(dir); err != nil {
		return false, false, err
	}
	rec, err := s.read(id)
	if err != nil {
		_, created, _ := parseRunID(id)
		if s.now().Sub(created) < time.Minute {
			return false, false, nil // its record is about to be written
		}
		return false, false, errors.Join(removeFile(filepath.Join(dir, runCrashFile)), removeFile(filepath.Join(dir, runPlanFile)))
	}
	if !rec.Status.ended() {
		if rec.Status == runStarting && s.now().Sub(rec.StartedAt) < runStartGrace {
			return false, false, nil
		}
		rec.endDead(crashError(dir))
		rec.EndedAt = s.now().UTC()
		if err := s.write(rec); err != nil {
			return false, false, err
		}
	}
	if err := removeFile(filepath.Join(dir, runCrashFile)); err != nil {
		return false, false, err
	}
	if s.checkPlanUsable(rec, rec.Destroy) == nil {
		return true, false, nil
	}
	return false, neverHadTheEnv(rec), removeFile(filepath.Join(dir, runPlanFile))
}

func runFileExists(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

const unmaskedDirName = "unmasked"

// unmaskedOutputPath is where the output of Terraform goes that run id could not
// mask. It is not with the runs, whose files are for tools to read.
func (s *runStore) unmaskedOutputPath(id string) string {
	return filepath.Join(s.root, ".meroku", unmaskedDirName, id+".log")
}

// keepUnmaskedOutput keeps Terraform's raw output of run id for a person to
// read, and returns its path from the project directory. It keeps nothing where
// git could take it.
func (s *runStore) keepUnmaskedOutput(ctx context.Context, id string) (string, error) {
	dir, err := s.dir(id)
	if err != nil {
		return "", err
	}
	var output []byte
	for _, name := range []string{tfStdoutRawFile, tfStderrRawFile} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		output = append(output, data...)
	}
	if err := s.preparePrivateDir(ctx, unmaskedDirName); err != nil {
		return "", err
	}
	path := s.unmaskedOutputPath(id)
	if err := writePrivateFile(path, output); err != nil {
		return "", err
	}
	return projectPath(s.root, path), nil
}

// dropUnmaskedOutput deletes the raw output that runs of env have kept for a
// person, once it is a day old or its run is gone.
func (s *runStore) dropUnmaskedOutput(env string) error {
	entries, err := os.ReadDir(filepath.Dir(s.unmaskedOutputPath("")))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var problems []error
	for _, e := range entries {
		id := strings.TrimSuffix(e.Name(), ".log")
		of, _, ok := parseRunID(id)
		if !ok || of != env {
			continue
		}
		info, err := e.Info()
		if err == nil && s.now().Sub(info.ModTime()) < unmaskedOutputKept && runFileExists(filepath.Join(s.runsDir(), id), runRecordFile) {
			continue
		}
		problems = append(problems, removeFile(s.unmaskedOutputPath(id)))
	}
	return errors.Join(problems...)
}

func removeRawFiles(dir string) error {
	return errors.Join(removeFile(filepath.Join(dir, tfStdoutRawFile)), removeFile(filepath.Join(dir, tfStderrRawFile)))
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
