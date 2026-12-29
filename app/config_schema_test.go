package main

import (
	"context"
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestEverySettingHasAGroupAndADescription(t *testing.T) {
	env := reflect.TypeOf(Env{})
	offered := map[string]bool{}
	for _, g := range configGroups {
		for _, key := range g.Keys {
			if offered[key] {
				t.Errorf("%s is in two groups", key)
			}
			offered[key] = true
			if _, ok := fieldByYAMLName(env, key); !ok {
				t.Errorf("the group %s offers %s, which Env does not have", g.Name, key)
			}
		}
	}
	known := map[string]bool{}
	var refused []string
	walkConfigFields(env, func(path string, f reflect.StructField) {
		known[path] = true
		rule := configFieldRules[path]
		if !strings.ContainsAny(path, ".[") && offered[path] == (rule.Refused != "") {
			t.Errorf("%s must be in a group of configGroups or refused with a reason, not both", path)
		}
		if rule.Refused != "" {
			refused = append(refused, path)
		}
		// A block or a list of entries is described by the settings in it.
		_, isBlock := configStruct(f.Type)
		below := slices.ContainsFunc(refused, func(r string) bool { return strings.HasPrefix(path, r) })
		if !isBlock && !isStructList(f.Type) && !below && strings.TrimSpace(rule.Description) == "" {
			t.Errorf("%s has no description in configFieldRules", path)
		}
	})
	for path := range configFieldRules {
		if !known[path] {
			t.Errorf("configFieldRules describes %s, which no struct has", path)
		}
	}
}

// Names below which a value is probably secret, and the settings that only
// sound like it.
var (
	secretSounding = regexp.MustCompile(`secret|token|password|passphrase|credential|webhook|headers|user_data|env_var|environment_var|api_key|private_key`)
	notSecret      = map[string]string{
		"vaults[].secrets":                                             "names",
		"workload.backend_neon.password_version":                       "a counter",
		"services[].neon.password_version":                             "a counter",
		"buckets[].cors_rules[].allowed_headers":                       "names",
		"buckets[].cors_rules[].expose_headers":                        "names",
		"cloudfront_distributions[].cache_behaviors[].forward_headers": "names",
		"extensions.sns_topics[].webhooks":                             "paths of the backend",
		"github_runners.runners[].secrets[].secrets_manager":           "the name of a secret",
		"pubsub_appsync.api_key_enabled":                               "a switch",
		"github_runners.token_secret":                                  "the name of a secret",
		"github_runners.runners[].secrets":                             "references to secrets",
		"github_runners.runners[].secrets[].name":                      "a name",
		"github_runners.runners[].secrets[].ssm":                       "the name of a parameter",
	}
)

func TestEverySecretSettingHasARule(t *testing.T) {
	known := map[string]bool{}
	walkConfigFields(reflect.TypeOf(Env{}), func(path string, f reflect.StructField) {
		known[path] = true
		for _, r := range configSecretRules {
			if path == r.Path || strings.HasPrefix(path, r.Path+".") || strings.HasPrefix(path, r.Path+"[]") {
				if !configFieldRules[r.Path].Secret {
					t.Errorf("configFieldRules does not mark %s as secret", r.Path)
				}
				return
			}
		}
		name := path[strings.LastIndexByte(path, '.')+1:]
		if secretSounding.MatchString(name) && notSecret[path] == "" {
			t.Errorf("%s sounds secret: add it to configSecretRules, or to notSecret with the reason", path)
		}
	})
	for _, r := range configSecretRules {
		if !known[r.Path] {
			t.Errorf("configSecretRules names %s, which no struct has", r.Path)
		}
	}
	for path := range notSecret {
		if !known[path] {
			t.Errorf("notSecret names %s, which no struct has", path)
		}
	}
}

// A client can load all definitions into the model's context.
func TestToolDefinitionsStaySmall(t *testing.T) {
	const maxTool, maxAll = 16 << 10, 90 << 10
	server, err := (&mcpServer{root: t.TempDir()}).protocolServer()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	here, there := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, there, nil); err != nil {
		t.Fatal(err)
	}
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, here, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	list, err := client.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, tool := range list.Tools {
		text, err := marshalSchema(tool)
		if err != nil || !json.Valid(text) {
			t.Fatal(err)
		}
		total += len(text)
		if len(text) > maxTool {
			t.Errorf("the definition of %s has %d bytes, more than %d", tool.Name, len(text), maxTool)
		}
	}
	if len(list.Tools) < len(configGroups) || total > maxAll {
		t.Errorf("%d definitions have %d bytes, the limit is %d", len(list.Tools), total, maxAll)
	}
}
