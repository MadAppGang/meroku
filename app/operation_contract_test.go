package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"madappgang.com/meroku/tfinstall"
)

func TestTFVersionOperations(t *testing.T) {
	old := readTerraformStateVersion
	t.Cleanup(func() { readTerraformStateVersion = old; beginTerraformOperation() })
	t.Setenv("TF_WORKSPACE", "")
	t.Setenv("MEROKU_SKIP_STATE_RECONNECT", "1")
	t.Setenv("MEROKU_TERRAFORM_PGP_KEY_FILE", "")
	ref := terraformEnvRef{ProjectRoot: t.TempDir(), EnvName: "dev", Env: tfvEnv(t)}
	const url = "s3://fake-state/a//b.tfstate"
	state := stateVersionRead{Exists: true, Version: "1.14.1", URL: url}
	readTerraformStateVersion = func(context.Context, Env) (stateVersionRead, error) { return state, nil }
	ctx := context.Background()
	first := withTerraformOperation(ctx, beginTerraformOperation())
	check := func(c context.Context, v, why string) {
		t.Helper()
		var out bytes.Buffer
		r, err := ensureTerraformForEnv(c, ref, &out)
		if err != nil || r.Need.Version != v || r.Install.Binary.Version != v {
			t.Fatalf("want %s: %+v %v", v, r, err)
		}
		if why == "" {
			if out.Len() != 0 {
				t.Errorf("repeat: %q", out.String())
			}
			return
		}
		if !strings.HasPrefix(out.String(), "🔧 Terraform "+v+" for dev: "+why) {
			t.Errorf("reason: %q", out.String())
		}
	}
	check(first, "1.14.1", "the version in its state ("+url+")")
	beginTerraformOperation()
	state.Version = "1.9.0"
	var low *terraformBelowFloorError
	if _, err := ensureTerraformForEnv(ctx, ref, &bytes.Buffer{}); !errors.As(err, &low) {
		t.Fatalf("below floor: %v", err)
	}
	state.Version = "1.18.0"
	check(ctx, "1.18.0", "the version in its state ("+url+")")
	state = stateVersionRead{URL: url}
	check(first, "1.14.1", "")
	check(ctx, "1.18.0", "")
	beginTerraformOperation()
	check(ctx, pinnedTerraformVersion, "this meroku's pinned version; dev has no state yet")
	beginTerraformOperation()
	state.Exists = true
	state.Empty = true
	check(ctx, pinnedTerraformVersion, "this meroku's pinned version; the state object at "+url+" is empty")
	if _, err := os.Stat(filepath.Join(ref.ProjectRoot, "env", "dev")); !os.IsNotExist(err) {
		t.Errorf("generated directory: %v", err)
	}
}

func tfvResolution(t *testing.T, dir, v string) terraformResolution {
	t.Helper()
	resolver, reader, agreement := terraformResolver, readTerraformStateVersion, terraformBackendAgreement
	t.Cleanup(func() {
		terraformResolver, readTerraformStateVersion, terraformBackendAgreement = resolver, reader, agreement
		beginTerraformOperation()
	})
	beginTerraformOperation()
	t.Setenv("TF_WORKSPACE", "")
	e := tfvEnv(t)
	b, err := terraformBackendFor(e, "default")
	if err != nil {
		t.Fatal(err)
	}
	r := terraformResolution{EnvName: "dev", EnvDir: dir, Env: e, Backend: b, Need: terraformNeed{Version: v, Reason: terraformNeedState}, State: stateVersionRead{Exists: true, Version: v, URL: b.URL()}, Install: tfinstall.Result{Binary: tfinstall.Binary{Version: v, Path: filepath.Join(t.TempDir(), "terraform"), Source: tfinstall.SourceCache}}}
	terraformResolver = func(context.Context, string, string) (terraformResolution, error) { return r, nil }
	readTerraformStateVersion = func(context.Context, Env) (stateVersionRead, error) { return r.State, nil }
	return r
}

func TestTFVersionGuard(t *testing.T) {
	for _, v := range []string{"1.14.0", "1.14.0-rc1", "1.14.0+ent"} {
		t.Run(v, func(t *testing.T) {
			dir := t.TempDir()
			r := tfvResolution(t, dir, v)
			var purpose tfPurpose
			build := func(verb string) error {
				cmd, err := newTerraformCmd(context.Background(), purpose, dir, verb)
				if (err == nil) != (cmd != nil) {
					t.Fatalf("%s: command/error inconsistent", verb)
				}
				return err
			}
			if err := build("plan"); err != nil {
				t.Fatal(err)
			}
			if v != "1.14.0" {
				for _, verb := range []string{"apply", "destroy", "import", "unknown"} {
					var suffix *terraformStateVersionNotPlainError
					if err := build(verb); !errors.As(err, &suffix) || !strings.Contains(describeTerraformError(err), "meroku terraform upgrade dev") {
						t.Errorf("%s: %v", verb, err)
					}
				}
				return
			}
			if err := build("apply"); err != nil {
				t.Fatal(err)
			}
			for _, s := range []stateVersionRead{{}, {Exists: true, Empty: true}, {Exists: true, Version: "1.14.0+ent"}, {Exists: true, Version: "1.15.0"}} {
				readTerraformStateVersion = func(context.Context, Env) (stateVersionRead, error) { return s, nil }
				var changed *terraformVersionChangedError
				if err := build("apply"); !errors.As(err, &changed) {
					t.Errorf("state %+v: %v", s, err)
				}
			}
			readTerraformStateVersion = func(context.Context, Env) (stateVersionRead, error) {
				return stateVersionRead{}, &terraformStateUnreadableError{Kind: stateUnreadableAccess}
			}
			if err := build("plan"); err != nil {
				t.Error(err)
			}
			var denied *terraformStateUnreadableError
			if err := build("destroy"); !errors.As(err, &denied) {
				t.Errorf("unreadable: %v", err)
			}
			readTerraformStateVersion = func(context.Context, Env) (stateVersionRead, error) { return r.State, nil }
			if err := build("import"); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestTFVersionChild(t *testing.T) {
	dir := t.TempDir()
	r := tfvResolution(t, dir, "1.14.3")
	for _, k := range strings.Fields("TF_DATA_DIR TF_CLI_ARGS TF_CLI_ARGS_plan TF_CLI_ARGS_future AWS_S3_ENDPOINT AWS_DYNAMODB_ENDPOINT AWS_STS_ENDPOINT AWS_IAM_ENDPOINT AWS_PROFILE AWS_REGION AWS_DEFAULT_REGION") {
		t.Setenv(k, "wrong")
	}
	t.Setenv("AWS_ENDPOINT_URL", "https://fake.invalid")
	t.Setenv("AWS_ENDPOINT_URL_S3", "https://fake.invalid")
	var purpose tfPurpose
	cmd, err := newTerraformCmd(context.Background(), purpose, dir, "plan")
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Path != r.Install.Binary.Path || cmd.Dir != dir {
		t.Fatalf("unexpected path %q dir %q", cmd.Path, cmd.Dir)
	}
	env := map[string]string{}
	for _, s := range cmd.Env {
		k, v, _ := strings.Cut(s, "=")
		if strings.HasPrefix(k, "TF_CLI_ARGS_") || k == "TF_CLI_ARGS" || k == "TF_DATA_DIR" || k == "AWS_S3_ENDPOINT" || k == "AWS_DYNAMODB_ENDPOINT" || k == "AWS_STS_ENDPOINT" || k == "AWS_IAM_ENDPOINT" {
			t.Errorf("unsafe variable %s", k)
		}
		env[k] = v
	}
	for k, want := range map[string]string{"AWS_REGION": "us-east-1", "AWS_DEFAULT_REGION": "us-east-1", "AWS_PROFILE": "fake-profile", "TF_WORKSPACE": "default", "AWS_ENDPOINT_URL": "https://fake.invalid", "AWS_ENDPOINT_URL_S3": "https://fake.invalid"} {
		if env[k] != want {
			t.Errorf("incorrect %s", k)
		}
	}
}
