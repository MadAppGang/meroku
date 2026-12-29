package yamledit

import (
	"bytes"
	"strings"

	"gopkg.in/yaml.v3"
)

// line is a line of new text with its line break. source is the line of the
// document it comes from, or -1.
type line struct {
	text   string
	source int
}

// rendered is a value as text: what follows the colon or the dash, and the lines
// below.
type rendered struct {
	inline string
	lines  []line
}

// newEntry is an entry to be written. key is used when isItem is false.
type newEntry struct {
	key    interface{}
	isItem bool
	value  interface{}
	path   Path
}

func (p *planner) newLine(text string) line { return line{text: text + p.eol, source: -1} }

func spaces(n int) string { return strings.Repeat(" ", max(n, 0)) }

func isBlockCollection(v interface{}) bool { return !isScalar(v) && !isEmptyValue(v) && !isMoved(v) }

// render writes v for an entry whose key or dash is at column col. mapCol and
// listCol are the columns for the entries of a map and of a list.
func (p *planner) render(v interface{}, at Path, col, mapCol, listCol int) rendered {
	switch x := v.(type) {
	case anyMap:
		if len(x) == 0 {
			return rendered{inline: "{}"}
		}
		return rendered{lines: p.blockLines(v, at, mapCol)}
	case []interface{}:
		if len(x) == 0 {
			return rendered{inline: "[]"}
		}
		return rendered{lines: p.blockLines(v, at, listCol)}
	case string:
		if header, content, ok := literalBlock(x); ok && p.useLiterals {
			r := rendered{inline: header}
			for _, text := range content {
				if text != "" {
					text = spaces(max(mapCol, col+1)) + text
				}
				r.lines = append(r.lines, p.newLine(text))
			}
			return r
		}
		if strings.Contains(x, "\n") {
			return rendered{inline: encodeFlowScalar(x)}
		}
	}
	return rendered{inline: encodeScalar(v)}
}

// blockLines writes the entries of a non-empty map or list at column col.
func (p *planner) blockLines(v interface{}, at Path, col int) []line {
	var out []line
	switch x := v.(type) {
	case anyMap:
		for _, key := range p.orderedKeys(x, at) {
			e := newEntry{key: key, value: x[key], path: at.Append(Key(keyText(key)))}
			out = append(out, p.entryLines(e, col, 2)...)
		}
	case []interface{}:
		for i, item := range x {
			e := newEntry{isItem: true, value: item, path: at.Append(Index(i))}
			out = append(out, p.entryLines(e, col, 2)...)
		}
	}
	return out
}

// entryLines writes one entry at column col. gap is the distance from a dash to
// what follows it.
func (p *planner) entryLines(e newEntry, col, gap int) []line {
	if m, ok := e.value.(*moved); ok {
		if !m.asData {
			return p.movedLines(m, e, col, gap)
		}
		e.value = m.data
	}
	head := spaces(col) + p.head(e)
	if e.isItem && isBlockCollection(e.value) {
		lines := p.blockLines(e.value, e.path, col+gap)
		lines[0].text = head + spaces(gap-1) + strings.TrimLeft(lines[0].text, " ")
		return lines
	}
	mapCol, listCol := col+p.mapStep, col+p.listStep
	if e.isItem {
		mapCol = col + gap
		head += spaces(gap - 1)
	} else {
		head += " "
	}
	r := p.render(e.value, e.path, col, mapCol, listCol)
	if r.inline == "" {
		head = strings.TrimRight(head, " ")
	}
	return append([]line{p.newLine(head + r.inline)}, r.lines...)
}

func (p *planner) head(e newEntry) string {
	if e.isItem {
		return "-"
	}
	return encodeScalar(e.key) + ":"
}

// flowText writes v on one line for a place inside [] or {}.
func (p *planner) flowText(v interface{}, at Path) string {
	switch x := v.(type) {
	case *moved:
		x.asData = true
		return p.flowText(x.data, at)
	case anyMap:
		parts := make([]string, 0, len(x))
		for _, key := range p.orderedKeys(x, at) {
			parts = append(parts, encodeFlowKey(key)+": "+p.flowText(x[key], at.Append(Key(keyText(key)))))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case []interface{}:
		parts := make([]string, 0, len(x))
		for i, item := range x {
			parts = append(parts, p.flowText(item, at.Append(Index(i))))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return encodeFlowScalar(v)
}

func (p *planner) flowEntry(e newEntry) string {
	if e.isItem {
		return p.flowText(e.value, e.path)
	}
	return encodeFlowKey(e.key) + ": " + p.flowText(e.value, e.path)
}

// shifted returns a line of the document moved by delta columns.
func (p *planner) shifted(n, delta int) line {
	text := string(p.src[p.lineStart(n):p.lines[n+1]])
	blanks := p.leadingSpaces(n)
	switch {
	case p.isBlank(n) && !p.inBlockScalar(n, blanks):
		return line{text: text, source: n}
	case !p.isBlank(n):
		p.indent(n) // refuses tabs
	}
	if delta >= 0 {
		return line{text: spaces(delta) + text, source: n}
	}
	return line{text: text[min(-delta, blanks):], source: n}
}

// inBlockScalar reports whether a line of spaces is content of a block scalar.
func (p *planner) inBlockScalar(n, blanks int) bool {
	for _, s := range p.spans {
		if s.header > 0 && blanks > s.indent && p.lineOf(s.header) < n && n <= p.lineOf(s.end) {
			return true
		}
	}
	return false
}

// movedLines writes a moved block at its new place, with the comments above it.
func (p *planner) movedLines(m *moved, e newEntry, col, gap int) []line {
	list := p.entries[m.parent]
	from := list[m.index]
	firstLine := p.lineOf(from.start)
	endLine := p.lineOf(p.ownedEnd(from))
	oldCol := p.column(from.start)
	value := p.spans[from.value]

	var out []line
	for n := p.lineOf(p.commentsAbove(list, m.index, true)); n < firstLine; n++ {
		out = append(out, p.shifted(n, col-p.indent(n)))
	}
	rest := func(first, delta int) {
		for n := first; n < endLine; n++ {
			out = append(out, p.shifted(n, delta))
		}
	}
	lineRest := func(off int) string { return string(p.src[off:p.lines[p.lineOf(off)+1]]) }
	head := spaces(col) + p.head(e)
	if !e.isItem && from.key != nil && equalData(e.key, typedKey(from.key, m.parent == p.root)) {
		head = spaces(col) + string(p.src[from.start:from.after])
	}

	valueLine := p.lineOf(value.start)
	onNextLine := !value.implicit && valueLine > firstLine
	inlineBlock := !onNextLine && len(from.value.Content) > 0 && from.value.Style&yaml.FlowStyle == 0
	wasItem := from.key == nil
	switch {
	case !wasItem && e.isItem && onNextLine:
		// key: becomes a dash in front of the first line of the value.
		valueCol := p.column(value.start)
		if i, ok := p.byLine[firstLine]; ok {
			c := p.comments[i]
			out = append(out, line{text: spaces(col) + string(p.src[c.start:p.lines[c.line+1]]), source: firstLine})
		}
		for n := firstLine + 1; n < valueLine; n++ {
			if p.isBlank(n) {
				out = append(out, p.shifted(n, 0))
				continue
			}
			out = append(out, p.shifted(n, col-p.indent(n)))
		}
		out = append(out, line{text: head + spaces(gap-1) + lineRest(value.start), source: valueLine})
		rest(valueLine+1, col+gap-valueCol)
	case wasItem && !e.isItem && inlineBlock:
		target := col + p.mapStep
		if from.value.Kind == yaml.SequenceNode {
			target = col + p.listStep
		}
		out = append(out, p.newLine(head), line{text: spaces(target) + lineRest(value.start), source: firstLine})
		rest(firstLine+1, target-p.column(value.start))
	default:
		text := lineRest(from.after)
		if after := p.skipBlanks(from.after); e.isItem && bytes.IndexByte(p.src[from.after:after], '\t') >= 0 {
			text = " " + lineRest(after) // a tab is not allowed behind a dash
		}
		out = append(out, line{text: head + text, source: firstLine})
		rest(firstLine+1, col-oldCol)
	}
	return out
}

// orderedKeys returns the keys the caller knows in the caller's order, then the
// others sorted.
func (p *planner) orderedKeys(m anyMap, at Path) []interface{} {
	keys := make([]interface{}, 0, len(m))
	known := map[string]bool{}
	for _, name := range p.knownKeys(at) {
		if _, ok := m[name]; ok && !known[name] {
			known[name] = true
			keys = append(keys, name)
		}
	}
	for _, key := range sortedKeys(m) {
		if name, ok := key.(string); !ok || !known[name] {
			keys = append(keys, key)
		}
	}
	return keys
}

func (p *planner) knownKeys(at Path) []string {
	if p.order == nil {
		return nil
	}
	return p.order(at)
}
