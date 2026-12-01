package main

import (
	"regexp"
	"strings"
	"testing"
)

func iamWarning(t *testing.T, e map[string]interface{}) *ConfigWarning {
	t.Helper()
	inputs := webWarningInputs("dev")
	inputs.EnvFile = "dev.yaml"
	inputs.Siblings = func(dir, self string) ([]vpcCIDRUse, error) { return nil, nil }
	var result *ConfigWarning
	for _, w := range envLevelWarnings(e, inputs) {
		if w.Code != "appsync_iam_bundled_schema" {
			continue
		}
		if result != nil {
			t.Fatal("duplicate IAM schema warning")
		}
		if w.Item.Kind != "env" || !strings.HasSuffix(w.Docs, "modules/appsync/README.md#aws_iam") {
			t.Fatalf("wrong warning metadata: %+v", w)
		}
		copy := w
		result = &copy
	}
	return result
}

// REQ-10: the warning describes exactly the provider/schema configuration the renderer selects.
func TestAppSyncIAMWarningMatchesRenderer(t *testing.T) {
	values := []struct {
		name  string
		v     interface{}
		truth bool
	}{
		{"absent", nil, false}, {"null", nil, false}, {"false", false, false}, {"empty_string", "", false}, {"zero", 0, false}, {"float_zero", 0.0, false}, {"empty_list", []interface{}{}, false}, {"empty_map", map[interface{}]interface{}{}, false},
		{"true", true, true}, {"quoted_true", "true", true}, {"quoted_false", "false", true}, {"yes", "yes", true}, {"one", 1, true}, {"list", []interface{}{true}, true},
	}
	for _, key := range []string{"schema", "enabled", "iam_auth_enabled"} {
		for _, tc := range values {
			if key == "iam_auth_enabled" && tc.name != "absent" && tc.name != "false" && tc.name != "true" {
				continue
			}
			t.Run(key+"/"+tc.name, func(t *testing.T) {
				e, a := iamRenderEnv("oidc")
				a["iam_auth_enabled"] = true
				a["schema"] = false
				if tc.name == "absent" {
					delete(a, key)
				} else {
					a[key] = tc.v
				}
				want := tc.truth
				if key == "schema" {
					want = !want
				}
				block := appsyncModuleBlock(t, renderAppSyncTemplate(t, e))
				rendered := block != "" && strings.Contains(block, "iam_auth_enabled = true") && !strings.Contains(block, "schema_file")
				warn := iamWarning(t, e) != nil
				if rendered != want || warn != rendered {
					t.Fatalf("bundled schema with IAM: want %t, rendered %t, warned %t\n%s", want, rendered, warn, block)
				}
			})
		}
	}
}

// REQ-10: adding IAM changes issuer checks only on a previously single-mode OIDC API.
func TestAppSyncIAMWarningIssuerCaveat(t *testing.T) {
	issuer := regexp.MustCompile(`(?i)\biss\b`)
	for _, tc := range []struct {
		mode, name string
		key        interface{}
		caveat     bool
	}{{"oidc", "absent", nil, true}, {"oidc", "off", false, true}, {"oidc", "quoted_off", "false", true}, {"oidc", "on", true, false}, {"oidc", "quoted_on", "true", false}, {"cognito", "absent", nil, false}, {"lambda", "absent", nil, false}} {
		t.Run(tc.mode+"/"+tc.name, func(t *testing.T) {
			e, a := iamRenderEnv(tc.mode)
			a["iam_auth_enabled"] = true
			if tc.key != nil {
				a["api_key_enabled"] = tc.key
			}
			w := iamWarning(t, e)
			if w == nil {
				t.Fatal("missing bundled schema warning")
			}
			if !strings.Contains(w.Detail, "@aws_iam") || issuer.MatchString(w.Detail) != tc.caveat {
				t.Errorf("unexpected detail (want iss caveat: %t): %s", tc.caveat, w.Detail)
			}
		})
	}
}
