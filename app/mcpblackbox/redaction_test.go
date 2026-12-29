package mcpblackbox

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"madappgang.com/meroku/testdata/mcp/lab"
)

// REQ-9: each source has a distinct fake value so a missing masking path is observable.
func TestSecretsAndEnvironmentValuesStayOutOfAnswersStderrAndRunArtifacts(t *testing.T) {
	t.Parallel()
	const (
		envValue        = "example-env-value-canary"
		hookValue       = "https://example.com/hooks/example-secret-canary"
		unknownValue    = "example-unknown-value-canary"
		backendAddress  = "module.workloads.aws_ecs_task_definition.backend"
		postgresAddress = "module.postgres.aws_db_instance.database[0]"
		redacted        = "[REDACTED]"
	)
	w := seededWorld(t, "dev", false)
	seedBucket(t, w, "dev")
	w.Write("dev.yaml", w.Read("dev.yaml")+"\nfuture_example_field: "+unknownValue+"\n")

	secrets := []struct{ label, value string }{
		{"environment value", envValue}, {"registered webhook", hookValue}, {"unknown YAML value", unknownValue},
		{"Terraform-sensitive value", lab.DatabasePassword}, {"AWS credential", lab.SecretKey},
	}
	check := func(where, body string) {
		t.Helper()
		for _, secret := range secrets {
			if strings.Contains(body, secret.value) {
				t.Errorf("%s exposed the %s", where, secret.label)
			}
		}
	}
	call := func(tool string, args Args, wantError bool) Args {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), deadline)
		defer cancel()
		res, err := w.session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		must(t, err)
		check(tool+" structured content", jsonText(t, res.StructuredContent))
		for _, content := range res.Content {
			if txt, ok := content.(*mcp.TextContent); ok {
				check(tool+" text content", txt.Text)
			} else {
				check(tool+" content", jsonText(t, content))
			}
		}
		equal(t, tool+" isError", res.IsError, wantError)
		return decodeObject(t, jsonText(t, res.StructuredContent))
	}
	finish := func(ans Args) Args {
		t.Helper()
		run := nonempty(t, ans, "run_id")
		end := time.Now().Add(35 * time.Second)
		for !terminal(ans) && time.Now().Before(end) {
			ans = call("run_status", Args{"run_id": run, "wait_seconds": 1}, false)
		}
		if !terminal(ans) {
			t.Fatal("timed out waiting for the redaction run")
		}
		return ans
	}
	artifacts := func(needPlan bool) {
		t.Helper()
		var files, plans int
		var envInPlan, passwordInPlan bool
		root := filepath.Join(w.Root, ".meroku", "runs")
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if d.Name() == "plan.tfplan" {
				plans++
				if strings.Contains(string(data), envValue) {
					envInPlan = true
				}
				if strings.Contains(string(data), lab.DatabasePassword) {
					passwordInPlan = true
				}
				return nil
			}
			files++
			check(path, string(data))
			return nil
		})
		must(t, err)
		if files == 0 {
			t.Fatal("no run artifacts were inspected")
		}
		if needPlan && (plans == 0 || !envInPlan || !passwordInPlan) {
			t.Fatal("fixture did not pass both the environment value and the Terraform-sensitive value into a saved plan")
		}
	}
	defer func() { check("server stderr", w.Stderr()) }()

	edited := call("config_set_backend", Args{"env": "dev", "set": Args{"workload": Args{
		"backend_env_variables": Args{"EXAMPLE_KEY": envValue}, "slack_webhook": hookValue,
	}}}, false)
	envChange := entry(t, edited["changes"], "path", "workload.backend_env_variables")
	equal(t, "environment variable change mask", fieldAt(t, envChange, "after", "EXAMPLE_KEY"), redacted)
	equal(t, "webhook change mask", entry(t, edited["changes"], "path", "workload.slack_webhook")["after"], redacted)
	config := call("config_get", Args{"env": "dev"}, false)
	equal(t, "environment variable mask", fieldAt(t, config, "config", "workload", "backend_env_variables", "EXAMPLE_KEY"), redacted)
	equal(t, "webhook mask", fieldAt(t, config, "config", "workload", "slack_webhook"), redacted)
	equal(t, "unknown field mask", entry(t, config["unknown_keys"], "path", "future_example_field")["value"], redacted)

	before := w.Read("dev.yaml")
	refused := call("config_set_backend", Args{"env": "dev", "set": Args{"workload": Args{"slack_webhook": redacted}}}, true)
	equal(t, "refusal to store placeholder", fieldAt(t, refused, "error", "code"), "invalid_arguments")
	sameYAML(t, w, "dev.yaml", before)
	call("config_set_database", Args{"env": "dev", "set": Args{"postgres": Args{"enabled": true}}}, false)
	setTerraform(t, w, lab.Terraform{Rules: []Args{
		{"command": "plan", "stderr": []string{"backend diagnostic: " + hookValue, "environment diagnostic: " + envValue}},
		{"command": "apply", "fail_at": postgresAddress, "fail_summary": "Synthetic refusal",
			"fail_detail": "provider rejected " + lab.DatabasePassword + " and " + envValue,
			"stderr":      []string{"registered credential: " + hookValue, "aws credential: " + lab.SecretKey}},
	}})
	plan := finish(call("plan", Args{"env": "dev", "wait_seconds": 1}, false))
	equal(t, "plan status", plan["status"], "succeeded")
	planID := nonempty(t, plan, "plan_id")
	call("plan_show", Args{"plan_id": planID}, false)
	pg := call("plan_show", Args{"plan_id": planID, "address": postgresAddress}, false)
	equal(t, "Terraform parameter mask", entry(t, pg["attributes"], "name", "password")["after"], redacted)
	backend := call("plan_show", Args{"plan_id": planID, "address": backendAddress}, false)
	if entry(t, backend["attributes"], "name", "container_definitions")["after"] == nil {
		t.Fatal("plan_show omitted the environment-carrying attribute")
	}
	artifacts(true)

	apply := finish(call("deploy", Args{"plan_id": planID, "wait_seconds": 0}, false))
	equal(t, "apply status after injected diagnostic", apply["status"], "failed")
	call("run_status", Args{"run_id": apply["run_id"]}, false)
	call("run_cancel", Args{"run_id": apply["run_id"]}, false)
	call("env_status", Args{"env": "dev"}, false)
	w.StopServer()
	artifacts(false)
}
