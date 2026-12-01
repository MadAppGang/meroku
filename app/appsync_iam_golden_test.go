package main

import (
	"os"
	"path/filepath"
	"testing"
)

// REQ-4, REQ-8: capture expected bytes only on the base revision.
func TestAppSyncIAMGolden(t *testing.T) {
	for _, name := range []string{"oidc", "oidc_no_client_id", "lambda_default", "lambda_full", "cognito_client_regex"} {
		t.Run(name, func(t *testing.T) {
			fixture := filepath.Join("..", "appsync_iam_golden", name)
			dir, err := filepath.Abs(filepath.Join(eventsClassicDir, fixture))
			if err != nil {
				t.Fatal(err)
			}
			main, bridge := renderEventsClassicFixture(t, filepath.Join(fixture, "env"))
			for _, file := range []struct{ name, text string }{{"main.tf.golden", main}, {"_bridge.tf.golden", bridge}} {
				path := filepath.Join(dir, file.name)
				if *updateGolden {
					if err := os.WriteFile(path, []byte(file.text), 0644); err != nil {
						t.Fatal(err)
					}
					continue
				}
				want, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if string(want) != file.text {
					t.Errorf("%s: %s", file.name, eventsClassicFirstDiff(string(want), file.text))
				}
			}
		})
	}
}
