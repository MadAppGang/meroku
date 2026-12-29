package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
)

const (
	ssmTestPostgresYAML = `postgres:
  enabled: true
`
	ssmTestNeonYAML = `neon:
  mode: create
  project: {name: example, org_id: org-example-000, region_id: aws-us-east-1}
  databases:
  - {name: app, create: true}
workload:
  backend_neon: {database: app, access: readwrite}
services:
- name: api
  enabled: true
  neon: {database: app, access: readonly}
`
)

// The backend's token has the parameter of each module that writes one for it,
// and is unknown while one of them is. The tokens of other services stay.
func TestSSMDependencies(t *testing.T) {
	const neonBackend, neonAPI, postgres = "/dev/example/backend/database_url@1", "/dev/example/api/database_url@1", "/dev/example/backend/pg_database_password@1"
	checker := newTerraformChecker(t)
	sectionsProject(t)
	for _, tt := range []struct {
		name, yaml     string
		neon, postgres bool
	}{
		{name: "neither"},
		{name: "Postgres", yaml: ssmTestPostgresYAML, postgres: true},
		{name: "Neon", yaml: ssmTestNeonYAML, neon: true},
		{name: "both", yaml: ssmTestPostgresYAML + ssmTestNeonYAML, neon: true, postgres: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writeDevYAML(t, fmt.Sprintf(minimalEnvYAML, CurrentSchemaVersion)+tt.yaml)
			mainTF, err := generateDev(t)
			if err != nil {
				t.Fatal(err)
			}
			if problems := checker.problems(t, mainTF); len(problems) > 0 {
				t.Errorf("main.tf: %s", strings.Join(problems, "\n"))
			}
			expr := workloadsArgument(t, mainTF, "ssm_dependencies")
			if !tt.neon && !tt.postgres {
				if expr != nil || strings.Contains(mainTF, "ssm_dependencies") {
					t.Error("ssm_dependencies is set without a module that writes a parameter")
				}
				return
			}
			if expr == nil {
				t.Fatal("ssm_dependencies is not set")
			}

			tokens := func(postgresToken, neonToken cty.Value) map[string]cty.Value {
				t.Helper()
				modules := map[string]cty.Value{}
				if tt.neon {
					modules["neon_ssm"] = cty.ObjectVal(map[string]cty.Value{"dependency_tokens": cty.ObjectVal(map[string]cty.Value{
						"backend": neonToken, "api": cty.StringVal(neonAPI)})})
				}
				if tt.postgres {
					modules["postgres"] = cty.ObjectVal(map[string]cty.Value{"backend_password_token": postgresToken})
				}
				v, diags := expr.Value(&hcl.EvalContext{
					Variables: map[string]cty.Value{"module": cty.ObjectVal(modules)},
					Functions: map[string]function.Function{"merge": stdlib.MergeFunc, "lookup": stdlib.LookupFunc},
				})
				if diags.HasErrors() {
					t.Fatal(diags)
				}
				return v.AsValueMap()
			}

			known := tokens(cty.StringVal(postgres), cty.StringVal(neonBackend))
			backend := known["backend"].AsString()
			if strings.Contains(backend, postgres) != tt.postgres || strings.Contains(backend, neonBackend) != tt.neon {
				t.Errorf("the token of the backend is %q", backend)
			}
			if api, has := known["api"]; has != tt.neon || has && api.AsString() != neonAPI {
				t.Errorf("the token of the service: %#v", known["api"])
			}

			unknown := cty.UnknownVal(cty.String)
			if got := tokens(unknown, cty.StringVal(neonBackend)); got["backend"].IsKnown() == tt.postgres || tt.neon && !got["api"].IsKnown() {
				t.Errorf("with a new database password: %#v", got)
			}
			if got := tokens(cty.StringVal(postgres), unknown); got["backend"].IsKnown() == tt.neon || tt.neon && !got["api"].IsKnown() {
				t.Errorf("with a new database_url: %#v", got)
			}
		})
	}
}

func workloadsArgument(t *testing.T, mainTF, name string) hclsyntax.Expression {
	t.Helper()
	file, diags := hclsyntax.ParseConfig([]byte(mainTF), "main.tf", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	for _, b := range file.Body.(*hclsyntax.Body).Blocks {
		if b.Type == "module" && b.Labels[0] == "workloads" {
			if attribute := b.Body.Attributes[name]; attribute != nil {
				return attribute.Expr
			}
			return nil
		}
	}
	t.Fatal("main.tf has no module workloads")
	return nil
}
