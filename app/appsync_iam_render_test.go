package main

import (
	"gopkg.in/yaml.v2"
	"regexp"
	"strings"
	"testing"
)

func iamRenderEnv(mode string) (map[string]interface{}, map[string]interface{}) {
	a := map[string]interface{}{"enabled": true, "auth_mode": mode}
	e := appsyncEnvMap(a)
	switch mode {
	case "oidc":
		a["oidc_issuer"] = "https://idp.example.com"
	case "lambda":
		a["jwks_uri"] = "https://idp.example.com/.well-known/jwks.json"
	case "cognito":
		e["cognito"] = map[string]interface{}{"enabled": true}
	}
	return e, a
}

// REQ-4: adding IAM preserves mode-specific arguments and their whitespace.
func TestMainTemplate_IAMAuthIsOptIn(t *testing.T) {
	stanza := regexp.MustCompile(`^\n  # [^\n]+\n  # [^\n]+\n  iam_auth_enabled = true\n\}$`)
	for _, mode := range []string{"oidc", "cognito", "lambda"} {
		t.Run(mode, func(t *testing.T) {
			e, a := iamRenderEnv(mode)
			absent := appsyncModuleBlock(t, renderAppSyncTemplate(t, e))
			if absent == "" || strings.Contains(absent, "iam_auth_enabled") {
				t.Fatalf("unexpected default module:\n%s", absent)
			}
			a["iam_auth_enabled"] = true
			on := appsyncModuleBlock(t, renderAppSyncTemplate(t, e))
			prefix := strings.TrimSuffix(absent, "}")
			if !strings.HasPrefix(on, prefix) || !stanza.MatchString(strings.TrimPrefix(on, prefix)) {
				t.Fatalf("expected final IAM stanza:\n%s", on)
			}
		})
	}
}

// REQ-4: omitting IAM and explicitly disabling it are interchangeable.
func TestMainTemplate_IAMAuthAbsentEqualsFalse(t *testing.T) {
	for _, mode := range []string{"oidc", "cognito", "lambda"} {
		t.Run(mode, func(t *testing.T) {
			e, a := iamRenderEnv(mode)
			want := renderAppSyncTemplate(t, e)
			a["iam_auth_enabled"] = false
			if got := renderAppSyncTemplate(t, e); got != want {
				t.Fatal(eventsClassicFirstDiff(want, got))
			}
		})
	}
}

// REQ-4: enabling IAM cannot turn on a disabled API.
func TestMainTemplate_IAMAuthWithAppSyncDisabled(t *testing.T) {
	e, a := iamRenderEnv("oidc")
	a["enabled"] = false
	a["iam_auth_enabled"] = true
	got := renderAppSyncTemplate(t, e)
	if appsyncModuleBlock(t, got) != "" || strings.Contains(got, "iam_auth_enabled") {
		t.Fatalf("disabled API rendered: %s", got)
	}
}

// REQ-3: saving an old environment never introduces a false IAM key.
func TestAppSyncIAMAuthAbsentStaysAbsent(t *testing.T) {
	for _, tc := range []struct{ name, extra string }{{"absent", ""}, {"false", ", iam_auth_enabled: false"}} {
		t.Run(tc.name, func(t *testing.T) {
			var e Env
			if err := yaml.Unmarshal([]byte("pubsub_appsync: {enabled: true, auth_mode: oidc"+tc.extra+"}\n"), &e); err != nil {
				t.Fatal(err)
			}
			out, err := yaml.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(out), "iam_auth_enabled") {
				t.Fatal("saved YAML contains a disabled IAM option")
			}
		})
	}
}
