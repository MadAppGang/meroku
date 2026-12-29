package main

import (
	"bytes"
	"os"
	"path/filepath"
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
