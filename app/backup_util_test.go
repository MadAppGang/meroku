package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestBackupHasNoMorePermissionsThanItsSource(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no permission bits")
	}
	project := CreateProjectBackup
	limited := func(limit os.FileMode) func(string) (string, error) {
		return func(path string) (string, error) { return CreateFileBackupWithPermissions(path, limit) }
	}
	for _, tc := range []struct {
		name         string
		backup       func(string) (string, error)
		source, want os.FileMode
	}{
		{"private project file", project, 0o600, 0o600},
		{"public project file", project, 0o644, 0o644},
		{"read-only project file", project, 0o400, 0o400},
		{"AWS configuration that others can read", CreateAWSConfigBackup, 0o644, 0o600},
		{"limit above the source", limited(0o644), 0o600, 0o600},
		{"limit below the source", limited(0o600), 0o644, 0o600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "dev.yaml")
			if err := os.WriteFile(path, []byte("a: 1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tc.source); err != nil {
				t.Fatal(err)
			}
			// The second one of a second gets another name.
			seen := map[string]bool{}
			for range 2 {
				backup, err := tc.backup(path)
				if err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(backup)
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(backup)
				if info.Mode().Perm() != tc.want || err != nil || string(data) != "a: 1\n" || seen[backup] {
					t.Errorf("%s: mode %v, want %v; text %q, %v", backup, info.Mode().Perm(), tc.want, data, err)
				}
				seen[backup] = true
			}
		})
	}
}

func TestBackupFileIsCreatedNew(t *testing.T) {
	path := filepath.Join(t.TempDir(), "copy")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeNewFile(path, []byte("new"), 0o600); !os.IsExist(err) {
		t.Errorf("err = %v, want one for an existing file", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "old" {
		t.Errorf("the existing file now holds %q", data)
	}
}
