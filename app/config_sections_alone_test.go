package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v2"
)

// minimalEnvYAML is an environment with nothing turned on.
const minimalEnvYAML = `schema_version: %d
project: example
env: dev
region: us-east-1
account_id: "000000000000"
state_bucket: example-state
state_file: state.tfstate
`

// furnishedEnvYAML has what other settings refer to.
const furnishedEnvYAML = minimalEnvYAML + `egress_strategy: nat_gateway
domain:
  enabled: true
  domain_name: example.com
efs:
- name: example
vaults:
- name: example
  secrets: [example]
kms_keys:
- name: example
event_bus:
  enabled: true
extensions:
  sns_topics:
  - name: example
`

// settingCompanions are the settings a block needs beside the keys its schema
// requires, so that the settings below it can be tried.
var settingCompanions = map[string]map[string]interface{}{
	"neon": {
		"mode":      "create",
		"project":   map[string]interface{}{"name": "example", "org_id": "org-example-000", "region_id": "aws-us-east-1"},
		"databases": []interface{}{map[string]interface{}{"name": "example"}},
	},
	"amplify_apps[]": {"branches": []interface{}{map[string]interface{}{"name": "main"}}},
	"cloudfront_distributions[]": {"origins": []interface{}{
		map[string]interface{}{"name": "example", "type": "custom", "domain_name": "www.example.com"},
	}},
	"cloudfront_distributions[].origins[]":          {"bucket_name": "example"},
	"cloudfront_distributions[].logging":            {"bucket_name": "example"},
	"cloudfront_distributions[].additional_zones[]": {"zone_id": "Z000"},
	"domain.additional_domains[]":                   {"zone_id": "Z000"},
	"workload.backend_health_check":                 {"command": "true"},
	"workload.efs[]":                                {"mount_point": "/example"},
	"workload.events.subscribes[]":                  {"detail_type": "example.created"},
	"services[].events.subscribes[]":                {"detail_type": "example.created"},
	"workload.events.produces[]":                    {"any": true},
	"services[].events.produces[]":                  {"any": true},
	"scheduled_tasks[].events.produces[]":           {"any": true},
	"event_processor_tasks[].events.produces[]":     {"any": true},
	"pubsub_appsync":                                {"jwks_uri": "https://example.com/jwks", "jwt_audience": "example"},
	"github_runners": {"token_secret": "example", "runners": []interface{}{
		map[string]interface{}{"name": "example", "repository": "example/app"},
	}},
	"github_runners.runners[]": {"repository": "example/app"},
}

// lonelySetting is one setting of the schema, and the change that sets it with
// only the keys the schema requires around it.
type lonelySetting struct {
	path    string
	section string
	group   configGroup
	set     map[string]interface{}
}

// settingWalk goes through the schema. A new section or setting is found by
// itself.
type settingWalk struct {
	companions bool
	leaves     bool
	add        func(path string, set map[string]interface{})
}

func lonelySettings(t *testing.T, companions, leaves bool) []lonelySetting {
	t.Helper()
	var out []lonelySetting
	for _, g := range configGroups {
		node, err := configGroupNode(g.Name)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range node.Properties {
			w := settingWalk{companions: companions, leaves: leaves, add: func(path string, set map[string]interface{}) {
				out = append(out, lonelySetting{path: path, section: p.Name, group: g.Name, set: set})
			}}
			w.walk(p.Name, p.Schema, func(v interface{}) map[string]interface{} { return map[string]interface{}{p.Name: v} })
		}
	}
	return out
}

func (w settingWalk) walk(path string, n *schemaNode, wrap func(interface{}) map[string]interface{}) {
	switch {
	case n.Type == "object" && len(n.Properties) > 0:
		w.add(path, wrap(w.block(path, n)))
		for _, p := range n.Properties {
			w.walk(path+"."+p.Name, p.Schema, func(v interface{}) map[string]interface{} {
				block := w.block(path, n)
				block[p.Name] = v
				return wrap(block)
			})
		}
	case n.Type == "array" && len(n.Items.Properties) > 0:
		w.walk(path+"[]", n.Items, func(v interface{}) map[string]interface{} { return wrap([]interface{}{v}) })
	case !w.leaves:
	case n.Type == "boolean":
		w.add(path+"=true", wrap(true))
	default:
		for _, v := range n.Enum {
			w.add(fmt.Sprintf("%s=%v", path, v), wrap(v))
		}
	}
}

// block is an object with enabled: true and the keys a new one must have.
func (w settingWalk) block(path string, n *schemaNode) map[string]interface{} {
	block := map[string]interface{}{}
	for _, p := range n.Properties {
		at := path + "." + p.Name
		switch {
		case p.Name == "enabled":
			block["enabled"] = true
		case !configFieldRules[at].RequiredNew && !slices.Contains(n.Required, p.Name):
		case p.Schema.Type == "array" && len(p.Schema.Items.Properties) > 0:
			block[p.Name] = []interface{}{w.block(at+"[]", p.Schema.Items)}
		default:
			block[p.Name] = sampleSetting(p.Schema)
		}
	}
	if w.companions {
		for key, value := range settingCompanions[path] {
			block[key] = value
		}
	}
	return block
}

func sampleSetting(n *schemaNode) interface{} {
	switch {
	case len(n.AnyOf) > 0:
		return "true"
	case len(n.Enum) > 0:
		return n.Enum[0]
	case n.Type == "boolean":
		return true
	case n.Type == "integer" || n.Type == "number":
		if n.Minimum != nil {
			return *n.Minimum
		}
		return 1
	case n.Type == "array":
		return []interface{}{sampleSetting(n.Items)}
	case n.Type == "object":
		return map[string]interface{}{"EXAMPLE": "value"}
	}
	for _, s := range []string{"example", "example/app", "EXAMPLE", "000000000000", "256"} {
		if n.Pattern == "" || regexp.MustCompile(n.Pattern).MatchString(s) {
			return s
		}
	}
	return "example"
}

// sectionsProject is a project directory with the template and an environment
// dev, and the working directory of the test.
func sectionsProject(t *testing.T) {
	t.Helper()
	template, err := os.ReadFile(filepath.Join("..", "env", "main.hbs"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, dir := range []string{filepath.Join("infrastructure", "env"), filepath.Join("env", "dev")} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "infrastructure", "env", "main.hbs"), template, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
}

func writeDevYAML(t *testing.T, text string) {
	t.Helper()
	if err := os.WriteFile("dev.yaml", []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// generateDev is `meroku generate dev`, and the main.tf it writes.
func generateDev(t *testing.T) (string, error) {
	t.Helper()
	path := filepath.Join("env", "dev", "main.tf")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var err error
	captureOutput(t, func() { err = applyTemplate("dev") })
	if err != nil {
		return "", err
	}
	mainTF, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(mainTF), nil
}

// Every feature turned on alone, with nothing else set, gives Terraform that is
// valid or is refused with a message that names the setting.
func TestEveryBlockAloneRendersOrIsRefused(t *testing.T) {
	checker := newTerraformChecker(t)
	sectionsProject(t)
	base := fmt.Sprintf(minimalEnvYAML, CurrentSchemaVersion)
	checkLonelySettings(t, checker, lonelySettings(t, false, false), func(s lonelySetting) (string, error) {
		writeDevYAML(t, base)
		_, err := applyConfigChange(context.Background(), ".", configChange{Env: "dev", Group: s.group, Set: s.set})
		if err != nil {
			return "", err
		}
		mainTF, err := generateDev(t)
		if err != nil {
			t.Errorf("%s: saved, but generate refuses it:\n%v", s.path, err)
		}
		return mainTF, nil
	})
}

// Every switch and every choice, in an environment that has what it needs. It
// reaches what lies below a block that is refused when it is alone.
func TestEverySwitchRendersOrIsRefused(t *testing.T) {
	checker := newTerraformChecker(t)
	sectionsProject(t)
	base := fmt.Sprintf(furnishedEnvYAML, CurrentSchemaVersion)
	checkLonelySettings(t, checker, lonelySettings(t, true, true), func(s lonelySetting) (string, error) {
		var config map[string]interface{}
		if err := yaml.Unmarshal([]byte(base), &config); err != nil {
			t.Fatal(err)
		}
		data, err := yaml.Marshal(mergedSettings(config, s.set))
		if err != nil {
			t.Fatal(err)
		}
		writeDevYAML(t, string(data))
		return generateDev(t)
	})
}

func checkLonelySettings(t *testing.T, checker *terraformChecker, settings []lonelySetting, render func(lonelySetting) (string, error)) {
	t.Helper()
	rendered := 0
	for _, s := range settings {
		mainTF, err := render(s)
		if err != nil {
			if text := err.Error(); !strings.Contains(text, s.section) || strings.Contains(text, "not valid Terraform") {
				t.Errorf("%s: the refusal does not name the setting:\n%v", s.path, err)
			}
			continue
		}
		rendered++
		if problems := checker.problems(t, mainTF); len(problems) > 0 {
			t.Errorf("%s:\n%s", s.path, strings.Join(problems, "\n"))
		}
	}
	t.Logf("%d settings, %d rendered", len(settings), rendered)
	if rendered < len(settings)/2 {
		t.Errorf("only %d of %d settings were rendered", rendered, len(settings))
	}
}

// mergedSettings puts set into config. A list replaces the one that is there.
func mergedSettings(config, set map[string]interface{}) map[string]interface{} {
	for key, value := range set {
		block, isBlock := value.(map[string]interface{})
		old, wasBlock := computeNodeMap(config[key])
		if isBlock && wasBlock {
			value = mergedSettings(old, block)
		}
		config[key] = value
	}
	return config
}

// moduleArgument is what main.tf gives a module for one variable, or "" when it
// leaves the module's default.
func moduleArgument(mainTF, module, name string) string {
	_, block, _ := strings.Cut(mainTF, "module \""+module+"\" {")
	block, _, _ = strings.Cut(block, "\n}")
	found := regexp.MustCompile(`(?m)^\s*` + name + `\s*=[ \t]*(.*)$`).FindStringSubmatch(block)
	if found == nil {
		return ""
	}
	return found[1]
}

func TestMissingPostgresSettingsRenderDefaults(t *testing.T) {
	standard := map[string]string{
		"db_name": `""`, "username": `""`, "engine_version": `""`,
		"public_access": "false", "iam_database_authentication_enabled": "false",
		"instance_class": `"db.t4g.micro"`, "allocated_storage": "20", "storage_type": `"gp3"`,
		"multi_az": "false", "storage_encrypted": "true", "deletion_protection": "false", "skip_final_snapshot": "true",
		"aurora": "",
	}
	with := func(changed map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range standard {
			out[k] = v
		}
		for k, v := range changed {
			out[k] = v
		}
		return out
	}
	tests := []struct {
		name string
		set  map[string]interface{}
		want map[string]string
		warn bool
	}{
		{"standard, nothing else set", map[string]interface{}{}, standard, false},
		{"standard, false and 0", map[string]interface{}{
			"public_access": false, "iam_database_authentication_enabled": false, "multi_az": false,
			"storage_encrypted": false, "deletion_protection": false, "skip_final_snapshot": false,
		}, with(map[string]string{"storage_encrypted": "false", "skip_final_snapshot": "false"}), true},
		{"standard, true and names", map[string]interface{}{
			"dbname": "orders", "username": "owner", "engine_version": "17",
			"public_access": true, "iam_database_authentication_enabled": true, "multi_az": true,
			"storage_encrypted": true, "deletion_protection": true, "skip_final_snapshot": true,
		}, with(map[string]string{
			"db_name": `"orders"`, "username": `"owner"`, "engine_version": `"17"`,
			"public_access": "true", "iam_database_authentication_enabled": "true", "multi_az": "true", "deletion_protection": "true",
		}), false},
		{"aurora, nothing else set", map[string]interface{}{"aurora": true}, map[string]string{
			"aurora": "true", "public_access": "false", "iam_database_authentication_enabled": "false",
			"engine_version": `""`, "min_capacity": "", "max_capacity": "", "storage_encrypted": "",
		}, false},
		{"aurora, false and 0", map[string]interface{}{
			"aurora": true, "public_access": false, "min_capacity": 0, "max_capacity": 2, "storage_encrypted": false,
		}, map[string]string{
			"aurora": "true", "public_access": "false", "min_capacity": "0", "max_capacity": "2", "storage_encrypted": "",
		}, false},
	}

	checker := newTerraformChecker(t)
	sectionsProject(t)
	base := fmt.Sprintf(minimalEnvYAML, CurrentSchemaVersion)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set := map[string]interface{}{"enabled": true}
			for k, v := range tt.set {
				set[k] = v
			}
			writeDevYAML(t, base)
			result, err := applyConfigChange(context.Background(), ".", configChange{
				Env: "dev", Group: groupDatabase, Set: map[string]interface{}{"postgres": set},
			})
			if err != nil {
				t.Fatal(err)
			}
			mainTF, err := generateDev(t)
			if err != nil {
				t.Fatal(err)
			}
			for name, want := range tt.want {
				if got := moduleArgument(mainTF, "postgres", name); got != want {
					t.Errorf("%s = %s, want %s", name, got, want)
				}
			}
			if problems := checker.problems(t, mainTF); len(problems) > 0 {
				t.Error(strings.Join(problems, "\n"))
			}
			warned := slices.ContainsFunc(result.Warnings, func(w ConfigWarning) bool { return w.Code == warnCodePostgresStorageNotEncrypted })
			if warned != tt.warn {
				t.Errorf("storage encryption warning = %v, want %v", warned, tt.warn)
			}
		})
	}
}

// Writing down the default of a setting that was missing changes nothing in
// AWS, so no replacement is reported. The other value does.
func TestReplacementsKnowTheDefaultsOfTheTemplate(t *testing.T) {
	sectionsProject(t)
	base := strings.Replace(fmt.Sprintf(minimalEnvYAML, CurrentSchemaVersion), "project: example", "project: my-shop", 1) +
		"postgres:\n  enabled: true\ndomain:\n  enabled: true\n  domain_name: example.com\n"
	tests := []struct {
		path  string
		group configGroup
		value interface{}
		want  bool
	}{
		{"postgres.storage_encrypted", groupDatabase, true, false},
		{"postgres.storage_encrypted", groupDatabase, false, true},
		{"postgres.dbname", groupDatabase, "my_shop", false},
		{"postgres.dbname", groupDatabase, "shop", true},
		{"domain.create_domain_zone", groupNetwork, true, false},
		{"domain.create_domain_zone", groupNetwork, false, true},
		{"ecr_strategy", groupEnvironment, "local", false},
		{"ecr_strategy", groupEnvironment, "cross_account", true},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s=%v", tt.path, tt.value), func(t *testing.T) {
			set := map[string]interface{}{tt.path: tt.value}
			if block, key, nested := strings.Cut(tt.path, "."); nested {
				set = map[string]interface{}{block: map[string]interface{}{key: tt.value}}
			}
			writeDevYAML(t, base)
			result, err := applyConfigChange(context.Background(), ".", configChange{Env: "dev", Group: tt.group, Set: set, DryRun: true})
			if err != nil {
				t.Fatal(err)
			}
			got := slices.ContainsFunc(result.Replacements, func(n replacementNote) bool { return n.Path == tt.path })
			if got != tt.want {
				t.Errorf("replacement reported = %v, want %v: %+v", got, tt.want, result.Replacements)
			}
		})
	}
}

func TestMissingSettingsWithADefault(t *testing.T) {
	checker := newTerraformChecker(t)
	sectionsProject(t)
	writeDevYAML(t, fmt.Sprintf(minimalEnvYAML, CurrentSchemaVersion)+`domain:
  enabled: true
  domain_name: example.com
extensions:
  sns_topics:
  - name: orders
    fifo: true
cloudfront_distributions:
- name: web
  enabled: true
  origins:
  - name: files
    type: s3
    create_bucket: true
`)
	mainTF, err := generateDev(t)
	if err != nil {
		t.Fatal(err)
	}
	if problems := checker.problems(t, mainTF); len(problems) > 0 {
		t.Error(strings.Join(problems, "\n"))
	}
	if got := moduleArgument(mainTF, "domain", "create_domain_zone"); got != "true" {
		t.Errorf("create_domain_zone = %s", got)
	}
	if got := moduleArgument(mainTF, "workloads", "ecr_strategy"); got != `"local"` {
		t.Errorf("ecr_strategy = %s", got)
	}
	for _, want := range []string{
		"content_based_deduplication = false",
		`resource "aws_s3_bucket" "cloudfront_web_files" {`,
		`bucket = "example-dev-cf-web-files"`,
	} {
		if !strings.Contains(mainTF, want) {
			t.Errorf("main.tf has no %s", want)
		}
	}

	e, err := loadEnv("dev")
	if err != nil {
		t.Fatal(err)
	}
	if !e.Domain.CreateDomainZone {
		t.Error("the DNS check reads a missing create_domain_zone as false")
	}
}

// Each refusal names the setting that is missing, in config_set and in generate.
func TestMissingSettingIsNamed(t *testing.T) {
	tests := []struct {
		yaml string
		want string
	}{
		{"domain: {enabled: true}", "domain.domain_name is missing"},
		{"domain: {enabled: true, domain_name: example.com, root_zone_id: Z000}", "domain.root_account_id is missing"},
		{"domain: {enabled: true, domain_name: example.com, additional_domains: [{domain: example.org}]}", "domain.additional_domains[0].zone_id is missing"},
		{"ses: {enabled: true}", "ses.domains is missing"},
		{"ses: {enabled: true, domains: [{enable_dkim: true}]}", "ses.domains[0].domain is missing"},
		{"cognito: {enabled: true, enable_user_pool_domain: true}", "cognito.user_pool_domain_prefix is missing"},
		{"cognito: {enabled: true, enable_dashboard_client: true}", "cognito.dashboard_callback_urls is missing"},
		{"extensions: {sqs_queues: [{name: work, sns_subscriptions: [orders]}]}", `extensions.sqs_queues[0].sns_subscriptions names "orders"`},
		{"workload: {efs: [{name: files, mount_point: /files}]}", `workload.efs[0].name is "files"`},
		{"efs: [{name: files}]\nworkload: {efs: [{name: files}]}", "workload.efs[0].mount_point is missing"},
		{"scheduled_tasks: [{name: report}]", "scheduled_tasks[0].schedule is missing"},
		{"amplify_apps: [{name: web, github_repository: https://github.com/example/web}]", "amplify_apps[0].branches is missing"},
		{"cloudfront_distributions: [{name: web, enabled: true}]", "cloudfront_distributions[0].origins is missing"},
		{"cloudfront_distributions: [{name: web, enabled: true, origins: [{name: a, type: s3}]}]", "origins[0].bucket_name is missing"},
		{"cloudfront_distributions: [{name: web, enabled: true, origins: [{name: a, type: alb}]}]", "origins[0].domain_name is missing"},
		{"cloudfront_distributions: [{name: web, enabled: true, origins: [{name: a, type: custom}]}]", "origins[0].domain_name is missing"},
		{"cloudfront_distributions: [{name: web, enabled: true, origins: [{name: a, type: amplify, amplify_app_name: site}]}]", `origins[0].amplify_app_name is "site"`},
		{"cloudfront_distributions: [{name: web, enabled: true, domain_aliases: [www.example.com], origins: [{name: a, type: custom, domain_name: example.org}]}]", "domain_aliases needs domain.enabled"},
		{"cloudfront_distributions: [{name: web, enabled: true, logging: {enabled: true}, origins: [{name: a, type: custom, domain_name: example.org}]}]", "logging.bucket_name is missing"},
		{"cloudfront_distributions: [{name: web, enabled: true, cache_behaviors: [{path_pattern: /b, origin_name: b}], origins: [{name: a, type: custom, domain_name: example.org}]}]", `cache_behaviors[0].origin_name is "b"`},
		{"domain: {enabled: true, domain_name: example.com}\ncloudfront_distributions: [{name: web, enabled: true, domain_aliases: [www.example.net], additional_zones: [{domain: example.net}], origins: [{name: a, type: custom, domain_name: example.org}]}]", "additional_zones[0].zone_id is missing"},
		// What is switched off is not refused.
		{"domain: {enabled: false}\nses: {enabled: false}\ncognito: {enable_dashboard_client: true}", ""},
		{"scheduled_tasks: [{name: report, enabled: false}]\ncloudfront_distributions: [{name: web, enabled: false}]", ""},
	}
	sectionsProject(t)
	for _, tt := range tests {
		t.Run(tt.yaml, func(t *testing.T) {
			writeDevYAML(t, fmt.Sprintf(minimalEnvYAML, CurrentSchemaVersion)+tt.yaml+"\n")
			_, generated := generateDev(t)
			_, changed := applyConfigChange(context.Background(), ".", configChange{
				Env: "dev", Group: groupEnvironment, Set: map[string]interface{}{"aws_profile": "example"},
			})
			for by, err := range map[string]error{"generate": generated, "config_set": changed} {
				switch {
				case tt.want == "" && err != nil:
					t.Errorf("%s refuses it: %v", by, err)
				case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
					t.Errorf("%s: want a refusal with %q, got %v", by, tt.want, err)
				}
			}
		})
	}
}
