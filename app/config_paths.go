package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"madappgang.com/meroku/yamledit"
)

// A path names a setting: keys joined by dots, with the name of a list entry or
// of a map's key in brackets, as in services[api].env_vars[LOG_LEVEL]. Text in
// brackets is literal up to the next ]. A name that this cannot hold is written
// as a JSON string: required_claims["team[role]"].

// pathStep is one name of a path.
type pathStep struct {
	name string
	// bracket is set for a name in brackets.
	bracket bool
}

func parseConfigPath(path string) ([]pathStep, error) {
	var steps []pathStep
	rest := path
	for rest != "" {
		if rest[0] == '[' {
			name, after, err := cutBracket(rest)
			if err != nil {
				return nil, err
			}
			steps = append(steps, pathStep{name, true})
			rest = after
			if rest != "" && rest[0] != '.' && rest[0] != '[' {
				return nil, fmt.Errorf("a dot or [ must follow ]")
			}
			continue
		}
		if rest[0] == '.' {
			if len(steps) == 0 {
				return nil, fmt.Errorf("it starts with a dot")
			}
			rest = rest[1:]
		}
		end := strings.IndexAny(rest, ".[")
		if end < 0 {
			end = len(rest)
		}
		if end == 0 {
			return nil, fmt.Errorf("a name is missing next to a dot")
		}
		steps = append(steps, pathStep{name: rest[:end]})
		rest = rest[end:]
	}
	if len(steps) == 0 {
		return nil, fmt.Errorf("it is empty")
	}
	return steps, nil
}

// cutBracket reads the name in the brackets that s starts with.
func cutBracket(s string) (name, after string, err error) {
	if strings.HasPrefix(s, "[\"") {
		dec := json.NewDecoder(strings.NewReader(s[1:]))
		if err := dec.Decode(&name); err != nil {
			return "", "", fmt.Errorf("the text after [ is not a complete JSON string")
		}
		after = s[1+dec.InputOffset():]
		if !strings.HasPrefix(after, "]") {
			return "", "", fmt.Errorf("a quoted name must end with \"]")
		}
		return name, after[1:], nil
	}
	end := strings.IndexByte(s, ']')
	if end < 0 {
		return "", "", fmt.Errorf("a [ has no ]")
	}
	if end == 1 {
		return "", "", fmt.Errorf("the brackets are empty")
	}
	return s[1:end], s[end+1:], nil
}

// bracketName is a name in brackets, in the form parseConfigPath reads back.
func bracketName(name string) string {
	if name == "" || name[0] == '"' || strings.ContainsRune(name, ']') || strings.ContainsFunc(name, unicode.IsControl) {
		quoted, err := marshalSchema(name)
		if err == nil {
			return "[" + string(quoted) + "]"
		}
	}
	return "[" + name + "]"
}

var plainConfigKey = regexp.MustCompile("^[A-Za-z0-9_-]+$")

// configPlace is a place in an env YAML.
type configPlace struct {
	// path names it with the names of list entries: services[api].cpu.
	path string
	// pattern names it as configFieldRules does: services[].cpu.
	pattern string
	// t is its declared type, nil below a key that the structs do not declare.
	t reflect.Type
	// secret is set for a secret value, and for everything below a key that
	// the structs do not declare.
	secret bool
	// unknown is set for a key that the structs do not declare.
	unknown bool
}

var configRoot = configPlace{t: reflect.TypeOf(Env{})}

func (p configPlace) isMap() bool {
	return p.t != nil && configFieldType(p.t).Kind() == reflect.Map
}

// isFreeForm reports whether the place holds data of someone else's format,
// such as an SNS filter policy.
func (p configPlace) isFreeForm() bool {
	return p.isMap() && configFieldType(p.t).Elem().Kind() == reflect.Interface
}

func (p configPlace) rule() fieldRule { return configFieldRules[p.pattern] }

// key returns the place of a key of the mapping at p.
func (p configPlace) key(name string) configPlace {
	child := configPlace{secret: p.secret, unknown: p.unknown}
	join := p.path + "." + name
	if p.path == "" {
		join = name
	}
	if p.isMap() || !plainConfigKey.MatchString(name) {
		join = p.path + bracketName(name)
	}
	child.path = join
	child.pattern = strings.TrimPrefix(p.pattern+"."+name, ".")

	if p.t == nil {
		return child
	}
	if p.isMap() {
		child.pattern = p.pattern + "{}"
		child.t = configFieldType(p.t).Elem()
		return child
	}
	if t, ok := configStruct(p.t); ok {
		if field, ok := fieldByYAMLName(t, name); ok {
			child.t = field.Type
			if list, isEntry := strings.CutSuffix(p.pattern, "[]"); isEntry && slices.Contains(configFieldRules[list].Identity, name) {
				// The name of an entry is shown also in a secret list.
				child.secret = false
			}
			child.secret = child.secret || child.rule().Secret
			return child
		}
	}
	child.unknown, child.secret = true, true
	return child
}

// last is the last key of the place.
func (p configPlace) last() string {
	return p.pattern[strings.LastIndexByte(p.pattern, '.')+1:]
}

// identityKey is the key that names an entry of the list at p, or "".
func (p configPlace) identityKey() string {
	if keys := p.rule().Identity; len(keys) > 0 {
		return keys[0]
	}
	return ""
}

// isNamedList reports whether p is a list whose entries have names.
func (p configPlace) isNamedList() bool { return p.identityKey() != "" }

// identity is the name of an entry of the list at p.
func (p configPlace) identity(entry yamlMapping) (string, bool) {
	flat := map[string]interface{}{}
	for _, key := range unionKeys(entry, yamlMapping{}) {
		flat[key], _ = entry.lookup(key)
	}
	return envEntryIdentity(yamledit.Keys(strings.Split(strings.ReplaceAll(p.pattern, "[]", ""), ".")...), flat)
}

// entry is the place of an entry of the list at p. index is used only for an
// entry without a name.
func (p configPlace) entry(entry yamlMapping, index int) configPlace {
	child := p.item(index)
	if name, ok := p.identity(entry); ok && p.isNamedList() {
		child.path = p.path + bracketName(name)
	}
	return child
}

func (p configPlace) item(index int) configPlace {
	child := configPlace{path: p.path + "[" + strconv.Itoa(index) + "]", pattern: p.pattern + "[]", secret: p.secret, unknown: p.unknown}
	if p.t != nil && configFieldType(p.t).Kind() == reflect.Slice {
		child.t = configFieldType(p.t).Elem()
	}
	return child
}

// configTree is the data of an env YAML while a change is worked out. Mappings
// are changed in place, so an entry of a list is known by its mapping whatever
// its name or position becomes.
type configTree struct {
	data   map[string]interface{}
	origin map[uintptr]originalEntry
}

// originalEntry is what is known of an entry that was there before the change.
type originalEntry struct {
	// entry keeps the mapping alive, so that its address stays its own.
	entry, before yamlMapping
	line          int
}

// newConfigTree makes a tree of a copy of data. text is the document that data
// was read from.
func newConfigTree(data map[string]interface{}, text []byte) (*configTree, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(text, &doc); err != nil {
		return nil, err
	}
	t := &configTree{origin: map[uintptr]originalEntry{}}
	t.data, _ = copyYAMLValue(data).(map[string]interface{})
	if t.data == nil {
		t.data = map[string]interface{}{}
	}
	if len(doc.Content) > 0 {
		t.record(t.data, data, doc.Content[0])
	}
	return t, nil
}

func (t *configTree) record(now, before interface{}, node *yaml.Node) {
	for node != nil && node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if a, ok := asYAMLMapping(now); ok {
		b, _ := asYAMLMapping(before)
		for _, key := range unionKeys(a, yamlMapping{}) {
			x, _ := a.lookup(key)
			y, _ := b.lookup(key)
			t.record(x, y, valueNode(node, key))
		}
		return
	}
	list, _ := now.([]interface{})
	old, _ := before.([]interface{})
	for i := range list {
		var item *yaml.Node
		line := 0
		if node != nil && node.Kind == yaml.SequenceNode && i < len(node.Content) {
			item = node.Content[i]
			line = item.Line
		}
		if entry, ok := asYAMLMapping(list[i]); ok {
			b, _ := asYAMLMapping(old[i])
			t.origin[mappingID(entry)] = originalEntry{entry, b, line}
		}
		t.record(list[i], old[i], item)
	}
}

// valueNode is the node of a key's value, or nil.
func valueNode(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

// mappingID tells a mapping from every other one that exists.
func mappingID(m yamlMapping) uintptr {
	if m.anyKeyed != nil {
		return reflect.ValueOf(m.anyKeyed).Pointer()
	}
	return reflect.ValueOf(m.stringKeyed).Pointer()
}

// findKey returns the value whose key has the given text, and the key itself:
// a key such as 1 or true is not a string in the data.
func (m yamlMapping) findKey(text string) (key, value interface{}, ok bool) {
	if value, ok = m.lookup(text); ok {
		return text, value, true
	}
	for key, value := range m.anyKeyed {
		if key != nil && scalarText(key) == text {
			return key, value, true
		}
	}
	return text, nil, false
}

// valueOf returns the value at key, or nil.
func (m yamlMapping) valueOf(key string) interface{} {
	value, _ := m.lookup(key)
	return value
}

// at returns the value at a key that findKey returned, or nil.
func (m yamlMapping) at(key interface{}) interface{} {
	if m.anyKeyed != nil {
		return m.anyKeyed[key]
	}
	name, _ := key.(string)
	return m.stringKeyed[name]
}

// raw returns the mapping as the YAML reader gave it.
func (m yamlMapping) raw() interface{} {
	if m.anyKeyed != nil {
		return m.anyKeyed
	}
	return m.stringKeyed
}

// deleteKey removes a key that findKey returned.
func (m yamlMapping) deleteKey(key interface{}) {
	if m.anyKeyed != nil {
		delete(m.anyKeyed, key)
		return
	}
	if name, ok := key.(string); ok {
		delete(m.stringKeyed, name)
	}
}

// put sets a key that findKey returned.
func (m yamlMapping) put(key, value interface{}) {
	if m.anyKeyed != nil {
		m.anyKeyed[key] = value
		return
	}
	if name, ok := key.(string); ok {
		m.stringKeyed[name] = value
	}
}

// entryPosition finds the entry with a name in the list at p, or -1. A list in
// which an entry has no name, or two have this one, is an ambiguous_entry
// error: the change could reach the wrong entry.
func (t *configTree) entryPosition(p configPlace, list []interface{}, name string) (int, error) {
	found := -1
	var same, nameless []int
	for i, raw := range list {
		entry, ok := asYAMLMapping(raw)
		if !ok {
			nameless = append(nameless, 0)
			continue
		}
		id, ok := p.identity(entry)
		switch {
		case !ok:
			nameless = append(nameless, t.origin[mappingID(entry)].line)
		case id == name:
			found = i
			same = append(same, t.origin[mappingID(entry)].line)
		}
	}
	key := strings.Join(p.rule().Identity, " and ")
	switch {
	case len(same) > 1:
		return -1, ambiguousEntryError(p.path+bracketName(name), same,
			fmt.Sprintf("%s has more than one entry with the %s %q.", p.path, key, name))
	case len(nameless) > 0:
		return -1, ambiguousEntryError(p.path, nameless,
			fmt.Sprintf("%s has an entry without %s, so its entries cannot be told apart.", p.path, key))
	}
	return found, nil
}

func ambiguousEntryError(path string, lines []int, message string) *toolError {
	lines = slices.DeleteFunc(lines, func(n int) bool { return n == 0 })
	if len(lines) > 0 {
		texts := make([]string, len(lines))
		for i, n := range lines {
			texts[i] = strconv.Itoa(n)
		}
		message += " See line " + strings.Join(texts, ", ") + " of the file."
	}
	return &toolError{
		Code:     codeAmbiguousEntry,
		Message:  message,
		Details:  map[string]interface{}{"path": path, "lines": lines},
		NextStep: "Correct the names in the file, then call again.",
	}
}

// pathOfSteps is the path of a position in data, as a path of the YAML editor
// names it. It stops at a list whose entries have no names.
func pathOfSteps(data map[string]interface{}, steps yamledit.Path) string {
	place := configRoot
	var value interface{} = data
	for _, step := range steps {
		if step.IsIndex {
			list, _ := value.([]interface{})
			if step.Index >= len(list) || !place.isNamedList() {
				return place.path
			}
			value = list[step.Index]
			entry, ok := asYAMLMapping(value)
			if !ok {
				return place.path
			}
			place = place.entry(entry, step.Index)
			continue
		}
		if place.isFreeForm() {
			return place.path
		}
		m, _ := asYAMLMapping(value)
		_, value, _ = m.findKey(step.Key)
		place = place.key(step.Key)
	}
	return place.path
}
