package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// configGroup is a part of an env YAML that is changed together.
type configGroup string

const (
	groupEnvironment    configGroup = "environment"
	groupNetwork        configGroup = "network"
	groupBackend        configGroup = "backend"
	groupServices       configGroup = "services"
	groupScheduledTasks configGroup = "scheduled_tasks"
	groupEventTasks     configGroup = "event_tasks"
	groupDatabase       configGroup = "database"
	groupStorage        configGroup = "storage"
	groupMessaging      configGroup = "messaging"
	groupWeb            configGroup = "web"
	groupCompute        configGroup = "compute"
)

// configGroups lists the groups with their top-level YAML keys, in the order
// they are offered.
var configGroups = []struct {
	Name configGroup
	Keys []string
}{
	{groupEnvironment, []string{"is_prod", "auto_deploy", "remove_deploy_function", "aws_profile", "ecr_strategy", "ecr_account_id",
		"ecr_account_region", "ecr_image_events", "ecr_trusted_accounts", "log_retention_days",
		"manage_dns_records", "xray"}},
	{groupNetwork, []string{"use_default_vpc", "vpc_cidr", "allow_vpc_cidr_override", "egress_strategy", "alb", "domain"}},
	{groupBackend, []string{"workload"}},
	{groupServices, []string{"services"}},
	{groupScheduledTasks, []string{"scheduled_tasks"}},
	{groupEventTasks, []string{"event_processor_tasks"}},
	{groupDatabase, []string{"postgres", "neon", "valkey"}},
	{groupStorage, []string{"buckets", "efs", "data_bucket", "vaults", "kms_keys"}},
	{groupMessaging, []string{"sqs", "ses", "extensions", "event_bus"}},
	{groupWeb, []string{"cognito", "pubsub_appsync", "amplify_apps", "cloudfront_distributions"}},
	{groupCompute, []string{"compute", "github_runners"}},
}

// configGroupKeys returns the top-level YAML keys of a group.
func configGroupKeys(group configGroup) ([]string, bool) {
	for _, g := range configGroups {
		if g.Name == group {
			return g.Keys, true
		}
	}
	return nil, false
}

// configGroupOf returns the group a top-level YAML key belongs to.
func configGroupOf(key string) (configGroup, bool) {
	for _, g := range configGroups {
		if slices.Contains(g.Keys, key) {
			return g.Name, true
		}
	}
	return "", false
}

var healthCheckCommandType = reflect.TypeOf(HealthCheckCommand{})

// configFieldType follows pointers.
func configFieldType(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

// configStruct returns the struct whose fields are the keys below a setting.
// A health check command is a struct in Go but one value in the YAML.
func configStruct(t reflect.Type) (reflect.Type, bool) {
	t = configFieldType(t)
	return t, t.Kind() == reflect.Struct && t != healthCheckCommandType
}

// isStructList reports whether a setting is a list of entries with keys.
func isStructList(t reflect.Type) bool {
	t = configFieldType(t)
	if t.Kind() != reflect.Slice {
		return false
	}
	_, ok := configStruct(t.Elem())
	return ok
}

// walkConfigFields calls visit for every setting below t, a parent before its
// own settings. The path uses the YAML keys, with [] after a list:
// "services[].cpu".
func walkConfigFields(t reflect.Type, visit func(path string, f reflect.StructField)) {
	walkConfigFieldsBelow("", t, visit)
}

func walkConfigFieldsBelow(prefix string, t reflect.Type, visit func(path string, f reflect.StructField)) {
	t, ok := configStruct(t)
	if !ok {
		return
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := yamlFieldName(f)
		if name == "" {
			continue
		}
		path := prefix + name
		visit(path, f)
		if isStructList(f.Type) {
			walkConfigFieldsBelow(path+"[].", configFieldType(f.Type).Elem(), visit)
			continue
		}
		walkConfigFieldsBelow(path+".", f.Type, visit)
	}
}

// schemaNode is a JSON Schema object. Its keys are written in this order.
type schemaNode struct {
	Type                 string        `json:"type,omitempty"`
	Description          string        `json:"description,omitempty"`
	Enum                 []any         `json:"enum,omitempty"`
	Minimum              *float64      `json:"minimum,omitempty"`
	Maximum              *float64      `json:"maximum,omitempty"`
	Pattern              string        `json:"pattern,omitempty"`
	Properties           schemaFields  `json:"properties,omitempty"`
	Required             []string      `json:"required,omitempty"`
	Items                *schemaNode   `json:"items,omitempty"`
	AnyOf                []*schemaNode `json:"anyOf,omitempty"`
	AdditionalProperties any           `json:"additionalProperties,omitempty"`
}

type schemaField struct {
	Name   string
	Schema *schemaNode
}

// schemaFields marshals to an object that keeps the order of the struct.
type schemaFields []schemaField

func (f schemaFields) MarshalJSON() ([]byte, error) {
	var b strings.Builder
	b.WriteByte('{')
	for i, field := range f {
		if i > 0 {
			b.WriteByte(',')
		}
		name, err := json.Marshal(field.Name)
		if err != nil {
			return nil, err
		}
		schema, err := marshalSchema(field.Schema)
		if err != nil {
			return nil, err
		}
		b.Write(name)
		b.WriteByte(':')
		b.Write(schema)
	}
	b.WriteByte('}')
	return []byte(b.String()), nil
}

// marshalSchema keeps <, > and & as they are.
func marshalSchema(v any) ([]byte, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return []byte(strings.TrimSuffix(b.String(), "\n")), nil
}

// configGroupSchema returns the JSON Schema of the values a change of the group
// takes: a plain object with the group's top-level YAML keys.
func configGroupSchema(group configGroup) (json.RawMessage, error) {
	node, err := configGroupNode(group)
	if err != nil {
		return nil, err
	}
	return marshalSchema(node)
}

func configGroupNode(group configGroup) (*schemaNode, error) {
	keys, ok := configGroupKeys(group)
	if !ok {
		return nil, fmt.Errorf("unknown configuration group %q", group)
	}
	root := &schemaNode{Type: "object", AdditionalProperties: false}
	env := reflect.TypeOf(Env{})
	for _, key := range keys {
		field, ok := fieldByYAMLName(env, key)
		if !ok {
			return nil, fmt.Errorf("the environment has no setting %q", key)
		}
		root.Properties = append(root.Properties, schemaField{key, configSchemaNode(key, field.Type)})
	}
	return root, nil
}

func fieldByYAMLName(t reflect.Type, name string) (reflect.StructField, bool) {
	for i := 0; i < t.NumField(); i++ {
		if f := t.Field(i); yamlFieldName(f) == name {
			return f, true
		}
	}
	return reflect.StructField{}, false
}

// configSchemaNode is the schema of the setting at path. It panics on a Go type
// it does not know, so a new kind of setting cannot pass unnoticed.
func configSchemaNode(path string, t reflect.Type) *schemaNode {
	rule := configFieldRules[path]
	t = configFieldType(t)

	node := &schemaNode{Description: rule.Description}
	if t == healthCheckCommandType {
		node.AnyOf = []*schemaNode{
			{Type: "string"},
			{Type: "array", Items: &schemaNode{Type: "string"}},
		}
		return node
	}

	switch t.Kind() {
	case reflect.String:
		node.Type = "string"
	case reflect.Bool:
		node.Type = "boolean"
	case reflect.Int, reflect.Int32, reflect.Int64:
		node.Type = "integer"
	case reflect.Float64:
		node.Type = "number"
	case reflect.Slice:
		node.Type = "array"
		if isStructList(t) {
			node.Items = configStructNode(path+"[]", t.Elem(), rule)
			return node
		}
		// The values and the limits of a list of scalars are its items'.
		node.Items = scalarSchemaNode(t.Elem())
		constrain(node.Items, rule)
		return node
	case reflect.Map:
		node.Type = "object"
		node.AdditionalProperties = mapValueSchema(t.Elem())
		return node
	case reflect.Struct:
		inner := configStructNode(path, t, fieldRule{})
		inner.Description = rule.Description
		return inner
	default:
		panic(fmt.Sprintf("no JSON Schema for the setting %s of type %s", path, t))
	}
	constrain(node, rule)
	return node
}

// configStructNode is the schema of an object with fixed keys. For an entry of
// a list, the keys that identify it are required.
func configStructNode(path string, t reflect.Type, list fieldRule) *schemaNode {
	t, _ = configStruct(t)
	node := &schemaNode{Type: "object", AdditionalProperties: false}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := yamlFieldName(f)
		if name == "" {
			continue
		}
		fieldPath := path + "." + name
		if configFieldRules[fieldPath].Refused != "" {
			continue
		}
		node.Properties = append(node.Properties, schemaField{name, configSchemaNode(fieldPath, f.Type)})
	}
	if list.WholeList {
		// Every entry of such a list is written anew, so it has to be complete.
		for _, field := range node.Properties {
			if configFieldRules[path+"."+field.Name].RequiredNew {
				node.Required = append(node.Required, field.Name)
			}
		}
		return node
	}
	if !isDerivedIdentityList(path) {
		node.Required = append(node.Required, list.Identity...)
	}
	return node
}

// isDerivedIdentityList reports whether an entry may leave out its identity,
// because it is then derived from its other keys.
func isDerivedIdentityList(path string) bool {
	return strings.HasSuffix(strings.TrimSuffix(path, "[]"), ".events.subscribes")
}

func scalarSchemaNode(t reflect.Type) *schemaNode {
	switch configFieldType(t).Kind() {
	case reflect.String:
		return &schemaNode{Type: "string"}
	case reflect.Int, reflect.Int32, reflect.Int64:
		return &schemaNode{Type: "integer"}
	}
	panic(fmt.Sprintf("no JSON Schema for a list or map of %s", t))
}

// mapValueSchema is the schema of a map's values: text, a list of text, or, in
// a map such as an SNS filter policy, anything.
func mapValueSchema(t reflect.Type) any {
	switch t.Kind() {
	case reflect.Interface:
		return true
	case reflect.Slice:
		return &schemaNode{Type: "array", Items: scalarSchemaNode(t.Elem())}
	}
	return scalarSchemaNode(t)
}

func constrain(node *schemaNode, rule fieldRule) {
	node.Enum = rule.Enum
	node.Minimum, node.Maximum = rule.Min, rule.Max
	node.Pattern = rule.Pattern
}
