package tfinstall_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	tf "madappgang.com/meroku/tfinstall"
)

const version = "1.14.3"

var linux = tf.Platform{OS: "linux", Arch: "amd64"}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func installer(t *testing.T, o tf.Options) *tf.Installer {
	t.Helper()
	in, err := tf.New(o)
	must(t, err)
	return in
}
func absent(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatalf("expected absent: %s (%v)", p, err)
	}
}

type offline struct{ t *testing.T }

func (o offline) RoundTrip(*http.Request) (*http.Response, error) {
	o.t.Error("unexpected network traffic")
	return nil, errors.New("offline")
}
func options(t *testing.T) tf.Options {
	return tf.Options{CacheDir: filepath.Join(t.TempDir(), "cache"), Platform: linux, HTTPClient: &http.Client{Transport: offline{t}}, LookPath: func(string) (string, error) { return "", exec.ErrNotFound },
		RunVersion: func(context.Context, string, string, []string) (tf.VersionInfo, error) {
			return tf.VersionInfo{Version: version, Platform: linux.String()}, nil
		}}
}

func TestTFVersionOptions(t *testing.T) {
	if tf.CurrentPlatform() != (tf.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}) || tf.DefaultBaseURL != "https://releases.hashicorp.com/terraform" {
		t.Fatal("incorrect defaults")
	}
	for _, osName := range []string{"linux", "darwin", "windows", "freebsd"} {
		for _, arch := range []string{"amd64", "arm64", "386"} {
			p := tf.Platform{OS: osName, Arch: arch}
			if p.String() != osName+"_"+arch || p.Downloadable() != ((osName == "linux" || osName == "darwin") && arch != "386") {
				t.Error(p)
			}
		}
	}
	if _, err := tf.New(tf.Options{}); err == nil {
		t.Error("missing cache accepted")
	}
	o := options(t)
	o.BaseURL = "http://127.0.0.1/terraform"
	var download *tf.DownloadError
	if _, err := tf.New(o); !errors.As(err, &download) {
		t.Errorf("unsafe URL: %v", err)
	}
	o.BaseURL = ""
	o.Keyring = []byte("invalid")
	if _, err := tf.New(o); !errors.Is(err, tf.ErrKeyInvalid) {
		t.Errorf("invalid key: %v", err)
	}
	keys, err := tf.KeyFingerprints(tf.EmbeddedKey())
	must(t, err)
	if len(keys) == 0 {
		t.Error("no trusted keys")
	}
}

func TestTFVersionCandidates(t *testing.T) {
	ctx := context.Background()
	req := tf.Request{Version: version, ProbeDir: t.TempDir(), ProbeEnv: []string{"TF_WORKSPACE=default"}}
	for _, c := range []struct {
		name, answer, platform string
		reason                 tf.RejectReason
	}{
		{"exact", "v" + version, "linux_amd64", ""}, {"wrapper", version, "linux_amd64", tf.RejectWrapperScript}, {"tofu", version, "linux_amd64", tf.RejectNotTerraform}, {"directory", version, "linux_amd64", tf.RejectNotRegular}, {"other", version + "+ent", "linux_amd64", tf.RejectOtherVersion}, {"platform", version, "linux_arm64", tf.RejectOtherVersion}, {"failed", "", "", tf.RejectProbeFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := options(t)
			name := "terraform"
			if c.name == "tofu" {
				name = "tofu"
			}
			real := filepath.Join(t.TempDir(), name)
			data := "synthetic"
			if c.name == "wrapper" {
				data = "#!/bin/sh\nexit 1"
			}
			if c.name == "directory" {
				must(t, os.Mkdir(real, 0700))
			} else {
				must(t, os.WriteFile(real, []byte(data), 0700))
			}
			link := filepath.Join(t.TempDir(), "terraform")
			must(t, os.Symlink(real, link))
			o.LookPath = func(string) (string, error) { return link, nil }
			answer := c.answer
			o.RunVersion = func(context.Context, string, string, []string) (tf.VersionInfo, error) {
				if answer == "" {
					return tf.VersionInfo{}, os.ErrPermission
				}
				return tf.VersionInfo{Version: answer, Platform: c.platform}, nil
			}
			in := installer(t, o)
			got, found, err := in.Find(ctx, req)
			must(t, err)
			absent(t, o.CacheDir)
			if c.reason != "" {
				if found || len(got.Rejections) != 1 || got.Rejections[0].Reason != c.reason {
					t.Fatalf("rejection: %+v found=%v", got, found)
				}
				return
			}
			real, err = filepath.EvalSymlinks(real)
			must(t, err)
			if !found || got.Binary.Path != real || got.Binary.Source != tf.SourcePath || got.Record != nil || got.Download != nil {
				t.Fatalf("PATH hit: %+v", got)
			}
			got, err = in.Ensure(ctx, req)
			must(t, err)
			absent(t, o.CacheDir)
			must(t, in.Reprobe(ctx, got.Binary, req))
			for _, v := range []string{"1.20.0", ""} {
				answer = v
				var bad *tf.VerifyError
				if err := in.Reprobe(ctx, got.Binary, req); !errors.As(err, &bad) || bad.Kind != tf.KindVersionMismatch || bad.Detail != v || (v == "" && !errors.Is(err, os.ErrPermission)) {
					t.Errorf("reprobe %q: %v", v, err)
				}
			}
		})
	}
	o := options(t)
	o.Platform = tf.Platform{OS: "windows", Arch: "amd64"}
	var unsupported *tf.UnsupportedPlatformError
	if _, err := installer(t, o).Ensure(ctx, req); !errors.As(err, &unsupported) {
		t.Errorf("windows: %v", err)
	}
	for _, v := range []string{"1.17.3+ent", "1.17.3-dev"} {
		var unavailable *tf.NoReleaseError
		if _, err := installer(t, options(t)).Ensure(ctx, tf.Request{Version: v}); !errors.As(err, &unavailable) {
			t.Errorf("%s: %v", v, err)
		}
	}
}
