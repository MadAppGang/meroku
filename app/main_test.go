package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"madappgang.com/meroku/tfinstall"
)

// TestMain keeps the events state probe off AWS and Terraform. A render with
// no previous main.tf reads the env's S3 state, which is every render in a
// fresh test directory; without a backend to reach, the readers answer what
// a backend without the object answers: nothing deployed, and the bus has
// no subscriber of another account. Tests of the
// probe replace them with their own stubs.
func TestMain(m *testing.M) {
	eventsRemoteStateReader = func(context.Context, Env) ([]byte, error) { return nil, errRemoteStateAbsent }
	eventsStatePuller = func(context.Context, string, string, string) ([]byte, error) {
		return nil, errors.New("No state file was found")
	}
	eventBusSubscribersLister = func(context.Context, Env, string) ([]eventBusSubscriber, error) { return nil, nil }
	terraformResolver = func(context.Context, string, string) (terraformResolution, error) {
		return terraformResolution{
			Install: tfinstall.Result{Binary: tfinstall.Binary{Path: "terraform", Version: pinnedTerraformVersion}},
			Need:    terraformNeed{Version: pinnedTerraformVersion, Reason: terraformNeedNoState},
			Backend: terraformBackend{Workspace: "default"},
		}, nil
	}
	readTerraformStateVersion = func(context.Context, Env) (stateVersionRead, error) { return stateVersionRead{}, nil }
	terraformBackendAgreement = func(string, string, Env) error { return nil }
	terraformInstaller = func() (terraformBinaryInstaller, error) { return testTerraformInstaller{}, nil }
	code := m.Run()
	if fakeTerraformBuild.dir != "" {
		os.RemoveAll(fakeTerraformBuild.dir)
	}
	os.Exit(code)
}

// fakeTerraformBuild is the compiled testdata/faketerraform, built once by the
// first test that needs it and removed by TestMain.
var fakeTerraformBuild struct {
	once sync.Once
	dir  string
	err  error
}

// fakeTerraformDir returns a directory whose only file is the fake terraform,
// named so that a PATH lookup of "terraform" finds it. It reports
// pinnedTerraformVersion unless its scenario says otherwise.
func fakeTerraformDir(t testing.TB) string {
	t.Helper()
	b := &fakeTerraformBuild
	b.once.Do(func() {
		if b.dir, b.err = os.MkdirTemp("", "faketerraform"); b.err != nil {
			return
		}
		name := "terraform"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		build := exec.Command("go", "build", "-ldflags", "-X main.defaultVersion="+pinnedTerraformVersion,
			"-o", filepath.Join(b.dir, name), "./testdata/faketerraform")
		_, source, _, _ := runtime.Caller(0)
		build.Dir = filepath.Dir(source)
		if out, err := build.CombinedOutput(); err != nil {
			b.err = errors.New(err.Error() + "\n" + string(out))
		}
	})
	if b.err != nil {
		t.Fatalf("building the fake terraform: %v", b.err)
	}
	return b.dir
}

// fakeTerraform is one test's fake terraform: its scenario, its state and the
// log of its runs.
type fakeTerraform struct {
	// Dir holds the scenario, the log and, unless the scenario names another
	// file, the state terraform.tfstate.
	Dir string
}

// fakeTerraformCall is one run of the fake terraform. Env has the names of its
// environment variables, Values the values of the harmless ones.
type fakeTerraformCall struct {
	Args   []string
	Dir    string
	PID    int
	Env    []string
	Values map[string]string
	// Files has the content each of the scenario's log_files had when the run
	// started.
	Files map[string]string
}

// newFakeTerraform puts the fake terraform first on PATH for the length of the
// test. scenario is marshalled to the JSON that testdata/faketerraform reads;
// its scenario type lists the keys.
func newFakeTerraform(t testing.TB, scenario any) *fakeTerraform {
	t.Helper()
	bin := fakeTerraformDir(t)
	f := &fakeTerraform{Dir: t.TempDir()}
	f.setScenario(t, scenario)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_TERRAFORM_SCENARIO", filepath.Join(f.Dir, "scenario.json"))
	t.Setenv("FAKE_TERRAFORM_LOG", filepath.Join(f.Dir, "calls.jsonl"))
	return f
}

// setScenario replaces the scenario for the runs that follow.
func (f *fakeTerraform) setScenario(t testing.TB, scenario any) {
	t.Helper()
	data, err := json.MarshalIndent(scenario, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.Dir, "scenario.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// calls are the runs so far, in the order they started.
func (f *fakeTerraform) calls(t testing.TB) []fakeTerraformCall {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.Dir, "calls.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []fakeTerraformCall
	lines := bufio.NewScanner(bytes.NewReader(data))
	lines.Buffer(nil, len(data)+1)
	for lines.Scan() {
		var c fakeTerraformCall
		if err := json.Unmarshal(lines.Bytes(), &c); err != nil {
			t.Fatalf("log of the fake terraform: %v", err)
		}
		out = append(out, c)
	}
	return out
}

// testTerraformInstaller answers every request with the bare name, as if the
// version were in the cache, and never downloads or runs anything.
type testTerraformInstaller struct{}

func (testTerraformInstaller) Ensure(_ context.Context, r tfinstall.Request) (tfinstall.Result, error) {
	return tfinstall.Result{Binary: tfinstall.Binary{Path: "terraform", Version: r.Version, Source: tfinstall.SourceCache}}, nil
}

func (testTerraformInstaller) Reprobe(context.Context, tfinstall.Binary, tfinstall.Request) error {
	return nil
}
