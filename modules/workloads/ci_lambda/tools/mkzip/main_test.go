package main

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRunStoresBootstrapExecutableAndDataFilesReadable(t *testing.T) {
	dir := t.TempDir()
	bootstrap := filepath.Join(dir, "bootstrap")
	targets := filepath.Join(dir, "targets.json")
	out := filepath.Join(dir, "out", "ci_lambda.zip")
	writeFile(t, bootstrap, "binary")
	writeFile(t, targets, `{"ECS_SERVICE_MAP":"{}"}`)

	if err := run(bootstrap, out, targets); err != nil {
		t.Fatalf("run: %v", err)
	}

	zr, err := zip.OpenReader(out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zr.Close() }()

	want := map[string]struct {
		mode    os.FileMode
		content string
	}{
		"bootstrap":    {0o755, "binary"},
		"targets.json": {0o644, `{"ECS_SERVICE_MAP":"{}"}`},
	}
	if len(zr.File) != len(want) {
		t.Fatalf("archive holds %d entries, want %d", len(zr.File), len(want))
	}
	for _, f := range zr.File {
		w, ok := want[f.Name]
		if !ok {
			t.Fatalf("unexpected entry %q", f.Name)
		}
		if got := f.Mode().Perm(); got != w.mode {
			t.Errorf("%s: mode %o, want %o", f.Name, got, w.mode)
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != w.content {
			t.Errorf("%s: content %q, want %q", f.Name, b, w.content)
		}
	}
}

func TestRunIsDeterministic(t *testing.T) {
	dir := t.TempDir()
	bootstrap := filepath.Join(dir, "bootstrap")
	targets := filepath.Join(dir, "targets.json")
	writeFile(t, bootstrap, "binary")
	writeFile(t, targets, "{}")

	a, b := filepath.Join(dir, "a.zip"), filepath.Join(dir, "b.zip")
	for _, out := range []string{a, b} {
		if err := run(bootstrap, out, targets); err != nil {
			t.Fatalf("run: %v", err)
		}
	}
	ab, _ := os.ReadFile(a)
	bb, _ := os.ReadFile(b)
	if string(ab) != string(bb) {
		t.Fatal("two runs over the same inputs produced different archives")
	}
}

func TestRunRefusesEmptyBootstrapAndNameClash(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "bootstrap")
	writeFile(t, empty, "")
	if err := run(empty, filepath.Join(dir, "x.zip")); err == nil {
		t.Fatal("an empty bootstrap must be refused")
	}

	bootstrap := filepath.Join(dir, "bin", "bootstrap")
	if err := os.MkdirAll(filepath.Dir(bootstrap), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, bootstrap, "binary")
	if err := run(bootstrap, filepath.Join(dir, "y.zip"), empty); err == nil {
		t.Fatal("two files with the same base name must be refused")
	}
}
