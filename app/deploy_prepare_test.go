package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"madappgang.com/meroku/yamledit"
)

// oldYAML is at a version whose migration drops the disabled cloudfront block
// and the comment in it.
const oldYAML = `schema_version: 14
# the shop
project: shop
env: dev
region: eu-central-1 # Frankfurt
cloudfront:
  # API_TOKEN: planted-comment-token
  enabled: false
`

func newMigration(t *testing.T, text string, policy deployPolicy) (*preparedEnv, *strings.Builder) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "dev.yaml"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	out := &strings.Builder{}
	return &preparedEnv{Root: root, Name: "dev", policy: policy, out: out}, out
}

func (p *preparedEnv) fileText(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(p.Root, "dev.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// migrateWhile starts the migration and saves text while it waits to write.
func migrateWhile(t *testing.T, p *preparedEnv, text string) error {
	t.Helper()
	done := make(chan error, 1)
	err := withEnvYAMLLock(p.Root, func() error {
		go func() { done <- p.migrate() }()
		time.Sleep(500 * time.Millisecond) // it has read the file by then
		return os.WriteFile(filepath.Join(p.Root, "dev.yaml"), []byte(text), 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return <-done
}

func wantToolError(t *testing.T, err error, code string) *toolError {
	t.Helper()
	var e *toolError
	if !errors.As(err, &e) || string(e.Code) != code {
		t.Fatalf("error %v, want %s", err, code)
	}
	return e
}

func TestMigrationForAPlan(t *testing.T) {
	p, out := newMigration(t, oldYAML, deployPolicy{})
	wantToolError(t, p.migrate(), codeCommentsWouldBeLost)
	if p.fileText(t) != oldYAML {
		t.Fatal("the file was written")
	}

	p.policy.AllowCommentLoss = true
	if err := p.migrate(); err != nil {
		t.Fatal(err)
	}
	text := p.fileText(t)
	if !strings.Contains(text, "# the shop") || !strings.Contains(text, "# Frankfurt") || !p.Migrated {
		t.Errorf("migrated %t:\n%s", p.Migrated, text)
	}
	if !strings.Contains(out.String(), "Backup: ") || !strings.Contains(out.String(), "line 7") {
		t.Errorf("output: %s", out)
	}
	if strings.Contains(out.String(), "planted-comment-token") {
		t.Errorf("the output has the secret of a comment: %s", out)
	}
}

func TestMigrationOfAFileThatChanges(t *testing.T) {
	plain := strings.Replace(oldYAML, "  # API_TOKEN: planted-comment-token\n", "", 1)
	for _, test := range []struct{ name, start, saved, code string }{
		{"another setting", plain, plain + "vpc_cidr: 10.20.0.0/16\n", ""},
		{"a comment that would be lost", plain, oldYAML, codeCommentsWouldBeLost},
		{"an alias that cannot be edited", plain, strings.Replace(plain, "enabled: false", "enabled: &off false\n  other: *off", 1), codeYAMLUnsupported},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, _ := newMigration(t, test.start, deployPolicy{})
			err := migrateWhile(t, p, test.saved)
			if test.code != "" {
				wantToolError(t, err, test.code)
				if p.fileText(t) != test.saved {
					t.Errorf("the file was written:\n%s", p.fileText(t))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if text := p.fileText(t); !strings.Contains(text, "vpc_cidr: 10.20.0.0/16") || !strings.Contains(text, "# the shop") {
				t.Errorf("the saved setting or a comment is gone:\n%s", text)
			}
		})
	}
}

func TestMigrationNamesThePlaceInTheYAML(t *testing.T) {
	p, _ := newMigration(t, "project: shop\nenv: dev\nproject: other\n", deployPolicy{})
	if e := wantToolError(t, p.migrate(), codeYAMLAmbiguous); fmt.Sprint(e.Details["line"]) != "3" {
		t.Errorf("ambiguous: details %v", e.Details)
	}
	p, _ = newMigration(t, "schema_version: 14\nproject: shop\nenv: dev\ncloudfront: &off\n  enabled: false\nother: *off\n", deployPolicy{})
	e := wantToolError(t, p.migrate(), codeYAMLUnsupported)
	if e.Details["reason"] == "" || e.Details["reason"] == nil || e.Details["line"] == nil {
		t.Errorf("unsupported: details %v", e.Details)
	}
}

func TestToolErrorOfPreparedEnv(t *testing.T) {
	p := &preparedEnv{Name: "dev"}
	for _, test := range []struct {
		err  error
		code string
	}{
		{&terraformVersionChangedError{}, codePlanStale},
		{&terraformStateVersionNotPlainError{}, codeNeedsPerson},
		{&yamledit.ChangedError{}, codeFileChanged},
		{errEnvYAMLBusy, codeFileBusy},
	} {
		// Also behind the error of a Terraform step.
		for _, err := range []error{test.err, fmt.Errorf("wrapped: %w", test.err), &terraformStepError{Err: test.err}} {
			if e := wantToolError(t, p.toolError(err), test.code); e.NextStep == "" {
				t.Errorf("%T has no next step", test.err)
			}
		}
	}
}
