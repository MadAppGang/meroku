package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeEnvYAML writes a current env YAML with extra lines and returns its text.
func writeEnvYAML(t *testing.T, path, extra string) string {
	t.Helper()
	name := strings.TrimSuffix(filepath.Base(path), ".yaml")
	text := fmt.Sprintf("project: acme\nenv: %s\nregion: eu-west-1\naccount_id: \"000000000000\"\necr_strategy: local\nschema_version: %d\n%s",
		name, CurrentSchemaVersion, extra)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return text
}

func serveJSON(t *testing.T, handler http.HandlerFunc, method, target string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(method, target, strings.NewReader(string(data))))
	return rec
}

// servedProject is a project in the directory the server runs in, below a
// directory with files that belong to nobody's project.
func servedProject(t *testing.T) (root string) {
	t.Helper()
	localAWS(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("AWS was asked: %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusForbidden)
	})
	outer := t.TempDir()
	root = filepath.Join(outer, "a", "acme")
	writeEnvYAML(t, filepath.Join(root, "dev.yaml"), "")
	writeEnvYAML(t, filepath.Join(root, "project", "prod.yaml"), "")
	writeEnvYAML(t, filepath.Join(outer, "a", "above.yaml"), "")
	writeEnvYAML(t, filepath.Join(outer, "project", "far.yaml"), "")
	t.Chdir(root)
	return root
}

func TestWebServesOnlyFilesOfItsProject(t *testing.T) {
	root := servedProject(t)
	outside := writeEnvYAML(t, filepath.Join(root, "..", "linked.yaml"), "")
	for _, link := range []string{"linked.yaml", filepath.Join("project", "linked.yaml")} {
		if err := os.Symlink(filepath.Join(root, "..", "linked.yaml"), filepath.Join(root, link)); err != nil {
			t.Skip("no symlinks here")
		}
	}

	save := map[string]string{"content": "project: changed\n", "mode": "raw"}
	calls := map[string]func(name string) *httptest.ResponseRecorder{
		"read": func(name string) *httptest.ResponseRecorder {
			return serveJSON(t, getEnvironmentConfig, "GET", "/?name="+url.QueryEscape(name), nil)
		},
		"save": func(name string) *httptest.ResponseRecorder {
			return serveJSON(t, updateEnvironmentConfig, "POST", "/?name="+url.QueryEscape(name), save)
		},
		"ECR source": func(name string) *httptest.ResponseRecorder {
			return serveJSON(t, configureCrossAccountECR, "POST", "/", map[string]string{"source_env": name, "target_env": "dev"})
		},
		"ECR target": func(name string) *httptest.ResponseRecorder {
			return serveJSON(t, configureCrossAccountECR, "POST", "/", map[string]string{"source_env": "dev", "target_env": name})
		},
	}
	for name, handler := range map[string]http.HandlerFunc{
		"API Gateway": getAPIGatewayInfo, "ECS cluster": getECSClusterInfo,
		"ECS network": getECSNetworkInfo, "ECS services": getECSServicesInfo,
	} {
		calls[name] = func(env string) *httptest.ResponseRecorder {
			return serveJSON(t, handler, "GET", "/?env="+url.QueryEscape(env), nil)
		}
	}
	for call, do := range calls {
		for _, tc := range []struct {
			env  string
			want int
		}{
			{"above", 404}, {"far", 404}, {"linked", 404}, {"missing", 404},
			{"../above", 400}, {"project/prod", 400},
		} {
			if rec := do(tc.env); rec.Code != tc.want {
				t.Errorf("%s of %s: status %d, want %d (%s)", call, tc.env, rec.Code, tc.want, rec.Body)
			}
		}
	}
	if rec := serveJSON(t, checkECRTrustPolicyDeployedInAWS, "POST", "/",
		map[string]string{"source_env": "above", "target_account": "000000000000"}); rec.Code == 200 {
		t.Errorf("the trust policy of an environment outside was looked up: %s", rec.Body)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "..", "linked.yaml")); string(got) != outside {
		t.Errorf("a file outside the project was written:\n%s", got)
	}
}

func TestWebServesBothPlacesOfItsProject(t *testing.T) {
	root := servedProject(t)
	inside := writeEnvYAML(t, filepath.Join(root, "envs", "test.yaml"), "")
	if err := os.Symlink(filepath.Join("envs", "test.yaml"), filepath.Join(root, "test.yaml")); err != nil {
		t.Skip("no symlinks here")
	}
	writeEnvYAML(t, filepath.Join(root, "project", "dev.yaml"), "# not used\n")

	for name, file := range map[string]string{"dev": "dev.yaml", "prod": "project/prod.yaml", "test": "envs/test.yaml"} {
		rec := serveJSON(t, getEnvironmentConfig, "GET", "/?name="+name, nil)
		var got ConfigResponse
		want, _ := os.ReadFile(filepath.Join(root, file))
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != 200 || got.Content != string(want) {
			t.Errorf("%s: status %d, %v, %s", name, rec.Code, err, rec.Body)
		}
	}
	text := strings.Replace(inside, "eu-west-1", "eu-west-2", 1)
	rec := serveJSON(t, updateEnvironmentConfig, "POST", "/?name=test", map[string]string{"content": text, "mode": "raw"})
	if got, _ := os.ReadFile(filepath.Join(root, "envs", "test.yaml")); rec.Code != 200 || string(got) != text {
		t.Errorf("save through a link inside the project: %d %s\n%s", rec.Code, rec.Body, got)
	}
}

func TestWebListsWhatItServes(t *testing.T) {
	root := servedProject(t)
	if err := os.WriteFile(filepath.Join(root, "dns.yaml"), []byte("root_domain: example.com\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(root, "old.yaml")
	const staleText = "project: acme\nenv: old\naccount_id: \"000000000000\"\necr_strategy: local\nschema_version: 20\n"
	if err := os.WriteFile(stale, []byte(staleText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "..", "above.yaml"), filepath.Join(root, "above.yaml")); err != nil {
		t.Skip("no symlinks here")
	}

	var environments []Environment
	if err := json.Unmarshal(serveJSON(t, getEnvironments, "GET", "/", nil).Body.Bytes(), &environments); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range environments {
		got[e.Name] = filepath.ToSlash(e.Path)
	}
	if want := map[string]string{"dev": "dev.yaml", "old": "old.yaml", "prod": "project/prod.yaml"}; !reflect.DeepEqual(got, want) {
		t.Errorf("environments %v, want %v", got, want)
	}

	var sources ECRSourcesResponse
	if err := json.Unmarshal(serveJSON(t, getECRSources, "GET", "/", nil).Body.Bytes(), &sources); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range sources.Sources {
		names = append(names, s.Name)
	}
	if want := []string{"dev", "old", "prod"}; !reflect.DeepEqual(names, want) {
		t.Errorf("ECR sources %v, want %v", names, want)
	}
	if text, _ := os.ReadFile(stale); string(text) != staleText {
		t.Errorf("listing wrote the file:\n%s", text)
	}
}

func TestVisualSaveThatDropsCommentsKeepsABackup(t *testing.T) {
	root := servedProject(t)
	path := filepath.Join(root, "dev.yaml")
	const secret = "example-secret-value"
	before := writeEnvYAML(t, path, "services:\n  - name: api # stays\n  - name: worker # was "+secret+"\n    env_vars:\n      KEY: "+secret+"\n")
	post := func(content string) map[string]json.RawMessage {
		t.Helper()
		rec := serveJSON(t, updateEnvironmentConfig, "POST", "/?name=dev", map[string]string{"content": content})
		var got map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != 200 {
			t.Fatalf("status %d, %v, %s", rec.Code, err, rec.Body)
		}
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("the response holds a secret: %s", rec.Body)
		}
		return got
	}

	got := post(strings.Replace(before, "eu-west-1", "eu-west-2", 1))
	if got["backup"] != nil || got["lost_comments"] != nil || got["digest"] == nil {
		t.Errorf("a save that keeps every comment: %s", got)
	}

	current, _ := os.ReadFile(path)
	got = post(string(current[:strings.Index(string(current), "  - name: worker")]))
	var backup string
	var lost []commentNote
	if err := json.Unmarshal(got["backup"], &backup); err != nil {
		t.Fatalf("backup: %v in %s", err, got)
	}
	if err := json.Unmarshal(got["lost_comments"], &lost); err != nil || len(lost) != 1 || lost[0].Line != 9 ||
		!strings.Contains(lost[0].Text, redactedMarker) {
		t.Errorf("lost comments %+v, %v", lost, err)
	}
	if data, err := os.ReadFile(backup); err != nil || string(data) != string(current) {
		t.Errorf("the backup is not the file before the save: %v\n%s", err, data)
	}
	if after, _ := os.ReadFile(path); strings.Contains(string(after), "worker") || !strings.Contains(string(after), "# stays") {
		t.Errorf("the file after the save:\n%s", after)
	}
}
