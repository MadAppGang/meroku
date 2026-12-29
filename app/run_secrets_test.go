package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// maskOfState is a run's mask after it has read a state with these resources.
func maskOfState(t *testing.T, attributes ...map[string]any) *textMask {
	t.Helper()
	var resources []map[string]any
	for _, a := range attributes {
		resources = append(resources, map[string]any{"instances": []map[string]any{{"attributes": a}}})
	}
	data, err := json.Marshal(map[string]any{"resources": resources})
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := secretsOfState(data)
	if err != nil {
		t.Fatal(err)
	}
	return newTextMask(secrets, "shop", "dev", "eu-central-1", "api")
}

func TestSecretsOfEnvironmentVariables(t *testing.T) {
	definitions := `[{"name":"api","image":"example/api","portMappings":[{"containerPort":8080}],
		"environment":[{"name":"HINT","value":"container-hint"},{"name":"PORT","value":"8080"},{"name":"BUCKET","value":"shop-data-dev"},
			{"name":"ON","value":"true"},{"name":"PROJECT","value":"shop"},{"name":"PIN","value":"731"},{"name":"DB_PASSWORD","value":"postgres"}]}]`
	script := "#!/bin/bash\nexport HINT=script-hint\necho ECS_CLUSTER=shop_cluster_dev >> /etc/ecs/ecs.config\nif true; then\n  curl -H \"X-Key: header-hint\" example.com\nfi\ndone\n"
	m := maskOfState(t,
		map[string]any{"container_definitions": definitions},
		map[string]any{"environment": []any{map[string]any{"variables": map[string]any{"HINT": "lambda-hint"}}}},
		map[string]any{"environment_variables": map[string]any{"HINT": "amplify-hint"}, "environment": "staging"},
		map[string]any{"environment": []any{map[string]any{"image": "aws/codebuild/standard:7.0", "environment_variable": []any{map[string]any{"name": "HINT", "type": "PLAINTEXT", "value": "codebuild-hint"}}}}},
		map[string]any{"origin": []any{map[string]any{"custom_header": []any{map[string]any{"name": "X-Hint", "value": "cloudfront-hint"}}}}},
		map[string]any{"custom_headers": "customHeaders:\n  - headers:\n    - key: X-Hint\n      value: app-hint\n"},
		map[string]any{"user_data": base64.StdEncoding.EncodeToString([]byte(script))},
		map[string]any{"input": `{"containerOverrides":[{"name":"api","environment":[{"name":"HINT","value":"schedule-hint"}]}]}`},
		map[string]any{"bucket": "shop-data-dev", "name": "shop_cluster_dev", "username": "postgres"},
	)
	for _, secret := range []string{"container-hint", "lambda-hint", "amplify-hint", "codebuild-hint", "cloudfront-hint", "app-hint", "script-hint",
		"schedule-hint", `curl -H "X-Key: header-hint" example.com`, base64.StdEncoding.EncodeToString([]byte(script)), "PIN=731"} {
		if got := m.text("error: " + secret + "."); strings.Contains(got, secret) {
			t.Errorf("not masked: %s", got)
		}
	}
	// A variable whose name says that it is secret stays one, whatever else has
	// its value.
	if got := m.text("login postgres"); got != "login "+redactedMarker {
		t.Errorf("DB_PASSWORD: %s", got)
	}
	for _, plain := range []string{
		"port 8080 of the bucket shop-data-dev in the cluster shop_cluster_dev",
		"api of shop in dev is true, after 731 seconds and when done",
		"image aws/codebuild/standard:7.0 of example/api",
	} {
		if got := m.text(plain); got != plain {
			t.Errorf("unreadable: %s", got)
		}
	}
}

func TestSecretsOfAPlan(t *testing.T) {
	plan := `{"resource_changes":[{"change":{"actions":["update"],
		"before":{"environment":[{"variables":{"HINT":"planted-before"}}]},
		"after":{"environment":[{"variables":{"HINT":"planted-after"}}],"function_name":"shop-hook"}}}]}`
	r := &runHandle{mask: newTextMask(nil)}
	if _, err := r.maskPlan([]byte(plan)); err != nil {
		t.Fatal(err)
	}
	want := "shop-hook " + redactedMarker + " " + redactedMarker
	if got := r.mask.text("shop-hook planted-before planted-after"); got != want {
		t.Errorf("got %s", got)
	}
}

// A secret is saved when each place that the plan marks as sensitive and does
// not know has a value.
func TestNewSecretsInAState(t *testing.T) {
	r := &runHandle{mask: newTextMask(nil)}
	secrets, err := r.maskPlan([]byte(`{"resource_changes":[{"address":"example_key.main","change":{"actions":["create"],"after":{},
		"after_unknown":{"id":true,"token":true,"login":[{"password":true,"user":true}],"all":true},
		"after_sensitive":{"token":true,"login":[{"password":true}],"all":[{"key":true}]}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	secret := secrets["example_key.main"]
	if !secret.Created || len(secret.Paths) != 3 {
		t.Fatalf("%+v", secrets)
	}
	for name, test := range map[string]struct {
		instance string
		want     bool
	}{
		"all":              {`{"attributes":{"token":"a","login":[{"password":"b","user":""}],"all":[{"key":"c"}]}}`, true},
		"an empty one":     {`{"attributes":{"id":"1","token":"","login":[{"password":"b"}],"all":[{"key":"c"}]}}`, false},
		"null in a block":  {`{"attributes":{"token":"a","login":[{"password":null}],"all":[{"key":"c"}]}}`, false},
		"no block":         {`{"attributes":{"token":"a","login":[],"all":[{"key":"c"}]}}`, false},
		"one that is gone": {`{"deposed":"00000000","attributes":{"token":"a","login":[{"password":"b"}],"all":[{"key":"c"}]}}`, false},
		"no instance":      {"", false},
	} {
		if got := secret.savedIn(json.RawMessage(test.instance)); got != test.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

// A message can quote the token of a header without the word before it, and a
// proxy the user and password of Basic.
func TestCredentialsOfHeaders(t *testing.T) {
	basic := base64.StdEncoding.EncodeToString([]byte("shop:planted-basic-password"))
	script := "#!/bin/bash\ncurl -H \"Authorization: Bearer planted-script-token\" -H 'X-Api-Key: planted-api-key' https://example.com\n" +
		"curl -H \"Authorization: $TOKEN\" https://example.com\necho the bearer authentication works\n"
	state := maskOfState(t,
		map[string]any{"environment": []any{map[string]any{"variables": map[string]any{
			"UPSTREAM": "Bearer planted-variable-token", "PROXY": "Basic " + basic, "GIT": "token planted-git-token"}}}},
		map[string]any{"origin": []any{map[string]any{"custom_header": []any{map[string]any{"name": "Authorization", "value": "Bearer planted-origin-token"}}}}},
		map[string]any{"custom_headers": "customHeaders:\n  - headers:\n    - key: Authorization\n      value: Bearer planted-app-token\n"},
		map[string]any{"user_data": base64.StdEncoding.EncodeToString([]byte(script))},
		map[string]any{"environment_variables": map[string]any{"HEADERS": `{"Authorization":"Bearer planted-json-token","Accept":"text/html"}`}},
	)
	r := &runHandle{mask: newTextMask(nil)}
	if _, err := r.maskPlan([]byte(`{"resource_changes":[{"change":{"actions":["create"],"after":{"header":"Bearer planted-plan-token"},"after_sensitive":{"header":true}}}]}`)); err != nil {
		t.Fatal(err)
	}
	secrets, _ := configSecrets(map[string]interface{}{"workload": map[string]interface{}{"backend_env_variables": map[string]interface{}{
		"UPSTREAM": "Bearer planted-yaml-token"}}}, configSecretRules)

	for _, test := range []struct {
		mask    *textMask
		secrets []string
	}{
		{state, []string{"planted-variable-token", basic, "planted-basic-password", "planted-git-token", "planted-origin-token", "planted-app-token",
			"planted-script-token", "planted-api-key", "planted-json-token"}},
		{r.mask, []string{"planted-plan-token"}},
		{newTextMask(secrets), []string{"planted-yaml-token"}},
	} {
		for _, secret := range test.secrets {
			if got := test.mask.text("401 for " + secret + "."); strings.Contains(got, secret) {
				t.Errorf("not masked: %s", got)
			}
		}
	}
	for _, plain := range []string{"authentication failed for text/html", "arn:aws:secretsmanager:eu-central-1:000000000000:secret:shop-dev"} {
		if got := state.text(plain); got != plain {
			t.Errorf("unreadable: %s", got)
		}
	}
}
