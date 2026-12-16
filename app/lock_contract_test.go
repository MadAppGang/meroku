package main

import (
	"context"
	"errors"
	"testing"
)

// a destroy screen cannot release an object it did not inspect.
func TestTFVersionLockReplacement(t *testing.T) {
	reader, remove, procs := stateLockReader, stateLockRemover, terraformProcessesIn
	t.Cleanup(func() { stateLockReader, stateLockRemover, terraformProcessesIn = reader, remove, procs })
	t.Setenv("TF_WORKSPACE", "")
	e := tfvEnv(t)
	current := stateLock{ID: "replacement", Path: "fake-state/a//b.tfstate", ETag: "new-tag", Who: "operator@other.invalid", Info: "unknown"}
	present := true
	stateLockReader = func(context.Context, Env) (stateLock, bool, error) { return current, present, nil }
	stateLockRemover = func(_ context.Context, _ Env, tag string) error {
		if tag == current.ETag {
			present = false
		}
		return nil
	}
	terraformProcessesIn = func(string) ([]int, bool) { return nil, false }
	dir := t.TempDir()
	var changed *terraformLockChangedError
	if err := releaseStaleLock(context.Background(), e, dir, "old"); !errors.As(err, &changed) || changed.Found != current.ID || !present {
		t.Fatalf("replacement: %v present=%t", err, present)
	}
	if err := releaseStaleLock(context.Background(), e, dir, current.ID); err == nil || !present {
		t.Fatalf("unknown holder: %v present=%t", err, present)
	}
	present = false
	if err := releaseStaleLock(context.Background(), e, dir, "old"); err != nil {
		t.Errorf("already gone: %v", err)
	}
}
