package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v2"
)

const retentionAllowedText = "1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653"
const retentionDoc = "ai_docs/LOG_RETENTION.md"

type retentionMap = map[string]interface{}

// Each case targets just one key so another invalid value cannot mask a missing check.
func retentionInput(scope string, value interface{}) (retentionMap, string) {
	const key = "log_retention_days"
	switch scope {
	case "env":
		return retentionMap{key: value}, key
	case "workload":
		return retentionMap{scope: retentionMap{"backend_log_retention_days": value}}, "workload.backend_log_retention_days"
	default:
		return retentionMap{scope: []interface{}{retentionMap{"name": "first"}, retentionMap{"name": "api", key: value}}}, scope + `["api"].` + key
	}
}

func requireRetentionDiagnostic(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("invalid retention accepted")
	}
	for _, p := range append(parts, retentionDoc) {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error %q lacks %q", err, p)
		}
	}
}

// REQ-1, REQ-2
func TestLogRetentionValidatesEachKey(t *testing.T) {
	if err := validateLogRetentionMap(retentionMap{}); err != nil {
		t.Fatalf("absent: %v", err)
	}
	for _, scope := range []string{"env", "workload", "services", "scheduled_tasks", "event_processor_tasks"} {
		t.Run(scope, func(t *testing.T) {
			allowed := []interface{}{nil}
			for _, n := range strings.Split(retentionAllowedText, ", ") {
				v, err := strconv.Atoi(n)
				if err != nil {
					t.Fatal(err)
				}
				allowed = append(allowed, v)
			}
			for _, v := range allowed {
				m, _ := retentionInput(scope, v)
				if err := validateLogRetentionMap(m); err != nil {
					t.Errorf("%#v: %v", v, err)
				}
			}
			for _, v := range []interface{}{0, 2, 8, 91, -7, 3654, 7.5, 90.0, "90", "ninety", true, false, []interface{}{90}, retentionMap{"days": 90}} {
				t.Run(fmt.Sprintf("reject_%T_%v", v, v), func(t *testing.T) {
					m, path := retentionInput(scope, v)
					requireRetentionDiagnostic(t, validateLogRetentionMap(m), path, retentionAllowedText)
				})
			}
		})
	}
}

// REQ-2
func TestLogRetentionRejectsMisplacedBackendKey(t *testing.T) {
	err := validateLogRetentionMap(retentionMap{"workload": retentionMap{"log_retention_days": 90}})
	requireRetentionDiagnostic(t, err, "workload.log_retention_days", "workload.backend_log_retention_days")
}

// REQ-3
func TestLogRetentionRefusedBeforePreprocess(t *testing.T) {
	m, path := retentionInput("env", 2)
	requireRetentionDiagnostic(t, validateConfigBeforePreprocess("dev", m), path, retentionAllowedText)
}

func retentionRenderFixture(t *testing.T, global, overrides bool) retentionMap {
	t.Helper()
	// Keep the base workload's required fields and use enabled sibling instances.
	m := autoDeployOverlay(t, false)
	m["env"] = "dev"
	m["project"] = "acme"
	m["is_prod"] = false
	if global {
		m["log_retention_days"] = 90
	}
	if overrides {
		m["workload"].(map[interface{}]interface{})["backend_log_retention_days"] = 365
	}
	for _, s := range []struct {
		key, first, second string
		days               int
	}{{"services", "api", "web", 30}, {"scheduled_tasks", "cleanup", "archive", 14}, {"event_processor_tasks", "ingest", "notify", 180}} {
		var items []interface{}
		for i, name := range []string{s.first, s.second} {
			item := map[interface{}]interface{}{"name": name, "enabled": true, "ecr_config": map[interface{}]interface{}{"mode": "create_ecr"}}
			switch s.key {
			case "services":
				item["container_port"] = 3000
				item["host_port"] = 3000
			case "scheduled_tasks":
				item["schedule"] = "rate(1 day)"
			default:
				item["rules"] = []interface{}{map[interface{}]interface{}{"name": name, "sources": []interface{}{"acme.orders"}, "detail_types": []interface{}{"OrderPlaced"}}}
			}
			if overrides && i == 0 {
				item["log_retention_days"] = s.days
			}
			items = append(items, item)
		}
		m[s.key] = items
	}
	m["github_runners"] = map[interface{}]interface{}{"enabled": true, "token_secret": "acme/dev/github", "runners": []interface{}{map[interface{}]interface{}{"name": "default", "repository": "acme/example"}}}
	return m
}

func retentionModule(t *testing.T, rendered, name string) string {
	t.Helper()
	match := regexp.MustCompile(`(?ms)^module "` + regexp.QuoteMeta(name) + `"\s*\{(.*?)^\}`).FindStringSubmatch(rendered)
	if match == nil {
		t.Fatalf("missing module %q", name)
	}
	return match[1]
}

// Zero is not a valid configured period; it denotes an absent argument here.
func checkRetentionArg(t *testing.T, block, key string, days int) {
	t.Helper()
	args := regexp.MustCompile(`(?m)^[\t ]*`+key+`[\t ]*=[\t ]*([^\n]+)$`).FindAllStringSubmatch(block, -1)
	if days == 0 && len(args) == 0 {
		return
	}
	if days == 0 || len(args) != 1 || strings.TrimSpace(args[0][1]) != strconv.Itoa(days) {
		t.Errorf("%s: expected days=%d (0 means absent), got %v", key, days, args)
	}
}

// REQ-4
func TestLogRetentionRendersScopedInputs(t *testing.T) {
	for _, c := range []struct {
		name              string
		global, overrides bool
	}{{"absent", false, false}, {"env", true, false}, {"overrides", false, true}, {"both", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			rendered := renderMainHBS(t, retentionRenderFixture(t, c.global, c.overrides))
			if !c.global && !c.overrides && strings.Contains(rendered, "log_retention_days") {
				t.Error("an absent retention key was rendered")
			}
			env, backend := 0, 0
			if c.global {
				env = 90
			}
			if c.overrides {
				backend = 365
			}
			w := retentionModule(t, rendered, "workloads")
			checkRetentionArg(t, w, "log_retention_days", env)
			checkRetentionArg(t, w, "backend_log_retention_days", backend)
			checkRetentionArg(t, retentionModule(t, rendered, "github_runners"), "log_retention_days", env)
			for _, task := range []struct {
				mod string
				own int
			}{{"schedule_task_cleanup", 14}, {"schedule_task_archive", 0}, {"event_bus_task_ingest", 180}, {"event_bus_task_notify", 0}} {
				b := retentionModule(t, rendered, task.mod)
				checkRetentionArg(t, b, "log_retention_days", env)
				want := env
				if c.overrides && task.own != 0 {
					want = task.own
				}
				checkRetentionArg(t, b, "task_log_retention_days", want)
			}
			line := regexp.MustCompile(`(?m)^[\t ]*services[\t ]*=[\t ]*(\[.*\])[\t ]*$`).FindStringSubmatch(w)
			if line == nil {
				t.Fatal("missing services array")
			}
			var services []struct {
				Name string `json:"name"`
				Days *int   `json:"log_retention_days"`
			}
			if err := json.Unmarshal([]byte(line[1]), &services); err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, s := range services {
				seen[s.Name] = true
				if c.overrides && s.Name == "api" {
					if s.Days == nil || *s.Days != 30 {
						t.Error("api must render a numeric 30-day override")
					}
				} else if s.Days != nil {
					t.Errorf("unexpected override on %s: %d", s.Name, *s.Days)
				}
			}
			if !seen["api"] || !seen["web"] {
				t.Fatal("missing named service")
			}
		})
	}
}

// REQ-5
func TestLogRetentionSurvivesModelRoundTrip(t *testing.T) {
	for _, present := range []bool{true, false} {
		t.Run(fmt.Sprintf("present_%t", present), func(t *testing.T) {
			m := retentionMap{"env": "dev", "workload": retentionMap{}, "project": "acme"}
			if present {
				m["log_retention_days"] = 90
				m["workload"].(retentionMap)["backend_log_retention_days"] = 365
			}
			scopes := map[string]int{"services": 30, "scheduled_tasks": 14, "event_processor_tasks": 180}
			for key, n := range scopes {
				item := retentionMap{"name": "api"}
				if present {
					item["log_retention_days"] = n
				}
				m[key] = []interface{}{item}
			}
			in, err := yaml.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			var model Env
			if err := yaml.Unmarshal(in, &model); err != nil {
				t.Fatal(err)
			}
			out, err := yaml.Marshal(model)
			if err != nil {
				t.Fatal(err)
			}
			if !present {
				if strings.Contains(string(out), "log_retention_days:") {
					t.Error("saving added an absent retention key")
				}
				return
			}
			var doc map[interface{}]interface{}
			if err := yaml.Unmarshal(out, &doc); err != nil {
				t.Fatal(err)
			}
			if doc["log_retention_days"] != 90 {
				t.Error("lost environment retention")
			}
			w, _ := doc["workload"].(map[interface{}]interface{})
			if w["backend_log_retention_days"] != 365 {
				t.Error("lost backend retention")
			}
			for key, n := range scopes {
				list, _ := doc[key].([]interface{})
				if len(list) != 1 {
					t.Errorf("lost %s entry", key)
					continue
				}
				item, _ := list[0].(map[interface{}]interface{})
				if item["log_retention_days"] != n {
					t.Errorf("%s: got %v, want %d", key, item["log_retention_days"], n)
				}
			}
		})
	}
}
