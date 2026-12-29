package yamledit

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// splice replaces src[start:end] with text.
type splice struct {
	start, end int
	text       string
	marks      []mark
	owner      Path
	moved      *moved // the text goes on at another place
	seq        int
}

// mark says that the text from offset on comes from a line of the document.
type mark struct{ offset, line int }

// planner turns changes into splices of the original text.
type planner struct {
	*document
	order       KeyOrder
	useLiterals bool
	splices     []splice
}

func (p *planner) add(s splice) {
	if s.start == s.end && s.text == "" {
		return
	}
	s.seq = len(p.splices)
	p.splices = append(p.splices, s)
}

func (p *planner) replace(start, end int, text string, owner Path) {
	p.add(splice{start: start, end: end, text: text, owner: owner})
}

func (p *planner) insertLines(at int, lines []line, owner Path) { p.replaceLines(at, at, lines, owner) }

func (p *planner) replaceLines(start, end int, lines []line, owner Path) {
	s := splice{start: start, end: end, owner: owner}
	var b strings.Builder
	for _, l := range lines {
		if l.source >= 0 {
			s.marks = append(s.marks, mark{offset: b.Len(), line: l.source})
		}
		b.WriteString(l.text)
	}
	s.text = b.String()
	p.add(s)
}

func isFlow(n *yaml.Node) bool { return n.Style&yaml.FlowStyle != 0 }

func (p *planner) planRoot(c *change) {
	if p.root != nil && len(p.root.Content) > 0 {
		p.planCollection(p.root, c, nil, nil)
		return
	}
	value := c.newValue()
	if isEmptyValue(value) {
		return
	}
	lines := p.blockLines(value, nil, 0)
	if p.root == nil || p.spans[p.root].implicit {
		p.insertLines(len(p.src), lines, nil)
		return
	}
	s := p.spans[p.root]
	last := &lines[len(lines)-1]
	last.text = strings.TrimSuffix(last.text, p.eol)
	p.replaceLines(s.start, s.end, lines, nil)
}

// planValue changes the value of entry e.
func (p *planner) planValue(e entry, c *change, at Path, inFlow bool) {
	if !c.set && !c.hasChildren() {
		return
	}
	n := e.value
	p.refuseShared(n, at, c.set)
	old, _ := dataAt(p.data, at)
	switch {
	case c.set:
		if !isMoved(c.value) && equalData(old, c.value) {
			return
		}
		p.replaceValue(e, c.value, at, inFlow)
	case isEmptyValue(old):
		if value := c.newValue(); !isEmptyValue(value) || old == nil {
			p.replaceValue(e, value, at, inFlow)
		}
	default:
		p.planCollection(n, c, at, &e)
	}
}

// refuseShared stops an edit of text that anchors, aliases or merge keys use at
// another place too.
func (p *planner) refuseShared(n *yaml.Node, at Path, deep bool) {
	reason := ""
	switch {
	case n.Kind == yaml.AliasNode:
		reason = "an alias"
	case n.Anchor != "":
		reason = "an anchor"
	case deep && isMergeKey(n):
		reason = "a merge key"
	}
	if reason != "" {
		fail(&UnsupportedError{Reason: fmt.Sprintf("%s uses %s", at, reason), Line: n.Line})
	}
	if deep {
		for _, child := range n.Content {
			p.refuseShared(child, at, true)
		}
	}
}

func (p *planner) planCollection(n *yaml.Node, c *change, at Path, owner *entry) {
	p.refuseShared(n, at, false)
	list := p.entries[n]
	if p.oddMaps[n] {
		fail(&UnsupportedError{Reason: fmt.Sprintf("%s is a map written in an unusual form", at), Line: n.Line})
	}
	b := &collection{node: n, list: list, at: at, owner: owner,
		gone: make([]*change, len(list)), added: make([][]newEntry, len(list)+1)}

	if n.Kind == yaml.SequenceNode {
		for i := range list {
			if child := c.items[i]; child != nil {
				p.planEntry(b, i, child, at.Append(Index(i)))
			}
		}
		for i, values := range c.inserted {
			for _, v := range values {
				b.added[i] = append(b.added[i], newEntry{isItem: true, value: v, path: at.Append(Index(i))})
			}
		}
	} else {
		p.planKeys(b, c)
	}

	structural := false
	for i := range b.added {
		structural = structural || len(b.added[i]) > 0 || i < len(list) && b.gone[i] != nil
	}
	switch {
	case !structural:
	case isFlow(n):
		p.restructureFlow(b)
	default:
		p.checkColumns(b)
		p.restructureBlock(b)
	}
}

// collection is a map or list with the entries that go and the ones that come.
type collection struct {
	node  *yaml.Node
	list  []entry
	at    Path
	owner *entry       // nil for the root
	gone  []*change    // per entry, nil when it stays
	added [][]newEntry // new entries before each position
}

func (b *collection) isEmptied() bool {
	for i := range b.added {
		if len(b.added[i]) > 0 || i < len(b.list) && b.gone[i] == nil {
			return false
		}
	}
	return true
}

func (b *collection) path(i int) Path {
	if b.list[i].key == nil {
		return b.at.Append(Index(i))
	}
	return b.at.Append(Key(b.list[i].key.Value))
}

func (p *planner) planEntry(b *collection, i int, c *change, at Path) {
	e := b.list[i]
	if !c.remove {
		p.planValue(e, c, at, isFlow(b.node))
		return
	}
	p.refuseShared(e.value, at, true)
	if e.key != nil && e.key.Anchor != "" {
		p.refuseShared(e.key, at, true)
	}
	b.gone[i] = c
}

// planKeys sorts the changes of a map into changed, removed and new keys.
func (p *planner) planKeys(b *collection, c *change) {
	was, _ := dataAt(p.data, b.at)
	fresh := anyMap{}
	for _, name := range sortedNames(c.keys) {
		child := c.keys[name]
		at := b.at.Append(Key(name))
		if i, ok := p.lookup(b.node, Key(name)); ok {
			if isMoved(child.value) {
				// The place is empty, so the block takes it over.
				b.gone[i] = &change{remove: true}
				b.added[i+1] = append(b.added[i+1], newEntry{key: name, value: child.value, path: at})
				continue
			}
			p.planEntry(b, i, child, at)
			continue
		}
		if data, ok := was.(anyMap); ok {
			if _, merged := findKey(data, name); merged {
				fail(&UnsupportedError{Reason: fmt.Sprintf("%s comes from a merge key", at), Line: b.node.Line})
			}
		}
		fresh[name] = child.newValue()
	}

	position := map[string]int{}
	for i, name := range p.knownKeys(b.at) {
		position[name] = i
	}
	for _, key := range p.orderedKeys(fresh, b.at) {
		name := key.(string)
		slot := len(b.list)
		if own, known := position[name]; known {
			slot = 1
			nearest := -1
			for i, e := range b.list {
				if other, ok := position[e.key.Value]; ok && other < own && other > nearest {
					nearest, slot = other, i+1
				}
			}
		}
		b.added[slot] = append(b.added[slot], newEntry{key: name, value: fresh[name], path: b.at.Append(Key(name))})
	}
}

func sortedNames(m map[string]*change) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (p *planner) checkColumns(b *collection) {
	for _, e := range b.list {
		if p.column(e.start) != p.column(b.list[0].start) {
			fail(&UnsupportedError{Reason: fmt.Sprintf("the entries of %s are not aligned", b.at), Line: b.node.Line})
		}
		if bytes.IndexByte(p.src[p.lineStart(p.lineOf(e.start)):e.start], '\t') >= 0 {
			fail(&UnsupportedError{Reason: "the line is indented with a tab", Line: p.lineOf(e.start) + 1})
		}
	}
}

// itemGap is the distance from the dash to the text of the items.
func (p *planner) itemGap(b *collection) int {
	if b.node.Kind != yaml.SequenceNode {
		return 2
	}
	for _, e := range b.list {
		v := p.spans[e.value]
		if !v.implicit && p.lineOf(v.start) == p.lineOf(e.start) {
			return v.start - e.start
		}
	}
	return 2
}

func (p *planner) restructureBlock(b *collection) {
	list := b.list
	col := p.column(list[0].start)
	gap := p.itemGap(b)
	inline := !p.beginsLine(list[0].start) // the first entry follows a dash

	begin := func(i int) int {
		switch {
		case i == 0 && inline:
			return list[0].start
		case b.gone[i] != nil && b.gone[i].moved != nil:
			return p.commentsAbove(list, i, true)
		}
		return p.lineStart(p.lineOf(list[i].start))
	}
	remove := func(i int, lines []line) {
		s := len(p.splices)
		p.replaceLines(begin(i), p.ownedEnd(list[i]), lines, b.path(i))
		if len(p.splices) > s {
			p.splices[s].moved = b.gone[i].moved
		}
	}
	linesOf := func(entries []newEntry) []line {
		var out []line
		for _, e := range entries {
			out = append(out, p.entryLines(e, col, gap)...)
		}
		return out
	}

	if b.isEmptied() {
		p.emptyBlock(b, inline, remove)
		return
	}

	next := 0 // entries before it are done
	if inline && b.gone[0] != nil {
		next = p.refillFirst(b, col, linesOf, remove)
	} else if first := linesOf(b.added[0]); len(first) > 0 {
		if inline {
			first[0].text = strings.TrimLeft(first[0].text, " ")
			first[len(first)-1].text += spaces(col)
			p.insertLines(list[0].start, first, b.at)
		} else {
			p.insertLines(p.commentsAbove(list, 0, true), first, b.at)
		}
	}
	for i := next; i < len(list); i++ {
		if b.gone[i] != nil {
			remove(i, nil)
		}
		p.insertLines(p.ownedEnd(list[i]), linesOf(b.added[i+1]), b.at)
	}
}

// emptyBlock leaves [] or {} for a collection without entries.
func (p *planner) emptyBlock(b *collection, inline bool, remove func(int, []line)) {
	text := "[]"
	if b.node.Kind == yaml.MappingNode {
		text = "{}"
	}
	first := 0
	if inline || b.owner == nil {
		remove(0, []line{p.newLine(text)})
		first = 1
	} else {
		p.replace(b.owner.after, b.owner.after, " "+text, b.at)
	}
	for i := first; i < len(b.list); i++ {
		remove(i, nil)
	}
}

// refillFirst handles a removed first entry that shares its line with a dash.
// What comes next takes its place. It returns the first entry not handled.
func (p *planner) refillFirst(b *collection, col int, linesOf func([]newEntry) []line, remove func(int, []line)) int {
	list := b.list
	if lines := linesOf(b.added[0]); len(lines) > 0 {
		lines[0].text = strings.TrimLeft(lines[0].text, " ")
		remove(0, lines)
		p.insertLines(p.ownedEnd(list[0]), linesOf(b.added[1]), b.at)
		return 1
	}
	for i := 0; i < len(list); i++ {
		end := p.ownedEnd(list[i])
		if lines := linesOf(b.added[i+1]); len(lines) > 0 {
			lines[0].text = strings.TrimLeft(lines[0].text, " ")
			remove(i, lines)
			return i + 1
		}
		following := p.lineStart(p.lineOf(list[i+1].start))
		if b.gone[i+1] != nil && b.gone[i+1].moved != nil {
			following = p.commentsAbove(list, i+1, true)
		}
		if end != following {
			// Comments or blank lines stay below the dash.
			dash := list[0].start
			for isBlankByte(p.at(dash - 1)) {
				dash--
			}
			p.replace(dash, list[0].start, "", b.at)
			remove(i, []line{p.newLine("")})
			return i + 1
		}
		if b.gone[i+1] == nil {
			remove(i, nil)
			p.replace(following, list[i+1].start, "", b.at)
			return i + 1
		}
		remove(i, nil)
	}
	return len(list)
}

func (p *planner) replaceValue(e entry, v interface{}, at Path, inFlow bool) {
	old := p.spans[e.value]
	if m, ok := v.(*moved); ok {
		m.asData = true
		v = m.data
	}
	if inFlow {
		text := p.flowText(v, at)
		if hasQuotes(e.value) && isScalar(v) {
			text = encodeLike(e.value, v)
		}
		switch {
		case !old.implicit:
			p.replace(old.start, old.end, text, at)
		case e.noColon:
			p.replace(e.end, e.end, ": "+text, at)
		default:
			p.replace(e.after, e.after, " "+text, at)
		}
		return
	}

	col := p.column(e.start)
	wasCollection := len(e.value.Content) > 0
	if wasCollection && isFlow(e.value) && isBlockCollection(v) {
		p.replace(old.start, old.end, p.flowText(v, at), at)
		return
	}
	wasBlock := wasCollection && !isFlow(e.value)
	mapCol, listCol := col+p.mapStep, col+p.listStep
	if e.key == nil {
		mapCol, listCol = col+2, col+2
	}
	if wasBlock {
		first := p.column(p.entries[e.value][0].start)
		if e.value.Kind == yaml.MappingNode || e.key == nil {
			mapCol = first
		}
		if e.value.Kind == yaml.SequenceNode || e.key == nil {
			listCol = first
		}
	}
	r := p.render(v, at, col, mapCol, listCol)
	if s, ok := v.(string); ok && hasQuotes(e.value) && p.lineOf(old.start) == p.lineOf(old.end) {
		r = rendered{inline: encodeLike(e.value, s)}
	}

	keyLine := p.lineOf(e.after - 1)
	switch {
	case old.implicit:
		p.fillEmpty(e, r, keyLine, at)
	case wasBlock:
		p.replaceBlock(e, r, at)
	default:
		p.replaceText(e, r, keyLine, at)
	}
}

// fillEmpty writes the value of an entry that has none.
func (p *planner) fillEmpty(e entry, r rendered, keyLine int, at Path) {
	switch {
	case r.inline != "":
		p.replace(e.after, e.after, " "+r.inline, at)
		p.insertLines(p.lines[keyLine+1], r.lines, at)
	case e.key == nil && !p.hasTrailingComment(keyLine):
		p.replaceLines(e.after, p.lines[keyLine+1], afterDash(e, p.column(e.start), r.lines), at)
	default:
		p.insertLines(p.lines[keyLine+1], r.lines, at)
	}
}

// afterDash turns lines into text that continues the line of a dash.
func afterDash(e entry, col int, lines []line) []line {
	first := lines[0].text
	lines[0].text = first[min(col+1, len(first)-len(strings.TrimLeft(first, " "))):]
	return lines
}

// replaceBlock replaces a block map or list.
func (p *planner) replaceBlock(e entry, r rendered, at Path) {
	old := p.spans[e.value]
	first := p.entries[e.value][0].start
	end := p.lines[p.lineOf(old.end)+1]
	if p.beginsLine(first) {
		if r.inline != "" {
			p.replace(e.after, e.after, " "+r.inline, at)
		}
		p.replaceLines(p.lineStart(p.lineOf(first)), end, r.lines, at)
		return
	}
	if r.inline != "" {
		p.replaceLines(first, end, append([]line{p.newLine(r.inline)}, r.lines...), at)
		return
	}
	r.lines[0].text = strings.TrimLeft(r.lines[0].text, " ")
	p.replaceLines(first, end, r.lines, at)
}

// replaceText replaces a scalar or a [] or {} value.
func (p *planner) replaceText(e entry, r rendered, keyLine int, at Path) {
	old := p.spans[e.value]
	end := old.end
	if old.header > 0 {
		end = old.header
	}
	next := p.lines[p.lineOf(end)+1]

	if r.inline == "" && (e.key == nil || p.lineOf(old.start) != keyLine) {
		// The comment behind the value stays and may be the first text now. A
		// tab is not allowed there.
		if to := p.skipBlanks(end); bytes.IndexByte(p.src[end:to], '\t') >= 0 && p.at(to) == '#' {
			p.replace(end, to, " ", at)
		}
	}

	switch {
	case r.inline != "":
		p.replace(old.start, end, r.inline, at)
	case e.key == nil && p.lineOf(old.start) == keyLine && !p.hasTrailingComment(p.lineOf(end)):
		p.replaceLines(e.after, next, afterDash(e, p.column(e.start), r.lines), at)
		r.lines = nil
	case p.lineOf(old.start) == keyLine:
		if p.skipBlanks(end) == p.textEnd(p.lineOf(end)) {
			end = p.textEnd(p.lineOf(end))
		}
		p.replace(e.after, end, "", at)
	case p.skipBlanks(end) == p.textEnd(p.lineOf(end)):
		p.replace(p.lineStart(p.lineOf(old.start)), next, "", at)
	default:
		p.replace(old.start, end, "", at)
	}
	if old.header > 0 && old.end > old.header {
		p.replaceLines(next, p.lines[p.lineOf(old.end)+1], r.lines, at)
		return
	}
	p.insertLines(next, r.lines, at)
}

func (p *planner) restructureFlow(b *collection) {
	s := p.spans[b.node]
	if p.isOnePerLine(b, s) {
		p.restructureFlowLines(b)
		return
	}
	list := b.list
	texts := func(from, to int) string { // new entries before the positions from..to
		var parts []string
		for i := from; i <= to; i++ {
			for _, e := range b.added[i] {
				parts = append(parts, p.flowEntry(e))
			}
		}
		return strings.Join(parts, ", ")
	}
	cut := func(start, end int, text string, owner Path) {
		for _, c := range p.comments {
			if c.start >= start && c.start < end {
				fail(&UnsupportedError{Reason: fmt.Sprintf("a comment is between the entries of %s", b.at), Line: c.line + 1})
			}
		}
		p.replace(start, end, text, owner)
	}
	if b.isEmptied() {
		cut(s.body+1, s.end-1, "", b.at)
		return
	}
	last := -1 // the entry before the run that stays
	for i := 0; i <= len(list); i++ {
		if i < len(list) && b.gone[i] != nil {
			continue
		}
		text := texts(last+1, i)
		owner := b.at
		if last+1 < i {
			owner = b.path(last + 1)
		}
		switch {
		case last >= 0:
			if text != "" {
				text = ", " + text
			}
			cut(list[last].end, list[i-1].end, text, owner)
		case i < len(list):
			if text != "" {
				text += ", "
			}
			cut(list[0].start, list[i].start, text, owner)
		default:
			cut(list[0].start, list[i-1].end, text, owner)
		}
		last = i
	}
}

// isOnePerLine reports whether each entry of a flow collection and the closing
// bracket begin a line.
func (p *planner) isOnePerLine(b *collection, s span) bool {
	for _, e := range b.list {
		if !p.beginsLine(e.start) {
			return false
		}
	}
	return p.beginsLine(s.end - 1)
}

func (p *planner) restructureFlowLines(b *collection) {
	list := b.list
	indent := string(p.src[p.lineStart(p.lineOf(list[0].start)):list[0].start])
	comma := func(e entry) bool { return p.at(p.skipSpace(e.end)) == ',' }
	if !comma(list[len(list)-1]) {
		for _, e := range list[:len(list)-1] {
			// A comma that begins the next line belongs to no entry.
			if p.lineOf(p.skipSpace(e.end)) != p.lineOf(e.end) {
				fail(&UnsupportedError{Reason: fmt.Sprintf("the commas of %s are on their own lines", b.at), Line: b.node.Line})
			}
		}
	}

	total := 0
	for i := range b.added {
		total += len(b.added[i])
	}
	write := func(at, i int) {
		var lines []line
		for _, e := range b.added[i] {
			total--
			text := indent + p.flowEntry(e)
			if i < len(list) || total > 0 || comma(list[len(list)-1]) {
				text += ","
			}
			lines = append(lines, p.newLine(text))
		}
		p.insertLines(at, lines, b.at)
	}
	write(p.commentsAbove(list, 0, false), 0)
	for i, e := range list {
		end := p.lines[p.lineOf(e.end)+1]
		if b.gone[i] != nil {
			p.replace(p.lineStart(p.lineOf(e.start)), end, "", b.path(i))
		} else if !comma(e) && len(b.added[i+1]) > 0 {
			p.replace(e.end, e.end, ",", b.at)
		}
		write(end, i+1)
	}
}
