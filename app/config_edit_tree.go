package main

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"madappgang.com/meroku/yamledit"
)

// undeclaredRefusals are settings that the config structs do not have, because
// generate refuses them.
var undeclaredRefusals = map[string]string{
	"workload.log_retention_days": "meroku generate refuses it; use log_retention_days or workload.backend_log_retention_days",
}

// checkArguments checks the change against the schema of its group and turns
// the values to set into the types the YAML has.
func (e *configEdit) checkArguments() error {
	c := e.change
	node, err := configGroupNode(c.Group)
	if err != nil {
		return invalidArguments("", "%v", err)
	}
	if len(c.Set) == 0 && len(c.Unset) == 0 && len(c.Rename) == 0 {
		return invalidArguments("", "The call changes nothing. It needs at least one of set, unset and rename.")
	}
	for _, key := range sortedKeys(c.Set) {
		if err := checkTopLevelKey(c.Group, key); err != nil {
			return err
		}
	}
	paths := slices.Clone(c.Unset)
	for _, r := range c.Rename {
		paths = append(paths, r.Path)
	}
	for _, path := range paths {
		steps, err := parseConfigPath(path)
		if err != nil {
			return invalidArguments(path, "%q is not a path: %v.", path, err)
		}
		if err := checkTopLevelKey(c.Group, steps[0].name); err != nil {
			return err
		}
	}
	if len(c.Set) == 0 {
		return nil
	}
	set, err := checkedValue(configRoot, node, c.Set)
	if err != nil {
		return err
	}
	m, _ := asYAMLMapping(set)
	e.set = keyedByText(m)
	return nil
}

func checkTopLevelKey(group configGroup, key string) error {
	if reason := configFieldRules[key].Refused; reason != "" {
		return fieldRefusedError(key, reason)
	}
	owner, known := configGroupOf(key)
	switch {
	case !known:
		return &toolError{Code: codeUnknownPath, Message: fmt.Sprintf("There is no setting %q.", key), Details: map[string]interface{}{"path": key}}
	case owner != group:
		e := invalidArguments(key, "%s belongs to the group %s, not to %s.", key, owner, group)
		e.NextStep = "Call config_set_" + string(owner) + "."
		return e
	}
	return nil
}

func fieldRefusedError(path, reason string) *toolError {
	return &toolError{Code: codeFieldRefused, Message: fmt.Sprintf("%s cannot be changed here: %s.", path, reason),
		Details: map[string]interface{}{"path": path}}
}

func missingRequiredError(path string, missing []string) *toolError {
	return &toolError{
		Code:    codeMissingRequired,
		Message: fmt.Sprintf("The new entry %s needs %s.", path, strings.Join(missing, ", ")),
		Details: map[string]interface{}{"path": path, "fields": missing},
	}
}

// checkedValue checks a value for the setting at p against its schema and
// returns it with the types that YAML data has. An error never quotes the
// value.
func checkedValue(p configPlace, node *schemaNode, v interface{}) (interface{}, error) {
	if v == nil {
		return nil, invalidArguments(p.path, "%s is null. To remove a setting, name it in unset.", p.path)
	}
	if text, ok := v.(string); ok && strings.Contains(text, redactedMarker) {
		return nil, invalidArguments(p.path, "%s has the mark %s, which stands for a value that is not shown. Send the real value or leave the setting out.", p.path, redactedMarker)
	}
	if len(node.AnyOf) > 0 {
		for _, option := range node.AnyOf {
			if out, err := checkedValue(p, option, v); err == nil {
				return out, nil
			}
		}
		return nil, wrongTypeError(p, "text or a list of text")
	}

	switch node.Type {
	case "object":
		m, ok := asYAMLMapping(v)
		if !ok {
			return nil, wrongTypeError(p, "an object")
		}
		return checkedObject(p, node, m)
	case "array":
		list, ok := v.([]interface{})
		if !ok {
			return nil, wrongTypeError(p, "a list")
		}
		return checkedList(p, node, list)
	case "boolean":
		if _, ok := v.(bool); !ok {
			return nil, wrongTypeError(p, "true or false")
		}
		return v, nil
	case "string":
		text, ok := v.(string)
		if !ok {
			return nil, wrongTypeError(p, "text")
		}
		return v, checkText(p, node, text)
	case "integer", "number":
		return checkedNumber(p, node, v)
	}
	return nil, fmt.Errorf("no check for the setting %s", p.path)
}

func wrongTypeError(p configPlace, want string) *toolError {
	return invalidArguments(p.path, "%s must be %s.", p.path, want)
}

func checkText(p configPlace, node *schemaNode, text string) error {
	if len(node.Enum) > 0 && !inEnum(node, text) {
		return wrongTypeError(p, enumText(node))
	}
	if node.Pattern == "" {
		return nil
	}
	pattern, err := regexp.Compile(node.Pattern)
	if err != nil {
		return err
	}
	if !pattern.MatchString(text) {
		return invalidArguments(p.path, "%s must match %s.", p.path, node.Pattern)
	}
	return nil
}

func checkedNumber(p configPlace, node *schemaNode, v interface{}) (interface{}, error) {
	n, ok := numberOf(v)
	switch {
	case !ok && node.Type == "number":
		return nil, wrongTypeError(p, "a number")
	case !ok, node.Type == "integer" && n != math.Trunc(n):
		return nil, wrongTypeError(p, "a whole number")
	case node.Minimum != nil && n < *node.Minimum, node.Maximum != nil && n > *node.Maximum:
		return nil, wrongTypeError(p, rangeText(node))
	case len(node.Enum) > 0 && !inEnum(node, scalarText(n)):
		return nil, wrongTypeError(p, enumText(node))
	}
	return yamlNumber(n), nil
}

func inEnum(node *schemaNode, text string) bool {
	return slices.ContainsFunc(node.Enum, func(v any) bool { return scalarText(v) == text })
}

func enumText(node *schemaNode) string {
	values := make([]string, len(node.Enum))
	for i, v := range node.Enum {
		values[i] = scalarText(v)
	}
	return orList(values)
}

func rangeText(node *schemaNode) string {
	switch {
	case node.Maximum == nil:
		return "at least " + scalarText(*node.Minimum)
	case node.Minimum == nil:
		return "at most " + scalarText(*node.Maximum)
	}
	return "from " + scalarText(*node.Minimum) + " to " + scalarText(*node.Maximum)
}

func numberOf(v interface{}) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

// yamlNumber is a number as the YAML reader gives it.
func yamlNumber(n float64) interface{} {
	if n == math.Trunc(n) && math.Abs(n) < 1<<53 {
		return int(n)
	}
	return n
}

func checkedObject(p configPlace, node *schemaNode, m yamlMapping) (interface{}, error) {
	out := map[interface{}]interface{}{}
	for _, key := range unionKeys(m, yamlMapping{}) {
		value := m.valueOf(key)
		child := p.key(key)
		var err error
		switch allowed := node.AdditionalProperties.(type) {
		case *schemaNode:
			if key == "" {
				return nil, invalidArguments(p.path, "%s has an empty name.", p.path)
			}
			out[key], err = checkedValue(child, allowed, value)
		case bool:
			if allowed {
				out[key], err = freeFormValue(p, value)
				break
			}
			field := node.property(key)
			if field == nil {
				return nil, unknownPropertyError(child, node)
			}
			out[key], err = checkedValue(child, field, value)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (n *schemaNode) property(name string) *schemaNode {
	for _, field := range n.Properties {
		if field.Name == name {
			return field.Schema
		}
	}
	return nil
}

func unknownPropertyError(p configPlace, node *schemaNode) *toolError {
	if reason := refusalOfPlace(p); reason != "" {
		return fieldRefusedError(p.path, reason)
	}
	names := make([]string, len(node.Properties))
	for i, field := range node.Properties {
		names[i] = field.Name
	}
	return invalidArguments(p.path, "There is no setting %s. The settings there are: %s.", p.path, strings.Join(names, ", "))
}

func refusalOfPlace(p configPlace) string {
	if reason := p.rule().Refused; reason != "" {
		return reason
	}
	return undeclaredRefusals[p.pattern]
}

// freeFormValue converts data of a foreign format. null has a meaning there.
func freeFormValue(p configPlace, v interface{}) (interface{}, error) {
	if m, ok := asYAMLMapping(v); ok {
		out := map[interface{}]interface{}{}
		for _, key := range unionKeys(m, yamlMapping{}) {
			value, err := freeFormValue(p, m.valueOf(key))
			if err != nil {
				return nil, err
			}
			out[key] = value
		}
		return out, nil
	}
	if list, ok := v.([]interface{}); ok {
		out := make([]interface{}, len(list))
		for i := range list {
			value, err := freeFormValue(p, list[i])
			if err != nil {
				return nil, err
			}
			out[i] = value
		}
		return out, nil
	}
	if n, ok := numberOf(v); ok {
		return yamlNumber(n), nil
	}
	if text, ok := v.(string); ok && strings.Contains(text, redactedMarker) {
		return nil, invalidArguments(p.path, "%s has the mark %s, which stands for a value that is not shown.", p.path, redactedMarker)
	}
	return v, nil
}

func checkedList(p configPlace, node *schemaNode, list []interface{}) (interface{}, error) {
	if p.isNamedList() {
		return checkedEntries(p, node, list)
	}
	out := make([]interface{}, len(list))
	for i, raw := range list {
		place := p.item(i)
		value, err := checkedValue(place, node.Items, raw)
		if err != nil {
			return nil, err
		}
		if m, ok := asYAMLMapping(value); ok {
			if missing := missingKeys(node.Items.Required, m); len(missing) > 0 {
				return nil, missingRequiredError(place.path, missing)
			}
		}
		out[i] = value
	}
	return out, nil
}

// checkedEntries checks a list whose entries are merged by their names.
func checkedEntries(p configPlace, node *schemaNode, list []interface{}) (interface{}, error) {
	if len(list) == 0 {
		return nil, invalidArguments(p.path, "%s: an empty list changes nothing here; use unset to remove entries or the key.", p.path)
	}
	keys := strings.Join(p.rule().Identity, " and ")
	out := make([]interface{}, len(list))
	seen := map[string]bool{}
	for i, raw := range list {
		place := p.item(i)
		entry, ok := asYAMLMapping(raw)
		if !ok {
			return nil, wrongTypeError(place, "an object")
		}
		name, ok := p.identity(entry)
		switch {
		case !ok && isDerivedIdentityList(p.pattern):
			return nil, invalidArguments(place.path, "%s needs name, detail_type or detail_type_prefix, which tell the entries of the list apart.", place.path)
		case !ok:
			return nil, invalidArguments(place.path, "%s needs %s, which tells the entries of the list apart.", place.path, keys)
		case seen[name]:
			return nil, invalidArguments(p.path, "%s has two entries with one %s.", p.path, keys)
		}
		seen[name] = true
		value, err := checkedValue(p.entry(entry, i), node.Items, raw)
		if err != nil {
			return nil, err
		}
		out[i] = value
	}
	return out, nil
}

func missingKeys(required []string, m yamlMapping) []string {
	var missing []string
	for _, key := range required {
		if m.valueOf(key) == nil {
			missing = append(missing, key)
		}
	}
	return missing
}

// configTarget is a setting that a path leads to.
type configTarget struct {
	place configPlace
	steps yamledit.Path
	value interface{}
	// holder has the setting, or the list it is an entry of, under key.
	holder yamlMapping
	key    interface{}
	// list is set for an entry of a list, which is at index.
	list  *configPlace
	index int
}

func (t *configTree) resolve(path string) (configTarget, error) {
	at := configTarget{place: configRoot, value: t.data}
	steps, err := parseConfigPath(path)
	if err != nil {
		return at, invalidArguments(path, "%q is not a path: %v.", path, err)
	}
	for _, step := range steps {
		if at.place.isFreeForm() {
			return at, invalidArguments(path, "%s has no settings of its own. Send it as a whole in set.", at.place.path)
		}
		if m, ok := asYAMLMapping(at.value); ok {
			key, value, found := m.findKey(step.name)
			place := at.place.key(step.name)
			if !found {
				if reason := refusalOfPlace(place); reason != "" {
					return at, fieldRefusedError(place.path, reason)
				}
				return at, unknownPathError(path, place.path)
			}
			at = configTarget{place: place, steps: at.steps.Append(yamledit.Key(step.name)), value: value, holder: m, key: key}
			continue
		}
		list, ok := at.value.([]interface{})
		if !ok {
			return at, unknownPathError(path, at.place.key(step.name).path)
		}
		if at, err = t.resolveEntry(at, path, step, list); err != nil {
			return at, err
		}
	}
	return at, nil
}

func (t *configTree) resolveEntry(at configTarget, path string, step pathStep, list []interface{}) (configTarget, error) {
	place := at.place
	if !place.isNamedList() {
		return at, invalidArguments(path, "The entries of %s have no names. Send the whole list in set.", place.path)
	}
	if !step.bracket {
		return at, invalidArguments(path, "%s is a list. Name an entry in brackets, as in %s[%s].", place.path, place.path, step.name)
	}
	i, err := t.entryPosition(place, list, step.name)
	if err != nil {
		return at, err
	}
	if i < 0 {
		return at, unknownPathError(path, place.path+bracketName(step.name))
	}
	entry, _ := asYAMLMapping(list[i])
	return configTarget{
		place: place.entry(entry, i), steps: at.steps.Append(yamledit.Index(i)), value: list[i],
		holder: at.holder, key: at.key, list: &place, index: i,
	}, nil
}

func unknownPathError(path, missing string) *toolError {
	return &toolError{Code: codeUnknownPath, Message: missing + " is not in the file.", Details: map[string]interface{}{"path": path},
		NextStep: "Read the settings with config_get. Entries are named in brackets, as in services[api]."}
}

// unset removes a setting and returns its path as answers write it.
func (t *configTree) unset(path string) (string, error) {
	at, err := t.resolve(path)
	if err != nil {
		return "", err
	}
	if at.list != nil {
		list, _ := at.holder.at(at.key).([]interface{})
		at.holder.put(at.key, slices.Delete(slices.Clone(list), at.index, at.index+1))
		return at.place.path, nil
	}
	parent, isEntry := strings.CutSuffix(strings.TrimSuffix(at.place.pattern, "."+at.place.last()), "[]")
	if isEntry && !isDerivedIdentityList(parent) && slices.Contains(configFieldRules[parent].Identity, at.place.last()) {
		return "", invalidArguments(path, "%s is the name of a list entry. Use rename to change it, or unset the entry.", at.place.path)
	}
	at.holder.deleteKey(at.key)
	return at.place.path, nil
}

// rename gives a list entry another name and returns the edits that do the same
// in the text.
func (t *configTree) rename(r renameEntry) ([]yamledit.Edit, error) {
	at, err := t.resolve(r.Path)
	if err != nil {
		return nil, err
	}
	if at.list == nil {
		return nil, invalidArguments(r.Path, "%s is not an entry of a list with names, so it cannot be renamed.", at.place.path)
	}
	keys := at.list.rule().Identity
	values := []string{r.To}
	if len(keys) > 1 {
		if values = strings.Split(r.To, "/"); len(values) != len(keys) {
			return nil, invalidArguments(r.Path, "The new name of %s must have the form %s.", at.place.path, strings.Join(keys, "/"))
		}
	}
	entryType, _ := configStruct(at.place.t)
	for i, key := range keys {
		field, ok := fieldByYAMLName(entryType, key)
		if !ok {
			return nil, fmt.Errorf("the entries of %s have no key %s", at.list.pattern, key)
		}
		if values[i] == "" {
			return nil, invalidArguments(r.Path, "The new name of %s is empty.", at.place.path)
		}
		if _, err := checkedValue(at.place.key(key), configSchemaNode(at.place.pattern+"."+key, field.Type), values[i]); err != nil {
			return nil, err
		}
	}

	entry, _ := asYAMLMapping(at.value)
	if old, _ := at.list.identity(entry); old == r.To {
		return nil, nil
	}
	list, _ := at.holder.at(at.key).([]interface{})
	taken, err := t.entryPosition(*at.list, list, r.To)
	if err != nil {
		return nil, err
	}
	if taken >= 0 {
		return nil, invalidArguments(r.Path, "%s already has an entry %s.", at.list.path, r.To)
	}
	var edits []yamledit.Edit
	for i, key := range keys {
		if text, _ := identityText(entry.valueOf(key)); text == values[i] {
			continue
		}
		entry.put(key, values[i])
		edits = append(edits, yamledit.Edit{Op: yamledit.Set, Path: at.steps.Append(yamledit.Key(key)), Value: values[i]})
	}
	return edits, nil
}

// set merges checked values into m, the mapping at p. removed are the paths the
// same change unsets.
func (t *configTree) set(p configPlace, m yamlMapping, values map[string]interface{}, removed map[string]bool) error {
	for _, name := range sortedKeys(values) {
		value := values[name]
		place := p.key(name)
		if removed[place.path] {
			return setAndUnsetError(place.path)
		}
		key, old, _ := m.findKey(name)
		if mapping, ok := asYAMLMapping(value); ok && !place.isFreeForm() {
			target, exists := asYAMLMapping(old)
			if !exists {
				target = newYAMLMapping()
				m.put(key, target.anyKeyed)
			}
			if err := t.set(place, target, keyedByText(mapping), removed); err != nil {
				return err
			}
			if !exists {
				if err := requireNewKeys(place, target); err != nil {
					return err
				}
			}
			continue
		}
		if place.isNamedList() {
			entries, _ := value.([]interface{})
			list, err := t.setEntries(place, old, entries, removed)
			if err != nil {
				return err
			}
			m.put(key, list)
			continue
		}
		m.put(key, value)
	}
	return nil
}

func setAndUnsetError(path string) *toolError {
	return invalidArguments(path, "%s is in both set and unset.", path)
}

func newYAMLMapping() yamlMapping {
	return yamlMapping{anyKeyed: map[interface{}]interface{}{}}
}

func keyedByText(m yamlMapping) map[string]interface{} {
	out := map[string]interface{}{}
	for _, key := range unionKeys(m, yamlMapping{}) {
		out[key] = m.valueOf(key)
	}
	return out
}

// setEntries merges entries into the list at p by name. A new one goes to the
// end.
func (t *configTree) setEntries(p configPlace, current interface{}, entries []interface{}, removed map[string]bool) ([]interface{}, error) {
	old, _ := current.([]interface{})
	list := slices.Clone(old)
	for _, raw := range entries {
		wanted, _ := asYAMLMapping(raw)
		name, _ := p.identity(wanted)
		place := p.entry(wanted, 0)
		if removed[place.path] {
			return nil, setAndUnsetError(place.path)
		}
		i, err := t.entryPosition(p, old, name)
		if err != nil {
			return nil, err
		}
		values := keyedByText(wanted)
		if i < 0 {
			target := newYAMLMapping()
			if err := t.set(place, target, values, removed); err != nil {
				return nil, err
			}
			if err := requireNewKeys(place, target); err != nil {
				return nil, err
			}
			list = append(list, target.anyKeyed)
			continue
		}
		target, _ := asYAMLMapping(old[i])
		for _, key := range p.rule().Identity {
			if target.has(key) {
				// It matched, so it is the same name, perhaps written as a number.
				delete(values, key)
			}
		}
		if err := t.set(place, target, values, removed); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// requireNewKeys refuses a mapping that the change created without the keys it
// cannot do without.
func requireNewKeys(p configPlace, m yamlMapping) error {
	t, ok := configStruct(p.t)
	if !ok {
		return nil
	}
	var required []string
	for i := 0; i < t.NumField(); i++ {
		if name := yamlFieldName(t.Field(i)); configFieldRules[p.pattern+"."+name].RequiredNew {
			required = append(required, name)
		}
	}
	if missing := missingKeys(required, m); len(missing) > 0 {
		return missingRequiredError(p.path, missing)
	}
	return nil
}

// changes lists what differs from before, the data the tree was made from. The
// values are masked.
func (t *configTree) changes(before map[string]interface{}) []valueChange {
	c := configComparison{tree: t, found: []valueChange{}}
	c.compare(configRoot, before, t.data)
	return c.found
}

type configComparison struct {
	tree  *configTree
	found []valueChange
}

func (c *configComparison) add(p configPlace, before, after interface{}, wasThere, isThere bool) {
	change := valueChange{Path: p.path}
	if wasThere {
		shown := p.shown(before)
		change.Before = &shown
	}
	if isThere {
		shown := p.shown(after)
		change.After = &shown
	}
	c.found = append(c.found, change)
}

func (c *configComparison) compare(p configPlace, before, after interface{}) {
	if reflect.DeepEqual(plainValue(before), plainValue(after)) {
		return
	}
	a, okA := asYAMLMapping(before)
	b, okB := asYAMLMapping(after)
	if okA && okB && !p.isFreeForm() {
		for _, key := range allKeys(a, b) {
			_, was, wasThere := a.findKey(key)
			_, now, isThere := b.findKey(key)
			child := p.key(key)
			if wasThere && isThere {
				c.compare(child, was, now)
				continue
			}
			c.add(child, was, now, wasThere, isThere)
		}
		return
	}
	listA, okA := before.([]interface{})
	listB, okB := after.([]interface{})
	if okA && okB && p.isNamedList() {
		c.entries(p, listA, listB)
		return
	}
	c.add(p, before, after, true, true)
}

func (c *configComparison) entries(p configPlace, before, after []interface{}) {
	matched := map[uintptr]yamlMapping{}
	for _, raw := range after {
		entry, ok := asYAMLMapping(raw)
		if !ok {
			continue
		}
		if origin, ok := c.tree.origin[mappingID(entry)]; ok {
			matched[mappingID(origin.before)] = entry
		}
	}
	for i, raw := range before {
		old, ok := asYAMLMapping(raw)
		if !ok {
			continue
		}
		entry, kept := matched[mappingID(old)]
		if !kept {
			c.add(p.entry(old, i), raw, nil, true, false)
			continue
		}
		c.compare(p.entry(entry, i), old.raw(), entry.raw())
	}
	for i, raw := range after {
		entry, ok := asYAMLMapping(raw)
		if !ok {
			continue
		}
		if _, old := c.tree.origin[mappingID(entry)]; !old {
			c.add(p.entry(entry, i), nil, raw, false, true)
		}
	}
}

// allKeys returns the texts of the keys of both mappings.
func allKeys(a, b yamlMapping) []string {
	keys := unionKeys(a, b)
	for _, m := range []yamlMapping{a, b} {
		for key := range m.anyKeyed {
			if _, ok := key.(string); !ok && key != nil {
				keys = append(keys, scalarText(key))
			}
		}
	}
	sort.Strings(keys)
	return slices.Compact(keys)
}
