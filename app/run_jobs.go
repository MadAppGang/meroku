package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// The jobs of a run: planning the next stage of a deploy or a destroy, and
// applying a plan that was made. Both hold the environment's lock, which their
// worker has taken.

func init() {
	runJobs[runPlan] = planJob
	runJobs[runDeploy] = deployJob
	checkPlanBeforeRun = checkPlanCurrent
}

const (
	codePlanTooLarge = "plan_too_large"

	// planAnswerChars is the largest answer about a plan. A client that cuts it
	// would hide changes.
	planAnswerChars = 400_000

	diagnosticsShown     = 20
	diagnosticChars      = 4_000
	failureMessageChars  = 6_000
	runAfterApplyTimeout = 2 * time.Minute
)

// planJob plans the first stage that is due and records what the plan was made
// from. The plan_id exists only once the summary is complete.
func planJob(ctx context.Context, r *runHandle) error {
	rec, root := r.info(), r.store.root
	if err := r.phase("preparing"); err != nil {
		return err
	}
	// Generating reads these directories, so their state comes first.
	var made planInputs
	if err := made.readSources(root, rec.Env); err != nil {
		return err
	}
	p, err := prepareEnv(ctx, root, rec.Env, deployPolicy{Destroy: rec.Destroy, AllowCommentLoss: rec.AllowCommentLoss, Child: r.terraform(), Say: r.say}, os.Stdout)
	defer p.Close()
	if len(p.YAML.Data) > 0 {
		if maskErr := r.maskEnvFile(p.YAML.Data); maskErr != nil {
			return maskErr
		}
	}
	if err != nil {
		return p.toolError(err)
	}
	made.YAML = yamlSum(root, p.YAML)
	if err := made.readEnvDir(root, rec.Env); err != nil {
		return err
	}
	fp, err := readPlanTarget(p.Env)
	if err != nil {
		return p.toolError(err)
	}
	read, err := r.readState(ctx, p)
	if err != nil {
		return p.toolError(err)
	}
	if err := fp.recordState(read); err != nil {
		return p.toolError(err)
	}

	if err := r.phase("finding the next stage"); err != nil {
		return err
	}
	s, err := nextStage(ctx, p, rec.Destroy)
	if err != nil {
		return p.toolError(err)
	}
	if err := r.update(func(rec *runRecord) { rec.Stage = s.Name }); err != nil {
		return err
	}
	var withStage planInputs
	if err := withStage.readEnvDir(root, rec.Env); err != nil {
		return err
	}
	made.Stage = withStage.Stage

	var uploads []planUpload
	planning := time.Now()
	summary := runPlanSummary{}
	summary.MoreStages, summary.Migrated, summary.MigrationNotes = s.More, p.Migrated, p.MigrationNotes
	if appliesTerraformPlan(s.Name) {
		if err := r.phase("planning"); err != nil {
			return err
		}
		if uploads, err = planWithTerraform(ctx, r, p, s, &summary); err != nil {
			return err
		}
		if fp.PlanFile, err = sumOfFile(r.planFile()); err != nil {
			return err
		}
	} else {
		fp.Items = itemsDigest(s.Items)
		for _, item := range s.Items {
			item.Name = r.mask.address(item.Name)
			summary.Items = append(summary.Items, item)
		}
	}
	summary.NeedsConfirm = summary.NeedsConfirm || s.Confirm
	if err := addWarnings(r, p, rec.Destroy, &summary); err != nil {
		return err
	}
	if err := checkAnswerSize(rec.Env, summary); err != nil {
		return err
	}

	now, err := readPlanInputs(root, rec.Env)
	if err != nil {
		return err
	}
	replaced, err := now.addUploads(root, uploads, made, planning)
	if err != nil {
		return err
	}
	if len(replaced) > 0 {
		return planStaleError(rec, []string{staleArchives}, replaced, nil)
	}
	made.Archives, made.Hidden = now.Archives, now.Hidden
	if changed, files := now.changedSince(made); len(changed) > 0 {
		return planStaleError(rec, changed, files, nil)
	}
	rec.Fingerprint = fp
	if err := checkPlanTarget(ctx, p, rec); err != nil {
		return err
	}
	made.record(&fp)

	if err := r.saveInputs(made); err != nil {
		return err
	}
	if err := r.update(func(rec *runRecord) {
		rec.Fingerprint, rec.NeonPhase, rec.NeonConnections = fp, s.NeonPhase, p.NeonConnections
	}); err != nil {
		return err
	}
	if err := r.checkCancel(); err != nil {
		return err
	}
	_, err = r.saveSummary(summary)
	return err
}

// readState returns the version of the state, and makes the run mask the
// secrets that the state holds.
func (r *runHandle) readState(ctx context.Context, p *preparedEnv) (stateVersionRead, error) {
	data, read, err := readTerraformStateObject(ctx, p.Env)
	if err != nil {
		return read, err
	}
	secrets, err := secretsOfState(data)
	if err != nil {
		return read, err
	}
	r.mask.add(secrets)
	return read, nil
}

// appliesTerraformPlan reports a stage that applies a saved Terraform plan. The
// others do what their items say.
func appliesTerraformPlan(s planStage) bool { return s != stageStateBackend && s != stageNeonRelease }

func itemsDigest(items []stageItem) string {
	data, _ := json.Marshal(items) // strings only
	return sumOf(data)
}

// planWithTerraform saves the Terraform plan of s in the run's directory and
// adds what it does to summary. uploads are the files that the apply uploads.
func planWithTerraform(ctx context.Context, r *runHandle, p *preparedEnv, s stage, summary *runPlanSummary) (uploads []planUpload, err error) {
	if len(p.NeonConnections) > 0 {
		ctx = withNeonCredentials(ctx, true)
	}
	o := s.planOptions(p.Dir)
	o.PlanFile, o.JSON, o.tfChildOptions = r.planFile(), true, r.terraform()

	var found []DiagnosticInfo
	var said []string
	// At the return, when the secrets of the plan are known.
	defer func() { r.say(said) }()
	refreshed := 0
	run, err := runPlanProcess(ctx, o, func(l tfLine) {
		if l.Stderr {
			said = append(said, l.Text)
			return
		}
		msg := decodeTerraformEvent(l.Text)
		if msg.Diagnostic != nil {
			found = append(found, *msg.Diagnostic)
			return
		}
		if msg.Type == "refresh_complete" && msg.Hook != nil && msg.Hook.Resource != nil {
			refreshed++
			_ = r.progress(refreshed, 0, msg.Hook.Resource.Addr) // shown only
		}
		said = append(said, msg.Message)
	})
	r.recordDiagnostics(found)
	if err != nil {
		return nil, terraformFailure(ctx, r, p, "plan", run, leftOut{}, err)
	}

	data, err := showPlanJSON(ctx, p.Dir, o.PlanFile)
	if err != nil {
		return nil, err
	}
	if _, err := r.maskPlan(data); err != nil {
		return nil, err
	}
	// Before the values are masked: a path can be one of them.
	if uploads, err = uploadsOfPlan(p.Dir, data); err != nil {
		return nil, err
	}
	uploads = slices.DeleteFunc(uploads, func(u planUpload) bool {
		if u.Path != "" {
			return false
		}
		p.Warnings = append(p.Warnings, fmt.Sprintf("only the apply knows the path in %s of %s, so meroku cannot check whether that file is there, or changes before the deploy.",
			u.Attribute, r.mask.address(u.Address)))
		return true
	})
	for i := range uploads {
		uploads[i].Address = r.mask.address(uploads[i].Address)
	}
	plan, err := decodePlan(data, o.PlanFile)
	if err != nil {
		return nil, err
	}
	r.mask.plan(&plan)
	summary.planReport = summarizePlan(plan)
	summary.Values = valuesOfPlan(plan, summary.Details)
	return uploads, nil
}

// valuesOfPlan are the values of the changed attributes, one entry for each of
// details. The plan is masked.
func valuesOfPlan(plan TerraformPlanVisual, details []planChangeDetail) []planResourceValues {
	byAddress := make(map[string]ResourceChange, len(plan.ResourceChanges))
	for _, rc := range plan.ResourceChanges {
		byAddress[planAddress(rc)] = rc
	}
	out := make([]planResourceValues, 0, len(details))
	for _, d := range details {
		change := byAddress[d.Address].Change
		v := planResourceValues{Address: d.Address, Attributes: []planAttributeValues{}}
		for _, name := range change.Changed {
			a := planAttributeValues{
				Name: name, Before: withRedactedMarker(change.Before[name]), After: withRedactedMarker(change.After[name]),
				AfterUnknown: hasTrue(change.AfterUnknown[name]),
			}
			if c := change.Containers; c != nil && name == containerDefinitionsAttribute {
				a.Containers, a.ContainersNotCompared = thatFit(c.Changes, containerListChars), c.NotCompared
				if len(a.Containers) < len(c.Changes) {
					a.ContainersTotal = len(c.Changes)
				}
			}
			v.Attributes = append(v.Attributes, a)
		}
		out = append(out, v)
	}
	return out
}

// withRedactedMarker is v with the marker of the plan screen replaced by the one
// that a settings change refuses, so that no agent can save a masked value as
// a setting.
func withRedactedMarker(v interface{}) interface{} {
	switch v := v.(type) {
	case string:
		if v == planSensitiveMarker {
			return redactedMarker
		}
	case map[string]interface{}:
		out := make(map[string]interface{}, len(v))
		for key, value := range v {
			out[key] = withRedactedMarker(value)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, value := range v {
			out[i] = withRedactedMarker(value)
		}
		return out
	}
	return v
}

// addWarnings adds what generate would warn about, and the checks that could
// not be made.
func addWarnings(r *runHandle, p *preparedEnv, destroy bool, summary *runPlanSummary) error {
	if !destroy {
		report := collectEnvConfigWarnings(p.Name, defaultWarningInputs(p.Name))
		if report.ConfigError != "" {
			return &toolError{Code: codeValidationFailed, Message: report.ConfigError}
		}
		summary.Warnings = report.Warnings
	}
	for _, text := range p.Warnings {
		summary.Warnings = append(summary.Warnings, ConfigWarning{Code: "not_checked", Item: WarningItem{Kind: WarningKindEnv},
			Title: "A check could not be made", Detail: text})
	}
	for i := range summary.Warnings {
		w := &summary.Warnings[i]
		w.Title, w.Detail = r.mask.text(w.Title), r.mask.text(w.Detail)
	}
	return nil
}

// checkAnswerSize refuses a plan with more changes than a client can show.
func checkAnswerSize(env string, summary runPlanSummary) error {
	answer := summary.planResult
	answer.Details = answer.Details[:min(len(answer.Details), planDetailsShown)]
	data, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	if size := utf8.RuneCount(data); size > planAnswerChars {
		return &toolError{Code: codePlanTooLarge,
			Message:  fmt.Sprintf("the summary of this plan has %d characters, and an agent can be shown %d", size, planAnswerChars),
			NextStep: fmt.Sprintf("A person can deploy %s with meroku in a terminal, which shows every change.", env)}
	}
	return nil
}

// deployJob applies the plan of an earlier run, if everything it was made from
// is still the same.
func deployJob(ctx context.Context, r *runHandle) error {
	rec, root := r.info(), r.store.root
	plan, err := r.store.read(rec.AppliesRun)
	if err != nil || plan.Env != rec.Env {
		return planNotFound()
	}
	if err := r.store.checkPlanUsable(plan, rec.Destroy); err != nil {
		return err
	}
	var summary runPlanSummary
	if _, err := r.store.summary(plan.ID, &summary); err != nil {
		return err
	}
	if (summary.NeedsConfirm || plan.Destroy) && !rec.Confirmed {
		// The plan_id stays out: whoever reads this run may not know the plan.
		e := confirmationRequired("", plan.Destroy, summary)
		e.NextStep = "Show the user what is listed here. When they agree, send the call again with confirm true."
		return e
	}
	if err := r.update(func(rec *runRecord) { rec.Stage = plan.Stage }); err != nil {
		return err
	}
	if err := r.phase("checking the plan"); err != nil {
		return err
	}
	if err := checkPlanFiles(root, plan); err != nil {
		return err
	}
	p, err := loadPreparedEnv(ctx, root, rec.Env, plan.NeonConnections, deployPolicy{Destroy: plan.Destroy, Child: r.terraform(), Say: r.say}, os.Stdout)
	defer p.Close()
	if err != nil {
		return p.toolError(err)
	}
	if err := checkPlanTarget(ctx, p, plan); err != nil {
		return err
	}
	before, err := r.readState(ctx, p)
	if err != nil {
		return p.toolError(err)
	}
	s, err := plannedStage(ctx, p, plan)
	if err != nil {
		return err
	}

	claim := func(change func() error) error {
		if err := checkPlanTarget(ctx, p, plan); err != nil {
			return err
		}
		if err := r.phase("applying"); err != nil {
			return err
		}
		if !appliesTerraformPlan(s.Name) {
			// Its steps are short, and cutting one off leaves a mess. So this is
			// the last moment for a cancel request.
			if err := r.checkCancel(); err != nil {
				return err
			}
			r.settle()
			if ctx.Err() != nil {
				return errRunCancelled
			}
		}
		// Nobody can save the YAML between the check and the first change. A save
		// after it belongs to the next plan.
		lockRoot := root
		if f, err := readProjectEnvFile(root, plan.Env); err == nil {
			lockRoot = f.Root
		}
		return withEnvYAMLLock(lockRoot, func() error {
			if err := checkPlanFiles(root, plan); err != nil {
				return err
			}
			if err := r.consume(); err != nil {
				return err
			}
			return change()
		})
	}
	if !appliesTerraformPlan(s.Name) {
		return applyItems(ctx, r, p, s, claim)
	}

	planFile, err := r.store.planFile(plan.ID)
	if err != nil {
		return err
	}
	a, err := newPlanApply(ctx, r, p, planFile)
	if err != nil {
		return err
	}
	a.claim, a.before = claim, before
	return p.toolError(applyStage(ctx, p, s, stageRunner{Terraform: a.run}))
}

// plannedStage is the stage that plan was made for, if it still consists of the
// same items.
func plannedStage(ctx context.Context, p *preparedEnv, plan runRecord) (stage, error) {
	s := stage{Name: plan.Stage, NeonPhase: plan.NeonPhase}
	switch s.Name {
	case stageStateBackend:
		s.Items = p.BackendMissing
	case stageNeonRelease:
		var err error
		if s.Items, err = neonReleaseItems(ctx, p, plan.NeonPhase); err != nil {
			return s, p.toolError(err)
		}
	default:
		if len(p.BackendMissing) > 0 {
			return s, planStaleError(plan, []string{staleState}, nil, []string{p.BackendMissing[0].Name + " of the state backend is gone"})
		}
		// Terraform wants the variable with the credentials exactly if the plan
		// had it. These stages set it also when there are no connections.
		if p.neon != nil && len(plan.NeonConnections) == 0 && (s.Name == stageMain || s.Name == stageDestroy) {
			return s, p.toolError(p.neon.useConnections(ctx, nil))
		}
		return s, nil
	}
	if itemsDigest(s.Items) != plan.Fingerprint.Items {
		return s, planStaleError(plan, []string{staleStage}, nil, nil)
	}
	return s, nil
}

// giveBackPlan undoes consume. It is for a run that has made sure that nothing
// was changed. The environment's lock keeps other runs from the plan meanwhile.
func (r *runHandle) giveBackPlan() error {
	dir, err := r.store.dir(r.info().AppliesRun)
	if err != nil {
		return err
	}
	if err := removeFile(filepath.Join(dir, runConsumedFile)); err != nil {
		return err
	}
	return r.update(func(rec *runRecord) { rec.Claimed = false })
}

// applyItems does a stage that has no Terraform plan, and records the items
// that were done.
func applyItems(ctx context.Context, r *runHandle, p *preparedEnv, s stage, claim func(change func() error) error) error {
	refused := false
	applyErr := applyStage(ctx, p, s, stageRunner{Claim: func(change func() error) error {
		return claim(func() error {
			err := change()
			refused = refusedByAWS(err)
			return err
		})
	}})
	if refused {
		if err := r.giveBackPlan(); err != nil {
			return errors.Join(applyErr, err)
		}
		var known *toolError
		errors.As(awsToolError(p.Env, applyErr), &known)
		failed := *known
		failed.Message = strings.TrimRight(failed.Message, ". \n") + ". Nothing was changed, and the plan can still be deployed."
		if failed.NextStep == "" {
			failed.NextStep = "Correct the cause, then send the same call again."
		}
		return &failed
	}
	if !r.info().Claimed {
		return p.toolError(applyErr)
	}
	after, stop := context.WithTimeout(context.WithoutCancel(ctx), runAfterApplyTimeout)
	defer stop()

	action, done := "create", s.Items
	if s.Name == stageNeonRelease {
		action = string(planForget)
	}
	if applyErr != nil {
		var err error
		if done, err = itemsDone(after, r, p, s); err != nil {
			done = nil
			_ = r.event(runEvent{Type: runEventNote, Message: fmt.Sprintf("It is not known which items were done: %v", err)})
		}
	}
	for _, item := range done {
		if err := r.event(runEvent{Type: runEventResource, Address: item.Name, Action: action, State: runResourceDone}); err != nil {
			return errors.Join(applyErr, err)
		}
	}
	if err := p.checkStateSaved(after); err != nil {
		return err
	}
	if applyErr == nil {
		return nil
	}

	err := p.toolError(applyErr)
	var known *toolError
	if !errors.As(err, &known) {
		if s.Name == stageStateBackend {
			errors.As(awsToolError(p.Env, err), &known)
		} else {
			known = &toolError{Code: codeTerraformFailed, Message: err.Error()}
		}
	}
	failed := *known
	failed.Message = fmt.Sprintf("%s. %d of %d items were done before that.", strings.TrimRight(failed.Message, ". \n"), len(done), len(s.Items))
	if failed.NextStep == "" {
		failed.NextStep = planAgain(r.info()) + " It shows what is left."
	}
	return &failed
}

// itemsDone are the items of s that are done, from what AWS or the state says
// now.
func itemsDone(ctx context.Context, r *runHandle, p *preparedEnv, s stage) ([]stageItem, error) {
	var left func(stageItem) bool
	if s.Name == stageStateBackend {
		missing, err := missingStateBackend(ctx, p.Env)
		if err != nil {
			return nil, err
		}
		left = func(item stageItem) bool { return slices.Contains(missing, item) }
	} else {
		data, _, err := readTerraformStateObject(ctx, p.Env)
		if err != nil {
			return nil, err
		}
		inState, err := terraformStateAddresses(data)
		if err != nil {
			return nil, err
		}
		// An object in Neon has no change of its own to look for.
		left = func(item stageItem) bool { return item.Kind != itemStateAddress || inState[item.Name] }
	}
	return slices.DeleteFunc(slices.Clone(s.Items), left), nil
}

// planApply applies a saved Terraform plan and records what it does.
type planApply struct {
	r        *runHandle
	p        *preparedEnv
	planFile string
	// claim checks the plan and uses it up right before the start of Terraform.
	claim func(change func() error) error
	// before is the state that the plan was made for.
	before stateVersionRead

	// total counts the operations of the plan: a replacement is two.
	total int
	// quiet are the changes that Terraform makes without reporting them.
	quiet []appliedResource
	// newSecrets are the resources that get sensitive values which nobody knows
	// before the apply, by address.
	newSecrets map[string]newSecret
	// unsaved are those of newSecrets whose new values the state does not have.
	unsaved map[string]bool

	done    int
	changed map[string]bool   // created or updated, by address
	open    map[string]string // action by address, started and not ended
	failed  []appliedResource
	found   []DiagnosticInfo
	said    []saidLine
	started bool
}

// saidLine is a line of Terraform about a resource, or about none.
type saidLine struct{ Address, Text string }

func newPlanApply(ctx context.Context, r *runHandle, p *preparedEnv, planFile string) (*planApply, error) {
	data, err := showPlanJSON(ctx, p.Dir, planFile)
	if err != nil {
		return nil, err
	}
	a := &planApply{r: r, p: p, planFile: planFile, open: map[string]string{}, changed: map[string]bool{}}
	if a.newSecrets, err = r.maskPlan(data); err != nil {
		return nil, err
	}
	plan, err := decodePlan(data, planFile)
	if err != nil {
		return nil, err
	}
	for _, rc := range plan.ResourceChanges {
		switch classifyActions(rc.Change.Actions) {
		case planCreate, planUpdate, planDelete:
			a.total++
		case planReplace:
			a.total += 2
		case planForget:
			a.quiet = append(a.quiet, appliedResource{rc.Address, string(planForget)})
		}
		if rc.Change.Importing != nil {
			a.quiet = append(a.quiet, appliedResource{rc.Address, string(planImport)})
		}
	}
	return a, nil
}

// run claims the plan and applies it. Terraform's command is ready when the
// claim comes, so that nothing slow stands between the claim and the start.
func (a *planApply) run(ctx context.Context, o planOptions) error {
	child := a.r.terraform()
	start := child.Start
	child.Start = func(cmd *exec.Cmd) error {
		return a.claim(func() error { return start(cmd) })
	}
	run, err := runApplyProcess(ctx, applyOptions{Dir: o.Dir, PlanFile: a.planFile, OnStarted: func() { a.started = true },
		tfChildOptions: child}, nil, a.onEvent)
	a.r.settle()
	if !a.started {
		if a.r.info().Claimed {
			err = errors.Join(err, a.r.giveBackPlan())
		}
		return err
	}
	after, stop := context.WithTimeout(context.WithoutCancel(ctx), runAfterApplyTimeout)
	defer stop()

	// The apply can have made secrets, and its messages can quote them.
	state := a.learnSecrets(after, run)
	left := leftOut{hides: a.hides}
	if err != nil && left.anyOf(run) && !isStateLockRefusal(run) { // that one has a message of meroku
		left.note = a.keepOutput(after)
	}
	a.r.say(a.shownLines(left.note))
	a.r.recordDiagnostics(left.diagnostics(a.found))
	a.recordQuiet(state)

	if err := a.p.checkStateSaved(after); err != nil {
		return err
	}
	if slices.ContainsFunc(run.Errors, isStateNotSaved) {
		return &toolError{Code: codeStateNotSaved,
			Message:  fmt.Sprintf("Terraform could not store the state of %s after the apply: %s", a.p.Name, left.withNote(left.text(run))),
			NextStep: "A person has to compare the state with AWS before anything else is planned: it lacks what this run has changed."}
	}
	if err == nil {
		return nil
	}
	if a.done == 0 && len(a.open) == 0 && len(a.failed) == 0 && isStateLockRefusal(run) {
		// Terraform takes the lock before anything else.
		if err := a.r.giveBackPlan(); err != nil {
			return err
		}
	}
	return a.failure(after, run, left, err)
}

// hides reports that a text about address can quote a secret that nobody
// knows. A text about no resource can be about any of them.
func (a *planApply) hides(address string) bool {
	if address == "" {
		return len(a.unsaved) > 0
	}
	return a.unsaved[address]
}

// shownLines are the lines for the log, with note at the end if it is not empty.
func (a *planApply) shownLines(note string) []string {
	var out []string
	for _, l := range a.said {
		if a.hides(l.Address) {
			l.Text = strings.TrimPrefix(l.Address+": "+textLeftOut, ": ")
		}
		out = append(out, l.Text)
	}
	if note != "" {
		out = append(out, note)
	}
	return out
}

// keepOutput keeps the output that nobody can mask for a person, and says so.
func (a *planApply) keepOutput(ctx context.Context) string {
	const why = "What Terraform said is left out where it can quote a new sensitive value: the state does not have the value, so it cannot be masked."
	path, err := a.r.store.keepUnmaskedOutput(ctx, a.r.info().ID)
	if err != nil {
		return fmt.Sprintf("%s The output was not kept either: %v", why, err)
	}
	return fmt.Sprintf("%s A person can read all of it in %s in the project directory. The file can hold secrets. meroku deletes it once it is a day old, but only when the next plan, deploy or destroy of %s or the MCP server starts.",
		why, path, a.p.Name)
}

const textLeftOut = "(left out)"

// leftOut is what may not be shown of a failed command. The zero value is
// nothing.
type leftOut struct {
	hides func(address string) bool
	// note stands for the errors that are left out, and is empty without any.
	note string
}

// anyOf reports whether an error of run is left out. What Terraform wrote to
// stderr is an error about no resource, also beside the errors that it reported.
func (l leftOut) anyOf(run tfRun) bool {
	return l.hides("") && strings.TrimSpace(run.Stderr) != "" || slices.ContainsFunc(run.Errors, func(d DiagnosticInfo) bool { return l.hides(d.Address) })
}

// text is what Terraform said about a failure, without what is left out.
func (l leftOut) text(run tfRun) string {
	if l.note != "" {
		run.Errors = slices.DeleteFunc(slices.Clone(run.Errors), func(d DiagnosticInfo) bool { return l.hides(d.Address) })
		if len(run.Errors) == 0 {
			return ""
		}
	}
	return failureText(run)
}

func (l leftOut) withNote(text string) string { return strings.TrimSpace(text + "\n" + l.note) }

// diagnostics are the errors and warnings, some without what the provider wrote.
func (l leftOut) diagnostics(found []DiagnosticInfo) []DiagnosticInfo {
	out := slices.Clone(found)
	for i, d := range out {
		if l.hides != nil && l.hides(d.Address) {
			out[i] = DiagnosticInfo{Severity: d.Severity, Summary: textLeftOut, Address: d.Address, Range: d.Range}
		}
	}
	return out
}

func (a *planApply) onEvent(msg TerraformJSONMessage) {
	if msg.Diagnostic != nil {
		a.found = append(a.found, *msg.Diagnostic)
		return
	}
	if msg.Type != tfEventText && msg.Type != "apply_progress" && msg.Message != "" {
		line := saidLine{Text: msg.Message}
		if msg.Hook != nil && msg.Hook.Resource != nil {
			line.Address = msg.Hook.Resource.Addr
		}
		a.said = append(a.said, line)
	}
	if msg.Hook == nil || msg.Hook.Resource == nil {
		return
	}
	address, action := msg.Hook.Resource.Addr, normalizeAction(msg.Hook.Action)
	e := runEvent{Type: runEventResource, Address: address, Action: action}
	switch msg.Type {
	case "apply_start":
		if classifyActions([]string{action}) == planNone || action == "noop" {
			return
		}
		a.open[address] = action
		e.State = runResourceStarted
	case "apply_complete", "apply_errored":
		started, ok := a.open[address]
		if !ok {
			return
		}
		delete(a.open, address)
		e.Action, e.State = started, runResourceDone
		if msg.Type == "apply_errored" {
			e.State = runResourceFailed
			a.failed = append(a.failed, appliedResource{address, started})
		} else {
			a.done++
			a.changed[address] = a.changed[address] || started != "delete"
		}
	default:
		return
	}
	// The apply goes on when a line cannot be written.
	_ = a.r.event(e)
	_ = a.r.progress(a.done, max(a.total, a.done), address)
}

// learnSecrets makes the run mask the secrets of the state as it is after the
// apply, and finds the resources whose new ones are in no state.
func (a *planApply) learnSecrets(ctx context.Context, run tfRun) (state []byte) {
	a.unsaved = map[string]bool{}
	for address := range a.newSecrets {
		a.unsaved[address] = true
	}
	// last: data is the state that Terraform had at its end.
	learn := func(data []byte, last bool) {
		secrets, err := secretsOfState(data)
		if err != nil {
			return
		}
		instances, err := terraformStateInstances(data)
		if err != nil {
			return
		}
		state = data
		a.r.mask.add(secrets)
		for address, secret := range a.newSecrets {
			// The state had an object that is only changed before, with its old
			// values. One that could not be created can be there without them.
			if secret.Created && secret.savedIn(instances[address]) ||
				!secret.Created && last && a.changed[address] && instances[address] != nil {
				delete(a.unsaved, address)
			}
		}
	}
	if data, read, err := readTerraformStateObject(ctx, a.p.Env); err == nil {
		changed := read.Exists != a.before.Exists || read.Serial != a.before.Serial || read.Lineage != a.before.Lineage
		learn(data, changed && run.ExitCode >= 0 && !slices.ContainsFunc(run.Errors, isStateNotSaved))
	}
	if data, err := os.ReadFile(filepath.Join(a.p.Dir, "errored.tfstate")); err == nil {
		learn(data, true)
	}
	return state
}

// recordQuiet records the imports and releases that the new state shows.
func (a *planApply) recordQuiet(state []byte) {
	if len(a.quiet) == 0 || len(state) == 0 {
		return
	}
	inState, err := terraformStateAddresses(state)
	if err != nil {
		return
	}
	for _, q := range a.quiet {
		if inState[q.Address] == (q.Action == string(planImport)) {
			_ = a.r.event(runEvent{Type: runEventResource, Address: q.Address, Action: q.Action, State: runResourceDone})
		}
	}
}

// failure is the error of an apply that did not succeed: Terraform's message,
// what it failed on and what was done before that.
func (a *planApply) failure(ctx context.Context, run tfRun, left leftOut, err error) error {
	err = terraformFailure(ctx, a.r, a.p, "apply", run, left, err)
	var known *toolError
	if !errors.As(err, &known) || known.Code != codeTerraformFailed {
		return err
	}
	known.Message = fmt.Sprintf("%s\n%d of %d changes were made before that.", known.Message, a.done, max(a.total, a.done))
	if len(a.failed) > 0 {
		known.Details["failed"] = a.changes(a.failed)
	}
	if len(a.open) > 0 {
		unfinished := []appliedResource{}
		for _, address := range slices.Sorted(maps.Keys(a.open)) {
			unfinished = append(unfinished, appliedResource{address, a.open[address]})
		}
		known.Details["unfinished"] = a.changes(unfinished)
	}
	known.NextStep = "What was applied stays. Correct the cause that Terraform names. " + planAgain(a.r.info()) + " It shows what is left."
	if left.note != "" {
		known.NextStep = "What was applied stays. A person has to read what is left out in Terraform's output, as the message says. After every cause is corrected: " + planAgain(a.r.info())
	}
	owner := ""
	if n := normalizeNeon(a.p.Env.Neon); n != nil {
		owner = n.OwnerRole
	}
	if remedy := neonRoleInUseRemedy(failureText(run), owner); remedy != "" {
		known.NextStep = remedy + planAgain(a.r.info())
	}
	return known
}

func (a *planApply) changes(list []appliedResource) []map[string]interface{} {
	out := []map[string]interface{}{}
	for _, c := range list {
		out = append(out, map[string]interface{}{"address": c.Address, "action": c.Action})
	}
	return out
}

// recordDiagnostics adds Terraform's errors and warnings to the run's events.
func (r *runHandle) recordDiagnostics(found []DiagnosticInfo) {
	for _, d := range found[:min(len(found), diagnosticsShown)] {
		shown := r.shownDiagnostic(d)
		_ = r.event(runEvent{Type: runEventDiagnostic, Diagnostic: &shown}) // the error of the run has them too
	}
	if more := len(found) - diagnosticsShown; more > 0 {
		_ = r.event(runEvent{Type: runEventNote, Message: fmt.Sprintf("Terraform reported %d more errors and warnings.", more)})
	}
}

// shownDiagnostic is d masked, and then cut: the half of a secret would not be
// recognised.
func (r *runHandle) shownDiagnostic(d DiagnosticInfo) runDiagnostic {
	d.Detail = withoutCredentials(d.Detail)
	out := r.mask.diagnostic(d)
	out.Summary, out.Detail = cutText(out.Summary, diagnosticChars), cutText(out.Detail, diagnosticChars)
	return out
}

func cutText(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit]) + " (cut)"
}

func errorsOf(found []DiagnosticInfo) []DiagnosticInfo {
	return slices.DeleteFunc(slices.Clone(found), func(d DiagnosticInfo) bool { return d.Severity != "error" })
}

// failureText is what Terraform said about a failure.
func failureText(run tfRun) string {
	var lines []string
	for _, d := range run.Errors {
		lines = append(lines, strings.TrimSpace(strings.TrimRight(d.Summary, ". ")+". "+strings.TrimSpace(d.Detail)))
	}
	if len(lines) == 0 {
		if tail := strings.TrimSpace(lastLines(withoutCredentials(run.Stderr), 12)); tail != "" {
			lines = append(lines, tail)
		} else if run.ExitCode < 0 {
			lines = append(lines, "it was ended by a signal")
		} else {
			lines = append(lines, fmt.Sprintf("it ended with exit code %d and no message", run.ExitCode))
		}
	}
	return withoutCredentials(strings.Join(lines, "\n"))
}

func isStateLockRefusal(run tfRun) bool {
	return strings.Contains(failureText(run), "Error acquiring the state lock")
}

func isStateNotSaved(d DiagnosticInfo) bool {
	for _, summary := range []string{"Failed to save state", "Failed to persist state", "Failed to create local state file"} {
		if strings.HasPrefix(d.Summary, summary) {
			return true
		}
	}
	return false
}

// terraformFailure is the error for a Terraform command that failed. err is
// what running it returned.
func terraformFailure(ctx context.Context, r *runHandle, p *preparedEnv, command string, run tfRun, left leftOut, err error) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err // it did not run, or was not started after a cancel request
	}
	text := failureText(run)
	switch {
	case isStateLockRefusal(run):
		if err := p.checkStateLock(context.WithoutCancel(ctx)); err != nil {
			return err
		}
		return &toolError{Code: codeStateLocked, Message: fmt.Sprintf("another operation held the lock of the Terraform state of %s", p.Name),
			NextStep: "Try again."}
	case strings.Contains(text, "Saved plan is stale"):
		return planStaleError(r.info(), []string{staleState}, nil, []string{"the Terraform state changed after the plan was made"})
	case slices.ContainsFunc(run.Errors, func(d DiagnosticInfo) bool {
		// A provider that cannot log in names no resource.
		return d.Address == "" && needsAWSLogin(errors.New(d.Summary+" "+d.Detail))
	}):
		err := awsToolError(p.Env, errors.New(text))
		var login *toolError
		if left.note != "" && errors.As(err, &login) {
			login.Message = "Terraform could not log in to AWS. " + left.note
		}
		return err
	}
	errs := left.diagnostics(run.Errors)
	text = cutText(r.mask.text(stripAnsiEscapeCodes(left.text(run))), failureMessageChars)
	e := &toolError{Code: codeTerraformFailed, Details: map[string]interface{}{},
		Message: fmt.Sprintf("terraform %s failed: %s", command, left.withNote(text))}
	shown := []runDiagnostic{}
	for _, d := range errs[:min(len(errs), diagnosticsShown)] {
		shown = append(shown, r.shownDiagnostic(d))
	}
	e.Details["diagnostics"] = shown
	if len(errs) > diagnosticsShown {
		e.Details["total"] = len(errs)
	}
	e.NextStep = "Correct the cause that Terraform names. " + planAgain(r.info())
	return e
}

// Secrets that Terraform knows. They are the values it marks as sensitive,
// values under a name that says what they are, because a state written by an
// older Terraform marks less, and the environment variables of workloads.

var reSecretName = regexp.MustCompile(`(?i)(password|passwd|secret|secret_?(key|string|binary|value)|private_?key(_pem|_openssh|_pem_pkcs8)?|(auth|access|oauth|api|bearer)?_?token|api_?key|connection_?(uri|string))$`)

type terraformSecrets struct {
	found []secretValue
	// variables are the values of environment variables, and plain those of
	// other attributes. See all.
	variables []secretValue
	plain     map[string]struct{}
}

// all are the secrets that were found. A variable that repeats a plain
// attribute, such as a port, a host or the name of a bucket, is none: masking
// it would hide the attribute's value in every message.
func (t *terraformSecrets) all() []secretValue {
	out := slices.Clone(t.found)
	for _, v := range t.variables {
		if _, plain := t.plain[v.Value]; !plain || reSecretName.MatchString(v.Name) {
			out = append(out, v)
		}
	}
	return out
}

// leaves takes every text and number below v.
func (t *terraformSecrets) leaves(name string, v interface{}) {
	switch x := v.(type) {
	case map[string]interface{}:
		for key, child := range x {
			t.leaves(key, child)
		}
	case []interface{}:
		for _, child := range x {
			t.leaves(name, child)
		}
	case string:
		if x == "true" || x == "false" {
			return
		}
		t.found = append(t.found, secretValue{Name: name, Value: x})
		t.found = append(t.found, headerCredentials(name, x)...)
		t.document(x)
	case float64:
		t.found = append(t.found, secretValue{Name: name, Value: scalarText(x)})
	}
}

// document takes the secrets out of a sensitive text that is JSON: an error can
// quote one of them alone.
func (t *terraformSecrets) document(text string) {
	if text = strings.TrimSpace(text); !strings.HasPrefix(text, "{") && !strings.HasPrefix(text, "[") {
		return
	}
	var v interface{}
	if json.Unmarshal([]byte(text), &v) == nil {
		t.named("", v)
	}
}

// named takes the texts below v whose name says that they are secret.
func (t *terraformSecrets) named(name string, v interface{}) {
	switch x := v.(type) {
	case map[string]interface{}:
		for key, child := range x {
			t.named(key, child)
		}
	case []interface{}:
		for _, child := range x {
			t.named(name, child)
		}
	case string:
		if name == "value" || reSecretName.MatchString(name) {
			t.leaves(name, x)
		}
	}
}

// marked takes the values of v at the places where mask, Terraform's
// sensitivity mask of v, is true.
func (t *terraformSecrets) marked(name string, v, mask interface{}) {
	switch m := mask.(type) {
	case bool:
		if m {
			t.leaves(name, v)
		}
	case map[string]interface{}:
		values, _ := v.(map[string]interface{})
		for key, child := range m {
			t.marked(key, values[key], child)
		}
	case []interface{}:
		values, _ := v.([]interface{})
		for i := range min(len(m), len(values)) {
			t.marked(name, values[i], m[i])
		}
	}
}

// resource takes the secrets of one object: those under mask, and those with a
// name that says so.
func (t *terraformSecrets) resource(values, mask interface{}) {
	t.marked("", values, mask)
	attributes, _ := values.(map[string]interface{})
	for name, v := range attributes {
		if name != "value" { // most resources have a plain one
			t.named(name, v)
		}
	}
	t.attribute("", values)
}

// attribute sorts the texts and numbers below v into variables and plain ones.
// Text that is JSON, as container_definitions is, is read too.
func (t *terraformSecrets) attribute(name string, v interface{}) {
	switch x := v.(type) {
	case map[string]interface{}:
		for key, child := range x {
			if doc, isText := child.(string); envCarryingAttributes[key] && !(isText && jsonDocument(doc) != nil) {
				t.variable(key, child)
			} else {
				t.attribute(key, child)
			}
		}
	case []interface{}:
		for _, child := range x {
			t.attribute(name, child)
		}
	case string, float64:
		text := scalarText(x)
		if doc := jsonDocument(text); doc != nil {
			t.attribute(name, doc)
		} else if name != "value" && !reSecretName.MatchString(name) {
			if t.plain == nil {
				t.plain = map[string]struct{}{}
			}
			t.plain[text] = struct{}{}
		}
	}
}

// jsonDocument is the object or list that text is, or nil.
func jsonDocument(text string) interface{} {
	if text = strings.TrimSpace(text); !strings.HasPrefix(text, "{") && !strings.HasPrefix(text, "[") {
		return nil
	}
	var v interface{}
	_ = json.Unmarshal([]byte(text), &v) // nil is the answer for other text
	return v
}

// variable takes the values below v, the content of one of
// envCarryingAttributes: a map of names, a list of {name, value}, a block that
// holds one of these beside other settings, or a script.
func (t *terraformSecrets) variable(name string, v interface{}) {
	switch x := v.(type) {
	case map[string]interface{}:
		if entry, ok := x["name"].(string); ok && x["value"] != nil {
			t.variable(entry, x["value"])
			return
		}
		for key, child := range x {
			if _, isText := child.(string); envCarryingAttributes[key] && !isText {
				t.attribute("", x)
				return
			}
		}
		for key, child := range x {
			t.variable(key, child)
		}
	case []interface{}:
		for _, child := range x {
			t.variable(name, child)
		}
	case string:
		switch {
		case x == "true" || x == "false":
		case name == "user_data" || name == "user_data_base64" || name == "custom_headers":
			t.script(name, x)
		default:
			t.variables = append(t.variables, secretValue{Name: name, Value: x})
			t.variables = append(t.variables, headerCredentials(name, x)...)
			t.document(x)
		}
	case float64:
		t.variables = append(t.variables, secretValue{Name: name, Value: scalarText(x)})
	}
}

// What a script assigns to a variable (NAME=value), and what a YAML text holds
// under a name for a secret or, as a list of headers does, under "value".
var (
	reScriptVariable = regexp.MustCompile(`\b([A-Z_][A-Z0-9_]*)=("[^"\n]*"|'[^'\n]*'|[^\s;&|"']+)`)
	reScriptSetting  = regexp.MustCompile(`(?i)\b([a-z0-9_-]*(?:password|secret|token|key)|value):[ \t]+("[^"\n]*"|'[^'\n]*'|[^\s"']+)`)
)

const scriptLineLen = 16

// script takes the values that a script or a text with headers assigns, and its
// longer lines. Short ones, such as "done", stand in many messages.
func (t *terraformSecrets) script(name, text string) {
	if decoded, err := base64.StdEncoding.DecodeString(text); err == nil && utf8.Valid(decoded) {
		t.variables = append(t.variables, secretValue{Name: name, Value: text})
		text = string(decoded)
	}
	for _, m := range slices.Concat(reScriptVariable.FindAllStringSubmatch(text, -1), reScriptSetting.FindAllStringSubmatch(text, -1)) {
		// A reference to another variable is no value.
		if value := strings.Trim(m[2], "\"'"); value != "" && !strings.HasPrefix(value, "$") && !reCredentialScheme.MatchString(value) {
			t.variables = append(t.variables, secretValue{Name: m[1], Value: value})
			t.variables = append(t.variables, headerCredentials(m[1], value)...)
		}
	}
	t.variables = append(t.variables, headerCredentials(name, text)...)
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); utf8.RuneCountInString(line) >= scriptLineLen {
			t.variables = append(t.variables, secretValue{Name: name, Value: line})
		}
	}
}

// secretsOfState finds the secrets in the text of a Terraform state.
func secretsOfState(data []byte) ([]secretValue, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var doc struct {
		Outputs map[string]struct {
			Value     interface{} `json:"value"`
			Sensitive bool        `json:"sensitive"`
		} `json:"outputs"`
		Resources []struct {
			Instances []struct {
				Attributes map[string]interface{} `json:"attributes"`
				Sensitive  []interface{}          `json:"sensitive_attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, errors.New("the Terraform state is not valid JSON")
	}
	var t terraformSecrets
	for name, o := range doc.Outputs {
		if o.Sensitive {
			t.leaves(name, o.Value)
		}
	}
	for _, r := range doc.Resources {
		for _, i := range r.Instances {
			t.resource(i.Attributes, nil)
			for _, path := range i.Sensitive {
				steps, _ := path.([]interface{})
				t.at(i.Attributes, steps)
			}
		}
	}
	return t.all(), nil
}

// at takes the value that a path of the state names. A step is
// {"type": "get_attr", "value": name} or {"type": "index", "value": {"value": key}}.
func (t *terraformSecrets) at(v interface{}, steps []interface{}) {
	name := ""
	for _, step := range steps {
		s, _ := step.(map[string]interface{})
		key := s["value"]
		if typed, ok := key.(map[string]interface{}); ok {
			key = typed["value"]
		}
		switch k := key.(type) {
		case string:
			values, _ := v.(map[string]interface{})
			name, v = k, values[k]
		case float64:
			values, _ := v.([]interface{})
			if k < 0 || int(k) >= len(values) {
				return
			}
			v = values[int(k)]
		default:
			// A member of a set has no key: everything here is sensitive.
			t.leaves(name, v)
			return
		}
	}
	t.leaves(name, v)
}

type planModuleValues struct {
	Resources []struct {
		Values    interface{} `json:"values"`
		Sensitive interface{} `json:"sensitive_values"`
	} `json:"resources"`
	ChildModules []planModuleValues `json:"child_modules"`
}

func (t *terraformSecrets) module(m planModuleValues) {
	for _, r := range m.Resources {
		t.resource(r.Values, r.Sensitive)
	}
	for _, child := range m.ChildModules {
		t.module(child)
	}
}

// newSecret is a resource with sensitive values that only the apply makes.
type newSecret struct {
	// Created: the plan creates the resource.
	Created bool
	// Paths are the places of the values. A step is a name or an index.
	Paths [][]interface{}
}

// savedIn reports that instance, one of a state, has every one of the values.
func (s newSecret) savedIn(instance json.RawMessage) bool {
	var i struct {
		Attributes interface{} `json:"attributes"`
		Deposed    string      `json:"deposed"`
	}
	if json.Unmarshal(instance, &i) != nil || i.Deposed != "" {
		return false
	}
	return !slices.ContainsFunc(s.Paths, func(path []interface{}) bool { return !hasValue(valueAt(i.Attributes, path)) })
}

func valueAt(v interface{}, path []interface{}) interface{} {
	for _, step := range path {
		switch key := step.(type) {
		case string:
			fields, _ := v.(map[string]interface{})
			v = fields[key]
		case int:
			list, _ := v.([]interface{})
			if key >= len(list) {
				return nil
			}
			v = list[key]
		}
	}
	return v
}

// hasValue reports a value without anything empty in it.
func hasValue(v interface{}) bool {
	switch v := v.(type) {
	case nil:
		return false
	case string:
		return v != ""
	case map[string]interface{}:
		for _, child := range v {
			if !hasValue(child) {
				return false
			}
		}
		return len(v) > 0
	case []interface{}:
		return len(v) > 0 && !slices.ContainsFunc(v, func(child interface{}) bool { return !hasValue(child) })
	}
	return true
}

// maskPlan makes the run mask the secrets in the output of terraform show
// -json. newSecrets are the resources that get sensitive values which only the
// apply makes.
func (r *runHandle) maskPlan(data []byte) (newSecrets map[string]newSecret, err error) {
	type change struct {
		Address string `json:"address"`
		Change  struct {
			Actions         []string    `json:"actions"`
			Before          interface{} `json:"before"`
			After           interface{} `json:"after"`
			BeforeSensitive interface{} `json:"before_sensitive"`
			AfterSensitive  interface{} `json:"after_sensitive"`
			AfterUnknown    interface{} `json:"after_unknown"`
		} `json:"change"`
	}
	type values struct {
		RootModule planModuleValues `json:"root_module"`
	}
	var doc struct {
		Variables map[string]struct {
			Value interface{} `json:"value"`
		} `json:"variables"`
		Configuration struct {
			RootModule struct {
				Variables map[string]struct {
					Sensitive bool `json:"sensitive"`
				} `json:"variables"`
			} `json:"root_module"`
		} `json:"configuration"`
		PlannedValues values `json:"planned_values"`
		PriorState    struct {
			Values values `json:"values"`
		} `json:"prior_state"`
		ResourceChanges []change                   `json:"resource_changes"`
		ResourceDrift   []change                   `json:"resource_drift"`
		OutputChanges   map[string]json.RawMessage `json:"output_changes"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, errors.New("Terraform's description of the plan is not valid JSON")
	}
	newSecrets = map[string]newSecret{}
	var t terraformSecrets
	for name, v := range doc.Variables {
		if doc.Configuration.RootModule.Variables[name].Sensitive {
			t.leaves(name, v.Value)
		}
	}
	t.module(doc.PlannedValues.RootModule)
	t.module(doc.PriorState.Values.RootModule)
	for _, c := range slices.Concat(doc.ResourceChanges, doc.ResourceDrift) {
		t.resource(c.Change.Before, c.Change.BeforeSensitive)
		t.resource(c.Change.After, c.Change.AfterSensitive)
		if action := classifyActions(c.Change.Actions); action != planNone {
			if paths := bothTrue(c.Change.AfterUnknown, c.Change.AfterSensitive, nil); len(paths) > 0 {
				newSecrets[c.Address] = newSecret{Created: action == planCreate, Paths: paths}
			}
		}
	}
	for name, raw := range doc.OutputChanges {
		var c change
		if err := json.Unmarshal(raw, &c.Change); err != nil {
			return nil, errors.New("Terraform's description of the plan has an output that is not valid")
		}
		t.marked(name, c.Change.Before, c.Change.BeforeSensitive)
		t.marked(name, c.Change.After, c.Change.AfterSensitive)
	}
	r.mask.add(t.all())
	return newSecrets, nil
}

// bothTrue are the places below at that two masks of the same value both mark.
func bothTrue(a, b interface{}, at []interface{}) [][]interface{} {
	if x, ok := a.(bool); ok {
		if y, ok := b.(bool); !x || ok && !y {
			return nil
		} else if ok {
			return [][]interface{}{at}
		}
		a, b = b, a
	}
	var out [][]interface{}
	switch x := a.(type) {
	case map[string]interface{}:
		y, _ := b.(map[string]interface{})
		for key, child := range x {
			other := y[key]
			if b == true {
				other = true
			}
			out = append(out, bothTrue(child, other, slices.Concat(at, []interface{}{key}))...)
		}
	case []interface{}:
		y, _ := b.([]interface{})
		for i, child := range x {
			var other interface{}
			if b == true {
				other = true
			} else if i < len(y) {
				other = y[i]
			}
			out = append(out, bothTrue(child, other, slices.Concat(at, []interface{}{i}))...)
		}
	}
	return out
}
