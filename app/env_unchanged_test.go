package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Opening, planning and cancelling only read an environment. Its YAML is
// written by a migration that is due and by changes somebody asked for.
func TestReadingAnEnvironmentNeverWritesItsYAML(t *testing.T) {
	const account = "000000000000"
	localAWS(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Account>%s</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, account)
	})
	writeAWSConfig(t, "[profile example]\nregion = eu-west-1\nsso_account_id = "+account+
		"\naws_access_key_id = fake-key-do-not-use\naws_secret_access_key = fake-key-do-not-use\n")
	t.Setenv("PATH", t.TempDir()) // no aws and no terraform
	isolateAWSEnv(t)

	root := t.TempDir()
	t.Chdir(root)
	for _, dir := range []string{filepath.Join("infrastructure", "env"), filepath.Join("env", "dev")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const template = "# {{aws_profile}} {{region}} {{workload.github_oidc_create_provider}}\n"
	if err := os.WriteFile(filepath.Join("infrastructure", "env", "main.hbs"), []byte(template), 0o644); err != nil {
		t.Fatal(err)
	}
	// The profile exists on the machine of somebody else, and there is no region.
	text := fmt.Sprintf(`# Ask the team before a change.
env: dev   # not the project's name
project:   "acme"
account_id: "000000000000"
aws_profile: colleague
schema_version: %d

workload:
    backend_image_port: 8080 # indented by four
    github_oidc_create_provider: true
`, CurrentSchemaVersion)
	if err := os.WriteFile("dev.yaml", []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	unchanged := func(after string) {
		t.Helper()
		if got, err := os.ReadFile("dev.yaml"); err != nil || string(got) != text {
			t.Fatalf("%s changed the file: %v\n%s", after, err, got)
		}
		if _, err := os.Stat("backup"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s made a backup: %v", after, err)
		}
	}

	environment, profile, region := selectedEnvironment, selectedAWSProfile, selectedAWSRegion
	t.Cleanup(func() {
		selectedEnvironment, selectedAWSProfile, selectedAWSRegion = environment, profile, region
		setSessionIdentity(sessionIdentity{})
	})
	captureOutput(t, func() {
		if err := useEnvironment("dev"); err != nil {
			t.Errorf("opening: %v", err)
		}
	})
	unchanged("opening")
	e, err := loadEnv("dev")
	if err != nil || e.AWSProfile != "example" || e.Region != "eu-west-1" {
		t.Fatalf("the session uses profile %q and region %q, %v", e.AWSProfile, e.Region, err)
	}

	no := false
	captureOutput(t, func() {
		if err := applyTemplateWith("dev", renderOverrides{GitHubOIDCCreateProvider: &no}); err != nil {
			t.Errorf("generating: %v", err)
		}
	})
	unchanged("generating")
	if tf, err := os.ReadFile(filepath.Join("env", "dev", "main.tf")); err != nil || !strings.Contains(string(tf), "example eu-west-1 false") {
		t.Errorf("main.tf: %v\n%s", err, tf)
	}
	p := &preparedEnv{Root: root, Name: "dev", out: io.Discard}
	if err := p.migrate(); err != nil || p.Migrated {
		t.Errorf("preparing a plan: migrated %v, %v", p.Migrated, err)
	}
	unchanged("preparing a plan")

	gate := deployWarningGate{
		collect:     func(string) ConfigWarningReport { return ConfigWarningReport{Warnings: []ConfigWarning{{Code: "x"}}} },
		interactive: func() bool { return true },
		ask:         func(string, []ConfigWarning) (warningChoice, error) { return warningChoiceCancel, nil },
		out:         io.Discard,
	}
	deployWithGate("dev", gate, func(string) { t.Error("a cancelled deploy ran") })
	captureOutput(t, func() {
		if _, err := applyDNSOutcome("dev", &e, dnsSetupOutcome{}); !errors.Is(err, errDeployStopped) {
			t.Errorf("a cancelled DNS setup: %v", err)
		}
	})
	unchanged("cancelling")
}
