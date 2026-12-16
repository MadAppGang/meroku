//go:build terraform_network

package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"madappgang.com/meroku/tfinstall"
)

func TestPinnedTerraformRelease(t *testing.T) {
	if !tfinstall.CurrentPlatform().Downloadable() {
		t.Skip("no release on this platform")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	in, err := tfinstall.New(tfinstall.Options{CacheDir: filepath.Join(t.TempDir(), "cache"), LookPath: func(string) (string, error) { return "", exec.ErrNotFound }})
	if err != nil {
		t.Fatal(err)
	}
	r, err := in.Ensure(ctx, tfinstall.Request{Version: pinnedTerraformVersion})
	if err != nil {
		t.Fatal(err)
	}
	if r.Binary.Source != tfinstall.SourceDownload || r.Binary.Version != pinnedTerraformVersion || r.Record == nil || r.Record.KeyFingerprint == "" {
		t.Fatalf("unexpected release: %+v", r)
	}
}
