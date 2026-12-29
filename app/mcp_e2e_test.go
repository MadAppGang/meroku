package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"madappgang.com/meroku/testdata/mcp/lab"
)

// These tests run the real meroku mcp over stdio, with the SDK's client on the
// other side. What meroku reaches is local: see testdata/mcp/lab.

// e2eDeadline ends a wait for something that does not happen.
const e2eDeadline = 40 * time.Second

func TestMCPEndToEnd(t *testing.T) {
	if !lab.Supported() {
		t.Skip("meroku deploys over MCP only on macOS and Linux")
	}
	if testing.Short() {
		t.Skip("builds and runs meroku")
	}
	programs, err := lab.Build(t.TempDir(), ".", testHasRace())
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		run  func(*testing.T, lab.Programs)
	}{
		{"life of an environment", testMCPLifeOfAnEnvironment},
		{"the DNS zone first", testMCPDeployCreatesTheDNSZoneFirst},
		{"an existing DNS zone", testMCPDeployImportsAnExistingDNSZone},
		{"Neon objects around the projects", testMCPDeployReleasesNeonObjectsAroundTheProjects},
		{"a deploy without its server and its worker", testMCPDeployOutlivesItsServerAndItsWorker},
		{"a big plan to destroy", testMCPBigPlanToDestroy},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			test.run(t, programs)
		})
	}
}

// testHasRace reports whether this test runs with the race detector. The
// meroku it starts then has it too.
func testHasRace() bool {
	info, ok := debug.ReadBuildInfo()
	return ok && slices.Contains(info.Settings, debug.BuildSetting{Key: "-race", Value: "true"})
}

// mcpWorld is a synthetic project with an MCP server on it.
type mcpWorld struct {
	*lab.Project
	t       *testing.T
	meroku  string
	session *mcp.ClientSession
	server  *exec.Cmd

	mu       sync.Mutex
	messages bytes.Buffer // what servers wrote to stdout
	stderr   bytes.Buffer
}

func newMCPWorld(t *testing.T, programs lab.Programs, meroku string, env ...string) *mcpWorld {
	t.Helper()
	source, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	project, err := lab.NewProject(t.TempDir(), source, programs)
	if err != nil {
		t.Fatal(err)
	}
	project.Env = append(project.Env, env...)
	w := &mcpWorld{Project: project, t: t, meroku: meroku}
	t.Cleanup(func() {
		w.stopServer()
		w.Cloud.Close()
		if t.Failed() {
			_ = os.WriteFile(w.ControlFile("go on"), nil, 0o600) // ends a Terraform that still waits
			t.Logf("stderr of the server:\n%s", w.stderr.String())
		}
	})
	w.startServer()
	return w
}

// lockedWriter keeps what several goroutines write.
type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

type teeReadCloser struct {
	io.Reader
	io.Closer
}

func (w *mcpWorld) startServer() {
	w.t.Helper()
	w.server = exec.Command(w.meroku, "mcp", "--project-dir", w.Root)
	w.server.Env = w.Env
	w.server.Stderr = lockedWriter{&w.mu, &w.stderr}
	in, inErr := w.server.StdinPipe()
	out, outErr := w.server.StdoutPipe()
	if err := errors.Join(inErr, outErr, w.server.Start()); err != nil {
		w.t.Fatal(err)
	}
	transport := &mcp.IOTransport{Reader: teeReadCloser{io.TeeReader(out, lockedWriter{&w.mu, &w.messages}), out}, Writer: in}
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil)
	session, err := client.Connect(w.t.Context(), transport, nil)
	if err != nil {
		w.t.Fatalf("connecting: %v", err)
	}
	w.session = session
}

func (w *mcpWorld) stopServer() {
	if w.session == nil {
		return
	}
	_ = w.session.Close() // the server may be gone already
	_ = w.server.Wait()
	w.session = nil
}

// killServer ends the server as a crash does.
func (w *mcpWorld) killServer() {
	w.t.Helper()
	if err := w.server.Process.Kill(); err != nil {
		w.t.Fatal(err)
	}
	w.stopServer()
}

type toolArgs = map[string]any

func (w *mcpWorld) callTool(tool string, in toolArgs) (json.RawMessage, *toolError) {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(w.t.Context(), e2eDeadline)
	defer cancel()
	res, err := w.session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: in})
	if err != nil {
		w.t.Fatalf("%s %v: %v", tool, in, err)
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		w.t.Fatal(err)
	}
	var fromText, structured any
	if text, ok := res.Content[0].(*mcp.TextContent); !ok || json.Unmarshal([]byte(text.Text), &fromText) != nil || json.Unmarshal(data, &structured) != nil || !reflect.DeepEqual(fromText, structured) {
		w.t.Fatalf("%s: the text is not the structured result %s", tool, data)
	}
	if !res.IsError {
		return data, nil
	}
	var refused struct{ Error *toolError }
	if err := json.Unmarshal(data, &refused); err != nil || refused.Error == nil {
		w.t.Fatalf("%s failed without an error object: %s", tool, data)
	}
	return nil, refused.Error
}

// callOK calls a tool that must succeed.
func callOK[T any](w *mcpWorld, tool string, in toolArgs) T {
	w.t.Helper()
	data, refused := w.callTool(tool, in)
	if refused != nil {
		w.t.Fatalf("%s %v failed: %s: %s\n%v\nnext: %s", tool, in, refused.Code, refused.Message, refused.Details, refused.NextStep)
	}
	var out T
	if err := json.Unmarshal(data, &out); err != nil {
		w.t.Fatalf("%s: %v in %s", tool, err, data)
	}
	return out
}

// refused calls a tool that must fail with a code.
func (w *mcpWorld) refused(code string, tool string, in toolArgs) *toolError {
	w.t.Helper()
	data, err := w.callTool(tool, in)
	if err == nil {
		w.t.Fatalf("%s %v succeeded, want the error %s: %s", tool, in, code, data)
	}
	if string(err.Code) != code {
		w.t.Fatalf("%s %v: error %s (%s), want %s", tool, in, err.Code, err.Message, code)
	}
	return err
}

func (w *mcpWorld) read(name string) string {
	w.t.Helper()
	data, err := os.ReadFile(filepath.Join(w.Root, name))
	if err != nil {
		w.t.Fatal(err)
	}
	return string(data)
}

func (w *mcpWorld) write(name, content string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.Root, name), []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *mcpWorld) terraform(t lab.Terraform) {
	w.t.Helper()
	if err := w.SetTerraform(t); err != nil {
		w.t.Fatal(err)
	}
}

// waitFor polls until done.
func (w *mcpWorld) waitFor(what string, done func() bool) {
	w.t.Helper()
	for deadline := time.Now().Add(e2eDeadline); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			w.t.Fatalf("%s did not happen in %s", what, e2eDeadline)
		}
	}
}

func (w *mcpWorld) exists(file string) bool {
	_, err := os.Stat(file)
	return err == nil
}

func (w *mcpWorld) snapshot() map[string]string {
	w.t.Helper()
	s, err := w.Cloud.Snapshot()
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

// plan makes a plan and checks that it changed nothing outside this machine.
func (w *mcpWorld) plan(in toolArgs, stage planStage) planToolResult {
	w.t.Helper()
	before, requests := w.snapshot(), len(w.Cloud.Requests())
	p := callOK[planToolResult](w, "plan", in)
	if after := w.snapshot(); !reflect.DeepEqual(before, after) {
		w.t.Errorf("the plan changed AWS from %v to %v", objectNames(before), objectNames(after))
	}
	for _, r := range w.Cloud.Requests()[requests:] {
		if r.Changes {
			w.t.Errorf("the plan sent a request that changes something: %+v", r)
		}
	}
	if p.Status != runSucceeded || p.PlanID == "" || p.Stage != stage {
		w.t.Fatalf("plan %v = status %s, plan_id %q, stage %s, want a finished plan of the stage %s", in, p.Status, p.PlanID, p.Stage, stage)
	}
	return p
}

// deploy applies a plan that must succeed.
func (w *mcpWorld) deploy(p planToolResult, confirm bool) runView {
	w.t.Helper()
	in := toolArgs{"plan_id": p.PlanID}
	if confirm {
		in["confirm"] = true
	}
	r := callOK[runView](w, "deploy", in)
	if r.Status != runSucceeded {
		w.t.Fatalf("deploy of the stage %s: %s %+v", p.Stage, r.Status, r.Error)
	}
	return r
}

func objectNames(m map[string]string) []string {
	var out []string
	for name := range m {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// changeSettings calls a config_set tool and checks that the file differs from
// before in exactly the given lines: everything else is the same byte for byte.
func (w *mcpWorld) changeSettings(tool string, in toolArgs, removed, added []string) {
	w.t.Helper()
	in["env"] = "dev"
	before := w.read("dev.yaml")
	callOK[toolArgs](w, tool, in)
	gone, new := changedLines(before, w.read("dev.yaml"))
	if !slices.Equal(gone, removed) || !slices.Equal(new, added) {
		w.t.Errorf("%s %v\nremoved %q\n   want %q\n  added %q\n   want %q", tool, in, gone, removed, new, added)
	}
}

// changedLines are the lines only a and only b have, by the longest common
// subsequence.
func changedLines(a, b string) (gone, added []string) {
	x, y := strings.SplitAfter(a, "\n"), strings.SplitAfter(b, "\n")
	common := make([][]int, len(x)+1)
	for i := range common {
		common[i] = make([]int, len(y)+1)
	}
	for i := len(x) - 1; i >= 0; i-- {
		for j := len(y) - 1; j >= 0; j-- {
			if x[i] == y[j] {
				common[i][j] = common[i+1][j+1] + 1
			} else {
				common[i][j] = max(common[i+1][j], common[i][j+1])
			}
		}
	}
	i, j := 0, 0
	for i < len(x) || j < len(y) {
		switch {
		case i < len(x) && j < len(y) && x[i] == y[j]:
			i, j = i+1, j+1
		case j == len(y) || i < len(x) && common[i+1][j] >= common[i][j+1]:
			gone = append(gone, x[i])
			i++
		default:
			added = append(added, y[j])
			j++
		}
	}
	return gone, added
}

// noSecrets checks everything meroku has written: its messages, stderr and the
// files of its runs.
func (w *mcpWorld) noSecrets(secrets ...string) {
	w.t.Helper()
	w.mu.Lock()
	written := map[string]string{"a message": w.messages.String(), "stderr": w.stderr.String()}
	w.mu.Unlock()
	for line := range strings.Lines(written["a message"]) {
		var message struct{ JSONRPC string }
		if err := json.Unmarshal([]byte(line), &message); err != nil || message.JSONRPC != "2.0" {
			w.t.Errorf("stdout has a line that is no message: %.200q", line)
		}
	}
	runs := filepath.Join(w.Root, ".meroku", "runs")
	err := filepath.WalkDir(runs, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		name, _ := filepath.Rel(w.Root, path) // both are below Root
		written[name] = string(data)
		return err
	})
	if err != nil {
		w.t.Error(err)
	}
	for where, text := range written {
		if filepath.Base(where) == runPlanFile {
			continue // Terraform's own file holds the values it will apply
		}
		for _, secret := range secrets {
			if i := strings.Index(text, secret); i >= 0 {
				w.t.Errorf("%s has the secret %q: ...%s", where, secret, text[max(0, i-120):i+len(secret)])
			}
		}
	}
}

// noUnknownRequests checks that the cloud had an answer to everything.
func (w *mcpWorld) noUnknownRequests() {
	w.t.Helper()
	for _, r := range w.Cloud.Requests() {
		if r.Unknown {
			w.t.Errorf("the lab does not know the request %+v", r)
		}
		if r.AccessKey == "EXAMPLEKEYOFTHESHELL" {
			w.t.Errorf("a request was signed with the keys of the shell: %+v", r)
		}
	}
}

func (w *mcpWorld) createEnv() {
	w.t.Helper()
	callOK[envCreateResultForTest](w, "env_create", toolArgs{"name": "dev", "project": "example", "aws_profile": lab.Profile,
		"account_id": lab.Account, "vpc_cidr": "10.42.0.0/16"})
}

type envCreateResultForTest struct {
	File   string
	Config map[string]any
}

func testMCPLifeOfAnEnvironment(t *testing.T, programs lab.Programs) {
	const (
		written = "planted-written-by-hand"
		sent    = "planted-sent-by-the-agent"
	)
	w := newMCPWorld(t, programs, programs.Meroku, "EXAMPLE_TOKEN=planted-in-the-shell")
	const vpc = "module.vpc.aws_vpc.main"

	if list := callOK[envListResultForTest](w, "env_list", toolArgs{}); len(list.Environments) != 0 {
		t.Fatalf("a new project has the environments %+v", list.Environments)
	}
	w.createEnv()
	w.refused("env_exists", "env_create", toolArgs{"name": "dev", "project": "example", "aws_profile": lab.Profile, "account_id": lab.Account})
	list := callOK[envListResultForTest](w, "env_list", toolArgs{})
	if len(list.Environments) != 1 || list.Environments[0].Name != "dev" || list.Environments[0].Region != lab.Region || list.Environments[0].Problem != nil {
		t.Fatalf("env_list = %+v", list)
	}
	if s := callOK[envStatusResult](w, "env_status", toolArgs{"env": "dev"}); s.Deployed.State != "not_deployed" || s.Config.Error != nil {
		t.Fatalf("a new environment: %+v", s)
	}

	// A person edits the file too.
	text := w.read("dev.yaml")
	for _, r := range [][2]string{
		{"schema_version:", "# Owned by the platform team.\n\nschema_version:"},
		{"vpc_cidr: 10.42.0.0/16\n", "vpc_cidr: 10.42.0.0/16   # agreed with the network team\n"},
		{"    TEST: passed\n", "    # Read by the login page.\n    SESSION_KEY: '" + written + "' # rotate every year\n"},
		{"buckets: []\n", "buckets:\n  # Uploads of users.\n  - {name: uploads, public: false}\n"},
	} {
		if !strings.Contains(text, r[0]) {
			t.Fatalf("the new file has no %q:\n%s", r[0], text)
		}
		text = strings.Replace(text, r[0], r[1], 1)
	}
	w.write("dev.yaml", text)

	config := callOK[toolArgs](w, "config_get", toolArgs{"env": "dev", "sections": []string{"workload", "buckets"}})
	if data, _ := json.Marshal(config); !strings.Contains(string(data), "SESSION_KEY") {
		t.Errorf("config_get hides that SESSION_KEY is set: %s", data)
	}
	w.changeSettings("config_set_backend", toolArgs{"set": toolArgs{"workload": toolArgs{"backend_env_variables": toolArgs{"API_KEY": sent}}}}, nil,
		[]string{"    API_KEY: " + sent + "\n"})
	w.changeSettings("config_set_services", toolArgs{"set": toolArgs{"services": []toolArgs{{"name": "api", "docker_image": "registry.example/api:1", "container_port": 8080, "cpu": 256, "memory": 512, "desired_count": 1}}}},
		[]string{"services: []\n"}, []string{"services:\n", "- name: api\n", "  docker_image: registry.example/api:1\n",
			"  container_port: 8080\n", "  cpu: 256\n", "  memory: 512\n", "  desired_count: 1\n"})
	w.changeSettings("config_set_storage", toolArgs{"set": toolArgs{"buckets": []toolArgs{{"name": "reports"}}}}, nil, []string{"  - name: reports\n"})
	w.changeSettings("config_set_database", toolArgs{"set": toolArgs{"postgres": toolArgs{"enabled": true, "dbname": "example"}}},
		[]string{"  enabled: false\n", "  dbname: \"\"\n"}, []string{"  enabled: true\n", "  dbname: \"example\"\n"})

	unchanged := w.read("dev.yaml")
	w.refused("validation_failed", "config_set_network", toolArgs{"env": "dev", "set": toolArgs{"vpc_cidr": "172.16.0.0/16"}})
	w.refused("unknown_path", "config_set_network", toolArgs{"env": "dev", "set": toolArgs{"vpc_size": "large"}})
	if w.read("dev.yaml") != unchanged {
		t.Error("a refused change changed the file")
	}

	// The first deploy, in two stages.
	backend := w.plan(toolArgs{"env": "dev"}, stageStateBackend)
	if !backend.MoreStages || len(backend.Items) == 0 {
		t.Errorf("the plan of the state backend: more_stages %v, items %+v", backend.MoreStages, backend.Items)
	}
	if r := w.deploy(backend, false); r.NextStep == nil || !strings.Contains(*r.NextStep, "plan") {
		t.Errorf("after the first stage next_step is %v", r.NextStep)
	}
	first := w.plan(toolArgs{"env": "dev"}, stageMain)
	if first.MoreStages || first.NeedsConfirm || !slices.Contains(first.Changes.Create, vpc) {
		t.Errorf("the first plan of everything: %+v", first.planResult)
	}
	shown := callOK[planShowResultForTest](w, "plan_show", toolArgs{"plan_id": first.PlanID, "address": "module.workloads.aws_ecs_task_definition.backend"})
	if len(shown.Attributes) == 0 {
		t.Errorf("plan_show shows no attributes")
	}
	w.refused("wrong_plan_kind", "destroy", toolArgs{"plan_id": first.PlanID, "confirm": true})
	if r := w.deploy(first, false); r.Applied.Created != first.Counts.Create || r.NextStep != nil {
		t.Errorf("the deploy created %d of %d, next_step %v", r.Applied.Created, first.Counts.Create, r.NextStep)
	}
	w.refused("plan_used", "deploy", toolArgs{"plan_id": first.PlanID})
	status := callOK[envStatusResult](w, "env_status", toolArgs{"env": "dev"})
	if status.Deployed.State != "deployed" || status.Deployed.Resources == nil || *status.Deployed.Resources != first.Counts.Create || status.StateLock != nil || status.Busy != nil {
		t.Errorf("after the deploy: %+v", status)
	}
	if again := w.plan(toolArgs{"env": "dev"}, stageMain); !again.Empty || again.MoreStages {
		t.Errorf("the second plan is not empty: %+v", again.planResult)
	}

	// A change that replaces the network.
	w.changeSettings("config_set_network", toolArgs{"set": toolArgs{"vpc_cidr": "10.43.0.0/16"}},
		[]string{"vpc_cidr: 10.42.0.0/16   # agreed with the network team\n"}, []string{"vpc_cidr: 10.43.0.0/16   # agreed with the network team\n"})
	replace := w.plan(toolArgs{"env": "dev"}, stageMain)
	if !replace.NeedsConfirm || !slices.Contains(replace.Changes.Replace, vpc) {
		t.Fatalf("the plan of another vpc_cidr: %+v", replace.planResult)
	}
	before := w.snapshot()
	w.refused("confirmation_required", "deploy", toolArgs{"plan_id": replace.PlanID})

	// The plan is out of date after an edit by hand.
	w.write("dev.yaml", strings.Replace(w.read("dev.yaml"), "backend_desired_count: 1", "backend_desired_count: 2", 1))
	w.refused("plan_stale", "deploy", toolArgs{"plan_id": replace.PlanID, "confirm": true})
	if after := w.snapshot(); !reflect.DeepEqual(before, after) {
		t.Errorf("a refused deploy changed AWS")
	}
	replace = w.plan(toolArgs{"env": "dev"}, stageMain)
	if !slices.Contains(replace.Changes.Update, "module.workloads.aws_ecs_service.backend") {
		t.Errorf("the new plan does not have the edit: %+v", replace.Changes)
	}
	w.deploy(replace, true)

	// A deploy that is cancelled half-way.
	w.changeSettings("config_set_services", toolArgs{"set": toolArgs{"services": []toolArgs{{"name": "api", "desired_count": 3}, {"name": "worker", "desired_count": 2}}}},
		[]string{"  desired_count: 1\n"}, []string{"  desired_count: 3\n", "- name: worker\n", "  desired_count: 2\n"})
	partial := w.plan(toolArgs{"env": "dev"}, stageMain)
	last := "module.workloads.aws_ecs_service.services[\"worker\"]"
	w.terraform(lab.Terraform{Rules: []map[string]any{{"command": "apply", "wait_at": "module.workloads.aws_cloudwatch_log_group.services[\"worker\"]", "wait_for": "go on", "started_file": "started"}}})
	running := callOK[runView](w, "deploy", toolArgs{"plan_id": partial.PlanID, "confirm": partial.NeedsConfirm, "wait_seconds": 0})
	if running.Status.ended() || running.NextStep == nil || !strings.Contains(*running.NextStep, running.RunID) {
		t.Fatalf("a deploy that goes on: %+v", running)
	}
	w.waitFor("the apply", func() bool { return w.exists(w.ControlFile("started")) })
	if s := callOK[envStatusResult](w, "env_status", toolArgs{"env": "dev"}); s.CurrentRun == nil || s.CurrentRun.RunID != running.RunID || s.Busy == nil {
		t.Errorf("env_status during a deploy: current_run %+v, busy %+v", s.CurrentRun, s.Busy)
	}
	w.refused("operation_running", "plan", toolArgs{"env": "dev"})
	callOK[toolArgs](w, "run_cancel", toolArgs{"run_id": running.RunID})
	cancelled := callOK[runView](w, "run_status", toolArgs{"run_id": running.RunID})
	if cancelled.Status != runCancelled || cancelled.NextStep == nil {
		t.Errorf("after run_cancel: %+v %+v", cancelled.runSummaryView, cancelled.Error)
	}
	w.terraform(lab.Terraform{})
	rest := w.plan(toolArgs{"env": "dev"}, stageMain)
	if !slices.Contains(rest.Changes.Create, last) || rest.Counts.Create >= partial.Counts.Create {
		t.Errorf("after the cancelled deploy the plan creates %v, before it %v", rest.Changes.Create, partial.Changes.Create)
	}
	w.deploy(rest, rest.NeedsConfirm)

	// The end.
	gone := w.plan(toolArgs{"env": "dev", "destroy": true}, stageDestroy)
	if !gone.NeedsConfirm || gone.Counts.Delete == 0 || len(gone.DataLost) == 0 {
		t.Errorf("the plan to destroy: %+v", gone.planResult)
	}
	w.refused("wrong_plan_kind", "deploy", toolArgs{"plan_id": gone.PlanID, "confirm": true})
	w.refused("confirmation_required", "destroy", toolArgs{"plan_id": gone.PlanID})
	if r := callOK[runView](w, "destroy", toolArgs{"plan_id": gone.PlanID, "confirm": true}); r.Status != runSucceeded || r.Applied.Deleted != gone.Counts.Delete {
		t.Errorf("destroy: %s %+v, deleted %d of %d", r.Status, r.Error, r.Applied.Deleted, gone.Counts.Delete)
	}
	if s := callOK[envStatusResult](w, "env_status", toolArgs{"env": "dev"}); s.Deployed.State != "not_deployed" || s.LastRun == nil || !s.LastRun.Destroy {
		t.Errorf("after the destroy: %+v, last run %+v", s.Deployed, s.LastRun)
	}

	w.stopServer()
	w.noSecrets(written, sent, lab.SecretKey, lab.DatabasePassword, "planted-in-the-shell")
	w.noUnknownRequests()
}

type envListResultForTest struct {
	Environments []mcpEnv
}

type planShowResultForTest struct {
	Attributes []planAttributeValues
}

// createEnvWithBackend makes dev with its state backend.
func (w *mcpWorld) createEnvWithBackend(tool string, set toolArgs) {
	w.t.Helper()
	w.createEnv()
	callOK[toolArgs](w, tool, toolArgs{"env": "dev", "set": set})
	w.deploy(w.plan(toolArgs{"env": "dev"}, stageStateBackend), false)
}

const (
	labZone   = "module.domain.aws_route53_zone.domain[0]"
	labDomain = "dev.example.com" // the environment's part of example.com
)

func testMCPDeployCreatesTheDNSZoneFirst(t *testing.T, programs lab.Programs) {
	w := newMCPWorld(t, programs, programs.MerokuOnline)
	w.Cloud.Delegate(labDomain, "ns1.registrar.example", "ns2.registrar.example")
	w.createEnvWithBackend("config_set_network", toolArgs{"domain": toolArgs{"enabled": true, "domain_name": "example.com"}})

	zone := w.plan(toolArgs{"env": "dev"}, stageDNSZone)
	if !zone.MoreStages || !slices.Contains(zone.Changes.Create, labZone) || slices.Contains(zone.Changes.Create, "module.vpc.aws_vpc.main") {
		t.Errorf("the plan of the zone: %+v", zone.planResult)
	}
	w.deploy(zone, zone.NeedsConfirm)
	servers := []string{"ns-1.awsdns.example", "ns-2.awsdns.example"}
	w.Cloud.AddZone(lab.Zone{ID: lab.ZoneID, Name: labDomain, NameServers: servers})

	refused := w.refused("dns_delegation_required", "plan", toolArgs{"env": "dev"})
	for _, ns := range servers {
		if data, _ := json.Marshal(refused); !strings.Contains(string(data), ns) {
			t.Errorf("the error does not name the name server %s: %s", ns, data)
		}
	}
	w.Cloud.Delegate(labDomain, servers...)
	rest := w.plan(toolArgs{"env": "dev"}, stageMain)
	if rest.MoreStages || slices.Contains(rest.Changes.Create, labZone) || !slices.Contains(rest.Changes.Create, "module.domain.aws_acm_certificate.subdomains") {
		t.Errorf("the plan after the delegation: %+v", rest.planResult)
	}
	w.deploy(rest, rest.NeedsConfirm)
	if again := w.plan(toolArgs{"env": "dev"}, stageMain); !again.Empty {
		t.Errorf("the last plan is not empty: %+v", again.planResult)
	}
	w.noUnknownRequests()
}

func testMCPDeployImportsAnExistingDNSZone(t *testing.T, programs lab.Programs) {
	w := newMCPWorld(t, programs, programs.MerokuOnline)
	w.createEnvWithBackend("config_set_backend", toolArgs{"workload": toolArgs{"backend_desired_count": 1}})
	w.deploy(w.plan(toolArgs{"env": "dev"}, stageMain), false)

	servers := []string{"ns-1.awsdns.example", "ns-2.awsdns.example"}
	w.Cloud.AddZone(lab.Zone{ID: lab.ZoneID, Name: labDomain, NameServers: servers})
	w.Cloud.Delegate(labDomain, servers...)
	callOK[toolArgs](w, "config_set_network", toolArgs{"env": "dev", "set": toolArgs{"domain": toolArgs{"enabled": true, "domain_name": "example.com"}}})

	zone := w.plan(toolArgs{"env": "dev"}, stageDNSZoneImport)
	if !zone.MoreStages || !slices.Equal(zone.Changes.Import, []string{labZone}) || zone.Counts.Create != 0 {
		t.Errorf("the plan of the import: %+v", zone.planResult)
	}
	w.deploy(zone, zone.NeedsConfirm)
	rest := w.plan(toolArgs{"env": "dev"}, stageMain)
	if slices.Contains(rest.Changes.Create, labZone) || !slices.Contains(rest.Changes.Create, "module.domain.aws_acm_certificate.subdomains") {
		t.Errorf("the plan after the import: %+v", rest.planResult)
	}
	w.deploy(rest, rest.NeedsConfirm)
	if again := w.plan(toolArgs{"env": "dev"}, stageMain); !again.Empty {
		t.Errorf("the last plan is not empty: %+v", again.planResult)
	}
	w.noUnknownRequests()
}

func testMCPDeployReleasesNeonObjectsAroundTheProjects(t *testing.T, programs lab.Programs) {
	const (
		token         = "planted-neon-token"
		ownerPassword = "planted-neon-password"
	)
	w := newMCPWorld(t, programs, programs.MerokuOnline, "NEON_API_KEY="+token)
	// neon is what Neon has after a stage; the lab's Terraform creates nothing there.
	neon := func(databases ...string) {
		p := lab.NeonProject{Token: token}
		if len(databases) > 0 {
			p = lab.NeonProject{ID: lab.NeonID, Name: "example-dev", Org: "org-example", Branch: lab.NeonBranch, Owner: "neondb_owner",
				Password: ownerPassword, Token: token, PGVersion: 17, Databases: databases}
		}
		w.Cloud.SetNeon(p)
	}
	neon()
	w.createEnvWithBackend("config_set_database", toolArgs{"neon": toolArgs{"mode": "create",
		"project":   toolArgs{"name": "example-dev", "org_id": "org-example", "region_id": "aws-eu-central-1", "pg_version": 17},
		"databases": []toolArgs{{"name": "app", "create": true}, {"name": "audit", "create": true}}}})
	callOK[toolArgs](w, "config_set_backend", toolArgs{"env": "dev", "set": toolArgs{"workload": toolArgs{"backend_neon": toolArgs{"database": "app", "access": "readwrite"}}}})

	projects := w.plan(toolArgs{"env": "dev"}, stageNeonProjects)
	if !projects.MoreStages || !slices.Contains(projects.Changes.Create, "module.neon.neon_project.this[0]") {
		t.Errorf("the plan of the projects: %+v", projects.planResult)
	}
	w.deploy(projects, false)
	neon("neondb", "app", "audit")
	w.deploy(w.plan(toolArgs{"env": "dev"}, stageMain), false)
	if again := w.plan(toolArgs{"env": "dev"}, stageMain); !again.Empty {
		t.Fatalf("the plan after the first deploy is not empty: %+v", again.planResult)
	}

	// audit leaves the settings, and somebody has deleted it in Neon as well.
	// Its state record goes before the plan of the projects, which would refuse
	// to delete it; what connected to it goes after, before the plan of the rest,
	// which would try to connect.
	callOK[toolArgs](w, "config_set_database", toolArgs{"env": "dev", "unset": []string{"neon.databases[audit]"},
		"set": toolArgs{"neon": toolArgs{"databases": []toolArgs{{"name": "orders", "create": true}}}}})
	neon("neondb", "app")

	release := func(want string) {
		t.Helper()
		p := w.plan(toolArgs{"env": "dev"}, stageNeonRelease)
		if !p.MoreStages || !p.NeedsConfirm || !slices.ContainsFunc(p.Items, func(i stageItem) bool { return strings.HasPrefix(i.Name, want) }) {
			t.Errorf("the plan of a release without %s: %+v", want, p.planResult)
		}
		before := w.snapshot()
		w.refused("confirmation_required", "deploy", toolArgs{"plan_id": p.PlanID})
		if !reflect.DeepEqual(before, w.snapshot()) {
			t.Error("a refused release changed the state")
		}
		w.deploy(p, true)
	}
	release("module.neon.neon_database.created[\"audit\"]")
	projects = w.plan(toolArgs{"env": "dev"}, stageNeonProjects)
	if want := []string{"module.neon.neon_database.created[\"orders\"]"}; !slices.Equal(projects.Changes.Create, want) || projects.NeedsConfirm {
		t.Errorf("the second plan of the projects creates %v, want %v", projects.Changes.Create, want)
	}
	w.deploy(projects, false)
	neon("neondb", "app", "orders")
	release("module.neon_access_neon_audit_")
	rest := w.plan(toolArgs{"env": "dev"}, stageMain)
	if rest.MoreStages || rest.Counts.Delete != 0 {
		t.Errorf("the plan of the rest: %+v", rest.planResult)
	}
	w.deploy(rest, rest.NeedsConfirm)
	if again := w.plan(toolArgs{"env": "dev"}, stageMain); !again.Empty {
		t.Errorf("the last plan is not empty: %+v", again.planResult)
	}

	w.stopServer()
	w.noSecrets(token, ownerPassword, lab.RolePassword)
	w.noUnknownRequests()
}

// A deploy belongs to its own process: it goes on when the server is gone, and
// its Terraform goes on when that process is gone too.
func testMCPDeployOutlivesItsServerAndItsWorker(t *testing.T, programs lab.Programs) {
	w := newMCPWorld(t, programs, programs.Meroku)
	w.createEnvWithBackend("config_set_backend", toolArgs{"workload": toolArgs{"backend_desired_count": 1}})
	hold := func(at string) {
		w.terraform(lab.Terraform{Rules: []map[string]any{{"command": "apply", "wait_at": at, "wait_for": "go on", "started_file": "started"}}})
	}
	started := func() bool { return w.exists(w.ControlFile("started")) }
	goOn := func() {
		if err := errors.Join(os.Remove(w.ControlFile("started")), os.WriteFile(w.ControlFile("go on"), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
	}

	hold("module.vpc.aws_vpc.main")
	first := w.plan(toolArgs{"env": "dev"}, stageMain)
	run := callOK[runView](w, "deploy", toolArgs{"plan_id": first.PlanID, "wait_seconds": 0})
	w.waitFor("the apply", started)
	w.killServer()
	w.startServer()
	if r := callOK[runView](w, "run_status", toolArgs{"env": "dev", "wait_seconds": 0}); r.RunID != run.RunID || r.Status != runRunning {
		t.Errorf("a new server shows the run as %+v", r.runSummaryView)
	}
	goOn()
	if r := callOK[runView](w, "run_status", toolArgs{"run_id": run.RunID}); r.Status != runSucceeded || r.Applied.Created != first.Counts.Create {
		t.Errorf("the deploy ended as %+v %+v", r.runSummaryView, r.Error)
	}

	if err := os.Remove(w.ControlFile("go on")); err != nil {
		t.Fatal(err)
	}
	callOK[toolArgs](w, "config_set_storage", toolArgs{"env": "dev", "set": toolArgs{"buckets": []toolArgs{{"name": "reports"}, {"name": "uploads"}}}})
	hold("module.s3.aws_s3_bucket.this[\"reports\"]")
	run = callOK[runView](w, "deploy", toolArgs{"plan_id": w.plan(toolArgs{"env": "dev"}, stageMain).PlanID, "wait_seconds": 0})
	w.waitFor("the second apply", started)
	record := struct{ PID int }{}
	if err := json.Unmarshal([]byte(w.read(filepath.Join(".meroku", "runs", run.RunID, runRecordFile))), &record); err != nil || record.PID == 0 {
		t.Fatalf("the record of the run has no process: %v", err)
	}
	worker, err := os.FindProcess(record.PID)
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Kill(); err != nil {
		t.Fatal(err)
	}
	var left runView
	w.waitFor("the end of the worker", func() bool {
		left = callOK[runView](w, "run_status", toolArgs{"run_id": run.RunID, "wait_seconds": 0})
		return left.Status.ended()
	})
	if left.Status != runInterrupted || left.TerraformRunning == nil || !*left.TerraformRunning {
		t.Errorf("without its worker the run is %+v", left.runSummaryView)
	}
	w.refused("operation_running", "plan", toolArgs{"env": "dev"})
	goOn()
	left = callOK[runView](w, "run_status", toolArgs{"run_id": run.RunID})
	if left.TerraformRunning == nil || *left.TerraformRunning || left.NextStep == nil {
		t.Errorf("after the end of Terraform the run is %+v", left.runSummaryView)
	}
	w.terraform(lab.Terraform{})
	if again := w.plan(toolArgs{"env": "dev"}, stageMain); !again.Empty {
		t.Errorf("Terraform did not finish its apply: %+v", again.planResult)
	}
	w.noUnknownRequests()
}

func testMCPBigPlanToDestroy(t *testing.T, programs lab.Programs) {
	const total = 1000
	w := newMCPWorld(t, programs, programs.Meroku)
	// A credential_process that reads its stdin to the end. It would take the
	// client's messages if it got the server's.
	script := w.ControlFile("credentials.sh")
	config := fmt.Sprintf("[profile %s]\nregion = %s\ncredential_process = /bin/sh %q\n", lab.Profile, lab.Region, script)
	keys := fmt.Sprintf("cat >/dev/null\necho '{\"Version\": 1, \"AccessKeyId\": %q, \"SecretAccessKey\": %q}'\n", lab.AccessKey, lab.SecretKey)
	if err := errors.Join(os.WriteFile(script, []byte(keys), 0o600), os.WriteFile(w.AWSConfig, []byte(config), 0o600), os.Remove(w.AWSCredentials)); err != nil {
		t.Fatal(err)
	}
	many := lab.Terraform{Resources: make([]lab.Resource, total)}
	for i := range many.Resources {
		many.Resources[i] = lab.Resource{Address: fmt.Sprintf("module.s3.aws_s3_bucket.this[\"bucket-%04d\"]", i), Values: map[string]any{"bucket": i}}
	}
	w.terraform(many)
	w.createEnvWithBackend("config_set_backend", toolArgs{"workload": toolArgs{"backend_desired_count": 1}})
	w.deploy(w.plan(toolArgs{"env": "dev"}, stageMain), false)

	gone := w.plan(toolArgs{"env": "dev", "destroy": true}, stageDestroy)
	seen := map[string]bool{}
	for _, address := range gone.Changes.Delete {
		seen[address] = true
	}
	if gone.Counts.Delete != total || len(seen) != total || len(gone.Details)+gone.DetailsOmitted != total {
		t.Errorf("the plan deletes %d, names %d, has %d details and omits %d", gone.Counts.Delete, len(seen), len(gone.Details), gone.DetailsOmitted)
	}
	page := callOK[planPageForTest](w, "plan_show", toolArgs{"plan_id": gone.PlanID, "offset": total - 1})
	if page.Total != total || len(page.Details) != 1 {
		t.Errorf("the last page has %d of %d changes", len(page.Details), page.Total)
	}
	w.refused("confirmation_required", "destroy", toolArgs{"plan_id": gone.PlanID})
	if r := callOK[runView](w, "destroy", toolArgs{"plan_id": gone.PlanID, "confirm": true}); r.Status != runSucceeded || r.Applied.Deleted != total {
		t.Errorf("destroy: %s %+v, deleted %d", r.Status, r.Error, r.Applied.Deleted)
	}
	w.stopServer()
	w.noSecrets(lab.SecretKey)
	w.noUnknownRequests()
}

type planPageForTest struct {
	Total   int
	Details []json.RawMessage
}
