package mcpblackbox

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

func TestOptionalPartsSettingsReportOnlyNewDeletions(t *testing.T) {
	t.Parallel()
	const (
		gateway = "alb.remove_api_gateway"
		deploy  = "remove_deploy_function"
		alb     = "alb.enabled"
	)
	for _, tc := range []struct {
		name, before, path string
		value              any
		deletes            string
	}{
		{"newly remove deploy function", "", deploy, true, `deploy(ment)? (function|lambda)|lambda`},
		{"newly remove gateway with ALB on", "alb: {enabled: true}\ndomain: {enabled: true, domain_name: example.com}\n", gateway, true, `api gateway`},
		{"newly remove gateway with ALB off", "alb: {enabled: false}\n", gateway, true, `api gateway`},
		{"turn off ALB with gateway already removed", "alb: {enabled: true, remove_api_gateway: true}\n", alb, false, `public.{0,30}(address|endpoint|url)|api.{0,20}(domain|dns)|load balancer|\balb\b`},
		{"restore gateway", "alb: {enabled: false, remove_api_gateway: true}\n", gateway, false, ""},
		{"restore deploy function", "remove_deploy_function: true\n", deploy, false, ""},
		{"gateway removal unchanged", "alb: {enabled: false, remove_api_gateway: true}\n", gateway, true, ""},
		{"deploy function removal unchanged", "remove_deploy_function: true\n", deploy, true, ""},
		{"unrelated change while both are removed", "alb: {enabled: false, remove_api_gateway: true}\nremove_deploy_function: true\n", "log_retention_days", 14, ""},
	} {
		t.Run(""+tc.name, func(t *testing.T) {
			t.Parallel()
			w := seededWorld(t, "dev", false)
			w.Write("dev.yaml", w.Read("dev.yaml")+"\n"+tc.before)
			field, child, nested := strings.Cut(tc.path, ".")
			set := Args{field: tc.value}
			if nested {
				set[field] = Args{child: tc.value}
			}
			out := w.OK(optionalPartsSettingsTool(t, w, field), Args{"env": "dev", "set": set})
			parts := strings.Split(tc.path, ".")
			equal(t, "saved "+tc.path, fieldAt(t, readYAML(t, w.Read("dev.yaml")), parts...), tc.value)
			items := out["replacements"]
			if tc.deletes == "" {
				if items != nil && len(array(t, items)) != 0 {
					t.Fatalf("non-destructive change reported replacements: %v", items)
				}
				return
			}
			if items == nil {
				t.Fatalf("change to %s did not report deletions", tc.path)
			}
			for _, item := range array(t, items) {
				note := object(t, item)
				text, _ := note["text"].(string)
				loses, _ := note["loses"].(string)
				if note["effect"] == "deletes" && regexp.MustCompile(tc.deletes).MatchString(strings.ToLower(text+" "+loses)) {
					return
				}
			}
			t.Errorf("change to %s must report what the next deploy deletes; got %v", tc.path, items)
		})
	}
}

// Find the editor in the advertised schema so the test need not assume a settings group.
func optionalPartsSettingsTool(t *testing.T, w *World, field string) string {
	t.Helper()
	for _, tool := range w.Tools() {
		if !strings.HasPrefix(tool.Name, "config_set_") {
			continue
		}
		var schema Args
		must(t, json.Unmarshal([]byte(jsonText(t, tool.InputSchema)), &schema))
		props, _ := schema["properties"].(map[string]any)
		set, _ := props["set"].(map[string]any)
		if ref, _ := set["$ref"].(string); strings.HasPrefix(ref, "#/") {
			set = schema
			for _, step := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
				set, _ = set[strings.NewReplacer("~1", "/", "~0", "~").Replace(step)].(map[string]any)
			}
		}
		fields, _ := set["properties"].(map[string]any)
		if _, ok := fields[field]; ok {
			return tool.Name
		}
	}
	t.Fatalf("no settings tool advertises an editor for %s", field)
	return ""
}
