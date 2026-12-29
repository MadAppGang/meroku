package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"gopkg.in/yaml.v2"
)

func optionalPartsYAML(t *testing.T, source string) map[string]interface{} {
	t.Helper()
	var doc map[string]interface{}
	if err := yaml.Unmarshal([]byte(source), &doc); err != nil {
		t.Fatalf("parse test YAML: %v", err)
	}
	return convertToJSONCompatible(doc).(map[string]interface{})
}

func TestOptionalPartsRenderOnlyExplicitBooleans(t *testing.T) {
	for _, tc := range []struct {
		name            string
		alb             bool
		gateway, deploy string
	}{
		{"both absent", false, "", ""},
		{"remove gateway without ALB", false, "true", "false"},
		{"remove deploy function with ALB", true, "false", "true"},
		{"remove both", true, "true", "true"},
	} {
		t.Run(""+tc.name, func(t *testing.T) {
			workload := albSettingsDoc(t)["workload"].(map[interface{}]interface{})
			delete(workload, "backend_auto_deploy")
			delete(workload, "slack_webhook")
			alb := map[interface{}]interface{}{"enabled": tc.alb}
			overlay := map[string]interface{}{
				"alb": alb, "workload": workload, "domain": map[interface{}]interface{}{"enabled": false},
				"services": []interface{}{}, "scheduled_tasks": []interface{}{}, "extensions": map[interface{}]interface{}{},
				"auto_deploy": false, "ecr_image_events": false,
			}
			if tc.gateway != "" {
				alb["remove_api_gateway"] = tc.gateway == "true"
			}
			if tc.deploy != "" {
				overlay["remove_deploy_function"] = tc.deploy == "true"
			}
			rendered := renderMainHBS(t, overlay)
			module := workloadsModuleBlock(t, rendered)

			for _, arg := range []struct{ key, want string }{
				{"remove_api_gateway", tc.gateway}, {"remove_deploy_function", tc.deploy},
			} {
				if arg.want == "" {
					if albSettingsHasArg(rendered, arg.key) {
						t.Errorf("absent %s must not render anywhere in main.tf", arg.key)
					}
				} else if !albSettingsArg(arg.key, arg.want).MatchString(module) {
					t.Errorf("workloads module must contain %s = %s", arg.key, arg.want)
				}
			}
		})
	}
}

func TestGatewayRemovalRefusesIncompatibleYAML(t *testing.T) {
	const conflicts = `services:
  - {name: legacy-ui, network_access: full_open}
  - {name: public-ui, network_access: public}
  - {name: default-ui}
extensions:
  sns_topics:
    - name: invoices
      webhooks: [{path: /hook}]
domain: {enabled: true, domain_name: example.com, api_domain_prefix: api}
`
	for _, tc := range []struct {
		name, alb, settings string
		want                []string
	}{
		{"full_open with ALB", "true", "services: [{name: legacy-ui, network_access: full_open}]\n", []string{"legacy-ui"}},
		{"full_open without ALB", "false", "services: [{name: legacy-ui, network_access: full_open}]\n", []string{"legacy-ui"}},
		{"explicit public without ALB", "false", "services: [{name: public-ui, network_access: public}]\n", []string{"public-ui"}},
		{"implicit public without ALB", "false", "services: [{name: default-ui}]\n", []string{"default-ui"}},
		{"SNS webhook with ALB", "true", "extensions: {sns_topics: [{name: invoices, webhooks: [{path: /hook}]}]}\n", []string{"invoices"}},
		{"SNS webhook without ALB", "false", "extensions: {sns_topics: [{name: invoices, webhooks: [{path: /hook}]}]}\n", []string{"invoices"}},
		{"API prefix without ALB", "false", "domain: {enabled: true, domain_name: example.com, api_domain_prefix: api}\n", []string{"api_domain_prefix"}},
		{"quoted ALB switch", "'false'", "domain: {enabled: false}\n", []string{"alb.enabled", "without quotes"}},
		{"all conflicts are reported", "false", conflicts, []string{"legacy-ui", "public-ui", "default-ui", "invoices", "api_domain_prefix"}},
	} {
		t.Run(""+tc.name, func(t *testing.T) {
			doc := optionalPartsYAML(t, "alb: {enabled: "+tc.alb+", remove_api_gateway: true}\n"+tc.settings)
			assertOptionalPartsRefusal(t, preprocessEnvMap(doc), "remove_api_gateway", "", tc.want...)
		})
	}
}

func TestGatewayRemovalAllowsCompatibleYAML(t *testing.T) {
	for _, tc := range []struct{ name, yaml string }{
		{"ALB off with private or disabled services and no API prefix", `alb: {enabled: false, remove_api_gateway: true}
domain: {enabled: true, domain_name: example.com}
services:
  - {name: reports, network_access: internal}
  - {name: worker, network_access: none}
  - {name: old-ui, network_access: full_open, enabled: false}
`},
		{"ALB on with a public service and API prefix", `alb: {enabled: true, remove_api_gateway: true}
domain: {enabled: true, domain_name: example.com, api_domain_prefix: api}
services: [{name: public-ui, network_access: public}]
`},
		{"explicit false retains public gateway", `alb: {enabled: false, remove_api_gateway: false}
services: [{name: public-ui, network_access: public}]
`},
	} {
		t.Run(""+tc.name, func(t *testing.T) {
			if err := preprocessEnvMap(optionalPartsYAML(t, tc.yaml)); err != nil {
				t.Fatalf("compatible configuration was refused: %v", err)
			}
		})
	}
}

func TestGatewayWarningExplainsLossOfPublicAddress(t *testing.T) {
	noAddress := regexp.MustCompile(`no (longer has a |longer have a )?public (api )?(address|endpoint|url)|public (api )?(address|endpoint|url).{0,40}(none|not |gone|removed)`)
	priorLoss := regexp.MustCompile(`los(e|es|ing|t)|no longer|remov|gone|stop`)
	for _, tc := range []struct {
		name, yaml string
		count      int
	}{
		{"last public path removed", "alb: {enabled: false, remove_api_gateway: true}", 1},
		{"ALB remains", "alb: {enabled: true, remove_api_gateway: true}", 0},
		{"gateway key absent", "alb: {enabled: false}", 0},
		{"gateway explicitly kept", "alb: {enabled: false, remove_api_gateway: false}", 0},
	} {
		t.Run(""+tc.name, func(t *testing.T) {
			doc := optionalPartsYAML(t, tc.yaml)
			if err := preprocessEnvMap(doc); err != nil {
				t.Fatalf("compatible configuration was refused: %v", err)
			}
			warnings := configWarnings(doc, nil)
			var found []ConfigWarning
			for _, warning := range warnings {
				if warning.Code == "api_no_public_address" {
					found = append(found, warning)
				}
			}
			if len(found) != tc.count || (tc.count == 1 && len(warnings) != 1) {
				t.Fatalf("want %d public address warnings and no extras in the warning fixture; got %#v", tc.count, warnings)
			}
			if tc.count == 1 {
				w := found[0]
				words := strings.ToLower(w.Title + " " + w.Detail)
				if w.Item.Kind != WarningKindEnv || !strings.Contains(words, "meroku") || !noAddress.MatchString(words) ||
					(!strings.Contains(words, "load balancer") && !strings.Contains(words, "alb")) || !priorLoss.MatchString(strings.ToLower(w.Detail)) {
					t.Errorf("expected an environment warning explaining both the missing public address and loss of the previous ALB address; got %#v", w)
				}
			}
		})
	}
}

const optionalPartsWebhook = "https://example.invalid/pretend-hook/private-marker"

const optionalPartsDeployDependencies = `auto_deploy: true
workload: {backend_auto_deploy: true, slack_webhook: ` + optionalPartsWebhook + `}
services: [{name: storefront, auto_deploy: true}]
scheduled_tasks: [{name: housekeeping, schedule: 'rate(1 day)', auto_deploy: true}]
ecr_image_events: true
`

func TestDeployFunctionRemovalRefusesDependenciesWithoutLeakingWebhook(t *testing.T) {
	for _, tc := range []struct {
		name, value, yaml string
		want              []string
	}{
		{"environment auto-deploy", "true", "auto_deploy: true\n", []string{"auto_deploy"}},
		{"backend auto-deploy", "true", "workload: {backend_auto_deploy: true}\n", []string{"backend_auto_deploy"}},
		{"named service auto-deploy", "true", "services: [{name: storefront, auto_deploy: true}]\n", []string{"storefront", "auto_deploy"}},
		{"named task auto-deploy", "true", "scheduled_tasks: [{name: housekeeping, schedule: 'rate(1 day)', auto_deploy: true}]\n", []string{"housekeeping", "auto_deploy"}},
		{"Slack webhook", "true", "workload: {slack_webhook: " + optionalPartsWebhook + "}\n", []string{"slack_webhook"}},
		{"ECR image events", "true", "ecr_image_events: true\n", []string{"ecr_image_events"}},
		{"all dependencies are reported", "true", optionalPartsDeployDependencies, []string{"auto_deploy", "backend_auto_deploy", "storefront", "housekeeping", "slack_webhook", "ecr_image_events"}},
		{"non-boolean value", "'true'", "", nil},
	} {
		t.Run(""+tc.name, func(t *testing.T) {
			doc := optionalPartsYAML(t, "remove_deploy_function: "+tc.value+"\n"+tc.yaml)
			assertOptionalPartsRefusal(t, preprocessEnvMap(doc), "remove_deploy_function", "private-marker", tc.want...)
		})
	}
}

func assertOptionalPartsRefusal(t *testing.T, err error, key, secret string, items ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected configuration to be refused for %s", key)
	}
	message := err.Error()
	if secret != "" && strings.Contains(message, secret) {
		t.Fatal("refusal exposed the webhook value")
	}
	var missing []string
	for _, item := range append([]string{key}, items...) {
		if !regexp.MustCompile(`\b` + regexp.QuoteMeta(item) + `\b`).MatchString(message) {
			missing = append(missing, item)
		}
	}
	if len(missing) != 0 {
		t.Errorf("refusal did not identify %v: %s", missing, message)
	}
}

func TestDeployFunctionSwitchAcceptsCompatibleYAML(t *testing.T) {
	for _, tc := range []struct{ name, yaml string }{
		{"dependencies absent", "remove_deploy_function: true\n"},
		{"dependencies disabled", `remove_deploy_function: true
auto_deploy: false
workload: {backend_auto_deploy: false, slack_webhook: ""}
services: [{name: storefront, auto_deploy: false}]
scheduled_tasks: [{name: housekeeping, schedule: 'rate(1 day)', auto_deploy: false}]
ecr_image_events: false
`},
		{"switch absent leaves dependencies allowed", optionalPartsDeployDependencies},
		{"switch false leaves dependencies allowed", "remove_deploy_function: false\n" + optionalPartsDeployDependencies},
	} {
		t.Run(""+tc.name, func(t *testing.T) {
			if err := preprocessEnvMap(optionalPartsYAML(t, tc.yaml)); err != nil {
				t.Fatalf("compatible configuration was refused: %v", err)
			}
		})
	}
}

func TestNewlyIndexedDeployResourcesHaveLegacyMoves(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "modules", "workloads", "*.tf"))
	if err != nil || len(files) == 0 {
		t.Fatalf("list workloads Terraform files: %v (%d files)", err, len(files))
	}
	moves := map[string][]string{}
	for _, name := range files {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, diags := hclsyntax.ParseConfig(data, name, hcl.InitialPos)
		if diags.HasErrors() {
			t.Fatal(diags)
		}
		address := func(block *hclsyntax.Block, key string) string {
			attr := block.Body.Attributes[key]
			if attr == nil {
				t.Fatalf("move at %s is missing %s", block.TypeRange, key)
			}
			if _, diags := hcl.AbsTraversalForExpr(attr.Expr); diags.HasErrors() {
				t.Fatal(diags)
			}
			return strings.TrimSpace(string(attr.Expr.Range().SliceBytes(data)))
		}
		for _, block := range file.Body.(*hclsyntax.Body).Blocks {
			if block.Type == "moved" {
				from, to := address(block, "from"), address(block, "to")
				moves[from] = append(moves[from], to)
			}
		}
	}
	for _, from := range []string{
		"null_resource.build_ci_lambda",
		"aws_iam_role.lambda_deploy_iam",
		"aws_iam_role_policy_attachment.lambda_basic_esecution",
		"aws_cloudwatch_log_group.lambda_deploy",
		"aws_lambda_function.lambda_deploy",
		"aws_iam_policy.lambda_ecs",
		"aws_iam_role_policy_attachment.lambda_ecs",
		"aws_iam_policy.lambda_kms",
		"aws_iam_role_policy_attachment.lambda_kms",
		"aws_cloudwatch_event_rule.ci_ecs_state",
		"aws_cloudwatch_event_target.ci_ecs_state",
		"aws_lambda_permission.ci_ecs_state",
		"aws_cloudwatch_event_rule.ci_ssm_change",
		"aws_cloudwatch_event_target.ci_ssm_change",
		"aws_lambda_permission.ci_ssm_change",
		"aws_cloudwatch_event_rule.ci_manual_deploy",
		"aws_cloudwatch_event_target.ci_manual_deploy",
		"aws_lambda_permission.ci_manual_deploy",
		"aws_cloudwatch_event_rule.ci_manual_deploy_global",
		"aws_cloudwatch_event_target.ci_manual_deploy_global",
		"aws_lambda_permission.ci_manual_deploy_global",
	} {
		t.Run(""+from, func(t *testing.T) {
			if to := moves[from]; len(to) != 1 || to[0] != from+"[0]" {
				t.Errorf("move from %s must target %s[0] exactly once; got %v", from, from, to)
			}
		})
	}
}

func TestAmplifyWorkloadRuleNeedsAPublicAddress(t *testing.T) {
	const where = "amplify_apps 'web' custom_rules[0]"
	for _, tc := range []struct {
		name          string
		alb, prefix   bool
		remove        bool
		refusedByRule bool
	}{
		{"gateway removed and ALB off", false, false, true, true},
		{"gateway removed and ALB on with a domain", true, true, true, false},
		{"gateway kept and ALB off", false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envMap := amplifyTestEnv([]interface{}{amplifyApp(
				amplifyRule("source", "/v1/<*>", "workload", "backend"),
			)})
			envMap["alb"] = map[string]interface{}{"enabled": tc.alb, "remove_api_gateway": tc.remove}
			envMap["services"] = []interface{}{}
			if !tc.prefix {
				delete(envMap["domain"].(map[string]interface{}), "api_domain_prefix")
			}

			err := preprocessEnvMap(envMap)
			if !tc.refusedByRule {
				if err != nil {
					t.Fatalf("the rule was refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), where) || !strings.Contains(err.Error(), "alb.remove_api_gateway") {
				t.Fatalf("want an error naming %s and alb.remove_api_gateway, got %v", where, err)
			}
		})
	}
}

func TestNoPublicAddressWarningSentences(t *testing.T) {
	doc := optionalPartsYAML(t, "alb: {enabled: false, remove_api_gateway: true}")
	if err := preprocessEnvMap(doc); err != nil {
		t.Fatal(err)
	}
	for _, w := range generateWarnings(doc) {
		if w.Code != "api_no_public_address" {
			continue
		}
		text := strings.Join(strings.Fields(w.Detail), " ")
		for _, want := range []string{
			"The API has no public address from meroku.",
			"If this environment served its API through the load balancer, that address is gone",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("the warning lacks %q:\n%s", want, w.Detail)
			}
		}
		return
	}
	t.Fatal("no api_no_public_address warning")
}

func TestCrossAccountECRSendsNoEventsWithoutDeployFunction(t *testing.T) {
	const trusted = "ecr_trusted_accounts:\n  - account_id: \"111111111111\"\n    env: prod\n    region: eu-west-1\n"
	for _, tc := range []struct {
		name, source, target string
		events, forward      interface{}
	}{
		{"function kept", "", "", true, true},
		{"function kept, already trusted", trusted, "", true, true},
		{"function removed", "", "remove_deploy_function: true\n", nil, nil},
		{"function removed, already trusted", trusted, "remove_deploy_function: true\n", nil, nil},
		{"function removed, events already on", trusted + "    forward_image_events: true\n", "remove_deploy_function: true\necr_image_events: true\n", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			source, target := filepath.Join(root, "dev.yaml"), filepath.Join(root, "prod.yaml")
			writeEnvYAML(t, source, tc.source)
			text := strings.Replace(writeEnvYAML(t, target, tc.target), "000000000000", "111111111111", 1)
			if err := os.WriteFile(target, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := connectCrossAccountECR(root, "dev", "prod"); err != nil {
				t.Fatal(err)
			}

			read := func(path string) map[string]interface{} {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return optionalPartsYAML(t, string(data))
			}
			after := read(target)
			if after["ecr_strategy"] != "cross_account" || after["ecr_account_id"] != "000000000000" {
				t.Errorf("the target does not use the registry of the source: %v", after)
			}
			if got := after["ecr_image_events"]; got != tc.events {
				t.Errorf("target ecr_image_events = %v, want %v", got, tc.events)
			}
			accounts, _ := read(source)["ecr_trusted_accounts"].([]interface{})
			if len(accounts) != 1 {
				t.Fatalf("the source trusts %v, want the target once", accounts)
			}
			entry := accounts[0].(map[string]interface{})
			if entry["account_id"] != "111111111111" || entry["env"] != "prod" {
				t.Errorf("the source trusts %v, want the target", entry)
			}
			if got := entry["forward_image_events"]; got != tc.forward {
				t.Errorf("source forward_image_events = %v, want %v", got, tc.forward)
			}
		})
	}
}

func TestPricingHasNoNodeForARemovedGateway(t *testing.T) {
	for _, tc := range []struct {
		name string
		alb  ALB
		want string
	}{
		{"gateway", ALB{}, "api_gateway"},
		{"load balancer", ALB{Enabled: true}, "alb"},
		{"load balancer, gateway removed", ALB{Enabled: true, RemoveAPIGateway: true}, "alb"},
		{"neither", ALB{RemoveAPIGateway: true}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := PricingResponse{Nodes: map[string]NodePricing{}}
			addIngressNode(context.Background(), &response, nil, Env{ALB: tc.alb}, "us-east-1")
			var got []string
			for key := range response.Nodes {
				got = append(got, key)
			}
			if strings.Join(got, ",") != tc.want {
				t.Errorf("nodes %v, want %q", got, tc.want)
			}
		})
	}
}
