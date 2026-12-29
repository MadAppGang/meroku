package mcpblackbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"madappgang.com/meroku/testdata/mcp/lab"
)

// REQ-2, REQ-6, REQ-15, REQ-17: use the live template, not just the YAML or a canned plan.
func TestNewlyEnabledPostgresRendersEncryptedStorageWithPositiveSize(t *testing.T) {
	t.Parallel()
	w := NewWorld(t)
	w.OK("env_create", creationArgs(t, w))
	// Use the lab's static profile for the AWS phase; creation uses profile metadata.
	w.OK("config_set_environment", Args{"env": "dev", "set": Args{"aws_profile": lab.Profile}})
	w.OK("config_set_database", Args{"env": "dev", "set": Args{"postgres": Args{"enabled": true}}})
	before := w.Read("dev.yaml")
	bucket := nonempty(t, readYAML(t, before), "state_bucket")
	must(t, os.Mkdir(filepath.Join(w.Cloud.Dir, bucket), 0o700))
	makePlan(t, w, "dev", false)
	sameYAML(t, w, "dev.yaml", before)
	equal(t, "postgres.storage_encrypted", postgresArg(t, w, "storage_encrypted").RawEquals(cty.True), true)
	size := postgresArg(t, w, "allocated_storage")
	if size.Type() != cty.Number || !size.GreaterThan(cty.NumberIntVal(0)).True() {
		t.Fatalf("postgres.allocated_storage must be positive; got %s", size.GoString())
	}
}

// REQ-15, REQ-17: legacy storage zero is a rendering fallback, not a YAML edit.
func TestExistingZeroPostgresStorageRendersTwentyWithoutRewritingYAML(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	seedBucket(t, w, "dev")
	before := w.Read("dev.yaml") + "\npostgres:\n  enabled: true\n  allocated_storage: 0 # legacy value\n"
	w.Write("dev.yaml", before)
	equal(t, "migration_pending", w.OK("config_get", Args{"env": "dev"})["migration_pending"], false)
	makePlan(t, w, "dev", false)
	equal(t, "postgres.allocated_storage is 20", postgresArg(t, w, "allocated_storage").RawEquals(cty.NumberIntVal(20)), true)
	sameYAML(t, w, "dev.yaml", before)
}

// REQ-6, REQ-17: explicit false is accepted as an override and warned about.
func TestPostgresEncryptionOptOutReturnsAWarning(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	seedBucket(t, w, "dev")
	out := w.OK("config_set_database", Args{"env": "dev", "set": Args{
		"postgres": Args{"enabled": true, "storage_encrypted": false},
	}})
	requireEncryptionWarning(t, out)
	plan := makePlan(t, w, "dev", false)
	requireEncryptionWarning(t, plan)
	equal(t, "rendered explicit false", postgresArg(t, w, "storage_encrypted").RawEquals(cty.False), true)
}

func requireEncryptionWarning(t *testing.T, out Args) {
	t.Helper()
	for _, warning := range array(t, out["warnings"]) {
		m := object(t, warning)
		details := strings.ToLower(jsonText(t, m))
		if strings.Contains(details, "encrypt") &&
			(strings.Contains(details, "storage") || strings.Contains(details, "postgres") || strings.Contains(details, "database")) {
			nonempty(t, m, "code")
			return
		}
	}
	t.Fatalf("no database storage encryption warning: %v", out["warnings"])
}

func postgresArg(t *testing.T, w *World, key string) cty.Value {
	t.Helper()
	const name = "env/dev/main.tf"
	file, diagnostics := hclsyntax.ParseConfig([]byte(w.Read(name)), name, hcl.InitialPos)
	if diagnostics.HasErrors() {
		t.Fatal(diagnostics.Error())
	}
	for _, block := range file.Body.(*hclsyntax.Body).Blocks {
		if block.Type != "module" || len(block.Labels) != 1 || block.Labels[0] != "postgres" {
			continue
		}
		attr := block.Body.Attributes[key]
		if attr == nil {
			t.Fatalf("postgres module has no %s argument", key)
		}
		val, issues := attr.Expr.Value(nil)
		if issues.HasErrors() || val.IsNull() || !val.IsKnown() {
			t.Fatalf("postgres.%s is not a known value: %v", key, issues)
		}
		return val
	}
	t.Fatal("no postgres module in generated Terraform")
	return cty.NilVal
}
