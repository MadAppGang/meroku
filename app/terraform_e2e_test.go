//go:build terraform_e2e

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"gopkg.in/yaml.v2"
	"madappgang.com/meroku/tfinstall"
)

// Preserve the production bindings before TestMain isolates ordinary tests.
var e2eResolver = terraformResolver
var e2eReader = readTerraformStateVersion
var e2eRemoteReader = eventsRemoteStateReader
var e2eInstaller = terraformInstaller
var e2eAgreement = terraformBackendAgreement

type e2eProject struct {
	ref                        terraformEnvRef
	dir, old, bucket, key, cli string
	client                     *s3.Client
}

type e2eState struct {
	Version string `json:"terraform_version"`
	Serial  int64  `json:"serial"`
	Lineage string `json:"lineage"`
}

func e2eCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func e2eRun(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %v\n%s", cmd.Args, err, out)
	}
}

func seedE2E(t *testing.T, buildCLI bool) *e2eProject {
	t.Helper()
	endpoint := os.Getenv("MEROKU_E2E_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("set MEROKU_E2E_S3_ENDPOINT for local Terraform tests")
	}
	u, err := url.Parse(endpoint)
	e2eCheck(t, err)
	if (u.Scheme != "http" && u.Scheme != "https") || (u.Hostname() != "localhost" && !net.ParseIP(u.Hostname()).IsLoopback()) {
		t.Fatal("expected a loopback S3 endpoint")
	}
	required := func(name string) string {
		t.Helper()
		v := os.Getenv("MEROKU_E2E_" + name)
		if v == "" {
			t.Fatalf("missing MEROKU_E2E_%s", name)
		}
		return v
	}
	region, profile := required("REGION"), required("PROFILE")
	root := t.TempDir()
	var id [16]byte
	_, err = rand.Read(id[:])
	e2eCheck(t, err)
	p := &e2eProject{
		ref: terraformEnvRef{ProjectRoot: root, EnvName: "dev"},
		dir: filepath.Join(root, "env", "dev"), old: required("OLD_VERSION"),
		bucket: required("BUCKET"), key: fmt.Sprintf("meroku-e2e/%x.tfstate", id),
	}
	if terraformVersionsEqual(p.old, pinnedTerraformVersion) {
		t.Fatal("seed must be older than the pin")
	}
	if buildCLI {
		p.cli = filepath.Join(t.TempDir(), "meroku")
		e2eRun(t, exec.CommandContext(t.Context(), "go", "build", "-o", p.cli, "."))
	}
	// Keep git available for backup checks, but never a host terraform.
	bin := t.TempDir()
	if git, err := exec.LookPath("git"); err == nil {
		e2eCheck(t, os.Symlink(git, filepath.Join(bin, "git")))
	}
	t.Setenv("PATH", bin)
	for _, pair := range os.Environ() {
		k, _, _ := strings.Cut(pair, "=")
		if strings.HasPrefix(k, "TF_") || strings.HasPrefix(k, "AWS_ENDPOINT_URL_") {
			t.Setenv(k, "")
			e2eCheck(t, os.Unsetenv(k))
		}
	}
	for k, v := range map[string]string{
		"AWS_ENDPOINT_URL": endpoint, "AWS_PROFILE": profile, "AWS_REGION": region, "AWS_DEFAULT_REGION": region,
		"AWS_IGNORE_CONFIGURED_ENDPOINT_URLS": "false", "AWS_EC2_METADATA_DISABLED": "true",
		"AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": "",
		"AWS_S3_ENDPOINT": "", "AWS_STS_ENDPOINT": "", "AWS_IAM_ENDPOINT": "", "AWS_DYNAMODB_ENDPOINT": "",
		"MEROKU_TERRAFORM_PGP_KEY_FILE": "", "CHECKPOINT_DISABLE": "1", "TF_WORKSPACE": "default",
	} {
		t.Setenv(k, v)
	}
	cache := filepath.Join(t.TempDir(), "terraform")
	resolver, reader, agreement, cacheDir := terraformResolver, readTerraformStateVersion, terraformBackendAgreement, terraformCacheDir
	remoteReader, installerFactory := eventsRemoteStateReader, terraformInstaller
	t.Cleanup(func() {
		eventsRemoteStateReader, terraformInstaller = remoteReader, installerFactory
		terraformResolver, readTerraformStateVersion, terraformBackendAgreement, terraformCacheDir = resolver, reader, agreement, cacheDir
		beginTerraformOperation()
	})
	terraformResolver, readTerraformStateVersion, terraformBackendAgreement = e2eResolver, e2eReader, e2eAgreement
	eventsRemoteStateReader, terraformInstaller = e2eRemoteReader, e2eInstaller
	terraformCacheDir = func() (string, error) { return cache, nil }

	cfg, err := config.LoadDefaultConfig(t.Context(), config.WithSharedConfigProfile(profile), config.WithRegion(region))
	e2eCheck(t, err)
	p.client = s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true; o.BaseEndpoint = aws.String(endpoint) })
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := p.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &p.bucket, Key: &p.key}); err != nil {
			t.Errorf("remove synthetic state: %v", err)
		}
	})
	e2eCheck(t, os.MkdirAll(p.dir, 0700))
	data, err := yaml.Marshal(map[string]string{"project": "synthetic", "env": "dev", "region": region, "aws_profile": profile, "state_bucket": p.bucket, "state_file": p.key})
	e2eCheck(t, err)
	e2eCheck(t, yaml.Unmarshal(data, &p.ref.Env))
	e2eCheck(t, os.WriteFile(filepath.Join(root, "dev.yaml"), data, 0600))
	mainTF := fmt.Sprintf(`terraform {
  backend "s3" {
    bucket = %q
    key = %q
    region = %q
    encrypt = true
    use_lockfile = true
  }
}
variable "v" {}
resource "terraform_data" "a" { input = var.v }
`, p.bucket, p.key, region)
	e2eCheck(t, os.WriteFile(filepath.Join(p.dir, "main.tf"), []byte(mainTF), 0600))

	// Seed outside the resolver's cache so the first operation must download.
	installer, err := tfinstall.New(tfinstall.Options{CacheDir: filepath.Join(t.TempDir(), "seed")})
	e2eCheck(t, err)
	result, err := installer.Ensure(t.Context(), tfinstall.Request{Version: p.old, ProbeDir: p.dir, ProbeEnv: os.Environ()})
	e2eCheck(t, err)
	for _, args := range [][]string{{"init", "-input=false"}, {"apply", "-input=false", "-auto-approve", "-var=v=seed"}} {
		cmd := exec.CommandContext(t.Context(), result.Binary.Path, args...)
		cmd.Dir = p.dir
		e2eRun(t, cmd)
	}
	return p
}

func (p *e2eProject) raw(t *testing.T, key string) []byte {
	t.Helper()
	obj, err := p.client.GetObject(t.Context(), &s3.GetObjectInput{Bucket: &p.bucket, Key: &key})
	e2eCheck(t, err)
	defer obj.Body.Close()
	b, err := io.ReadAll(obj.Body)
	e2eCheck(t, err)
	return b
}

func (p *e2eProject) state(t *testing.T, want string, prev *e2eState) e2eState {
	t.Helper()
	var got e2eState
	e2eCheck(t, json.Unmarshal(p.raw(t, p.key), &got))
	if got.Version != want || got.Lineage == "" || (prev != nil && (got.Lineage != prev.Lineage || got.Serial <= prev.Serial)) {
		t.Fatalf("want version %s and serial advance from %+v; got %+v", want, prev, got)
	}
	return got
}

func (p *e2eProject) resolve(t *testing.T, want string) (context.Context, string) {
	t.Helper()
	ctx := withTerraformOperation(t.Context(), beginTerraformOperation())
	r, err := ensureTerraformForEnv(ctx, p.ref, io.Discard)
	e2eCheck(t, err)
	b := r.Install.Binary
	if r.Need.Version != want || b.Version != want || b.Source != tfinstall.SourceDownload || !filepath.IsAbs(b.Path) {
		t.Fatalf("want fresh download of %s, got need %+v and binary %+v", want, r.Need, b)
	}
	return ctx, b.Path
}

func (p *e2eProject) changedApply(t *testing.T, before e2eState) {
	t.Helper()
	ctx, path := p.resolve(t, before.Version)
	var purpose tfPurpose
	for _, args := range [][]string{{"init", "-input=false"}, {"plan", "-input=false", "-var=v=changed", "-out=changed.plan"}, {"apply", "-input=false", "changed.plan"}} {
		cmd, err := newTerraformCmd(ctx, purpose, p.dir, args...)
		e2eCheck(t, err)
		if cmd.Path != path {
			t.Fatalf("%s: got %s, want %s", args[0], cmd.Path, path)
		}
		e2eRun(t, cmd)
	}
	p.state(t, before.Version, &before)
}

func TestE2EApplyKeepsStateVersion(t *testing.T) {
	p := seedE2E(t, false)
	p.changedApply(t, p.state(t, p.old, nil))
}

func (p *e2eProject) upgrade(t *testing.T, want int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), p.cli, "terraform", "upgrade", "dev", "--yes")
	cmd.Dir = p.ref.ProjectRoot
	home, err := os.UserHomeDir()
	e2eCheck(t, err)
	cmd.Env = os.Environ()
	for k, name := range map[string]string{"AWS_CONFIG_FILE": "config", "AWS_SHARED_CREDENTIALS_FILE": "credentials"} {
		if os.Getenv(k) == "" {
			cmd.Env = append(cmd.Env, k+"="+filepath.Join(home, ".aws", name))
		}
	}
	scratch := t.TempDir()
	cmd.Env = append(cmd.Env, "HOME="+scratch, "XDG_CACHE_HOME="+scratch)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
		t.Fatalf("upgrade: want exit %d, got %v (%v)\n%s", want, cmd.ProcessState, err, out)
	}
}

func TestE2EUpgrade(t *testing.T) {
	p := seedE2E(t, true)
	before := p.state(t, p.old, nil)
	stale, _ := p.resolve(t, p.old)
	original := p.raw(t, p.key)

	// Exercise refusal while the target is still a real upgrade.
	key := p.key + ".tflock"
	lock, err := json.Marshal(map[string]string{
		"ID": "11111111-1111-4111-8111-111111111111", "Operation": "OperationTypeApply",
		"Who": "tester@other.invalid", "Info": "", "Version": p.old,
		"Created": time.Now().UTC().Format(time.RFC3339), "Path": p.bucket + "/" + p.key,
	})
	e2eCheck(t, err)
	put, err := p.client.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &p.bucket, Key: &key, Body: bytes.NewReader(lock), ContentType: aws.String("application/json"), IfNoneMatch: aws.String("*")})
	e2eCheck(t, err)
	if put.ETag == nil {
		t.Fatal("missing lock ETag")
	}
	func() {
		defer func() {
			_, err := p.client.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: &p.bucket, Key: &key, IfMatch: put.ETag})
			e2eCheck(t, err)
		}()
		p.upgrade(t, 1)
		if !bytes.Equal(original, p.raw(t, p.key)) || !bytes.Equal(lock, p.raw(t, key)) {
			t.Fatal("refused upgrade changed state or foreign lock")
		}
	}()

	p.upgrade(t, 0)
	upgraded := p.state(t, pinnedTerraformVersion, &before)
	var purpose tfPurpose
	cmd, err := newTerraformCmd(stale, purpose, p.dir, "apply", "-input=false", "-auto-approve", "-var=v=stale")
	var changed *terraformVersionChangedError
	if cmd != nil || !errors.As(err, &changed) {
		t.Fatalf("expected stale write refusal, got cmd=%v err=%v", cmd, err)
	}
	p.changedApply(t, upgraded)
}
