package main

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v2"
)

// Capture the contract entry points before TestMain isolates the rest of the suite.
var tfvStateReader = readTerraformStateVersion
var tfvAgreement = terraformBackendAgreement

func tfvEnv(t *testing.T) Env {
	t.Helper()
	var e Env
	if err := yaml.Unmarshal([]byte("state_bucket: fake-state\nstate_file: a//b.tfstate\nregion: us-east-1\naws_profile: fake-profile\n"), &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestTFVersionBackend(t *testing.T) {
	var bad *terraformStateUnreadableError
	if _, err := terraformBackendFor(Env{}, ""); !errors.As(err, &bad) || bad.Kind != stateUnreadableConfig {
		t.Errorf("missing config: %v", err)
	}
	for _, w := range []string{"", "default", "blue"} {
		t.Setenv("TF_WORKSPACE", w)
		e := tfvEnv(t)
		key := "a//b.tfstate"
		selected := "default"
		if w == "blue" {
			key = "env:/blue/a/b.tfstate"
			selected = w
		}
		b, err := terraformBackendFor(e, w)
		if err != nil || b.Key != key || b.Bucket != "fake-state" || b.Region != "us-east-1" || b.Profile != "fake-profile" || b.URL() != "s3://fake-state/"+key || b.LockKey() != key+".tflock" || stateLockKey(e) != b.LockKey() {
			t.Fatalf("workspace %q: %+v %v", w, b, err)
		}
		dir := t.TempDir()
		if err := checkTerraformWorkspace(dir); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, ".terraform", "environment")
		tfvWrite(t, p, " "+selected+"\n")
		if err := checkTerraformWorkspace(dir); err != nil {
			t.Fatal(err)
		}
		tfvWrite(t, p, "other")
		if err := checkTerraformWorkspace(dir); !errors.As(err, &bad) || bad.Kind != stateUnreadableWorkspace {
			t.Errorf("workspace drift: %v", err)
		}
	}
}

func TestTFVersionState(t *testing.T) {
	old := eventsRemoteStateReader
	t.Cleanup(func() { eventsRemoteStateReader = old })
	t.Setenv("TF_WORKSPACE", "blue")
	e := tfvEnv(t)
	for _, c := range []struct {
		body    string
		failure error
		want    string
	}{
		{"", errRemoteStateAbsent, "missing"}, {"", errors.New("denied"), "access"}, {"", nil, "empty"}, {"  ", nil, "invalid"}, {"{", nil, "invalid"},
		{`{"version":3,"terraform_version":"1.14.3"}`, nil, "invalid"}, {`{"version":4}`, nil, "invalid"}, {`{"version":4,"terraform_version":"bad"}`, nil, "invalid"},
		{`{"version":4,"terraform_version":"1.14.3","serial":7,"lineage":"x"}`, nil, "valid"},
	} {
		eventsRemoteStateReader = func(context.Context, Env) ([]byte, error) { return []byte(c.body), c.failure }
		s, err := tfvStateReader(context.Background(), e)
		var bad *terraformStateUnreadableError
		ok := false
		switch c.want {
		case "access":
			ok = errors.As(err, &bad) && bad.Kind == stateUnreadableAccess
		case "invalid":
			ok = errors.As(err, &bad) && bad.Kind == stateUnreadableInvalid
		default:
			ok = err == nil && s.URL == "s3://fake-state/env:/blue/a/b.tfstate" && s.Exists == (c.want != "missing") && s.Empty == (c.want == "empty")
			if c.want == "valid" {
				ok = ok && s.Version == "1.14.3" && s.Serial == 7 && s.Lineage == "x"
			}
		}
		if !ok {
			t.Errorf("%+v => %+v, %v", c, s, err)
		}
	}
}

func TestTFVersionAgreement(t *testing.T) {
	dir := t.TempDir()
	e := tfvEnv(t)
	main := filepath.Join(dir, "main.tf")
	meta := filepath.Join(dir, ".terraform", "terraform.tfstate")
	good := `terraform {
 backend "s3" {
 bucket = "fake-state"
 key = "a//b.tfstate"
 region = "us-east-1"
 use_lockfile = true
 }
}`
	for _, doc := range []string{"terraform {}", strings.Replace(good, "fake-state", "old", 1), strings.Replace(good, "use_lockfile = true", "use_lockfile = true\n profile = \"other\"", 1)} {
		tfvWrite(t, main, doc)
		var mismatch *terraformBackendMismatchError
		if err := tfvAgreement(dir, "init", e); !errors.As(err, &mismatch) || mismatch.Reconfigure || strings.Contains(err.Error(), "-reconfigure") {
			t.Errorf("init accepted or repairable: %v", err)
		}
	}
	tfvWrite(t, main, good)
	if err := tfvAgreement(dir, "init", e); err != nil {
		t.Fatal(err)
	}
	cfg := `{"backend":{"type":"s3","config":{"bucket":"fake-state","key":"a//b.tfstate","region":"us-east-1","workspace_key_prefix":"env:","use_lockfile":true,"profile":"","endpoints":{},"assume_role":null}}}`
	tfvWrite(t, meta, cfg)
	if err := tfvAgreement(dir, "plan", e); err != nil {
		t.Fatal(err)
	}
	// M31: only stale metadata can be repaired by running init again.
	for _, value := range []string{"missing", "null", "false"} {
		t.Run(value, func(t *testing.T) {
			dir := t.TempDir()
			main := filepath.Join(dir, "main.tf")
			meta := filepath.Join(dir, ".terraform", "terraform.tfstate")
			hcl, jsonField := "use_lockfile = "+value, `"use_lockfile":`+value+","
			if value == "missing" {
				hcl, jsonField = "", ""
			}
			tfvWrite(t, main, strings.Replace(good, "use_lockfile = true", hcl, 1))
			var mismatch *terraformBackendMismatchError
			err := tfvAgreement(dir, "init", e)
			if !errors.As(err, &mismatch) || !mismatch.LockfileOff || mismatch.Setting != "" || mismatch.Reconfigure ||
				!strings.Contains(err.Error(), "does not set use_lockfile = true") ||
				strings.Contains(err.Error(), "terraform init") || strings.Contains(err.Error(), "-reconfigure") {
				t.Errorf("expected refusal without recovery for main.tf: %+v", err)
			}

			tfvWrite(t, main, good)
			tfvWrite(t, meta, strings.Replace(cfg, `"use_lockfile":true,`, jsonField, 1))
			err = tfvAgreement(dir, "plan", e)
			if !errors.As(err, &mismatch) || !mismatch.LockfileOff || mismatch.Setting != "" || !mismatch.Reconfigure ||
				!strings.HasPrefix(err.Error(), "Backend configuration changed: ") || !strings.Contains(err.Error(), "-reconfigure") {
				t.Errorf("expected stale lockfile configuration with -reconfigure guidance: %+v", err)
			}
		})
	}
	for _, change := range [][2]string{{"fake-state", "other"}, {"env:", "prefix"}, {"us-east-1", "us-west-2"}, {"s3", "local"}, {`"profile":""`, `"profile":"other"`}} {
		tfvWrite(t, meta, strings.Replace(cfg, change[0], change[1], 1))
		var mismatch *terraformBackendMismatchError
		if err := tfvAgreement(dir, "plan", e); !errors.As(err, &mismatch) || !mismatch.Reconfigure || !strings.HasPrefix(err.Error(), "Backend configuration changed: ") || !strings.Contains(err.Error(), "-reconfigure") {
			t.Fatalf("drift %v: %v", change, err)
		}
	}
	tfvResolution(t, dir, "1.14.3")
	terraformBackendAgreement = tfvAgreement
	for _, stale := range []string{strings.Replace(cfg, "fake-state", "other", 1), strings.Replace(cfg, `"use_lockfile":true,`, "", 1)} {
		tfvWrite(t, meta, stale)
		var purpose tfPurpose
		for _, args := range [][]string{{"init"}, {"init", "-upgrade"}, {"init", "-reconfigure"}, {"init", "-force-copy"}, {"init", "-migrate-state"}} {
			cmd, err := newTerraformCmd(context.Background(), purpose, dir, args...)
			if err != nil {
				t.Fatal(err)
			}
			want := slices.Clone(args)
			if len(args) == 1 || args[1] == "-upgrade" {
				want = append(want, "-reconfigure")
			}
			if !slices.Equal(cmd.Args[1:], want) {
				t.Errorf("backend %s: args %v want %v", stale, cmd.Args, want)
			}
		}
	}
}
