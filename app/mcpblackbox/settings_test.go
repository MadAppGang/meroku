package mcpblackbox

import (
	"strings"
	"testing"
)

// REQ-3: each group accepts a valid change and refuses each kind of bad input atomically.
func TestEachSettingsGroupSavesValidValuesAndRefusesBadOnes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		group                                 string
		field                                 []string
		input                                 func(any) Args
		good, wireGood, wrongType, disallowed any
	}{
		{"environment", []string{"log_retention_days"}, func(v any) Args {
			return Args{"log_retention_days": v}
		}, 14, float64(14), "14", 2},
		{"network", []string{"egress_strategy"}, func(v any) Args {
			return Args{"egress_strategy": v}
		}, "nat_gateway", "nat_gateway", false, "satellite"},
		{"backend", []string{"workload", "backend_image_port"}, func(v any) Args {
			return Args{"workload": Args{"backend_image_port": v}}
		}, 9090, float64(9090), "9090", 65536},
		{"services", []string{"services", "api", "memory"}, func(v any) Args {
			return Args{"services": []Args{{"name": "api", "cpu": 256, "memory": v, "container_port": 8080, "host_port": 8080}}}
		}, 1024, float64(1024), "1024", 0},
		{"scheduled_tasks", []string{"scheduled_tasks", "cleanup", "max_retry_attempts"}, func(v any) Args {
			return Args{"scheduled_tasks": []Args{{"name": "cleanup", "schedule": "rate(1 hour)", "cpu": 256, "memory": 512, "max_retry_attempts": v}}}
		}, 4, float64(4), "4", 186},
		{"event_tasks", []string{"event_processor_tasks", "orders", "log_retention_days"}, func(v any) Args {
			return Args{"event_processor_tasks": []Args{{"name": "orders", "cpu": 256, "memory": 512, "log_retention_days": v,
				"rules": []Args{{"name": "created", "sources": []string{"example.orders"}, "detail_types": []string{"order.created"}}}}}}
		}, 14, float64(14), "14", 2},
		{"database", []string{"postgres", "allocated_storage"}, func(v any) Args {
			return Args{"postgres": Args{"enabled": true, "allocated_storage": v}}
		}, 25, float64(25), "25", 4},
		{"storage", []string{"efs", "uploads", "permissions"}, func(v any) Args {
			return Args{"efs": []Args{{"name": "uploads", "path": "/uploads", "uid": 1000, "gid": 1000, "permissions": v}}}
		}, "0755", "0755", 755, "0999"},
		{"messaging", []string{"event_bus", "type"}, func(v any) Args {
			return Args{"event_bus": Args{"enabled": true, "type": v}}
		}, "classic", "classic", true, "standard"},
		{"web", []string{"cognito", "auto_verified_attributes"}, func(v any) Args {
			return Args{"cognito": Args{"enabled": true, "auto_verified_attributes": v}}
		}, []string{"email"}, []any{"email"}, "email", []string{"username"}},
		{"compute", []string{"compute", "pools", "workers", "capacity_type"}, func(v any) Args {
			return Args{"compute": Args{"pools": []Args{{"name": "workers", "instance_types": []string{"t3.medium"}, "capacity_type": v, "min_size": 0, "max_size": 2}}}}
		}, "on_demand", "on_demand", true, "reserved"},
	}
	for _, tt := range tests {
		t.Run(tt.group, func(t *testing.T) {
			t.Parallel()
			w := seededWorld(t, "dev", false)
			tool := "config_set_" + tt.group
			before := w.Read("dev.yaml")

			for _, bad := range []struct {
				label string
				value any
			}{
				{"wrong type", tt.wrongType}, {"disallowed value", tt.disallowed},
			} {
				args := Args{"env": "dev", "set": tt.input(bad.value)}
				_, refusal := w.Call(tool, args)
				if refusal == nil {
					t.Fatalf("%s accepted %s for %v", tool, bad.label, tt.field)
				}
				if bad.label == "wrong type" {
					equal(t, "wrong-type code", refusal.Code, "invalid_arguments")
				}
				sameYAML(t, w, "dev.yaml", before)
			}

			valid := tt.input(tt.good)
			w.Refused("invalid_arguments", tool, Args{"env": "dev", "set": valid, "unknown_key": true})
			sameYAML(t, w, "dev.yaml", before)
			badSet := tt.input(tt.good)
			badSet["unknown_key"] = true
			if _, refusal := w.Call(tool, Args{"env": "dev", "set": badSet}); refusal == nil {
				t.Fatalf("%s accepted an unknown setting", tool)
			}
			sameYAML(t, w, "dev.yaml", before)

			out := w.OK(tool, Args{"env": "dev", "set": valid})
			equal(t, "written", out["written"], true)
			section := w.OK("config_get", Args{"env": "dev", "sections": []string{tt.field[0]}})
			equal(t, "value from config_get", fieldAt(t, section["config"], tt.field...), tt.wireGood)
			// Normalize numbers to JSON numbers and YAML sequence/map representations
			// to the same shapes as the MCP result.
			config := readYAML(t, w.Read("dev.yaml"))
			disk := decodeObject(t, jsonText(t, config))
			equal(t, "value on disk", fieldAt(t, disk, tt.field...), tt.wireGood)
		})
	}
}

// REQ-3, REQ-4: previews and no-op saves do not write; the real edit changes exactly one scalar.
func TestOnlyTheEditedScalarChangesInLFAndCRLF(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, eol string }{{"LF", "\n"}, {"CRLF", "\r\n"}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := seededWorld(t, "dev", false)
			before := "log_retention_days: 14  # keep this comment\n\n" + fixtureYAML("dev", false)
			before = strings.ReplaceAll(before, "\n", tc.eol)
			w.Write("dev.yaml", before)
			args := Args{"env": "dev", "set": Args{"log_retention_days": 30}, "dry_run": true}
			preview := w.OK("config_set_environment", args)
			equal(t, "dry-run written", preview["written"], false)
			change := entry(t, preview["changes"], "path", "log_retention_days")
			equal(t, "preview before", change["before"], float64(14))
			equal(t, "preview after", change["after"], float64(30))
			sameYAML(t, w, "dev.yaml", before)

			delete(args, "dry_run")
			saved := w.OK("config_set_environment", args)
			equal(t, "written", saved["written"], true)
			want := strings.Replace(before, "log_retention_days: 14", "log_retention_days: 30", 1)
			sameYAML(t, w, "dev.yaml", want)

			noop := w.OK("config_set_environment", args)
			equal(t, "no-op written", noop["written"], false)
			equal(t, "no-op change count", len(array(t, noop["changes"])), 0)
			sameYAML(t, w, "dev.yaml", want)
		})
	}
}

// REQ-3, REQ-5: paths use the new name after a rename; list merge and replacement have different effects.
func TestRenameThenUnsetAndSetPreservesOtherServiceFieldsAndNamesReplacement(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	w.Write("dev.yaml", w.Read("dev.yaml")+`
services:
  - name: api
    cpu: 256
    memory: 512
    desired_count: 2
    container_command:
      - /app/start
      - old-flag
  - name: worker
    cpu: 256
    memory: 512
`)
	out := w.OK("config_set_services", Args{
		"env":    "dev",
		"rename": []Args{{"path": "services[api]", "to": "gateway"}},
		"unset":  []string{"services[gateway].desired_count"},
		"set": Args{"services": []Args{
			{"name": "gateway", "memory": 1024, "container_command": []string{"/app/serve"}},
			{"name": "metrics", "cpu": 256, "memory": 512},
		}},
	})
	equal(t, "written", out["written"], true)
	replaced := entry(t, out["replacements"], "path", "services[gateway]")
	equal(t, "rename effect", replaced["effect"], "replaces")
	nonempty(t, replaced, "loses")
	note := strings.ToLower(nonempty(t, out, "replacements_note"))
	if !strings.Contains(note, "plan") || !strings.Contains(note, "authorit") {
		t.Fatalf("replacement note does not say the plan is authoritative: %q", note)
	}
	disk := readYAML(t, w.Read("dev.yaml"))
	services := array(t, disk["services"])
	names := make([]string, 0, len(services))
	for _, s := range services {
		names = append(names, nonempty(t, object(t, s), "name"))
	}
	equal(t, "order and new list entry", names, []string{"gateway", "worker", "metrics"})
	gateway := entry(t, services, "name", "gateway")
	equal(t, "retained CPU", gateway["cpu"], 256)
	equal(t, "updated memory", gateway["memory"], 1024)
	equal(t, "replaced command list", gateway["container_command"], []any{"/app/serve"})
	if _, present := gateway["desired_count"]; present {
		t.Fatal("unset kept desired_count")
	}
	w.OK("config_set_services", Args{"env": "dev", "unset": []string{"services[worker]"}})
	services = array(t, readYAML(t, w.Read("dev.yaml"))["services"])
	equal(t, "services after unset", len(services), 2)
	equal(t, "first remaining entry", fieldAt(t, services, "gateway", "memory"), 1024)
	entry(t, services, "name", "metrics")
}

// REQ-3: valid types do not bypass the generate rules or permit a partial write.
func TestRejectsIncompatibleSchedulerOptionsWithoutWritingTheRequestedTask(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	before := w.Read("dev.yaml")
	w.Refused("validation_failed", "config_set_scheduled_tasks", Args{"env": "dev", "set": Args{
		"scheduled_tasks": []Args{{"name": "cleanup", "schedule": "rate(1 hour)", "cpu": 256, "memory": 512,
			"dlq": true, "dlq_arn": "arn:aws:sqs:eu-central-1:000000000000:example"}},
	}})
	sameYAML(t, w, "dev.yaml", before)
}
