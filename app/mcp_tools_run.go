package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The tools that plan, deploy and destroy, and that follow a run. The work is
// done by the worker of the run; a tool starts it, waits and reports.

const (
	mcpDefaultWait = 100 // seconds
	// mcpLongestWait stays below the two minutes after which clients give a
	// call up.
	mcpLongestWait = 110

	planDetailsShown = 200
	// confirmListChars is the size of the list in confirmation_required. A
	// client cuts the text of an error at about 11,000 characters.
	confirmListChars = 8_000

	// containerListChars is the size of the list of changed containers.
	containerListChars = 20_000

	codeConfirmationRequired = "confirmation_required"
	codeUnknownAddress       = "unknown_address"
)

// runPlanSummary is what the job of a plan gives to runHandle.saveSummary, with
// every value masked.
type runPlanSummary struct {
	planResult
	// Values are the changed attributes, one entry for each entry of Details.
	Values []planResourceValues `json:"values,omitempty"`
}

// planResult is the part of a plan's summary that every answer about it shows.
type planResult struct {
	// MoreStages: this plan is a part, and another one is due after its deploy.
	MoreStages     bool            `json:"more_stages"`
	Migrated       bool            `json:"migrated"`
	MigrationNotes []migrationNote `json:"migration_notes"`
	Warnings       []ConfigWarning `json:"warnings"`
	planReport
	// Items are what a stage without a Terraform plan does.
	Items []stageItem `json:"items"`
}

// planResourceValues are the changed attributes of the object at Address.
type planResourceValues struct {
	Address    string                `json:"address"`
	Attributes []planAttributeValues `json:"attributes"`
}

// planAttributeValues is one changed attribute. A side without a value is left
// out. AfterUnknown: the new value is known only after the apply.
type planAttributeValues struct {
	Name         string      `json:"name"`
	Before       interface{} `json:"before,omitempty"`
	After        interface{} `json:"after,omitempty"`
	AfterUnknown bool        `json:"after_unknown,omitempty"`
	// Containers are the containers that change, for container_definitions. The
	// list is there, and empty, when none does. ContainersTotal counts them when
	// the list is cut, also when not even the first one fits and the list is
	// empty. ContainersNotCompared says why there is no list.
	Containers            []planContainerChange `json:"containers,omitzero"`
	ContainersTotal       int                   `json:"containers_total,omitempty"`
	ContainersNotCompared string                `json:"containers_not_compared,omitempty"`
}

// checkPlanBeforeRun refuses a plan that is out of date before a worker is
// started for it. The worker checks again; nil leaves it to the worker.
var checkPlanBeforeRun func(ctx context.Context, root string, plan runRecord) error

func runTools() ([]mcpTool, error) {
	planID := schemaField{Name: "plan_id", Schema: &schemaNode{Type: "string", Description: "plan_id of a finished plan, from plan or run_status. It is not the run_id."}}
	confirm := schemaField{Name: "confirm", Schema: &schemaNode{Type: "boolean",
		Description: "true: the user has seen what the plan replaces, deletes or releases, and agrees. Needed when the plan has needs_confirm. Never send it on your own judgment."}}
	const runResult = "The result has the status, the phase, the changes made so far and, when something is left to do, next_step. " +
		"When the wait ends first, the run goes on: follow it with run_status."

	return []mcpTool{
		{
			Name:  "plan",
			Title: "Plan",
			Description: "Works out what a deploy of the environment would change, or with destroy: true, what destroying it would delete. " +
				"Changes nothing in AWS and no Terraform state. It brings the YAML file to the current schema and generates the Terraform files in env/. " +
				"The result has the plan_id that deploy or destroy needs, and the address and action of every change. " +
				"A deploy can have several stages: while more_stages is true, deploy this plan and call plan again. " +
				"When the wait ends first, the result has a run_id: follow it with run_status.",
			Input: schemaFields{
				envArgument(),
				{Name: "destroy", Schema: &schemaNode{Type: "boolean", Description: "Plan to destroy the whole environment. Default false."}},
				{Name: "allow_comment_loss", Schema: &schemaNode{Type: "boolean", Description: "Let a schema migration drop comments of the YAML file. Send true only after the error comments_would_be_lost. Default false."}},
				waitArgument(),
			},
			Required:       []string{"env"},
			Annotations:    mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(true)},
			MaxResultChars: mcpLargeResultChars,
			Run:            planTool,
		},
		{
			Name:  "plan_show",
			Title: "Show plan details",
			Description: "Shows more of a finished plan: the next 200 changes from offset, or with address, the value of each changed attribute before and after. " +
				"Secrets and environment variables are masked. For container_definitions, containers has what changes in each container: " +
				"names of variables, secrets and settings, never values; containers_total is there when the list was cut, containers_not_compared when there is none. Works after the plan was deployed too.",
			Input: schemaFields{
				planID,
				{Name: "address", Schema: &schemaNode{Type: "string", Description: "Address of one changed resource, as the plan shows it."}},
				{Name: "offset", Schema: &schemaNode{Type: "integer", Minimum: floatPtr(0), Description: "How many changes to skip. Default 0."}},
			},
			Required:    []string{"plan_id"},
			Annotations: mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
			Run:         planShowTool,
		},
		{
			Name:  "deploy",
			Title: "Deploy",
			Description: "Applies a plan made without destroy: changes AWS exactly as the plan shows. A plan can be deployed once, for 24 hours, " +
				"and only while its settings, files and Terraform state are unchanged. " + runResult,
			Input:       schemaFields{planID, confirm, waitArgument()},
			Required:    []string{"plan_id"},
			Annotations: mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
			Run:         func(ctx context.Context, c *mcpCall) (interface{}, error) { return applyPlanTool(ctx, c, false) },
		},
		{
			Name:  "destroy",
			Title: "Destroy environment",
			Description: "Applies a plan made with destroy: true: deletes the environment's AWS resources and the data in them. " +
				"confirm: true is always needed, after the user has agreed to the deletions. " + runResult,
			Input:       schemaFields{planID, confirm, waitArgument()},
			Required:    []string{"plan_id"},
			Annotations: mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
			Run:         func(ctx context.Context, c *mcpCall) (interface{}, error) { return applyPlanTool(ctx, c, true) },
		},
		{
			Name:  "run_status",
			Title: "Run status",
			Description: "Shows a plan or a deploy by run_id, or the latest one of env, and waits for its end if it still runs. " +
				"For a plan that succeeded the result is the complete plan with its plan_id. " +
				"A run that failed has status failed and the reason in error. next_step says what to do.",
			Input: schemaFields{
				{Name: "run_id", Schema: &schemaNode{Type: "string", Description: "The run to show."}},
				{Name: "env", Schema: &schemaNode{Type: "string", Description: "Show the latest run of this environment. Used without run_id."}},
				waitArgument(),
			},
			Annotations:    mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
			MaxResultChars: mcpLargeResultChars,
			Run:            runStatusTool,
		},
		{
			Name:  "run_cancel",
			Title: "Cancel run",
			Description: "Asks a running plan or deploy to stop. Terraform finishes the resource in hand and saves its state, so a deploy can stay half done: " +
				"follow it with run_status. A run that has ended is not changed.",
			Input:       schemaFields{{Name: "run_id", Schema: &schemaNode{Type: "string", Description: "The run to stop."}}},
			Required:    []string{"run_id"},
			Annotations: mcp.ToolAnnotations{DestructiveHint: boolPtr(true), IdempotentHint: true, OpenWorldHint: boolPtr(true)},
			Run:         runCancelTool,
		},
	}, nil
}

func waitArgument() schemaField {
	return schemaField{Name: "wait_seconds", Schema: &schemaNode{Type: "integer", Minimum: floatPtr(0), Maximum: floatPtr(mcpLongestWait),
		Description: fmt.Sprintf("How long to wait for the end of the run. Default %d.", mcpDefaultWait)}}
}

func floatPtr(f float64) *float64 { return &f }

// waitArg is the wait_seconds argument.
type waitArg struct {
	WaitSeconds *int `json:"wait_seconds"`
}

// until is when a call that began now stops waiting.
func (w waitArg) until() time.Time {
	seconds := mcpDefaultWait
	if w.WaitSeconds != nil {
		seconds = *w.WaitSeconds
	}
	return time.Now().Add(time.Duration(seconds) * time.Second)
}

// runSummaryView is a run without the list of its changes.
type runSummaryView struct {
	RunID     string           `json:"run_id"`
	Env       string           `json:"env"`
	Kind      runKind          `json:"kind"`
	Destroy   bool             `json:"destroy"`
	Stage     *planStage       `json:"stage"`
	Status    runStatus        `json:"status"`
	Phase     string           `json:"phase"`
	Progress  runProgress      `json:"progress"`
	StartedAt string           `json:"started_at"`
	EndedAt   *string          `json:"ended_at"`
	Applied   runAppliedCounts `json:"applied"`
	Error     *toolError       `json:"error"`
	NextStep  *string          `json:"next_step"`
	// TerraformRunning is there for an interrupted run only.
	TerraformRunning *bool `json:"terraform_running,omitempty"`
}

type runAppliedCounts struct {
	Created int `json:"created"`
	Updated int `json:"updated"`
	Deleted int `json:"deleted"`
}

type runView struct {
	runSummaryView
	AppliedResources []appliedResource `json:"applied_resources"`
}

// planView is a finished plan. It is the only answer with a plan_id: whoever
// has the id has got the complete list of changes with it.
type planView struct {
	PlanID    string `json:"plan_id"`
	ExpiresAt string `json:"expires_at"`
	planResult
	DetailsOmitted int `json:"details_omitted"`
}

type planToolResult struct {
	RunID   string    `json:"run_id"`
	Status  runStatus `json:"status"`
	Destroy bool      `json:"destroy"`
	Stage   planStage `json:"stage"`
	planView
}

type planRunningResult struct {
	RunID    string      `json:"run_id"`
	Status   runStatus   `json:"status"`
	Phase    string      `json:"phase"`
	Progress runProgress `json:"progress"`
	NextStep string      `json:"next_step"`
}

// runSummary also returns the changes that the counts are made of.
func (s *mcpServer) runSummary(st runState) (runSummaryView, []appliedResource, error) {
	applied, err := s.runs.applied(st.ID)
	if err != nil {
		return runSummaryView{}, nil, err
	}
	v := runSummaryView{
		RunID: st.ID, Env: st.Env, Kind: st.Kind, Destroy: st.Destroy, Status: st.Status, Phase: st.Phase, Progress: st.Progress,
		StartedAt: st.StartedAt.UTC().Format(time.RFC3339), Error: st.Error,
	}
	if st.Stage != "" {
		v.Stage = &st.Stage
	}
	if !st.EndedAt.IsZero() {
		ended := st.EndedAt.UTC().Format(time.RFC3339)
		v.EndedAt = &ended
	}
	for _, r := range applied {
		switch planAction(r.Action) {
		case planCreate:
			v.Applied.Created++
		case planUpdate:
			v.Applied.Updated++
		case planDelete:
			v.Applied.Deleted++
		case planReplace:
			v.Applied.Created++
			v.Applied.Deleted++
		}
	}
	if st.Status == runInterrupted {
		v.TerraformRunning = &st.TerraformRunning
	}
	if next := s.nextStep(st); next != "" {
		v.NextStep = &next
	}
	return v, applied, nil
}

func (s *mcpServer) runView(st runState) (runView, error) {
	summary, applied, err := s.runSummary(st)
	if applied == nil {
		applied = []appliedResource{}
	}
	return runView{runSummaryView: summary, AppliedResources: applied}, err
}

// nextStep is what to do about a run, or "" when nothing is left to do.
func (s *mcpServer) nextStep(st runState) string {
	follow := fmt.Sprintf("Call run_status with run_id %q.", st.ID)
	switch {
	case !st.Status.ended():
		return follow
	case st.TerraformRunning:
		return "Terraform is still finishing on its own. " + follow
	case st.Error != nil && st.Error.Code == codeStateNotSaved:
		return st.Error.NextStep
	case st.Status == runInterrupted:
		return planAgain(st.runRecord) + " It shows what is left."
	case st.Kind == runPlan && st.Status == runSucceeded:
		return s.nextStepOfPlan(st)
	case st.Kind == runPlan:
		if st.Error != nil && st.Error.NextStep != "" {
			return st.Error.NextStep
		}
		return planAgain(st.runRecord)
	case st.Status == runSucceeded:
		var plan runPlanSummary
		if _, err := s.runs.summary(st.AppliesRun, &plan); err == nil && plan.MoreStages {
			return planAgain(st.runRecord) + " Another stage is due."
		}
		return ""
	case st.Claimed:
		return planAgain(st.runRecord) + " What was applied stays, and the new plan shows what is left."
	case st.Error != nil && st.Error.NextStep != "":
		return st.Error.NextStep
	}
	return "Nothing was changed and the plan was not used up. It can be deployed again."
}

func (s *mcpServer) nextStepOfPlan(st runState) string {
	var plan runPlanSummary
	if _, err := s.runs.summary(st.ID, &plan); err != nil {
		return planAgain(st.runRecord)
	}
	tool := string(runDeploy)
	if st.Destroy {
		tool = "destroy"
	}
	switch {
	case plan.NeedsConfirm || st.Destroy:
		return fmt.Sprintf("Show the user what is replaced, deleted or released. When they agree, call %s with the plan_id and confirm true.", tool)
	case plan.Empty && !plan.MoreStages:
		return ""
	}
	return fmt.Sprintf("Call %s with the plan_id.", tool)
}

func (s *mcpServer) planView(st runState) (planView, error) {
	var plan runPlanSummary
	id, err := s.runs.summary(st.ID, &plan)
	if err != nil {
		return planView{}, err
	}
	v := planView{PlanID: id, ExpiresAt: st.ExpiresAt.UTC().Format(time.RFC3339), planResult: plan.planResult}
	if n := len(v.Details); n > planDetailsShown {
		v.Details, v.DetailsOmitted = v.Details[:planDetailsShown], n-planDetailsShown
	}
	v.fillLists()
	return v, nil
}

// fillLists turns lists that are missing into empty ones. A stage without a
// Terraform plan has no report.
func (r *planResult) fillLists() {
	c := &r.Changes
	for _, list := range []*[]string{&c.Create, &c.Update, &c.Replace, &c.Delete, &c.Import, &c.Forget, &c.Outputs, &c.Moved, &c.Drift} {
		*list = orEmpty(*list)
	}
	r.MigrationNotes, r.Warnings = orEmpty(r.MigrationNotes), orEmpty(r.Warnings)
	r.Details, r.DataLost, r.Items = orEmpty(r.Details), orEmpty(r.DataLost), orEmpty(r.Items)
}

func orEmpty[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}

// follow waits until the run has ended and no Terraform of it is left, at most
// until the given time, and reports progress. The end of ctx ends the waiting
// and not the run.
func (c *mcpCall) follow(ctx context.Context, id string, until time.Time) (runState, error) {
	report := func(st runState) { c.progress.report(progressText(st)) }
	st, err := c.runs.wait(ctx, id, time.Until(until), report)
	for err == nil && st.TerraformRunning && ctx.Err() == nil && time.Now().Before(until) {
		report(st)
		select {
		case <-ctx.Done():
		case <-time.After(min(500*time.Millisecond, time.Until(until))):
		}
		st, err = c.runs.status(id)
	}
	return st, err
}

func progressText(st runState) string {
	if st.TerraformRunning {
		return "Terraform is still finishing"
	}
	text := string(st.Status)
	if st.Phase != "" {
		text = st.Phase
	}
	if st.Progress.Total > 0 {
		text += fmt.Sprintf(": %d of %d", st.Progress.Done, st.Progress.Total)
	}
	if st.Progress.Current != "" {
		text += ", " + st.Progress.Current
	}
	return text
}

func planTool(ctx context.Context, c *mcpCall) (interface{}, error) {
	var in struct {
		Env              string `json:"env"`
		Destroy          bool   `json:"destroy"`
		AllowCommentLoss bool   `json:"allow_comment_loss"`
		waitArg
	}
	if err := c.decode(&in); err != nil {
		return nil, err
	}
	until := in.until()
	if _, _, err := c.loadEnv(in.Env); err != nil {
		return nil, err
	}
	c.progress.report("starting")
	st, err := c.runs.start(ctx, runRequest{Env: in.Env, Kind: runPlan, Destroy: in.Destroy, AllowCommentLoss: in.AllowCommentLoss})
	if err != nil {
		return nil, err
	}
	if st, err = c.follow(ctx, st.ID, until); err != nil {
		return nil, err
	}

	switch {
	case !st.Status.ended():
		return planRunningResult{RunID: st.ID, Status: st.Status, Phase: st.Phase, Progress: st.Progress, NextStep: c.nextStep(st)}, nil
	case st.Status == runFailed && st.Error != nil:
		return nil, st.Error
	case st.Status != runSucceeded:
		return c.runView(st)
	}
	view, err := c.planView(st)
	if err != nil {
		return nil, err
	}
	return planToolResult{RunID: st.ID, Status: st.Status, Destroy: st.Destroy, Stage: st.Stage, planView: view}, nil
}

// applyPlanTool is deploy, and destroy with destroy set.
func applyPlanTool(ctx context.Context, c *mcpCall, destroy bool) (interface{}, error) {
	var in struct {
		PlanID  string `json:"plan_id"`
		Confirm bool   `json:"confirm"`
		waitArg
	}
	if err := c.decode(&in); err != nil {
		return nil, err
	}
	until := in.until()
	plan, err := c.runs.findPlan(in.PlanID)
	if err != nil {
		return nil, err
	}
	if err := c.runs.checkPlanUsable(plan.runRecord, destroy); err != nil {
		return nil, err
	}
	var summary runPlanSummary
	if _, err := c.runs.summary(plan.ID, &summary); err != nil {
		return nil, err
	}
	if (summary.NeedsConfirm || destroy) && !in.Confirm {
		return nil, confirmationRequired(in.PlanID, destroy, summary)
	}

	// Only for the mask. Settings that have changed since are a reason of the
	// plan check, whatever is wrong with them now.
	_, _, _ = c.loadEnv(plan.Env)
	if checkPlanBeforeRun != nil {
		c.progress.report("checking that the plan is up to date")
		if err := checkPlanBeforeRun(ctx, c.root, plan.runRecord); err != nil {
			return nil, err
		}
	}
	c.progress.report("starting")
	st, err := c.runs.start(ctx, runRequest{Env: plan.Env, Kind: runDeploy, Destroy: plan.Destroy, Confirmed: in.Confirm, AppliesRun: plan.ID})
	if err != nil {
		return nil, err
	}
	if st, err = c.follow(ctx, st.ID, until); err != nil {
		return nil, err
	}
	// Without the claim nothing was changed: the run refused the plan.
	if st.Status == runFailed && !st.Claimed && st.Error != nil {
		return nil, st.Error
	}
	return c.runView(st)
}

// confirmationRequired lists what a person has to agree to, as far as a client
// shows it.
func confirmationRequired(planID string, destroy bool, plan runPlanSummary) *toolError {
	tool := string(runDeploy)
	if destroy {
		tool = "destroy"
	}
	e := &toolError{
		Code:    codeConfirmationRequired,
		Message: "this plan replaces, deletes or releases something, so it needs confirm: true",
		NextStep: fmt.Sprintf("Show the user what is listed here; plan_show with plan_id %q has the rest. When they agree, call %s again with confirm true.",
			planID, tool),
	}
	if len(plan.Items) > 0 {
		e.Details = map[string]interface{}{"items": thatFit(plan.Items, confirmListChars), "total": len(plan.Items)}
		return e
	}
	type resource struct {
		Address string     `json:"address"`
		Action  planAction `json:"action"`
	}
	resources := []resource{}
	for _, d := range plan.Details {
		if slices.Contains([]planAction{planReplace, planDelete, planForget, planOther}, d.Action) {
			resources = append(resources, resource{d.Address, d.Action})
		}
	}
	e.Details = map[string]interface{}{"resources": thatFit(resources, confirmListChars), "total": len(resources)}
	return e
}

// thatFit returns the first entries of list whose JSON has at most limit bytes.
func thatFit[T any](list []T, limit int) []T {
	size := len("[]")
	for i, entry := range list {
		data, err := marshalSchema(entry)
		if size += len(data) + len(","); err != nil || size > limit {
			return list[:i]
		}
	}
	return list
}

type planShowList struct {
	PlanID  string              `json:"plan_id"`
	Offset  int                 `json:"offset"`
	Total   int                 `json:"total"`
	Details *[]planChangeDetail `json:"details,omitempty"`
	Items   *[]stageItem        `json:"items,omitempty"`
}

type planShowResource struct {
	PlanID string `json:"plan_id"`
	planChangeDetail
	Attributes []planAttributeValues `json:"attributes"`
}

func planShowTool(_ context.Context, c *mcpCall) (interface{}, error) {
	var in struct {
		PlanID  string  `json:"plan_id"`
		Address *string `json:"address"`
		Offset  int     `json:"offset"`
	}
	if err := c.decode(&in); err != nil {
		return nil, err
	}
	run, err := c.runs.findPlan(in.PlanID)
	if err != nil {
		return nil, err
	}
	var plan runPlanSummary
	if _, err := c.runs.summary(run.ID, &plan); err != nil {
		return nil, err
	}

	if in.Address != nil {
		return planShowAddress(in.PlanID, *in.Address, plan)
	}
	out := planShowList{PlanID: in.PlanID, Offset: in.Offset}
	if len(plan.Items) > 0 {
		page := pageOf(plan.Items, in.Offset)
		out.Items, out.Total = &page, len(plan.Items)
		return out, nil
	}
	page := pageOf(plan.Details, in.Offset)
	out.Details, out.Total = &page, len(plan.Details)
	return out, nil
}

func pageOf[T any](list []T, offset int) []T {
	from := min(offset, len(list))
	return orEmpty(list[from:min(from+planDetailsShown, len(list))])
}

func planShowAddress(planID, address string, plan runPlanSummary) (interface{}, error) {
	i := slices.IndexFunc(plan.Details, func(d planChangeDetail) bool { return d.Address == address })
	if i < 0 {
		return nil, &toolError{Code: codeUnknownAddress, Message: fmt.Sprintf("the plan changes no resource with the address %q", strings.TrimSpace(address)),
			NextStep: "Call plan_show without address to get the addresses."}
	}
	out := planShowResource{PlanID: planID, planChangeDetail: plan.Details[i], Attributes: []planAttributeValues{}}
	for _, v := range plan.Values {
		if v.Address == address {
			out.Attributes = append(out.Attributes, v.Attributes...)
		}
	}
	return out, nil
}

func runStatusTool(ctx context.Context, c *mcpCall) (interface{}, error) {
	var in struct {
		RunID string `json:"run_id"`
		Env   string `json:"env"`
		waitArg
	}
	if err := c.decode(&in); err != nil {
		return nil, err
	}
	until := in.until()
	if in.RunID == "" && in.Env == "" {
		return nil, invalidArguments("run_id", "Send run_id, or env for the latest run of an environment.")
	}
	if in.Env != "" {
		if _, err := c.findEnv(in.Env); err != nil {
			return nil, err
		}
	}
	id := in.RunID
	if id == "" {
		st, err := c.runs.latest(in.Env)
		if err != nil {
			return nil, err
		}
		id = st.ID
	} else if env, _, ok := parseRunID(id); ok && in.Env != "" && env != in.Env {
		return nil, invalidArguments("env", "The run %s belongs to the environment %s, not to %s. Send one of the two.", id, env, in.Env)
	}

	st, err := c.follow(ctx, id, until)
	if err != nil {
		return nil, err
	}
	view, err := c.runView(st)
	if err != nil || st.Kind != runPlan || st.Status != runSucceeded {
		return view, err
	}
	plan, err := c.planView(st)
	if err != nil {
		return nil, err
	}
	return struct {
		runView
		planView
	}{view, plan}, nil
}

type runCancelResult struct {
	RunID           string    `json:"run_id"`
	Status          runStatus `json:"status"`
	CancelRequested bool      `json:"cancel_requested"`
}

func runCancelTool(_ context.Context, c *mcpCall) (interface{}, error) {
	var in struct {
		RunID string `json:"run_id"`
	}
	if err := c.decode(&in); err != nil {
		return nil, err
	}
	st, requested, err := c.runs.cancel(in.RunID)
	if err != nil {
		return nil, err
	}
	return runCancelResult{RunID: st.ID, Status: st.Status, CancelRequested: requested}, nil
}
