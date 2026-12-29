package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const oidcWorkload = "workload:\n  enable_github_oidc: true\n  github_oidc_create_provider: true\n"

// TestGithubOIDCStatusWritesOnlyTheFileItRead changes the files while the
// handler waits for AWS.
func TestGithubOIDCStatusWritesOnlyTheFileItRead(t *testing.T) {
	const comment = "# added meanwhile\n"
	for _, tc := range []struct {
		name      string
		meanwhile func(t *testing.T, path string)
		status    int
	}{
		{"nothing changes", func(*testing.T, string) {}, 200},
		{"another change of the file", func(t *testing.T, path string) {
			text, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(text, comment...), 0o644); err != nil {
				t.Fatal(err)
			}
		}, 200},
		{"the file is gone", func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}, 500},
		{"a link out of the project takes its place", func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join("..", "dev.yaml"), path); err != nil {
				t.Skip("no symlinks here")
			}
		}, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := servedProject(t)
			own := filepath.Join(root, "dev.yaml")
			writeEnvYAML(t, own, oidcWorkload)
			others := map[string]string{}
			for _, path := range []string{filepath.Join(root, "project", "dev.yaml"), filepath.Join(root, "..", "dev.yaml")} {
				others[path] = writeEnvYAML(t, path, oidcWorkload)
			}
			lookup := stateOwning()
			stubGithubOIDCProvider(t, providerFound(), func(ctx context.Context, e Env) (remoteStateSummary, error) {
				tc.meanwhile(t, own)
				return lookup(ctx, e)
			})

			rec := serveJSON(t, getGithubOIDCStatus, "POST", "/", map[string]string{"env": "dev"})
			if rec.Code != tc.status {
				t.Errorf("status %d, want %d: %s", rec.Code, tc.status, rec.Body)
			}
			for path, want := range others {
				if got, _ := os.ReadFile(path); string(got) != want {
					t.Errorf("%s was written:\n%s", path, got)
				}
			}
			if tc.status != 200 {
				return
			}
			got, _ := os.ReadFile(own)
			if !strings.Contains(string(got), "github_oidc_create_provider: false") {
				t.Errorf("the answer was not recorded:\n%s", got)
			}
			if strings.HasPrefix(tc.name, "another") && !strings.Contains(string(got), comment) {
				t.Errorf("the other change is lost:\n%s", got)
			}
		})
	}
}

func TestWebLoadersUseTheIdentityOfTheSession(t *testing.T) {
	root := servedProject(t)
	old := "schema_version: 20\nproject: acme\nenv: prod\nregion: eu-west-1\naws_profile: from-file\naccount_id: \"000000000000\"\n"
	path := filepath.Join(root, "project", "prod.yaml")
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	before := currentSessionIdentity()
	t.Cleanup(func() { setSessionIdentity(before) })
	setSessionIdentity(sessionIdentity{EnvName: "prod", Profile: "of-session", Region: "eu-west-2"})

	e, err := loadWebEnv("prod")
	if err != nil {
		t.Fatal(err)
	}
	if e.AWSProfile != "of-session" || e.Region != "eu-west-2" || e.SchemaVersion != CurrentSchemaVersion {
		t.Errorf("profile %q, region %q, schema %d", e.AWSProfile, e.Region, e.SchemaVersion)
	}
	from, m, err := loadWebEnvMap("prod")
	if err != nil {
		t.Fatal(err)
	}
	if m["aws_profile"] != "of-session" || m["region"] != "eu-west-2" || m["schema_version"] != CurrentSchemaVersion {
		t.Errorf("profile %v, region %v, schema %v", m["aws_profile"], m["region"], m["schema_version"])
	}
	if want := filepath.Join("project", "prod.yaml"); from != want {
		t.Errorf("path %q, want %q", from, want)
	}
	if got, _ := os.ReadFile(path); string(got) != old {
		t.Errorf("a load wrote the file:\n%s", got)
	}
}
