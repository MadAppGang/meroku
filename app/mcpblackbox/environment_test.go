package mcpblackbox

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"madappgang.com/meroku/testdata/mcp/lab"
)

// REQ-1, REQ-3: real stdio discovery and both representations of a result.
func TestAdvertisesTheTypedToolsAndAnswersInBothMCPFormats(t *testing.T) {
	t.Parallel()
	w := NewWorld(t)
	want := map[string][]string{
		"config_get": {"env", "sections"},
		"env_list":   {},
		"env_status": {"env"},
		"env_create": {"name", "aws_profile", "project", "region", "vpc_cidr"},
		"plan":       {"env", "destroy", "allow_comment_loss", "wait_seconds"},
		"plan_show":  {"plan_id", "address", "offset"},
		"deploy":     {"plan_id", "confirm", "wait_seconds"},
		"destroy":    {"plan_id", "confirm", "wait_seconds"},
		"run_status": {"run_id", "env", "wait_seconds"},
		"run_cancel": {"run_id"},
	}
	for _, name := range []string{"environment", "network", "backend", "services", "scheduled_tasks",
		"event_tasks", "database", "storage", "messaging", "web", "compute"} {
		want["config_set_"+name] = []string{"env", "set", "unset", "rename", "dry_run", "allow_comment_loss"}
	}
	tools := w.Tools()
	equal(t, "tool count", len(tools), len(want))
	for _, tool := range tools {
		fields, ok := want[tool.Name]
		if !ok {
			t.Fatalf("unexpected or duplicate tool %q", tool.Name)
		}
		delete(want, tool.Name)
		var schema Args
		must(t, json.Unmarshal([]byte(jsonText(t, tool.InputSchema)), &schema))
		equal(t, tool.Name+" schema type", schema["type"], "object")
		if len(fields) != 0 {
			props := object(t, schema["properties"])
			for _, name := range fields {
				nonempty(t, object(t, props[name]), "type")
			}
		}
	}
	listed := callWire(t, w, "env_list", Args{}, false)
	root := nonempty(t, listed, "project_dir")
	resolved, err := filepath.EvalSymlinks(root)
	must(t, err)
	wantRoot, err := filepath.EvalSymlinks(w.Root)
	must(t, err)
	equal(t, "project directory", resolved, wantRoot)
	refused := callWire(t, w, "env_list", Args{"unknown_key": true}, true)
	equal(t, "env_list refusal", fieldAt(t, refused, "error", "code"), "invalid_arguments")
}

func callWire(t *testing.T, w *World, tool string, args Args, wantError bool) Args {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), deadline)
	defer cancel()
	res, err := w.session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	must(t, err)
	equal(t, tool+" isError", res.IsError, wantError)
	var structured Args
	must(t, json.Unmarshal([]byte(jsonText(t, res.StructuredContent)), &structured))
	if structured == nil {
		t.Fatalf("%s returned no structured JSON object", tool)
	}
	if len(res.Content) != 1 {
		t.Fatalf("%s returned %d content blocks, want its JSON text", tool, len(res.Content))
	}
	body, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("%s content type = %T, want text", tool, res.Content[0])
	}
	var plain Args
	must(t, json.Unmarshal([]byte(body.Text), &plain))
	if jsonText(t, plain) != jsonText(t, structured) {
		t.Fatalf("%s text and structured JSON disagree", tool)
	}
	return structured
}

// REQ-2, REQ-16: root precedence, section selection, and missing envs.
func TestReadsBothLayoutsAndUsesTheRootCopyWhenNamesCollide(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	w.Write("project/dev.yaml", fixtureYAML("dev", true))
	w.Write("project/staging.yaml", fixtureYAML("staging", false))
	got := w.OK("env_list", Args{})
	envs := got["environments"]
	dev := entry(t, envs, "name", "dev")
	equal(t, "dev file", filepath.ToSlash(nonempty(t, dev, "file")), "dev.yaml")
	equal(t, "dev is_prod", dev["is_prod"], false)
	if dev["problem"] == nil || dev["problem"] == "" {
		t.Fatal("collision was not reported")
	}
	staging := entry(t, envs, "name", "staging")
	equal(t, "staging file", filepath.ToSlash(nonempty(t, staging, "file")), "project/staging.yaml")

	section := w.OK("config_get", Args{"env": "dev", "sections": []string{"workload"}})
	config := object(t, section["config"])
	equal(t, "selected section count", len(config), 1)
	equal(t, "workload port", fieldAt(t, config, "workload", "backend_image_port"), float64(8080))
	nonempty(t, section, "digest")
	seedBucket(t, w, "dev")
	status := w.OK("env_status", Args{"env": "dev"})
	equal(t, "deployment state", fieldAt(t, status, "deployed", "state"), "not_deployed")
	sameYAML(t, w, "dev.yaml", fixtureYAML("dev", false))
	sameYAML(t, w, "project/dev.yaml", fixtureYAML("dev", true))
	sameYAML(t, w, "project/staging.yaml", fixtureYAML("staging", false))
	for _, tool := range []string{"config_get", "env_status", "plan"} {
		w.Refused("env_not_found", tool, Args{"env": "missing"})
	}
}

// A named profile with both pieces of identity metadata, without real credentials.
func creationArgs(t *testing.T, w *World) Args {
	t.Helper()
	cfg := "[profile " + lab.Profile + "]\nregion = " + lab.Region +
		"\n\n[profile example-create]\nregion = " + lab.Region +
		"\nsso_account_id = " + lab.Account + "\nsso_region = " + lab.Region +
		"\nsso_role_name = Example\nsso_start_url = https://example.com/start\n"
	must(t, os.WriteFile(w.AWSConfig, []byte(cfg), 0o600))
	var credentials strings.Builder
	for _, profile := range []string{lab.Profile, "example-create"} {
		credentials.WriteString("[" + profile + "]\naws_access_key_id = " + lab.AccessKey + "\naws_secret_access_key = " + lab.SecretKey + "\n\n")
	}
	must(t, os.WriteFile(w.AWSCredentials, []byte(credentials.String()), 0o600))
	return Args{"name": "dev", "project": projectName, "aws_profile": "example-create", "vpc_cidr": "10.42.0.0/16"}
}

// REQ-2: identity, backend, and state settings are populated and the second create is non-writing.
func TestCreatesACompleteEnvironmentButNeverOverwritesIt(t *testing.T) {
	t.Parallel()
	w := NewWorld(t)
	args := creationArgs(t, w)
	out := w.OK("env_create", args)
	file := nonempty(t, out, "file")
	if !filepath.IsAbs(file) {
		file = filepath.Join(w.Root, file)
	}
	gotFile, err := filepath.EvalSymlinks(file)
	must(t, err)
	wantFile, err := filepath.EvalSymlinks(filepath.Join(w.Root, "dev.yaml"))
	must(t, err)
	equal(t, "created file", gotFile, wantFile)
	before := w.Read("dev.yaml")
	disk := readYAML(t, before)
	for key, want := range (Args{
		"project": projectName, "env": "dev", "is_prod": false, "region": lab.Region,
		"aws_profile": "example-create", "account_id": lab.Account, "use_default_vpc": false, "vpc_cidr": "10.42.0.0/16",
	}) {
		equal(t, key, disk[key], want)
	}
	for _, key := range []string{"state_bucket", "state_file"} {
		nonempty(t, disk, key)
	}
	workload := object(t, disk["workload"])
	if value := workload["backend_runtime"]; value != nil {
		equal(t, "backend runtime", value, "fargate")
	}
	if pg, present := disk["postgres"]; present && pg != nil && object(t, pg)["enabled"] == true {
		t.Fatal("env_create enabled Postgres by default")
	}
	read := w.OK("config_get", Args{"env": "dev"})
	equal(t, "new file migration_pending", read["migration_pending"], false)
	equal(t, "new file schema_version", read["schema_version"], float64(fixtureSchema))
	nonempty(t, read, "digest")
	w.Refused("env_exists", "env_create", args)
	sameYAML(t, w, "dev.yaml", before)
}

// REQ-2, REQ-14, REQ-16: newer and ambiguous files fail without a write.
func TestRejectsFilesWithNewerSchemasOrDuplicateKeys(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ code, src string }{
		{"schema_too_new", strings.Replace(fixtureYAML("dev", false), "schema_version: 33", "schema_version: 100000", 1)},
		{"yaml_ambiguous", fixtureYAML("dev", false) + "is_prod: true\n"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			t.Parallel()
			w := NewWorld(t)
			w.Write("dev.yaml", tc.src)
			w.Refused(tc.code, "config_get", Args{"env": "dev"})
			w.Refused(tc.code, "config_set_environment", Args{"env": "dev", "set": Args{"log_retention_days": 14}})
			sameYAML(t, w, "dev.yaml", tc.src)
		})
	}
}

// REQ-14, REQ-15: a due migration can persist, but not on read, and not at the expense of unrelated bytes.
func TestEditAndPlanMigrateOldFilesWithoutReformattingUnrelatedLines(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"edit", "plan"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			w := seededWorld(t, "dev", false)
			before := strings.Replace(w.Read("dev.yaml"), "schema_version: 33", "schema_version: 32", 1)
			w.Write("dev.yaml", before)
			read := w.OK("config_get", Args{"env": "dev"})
			equal(t, "migration_pending before writing", read["migration_pending"], true)
			sameYAML(t, w, "dev.yaml", before)
			var out Args
			if operation == "edit" {
				out = w.OK("config_set_network", Args{"env": "dev", "set": Args{"egress_strategy": "nat_gateway"}})
				nonempty(t, out, "backup")
			} else {
				seedBucket(t, w, "dev")
				out = makePlan(t, w, "dev", false)
			}
			equal(t, "migrated", out["migrated"], true)
			after := w.Read("dev.yaml")
			equal(t, "saved schema", readYAML(t, after)["schema_version"], fixtureSchema)
			lines := strings.Split(after, "\n")
			for _, keep := range []string{"# Configuration kept by the project owner.", "project: 'shop'", `region: "eu-central-1"`,
				"  # Keep the health endpoint spelling and quotes.", `  backend_health_endpoint: "/health/live"`} {
				if !slices.Contains(lines, keep) {
					t.Errorf("migration lost or reformatted %q", keep)
				}
			}
		})
	}
}

// REQ-18: the config character limit can be avoided by reading a small section.
func TestOversizedConfigGetIsRefusedButSmallSectionStillReads(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	before := strings.Replace(w.Read("dev.yaml"), "/health/live", "/"+strings.Repeat("a", 101000), 1)
	w.Write("dev.yaml", before)
	w.Refused("result_too_large", "config_get", Args{"env": "dev"})
	got := w.OK("config_get", Args{"env": "dev", "sections": []string{"region"}})
	equal(t, "selected region", fieldAt(t, got, "config", "region"), lab.Region)
	sameYAML(t, w, "dev.yaml", before)
}

// REQ-16, REQ-18: argument constraints reject requests before a run can start.
func TestRefusesUnsafeEnvironmentNamesAndOutOfRangeWaits(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	for _, name := range []string{"../dev", "nested/dev", "dev..yaml", "dns", strings.Repeat("a", 65)} {
		_, refusal := w.Call("config_get", Args{"env": name})
		if refusal == nil {
			t.Errorf("config_get accepted invalid environment name %q", name)
		}
	}
	for _, wait := range []int{-1, 111} {
		w.Refused("invalid_arguments", "plan", Args{"env": "dev", "wait_seconds": wait})
	}
	sameYAML(t, w, "dev.yaml", fixtureYAML("dev", false))
}
