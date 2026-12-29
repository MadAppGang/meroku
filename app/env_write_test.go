package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"madappgang.com/meroku/filelock"
)

// An environment may be called anything validEnvName accepts, so no lock of an
// environment may be the lock of the YAML files.
func TestLockOfTheYAMLFilesIsNoEnvironmentsLock(t *testing.T) {
	root := t.TempDir()
	path := writeStaleConfig(t, root, "yaml", CurrentSchemaVersion-1)
	lock, err := filelock.Acquire(filepath.Join(root, ".meroku", "locks", "yaml.lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	start := time.Now()
	if _, err := migrateEnvFile(path, &bytes.Buffer{}); err != nil {
		t.Fatalf("after %v: %v", time.Since(start), err)
	}
	if got := schemaVersionOnDisk(t, path); got != CurrentSchemaVersion {
		t.Errorf("schema version %d, want %d", got, CurrentSchemaVersion)
	}
}

// Every line of an old file stays, in its order, and new keys land in the same
// place each time.
func TestMigrationFromEveryVersionKeepsCommentsAndOrder(t *testing.T) {
	const old = `# Ask the team before a change.
project:   "acme" # the shop
env: dev
region: 'eu-central-1'
schema_version: %d

# The backend.
workload:
    backend_image_port: 8080 # indented by four

    # Keep the spelling.
    backend_health_endpoint: "/health/live"
services:
    # Orders come first.
    - name: orders
      container_port: 3000 # also the health port
      host_port: 3000
    - name: api # public
      container_port: 8080
      host_port: 8080
postgres:
    enabled: false # not yet
# The end.
`
	for version := 1; version < CurrentSchemaVersion; version++ {
		text := fmt.Sprintf(old, version)
		var first string
		for range 5 {
			path := filepath.Join(t.TempDir(), "dev.yaml")
			if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := migrateEnvFile(path, &bytes.Buffer{}); err != nil {
				t.Fatalf("version %d: %v", version, err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if first == "" {
				first = string(data)
			} else if string(data) != first {
				t.Fatalf("version %d: two migrations differ:\n%s\n---\n%s", version, first, data)
			}
		}
		rest := strings.Split(first, "\n")
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, "schema_version:") {
				line = fmt.Sprintf("schema_version: %d", CurrentSchemaVersion)
			}
			at := slices.Index(rest, line)
			if at < 0 {
				t.Fatalf("version %d: %q is gone or moved:\n%s", version, line, first)
			}
			rest = rest[at+1:]
		}
	}
}

func TestMigrationPrintsDroppedCommentsMasked(t *testing.T) {
	const secret = "example-secret-value"
	path := filepath.Join(t.TempDir(), "dev.yaml")
	text := "project: acme\nenv: dev\nschema_version: 14\nworkload:\n  backend_env_variables:\n    KEY: " + secret +
		"\ncloudfront:\n  enabled: false # was " + secret + "\n"
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := migrateEnvFile(path, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "line 8: "+redactedMarker) || strings.Contains(out.String(), secret) {
		t.Errorf("printed:\n%s", out.String())
	}
}
