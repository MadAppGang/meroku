package main

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
)

// containerDefinitionsAttribute is the attribute of a task definition with its
// containers, as a JSON text or a list.
const containerDefinitionsAttribute = "container_definitions"

// planContainers says what changes inside container_definitions, whose values
// nothing may show. It has names only.
type planContainers struct {
	// Changes is empty when both sides mean the same, such as after a change of
	// order, and nil when they were not compared.
	Changes []planContainerChange
	// NotCompared is why they were not: one of the constants below.
	NotCompared string
}

const (
	containersAfterUnknown = "after_unknown" // only the apply knows the new side
	containersNotReadable  = "not_readable"  // a side is no list of containers with a name each
)

// planContainerChange is one container that is added, removed or changed.
type planContainerChange struct {
	Name        string           `json:"name"`
	Action      string           `json:"action"`
	Environment *planNameChanges `json:"environment,omitempty"`
	Secrets     *planNameChanges `json:"secrets,omitempty"`
	// Fields are the names of the other settings that change.
	Fields []string `json:"fields,omitempty"`
}

const (
	containerAdded   = "added"
	containerRemoved = "removed"
	containerChanged = "changed"
)

// planNameChanges are the names of variables or of secrets.
type planNameChanges struct {
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
	Changed []string `json:"changed,omitempty"`
}

// containersOf compares the containers of a change whose values are not masked
// yet. It is nil for a resource without them.
func containersOf(rc ResourceChange) *planContainers {
	const name = containerDefinitionsAttribute
	unknown := hasTrue(rc.Change.AfterUnknown[name])
	if rc.Change.Before[name] == nil && rc.Change.After[name] == nil && !unknown {
		return nil
	}
	if unknown {
		return &planContainers{NotCompared: containersAfterUnknown}
	}
	before, okBefore := readContainers(rc.Change.Before[name])
	after, okAfter := readContainers(rc.Change.After[name])
	if !okBefore || !okAfter {
		return &planContainers{NotCompared: containersNotReadable}
	}
	return &planContainers{Changes: compareContainers(before, after)}
}

// readContainers are the containers of one side by name. A side that is not
// there has none.
func readContainers(v interface{}) (map[string]map[string]interface{}, bool) {
	out := map[string]map[string]interface{}{}
	if v == nil {
		return out, true
	}
	if text, ok := v.(string); ok {
		v = nil
		if json.Unmarshal([]byte(text), &v) != nil {
			return nil, false
		}
	}
	list, ok := v.([]interface{})
	if !ok {
		return nil, false
	}
	for _, entry := range list {
		c, _ := entry.(map[string]interface{})
		name, _ := c["name"].(string)
		if _, twice := out[name]; name == "" || twice {
			return nil, false
		}
		out[name] = c
	}
	return out, true
}

func compareContainers(before, after map[string]map[string]interface{}) []planContainerChange {
	out := []planContainerChange{}
	for _, name := range namesOfBoth(before, after) {
		old, was := before[name]
		now, is := after[name]
		c := planContainerChange{
			Name: name, Action: containerChanged,
			Environment: compareNamed(old["environment"], now["environment"]),
			Secrets:     compareNamed(old["secrets"], now["secrets"]),
		}
		switch {
		case !was:
			c.Action = containerAdded
		case !is:
			c.Action = containerRemoved
		default:
			for _, field := range namesOfBoth(old, now) {
				if field != "environment" && field != "secrets" && !reflect.DeepEqual(containerField(old, field), containerField(now, field)) {
					c.Fields = append(c.Fields, field)
				}
			}
			if c.Environment == nil && c.Secrets == nil && c.Fields == nil {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func namesOfBoth[T any](a, b map[string]T) []string {
	return slices.Compact(slices.Sorted(func(yield func(string) bool) {
		for _, m := range []map[string]T{a, b} {
			for name := range maps.Keys(m) {
				if !yield(name) {
					return
				}
			}
		}
	}))
}

// containerField is a setting of a container. ECS writes some settings into a
// definition that leaves them out, and those are the same as none.
func containerField(c map[string]interface{}, field string) interface{} {
	v := c[field]
	switch x := v.(type) {
	case []interface{}:
		if len(x) == 0 {
			return nil
		}
	case map[string]interface{}:
		if len(x) == 0 {
			return nil
		}
	case float64:
		if field == "cpu" && x == 0 {
			return nil
		}
	case bool:
		if field == "essential" && x {
			return nil
		}
	}
	return v
}

// compareNamed compares two lists of entries with a name each, whatever their
// order. It is nil when they are the same.
func compareNamed(before, after interface{}) *planNameChanges {
	old, now := entriesByName(before), entriesByName(after)
	var c planNameChanges
	for _, name := range namesOfBoth(old, now) {
		switch {
		case old[name] == nil:
			c.Added = append(c.Added, name)
		case now[name] == nil:
			c.Removed = append(c.Removed, name)
		case !reflect.DeepEqual(old[name], now[name]):
			c.Changed = append(c.Changed, name)
		}
	}
	if c.Added == nil && c.Removed == nil && c.Changed == nil {
		return nil
	}
	return &c
}

func entriesByName(v interface{}) map[string][]interface{} {
	out := map[string][]interface{}{}
	list, _ := v.([]interface{})
	for _, entry := range list {
		e, _ := entry.(map[string]interface{})
		name, _ := e["name"].(string)
		out[name] = append(out[name], entry)
	}
	return out
}

// containers masks the names in c, in place.
func (m *textMask) containers(c *planContainers) {
	if c == nil {
		return
	}
	names := func(list []string) {
		for i := range list {
			list[i] = m.wholeValue(list[i])
		}
	}
	for i := range c.Changes {
		change := &c.Changes[i]
		change.Name = m.wholeValue(change.Name)
		names(change.Fields)
		for _, n := range []*planNameChanges{change.Environment, change.Secrets} {
			if n != nil {
				names(n.Added)
				names(n.Removed)
				names(n.Changed)
			}
		}
	}
}
