// Package yamledit changes values in a YAML document without touching the rest
// of its text: comments, key order, quoting, blank lines and line endings stay
// as they are. Every result is decoded again and compared with the wanted data
// before it is returned.
//
// The package has no knowledge of what the document means. Callers pass in the
// order of keys and the identity of list entries.
package yamledit

import (
	"strconv"
	"strings"
)

// Step is one element of a Path: a map key or a list position.
type Step struct {
	Key     string
	Index   int
	IsIndex bool
}

// Key returns the step to the value of a map key.
func Key(name string) Step { return Step{Key: name} }

// Index returns the step to a list position, counted from 0.
func Index(i int) Step { return Step{Index: i, IsIndex: true} }

// Path leads from the root map to a value.
type Path []Step

// Keys returns a path made of map keys only.
func Keys(names ...string) Path {
	p := make(Path, len(names))
	for i, n := range names {
		p[i] = Key(n)
	}
	return p
}

// Append returns a new path with steps added at the end. p is not changed.
func (p Path) Append(steps ...Step) Path {
	out := make(Path, 0, len(p)+len(steps))
	return append(append(out, p...), steps...)
}

// String formats the path for messages, such as services[2].cpu.
func (p Path) String() string {
	if len(p) == 0 {
		return "the top level"
	}
	var b strings.Builder
	for i, s := range p {
		if s.IsIndex {
			b.WriteString("[" + strconv.Itoa(s.Index) + "]")
			continue
		}
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(s.Key)
	}
	return b.String()
}

// Op says what an Edit does.
type Op int

const (
	// Set writes Value at Path. Missing parent keys are created, and a parent
	// that is null or empty becomes a map or a list.
	Set Op = iota + 1
	// Remove deletes the entry at Path, which must exist. A list or map that
	// loses its last entry becomes [] or {}.
	Remove
	// Insert adds Value as a new entry. A list position means "before the entry
	// that is at this position now"; the length of the list means "at the end".
	// Inserts at one position keep the order of the edits.
	Insert
	// Move takes the entry at From, with the comments in it and directly above
	// it, to Path, which is read as for Insert. The value does not change.
	Move
)

// Edit is one change. All paths of one Apply call, list positions included,
// address the document as it is before the call.
type Edit struct {
	Path  Path
	Op    Op
	From  Path        // Move only: where the block is now
	Value interface{} // Set and Insert only: plain Go data (maps, slices, scalars)
}

// KeyOrder returns the known keys of the map at parent, in the order in which
// new keys are placed. nil means no key is known there. A nil KeyOrder knows no
// keys at all.
type KeyOrder func(parent Path) []string

// Identity returns what tells an entry of the list at path list from its
// siblings. false means the entry has no identity and is compared by its whole
// value. A nil Identity gives no entry one. In entry, nested maps are
// map[interface{}]interface{} and integers are int64.
type Identity func(list Path, entry map[string]interface{}) (string, bool)

// LostComment is a comment of the source document that an edit concerns.
type LostComment struct {
	Line  int    // line in the source document, counted from 1
	Text  string // from the # to the end of the line
	Owner Path   // the entry that was removed or replaced
}
