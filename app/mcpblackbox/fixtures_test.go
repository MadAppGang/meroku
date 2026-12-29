package mcpblackbox

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	"madappgang.com/meroku/testdata/mcp/lab"
)

const (
	fixtureSchema = 33 // Current schema in the public env_list example.
	fixtureState  = "state.tfstate"
	projectName   = "shop"
)

func fixtureBucket(env string) string { return "shop-terraform-state-" + env }

func fixtureYAML(env string, prod bool) string {
	return fmt.Sprintf(`# Configuration kept by the project owner.
schema_version: %d
project: 'shop'
env: %s
is_prod: %t
region: "%s"
aws_profile: %s
account_id: '%s'
state_bucket: %s
state_file: %s
use_default_vpc: false
vpc_cidr: 10.42.0.0/16
ecr_strategy: local

workload:
  # Keep the health endpoint spelling and quotes.
  backend_health_endpoint: "/health/live"
  bucket_postfix: demo123
  backend_image_port: 8080
  backend_cpu: "256"
  backend_memory: '512'
`, fixtureSchema, env, prod, lab.Region, lab.Profile, lab.Account, fixtureBucket(env), fixtureState)
}

func seededWorld(t *testing.T, env string, prod bool) *World {
	t.Helper()
	w := NewWorld(t)
	w.Write(env+".yaml", fixtureYAML(env, prod))
	return w
}

func jsonText(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	must(t, err)
	return string(data)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func equal(t *testing.T, field string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %v; want %v", field, got, want)
	}
}

func sameYAML(t *testing.T, w *World, name, want string) {
	t.Helper()
	got := w.Read(name)
	if got == want {
		return
	}
	for i := 0; i < min(len(got), len(want)); i++ {
		if got[i] != want[i] {
			t.Fatalf("%s first differs at byte %d (line %d): got %#x, want %#x", name, i, strings.Count(want[:i], "\n")+1, got[i], want[i])
		}
	}
	t.Fatalf("%s has %d bytes; want %d", name, len(got), len(want))
}

func object(t *testing.T, v any) Args {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("expected JSON object, got %T", v)
	}
	return m
}

func array(t *testing.T, v any) []any {
	t.Helper()
	a, ok := v.([]any)
	if !ok {
		t.Fatalf("expected JSON array, got %T", v)
	}
	return a
}

func entry(t *testing.T, list any, key string, value any) Args {
	t.Helper()
	for _, item := range array(t, list) {
		m := object(t, item)
		if reflect.DeepEqual(m[key], value) {
			return m
		}
	}
	t.Fatalf("no entry with %s=%v in %v", key, value, list)
	return nil
}

func fieldAt(t *testing.T, v any, path ...string) any {
	t.Helper()
	for _, key := range path {
		switch v.(type) {
		case []any:
			v = entry(t, v, "name", key)
		default:
			v = object(t, v)[key]
		}
	}
	return v
}

func nonempty(t *testing.T, ans Args, field string) string {
	t.Helper()
	s, ok := ans[field].(string)
	if !ok || s == "" {
		t.Fatalf("expected %s to be a nonempty string: %v", field, ans)
	}
	return s
}

func readYAML(t *testing.T, src string) Args {
	t.Helper()
	var out Args
	must(t, yaml.Unmarshal([]byte(src), &out))
	return out
}

func seedBucket(t *testing.T, w *World, env string) {
	t.Helper()
	must(t, os.Mkdir(filepath.Join(w.Cloud.Dir, fixtureBucket(env)), 0o700))
}

func snapshot(t *testing.T, w *World) map[string]string {
	t.Helper()
	s, err := w.Cloud.Snapshot()
	must(t, err)
	return s
}

func cloudUnchanged(t *testing.T, w *World, before map[string]string) {
	t.Helper()
	after := snapshot(t, w)
	if !maps.Equal(before, after) {
		t.Fatal("planning or refusal changed the synthetic cloud/state")
	}
}

func setTerraform(t *testing.T, w *World, scenario lab.Terraform) {
	t.Helper()
	must(t, w.SetTerraform(scenario))
}

// Wait via the protocol so the tests do not assume how quickly a worker starts.
func observeRun(t *testing.T, w *World, runID string, ready func(Args) bool) Args {
	t.Helper()
	end := time.Now().Add(35 * time.Second)
	var status Args
	for time.Now().Before(end) {
		status = w.OK("run_status", Args{"run_id": runID, "wait_seconds": 1})
		equal(t, "run_status.run_id", status["run_id"], runID)
		if ready(status) {
			return status
		}
		if terminal(status) {
			t.Fatalf("run %s ended before the expected condition: %v", runID, status)
		}
	}
	t.Fatalf("timed out waiting for run %s: %v", runID, status)
	return nil
}

func terminal(ans Args) bool {
	switch ans["status"] {
	case "succeeded", "failed", "cancelled", "interrupted":
		return true
	}
	return false
}

func finishRun(t *testing.T, w *World, ans Args) Args {
	t.Helper()
	if terminal(ans) {
		return ans
	}
	return observeRun(t, w, nonempty(t, ans, "run_id"), terminal)
}

func successfulRun(t *testing.T, w *World, ans Args) Args {
	t.Helper()
	ans = finishRun(t, w, ans)
	if ans["status"] != "succeeded" {
		t.Fatalf("expected a successful run: %v", ans)
	}
	return ans
}

func makePlan(t *testing.T, w *World, env string, destroy bool) Args {
	t.Helper()
	ans := successfulRun(t, w, w.OK("plan", Args{"env": env, "destroy": destroy, "wait_seconds": 1}))
	id := nonempty(t, ans, "plan_id")
	if id == nonempty(t, ans, "run_id") {
		t.Fatal("plan_id is the run_id")
	}
	return ans
}

func applyPlan(t *testing.T, w *World, plan Args, confirm bool) Args {
	t.Helper()
	tool := "deploy"
	if plan["destroy"] == true {
		tool = "destroy"
	}
	return successfulRun(t, w, w.OK(tool, Args{
		"plan_id": nonempty(t, plan, "plan_id"), "confirm": confirm, "wait_seconds": 1,
	}))
}
