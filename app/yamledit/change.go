package yamledit

import (
	"fmt"
	"sort"

	"gopkg.in/yaml.v3"
)

// change is what the edits of one call do at one place and below it.
type change struct {
	set      bool
	value    interface{} // normalized data, or *moved
	isNew    bool        // an entry with data must not be there
	remove   bool
	moved    *moved // the entry leaves for another place
	keys     map[string]*change
	items    map[int]*change
	inserted map[int][]interface{} // new entries before a list position
}

// moved is a block that keeps its own text.
type moved struct {
	from   Path
	data   interface{}
	parent *yaml.Node
	index  int
	asData bool // the target cannot hold the text, so the value is written anew
}

func (c *change) isLeaf() bool { return c.set || c.remove }

func (c *change) hasChildren() bool {
	return len(c.keys) > 0 || len(c.items) > 0 || len(c.inserted) > 0
}

func (c *change) child(s Step) *change {
	if s.IsIndex {
		if c.items == nil {
			c.items = map[int]*change{}
		}
		if c.items[s.Index] == nil {
			c.items[s.Index] = &change{}
		}
		return c.items[s.Index]
	}
	if c.keys == nil {
		c.keys = map[string]*change{}
	}
	if c.keys[s.Key] == nil {
		c.keys[s.Key] = &change{}
	}
	return c.keys[s.Key]
}

// collect merges the edits into one tree and refuses edits that touch the same
// place.
func (d *document) collect(edits []Edit) *change {
	root := &change{}
	for _, e := range edits {
		if len(e.Path) == 0 {
			fail(&PathError{Path: e.Path, Reason: "the path is empty"})
		}
		switch e.Op {
		case Set, Insert:
			value, err := normalize(e.Value)
			if err != nil {
				fail(&PathError{Path: e.Path, Reason: err.Error()})
			}
			d.collectValue(root, e.Path, value, e.Op == Insert)
		case Remove:
			c := reach(root, e.Path)
			c.claim(e.Path)
			c.remove = true
		case Move:
			d.collectMove(root, e)
		default:
			fail(&PathError{Path: e.Path, Reason: "unknown operation"})
		}
	}
	return root
}

// reach walks to the change at p.
func reach(root *change, p Path) *change {
	c := root
	for i, s := range p {
		if c.isLeaf() {
			fail(&PathError{Path: p, Reason: fmt.Sprintf("another edit already changes %s", p[:i])})
		}
		c = c.child(s)
	}
	return c
}

func (c *change) claim(p Path) {
	if c.isLeaf() || c.hasChildren() {
		fail(&PathError{Path: p, Reason: "two edits change this place"})
	}
}

func (d *document) collectValue(root *change, p Path, value interface{}, isNew bool) {
	last := p[len(p)-1]
	if isNew && last.IsIndex {
		list := reach(root, p[:len(p)-1])
		if list.isLeaf() {
			fail(&PathError{Path: p, Reason: "two edits change this place"})
		}
		if list.inserted == nil {
			list.inserted = map[int][]interface{}{}
		}
		list.inserted[last.Index] = append(list.inserted[last.Index], value)
		return
	}
	c := reach(root, p)
	c.claim(p)
	c.set, c.value, c.isNew = true, value, isNew
}

func (d *document) collectMove(root *change, e Edit) {
	if len(e.From) == 0 {
		fail(&PathError{Path: e.Path, Reason: "a move needs the place the entry is at now"})
	}
	parent, index, ok := d.find(e.From)
	if !ok {
		fail(&PathError{Path: e.From, Reason: "does not exist"})
	}
	data, ok := dataAt(d.data, e.From)
	if !ok {
		fail(&PathError{Path: e.From, Reason: "does not exist"})
	}
	m := &moved{from: e.From, data: data, parent: parent, index: index, asData: parent.Style&yaml.FlowStyle != 0}
	source := reach(root, e.From)
	source.claim(e.From)
	source.remove, source.moved = true, m
	d.collectValue(root, e.Path, m, true)
}

func dataAt(v interface{}, p Path) (interface{}, bool) {
	for _, s := range p {
		switch x := v.(type) {
		case anyMap:
			key, ok := findKey(x, s.Key)
			if s.IsIndex || !ok {
				return nil, false
			}
			v = x[key]
		case []interface{}:
			if !s.IsIndex || s.Index < 0 || s.Index >= len(x) {
				return nil, false
			}
			v = x[s.Index]
		default:
			return nil, false
		}
	}
	return v, true
}

func plainData(v interface{}) interface{} {
	if m, ok := v.(*moved); ok {
		return m.data
	}
	return v
}

// applyToData returns old with the change applied, and refuses a change that
// does not fit. old is not modified.
func (c *change) applyToData(old interface{}, exists bool, at Path) interface{} {
	if c.set {
		if c.isNew && exists && !(isMoved(c.value) && isEmptyValue(old)) {
			fail(&PathError{Path: at, Reason: "already exists"})
		}
		return plainData(c.value)
	}
	if !c.hasChildren() {
		return old
	}
	if len(c.keys) > 0 {
		if len(c.items) > 0 || len(c.inserted) > 0 {
			fail(&PathError{Path: at, Reason: "the edits use it as a map and as a list"})
		}
		return c.applyToMap(old, at)
	}
	return c.applyToList(old, at)
}

func isMoved(v interface{}) bool {
	_, ok := v.(*moved)
	return ok
}

func (c *change) applyToMap(old interface{}, at Path) interface{} {
	was, isMap := old.(anyMap)
	if !isMap && old != nil {
		fail(&PathError{Path: at, Reason: "is not a map"})
	}
	now := make(anyMap, len(was)+len(c.keys))
	for k, v := range was {
		now[k] = v
	}
	for text, child := range c.keys {
		key, exists := findKey(was, text)
		next := at.Append(Key(text))
		if child.remove {
			if !exists {
				fail(&PathError{Path: next, Reason: "does not exist"})
			}
			delete(now, key)
			continue
		}
		now[key] = child.applyToData(was[key], exists, next)
	}
	return now
}

func (c *change) applyToList(old interface{}, at Path) interface{} {
	was, isList := old.([]interface{})
	if !isList && old != nil {
		fail(&PathError{Path: at, Reason: "is not a list"})
	}
	for i := range c.items {
		if i < 0 || i >= len(was) {
			fail(&PathError{Path: at.Append(Index(i)), Reason: "does not exist"})
		}
	}
	for i := range c.inserted {
		if i < 0 || old != nil && i > len(was) {
			fail(&PathError{Path: at.Append(Index(i)), Reason: "is behind the end of the list"})
		}
	}
	now := []interface{}{}
	if old == nil {
		for _, v := range c.allInserted() {
			now = append(now, plainData(v))
		}
		return now
	}
	for i := 0; i <= len(was); i++ {
		for _, v := range c.inserted[i] {
			now = append(now, plainData(v))
		}
		if i == len(was) {
			break
		}
		child := c.items[i]
		switch {
		case child == nil:
			now = append(now, was[i])
		case !child.remove:
			now = append(now, child.applyToData(was[i], true, at.Append(Index(i))))
		}
	}
	return now
}

func (c *change) allInserted() []interface{} {
	positions := make([]int, 0, len(c.inserted))
	for i := range c.inserted {
		positions = append(positions, i)
	}
	sort.Ints(positions)
	var all []interface{}
	for _, i := range positions {
		all = append(all, c.inserted[i]...)
	}
	return all
}

// newValue is the value of a place that holds nothing yet. Moved blocks stay in
// it as *moved.
func (c *change) newValue() interface{} {
	if c.set {
		return c.value
	}
	if len(c.keys) > 0 {
		m := make(anyMap, len(c.keys))
		for key, child := range c.keys {
			m[key] = child.newValue()
		}
		return m
	}
	return c.allInserted()
}
