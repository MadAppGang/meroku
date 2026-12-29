package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Settings that Terraform accepts are not refused, however unusual they are.
func TestDependentSettingsThatDeploy(t *testing.T) {
	const origins = "origins: [{name: a, type: custom, domain_name: example.org}]"
	tests := map[string]struct {
		yaml string
		// file is a Terraform file with the text beside it.
		file, text string
	}{
		"a zone nothing reads": {
			yaml: "cloudfront_distributions: [{name: web, enabled: true, additional_zones: [{domain: example.net}], " + origins + "}]"},
		"a zone no alias is in": {
			yaml: "domain: {enabled: true, domain_name: example.com}\ncloudfront_distributions: [{name: web, enabled: true, domain_aliases: [www.example.com], additional_zones: [{domain: example.net}], " + origins + "}]"},
		"a topic of custom Terraform": {
			yaml: "extensions: {sqs_queues: [{name: work, sns_subscriptions: [orders]}]}",
			file: "custom/terraform/_shared/topics.tf", text: "resource \"aws_sns_topic\" \"ext_orders\" {\n  name = \"orders\"\n}\n"},
		"a topic beside main.tf": {
			yaml: "extensions: {sqs_queues: [{name: work, sns_subscriptions: [orders]}]}",
			file: "env/dev/topics.tf", text: "resource \"aws_sns_topic\" \"ext_orders\" {\n  name = \"orders\"\n}\n"},
		"a topic beside main.tf in JSON": {
			yaml: "extensions: {sqs_queues: [{name: work, sns_subscriptions: [orders]}]}",
			file: "env/dev/topics.tf.json", text: `{"resource": {"aws_sns_topic": {"ext_orders": {"name": "orders"}}}}`},
		"a domain module of custom Terraform": {
			yaml: "cloudfront_distributions: [{name: web, enabled: true, domain_aliases: [www.example.com], " + origins + "}]",
			file: "custom/terraform/dev/domain.tf", text: "module \"domain\" {\n  source = \"./zone\"\n}\n"},
		"names that are numbers": {
			yaml: "extensions: {sns_topics: [{name: \"123\"}], sqs_queues: [{name: work, sns_subscriptions: [123]}]}\n" +
				"cloudfront_distributions: [{name: web, enabled: true, cache_behaviors: [{path_pattern: /b, origin_name: 123}], origins: [{name: \"123\", type: custom, domain_name: example.org}]}]"},
		"a certificate turned off in quotes": {
			yaml: "domain: {enabled: true, domain_name: example.com, additional_domains: [{domain: example.org, create_certificate: \"false\"}]}"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			sectionsProject(t)
			writeDevYAML(t, fmt.Sprintf(minimalEnvYAML, CurrentSchemaVersion)+tt.yaml+"\n")
			if tt.file != "" {
				if err := os.MkdirAll(filepath.Dir(tt.file), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(tt.file, []byte(tt.text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := generateDev(t); err != nil {
				t.Error(err)
			}
		})
	}
}

// A zone without its id is refused when a record goes into it. A topic that only
// an older main.tf declares is not there, and neither is one in a JSON file of
// custom/terraform, which generate does not read.
func TestDependentSettingsThatCannotDeploy(t *testing.T) {
	const web = "cloudfront_distributions: [{name: web, enabled: true, domain_aliases: [www.example.net], additional_zones: [{domain: example.net}], " +
		"origins: [{name: a, type: custom, domain_name: example.org}]}]"
	sectionsProject(t)
	for yaml, want := range map[string]string{
		"domain: {enabled: true, domain_name: example.com}\n" + web:        "additional_zones[0].zone_id is missing",
		"extensions: {sqs_queues: [{name: work, sns_subscriptions: [5]}]}": `names "5", which is not in extensions.sns_topics`,
	} {
		writeDevYAML(t, fmt.Sprintf(minimalEnvYAML, CurrentSchemaVersion)+yaml+"\n")
		if err := os.WriteFile("env/dev/main.tf", []byte("resource \"aws_sns_topic\" \"ext_5\" {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll("custom/terraform/dev", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("custom/terraform/dev/topics.tf.json", []byte(`{"resource": {"aws_sns_topic": {"ext_5": {}}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		envMap, err := loadEnvToMap("dev.yaml")
		if err != nil {
			t.Fatal(err)
		}
		if err := validateConfigBeforePreprocess("dev", envMap); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want a refusal with %q, got %v", yaml, want, err)
		}
	}
}
