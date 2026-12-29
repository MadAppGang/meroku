package main

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
