package mcpblackbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"madappgang.com/meroku/testdata/mcp/lab"
)

const (
	gateReady   = "terraform-started"
	gateRelease = "terraform-continue"
)

func waitForTerraformGate(t *testing.T, w *World, runID string) {
	t.Helper()
	observeRun(t, w, runID, func(ans Args) bool {
		_, err := os.Stat(w.ControlFile(gateReady))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return err == nil && !terminal(ans)
	})
}

func releaseOnExit(t *testing.T, w *World) func() {
	t.Helper()
	release := func() { must(t, os.WriteFile(w.ControlFile(gateRelease), nil, 0o600)) }
	t.Cleanup(release)
	return release
}

// REQ-10, REQ-15, REQ-16: cancel a real in-flight plan; an overlapping plan cannot run.
func TestHeldPlanBlocksAnotherOperationAndCancellationDoesNotWriteYAML(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	seedBucket(t, w, "dev")
	setTerraform(t, w, lab.Terraform{Resources: []lab.Resource{filesBucket("shop-files")},
		Rules: []Args{{"command": "plan", "started_file": gateReady, "wait_for": gateRelease}},
	})
	releaseOnExit(t, w)
	beforeYAML := w.Read("dev.yaml")
	beforeCloud := snapshot(t, w)
	w.Refused("run_not_found", "run_status", Args{"run_id": "no-such-run"})
	w.Refused("run_not_found", "run_cancel", Args{"run_id": "no-such-run"})

	first := w.OK("plan", Args{"env": "dev", "wait_seconds": 0})
	id := nonempty(t, first, "run_id")
	if first["plan_id"] != nil && first["plan_id"] != "" {
		t.Fatal("an unfinished plan had a usable plan_id")
	}
	waitForTerraformGate(t, w, id)
	err := w.Refused("operation_running", "plan", Args{"env": "dev", "wait_seconds": 20})
	equal(t, "busy run ID", err.Details["run_id"], id)
	stopped := w.OK("run_cancel", Args{"run_id": id})
	equal(t, "cancelled run ID", stopped["run_id"], id)
	equal(t, "cancel_requested", stopped["cancel_requested"], true)
	done := observeRun(t, w, id, terminal)
	equal(t, "final status", done["status"], "cancelled")
	if done["plan_id"] != nil && done["plan_id"] != "" {
		t.Fatal("cancelled plan had a usable plan_id")
	}
	again := w.OK("run_cancel", Args{"run_id": id})
	equal(t, "finished run unchanged", again["status"], "cancelled")
	sameYAML(t, w, "dev.yaml", beforeYAML)
	cloudUnchanged(t, w, beforeCloud)
}

// REQ-10: a progress token on a waiting call gets an actual MCP notification.
func TestWaitingForAPlanReceivesProgressWithTheRequestToken(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	seedBucket(t, w, "dev")
	setTerraform(t, w, lab.Terraform{Resources: []lab.Resource{filesBucket("shop-files")},
		Rules: []Args{{"command": "plan", "started_file": gateReady, "wait_for": gateRelease}},
	})
	release := releaseOnExit(t, w)
	id := nonempty(t, w.OK("plan", Args{"env": "dev", "wait_seconds": 0}), "run_id")
	waitForTerraformGate(t, w, id)

	notices := make(chan *mcp.ProgressNotificationParams, 16)
	client := mcp.NewClient(&mcp.Implementation{Name: "progress-observer", Version: "1"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			select {
			case notices <- req.Params:
			default:
			}
		},
	})
	cmd := exec.Command(programs.Meroku, "mcp", "--project-dir", w.Root)
	cmd.Env, cmd.Stderr = w.Env, w.output
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	must(t, err)
	defer session.Close()

	params := &mcp.CallToolParams{Name: "run_status", Arguments: Args{"run_id": id, "wait_seconds": 20}}
	const token = "example-progress"
	params.SetProgressToken(token)
	type result struct {
		out *mcp.CallToolResult
		err error
	}
	answer := make(chan result, 1)
	go func() {
		out, err := session.CallTool(ctx, params)
		answer <- result{out, err}
	}()
	select {
	case p := <-notices:
		equal(t, "progress token", p.ProgressToken, token)
		if p.Progress < 0 {
			t.Fatalf("negative progress: %v", p.Progress)
		}
	case got := <-answer:
		t.Fatalf("waiting ended without a progress notification: %v (%v)", got.out, got.err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for a progress notification")
	}
	release()
	select {
	case got := <-answer:
		must(t, got.err)
		equal(t, "run_status isError", got.out.IsError, false)
	case <-ctx.Done():
		t.Fatal("waiting call did not finish after releasing Terraform")
	}
	done := observeRun(t, w, id, terminal)
	equal(t, "final status", done["status"], "succeeded")
	nonempty(t, done, "plan_id")
}

// REQ-10, REQ-16: disconnect while Terraform is actively applying, not just before or after.
func TestDisconnectedClientCanFollowTheSameApplyAfterRestart(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	seedBucket(t, w, "dev")
	setTerraform(t, w, lab.Terraform{
		Resources: []lab.Resource{filesBucket("shop-files")},
		Rules:     []Args{{"command": "apply", "wait_at": filesAddress, "started_file": gateReady, "wait_for": gateRelease}},
	})
	release := releaseOnExit(t, w)
	plan := makePlan(t, w, "dev", false)
	out := w.OK("deploy", Args{"plan_id": plan["plan_id"], "wait_seconds": 0})
	run := nonempty(t, out, "run_id")
	waitForTerraformGate(t, w, run)
	w.StopServer()
	w.StartServer()
	active := w.OK("run_status", Args{"run_id": run, "wait_seconds": 0})
	equal(t, "reconnected run_id", active["run_id"], run)
	equal(t, "reconnected status", active["status"], "running")
	release()
	done := observeRun(t, w, run, terminal)
	equal(t, "final status", done["status"], "succeeded")
	equal(t, "created resources", fieldAt(t, done, "applied", "created"), float64(1))
	equal(t, "next plan empty", makePlan(t, w, "dev", false)["empty"], true)
}

// REQ-10, REQ-16: failure after the first create still leaves that resource in state.
func TestFailedApplyLeavesCompletedResourceAndReplanShowsOnlyTheRemainder(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	seedBucket(t, w, "dev")
	setTerraform(t, w, lab.Terraform{
		Resources: []lab.Resource{filesBucket("shop-files"), oldBucket()},
		Rules:     []Args{{"command": "apply", "fail_at": oldAddress, "fail_summary": "Synthetic provider refused the second bucket"}},
	})
	plan := makePlan(t, w, "dev", false)
	planAction(t, plan, "create", filesAddress, oldAddress)
	start := w.OK("deploy", Args{"plan_id": plan["plan_id"], "wait_seconds": 0})
	id := nonempty(t, start, "run_id")
	failed := observeRun(t, w, id, terminal)
	equal(t, "failed apply status", failed["status"], "failed")
	equal(t, "created before failure", fieldAt(t, failed, "applied", "created"), float64(1))
	if !strings.Contains(nonempty(t, failed, "next_step"), "plan") {
		t.Fatal("failed apply did not tell the caller to replan")
	}
	planAction(t, makePlan(t, w, "dev", false), "create", oldAddress)
}

// REQ-9, REQ-11: a stale backend lock is reported with its identity and is never silently removed.
func TestPlanReportsAnExistingStateLockWithoutBreakingIt(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	seedBucket(t, w, "dev")
	setTerraform(t, w, lab.Terraform{Resources: []lab.Resource{filesBucket("shop-files")}})
	applyPlan(t, w, makePlan(t, w, "dev", false), false)
	const lockID = "00000000-0000-0000-0000-000000000000"
	state := fixtureBucket("dev") + "/" + fixtureState
	data := jsonText(t, Args{
		"ID": lockID, "Who": "example@builder.example.com", "Operation": "OperationTypeApply",
		"Path": state, "Created": "2026-01-01T00:00:00Z",
	})
	must(t, os.WriteFile(filepath.Join(w.Cloud.Dir, state+".tflock"), []byte(data), 0o600))
	before := snapshot(t, w)
	refused := w.Refused("state_locked", "plan", Args{"env": "dev", "wait_seconds": 25})
	equal(t, "lock id", refused.Details["id"], lockID)
	equal(t, "lock holder", refused.Details["who"], "example@builder.example.com")
	cloudUnchanged(t, w, before)
}
