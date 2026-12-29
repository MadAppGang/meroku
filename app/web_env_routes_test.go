package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// webEnvRoute is a request that names the environment ENV, and the answer when
// the served project has none of that name.
type webEnvRoute struct {
	method, target, body string
	status               int
	text                 string
	// found is part of the answer for an environment in project/, for the
	// routes that need nothing but its YAML.
	found string
}

var webEnvRoutes = map[string]webEnvRoute{
	"/api/environment":        {"GET", "?name=ENV", "", 404, "environment not found", "above.example.com"},
	"/api/environment/update": {"POST", "?name=ENV", `{"content":"project: acme"}`, 404, "environment not found", ""},

	"/api/dns/status":            {"GET", "?env=ENV", "", 400, "not found in the project", ""},
	"/api/dns/parent-candidates": {"GET", "?env=ENV", "", 400, "not found in the project", ""},
	"/api/dns/delegate":          {"POST", "", `{"env":"ENV","profile":"example","confirm":true}`, 400, "not found in the project", ""},

	"/api/vpc-cidr":        {"GET", "?env=ENV", "", 400, "unknown environment", "\"env\":\"prod\""},
	"/api/config-warnings": {"GET", "?env=ENV", "", 400, "unknown environment", "\"env\":\"prod\""},
	"/api/events/deployed": {"GET", "?env=ENV", "", 404, "unknown environment", "\"known\":"},
	"/api/neon/lookup":     {"GET", "?env=ENV", "", 400, "unknown environment", "\"auth\":"},
	"/api/neon/schemas":    {"GET", "?env=ENV&database=app", "", 400, "unknown environment", "does not use Neon yet"},
	"/api/ses-dns":         {"GET", "?env=ENV&domain=above.example.com&live=0", "", 400, "unknown environment", "\"zone_id\":"},

	"/api/ecs/cluster":         {"GET", "?env=ENV", "", 404, "environment not found", ""},
	"/api/ecs/network":         {"GET", "?env=ENV", "", 404, "environment not found", ""},
	"/api/ecs/services":        {"GET", "?env=ENV", "", 404, "environment not found", ""},
	"/api/ecs/tasks":           {"GET", "?env=ENV&service=backend", "", 404, "environment not found", ""},
	"/api/ecs/autoscaling":     {"GET", "?env=ENV&service=backend", "", 404, "environment not found", ""},
	"/api/ecs/scaling-history": {"GET", "?env=ENV&service=backend", "", 404, "environment not found", ""},
	"/api/ecs/metrics":         {"GET", "?env=ENV&service=backend", "", 404, "environment not found", ""},

	"/api/compute/instance-types": {"GET", "?env=ENV", "", 500, "failed to parse environment config", ""},
	"/api/compute/spot-prices":    {"GET", "?env=ENV&types=t4g.small", "", 500, "failed to parse environment config", ""},
	"/api/compute/recommendation": {"GET", "?env=ENV", "", 500, "failed to parse environment config", ""},

	"/api/apigateway/info": {"GET", "?env=ENV", "", 404, "environment not found", ""},
	"/api/vaults/secrets":  {"GET", "?env=ENV&vault=app", "", 404, "not found in the project", ""},
	"/api/s3/buckets":      {"GET", "?env=ENV", "", 404, "environment not found", ""},
	"/api/buckets":         {"GET", "?env=ENV", "", 404, "environment not found", ""},
	"/api/logs":            {"GET", "?env=ENV&service=backend", "", 404, "environment not found", ""},
	"/api/pricing":         {"GET", "?env=ENV", "", 404, "environment not found", ""},
	"/api/ssh/capability":  {"GET", "?env=ENV&service=backend&taskArn=example", "", 404, "environment not found", ""},

	"/api/ses/send-test-email": {"POST", "?env=ENV", `{"to":"a@example.com","subject":"a","body":"a"}`, 500, "Failed to load environment config", ""},
	// The text for any project.
	"/api/ses/production-access-prefill": {"GET", "?env=ENV", "", 200, `"domainName":"example.com"`, ""},

	"/api/eventbridge/send-test-event": {"POST", "", `{"env":"ENV","source":"acme","detailType":"a"}`, 404, "not found in the project", ""},
	"/api/eventbridge/event-tasks":     {"GET", "?env=ENV", "", 404, "environment not found", ""},
	"/api/event-bus/share-targets":     {"GET", "?env=ENV", "", 404, "not found in the project", ""},

	"/api/environments/configure-cross-account-ecr":   {"POST", "", `{"source_env":"ENV","target_env":"dev"}`, 404, "environment not found", ""},
	"/api/environments/check-ecr-trust-policy":        {"POST", "", `{"source_env":"ENV","target_account":"000000000000"}`, 404, "environment not found", ""},
	"/api/environments/github-oidc-status":            {"POST", "", `{"env":"ENV"}`, 404, "not found in the project", ""},
	"/api/environments/github-oidc-subject-conflicts": {"POST", "", `{"env":"ENV"}`, 404, "not found in the project", ""},

	// The variables that every environment has.
	"/api/custom-terraform/bridge-vars": {"GET", "?env=ENV", "", 200, "local.bridge.project", ""},

	"/ws/logs":    {"GET", "?env=ENV&service=backend", "", http.StatusSwitchingProtocols, "environment not found", ""},
	"/ws/ssh":     {"GET", "?env=ENV&service=backend&taskArn=example", "", 404, "environment not found", ""},
	"/ws/ssh-pty": {"GET", "?env=ENV&service=backend&taskArn=example", "", 404, "environment not found", ""},
}

// webRoutesWithoutEnvFile read no environment YAML by a name from the request.
var webRoutesWithoutEnvFile = map[string]string{
	"/api/environments":             "lists the project",
	"/api/environments/ecr-sources": "lists the project",

	"/api/positions":                "the name is part of a file name in .positions",
	"/api/custom-terraform/files":   "the name is a directory in custom/terraform",
	"/api/custom-terraform/file":    "the name is a directory in custom/terraform",
	"/api/custom-terraform/modules": "the name is only checked",
	"/api/rds/endpoint":             "the name is part of an AWS name",
	"/api/rds/info":                 "the name is part of an AWS name",
	"/api/amplify/apps":             "the name is the value of an AWS tag",
	"/api/ses/request-production":   "the name is not used",
	"/api/github/oauth/device":      "the name is kept with the login",

	"/": "", "/api/account": "", "/api/aws/profiles": "", "/api/fargate/options": "", "/api/pricing/rates": "",
	"/api/ssm/parameter": "", "/api/ssm/parameters": "", "/api/s3/file": "", "/api/s3/files": "",
	"/api/ses/status": "", "/api/ses/sandbox-info": "",
	"/api/github/oauth/status": "", "/api/github/oauth/session": "",
	"/api/amplify/build-logs": "", "/api/amplify/trigger-build": "",
}

func TestEveryWebRouteIsKnownToTakeAnEnvironmentOrNot(t *testing.T) {
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	route := regexp.MustCompile(`mux\.Handle(?:Func)?\("([^"]*)"`)
	found := map[string]bool{}
	for _, name := range sources {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		text, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range route.FindAllStringSubmatch(string(text), -1) {
			found[m[1]] = true
			_, takesEnv := webEnvRoutes[m[1]]
			if _, without := webRoutesWithoutEnvFile[m[1]]; takesEnv == without {
				t.Errorf("%s: %s has to be in exactly one of webEnvRoutes and webRoutesWithoutEnvFile", name, m[1])
			}
		}
	}
	for path := range webEnvRoutes {
		if !found[path] {
			t.Errorf("%s is not a route", path)
		}
	}
	for path := range webRoutesWithoutEnvFile {
		if !found[path] {
			t.Errorf("%s is not a route", path)
		}
	}
}

func TestNoWebRouteReadsAnEnvironmentAboveTheProject(t *testing.T) {
	root := servedProject(t)
	above := filepath.Join(root, "..", "above.yaml")
	text := writeEnvYAML(t, above, "domain:\n  enabled: true\n  domain_name: above.example.com\npostgres:\n  enabled: true\nses:\n  enabled: true\n  domain_name: above.example.com\n")
	// An older schema shows a load that migrates the file.
	text = regexp.MustCompile(`schema_version: \d+`).ReplaceAllString(text, "schema_version: 20")
	if err := os.WriteFile(above, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	hasLink := os.Symlink(above, filepath.Join(root, "linked.yaml")) == nil
	server := httptest.NewServer(mainRouter())
	t.Cleanup(server.Close)

	ask := func(t *testing.T, path string, route webEnvRoute, env string) (int, string) {
		t.Helper()
		target := path + strings.ReplaceAll(route.target, "ENV", env)
		if route.status == http.StatusSwitchingProtocols {
			conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+target, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_, message, err := conn.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			return resp.StatusCode, string(message)
		}
		req := webAccessRequest(route.method, target, webAccessLoopbackRemote, webAccessLoopbackHost)
		if route.body != "" {
			body := strings.NewReader(strings.ReplaceAll(route.body, "ENV", env))
			req = httptest.NewRequest(route.method, target, body)
			req.RemoteAddr, req.Host = webAccessLoopbackRemote, webAccessLoopbackHost
		}
		rec := webAccessServe(req)
		return rec.Code, rec.Body.String()
	}
	for path, route := range webEnvRoutes {
		t.Run(path, func(t *testing.T) {
			status, body := ask(t, path, route, "above")
			if status != route.status || !strings.Contains(body, route.text) {
				t.Errorf("status %d, want %d with %q: %s", status, route.status, route.text, body)
			}
			_, missing := ask(t, path, route, "nowhere")
			if body != strings.ReplaceAll(missing, "nowhere", "above") {
				t.Errorf("the answer differs from the one for a name that no file has:\n%s\n%s", body, missing)
			}
			if !hasLink {
				return
			}
			status, body = ask(t, path, route, "linked")
			refused := strings.Contains(body, route.text) || strings.Contains(body, "leads out of the project")
			if status < 400 {
				refused = body == strings.ReplaceAll(missing, "nowhere", "linked")
			}
			if status != route.status || !refused {
				t.Errorf("a link out of the project: status %d, want %d: %s", status, route.status, body)
			}
		})
	}
	if got, _ := os.ReadFile(above); string(got) != text {
		t.Errorf("the file above the project was written:\n%s", got)
	}
}

func TestWebRoutesTakeAnEnvironmentInTheProjectDirectory(t *testing.T) {
	root := servedProject(t)
	// The ranges of prod and stage overlap, and dev, one directory up, is no
	// sibling of theirs.
	const extra = "vpc_cidr: 10.20.0.0/16\ndomain:\n  enabled: true\n  domain_name: above.example.com\nses:\n  enabled: true\n  domain_name: above.example.com\n"
	writeEnvYAML(t, filepath.Join(root, "project", "prod.yaml"), extra)
	writeEnvYAML(t, filepath.Join(root, "project", "stage.yaml"), extra)

	old := neonLookupDeps
	t.Cleanup(func() { neonLookupDeps = old })
	neonLookupDeps = func() neonLookupDependencies {
		return neonLookupDependencies{
			Auth:    qaNeonAuthDeps(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "", ""),
			Tokens:  newNeonWebTokenCache(),
			LoadEnv: old().LoadEnv,
		}
	}
	get := func(target string) *httptest.ResponseRecorder {
		return webAccessServe(webAccessRequest("GET", target, webAccessLoopbackRemote, webAccessLoopbackHost))
	}
	for path, route := range webEnvRoutes {
		if route.found == "" {
			continue
		}
		rec := get(path + strings.ReplaceAll(route.target, "ENV", "prod"))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), route.found) {
			t.Errorf("%s: status %d, want 200 with %q: %s", path, rec.Code, route.found, rec.Body)
		}
	}
	if rec := get("/api/vpc-cidr?env=prod&candidate=10.20.0.0/16"); !strings.Contains(rec.Body.String(), "stage") {
		t.Errorf("the range of stage, in the same directory, is not considered: %s", rec.Body)
	}
}
