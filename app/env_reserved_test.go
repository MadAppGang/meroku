package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func reservedEnvMap(backendVars map[string]interface{}, services ...map[string]interface{}) map[string]interface{} {
	list := make([]interface{}, len(services))
	for i, s := range services {
		list[i] = s
	}
	m := map[string]interface{}{"project": "myapp", "env": "dev", "services": list}
	if backendVars != nil {
		m["workload"] = map[string]interface{}{"backend_env_variables": backendVars}
	}
	return m
}

func TestReservedEnv_AcceptsOtherNames(t *testing.T) {
	err := validateReservedEnvNamesConfigMap(reservedEnvMap(
		map[string]interface{}{"APP_ENV": "dev"},
		map[string]interface{}{"name": "bridge", "env_vars": map[string]interface{}{"EVENT_BUS": "local", "env": "x"}},
		map[string]interface{}{"name": "worker"},
	))
	if err != nil {
		t.Fatalf("config without ENV refused: %v", err)
	}
}

func TestReservedEnv_RefusesServiceEnvNamingServiceAndParameter(t *testing.T) {
	err := validateReservedEnvNamesConfigMap(reservedEnvMap(nil,
		map[string]interface{}{"name": "magento-bridge", "env_vars": map[string]interface{}{"ENV": "dev"}},
	))
	if err == nil {
		t.Fatal("ENV in a service's env_vars must be refused")
	}
	for _, want := range []string{"services 'magento-bridge'", "env_vars", "/dev/myapp/magento-bridge/env", "put-parameter"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestReservedEnv_RefusesBackendEnv(t *testing.T) {
	err := validateReservedEnvNamesConfigMap(reservedEnvMap(map[string]interface{}{"ENV": "dev"}))
	if err == nil {
		t.Fatal("ENV in backend_env_variables must be refused")
	}
	for _, want := range []string{"backend_env_variables", "/dev/myapp/backend/env"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestReservedEnv_RunsInPreprocess(t *testing.T) {
	err := preprocessEnvMap(reservedEnvMap(nil,
		map[string]interface{}{"name": "bridge", "env_vars": map[string]interface{}{"ENV": "dev"}},
	))
	if err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("preprocessEnvMap must refuse ENV, got %v", err)
	}
}

func TestReservedEnv_RefusesTaskEnv(t *testing.T) {
	m := reservedEnvMap(nil)
	m["scheduled_tasks"] = []interface{}{map[string]interface{}{"name": "cleanup", "environment_variables": map[string]interface{}{"ENV": "dev"}}}
	m["event_processor_tasks"] = []interface{}{map[string]interface{}{"name": "sync", "environment_variables": map[string]interface{}{"ENV": "dev"}}}
	err := validateReservedEnvNamesConfigMap(m)
	if err == nil {
		t.Fatal("ENV in a task's environment_variables must be refused")
	}
	for _, want := range []string{"scheduled_tasks 'cleanup'", "/dev/myapp/task/cleanup/env", "event_processor_tasks 'sync'", "/dev/myapp/task/sync/env"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestWorkloadReservedEnv_RefusesBackendBucketInBackendEnv(t *testing.T) {
	err := validateWorkloadReservedEnvConfigMap(reservedEnvMap(map[string]interface{}{"AWS_S3_BUCKET": "myapp-private"}))
	if err == nil {
		t.Fatal("AWS_S3_BUCKET in backend_env_variables must be refused: the backend already sets it")
	}
	for _, want := range []string{"workload.backend_env_variables", "AWS_S3_BUCKET"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestWorkloadReservedEnv_KeepsServiceOwnBucket(t *testing.T) {
	m := reservedEnvMap(nil,
		map[string]interface{}{"name": "api", "env_vars": map[string]interface{}{"AWS_S3_BUCKET": "api-own"}},
	)
	if err := validateWorkloadReservedEnvConfigMap(m); err != nil {
		t.Fatalf("a service's own AWS_S3_BUCKET must be kept, got: %v", err)
	}
	own, _ := m[ownBackendBucketEnvKey].([]interface{})
	if len(own) != 1 || own[0] != "api" {
		t.Errorf("%s = %v, want [api]", ownBackendBucketEnvKey, own)
	}
}

// The password that meroku puts under the backend's SSM path is refused as a
// variable of the backend, at generate and as a change of the settings. ECS
// compares names exactly, and no other workload gets that parameter.
func TestPostgresPasswordInTheVariablesOfTheBackend(t *testing.T) {
	const on, off = "postgres: {enabled: true}\n", "postgres: {enabled: false}\n"
	const backend = "workload: {backend_env_variables: {PG_DATABASE_PASSWORD: fake-password}}\n"
	for _, tt := range []struct {
		name, yaml string
		refused    bool
	}{
		{"with Postgres", on + backend, true},
		{"without Postgres", backend, false},
		{"Postgres off", off + backend, false},
		{"written in lower case", on + "workload: {backend_env_variables: {pg_database_password: fake-password}}\n", false},
		{"services and tasks", on + "services: [{name: api, enabled: true, env_vars: {PG_DATABASE_PASSWORD: fake-password}}]\n" +
			"scheduled_tasks: [{name: report, schedule: rate(1 day), environment_variables: {PG_DATABASE_PASSWORD: fake-password}}]\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sectionsProject(t)
			writeDevYAML(t, fmt.Sprintf(minimalEnvYAML, CurrentSchemaVersion)+tt.yaml)
			_, err := generateDev(t)
			if !tt.refused {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if err == nil {
				t.Fatal("generate accepts it")
			}
			for _, want := range []string{"workload.backend_env_variables sets PG_DATABASE_PASSWORD", "meroku sets", "postgres.enabled"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%q does not have %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "fake-password") {
				t.Errorf("the message has the value: %v", err)
			}

			writeDevYAML(t, fmt.Sprintf(minimalEnvYAML, CurrentSchemaVersion)+backend)
			_, changed := applyConfigChange(t.Context(), ".", configChange{Env: "dev", Group: groupOfSetting(t, "postgres"),
				Set: map[string]interface{}{"postgres": map[string]interface{}{"enabled": true}}})
			var refusal *toolError
			if !errors.As(changed, &refusal) || refusal.Code != codeValidationFailed || !strings.HasSuffix(err.Error(), refusal.Message) {
				t.Errorf("the change of the settings: %v\ngenerate: %v", changed, err)
			}
		})
	}
}

func groupOfSetting(t *testing.T, name string) configGroup {
	t.Helper()
	for _, s := range lonelySettings(t, false, false) {
		if s.section == name {
			return s.group
		}
	}
	t.Fatalf("no group has %s", name)
	return ""
}
