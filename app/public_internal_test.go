package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var publicInternalChoices = []string{"public", "internal", "full_open", "none", "public_internal"}

// A typo must list all five choices so users can correct the value.
func TestPublicInternalValidation(t *testing.T) {
	if !slices.Equal(NetworkAccessValues, publicInternalChoices) {
		t.Errorf("network access choices = %v, want %v", NetworkAccessValues, publicInternalChoices)
	}
	validate := func(value string) error {
		return validateNetworkAccessConfigMap(networkAccessEnv(
			map[string]interface{}{"name": "orders", "network_access": value},
		))
	}
	if err := validate("public_internal"); err != nil {
		t.Fatal(err)
	}
	if err := validate("public_interna"); err == nil || !strings.Contains(err.Error(), strings.Join(publicInternalChoices, ", ")) {
		t.Fatalf("expected refusal listing all five choices, got %v", err)
	}
}

// Removing the gateway must leave a public route for dual-access services.
func TestPublicInternalGatewayRemoval(t *testing.T) {
	for _, tc := range []struct{ name, alb, access, refusal string }{
		{"without front door", "false", "public_internal", "service 'orders': network_access is public_internal, but with alb.remove_api_gateway on and the ALB off nothing makes it public. Set network_access: internal, which keeps the calls from inside the VPC, turn on alb.enabled, or remove alb.remove_api_gateway"},
		{"through ALB", "true", "public_internal", ""},
		{"alternative for full_open", "true", "full_open", "public_internal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := optionalPartsYAML(t, "alb: {enabled: "+tc.alb+", remove_api_gateway: true}\n"+
				"services: [{name: orders, network_access: "+tc.access+"}]\n")
			err := preprocessEnvMap(doc)
			if tc.refusal == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			assertOptionalPartsRefusal(t, err, "remove_api_gateway", "", "orders", tc.refusal)
		})
	}
}

// Reject backend rewrites that would send requests to orders instead.
func TestPublicInternalAmplifyDestinations(t *testing.T) {
	for _, mode := range []string{"gateway", "alb"} {
		for _, target := range []string{"orders", "backend"} {
			t.Run(mode+"/"+target, func(t *testing.T) {
				rule := amplifyRule("source", "/shop/<*>", "workload", target)
				if target == "backend" {
					rule["path"] = "/orders/<*>"
				}
				doc := amplifyTestEnv([]interface{}{amplifyApp(rule)})
				doc["alb"] = map[string]interface{}{"enabled": mode == "alb"}
				doc["services"] = []interface{}{map[string]interface{}{"name": "orders", "network_access": "public_internal"}}
				err := preprocessEnvMap(doc)
				if target == "orders" {
					if err != nil {
						t.Fatal(err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "reaches service 'orders'") {
					t.Fatalf("want refusal identifying the shadowing service, got %v", err)
				}
			})
		}
	}
}

func TestPublicInternalNeedsNoHealthCommand(t *testing.T) {
	doc := networkAccessEnv(map[string]interface{}{"name": "orders", "network_access": "public_internal"})
	if err := preprocessEnvMap(doc); err != nil {
		t.Fatal(err)
	}
	if warnings := configWarnings(doc, nil); hasConfigWarningCode(warnings, "service_no_health_check") {
		t.Fatalf("unexpected health warning: %v", warnings)
	}
}

// MCP clients need the access choices to configure services correctly.
func TestPublicInternalToolSchema(t *testing.T) {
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
	const description = "Who may connect: public through the API address, internal in the VPC, full_open from anywhere, none, or public_internal both through the API address and in the VPC."
	for _, tool := range list.Tools {
		if tool.Name != "config_set_services" {
			continue
		}
		data, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		// The service schema can be inline or under a JSON Schema definition.
		var schema any
		if err := json.Unmarshal(data, &schema); err != nil {
			t.Fatal(err)
		}
		var check func(any) bool
		check = func(node any) bool {
			switch v := node.(type) {
			case map[string]any:
				if field, ok := v["network_access"].(map[string]any); ok {
					values, err := json.Marshal(field["enum"])
					want, _ := json.Marshal(publicInternalChoices)
					if err != nil || string(values) != string(want) || field["description"] != description {
						t.Errorf("unexpected network_access schema: %v", field)
					}
					return true
				}
				for _, child := range v {
					if check(child) {
						return true
					}
				}
			case []any:
				for _, child := range v {
					if check(child) {
						return true
					}
				}
			}
			return false
		}
		if !check(schema) {
			t.Fatal("network_access missing from service tool schema")
		}
		return
	}
	t.Fatal("config_set_services missing from tool list")
}
