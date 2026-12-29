package main

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

func (r configResource) providerName() string {
	if r.Provider != "" {
		return r.Provider
	}
	return "registry.terraform.io/hashicorp/aws"
}

// change is one planned change. Its JSON is what show -json prints.
type change struct {
	Address         string     `json:"address"`
	PreviousAddress string     `json:"previous_address,omitempty"`
	ModuleAddress   string     `json:"module_address,omitempty"`
	Mode            string     `json:"mode"`
	Type            string     `json:"type"`
	Name            string     `json:"name"`
	Index           any        `json:"index,omitempty"`
	ProviderName    string     `json:"provider_name"`
	Change          changeBody `json:"change"`
	ActionReason    string     `json:"action_reason,omitempty"`
}

type changeBody struct {
	Actions         []string       `json:"actions"`
	Before          map[string]any `json:"before"`
	After           map[string]any `json:"after"`
	AfterUnknown    map[string]any `json:"after_unknown"`
	BeforeSensitive any            `json:"before_sensitive"`
	AfterSensitive  any            `json:"after_sensitive"`
	ReplacePaths    [][]any        `json:"replace_paths,omitempty"`
	Importing       map[string]any `json:"importing,omitempty"`
}

func (c change) is(actions ...string) bool { return slices.Equal(c.Change.Actions, actions) }

func (c change) replaces() bool {
	return c.is("delete", "create") || c.is("create", "delete")
}

// planDoc is the saved plan file: what apply needs, and what show prints.
type planDoc struct {
	Lineage   string         `json:"lineage"`
	Serial    int64          `json:"serial"`
	Destroy   bool           `json:"destroy"`
	Outputs   map[string]any `json:"outputs"`
	NeedsNeon bool           `json:"needs_neon"`
	Changes   []change       `json:"changes"`
	Drift     []change       `json:"drift"`
	OutputOps map[string]any `json:"output_changes"`
	Applyable bool           `json:"applyable"`
}

func newChange(addr, provider string) (change, error) {
	parsed, err := parseAddress(addr)
	if err != nil {
		return change{}, err
	}
	return change{
		Address: addr, ModuleAddress: parsed.module, Mode: parsed.mode, Type: parsed.typ, Name: parsed.name,
		Index: parsed.key, ProviderName: provider,
		Change: changeBody{AfterUnknown: map[string]any{}, BeforeSensitive: false, AfterSensitive: false},
	}, nil
}

func copyValues(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func marks(names []string) map[string]any {
	out := map[string]any{}
	for _, n := range names {
		out[n] = true
	}
	return out
}

// makePlan compares the scenario with the state. A nil plan was refused, and
// the reason has been printed.
func (a *app) makePlan(s *state, destroy bool) (*planDoc, error) {
	if alias := missingNeonProvider(s); alias != "" {
		a.fail("Provider configuration not present", fmt.Sprintf(
			"To work with module.neon_access_%s its original provider\nconfiguration at provider[\"registry.terraform.io/cyrilgdn/postgresql\"].%s is\nrequired, but it has been removed.", alias, alias))
		return nil, nil
	}
	doc := &planDoc{
		Lineage: s.Lineage, Serial: s.Serial, Destroy: destroy,
		NeedsNeon: os.Getenv(neonCredentials) != "", OutputOps: map[string]any{},
	}
	wanted := func(addr string) bool { return len(a.args.targets) == 0 || matchesAny(addr, a.args.targets) }
	existing := s.objects()
	configured := map[string]bool{}

	for _, r := range a.scenario.Resources {
		configured[r.Address] = true
		if r.PreviousAddress != "" {
			configured[r.PreviousAddress] = true
		}
		if !wanted(r.Address) {
			continue
		}
		c, err := a.planResource(r, existing, destroy)
		if err != nil {
			return nil, err
		}
		if c == nil {
			continue
		}
		if r.PreventDestroy && (c.replaces() || c.is("delete")) {
			a.diagnostic("Instance cannot be destroyed", "Resource "+r.Address+" has\nlifecycle.prevent_destroy set, but the plan calls for this resource to be\ndestroyed.", r.Address)
			return nil, nil
		}
		doc.Changes = append(doc.Changes, *c)
	}
	for _, addr := range sortedObjects(existing) {
		if configured[addr] || !wanted(addr) {
			continue
		}
		c, err := newChange(addr, providerOf(existing[addr]))
		if err != nil {
			return nil, err
		}
		c.Change.Before = existing[addr].values
		c.Change.Actions = []string{"delete"}
		if !destroy {
			c.ActionReason = "delete_because_no_resource_config"
		}
		if slices.Contains(a.scenario.Forget, addr) {
			c.Change.Actions = []string{"forget"}
			c.ActionReason = ""
		}
		doc.Changes = append(doc.Changes, c)
	}
	if !destroy {
		for _, addr := range a.scenario.Reads {
			c, err := newChange(addr, "registry.terraform.io/hashicorp/aws")
			if err != nil {
				return nil, err
			}
			c.Change.Actions = []string{"read"}
			doc.Changes = append(doc.Changes, c)
		}
	}
	for _, addr := range a.scenario.Drift {
		if o, ok := existing[addr]; ok {
			c, err := newChange(addr, providerOf(o))
			if err != nil {
				return nil, err
			}
			c.Change.Actions = []string{"update"}
			c.Change.Before, c.Change.After = o.values, o.values
			for _, r := range a.scenario.Resources {
				if r.Address == addr {
					c.Change.BeforeSensitive, c.Change.AfterSensitive = marks(r.Sensitive), marks(r.Sensitive)
				}
			}
			doc.Drift = append(doc.Drift, c)
		}
	}

	doc.Outputs = s.Outputs
	if len(a.args.targets) == 0 {
		doc.Outputs = a.scenario.Outputs
		if destroy {
			doc.Outputs = nil
		}
	}
	for name, action := range outputActions(s.Outputs, doc.Outputs) {
		doc.OutputOps[name] = map[string]any{"actions": []string{action}}
		doc.Applyable = doc.Applyable || action != "no-op"
	}
	for _, c := range doc.Changes {
		if !c.is("no-op") && !c.is("read") || c.PreviousAddress != "" || c.Change.Importing != nil {
			doc.Applyable = true
		}
	}
	return doc, nil
}

// planResource is the change of one configured resource, nil when a destroy
// finds nothing to delete.
func (a *app) planResource(r configResource, existing map[string]object, destroy bool) (*change, error) {
	c, err := newChange(r.Address, r.providerName())
	if err != nil {
		return nil, err
	}
	old, exists := existing[r.Address]
	if !exists && r.PreviousAddress != "" {
		if old, exists = existing[r.PreviousAddress]; exists {
			c.PreviousAddress = r.PreviousAddress
		}
	}
	mask := marks(r.Sensitive)
	if exists {
		c.Change.Before = old.values
		c.Change.BeforeSensitive = mask
	}
	if destroy {
		if !exists {
			return nil, nil
		}
		c.Change.Actions = []string{"delete"}
		return &c, nil
	}

	after := copyValues(r.Values)
	for _, name := range r.Unknown {
		delete(after, name)
		c.Change.AfterUnknown[name] = true
	}
	c.Change.After = after
	c.Change.AfterSensitive = mask

	if !exists {
		if r.ImportID != "" {
			before := copyValues(r.Values)
			before["id"] = r.ImportID
			after["id"] = r.ImportID
			c.Change.Before = before
			c.Change.BeforeSensitive = mask
			c.Change.Actions = []string{"no-op"}
			c.Change.Importing = map[string]any{"id": r.ImportID}
			return &c, nil
		}
		c.Change.Actions = []string{"create"}
		if _, set := after["id"]; !set {
			c.Change.AfterUnknown["id"] = true
		}
		return &c, nil
	}

	var changed []string
	for _, k := range sortedKeys(r.Values) {
		if !slices.Contains(r.Unknown, k) && !sameValue(old.values[k], r.Values[k]) {
			changed = append(changed, k)
		}
	}
	for _, k := range sortedKeys(old.values) {
		if _, set := r.Values[k]; !set && k != "id" {
			changed = append(changed, k)
		}
	}
	if slices.Contains(a.args.replace, r.Address) {
		c.ActionReason = "replace_by_request"
	}
	for _, k := range changed {
		if slices.Contains(r.ForceNew, k) {
			c.Change.ReplacePaths = append(c.Change.ReplacePaths, []any{k})
			c.ActionReason = "replace_because_cannot_update"
		}
	}
	switch {
	case c.ActionReason != "" && r.CreateBeforeDestroy:
		c.Change.Actions = []string{"create", "delete"}
	case c.ActionReason != "":
		c.Change.Actions = []string{"delete", "create"}
	case len(changed) > 0:
		c.Change.Actions = []string{"update"}
	default:
		c.Change.Actions = []string{"no-op"}
	}
	if c.replaces() {
		c.Change.AfterUnknown["id"] = true
	} else if id, ok := old.values["id"]; ok {
		after["id"] = id
	}
	return &c, nil
}

func sameValue(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func sortedObjects(m map[string]object) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func providerOf(o object) string {
	return strings.TrimSuffix(strings.TrimPrefix(o.provider, "provider[\""), "\"]")
}

func outputActions(before, after map[string]any) map[string]string {
	out := map[string]string{}
	for name, v := range after {
		old, ok := before[name]
		switch {
		case !ok:
			out[name] = "create"
		case reflect.DeepEqual(old, outputValue(v)) || sameValue(old, outputValue(v)):
			out[name] = "no-op"
		default:
			out[name] = "update"
		}
	}
	for name := range before {
		if _, ok := after[name]; !ok {
			out[name] = "delete"
		}
	}
	return out
}

func outputValue(v any) map[string]any {
	kind := "string"
	if _, ok := v.(string); !ok {
		kind = "dynamic"
	}
	return map[string]any{"value": v, "type": kind}
}

var reNeonAccess = regexp.MustCompile(`^module\.neon_access_([A-Za-z0-9_-]+)`)

// missingNeonProvider finds a Neon connection in state whose provider alias no
// .tf file of the working directory configures.
func missingNeonProvider(s *state) string {
	config := configuration()
	for _, addr := range s.addresses() {
		m := reNeonAccess.FindStringSubmatch(addr)
		if m == nil {
			continue
		}
		alias := regexp.MustCompile(`alias\s*=\s*"` + regexp.QuoteMeta(m[1]) + `"`)
		if !alias.MatchString(config) {
			return m[1]
		}
	}
	return ""
}

func (a *app) plan() (int, error) {
	if a.needsInit() {
		return exitError, nil
	}
	s, err := a.readState()
	if err != nil {
		return 0, err
	}
	doc, err := a.makePlan(s, a.args.destroy)
	if err != nil {
		return 0, err
	}
	if doc == nil {
		return exitError, nil
	}
	a.printPlan(s, doc)
	if a.stopped() {
		return a.fail("operation canceled", ""), nil
	}
	if a.args.out != "" {
		data, err := json.Marshal(doc)
		if err != nil {
			return 0, err
		}
		if err := os.WriteFile(a.args.out, data, 0o600); err != nil {
			return 0, err
		}
		if !a.args.json {
			fmt.Printf("\nSaved the plan to: %s\n", a.args.out)
		}
	}
	if a.args.detailed && doc.Applyable {
		return exitDiff, nil
	}
	return exitOK, nil
}

func (a *app) printPlan(s *state, doc *planDoc) {
	add, update, remove, imported := 0, 0, 0, 0
	for _, c := range doc.Changes {
		if c.is("create") || c.replaces() {
			add++
		}
		if c.is("update") {
			update++
		}
		if c.is("delete") || c.replaces() {
			remove++
		}
		if c.Change.Importing != nil {
			imported++
		}
	}
	if a.args.json {
		event("info", "version", "Terraform "+a.scenario.Version, map[string]any{"terraform": a.scenario.Version, "ui": "1.2"})
		for _, c := range doc.Drift {
			event("info", "resource_drift", c.Address+": Drift detected (update)", map[string]any{"change": map[string]any{"resource": resourceInfo(c), "action": "update"}})
		}
		for _, c := range doc.Changes {
			if c.is("no-op") || c.is("read") {
				continue
			}
			action := c.Change.Actions[0]
			if c.replaces() {
				action = "replace"
			}
			event("info", "planned_change", fmt.Sprintf("%s: Plan to %s", c.Address, action), map[string]any{"change": map[string]any{"resource": resourceInfo(c), "action": action}})
		}
		summary := fmt.Sprintf("Plan: %d to add, %d to change, %d to destroy.", add, update, remove)
		event("info", "change_summary", summary, map[string]any{"changes": map[string]any{"add": add, "change": update, "remove": remove, "import": imported, "operation": "plan"}})
		return
	}
	if a.args.refresh {
		for _, addr := range sortedObjects(s.objects()) {
			fmt.Printf("%s: Refreshing state... [id=%v]\n", addr, s.objects()[addr].values["id"])
		}
	}
	if !doc.Applyable {
		fmt.Println("\nNo changes. Your infrastructure matches the configuration.")
		return
	}
	fmt.Println("\nTerraform used the selected providers to generate the following execution\nplan.")
	fmt.Println("\nTerraform will perform the following actions:")
	for _, c := range doc.Changes {
		if c.is("no-op") || c.is("read") {
			continue
		}
		verb := map[string]string{"create": "created", "update": "updated in-place", "delete": "destroyed", "forget": "removed from the state"}[c.Change.Actions[0]]
		if c.replaces() {
			verb = "replaced"
		}
		fmt.Printf("\n  # %s will be %s\n", c.Address, verb)
	}
	fmt.Printf("\nPlan: %d to add, %d to change, %d to destroy.\n", add, update, remove)
}

func resourceInfo(c change) map[string]any {
	return map[string]any{
		"addr": c.Address, "module": c.ModuleAddress, "resource": c.Address, "implied_provider": "aws",
		"resource_type": c.Type, "resource_name": c.Name, "resource_key": c.Index,
	}
}

func (a *app) show() (int, error) {
	if len(a.args.positional) == 0 {
		s, err := a.readState()
		if err != nil {
			return 0, err
		}
		root, err := stateValues(s)
		if err != nil {
			return 0, err
		}
		return printJSON(map[string]any{"format_version": "1.0", "terraform_version": a.scenario.Version, "values": map[string]any{"root_module": root}})
	}
	doc, code, err := a.readPlan(a.args.positional[0])
	if doc == nil {
		return code, err
	}
	if !a.args.json {
		return exitOK, nil
	}
	changes := doc.Changes
	if changes == nil {
		changes = []change{}
	}
	return printJSON(map[string]any{
		"format_version": "1.2", "terraform_version": a.scenario.Version,
		"planned_values":   map[string]any{"root_module": map[string]any{}},
		"resource_changes": changes, "resource_drift": doc.Drift, "output_changes": doc.OutputOps,
		"applyable": doc.Applyable, "complete": len(a.args.targets) == 0, "errored": false,
	})
}

// stateValues is the state as show -json prints it: the root module's
// resources, and one child module for each module address.
func stateValues(s *state) (map[string]any, error) {
	root := map[string]any{}
	children := map[string]map[string]any{}
	var order []map[string]any
	objects := s.objects()
	for _, addr := range sortedObjects(objects) {
		parsed, err := parseAddress(addr)
		if err != nil {
			return nil, err
		}
		r := map[string]any{
			"address": addr, "mode": parsed.mode, "type": parsed.typ, "name": parsed.name,
			"provider_name": providerOf(objects[addr]), "values": objects[addr].values, "sensitive_values": map[string]any{},
		}
		if parsed.key != nil {
			r["index"] = parsed.key
		}
		into := root
		if parsed.module != "" {
			if into = children[parsed.module]; into == nil {
				into = map[string]any{"address": parsed.module}
				children[parsed.module] = into
				order = append(order, into)
			}
		}
		list, _ := into["resources"].([]map[string]any)
		into["resources"] = append(list, r)
	}
	if len(order) > 0 {
		root["child_modules"] = order
	}
	return root, nil
}

func (a *app) readPlan(name string) (*planDoc, int, error) {
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, a.fail("Failed to load plan file", err.Error()), nil
	}
	doc := &planDoc{}
	if err := json.Unmarshal(data, doc); err != nil {
		return nil, a.fail("Failed to read plan file", err.Error()), nil
	}
	return doc, exitOK, nil
}

func (a *app) apply() (int, error) {
	if a.needsInit() {
		return exitError, nil
	}
	s, err := a.readState()
	if err != nil {
		return 0, err
	}
	if len(a.args.positional) == 0 {
		return a.planAndApply(s, a.args.destroy)
	}
	doc, code, err := a.readPlan(a.args.positional[0])
	if doc == nil {
		return code, err
	}
	if doc.Lineage != s.Lineage || doc.Serial != s.Serial {
		return a.fail("Saved plan is stale", "The given plan file can no longer be applied because the state was changed by\nanother operation after the plan was created."), nil
	}
	if doc.NeedsNeon && os.Getenv(neonCredentials) == "" {
		return a.fail("No value for required variable", "The root module input variable \"neon_pg_credentials\" is ephemeral and was set\nwhen the plan was created, so it must be set again."), nil
	}
	return a.applyChanges(s, doc)
}

func (a *app) destroy() (int, error) {
	if a.needsInit() {
		return exitError, nil
	}
	s, err := a.readState()
	if err != nil {
		return 0, err
	}
	return a.planAndApply(s, true)
}

func (a *app) planAndApply(s *state, destroy bool) (int, error) {
	doc, err := a.makePlan(s, destroy)
	if err != nil {
		return 0, err
	}
	if doc == nil {
		return exitError, nil
	}
	a.printPlan(s, doc)
	return a.applyChanges(s, doc)
}

type step struct {
	change change
	action string // create, update, delete, forget
}

func steps(doc *planDoc) []step {
	var out []step
	for _, c := range doc.Changes {
		for _, action := range c.Change.Actions {
			if action != "no-op" && action != "read" {
				out = append(out, step{c, action})
			}
		}
	}
	if doc.Destroy {
		slices.Reverse(out)
	}
	return out
}

func (a *app) applyChanges(s *state, doc *planDoc) (int, error) {
	if a.args.json {
		event("info", "version", "Terraform "+a.scenario.Version, map[string]any{"terraform": a.scenario.Version, "ui": "1.2"})
	}
	for _, c := range doc.Changes {
		if c.PreviousAddress != "" {
			s.remove(c.PreviousAddress)
		}
		if c.PreviousAddress != "" || c.Change.Importing != nil {
			if err := s.put(c.Address, c.ProviderName, c.Change.Before); err != nil {
				return 0, err
			}
		}
	}

	added, updated, destroyed, failed := 0, 0, 0, false
	for _, st := range steps(doc) {
		if a.stopped() {
			break
		}
		if st.action == "forget" {
			s.remove(st.change.Address)
			continue
		}
		ok, err := a.applyStep(s, st)
		if err != nil {
			return 0, err
		}
		if !ok {
			failed = true
			break
		}
		switch st.action {
		case "create":
			added++
		case "update":
			updated++
		case "delete":
			destroyed++
		}
	}
	halted := a.stopped()
	if !failed && !halted {
		s.Outputs = map[string]any{}
		for name, v := range doc.Outputs {
			s.Outputs[name] = outputValue(v)
		}
	}

	if doc.Applyable {
		if a.rule.ErroredState {
			data, err := s.encode(a.scenario.Version)
			if err != nil {
				return 0, err
			}
			if err := os.WriteFile("errored.tfstate", data, 0o600); err != nil {
				return 0, err
			}
			a.diagnostic("Failed to save state", "Error saving state: failed to upload state: operation error S3: PutObject, AccessDenied", "")
			return a.fail("Failed to persist state to backend", "The error shown above has prevented Terraform from writing the updated state\nto the configured backend. The state was written to the file \"errored.tfstate\"\nin the current working directory."), nil
		}
		if err := a.saveState(s); err != nil {
			return 0, err
		}
	}
	if halted {
		return a.fail("execution halted", ""), nil
	}
	if failed {
		return exitError, nil
	}
	a.applySummary(doc.Destroy, added, updated, destroyed)
	return exitOK, nil
}

func (a *app) applySummary(destroy bool, added, updated, destroyed int) {
	message := fmt.Sprintf("Apply complete! Resources: %d added, %d changed, %d destroyed.", added, updated, destroyed)
	operation := "apply"
	if destroy {
		message = fmt.Sprintf("Destroy complete! Resources: %d destroyed.", destroyed)
		operation = "destroy"
	}
	if !a.args.json {
		fmt.Println("\n" + message)
		return
	}
	event("info", "change_summary", message, map[string]any{"changes": map[string]any{"add": added, "change": updated, "remove": destroyed, "import": 0, "operation": operation}})
	event("info", "outputs", "Outputs: 0", map[string]any{"outputs": map[string]any{}})
}

var (
	runningWords  = map[string]string{"create": "Creating", "update": "Modifying", "delete": "Destroying"}
	completeWords = map[string]string{"create": "Creation", "update": "Modifications", "delete": "Destruction"}
)

// applyStep makes one change. It reports false when that change failed.
func (a *app) applyStep(s *state, st step) (bool, error) {
	c := st.change
	hook := map[string]any{"resource": resourceInfo(c), "action": st.action}
	message := fmt.Sprintf("%s: %s...", c.Address, runningWords[st.action])
	if a.args.json {
		event("info", "apply_start", message, map[string]any{"hook": hook})
	} else {
		fmt.Println(message)
	}

	started := time.Now()
	if a.rule.WaitAt == c.Address {
		// An interrupt ends the wait; the resource in hand is still finished.
		a.pause()
	}
	hook["elapsed_seconds"] = int(time.Since(started).Seconds())
	if a.rule.FailAt == c.Address {
		summary := a.rule.FailSummary
		if summary == "" {
			summary = "creating the resource failed"
		}
		if a.args.json {
			event("error", "apply_errored", fmt.Sprintf("%s: %s errored after 0s", c.Address, completeWords[st.action]), map[string]any{"hook": hook})
		}
		a.diagnostic(summary, a.rule.FailDetail, c.Address)
		if a.rule.FailSaves != nil {
			return false, s.put(c.Address, c.ProviderName, a.rule.FailSaves)
		}
		return false, nil
	}

	id := c.Change.Before["id"]
	if st.action == "delete" {
		if !c.is("create", "delete") {
			s.remove(c.Address)
		}
	} else {
		values := copyValues(c.Change.After)
		for name := range c.Change.AfterUnknown {
			values[name] = "fake-" + name
		}
		if _, ok := values["id"]; !ok {
			values["id"] = "fake-id"
		}
		id = values["id"]
		if err := s.put(c.Address, c.ProviderName, values); err != nil {
			return false, err
		}
	}

	message = fmt.Sprintf("%s: %s complete after %ds [id=%v]", c.Address, completeWords[st.action], hook["elapsed_seconds"], id)
	if a.args.json {
		hook["id_key"], hook["id_value"] = "id", fmt.Sprint(id)
		event("info", "apply_complete", message, map[string]any{"hook": hook})
	} else {
		fmt.Println(message)
	}
	return true, nil
}
