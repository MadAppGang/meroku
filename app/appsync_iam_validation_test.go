package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// REQ-9: exercise pre-render validation through the same offline generator
// used by the compatibility fixtures, including its YAML decoder.
func TestAppSyncIAMGenerationChecksBoolean(t *testing.T) {
	template, err := os.ReadFile("../env/main.hbs")
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.ReadFile(filepath.Join(eventsClassicDir, "bus_off_no_events.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{true, false} {
		for _, tc := range []struct {
			name, literal string
			ok            bool
		}{
			{"absent", "", true}, {"null", "null", true}, {"true", "true", true}, {"false", "false", true}, {"quoted_true", `"true"`, false}, {"quoted_false", `"false"`, false}, {"quoted_yes", `"yes"`, false}, {"one", "1", false}, {"zero", "0", false}, {"list", "[true]", false}, {"map", "{}", false},
		} {
			t.Run(fmt.Sprintf("enabled_%t/%s", enabled, tc.name), func(t *testing.T) {
				root := t.TempDir()
				for _, dir := range []string{"infrastructure/env", "env/dev"} {
					if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(root, "infrastructure/env/main.hbs"), template, 0644); err != nil {
					t.Fatal(err)
				}
				body := fmt.Sprintf("%s\npubsub_appsync:\n  enabled: %t\n  auth_mode: oidc\n  oidc_issuer: https://idp.example.com\n", base, enabled)
				if tc.literal != "" {
					body += "  iam_auth_enabled: " + tc.literal + "\n"
				}
				if err := os.WriteFile(filepath.Join(root, "dev.yaml"), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
				chdir(t, root)
				registerCustomHelpers()
				var genErr error
				out := captureOutput(t, func() { genErr = applyTemplate("dev") })
				if tc.ok {
					if genErr != nil {
						t.Fatalf("valid configuration rejected: %v\n%s", genErr, out)
					}
					return
				}
				if genErr == nil || !strings.Contains(genErr.Error(), "iam_auth_enabled") {
					t.Fatalf("want validation error naming iam_auth_enabled, got %v\n%s", genErr, out)
				}
			})
		}
	}
}
