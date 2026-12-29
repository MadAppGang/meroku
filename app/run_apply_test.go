package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"madappgang.com/meroku/filelock"
)

func yamlLockIsFree(root string) bool {
	lock, err := filelock.Acquire(filepath.Join(root, ".meroku", "yaml.lock"), 0)
	if err != nil {
		return false
	}
	lock.Release()
	return true
}

func startsRunChildWith(t *testing.T, start func(*exec.Cmd) error) {
	t.Helper()
	was := startRunChild
	t.Cleanup(func() { startRunChild = was })
	startRunChild = func(cmd *exec.Cmd) error {
		if !slices.Contains(cmd.Args, "apply") {
			return was(cmd)
		}
		return start(cmd)
	}
}

// A save that comes after the last check waits until Terraform has started. The
// slow preparation of the command keeps nobody waiting.
func TestNoSaveBetweenTheClaimAndTheStart(t *testing.T) {
	p := newJobsProject(t, bucketScenario())
	plan, _ := p.plan(stageMain)

	agreement := terraformBackendAgreement
	defer func() { terraformBackendAgreement = agreement }()
	prepared := false
	terraformBackendAgreement = func(dir, verb string, e Env) error {
		if verb == "apply" {
			if prepared = true; !yamlLockIsFree(p.root) || p.used(plan) {
				t.Error("the command is prepared under the lock of the YAML, or after the claim")
			}
		}
		return agreement(dir, verb, e)
	}

	saved := make(chan error, 1)
	startsRunChildWith(t, func(cmd *exec.Cmd) error {
		if !p.used(plan) {
			t.Error("Terraform starts before the claim")
		}
		go func() {
			saved <- withEnvYAMLLock(p.root, func() error {
				return os.WriteFile(filepath.Join(p.root, "dev.yaml"), []byte(jobsYAML+"# saved\n"), 0o644)
			})
		}()
		select {
		case <-saved:
			t.Error("the YAML was saved between the claim and the start")
			saved <- nil
		case <-time.After(300 * time.Millisecond):
		}
		return cmd.Start()
	})
	p.deployed(plan)
	if err := <-saved; err != nil {
		t.Errorf("the save failed: %v", err)
	}
	if !prepared {
		t.Error("the preparation was not seen")
	}
}

func TestPlanIsGivenBackWhenTerraformDoesNotStart(t *testing.T) {
	p := newJobsProject(t, bucketScenario())
	plan, _ := p.plan(stageMain)
	fail := true
	startsRunChildWith(t, func(cmd *exec.Cmd) error {
		if fail {
			return errors.New("no such program")
		}
		return cmd.Start()
	})
	p.refused(p.deploy(plan), plan, codeInternal)
	if !yamlLockIsFree(p.root) {
		t.Error("the lock of the YAML is still held")
	}
	fail = false
	p.deployed(plan)

	// The plan of an earlier run stays used.
	if st := p.deploy(plan); st.Status != runFailed || st.Error.Code != codePlanUsed || !p.used(plan) {
		t.Errorf("deploy of a used plan: %s %+v", st.Status, st.Error)
	}
}

func TestNeonReleaseClaimsWithItsFirstChange(t *testing.T) {
	root := t.TempDir()
	job := neonReleaseJob{Root: root, EnvName: "dev", Kept: []NeonKeptEntry{{Kind: "database", Database: "shop"}}}
	kept := func() bool {
		entries, err := loadNeonKept(root, "dev")
		if err != nil {
			t.Fatal(err)
		}
		return len(entries) > 0
	}
	claims := 0
	job.Claim = func(change func() error) error {
		claims++
		if kept() {
			t.Error("the first change came before the claim")
		}
		err := change()
		if !kept() {
			t.Error("the first change is not under the claim")
		}
		return err
	}
	if err := releaseNeonObjects(t.Context(), io.Discard, nil, job); err != nil || claims != 1 {
		t.Errorf("%d claims, %v", claims, err)
	}
	refused := errors.New("refused")
	job.Root, job.Claim = t.TempDir(), func(func() error) error { return refused }
	root = job.Root
	if err := releaseNeonObjects(t.Context(), io.Discard, nil, job); !errors.Is(err, refused) || kept() {
		t.Errorf("after a refused claim: %v, kept %t", err, kept())
	}
}

// The state after a failed apply is the one from before it, so it does not have
// the password that the message quotes.
func TestFailedApplyThatLeavesTheStateAsItWas(t *testing.T) {
	const quoted = "planted-new-password"
	line := func(e map[string]any) string {
		data, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	hook := map[string]any{"resource": map[string]any{"addr": "aws_db_instance.main"}, "action": "create"}
	events := []string{
		line(map[string]any{"type": "apply_start", "@message": "aws_db_instance.main: Creating...", "hook": hook}),
		line(map[string]any{"type": "apply_errored", "@message": "aws_db_instance.main: failed with " + quoted, "hook": hook}),
		line(map[string]any{"type": "diagnostic", "@message": "Error: " + quoted, "diagnostic": map[string]any{
			"severity": "error", "summary": "creating with " + quoted, "detail": "it has " + quoted, "address": "aws_db_instance.main"}}),
	}
	p := newJobsProject(t, bucketScenario())
	first, _ := p.plan(stageMain)
	p.deployed(first)
	p.terraform.setScenario(t, secretsScenario(map[string]any{"exit": 1, "stdout": events, "stderr": []string{"stderr has " + quoted}}))
	plan, _ := p.plan(stageMain)
	st := p.run(runRequest{Kind: runDeploy, AppliesRun: plan.ID, Confirmed: true})
	if st.Status != runFailed || st.Error.Code != codeTerraformFailed {
		t.Fatalf("deploy: %s %+v", st.Status, st.Error)
	}
	p.noSecrets(quoted)

	path := filepath.Join(".meroku", "unmasked", st.ID+".log")
	if !strings.Contains(st.Error.Message, filepath.ToSlash(path)) || !strings.Contains(st.Error.Message, "0 of ") {
		t.Errorf("the message does not say where the output is and what was done: %s", st.Error.Message)
	}
	details, _ := json.Marshal(st.Error.Details)
	for _, want := range []string{`"failed":[{"action":"create","address":"aws_db_instance.main"}]`, `"severity":"error"`} {
		if !strings.Contains(string(details), want) {
			t.Errorf("details without %s: %s", want, details)
		}
	}
	data, err := os.ReadFile(filepath.Join(p.root, path))
	if err != nil || strings.Count(string(data), quoted) < 4 {
		t.Errorf("the output for a person: %v\n%s", err, data)
	}
	for name, want := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
		if info, err := os.Stat(filepath.Join(p.root, name)); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v, %v", name, info.Mode(), err)
		}
	}

	if err := p.store.clean("dev", ""); err != nil || !runFileExists(p.root, path) {
		t.Errorf("the output is gone at once: %v", err)
	}
	p.store.now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	if err := p.store.clean("dev", ""); err != nil || runFileExists(p.root, path) {
		t.Errorf("the output is still there after a day: %v", err)
	}
}

func eventLine(t *testing.T, e map[string]any) string {
	t.Helper()
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The state has the secrets of what was finished. Only the resource that failed
// can quote another one, and an error that names no resource.
func TestFailedApplyThatSavesAPart(t *testing.T) {
	const quoted = "planted-new-password"
	const denied = "AccessDenied: not allowed to create the service"
	bucket := map[string]any{"address": "aws_s3_bucket.data", "values": map[string]any{"bucket": "shop-data-dev"}}
	service := map[string]any{"address": "aws_ecs_service.api", "values": map[string]any{"name": "shop_service_dev"}}
	database := func(username string) map[string]any {
		return map[string]any{"address": "aws_db_instance.main", "values": map[string]any{"password": "", "username": username},
			"unknown": []string{"password"}, "sensitive": []string{"password"}}
	}
	about := func(address string) string {
		return eventLine(t, map[string]any{"type": "diagnostic", "@message": "Error: " + quoted, "diagnostic": map[string]any{
			"severity": "error", "summary": "it has " + quoted, "detail": quoted, "address": address}})
	}
	for _, test := range []struct {
		name      string
		before    []map[string]any
		resources []map[string]any
		rule      map[string]any
		code      string
		withheld  bool
		says      []string // in the message
		logs      []string
		keeps     string // in the output for a person
	}{
		{name: "the one with the secret fails", resources: []map[string]any{bucket, database("shop")},
			rule: map[string]any{"fail_at": "aws_db_instance.main", "fail_summary": "it has " + quoted, "fail_detail": quoted},
			code: codeTerraformFailed, withheld: true, says: []string{"1 of 2 changes"},
			logs: []string{"aws_s3_bucket.data: Creation complete", "aws_db_instance.main: (left out)"}},
		{name: "another one fails before it", resources: []map[string]any{bucket, service, database("shop")},
			rule: map[string]any{"fail_at": "aws_ecs_service.api", "fail_summary": denied},
			code: codeTerraformFailed, says: []string{denied}, logs: []string{"aws_s3_bucket.data: Creation complete"}},
		{name: "two errors", resources: []map[string]any{bucket, service, database("shop")},
			rule: map[string]any{"stdout": []string{about("aws_db_instance.main")}, "fail_at": "aws_ecs_service.api", "fail_summary": denied},
			code: codeTerraformFailed, withheld: true, says: []string{denied}},
		{name: "an error without a resource", resources: []map[string]any{bucket, service, database("shop")},
			rule: map[string]any{"stdout": []string{about("")}, "fail_at": "aws_ecs_service.api", "fail_summary": denied},
			code: codeTerraformFailed, withheld: true, says: []string{denied}},
		{name: "only stderr", resources: []map[string]any{database("shop")},
			rule: map[string]any{"stderr": []string{quoted}, "exit": 1}, code: codeTerraformFailed, withheld: true},
		{name: "the state is only in errored.tfstate", resources: []map[string]any{bucket, database("shop")},
			rule: map[string]any{"fail_at": "aws_db_instance.main", "fail_summary": quoted, "errored_state": true},
			code: codeStateNotSaved, withheld: true},
		{name: "the state has the old secret", before: []map[string]any{database("shop")}, resources: []map[string]any{bucket, database("another")},
			rule: map[string]any{"fail_at": "aws_db_instance.main", "fail_summary": quoted}, code: codeTerraformFailed, withheld: true},
		{name: "the secret is in the state", resources: []map[string]any{database("shop"), service},
			rule: map[string]any{"stdout": []string{eventLine(t, map[string]any{"type": "diagnostic", "diagnostic": map[string]any{
				"severity": "error", "summary": "no resource has " + jobsNewPassword}})}, "fail_at": "aws_ecs_service.api", "fail_summary": denied},
			code: codeTerraformFailed, says: []string{denied, "no resource has " + redactedMarker}},
		{name: "the failed one is in the state without the secret", resources: []map[string]any{bucket, database("shop")},
			rule: map[string]any{"fail_at": "aws_db_instance.main", "fail_summary": "it has " + quoted, "fail_saves": map[string]any{"id": "db-1", "password": ""}},
			code: codeTerraformFailed, withheld: true, logs: []string{"aws_db_instance.main: (left out)"}},
		{name: "the failed one is in the state with the secret", resources: []map[string]any{bucket, database("shop")},
			rule: map[string]any{"fail_at": "aws_db_instance.main", "fail_summary": "it has " + quoted, "fail_saves": map[string]any{"id": "db-1", "password": quoted}},
			code: codeTerraformFailed, says: []string{"it has " + redactedMarker}},
		{name: "stderr beside an error", resources: []map[string]any{bucket, service, database("shop")},
			rule: map[string]any{"stderr": []string{"the provider said " + quoted}, "fail_at": "aws_ecs_service.api", "fail_summary": denied},
			code: codeTerraformFailed, withheld: true, says: []string{denied}, keeps: "the provider said " + quoted},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := newJobsProject(t, map[string]any{"resources": test.before})
			if test.before != nil {
				first, _ := p.plan(stageMain)
				p.deployed(first)
			}
			test.rule["command"] = "apply"
			if test.before != nil {
				test.rule["nth"] = 2
			}
			p.terraform.setScenario(t, map[string]any{"resources": test.resources, "rules": []map[string]any{test.rule}})
			plan, _ := p.plan(stageMain)
			st := p.run(runRequest{Kind: runDeploy, AppliesRun: plan.ID, Confirmed: true})
			if st.Status != runFailed || st.Error.Code != test.code {
				t.Fatalf("deploy: %s %+v", st.Status, st.Error)
			}
			p.noSecrets(quoted, jobsNewPassword)
			for _, want := range test.says {
				if !strings.Contains(st.Error.Message, want) {
					t.Errorf("the message does not have %q: %s", want, st.Error.Message)
				}
			}
			for _, want := range test.logs {
				if !strings.Contains(p.log(st.ID), want) {
					t.Errorf("the log does not have %q:\n%s", want, p.log(st.ID))
				}
			}
			path := filepath.Join(".meroku", "unmasked", st.ID+".log")
			if kept := runFileExists(p.root, path); test.code == codeTerraformFailed && (kept != test.withheld || strings.Contains(st.Error.Message, filepath.ToSlash(path)) != test.withheld) {
				t.Errorf("the output is kept: %t, want %t: %s", kept, test.withheld, st.Error.Message)
			}
			if data, _ := os.ReadFile(filepath.Join(p.root, path)); !strings.Contains(string(data), test.keeps) {
				t.Errorf("the kept output does not have %q:\n%s", test.keeps, data)
			}
		})
	}
}

// The raw output is kept only where git cannot take it.
func TestUnmaskedOutputIsOutOfGit(t *testing.T) {
	git := func(p *jobsProject, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = p.root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Skipf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	for _, tracked := range []bool{false, true} {
		p := newJobsProject(t, secretsScenario(map[string]any{"fail_at": "aws_db_instance.main", "fail_summary": "planted-new-password"}))
		p.write(".meroku/.gitignore", "runs/\n")
		git(p, "init", "-q")
		if tracked {
			p.write(".meroku/unmasked/old.log", "old\n")
			git(p, "add", "-f", ".meroku/unmasked/old.log")
		}
		plan, _ := p.plan(stageMain)
		st := p.run(runRequest{Kind: runDeploy, AppliesRun: plan.ID, Confirmed: true})
		if st.Status != runFailed {
			t.Fatalf("deploy: %s", st.Status)
		}
		if kept := runFileExists(p.root, filepath.Join(".meroku", "unmasked", st.ID+".log")); kept == tracked {
			t.Errorf("git tracks files there: %t, and the output is kept: %t", tracked, kept)
		}
		if tracked && !strings.Contains(st.Error.Message, "The output was not kept either: git tracks 1 file(s) in .meroku/unmasked") {
			t.Errorf("the message does not say why nothing was kept: %s", st.Error.Message)
		}
		if status := git(p, "status", "--porcelain", "--untracked-files=all"); strings.Contains(status, st.ID) {
			t.Errorf("git would add the output:\n%s", status)
		}
	}
}

// The error of a command has only the last lines of its output. What shows that
// credentials follow can stand far above them, and be wrapped.
func TestErrorOfALongOutputHasNoCredentials(t *testing.T) {
	const secret = "planted-secret-key"
	for name, start := range map[string][]string{
		"in one line": {"Error: parse failed of process output: {"},
		"wrapped":     {"│ Error: the credentials of the profile cannot be read, parse failed of", "│ process output: {"},
	} {
		output := slices.Clone(start)
		for range 2 * tfRunOutputLines {
			output = append(output, "  "+strings.Repeat("-", 200))
		}
		output = append(output, `  "SecretAccessKey": "`+secret+`"`, "}")
		for _, command := range []string{"init", "plan", "apply"} {
			t.Run(command+" "+name, func(t *testing.T) {
				p := newJobsProject(t, bucketScenario(map[string]any{"command": command, "stderr": output, "exit": 1}))
				st := p.run(runRequest{Kind: runPlan})
				if command == "apply" {
					st = p.deploy(st)
				}
				if st.Status != runFailed || !strings.Contains(st.Error.Message, redactedMarker) {
					t.Fatalf("run: %s %+v", st.Status, st.Error)
				}
				p.noSecrets(secret)
			})
		}
	}
}

// The reads of the state before an apply cut the output of Terraform too.
func TestErrorOfAStateReadHasNoCredentials(t *testing.T) {
	const secret = "planted-secret-key"
	output := []string{"Error: parse failed of process output: {"}
	for range 30 {
		output = append(output, "  -")
	}
	output = append(output, `  "Opaque": "`+secret+`"`, "}")
	p := newJobsProject(t, bucketScenario(map[string]any{"command": "state pull", "stderr": output, "exit": 1}))
	plan, _ := p.plan(stageMain) // renders env/dev
	if plan.Status != runSucceeded {
		t.Fatalf("plan: %s", plan.Status)
	}
	dir := filepath.Join(p.root, "env", "dev")
	for name, read := range map[string]func() ([]byte, error){
		"events": func() ([]byte, error) { return pullTerraformState(t.Context(), dir, "example-dev", "eu-central-1") },
		"neon":   func() ([]byte, error) { return terraformOutputRunner(t.Context(), tfState, dir, "state", "pull") },
	} {
		_, err := read()
		if err == nil || !strings.Contains(err.Error(), redactedMarker) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func lockTableProject(t *testing.T) (*jobsProject, runState) {
	p := newJobsProject(t, bucketScenario())
	p.aws.tables = nil
	plan, _ := p.plan(stageStateBackend)
	return p, plan
}

// Only the request to create the table is under the lock of the YAML. A table
// can take a minute until it is active.
func TestNobodyWaitsForTheLockTable(t *testing.T) {
	p, plan := lockTableProject(t)
	created, waited := false, false
	p.aws.create = func(w http.ResponseWriter, table string) {
		if yamlLockIsFree(p.root) {
			t.Error("a save is possible between the claim and the first change")
		}
		created, p.aws.tables = true, append(p.aws.tables, table)
		fmt.Fprint(w, "{}")
	}
	p.aws.called = func(operation string) {
		if created && operation == "DescribeTable" {
			if waited = true; !yamlLockIsFree(p.root) {
				t.Error("the lock of the YAML is held while the table is created")
			}
		}
	}
	p.deployed(plan)
	if !waited {
		t.Error("nobody waited for the table")
	}
}

// AWS says that it did nothing, so the plan is as good as before. After an error
// of the service itself the table can be there.
func TestPlanIsGivenBackWhenAWSRefusesTheFirstCreation(t *testing.T) {
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	for status, back := range map[int]bool{http.StatusBadRequest: true, http.StatusInternalServerError: false} {
		p, plan := lockTableProject(t)
		t.Setenv("AWS_MAX_ATTEMPTS", "1")
		p.aws.create = func(w http.ResponseWriter, _ string) {
			w.WriteHeader(status)
			fmt.Fprint(w, `{"__type":"com.amazon.coral.service#AccessDeniedException","message":"not allowed"}`)
		}
		st := p.deploy(plan)
		if st.Status != runFailed || st.Error.Code != codeAWSError || !strings.Contains(st.Error.Message, "AccessDenied") {
			t.Fatalf("%d: deploy: %s %+v", status, st.Status, st.Error)
		}
		if p.used(plan) == back || st.Claimed == back {
			t.Errorf("%d: used %t, claimed %t, want the plan back: %t", status, p.used(plan), st.Claimed, back)
		}
		if !back {
			continue
		}
		p.aws.create = func(w http.ResponseWriter, table string) {
			p.aws.tables = append(p.aws.tables, table)
			fmt.Fprint(w, "{}")
		}
		p.deployed(plan)
	}
}

// The SDK repeats a request whose answer was lost, and is then told that the
// table is there. So such an answer is no proof that nothing was made.
func TestPlanStaysUsedWhenAWSHasTheTableAlready(t *testing.T) {
	p, plan := lockTableProject(t)
	requests := 0
	p.aws.create = func(w http.ResponseWriter, table string) {
		if requests++; requests == 1 {
			p.aws.tables = append(p.aws.tables, table)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"__type":"com.amazonaws.dynamodb.v20120810#ResourceInUseException","message":"Table already exists"}`)
	}
	st := p.deploy(plan)
	if st.Status != runFailed || requests != 2 || !p.used(plan) || strings.Contains(st.Error.Message, "Nothing was changed") {
		t.Errorf("%s after %d requests, used %t: %+v", st.Status, requests, p.used(plan), st.Error)
	}
}

func TestRefusedByAWS(t *testing.T) {
	for _, test := range []struct {
		code   string
		status int
		want   bool
	}{
		{"AccessDenied", 403, true},
		{"ValidationException", 400, true},
		{"InternalError", 500, false},
		{"ResourceInUseException", 400, false},
		{"BucketAlreadyOwnedByYou", 409, false},
		{"BucketAlreadyExists", 409, false},
		{"OperationAborted", 409, false},
		{"SomethingInProgress", 409, false},
	} {
		err := fmt.Errorf("creating it: %w", &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: test.status}}, Err: &smithy.GenericAPIError{Code: test.code}}})
		if got := refusedByAWS(err); got != test.want {
			t.Errorf("%s: %t", test.code, got)
		}
	}
}

// The files are generated from the YAML that was checked, also when that file
// is gone and another one is where the command line looks next.
func TestGenerateReadsTheCheckedYAML(t *testing.T) {
	p := newJobsProject(t, bucketScenario())
	e := &preparedEnv{Root: p.root, Name: "dev", Dir: filepath.Join(p.root, "env", "dev"), out: io.Discard}
	if err := e.migrate(); err != nil {
		t.Fatal(err)
	}
	p.remove("dev.yaml")
	another := strings.Replace(strings.Replace(jobsYAML, "shop-state-dev", "another-state-dev", 1), "schema_version: 33", "schema_version: 32", 1)
	p.write("../dev.yaml", another)
	if err := e.generate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(e.Dir, "main.tf")); err != nil || !strings.Contains(string(data), "shop-state-dev") {
		t.Errorf("generated from another file: %v\n%s", err, data)
	}
	if data, err := os.ReadFile(filepath.Join(p.root, "..", "dev.yaml")); err != nil || string(data) != another {
		t.Errorf("the other file was changed: %v\n%s", err, data)
	}
}

// Credentials that Terraform quotes over several lines reach no file of a run.
func TestLogOfInitAndPlanIsMaskedAsAWhole(t *testing.T) {
	quoted := []string{"Error: parse failed of process output: {", `  "SecretAccessKey": "planted-secret-key",`, `  "SessionToken": "planted-session-token"`, "}"}
	exit := 1
	for _, test := range []struct {
		name string
		rule map[string]any
	}{
		{"init", map[string]any{"command": "init", "stderr": quoted}},
		{"init that fails", map[string]any{"command": "init", "stdout": quoted, "exit": exit}},
		{"plan", map[string]any{"command": "plan", "stderr": quoted}},
		{"plan with text", map[string]any{"command": "plan", "stdout": quoted}},
		{"plan that fails", map[string]any{"command": "plan", "stderr": quoted, "exit": exit}},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := newJobsProject(t, bucketScenario(test.rule))
			st := p.run(runRequest{Kind: runPlan})
			if (st.Status == runFailed) != (test.rule["exit"] != nil) {
				t.Fatalf("plan: %s %+v", st.Status, st.Error)
			}
			if !strings.Contains(p.log(st.ID), "parse failed of process output: [REDACTED]") {
				t.Errorf("the log does not have the output:\n%s", p.log(st.ID))
			}
			p.noSecrets("planted-secret-key", "planted-session-token")
		})
	}
}

// A run reads the YAML through a link, as long as it stays in the project.
func TestRunOfAnEnvironmentBehindALink(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "dev.yaml")
	if err := os.WriteFile(outside, []byte(jobsYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, link, target string }{
		{"a file in the project", "dev.yaml", filepath.Join("settings", "dev.yaml")},
		{"a file outside", "dev.yaml", outside},
		{"a directory outside", "project", filepath.Dir(outside)},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := newJobsProject(t, bucketScenario())
			p.write("settings/dev.yaml", jobsYAML)
			if err := os.Remove(filepath.Join(p.root, "dev.yaml")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(test.target, filepath.Join(p.root, test.link)); err != nil {
				t.Fatal(err)
			}
			_, err := loadEnvOfRoot(p.root, "dev")
			selectedEnvironment = ""
			st := p.run(runRequest{Kind: runPlan})
			if !filepath.IsAbs(test.target) {
				if err != nil || st.Status != runSucceeded {
					t.Errorf("%v, run %s %+v", err, st.Status, st.Error)
				}
				return
			}
			if !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("loaded from outside: %v", err)
			}
			if st.Status != runFailed || st.Error.Code != codeEnvNotFound {
				t.Errorf("run: %s %+v", st.Status, st.Error)
			}
			if selectedEnvironment != "" {
				t.Error("the run has read the YAML outside")
			}
		})
	}
}
