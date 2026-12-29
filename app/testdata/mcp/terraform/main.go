// Command terraform is the Terraform of the lab. It works out which resources
// the generated main.tf in the working directory stands for, and leaves the rest
// to testdata/faketerraform: the state, the plan and the apply. Its state and
// lock are the objects of the lab's S3 that the backend block names.
//
// It knows a small part of meroku's modules, with their real addresses. A
// setting that it does not know changes nothing in its plan.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"madappgang.com/meroku/testdata/mcp/lab"
)

// defaultVersion is set by the build.
var defaultVersion = "1.0.0"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "terraform of the lab:", err)
		os.Exit(125)
	}
}

func run(args []string) error {
	if slices.Contains(args, "version") || slices.Contains(args, "-version") {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{
			"terraform_version": defaultVersion, "platform": runtime.GOOS + "_" + runtime.GOARCH,
			"provider_selections": map[string]any{}, "terraform_outdated": false,
		})
	}

	control := os.Getenv("LAB_TERRAFORM")
	data, err := os.ReadFile(filepath.Join(control, "base.json"))
	if err != nil {
		return err
	}
	scenario := map[string]any{}
	var base lab.Terraform
	if err := errors.Join(json.Unmarshal(data, &scenario), json.Unmarshal(data, &base)); err != nil {
		return err
	}
	c, err := readConfig()
	if err != nil {
		return err
	}
	if c.bucket != "" {
		state := filepath.Join(os.Getenv("LAB_S3"), c.bucket, filepath.FromSlash(c.key))
		scenario["state_file"], scenario["lock_file"] = state, state+".tflock"
	}
	if base.Resources == nil {
		scenario["resources"] = c.resources()
	}
	if data, err = json.Marshal(scenario); err != nil {
		return err
	}
	// The fake reads paths relative to the scenario, so it lies beside them.
	file := filepath.Join(control, fmt.Sprintf("scenario-%d.json", os.Getpid()))
	if err := os.WriteFile(file, data, 0o600); err != nil {
		return err
	}
	fake := os.Getenv("LAB_FAKE_TERRAFORM")
	env := append(os.Environ(), "FAKE_TERRAFORM_SCENARIO="+file, "FAKE_TERRAFORM_LOG="+filepath.Join(control, "calls.jsonl"))
	// The same process goes on, with its signals and the lock it holds.
	return syscall.Exec(fake, append([]string{"terraform"}, args...), env)
}

// config is what the lab understands of the .tf files.
type config struct {
	bucket, key string
	// modules has the arguments of each module call that need no other part of
	// the configuration.
	modules map[string]map[string]any
	// labels are the module calls in the order of the files.
	labels []string
	// plain are the resources outside modules.
	plain []lab.Resource
	// imports has the id for each address of an import block.
	imports map[string]string
}

var functions = &hcl.EvalContext{Functions: map[string]function.Function{"concat": stdlib.ConcatFunc}}

func readConfig() (*config, error) {
	c := &config{modules: map[string]map[string]any{}, imports: map[string]string{}}
	files, err := filepath.Glob("*.tf")
	if err != nil {
		return nil, err
	}
	for _, name := range files {
		source, err := os.ReadFile(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		file, problems := hclsyntax.ParseConfig(source, name, hcl.InitialPos)
		if problems.HasErrors() {
			return nil, problems
		}
		for _, block := range file.Body.(*hclsyntax.Body).Blocks {
			c.read(block, source)
		}
	}
	return c, nil
}

func (c *config) read(b *hclsyntax.Block, source []byte) {
	switch {
	case b.Type == "terraform":
		for _, inner := range b.Body.Blocks {
			if inner.Type == "backend" {
				values := arguments(inner.Body)
				c.bucket, c.key = text(values["bucket"]), text(values["key"])
			}
		}
	case b.Type == "module":
		c.modules[b.Labels[0]] = arguments(b.Body)
		c.labels = append(c.labels, b.Labels[0])
	case b.Type == "resource":
		c.plain = append(c.plain, resource(b.Labels[0]+"."+b.Labels[1], arguments(b.Body)))
	case b.Type == "import":
		to := b.Body.Attributes["to"].Expr.Range()
		c.imports[string(to.SliceBytes(source))] = text(arguments(b.Body)["id"])
	}
}

// arguments are the attributes whose value is written out.
func arguments(b *hclsyntax.Body) map[string]any {
	out := map[string]any{}
	for name, attribute := range b.Attributes {
		v, problems := attribute.Expr.Value(functions)
		if problems.HasErrors() || !v.IsWhollyKnown() {
			continue
		}
		data, err := ctyjson.Marshal(v, cty.DynamicPseudoType)
		if err != nil {
			continue
		}
		var typed struct{ Value any }
		if json.Unmarshal(data, &typed) == nil {
			out[name] = typed.Value
		}
	}
	return out
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

// entries are the objects of a list.
func entries(v any) []map[string]any {
	var out []map[string]any
	list, _ := v.([]any)
	for _, e := range list {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func resource(address string, values map[string]any, forceNew ...string) lab.Resource {
	return lab.Resource{Address: address, Values: values, ForceNew: forceNew}
}

// resources are the resources the configuration stands for.
func (c *config) resources() []lab.Resource {
	out := slices.Clone(c.plain)
	for _, label := range c.labels {
		module, in := "module."+label+".", c.modules[label]
		switch label {
		case "vpc":
			vpc := map[string]any{"cidr_block": in["vpc_cidr"]}
			out = append(out, resource(module+"aws_vpc.main", vpc, "cidr_block"))
			for i := range 2 {
				out = append(out, resource(fmt.Sprintf("%saws_subnet.public[%d]", module, i), map[string]any{"vpc_cidr_block": in["vpc_cidr"], "index": i}, "vpc_cidr_block"))
			}
		case "s3":
			for _, b := range entries(in["buckets"]) {
				out = append(out, resource(fmt.Sprintf("%saws_s3_bucket.this[%q]", module, b["name"]), map[string]any{"bucket": b["name"]}, "bucket"))
			}
		case "workloads":
			out = append(out, workloads(module, in)...)
		case "postgres":
			database := resource(module+"aws_db_instance.database[0]", map[string]any{
				"db_name": in["db_name"], "username": in["username"], "instance_class": in["instance_class"],
				"allocated_storage": in["allocated_storage"], "password": lab.DatabasePassword,
			}, "db_name", "username")
			database.Sensitive = []string{"password"}
			out = append(out, database)
		case "domain":
			name := text(in["domain_zone"])
			if in["add_env_domain_prefix"] == true {
				name = text(in["env"]) + "." + name
			}
			if in["create_domain_zone"] == true {
				zone := resource(module+"aws_route53_zone.domain[0]", map[string]any{"name": name, "zone_id": lab.ZoneID, "id": lab.ZoneID}, "name")
				zone.ImportID = c.imports[zone.Address]
				out = append(out, zone, resource(module+"aws_route53_record.apex_ns[0]", map[string]any{"name": name, "type": "NS", "ttl": 300}, "name"))
			}
			out = append(out, resource(module+"aws_acm_certificate.subdomains", map[string]any{"domain_name": name}, "domain_name"))
		case "neon":
			out = append(out, neon(module, in)...)
		case "neon_ssm":
			for _, name := range list(in["services"]) {
				parameter := resource(fmt.Sprintf("%saws_ssm_parameter.database_url[%q]", module, name), map[string]any{"value": "postgres://" + text(name) + ":" + lab.RolePassword + "@neon.invalid"})
				parameter.Sensitive = []string{"value"}
				out = append(out, parameter)
			}
		default:
			if _, ok := in["database"]; ok {
				out = append(out, neonAccess(module, in)...)
			}
		}
	}
	return out
}

func list(v any) []any {
	out, _ := v.([]any)
	return out
}

func workloads(module string, in map[string]any) []lab.Resource {
	out := []lab.Resource{
		resource(module+"aws_ecs_cluster.main", map[string]any{"name": text(in["project"]) + "_cluster_" + text(in["env"])}, "name"),
		resource(module+"aws_ecr_repository.backend[0]", map[string]any{"name": text(in["project"]) + "_backend"}, "name"),
		taskDefinition(module+"aws_ecs_task_definition.backend", "backend", in["docker_image"], in["backend_cpu"], in["backend_memory"], in["backend_env"]),
		resource(module+"aws_ecs_service.backend", map[string]any{"desired_count": in["backend_desired_count"]}),
	}
	for _, s := range entries(in["services"]) {
		name := text(s["name"])
		at := func(kind string) string { return fmt.Sprintf("%s%s.services[%q]", module, kind, name) }
		var environment []any
		values, _ := s["env_vars"].(map[string]any)
		for key, value := range values {
			environment = append(environment, map[string]any{"name": key, "value": value})
		}
		slices.SortFunc(environment, func(a, b any) int {
			x, y := a.(map[string]any), b.(map[string]any)
			if text(x["name"]) < text(y["name"]) {
				return -1
			}
			return 1
		})
		if text(s["docker_image"]) == "" {
			out = append(out, resource(at("aws_ecr_repository"), map[string]any{"name": text(in["project"]) + "_service_" + name}, "name"))
		}
		out = append(out,
			resource(at("aws_cloudwatch_log_group"), map[string]any{"name": name}, "name"),
			taskDefinition(at("aws_ecs_task_definition"), name, s["docker_image"], s["cpu"], s["memory"], environment),
			resource(at("aws_ecs_service"), map[string]any{"desired_count": s["desired_count"]}),
		)
	}
	return out
}

// taskDefinition is replaced by every change, as in AWS.
func taskDefinition(address, name string, image, cpu, memory, environment any) lab.Resource {
	definitions, _ := json.Marshal([]any{map[string]any{"name": name, "image": image, "environment": environment}}) // came from JSON
	return resource(address, map[string]any{"family": name, "cpu": cpu, "memory": memory, "container_definitions": string(definitions)},
		"family", "cpu", "memory", "container_definitions")
}

func neon(module string, in map[string]any) []lab.Resource {
	var out []lab.Resource
	if project, ok := in["project"].(map[string]any); ok && in["mode"] == "create" {
		out = append(out, lab.Resource{Address: module + "neon_project.this[0]", Provider: neonProvider, PreventDestroy: true, Values: map[string]any{
			"id": lab.NeonID, "name": project["name"], "org_id": project["org_id"], "default_branch_id": lab.NeonBranch}})
	}
	databases, _ := in["databases"].(map[string]any)
	for _, name := range sorted(databases) {
		if db, _ := databases[name].(map[string]any); db["create"] == true {
			out = append(out, lab.Resource{Address: fmt.Sprintf("%sneon_database.created[%q]", module, name), Provider: neonProvider, PreventDestroy: true, Values: map[string]any{
				"name": name, "project_id": lab.NeonID, "branch_id": lab.NeonBranch, "owner_name": in["owner_role"]}})
		}
	}
	return out
}

const (
	neonProvider     = "registry.terraform.io/kislerdm/neon"
	postgresProvider = "registry.terraform.io/cyrilgdn/postgresql"
)

func neonAccess(module string, in map[string]any) []lab.Resource {
	services, _ := in["services"].(map[string]any)
	roles := map[string]any{}
	var out []lab.Resource
	for _, name := range sorted(services) {
		service, _ := services[name].(map[string]any)
		role := service["role_name"]
		if role == nil {
			role = "example_" + name
		}
		roles[name] = role
		out = append(out, lab.Resource{Address: fmt.Sprintf("%spostgresql_role.svc[%q]", module, name), Provider: postgresProvider,
			Values: map[string]any{"name": role, "password": lab.RolePassword}, Sensitive: []string{"password"}})
	}
	return append(out, lab.Resource{Address: module + "terraform_data.connection", Provider: "terraform.io/builtin/terraform", Values: map[string]any{"input": map[string]any{
		"database": in["database"], "project_id": lab.NeonID, "branch_id": lab.NeonBranch, "admin_role": in["admin_role"], "roles": roles}}})
}

func sorted(m map[string]any) []string {
	var names []string
	for name := range m {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
