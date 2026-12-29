package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/tryfunc"
	"github.com/hashicorp/hcl/v2/ext/typeexpr"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
)

// terraformChecker finds in a generated main.tf what `terraform validate` would
// refuse, without Terraform or a provider: names declared twice or not at all,
// and module arguments that are missing, unknown, of the wrong type or outside
// the module's own validation rules.
type terraformChecker struct {
	modulesDir string
	modules    map[string]map[string]*moduleVariable
	functions  map[string]function.Function
}

type moduleVariable struct {
	required   bool
	constraint cty.Type
	defaults   *typeexpr.Defaults
	value      cty.Value // the default, unknown when there is none
	rules      []hcl.Expression
}

func newTerraformChecker(t *testing.T) *terraformChecker {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "modules"))
	if err != nil {
		t.Fatal(err)
	}
	return &terraformChecker{
		modulesDir: dir,
		modules:    map[string]map[string]*moduleVariable{},
		functions: map[string]function.Function{
			"alltrue": allBools(true), "anytrue": allBools(false),
			"can": tryfunc.CanFunc, "try": tryfunc.TryFunc,
			"coalesce": stdlib.CoalesceFunc, "concat": stdlib.ConcatFunc, "contains": stdlib.ContainsFunc,
			"distinct": stdlib.DistinctFunc, "flatten": stdlib.FlattenFunc, "floor": stdlib.FloorFunc,
			"jsonencode": stdlib.JSONEncodeFunc, "keys": stdlib.KeysFunc, "lower": stdlib.LowerFunc,
			"merge": stdlib.MergeFunc, "range": stdlib.RangeFunc, "regex": stdlib.RegexFunc,
			"regexall": stdlib.RegexAllFunc, "split": stdlib.SplitFunc, "trimspace": stdlib.TrimSpaceFunc,
			"upper": stdlib.UpperFunc, "values": stdlib.ValuesFunc,
		},
	}
}

// allBools is Terraform's alltrue, or its anytrue for want == false.
func allBools(want bool) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "list", Type: cty.List(cty.Bool)}},
		Type:   function.StaticReturnType(cty.Bool),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			for it := args[0].ElementIterator(); it.Next(); {
				if _, v := it.Element(); v.True() != want {
					return cty.BoolVal(!want), nil
				}
			}
			return cty.BoolVal(want), nil
		},
	})
}

func (c *terraformChecker) problems(t *testing.T, mainTF string) []string {
	t.Helper()
	file, diags := hclsyntax.ParseConfig([]byte(mainTF), "main.tf", hcl.InitialPos)
	if diags.HasErrors() {
		return []string{diags.Error()}
	}
	blocks := file.Body.(*hclsyntax.Body).Blocks

	declared, problems := declaredNames(blocks)
	problems = append(problems, undeclaredReferences(blocks, declared)...)
	for _, b := range blocks {
		if b.Type == "module" {
			problems = append(problems, c.moduleProblems(t, b)...)
		}
	}
	slices.Sort(problems)
	return slices.Compact(problems)
}

func declaredNames(blocks hclsyntax.Blocks) (declared map[string]bool, problems []string) {
	declared = map[string]bool{}
	add := func(name string) {
		if declared[name] {
			problems = append(problems, name+" is declared twice")
		}
		declared[name] = true
	}
	for _, b := range blocks {
		switch b.Type {
		case "resource":
			add(strings.Join(b.Labels, "."))
		case "data", "ephemeral", "module", "output":
			add(b.Type + "." + strings.Join(b.Labels, "."))
		case "variable":
			add("var." + b.Labels[0])
		case "locals":
			for name := range b.Body.Attributes {
				add("local." + name)
			}
		}
	}
	return declared, problems
}

func undeclaredReferences(blocks hclsyntax.Blocks, declared map[string]bool) []string {
	var problems []string
	for _, b := range blocks {
		if b.Type == "moved" || b.Type == "removed" {
			continue
		}
		_ = hclsyntax.VisitAll(b.Body, func(n hclsyntax.Node) hcl.Diagnostics {
			reference, ok := n.(*hclsyntax.ScopeTraversalExpr)
			if !ok {
				return nil
			}
			parts := []string{reference.Traversal.RootName()}
			for _, step := range reference.Traversal[1:] {
				attr, ok := step.(hcl.TraverseAttr)
				if !ok {
					break
				}
				parts = append(parts, attr.Name)
			}
			length := 2
			switch root := parts[0]; {
			case root == "data" || root == "ephemeral":
				length = 3
			case root == "module" || root == "local" || root == "var" || strings.HasPrefix(root, "aws_"):
			default:
				return nil
			}
			if len(parts) < length {
				return nil
			}
			if name := strings.Join(parts[:length], "."); !declared[name] {
				problems = append(problems, name+" is not declared")
			}
			return nil
		})
	}
	return problems
}

func (c *terraformChecker) moduleProblems(t *testing.T, b *hclsyntax.Block) []string {
	t.Helper()
	var problems []string
	add := func(format string, args ...interface{}) {
		problems = append(problems, "module "+b.Labels[0]+": "+fmt.Sprintf(format, args...))
	}

	source, _ := b.Body.Attributes["source"].Expr.Value(nil)
	variables := c.moduleVariables(t, filepath.Base(source.AsString()))
	values := map[string]cty.Value{}
	for name, v := range variables {
		values[name] = v.value
		if v.required && b.Body.Attributes[name] == nil {
			add("%s is required", name)
		}
	}
	for name, attr := range b.Body.Attributes {
		if slices.Contains([]string{"source", "providers", "depends_on"}, name) {
			continue
		}
		v := variables[name]
		if v == nil {
			add("there is no variable %s", name)
			continue
		}
		value, known := c.eval(attr.Expr, nil)
		if !known {
			continue
		}
		value, err := v.convert(value)
		if err != nil {
			add("%s: %v", name, err)
			continue
		}
		values[name] = value
	}
	for name, v := range variables {
		for _, rule := range v.rules {
			ok, known := c.eval(rule, values)
			if known && ok.IsKnown() && !ok.IsNull() && ok.False() {
				add("%s does not pass the module's validation", name)
			}
		}
	}
	return problems
}

// eval is the value of an expression. known is false for one that reads
// something only a plan knows, or calls a function the checker does not have.
func (c *terraformChecker) eval(expr hcl.Expression, variables map[string]cty.Value) (value cty.Value, known bool) {
	// `can` turns a call of an unknown function into false, so look first.
	callable := true
	_ = hclsyntax.VisitAll(expr.(hclsyntax.Expression), func(n hclsyntax.Node) hcl.Diagnostics {
		if call, ok := n.(*hclsyntax.FunctionCallExpr); ok {
			if _, has := c.functions[call.Name]; !has {
				callable = false
			}
		}
		return nil
	})
	if !callable {
		return cty.DynamicVal, false
	}

	scope := map[string]cty.Value{}
	for _, reference := range expr.Variables() {
		scope[reference.RootName()] = cty.DynamicVal
	}
	if variables != nil {
		scope["var"] = cty.ObjectVal(variables)
	}
	value, diags := expr.Value(&hcl.EvalContext{Variables: scope, Functions: c.functions})
	return value, !diags.HasErrors()
}

func (v *moduleVariable) convert(value cty.Value) (cty.Value, error) {
	if v.defaults != nil && !value.IsNull() {
		value = v.defaults.Apply(value)
	}
	return convert.Convert(value, v.constraint)
}

func (c *terraformChecker) moduleVariables(t *testing.T, module string) map[string]*moduleVariable {
	t.Helper()
	if variables, ok := c.modules[module]; ok {
		return variables
	}
	files, err := filepath.Glob(filepath.Join(c.modulesDir, module, "*.tf"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no module %s in %s (%v)", module, c.modulesDir, err)
	}
	variables := map[string]*moduleVariable{}
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		file, diags := hclsyntax.ParseConfig(data, path, hcl.InitialPos)
		if diags.HasErrors() {
			t.Fatal(diags)
		}
		for _, b := range file.Body.(*hclsyntax.Body).Blocks {
			if b.Type == "variable" {
				variables[b.Labels[0]] = readModuleVariable(t, b)
			}
		}
	}
	c.modules[module] = variables
	return variables
}

func readModuleVariable(t *testing.T, b *hclsyntax.Block) *moduleVariable {
	t.Helper()
	v := &moduleVariable{required: true, constraint: cty.DynamicPseudoType, value: cty.DynamicVal}
	if attr := b.Body.Attributes["type"]; attr != nil {
		constraint, defaults, diags := typeexpr.TypeConstraintWithDefaults(attr.Expr)
		if diags.HasErrors() {
			t.Fatal(diags)
		}
		v.constraint, v.defaults = constraint, defaults
	}
	if attr := b.Body.Attributes["default"]; attr != nil {
		value, diags := attr.Expr.Value(nil)
		if diags.HasErrors() {
			t.Fatal(diags)
		}
		value, err := v.convert(value)
		if err != nil {
			t.Fatalf("default of %s: %v", b.Labels[0], err)
		}
		v.required, v.value = false, value
	}
	for _, inner := range b.Body.Blocks {
		if inner.Type == "validation" {
			v.rules = append(v.rules, inner.Body.Attributes["condition"].Expr)
		}
	}
	return v
}
