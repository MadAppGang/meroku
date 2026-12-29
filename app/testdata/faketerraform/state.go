package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strconv"
	"strings"
)

// state is Terraform's state document, version 4. Resources a test wrote by
// hand keep every field they had.
type state struct {
	Version          int              `json:"version"`
	TerraformVersion string           `json:"terraform_version"`
	Serial           int64            `json:"serial"`
	Lineage          string           `json:"lineage"`
	Outputs          map[string]any   `json:"outputs"`
	Resources        []map[string]any `json:"resources"`
}

func (a *app) stateFile() string {
	name := a.scenario.StateFile
	if name == "" {
		name = "terraform.tfstate"
	}
	return a.path(name)
}

func (a *app) readState() (*state, error) {
	s := &state{Version: 4, TerraformVersion: a.scenario.Version, Outputs: map[string]any{}}
	data, err := os.ReadFile(a.stateFile())
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("%s: %w", a.stateFile(), err)
	}
	if s.Outputs == nil {
		s.Outputs = map[string]any{}
	}
	return s, nil
}

// encode is the document as the next save writes it.
func (s *state) encode(version string) ([]byte, error) {
	s.Serial++
	if s.Lineage == "" {
		s.Lineage = randomID()
	}
	s.TerraformVersion = version
	if s.Resources == nil {
		s.Resources = []map[string]any{}
	}
	return json.MarshalIndent(s, "", "  ")
}

func (a *app) saveState(s *state) error {
	data, err := s.encode(a.scenario.Version)
	if err != nil {
		return err
	}
	return replaceFile(a.stateFile(), data)
}

func replaceFile(path string, data []byte) error {
	tmp := path + ".tmp" + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func randomID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// address is a parsed resource instance address.
type address struct {
	module string
	mode   string
	typ    string
	name   string
	key    any // nil, a string or a number
}

func parseAddress(text string) (address, error) {
	var parts []string
	depth, quoted, start := 0, false, 0
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == '[':
			depth++
		case c == ']':
			depth--
		case c == '.' && depth == 0:
			parts = append(parts, text[start:i])
			start = i + 1
		}
	}
	parts = append(parts, text[start:])

	a := address{mode: "managed"}
	var module []string
	for len(parts) >= 2 && parts[0] == "module" {
		module = append(module, parts[0]+"."+parts[1])
		parts = parts[2:]
	}
	a.module = strings.Join(module, ".")
	if len(parts) == 3 && parts[0] == "data" {
		a.mode = "data"
		parts = parts[1:]
	}
	if len(parts) != 2 {
		return a, fmt.Errorf("%q is not a resource address", text)
	}
	a.typ = parts[0]
	name, key, indexed := strings.Cut(parts[1], "[")
	a.name = name
	if indexed {
		key = strings.TrimSuffix(key, "]")
		var v any
		if err := json.Unmarshal([]byte(key), &v); err != nil {
			return a, fmt.Errorf("%q: index %s: %w", text, key, err)
		}
		a.key = v
	}
	return a, nil
}

func (a address) String() string {
	var b strings.Builder
	if a.module != "" {
		b.WriteString(a.module + ".")
	}
	if a.mode == "data" {
		b.WriteString("data.")
	}
	b.WriteString(a.typ + "." + a.name)
	if a.key != nil {
		k, _ := json.Marshal(a.key)
		b.WriteString("[" + string(k) + "]")
	}
	return b.String()
}

// object is one resource instance in state.
type object struct {
	address  string
	provider string
	values   map[string]any
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

func instances(resource map[string]any) []map[string]any {
	var out []map[string]any
	list, _ := resource["instances"].([]any)
	for _, i := range list {
		if m, ok := i.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func resourceAddress(resource, instance map[string]any) string {
	return address{
		module: text(resource["module"]), mode: text(resource["mode"]), typ: text(resource["type"]),
		name: text(resource["name"]), key: instance["index_key"],
	}.String()
}

// objects are the managed objects in state, by address.
func (s *state) objects() map[string]object {
	out := map[string]object{}
	for _, r := range s.Resources {
		if text(r["mode"]) == "data" {
			continue
		}
		for _, i := range instances(r) {
			o := object{address: resourceAddress(r, i), provider: text(r["provider"])}
			o.values, _ = i["attributes"].(map[string]any)
			out[o.address] = o
		}
	}
	return out
}

func (s *state) addresses() []string {
	var out []string
	for _, r := range s.Resources {
		for _, i := range instances(r) {
			out = append(out, resourceAddress(r, i))
		}
	}
	sort.Strings(out)
	return out
}

// remove takes one instance out and reports whether it was there.
func (s *state) remove(addr string) bool {
	found := false
	var kept []map[string]any
	for _, r := range s.Resources {
		var left []any
		for _, i := range instances(r) {
			if resourceAddress(r, i) == addr {
				found = true
				continue
			}
			left = append(left, i)
		}
		if len(left) > 0 {
			r["instances"] = left
			kept = append(kept, r)
		}
	}
	s.Resources = kept
	return found
}

func (s *state) put(addr, provider string, values map[string]any) error {
	parsed, err := parseAddress(addr)
	if err != nil {
		return err
	}
	s.remove(addr)
	instance := map[string]any{"schema_version": 0, "attributes": values}
	if parsed.key != nil {
		instance["index_key"] = parsed.key
	}
	for _, r := range s.Resources {
		if text(r["module"]) == parsed.module && text(r["mode"]) == parsed.mode && text(r["type"]) == parsed.typ && text(r["name"]) == parsed.name {
			list, _ := r["instances"].([]any)
			r["instances"] = append(list, instance)
			return nil
		}
	}
	r := map[string]any{
		"mode": parsed.mode, "type": parsed.typ, "name": parsed.name,
		"provider": fmt.Sprintf("provider[%q]", provider), "instances": []any{instance},
	}
	if parsed.module != "" {
		r["module"] = parsed.module
	}
	s.Resources = append(s.Resources, r)
	return nil
}

func (a *app) stateRead() (int, error) {
	if a.needsInit() {
		return exitError, nil
	}
	s, err := a.readState()
	if err != nil {
		return 0, err
	}
	if s.Lineage == "" {
		if a.args.command == "state pull" {
			return exitOK, nil
		}
		return a.fail("No state file was found!", "State management commands require a state file. Run this command\nin a directory where Terraform has been run or use the -state flag\nto point the command to a specific state location."), nil
	}
	switch a.args.command {
	case "state pull":
		data, err := json.MarshalIndent(s, "", "  ")
		if err != nil {
			return 0, err
		}
		fmt.Println(string(data))
	case "state list":
		for _, addr := range s.addresses() {
			if len(a.args.positional) == 0 || matchesAny(addr, a.args.positional) {
				fmt.Println(addr)
			}
		}
	case "state show":
		if len(a.args.positional) != 1 {
			return a.fail("Exactly one argument expected.", ""), nil
		}
		o, ok := s.objects()[a.args.positional[0]]
		if !ok {
			return a.fail("No instance found for the given address!", ""), nil
		}
		fmt.Printf("# %s:\nresource {\n", o.address)
		for _, k := range sortedKeys(o.values) {
			v, _ := json.Marshal(o.values[k])
			fmt.Printf("    %s = %s\n", k, v)
		}
		fmt.Println("}")
	}
	return exitOK, nil
}

func (a *app) stateWrite() (int, error) {
	if a.needsInit() {
		return exitError, nil
	}
	s, err := a.readState()
	if err != nil {
		return 0, err
	}
	if a.args.command == "state push" {
		return a.statePush(s)
	}
	removed := 0
	for _, addr := range s.addresses() {
		if matchesAny(addr, a.args.positional) && s.remove(addr) {
			fmt.Println("Removed " + addr)
			removed++
		}
	}
	if removed == 0 {
		return a.fail("Invalid target address", "No matching objects found. To view the available instances, use\n\"terraform state list\". Please modify the address to reference a specific\ninstance."), nil
	}
	if err := a.saveState(s); err != nil {
		return 0, err
	}
	fmt.Printf("Successfully removed %d resource instance(s).\n", removed)
	return exitOK, nil
}

func (a *app) statePush(current *state) (int, error) {
	if len(a.args.positional) != 1 {
		return a.fail("Exactly one argument expected.", ""), nil
	}
	var data []byte
	var err error
	if a.args.positional[0] == "-" {
		data, err = io.ReadAll(os.Stdin)
	} else {
		data, err = os.ReadFile(a.args.positional[0])
	}
	if err != nil {
		return 0, err
	}
	var next state
	if err := json.Unmarshal(data, &next); err != nil {
		return a.fail("Failed to read state", err.Error()), nil
	}
	if current.Lineage != "" && current.Lineage != next.Lineage {
		return a.fail("Failed to write state", fmt.Sprintf("cannot import state with lineage %q over unrelated state with lineage %q", next.Lineage, current.Lineage)), nil
	}
	if next.Serial < current.Serial {
		return a.fail("Failed to write state", fmt.Sprintf("cannot import state with serial %d over newer state with serial %d", next.Serial, current.Serial)), nil
	}
	return exitOK, replaceFile(a.stateFile(), data)
}

func (a *app) importResource() (int, error) {
	if a.needsInit() {
		return exitError, nil
	}
	if len(a.args.positional) != 2 {
		return a.fail("The import command expects two arguments.", ""), nil
	}
	s, err := a.readState()
	if err != nil {
		return 0, err
	}
	addr, id := a.args.positional[0], a.args.positional[1]
	if _, ok := s.objects()[addr]; ok {
		return a.fail("Resource already managed by Terraform", "Terraform is already managing a remote object for "+addr+"."), nil
	}
	values := map[string]any{}
	provider := ""
	for _, r := range a.scenario.Resources {
		if r.Address == addr {
			provider = r.providerName()
			for k, v := range r.Values {
				values[k] = v
			}
		}
	}
	if provider == "" {
		return a.fail(fmt.Sprintf("resource address %q does not exist in the configuration.", addr), ""), nil
	}
	values["id"] = id
	if err := s.put(addr, provider, values); err != nil {
		return 0, err
	}
	if err := a.saveState(s); err != nil {
		return 0, err
	}
	fmt.Printf("%s: Importing from ID %q...\n\nImport successful!\n", addr, id)
	return exitOK, nil
}

func (a *app) output() (int, error) {
	s, err := a.readState()
	if err != nil {
		return 0, err
	}
	return printJSON(s.Outputs)
}

// matchesAny reports whether addr is one of targets or lies inside one.
func matchesAny(addr string, targets []string) bool {
	for _, t := range targets {
		if rest, ok := strings.CutPrefix(addr, t); ok && (rest == "" || rest[0] == '.' || rest[0] == '[') {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
