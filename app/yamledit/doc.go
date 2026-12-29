package yamledit

import (
	"bytes"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// editError carries an error out of the nested planning code. Apply, Diff and
// CommentsLeft turn it back into a returned error.
type editError struct{ err error }

func fail(err error) { panic(editError{err}) }

func recoverError(err *error) {
	switch r := recover().(type) {
	case nil:
	case editError:
		*err = r.err
	default:
		panic(r)
	}
}

// span is the text of a node. body is where it starts without tag and anchor.
type span struct {
	start, body, end int
	implicit         bool // a null without any text
	header           int  // block scalar: end of its | or > header, else 0
	indent           int  // block scalar: column of the content
}

// entry is one key with its value, or one list item.
type entry struct {
	key, value *yaml.Node // key is nil for a list item
	start      int        // of the key or the dash; of the item in a flow list
	after      int        // behind the colon or the dash
	end        int        // of the text of the entry
	noColon    bool       // {a} in a flow map
}

type comment struct {
	start, end int
	line       int
	alone      bool // nothing else is on the line
}

// document knows where every part of the source is.
type document struct {
	src      []byte // always ends with a line break
	addedEOL bool   // the last line break is not in the file
	eol      string
	bom      int
	lines    []int // offset of each line, and of the end
	root     *yaml.Node
	data     anyMap
	spans    map[*yaml.Node]span
	entries  map[*yaml.Node][]entry
	oddMaps  map[*yaml.Node]bool // maps that use "? key"
	tokens   [][2]int            // scalars and aliases, in order
	comments []comment
	byLine   map[int]int // line to index in comments
	mapStep  int         // how far a nested map is indented
	listStep int         // how far a list is indented below its key
}

func load(src []byte) (d *document, err error) {
	defer recoverError(&err)
	_, data, err := parse(src)
	if err != nil {
		return nil, err
	}
	d = &document{
		src: src, data: data, eol: "\n",
		spans: map[*yaml.Node]span{}, entries: map[*yaml.Node][]entry{}, oddMaps: map[*yaml.Node]bool{},
		byLine: map[int]int{},
	}
	if i := bytes.IndexByte(src, '\n'); i > 0 && src[i-1] == '\r' {
		d.eol = "\r\n"
	}
	if bytes.HasPrefix(src, []byte("\xef\xbb\xbf")) {
		d.bom = 3
	}
	if len(src) > d.bom && breakLen(src, len(src)-1) == 0 {
		d.addedEOL = true
		d.src = append(append([]byte{}, src...), d.eol...)
	}
	if d.root, _, err = parse(d.src); err != nil {
		return nil, err
	}
	d.lines = []int{0}
	for i := 0; i < len(d.src); {
		if n := breakLen(d.src, i); n > 0 {
			i += n
			d.lines = append(d.lines, i)
			continue
		}
		i++
	}
	if d.lines[len(d.lines)-1] != len(d.src) {
		d.lines = append(d.lines, len(d.src))
	}

	if d.root != nil {
		d.measure(d.root, -1, false)
	}
	d.findComments()
	d.findSteps()
	return d, nil
}

// breakLen returns the length of the line break at offset i, or 0. The parser
// counts lines by all of these.
func breakLen(src []byte, i int) int {
	switch src[i] {
	case '\n':
		return 1
	case '\r':
		if i+1 < len(src) && src[i+1] == '\n' {
			return 2
		}
		return 1
	case 0xc2:
		if i+1 < len(src) && src[i+1] == 0x85 {
			return 2
		}
	case 0xe2:
		if i+2 < len(src) && src[i+1] == 0x80 && (src[i+2] == 0xa8 || src[i+2] == 0xa9) {
			return 3
		}
	}
	return 0
}

func (d *document) lineOf(off int) int {
	return sort.Search(len(d.lines), func(i int) bool { return d.lines[i] > off }) - 1
}

func (d *document) lineCount() int { return len(d.lines) - 1 }

// textEnd is the end of the line without its line break.
func (d *document) textEnd(line int) int {
	i := d.lines[line]
	for i < d.lines[line+1] && breakLen(d.src, i) == 0 {
		i++
	}
	return i
}

func (d *document) lineStart(line int) int {
	if line == 0 {
		return d.bom
	}
	return d.lines[line]
}

// column counts characters, like the parser does.
func (d *document) column(off int) int {
	return utf8.RuneCount(d.src[d.lineStart(d.lineOf(off)):off])
}

func (d *document) offset(n *yaml.Node) int {
	if n.Line < 1 || n.Line > len(d.lines) {
		fail(d.unproven(n))
	}
	off := d.lineStart(n.Line - 1)
	for i := 1; i < n.Column; i++ {
		if off >= len(d.src) {
			fail(d.unproven(n))
		}
		_, size := utf8.DecodeRune(d.src[off:])
		off += size
	}
	return off
}

func (d *document) unproven(n *yaml.Node) error {
	return &UnsupportedError{Reason: "the end of a value cannot be found", Line: n.Line}
}

// indent returns the number of spaces before the text of a line.
func (d *document) indent(line int) int {
	i := d.lineStart(line)
	n := 0
	for d.src[i] == ' ' {
		i, n = i+1, n+1
	}
	if d.src[i] == '\t' {
		fail(&UnsupportedError{Reason: "the line is indented with a tab", Line: line + 1})
	}
	return n
}

func (d *document) isBlank(line int) bool {
	return len(bytes.TrimLeft(d.src[d.lineStart(line):d.textEnd(line)], " \t")) == 0
}

// beginsLine reports whether only spaces are before off on its line.
func (d *document) beginsLine(off int) bool {
	return len(bytes.TrimLeft(d.src[d.lineStart(d.lineOf(off)):off], " \t")) == 0
}

func isBlankByte(c byte) bool { return c == ' ' || c == '\t' }

func (d *document) at(i int) byte {
	if i >= 0 && i < len(d.src) {
		return d.src[i]
	}
	return 0
}

func (d *document) skipBlanks(i int) int {
	for isBlankByte(d.at(i)) {
		i++
	}
	return i
}

// skipSpace skips blanks, line breaks and comments.
func (d *document) skipSpace(i int) int {
	for i < len(d.src) {
		switch n := breakLen(d.src, i); {
		case n > 0:
			i += n
		case isBlankByte(d.src[i]):
			i++
		case d.src[i] == '#' && (i == 0 || isBlankByte(d.src[i-1]) || d.beginsLine(i)):
			i = d.textEnd(d.lineOf(i))
		default:
			return i
		}
	}
	return i
}

// measure finds the span of n and of everything in it. parentIndent is the
// column of the block collection that holds n.
func (d *document) measure(n *yaml.Node, parentIndent int, inFlow bool) {
	s := span{start: d.offset(n)}
	s.body = s.start
	propsEnd := s.start
	if n.Kind == yaml.ScalarNode || n.Anchor != "" || n.Style&yaml.TaggedStyle != 0 {
		for c := d.at(s.body); c == '!' || c == '&'; c = d.at(s.body) {
			propsEnd = s.body
			for propsEnd < len(d.src) && !isBlankByte(d.src[propsEnd]) && breakLen(d.src, propsEnd) == 0 &&
				!(inFlow && strings.IndexByte(",[]{}", d.src[propsEnd]) >= 0) {
				propsEnd++
			}
			s.body = d.skipSpace(propsEnd)
		}
	}

	switch n.Kind {
	case yaml.AliasNode:
		s.end = s.start + 1 + len(n.Value)
		if d.at(s.start) != '*' || s.end > len(d.src) || string(d.src[s.start+1:s.end]) != n.Value {
			fail(d.unproven(n))
		}
		d.tokens = append(d.tokens, [2]int{s.start, s.end})
	case yaml.ScalarNode:
		d.measureScalar(n, &s, propsEnd, parentIndent)
	case yaml.MappingNode, yaml.SequenceNode:
		if n.Style&yaml.FlowStyle != 0 {
			d.measureFlow(n, &s)
		} else {
			d.measureBlock(n, &s)
		}
	default:
		fail(d.unproven(n))
	}
	d.spans[n] = s
}

func (d *document) measureScalar(n *yaml.Node, s *span, propsEnd, parentIndent int) {
	switch {
	case n.Style&yaml.DoubleQuotedStyle != 0:
		s.end = d.quoteEnd(n, s.body, '"')
	case n.Style&yaml.SingleQuotedStyle != 0:
		s.end = d.quoteEnd(n, s.body, '\'')
	case n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0:
		d.measureBlockScalar(n, s, parentIndent)
		return
	case n.Value == "":
		s.body, s.end = propsEnd, propsEnd
		s.implicit = propsEnd == s.start
	default:
		s.end = d.plainEnd(n, s.body)
	}
	if !s.implicit {
		d.tokens = append(d.tokens, [2]int{s.start, s.end})
	}
}

func (d *document) quoteEnd(n *yaml.Node, i int, quote byte) int {
	if d.at(i) != quote {
		fail(d.unproven(n))
	}
	for i++; i < len(d.src); i++ {
		switch {
		case quote == '"' && d.src[i] == '\\':
			i++
		case d.src[i] == quote && quote == '\'' && d.at(i+1) == quote:
			i++
		case d.src[i] == quote:
			return i + 1
		}
	}
	fail(d.unproven(n))
	return 0
}

// plainEnd walks the text along the value the parser returned. Line breaks are
// folded: one becomes a space, each further one stays a line break.
func (d *document) plainEnd(n *yaml.Node, i int) int {
	value := n.Value
	for value != "" {
		if i >= len(d.src) {
			fail(d.unproven(n))
		}
		if d.src[i] == value[0] && breakLen(d.src, i) == 0 && !d.onlyBlanksBeforeBreak(i) {
			i, value = i+1, value[1:]
			continue
		}
		breaks := 0
		for i < len(d.src) {
			if size := breakLen(d.src, i); size > 0 {
				i, breaks = i+size, breaks+1
			} else if isBlankByte(d.src[i]) {
				i++
			} else {
				break
			}
		}
		folded := " "
		if breaks > 1 {
			folded = strings.Repeat("\n", breaks-1)
		}
		if breaks == 0 || !strings.HasPrefix(value, folded) {
			fail(d.unproven(n))
		}
		value = value[len(folded):]
	}
	return i
}

func (d *document) onlyBlanksBeforeBreak(i int) bool {
	if !isBlankByte(d.src[i]) {
		return false
	}
	i = d.skipBlanks(i)
	return i >= len(d.src) || breakLen(d.src, i) > 0
}

func (d *document) measureBlockScalar(n *yaml.Node, s *span, parentIndent int) {
	i := s.body
	if d.at(i) != '|' && d.at(i) != '>' {
		fail(d.unproven(n))
	}
	keep := false
	for i++; ; i++ {
		c := d.at(i)
		if c >= '1' && c <= '9' {
			s.indent = max(parentIndent, 0) + int(c-'0')
		} else if c == '+' {
			keep = true
		} else if c != '-' {
			break
		}
	}
	s.header, s.end = i, i
	d.tokens = append(d.tokens, [2]int{s.start, i})

	first := d.lineOf(i) + 1
	for line := first; line < d.lineCount(); line++ {
		blank := d.isBlankContent(line, s.indent)
		if !blank {
			spaces := d.leadingSpaces(line)
			if s.indent == 0 {
				if spaces <= parentIndent {
					break
				}
				s.indent = spaces
			}
			if spaces < s.indent {
				break
			}
		}
		if !blank || keep {
			s.end = d.textEnd(line)
		}
	}
	if s.end != i {
		d.tokens = append(d.tokens, [2]int{d.lineStart(first), s.end})
	}
}

func (d *document) leadingSpaces(line int) int {
	i := d.lineStart(line)
	start := i
	for d.at(i) == ' ' {
		i++
	}
	return i - start
}

// isBlankContent reports whether a line of a block scalar has no content. Spaces
// behind the indentation are content.
func (d *document) isBlankContent(line, indent int) bool {
	spaces := d.leadingSpaces(line)
	return d.lineStart(line)+spaces == d.textEnd(line) && (indent == 0 || spaces <= indent)
}

func (d *document) measureBlock(n *yaml.Node, s *span) {
	var list []entry
	if n.Kind == yaml.MappingNode {
		for i := 0; i < len(n.Content); i += 2 {
			e := entry{key: n.Content[i], value: n.Content[i+1]}
			d.measure(e.key, d.column(d.offset(e.key)), false)
			key := d.spans[e.key]
			e.start = key.start
			e.after = d.skipBlanks(key.end)
			if e.key.Kind == yaml.ScalarNode && d.at(e.after) == ':' {
				e.after++
			} else {
				d.oddMaps[n] = true
				e.after = key.end
			}
			list = append(list, d.measureValue(e, d.column(e.start), false))
		}
	} else {
		next := s.body
		for _, item := range n.Content {
			e := entry{value: item, start: d.skipSpace(next)}
			if d.at(e.start) != '-' {
				fail(d.unproven(n))
			}
			e.after = e.start + 1
			e = d.measureValue(e, d.column(e.start), false)
			next = e.end
			list = append(list, e)
		}
	}
	if len(list) == 0 {
		fail(d.unproven(n))
	}
	d.entries[n] = list
	s.end = list[len(list)-1].end
}

func (d *document) measureValue(e entry, indent int, inFlow bool) entry {
	d.measure(e.value, indent, inFlow)
	e.end = e.after
	if v := d.spans[e.value]; !v.implicit {
		e.end = v.end
	}
	return e
}

func (d *document) measureFlow(n *yaml.Node, s *span) {
	open, closing := byte('['), byte(']')
	if n.Kind == yaml.MappingNode {
		open, closing = '{', '}'
	}
	bracket := d.at(s.body) == open
	if !bracket && n.Kind == yaml.SequenceNode {
		fail(d.unproven(n))
	}
	var list []entry
	last := s.body + 1
	if n.Kind == yaml.MappingNode {
		for i := 0; i < len(n.Content); i += 2 {
			e := entry{key: n.Content[i], value: n.Content[i+1]}
			d.measure(e.key, 0, true)
			key := d.spans[e.key]
			e.start, e.after = key.start, d.skipSpace(key.end)
			if d.at(e.after) == ':' {
				e.after++
			} else {
				e.after, e.noColon = key.end, true
			}
			e = d.measureValue(e, 0, true)
			last = e.end
			list = append(list, e)
		}
	} else {
		for _, item := range n.Content {
			d.measure(item, 0, true)
			v := d.spans[item]
			last = v.end
			list = append(list, entry{value: item, start: v.start, after: v.start, end: v.end})
		}
	}
	d.entries[n] = list
	if !bracket {
		// [a: b] holds a map without braces.
		d.oddMaps[n] = true
		s.end = last
		return
	}
	i := d.skipSpace(last)
	if d.at(i) == ',' {
		i = d.skipSpace(i + 1)
	}
	if d.at(i) != closing {
		fail(d.unproven(n))
	}
	s.end = i + 1
}

func (d *document) findComments() {
	next := 0
	for i := d.bom; i < len(d.src); {
		if next < len(d.tokens) && i >= d.tokens[next][0] {
			i = max(i, d.tokens[next][1])
			next++
			continue
		}
		if d.src[i] == '#' && (isBlankByte(d.at(i-1)) || d.beginsLine(i)) {
			line := d.lineOf(i)
			c := comment{start: i, end: d.textEnd(line), line: line, alone: d.beginsLine(i)}
			d.byLine[line] = len(d.comments)
			d.comments = append(d.comments, c)
			i = c.end
			continue
		}
		i++
	}
}

func (d *document) isComment(line int) bool {
	i, ok := d.byLine[line]
	return ok && d.comments[i].alone
}

func (d *document) hasTrailingComment(line int) bool {
	i, ok := d.byLine[line]
	return ok && !d.comments[i].alone
}

// findSteps takes the indentation of new blocks from the first ones in the file.
func (d *document) findSteps() {
	d.mapStep, d.listStep = 0, -1
	var visit func(n *yaml.Node)
	visit = func(n *yaml.Node) {
		for _, e := range d.entries[n] {
			if e.key != nil && n.Style&yaml.FlowStyle == 0 && len(e.value.Content) > 0 && e.value.Style&yaml.FlowStyle == 0 {
				step := d.column(d.entries[e.value][0].start) - d.column(e.start)
				if e.value.Kind == yaml.MappingNode && d.mapStep == 0 && step > 0 {
					d.mapStep = step
				}
				if e.value.Kind == yaml.SequenceNode && d.listStep < 0 && step >= 0 {
					d.listStep = step
				}
			}
			visit(e.value)
		}
	}
	if d.root != nil {
		visit(d.root)
	}
	if d.mapStep == 0 {
		d.mapStep = 2
	}
	if d.listStep < 0 {
		d.listStep = d.mapStep
	}
}

// ownedEnd returns the start of the line after everything that belongs to a
// block entry: its text and the comment lines right below that are indented
// deeper than the entry.
func (d *document) ownedEnd(e entry) int {
	line := d.lineOf(e.end) + 1
	for line < d.lineCount() && d.isComment(line) && d.indent(line) > d.column(e.start) {
		line++
	}
	return d.lines[line]
}

// commentsAbove returns the offset of the first of the comment lines directly
// above entry i, or the start of the entry's line when there are none.
func (d *document) commentsAbove(list []entry, i int, isBlock bool) int {
	line := d.lineOf(list[i].start)
	if !d.beginsLine(list[i].start) {
		return list[i].start
	}
	first := 0
	switch {
	case i > 0 && isBlock:
		first = d.lineOf(d.ownedEnd(list[i-1]))
	case i > 0:
		first = d.lineOf(list[i-1].end) + 1
	}
	for line > first && d.isComment(line-1) {
		line--
	}
	return d.lineStart(line)
}

// lookup returns the position of the entry that a step names.
func (d *document) lookup(n *yaml.Node, s Step) (int, bool) {
	list := d.entries[n]
	if s.IsIndex {
		return s.Index, n.Kind == yaml.SequenceNode && s.Index >= 0 && s.Index < len(list)
	}
	if n.Kind != yaml.MappingNode {
		return 0, false
	}
	keys := make(anyMap, len(list))
	for i, e := range list {
		if e.key.Kind == yaml.ScalarNode && !isMergeKey(e.key) {
			keys[typedKey(e.key, n == d.root)] = i
		}
	}
	key, ok := findKey(keys, s.Key)
	if !ok {
		return 0, false
	}
	return keys[key].(int), true
}

// find returns the collection that holds the entry at p and its position there.
func (d *document) find(p Path) (parent *yaml.Node, i int, ok bool) {
	n := d.root
	for _, s := range p {
		if n == nil {
			return nil, 0, false
		}
		if i, ok = d.lookup(n, s); !ok {
			return nil, 0, false
		}
		parent, n = n, d.entries[n][i].value
	}
	return parent, i, parent != nil
}
