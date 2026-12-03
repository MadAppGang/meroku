package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"madappgang.com/infrastructure/ci_lambda/internal/config"
)

func fakeEnv(vars map[string]string) func(string) string {
	return func(name string) string { return vars[name] }
}

func writeTargets(t *testing.T, dir, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.TargetsFile), []byte(content), 0o644))
}

func TestBundledGetenvPrefersTheBundleOverTheEnvironment(t *testing.T) {
	dir := t.TempDir()
	writeTargets(t, dir, `{"ECS_SERVICE_MAP":"{\"backend\":{}}","ECR_REPO_MAP":"{}"}`)

	getenv, source, err := config.BundledGetenv(dir, fakeEnv(map[string]string{
		"ECS_SERVICE_MAP": `{"stale":{}}`,
		"PROJECT_NAME":    "acme",
	}))

	require.NoError(t, err)
	require.Equal(t, config.TargetsSourceBundle, source)
	require.Equal(t, `{"backend":{}}`, getenv("ECS_SERVICE_MAP"), "a name in the bundle is answered from the bundle")
	require.Equal(t, "{}", getenv("ECR_REPO_MAP"))
	require.Equal(t, "acme", getenv("PROJECT_NAME"), "a name not in the bundle falls through to the environment")
	require.Empty(t, getenv("SSM_SERVICE_MAP"))
}

func TestBundledGetenvFallsBackToTheEnvironmentWithoutABundle(t *testing.T) {
	getenv, source, err := config.BundledGetenv(t.TempDir(), fakeEnv(map[string]string{
		"ECS_SERVICE_MAP": `{"backend":{}}`,
	}))

	require.NoError(t, err)
	require.Equal(t, config.TargetsSourceEnvironment, source)
	require.Equal(t, `{"backend":{}}`, getenv("ECS_SERVICE_MAP"))
}

func TestBundledGetenvRefusesAMalformedBundle(t *testing.T) {
	for name, content := range map[string]string{
		"truncated json":       `{"ECS_SERVICE_MAP":`,
		"values not strings":   `{"ECS_SERVICE_MAP":{"backend":{}}}`,
		"not an object at all": `["ECS_SERVICE_MAP"]`,
		"null":                 `null`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeTargets(t, dir, content)

			getenv, _, err := config.BundledGetenv(dir, fakeEnv(nil))

			require.Error(t, err, "falling back would run the Lambda with empty maps")
			require.Nil(t, getenv)
		})
	}
}

func TestBundledGetenvFeedsLoad(t *testing.T) {
	dir := t.TempDir()
	writeTargets(t, dir,
		`{"ECS_SERVICE_MAP":"{\"backend\":{\"service_name\":\"acme_service_dev\",\"task_family\":\"acme_service_dev\"}}"}`)

	getenv, _, err := config.BundledGetenv(dir, fakeEnv(map[string]string{
		"PROJECT_NAME":     "acme",
		"PROJECT_ENV":      "dev",
		"ECS_CLUSTER_NAME": "acme_cluster_dev",
	}))
	require.NoError(t, err)

	cfg, err := config.Load(getenv)
	require.NoError(t, err)
	require.Equal(t, "acme_service_dev", cfg.Targets["backend"].ServiceName)
}
