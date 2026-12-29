package main

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// What a person or an agent may see of an env YAML: its data without secret
// values, and its text without them.

// unknownKey is a key that meroku does not know. Value is redactedMarker, or the
// value itself when it is empty.
type unknownKey struct {
	Path  string      `json:"path"`
	Value interface{} `json:"value"`
}

// configForDisplay returns the settings of an env YAML as JSON data with every
// secret value that is not empty replaced by redactedMarker, and the keys that
// meroku does not know, which the data leaves out.
func configForDisplay(data map[string]interface{}) (shown map[string]interface{}, unknown []unknownKey) {
	unknown = []unknownKey{}
	shown, _ = configRoot.display(data, &unknown).(map[string]interface{})
	return shown, unknown
}

// unknownConfigKeys returns the paths of the keys that meroku does not know.
func unknownConfigKeys(data map[string]interface{}) []string {
	_, unknown := configForDisplay(data)
	paths := make([]string, len(unknown))
	for i, key := range unknown {
		paths[i] = key.Path
	}
	return paths
}

// shown is a value at p as JSON data, with secrets and unknown values masked.
func (p configPlace) shown(value interface{}) interface{} { return p.display(value, nil) }

// display masks value. With unknown, the keys that meroku does not know are
// recorded there and left out.
func (p configPlace) display(value interface{}, unknown *[]unknownKey) interface{} {
	if isEmptyValue(value) {
		return plainValue(value)
	}
	if p.unknown {
		return redactedMarker
	}
	if p.isFreeForm() {
		return plainValue(value)
	}
	if m, ok := asYAMLMapping(value); ok {
		out := map[string]interface{}{}
		for _, key := range allKeys(m, yamlMapping{}) {
			_, child, _ := m.findKey(key)
			place := p.key(key)
			if place.unknown && unknown != nil {
				*unknown = append(*unknown, unknownKey{Path: place.path, Value: place.display(child, nil)})
				continue
			}
			out[key] = place.display(child, unknown)
		}
		return out
	}
	if list, ok := value.([]interface{}); ok {
		out := make([]interface{}, len(list))
		for i, raw := range list {
			place := p.item(i)
			if entry, ok := asYAMLMapping(raw); ok {
				place = p.entry(entry, i)
			}
			out[i] = place.display(raw, unknown)
		}
		return out
	}
	if p.secret {
		return redactedMarker
	}
	return plainValue(value)
}

// isEmptyValue reports whether YAML data is null, an empty text or an empty
// collection. There is nothing in it to mask, and a mask would say that the
// setting is set.
func isEmptyValue(value interface{}) bool {
	if value == nil || value == "" {
		return true
	}
	if m, ok := asYAMLMapping(value); ok {
		return len(allKeys(m, yamlMapping{})) == 0
	}
	list, ok := value.([]interface{})
	return ok && len(list) == 0
}

// plainValue converts YAML data to the types that JSON data has, whole numbers
// as int.
func plainValue(value interface{}) interface{} {
	if m, ok := asYAMLMapping(value); ok {
		out := map[string]interface{}{}
		for _, key := range allKeys(m, yamlMapping{}) {
			_, child, _ := m.findKey(key)
			out[key] = plainValue(child)
		}
		return out
	}
	switch x := value.(type) {
	case []interface{}:
		out := make([]interface{}, len(x))
		for i := range x {
			out[i] = plainValue(x[i])
		}
		return out
	case int64:
		return int(x)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return scalarText(x)
		}
		return yamlNumber(x)
	}
	return value
}

// maskedText is the text of an env YAML, line by line, that may be shown.
type maskedText struct {
	lines    []string
	original []string
	// hidden is the column, in characters, from which a line is a secret
	// value or belongs to an unknown key. Lines count from 1.
	hidden map[int]int
	mask   *textMask
}

// maskEnvText masks the text of an env YAML: the values at secret places,
// everything below a key meroku does not know, and in comments whatever looks
// like the value of a setting.
func maskEnvText(text []byte, mask *textMask) (*maskedText, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(text, &doc); err != nil {
		return nil, err
	}
	m := &maskedText{original: splitLines(text), hidden: map[int]int{}, mask: mask}
	if len(doc.Content) > 0 {
		m.node(configRoot, doc.Content[0], len(m.original), false)
	}

	comments := commentMasker{mask: mask}
	m.lines = make([]string, len(m.original))
	for i, line := range m.original {
		from, isHidden := m.hidden[i+1]
		if !isHidden {
			m.lines[i] = comments.line(line)
			continue
		}
		comments.reset()
		runes := []rune(line)
		from = min(from, len(runes))
		m.lines[i] = string(runes[:from])
		if strings.TrimSpace(string(runes[from:])) != "" {
			m.lines[i] += redactedMarker
		}
	}
	return m, nil
}

// comment returns what may be shown of a comment. line counts from 1.
func (m *maskedText) comment(line int, text string) string {
	if line < 1 || line > len(m.original) {
		return redactedMarker
	}
	original := m.original[line-1]
	start := utf8.RuneCountInString(original) - utf8.RuneCountInString(strings.TrimSuffix(text, "\r"))
	if from, isHidden := m.hidden[line]; isHidden && from <= start {
		return redactedMarker
	}
	if strings.HasPrefix(strings.TrimSpace(original), "#") {
		return strings.TrimSpace(m.lines[line-1])
	}
	return (&commentMasker{mask: m.mask}).comment(text)
}

// hide hides a line from a column on.
func (m *maskedText) hide(line, column int) {
	if old, ok := m.hidden[line]; !ok || column < old {
		m.hidden[line] = column
	}
}

func (m *maskedText) hideLines(from, to int) {
	for line := from; line <= to; line++ {
		m.hide(line, indentOf(m.line(line)))
	}
}

// line returns line n without a byte order mark, which the YAML reader does not
// count.
func (m *maskedText) line(n int) string {
	if n < 1 || n > len(m.original) {
		return ""
	}
	return strings.TrimPrefix(m.original[n-1], byteOrderMark)
}

const byteOrderMark = "\xef\xbb\xbf"

func indentOf(line string) int {
	return utf8.RuneCountInString(line) - utf8.RuneCountInString(strings.TrimLeftFunc(line, unicode.IsSpace))
}

// node hides the secret parts below n, the value of the setting at p. until is
// the last line that can belong to n.
func (m *maskedText) node(p configPlace, n *yaml.Node, until int, inFlow bool) {
	inFlow = inFlow || n.Style&yaml.FlowStyle != 0
	step := 1
	if n.Kind == yaml.MappingNode {
		step = 2
	}
	for i := 0; i+step <= len(n.Content); i += step {
		// The last line before the next key or item. In a flow collection the
		// next one can start on the line where this one ends.
		end := until
		if i+step < len(n.Content) {
			end = n.Content[i+step].Line
			if !inFlow {
				end--
			}
		}
		end = max(end, n.Content[i].Line)
		switch n.Kind {
		case yaml.MappingNode:
			m.entry(p.key(n.Content[i].Value), n.Content[i], n.Content[i+1], end, inFlow)
		case yaml.SequenceNode:
			m.node(p.item(i), n.Content[i], end, inFlow)
		}
	}
}

func (m *maskedText) entry(p configPlace, key, value *yaml.Node, until int, inFlow bool) {
	if !p.secret {
		m.node(p, value, until, inFlow)
		return
	}
	if !inFlow {
		until = m.withoutCommentsBelow(value, key.Line, until, key.Column-1)
	}
	m.hideLines(key.Line+1, until)
	if comment, ok := m.emptyAfterKey(key, value); ok {
		if comment >= 0 {
			m.hide(key.Line, comment)
		}
		return
	}
	m.hideAfterKey(key)
	if p.unknown || inFlow || value.Style&yaml.FlowStyle != 0 {
		return
	}
	switch value.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(value.Content); i += 2 {
			m.showKey(value.Content[i], value.Content[i+1])
		}
	case yaml.SequenceNode:
		m.showNames(p, value)
	}
}

// showNames shows the names of the entries of a secret list, and the names of
// their keys.
func (m *maskedText) showNames(p configPlace, list *yaml.Node) {
	for _, item := range list.Content {
		if item.Kind != yaml.MappingNode || item.Style&yaml.FlowStyle != 0 {
			continue
		}
		for i := 0; i+1 < len(item.Content); i += 2 {
			key, value := item.Content[i], item.Content[i+1]
			m.showKey(key, value)
			if !slices.Contains(p.rule().Identity, key.Value) || value.Kind != yaml.ScalarNode || value.Line != key.Line {
				continue
			}
			delete(m.hidden, key.Line)
			line := m.line(key.Line)
			if comment := strings.IndexByte(line, '#'); comment >= 0 {
				m.hide(key.Line, utf8.RuneCountInString(line[:comment]))
			}
		}
	}
}

// showKey shows a key inside a hidden block and keeps its value hidden, unless
// that is empty.
func (m *maskedText) showKey(key, value *yaml.Node) {
	if comment, ok := m.emptyAfterKey(key, value); ok {
		delete(m.hidden, key.Line)
		if comment >= 0 {
			m.hide(key.Line, comment)
		}
		return
	}
	if after, ok := m.afterKey(key); ok {
		m.hidden[key.Line] = after
	}
}

// reEmptyValue is an empty value with nothing behind it on its line but a
// comment.
var reEmptyValue = regexp.MustCompile(`^(?:(?:""|''|\{\}|\[\]|~|null|Null|NULL)(?:\s*$|\s+#)|\s*$|#)`)

// emptyAfterKey reports whether the line of a key ends in an empty value.
// comment is the column of the comment behind it, which can hold the value that
// was there before, or -1.
func (m *maskedText) emptyAfterKey(key, value *yaml.Node) (comment int, ok bool) {
	isEmptyScalar := value.Kind == yaml.ScalarNode && (value.Value == "" || value.ShortTag() == "!!null")
	isEmptyCollection := (value.Kind == yaml.MappingNode || value.Kind == yaml.SequenceNode) && len(value.Content) == 0
	if !isEmptyScalar && !isEmptyCollection {
		return -1, false
	}
	after, ok := m.afterKey(key)
	if !ok {
		return -1, false
	}
	rest := reEmptyValue.FindString(string([]rune(m.line(key.Line))[after:]))
	switch {
	case strings.HasSuffix(rest, "#"):
		return after + utf8.RuneCountInString(rest) - 1, true
	case rest != "":
		return -1, true
	}
	// The value can be on a line below, or there is none.
	return -1, after >= utf8.RuneCountInString(m.line(key.Line))
}

func (m *maskedText) hideAfterKey(key *yaml.Node) {
	after, ok := m.afterKey(key)
	if !ok {
		after = max(key.Column-1, 0)
	}
	line := []rune(m.line(key.Line))
	if strings.TrimSpace(string(line[min(after, len(line)):])) != "" {
		m.hide(key.Line, after)
	}
}

// afterKey is the column where the text after "key: " starts. It is not known
// for a key that spans lines or has its colon elsewhere.
func (m *maskedText) afterKey(key *yaml.Node) (int, bool) {
	line := []rune(m.line(key.Line))
	at := key.Column - 1
	if at < 0 || at >= len(line) {
		return 0, false
	}
	if quote := line[at]; quote == '"' || quote == '\'' {
		for at++; at < len(line) && line[at] != quote; at++ {
			if quote == '"' && line[at] == '\\' {
				at++
			}
		}
		at++
	} else {
		at += utf8.RuneCountInString(key.Value)
	}
	for at < len(line) && line[at] == ' ' {
		at++
	}
	if at >= len(line) || line[at] != ':' {
		return 0, false
	}
	at++
	for at < len(line) && (line[at] == ' ' || line[at] == '\t') {
		at++
	}
	return at, true
}

// withoutCommentsBelow leaves out the blank lines and comments that follow a
// value and are not indented below its key: they belong to what comes next. In
// a quoted value of several lines, such a line can be a part of the value.
func (m *maskedText) withoutCommentsBelow(value *yaml.Node, from, until, column int) int {
	if last := lastNode(value); last.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 && !m.closesOnLine(last) {
		return until
	}
	for ; until > from; until-- {
		line := m.line(until)
		text := strings.TrimSpace(line)
		if text != "" && (text[0] != '#' || indentOf(line) > column) {
			break
		}
	}
	return until
}

func lastNode(n *yaml.Node) *yaml.Node {
	for len(n.Content) > 0 {
		n = n.Content[len(n.Content)-1]
	}
	return n
}

// closesOnLine reports whether a quoted value ends on the line it starts on.
func (m *maskedText) closesOnLine(n *yaml.Node) bool {
	line := []rune(m.line(n.Line))
	quote := '"'
	if n.Style&yaml.SingleQuotedStyle != 0 {
		quote = '\''
	}
	open := false
	for i := max(n.Column-1, 0); i < len(line); i++ {
		switch {
		case open && quote == '"' && line[i] == '\\':
			i++
		case line[i] != quote:
		case !open:
			open = true
		case quote == '\'' && i+1 < len(line) && line[i+1] == quote:
			i++
		default:
			return true
		}
	}
	return false
}

// commentMasker masks the comments of consecutive lines. A comment can be a
// setting that is switched off, whose value nothing else knows.
type commentMasker struct {
	mask *textMask
	// active says that the comment above has a key at column. Text that is
	// indented further is its value.
	active bool
	column int
	// block is set when all of that text is one value.
	block bool
}

func (c *commentMasker) reset() { c.active = false }

// line returns a line of the file with its comment masked. A # inside quotes
// or a block of text is treated as a comment too, which hides more, not less.
func (c *commentMasker) line(line string) string {
	text := strings.TrimLeft(line, " \t")
	if strings.HasPrefix(text, "#") {
		return line[:len(line)-len(text)] + c.whole(text)
	}
	c.reset()
	for at := 1; at < len(line); at++ {
		if line[at] == '#' && (line[at-1] == ' ' || line[at-1] == '\t') {
			return line[:at] + c.comment(line[at:])
		}
	}
	return line
}

// whole masks a line that is only a comment.
func (c *commentMasker) whole(text string) string {
	body := strings.TrimLeft(text, "#")
	content := strings.TrimLeft(body, " \t")
	if content == "" {
		return text
	}
	column := len(body) - len(content)
	_, isSetting := c.setting(content)
	if c.active && column > c.column && (c.block || !isSetting) {
		return text[:len(text)-len(content)] + redactedMarker
	}
	c.active = isSetting
	c.column = column
	c.block = isSetting && reBlockValue.MatchString(content)
	return c.comment(text)
}

// reBlockValue is a value that goes on in the lines below: a block of text or
// a quote that does not end.
var reBlockValue = regexp.MustCompile(`[:=]\s*([|>][-+0-9]*\s*|"[^"]*|'[^']*)$`)

// comment masks a comment that starts with #. Every # in it can start another
// one, as in a line that was switched off together with its own comment.
func (c *commentMasker) comment(text string) string {
	var b strings.Builder
	for text != "" {
		end := len(text)
		if i := strings.Index(text[1:], " #"); i >= 0 {
			end = i + 2
		}
		part := text[:end]
		text = text[end:]
		content := strings.TrimLeft(strings.TrimLeft(part, "#"), " \t")
		masked, isSetting := c.setting(content)
		if !isSetting {
			b.WriteString(c.mask.text(part))
			continue
		}
		b.WriteString(part[:len(part)-len(content)] + masked)
		if text != "" {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

var (
	reCommentItem = regexp.MustCompile(`^(?:-\s+)+`)
	// A key ends at a colon with a space, a quote or nothing behind it, so the
	// colon in an address is not one.
	reCommentKey    = regexp.MustCompile(`^[^:]*(?::[^\s"':][^:]*)*:(?:\s+|["']|$)`)
	reCommentAssign = regexp.MustCompile(`^(?:export\s+)?["']?[A-Za-z_][A-Za-z0-9_.-]*["']?\s*=\s*`)
	// KEY:value is not a setting to YAML, but it can be meant as one.
	reCommentColon = regexp.MustCompile(`^(["']?[A-Za-z_][A-Za-z0-9_.-]*["']?:)[^/\s]`)
)

// setting masks the value in "key: value", "KEY=value" and "- value", and
// reports whether content has one of these forms.
func (c *commentMasker) setting(content string) (string, bool) {
	item := reCommentItem.FindString(content)
	rest := content[len(item):]
	for _, form := range []*regexp.Regexp{reCommentAssign, reCommentKey} {
		key := form.FindString(rest)
		if key == "" {
			continue
		}
		if strings.TrimSpace(rest[len(key):]) == "" {
			return item + c.mask.text(strings.TrimRight(rest, " \t")), true
		}
		return item + c.mask.text(key) + redactedMarker, true
	}
	if key := reCommentColon.FindStringSubmatch(rest); key != nil {
		return item + c.mask.text(key[1]) + redactedMarker, true
	}
	if item != "" && strings.TrimSpace(rest) != "" {
		return item + redactedMarker, true
	}
	return "", false
}

// diffContext is the number of unchanged lines around a change in a diff.
const diffContext = 3

// maskedDiff is the difference of two texts of an env YAML as a unified diff
// without secret values. A line that changed only in its secret value appears
// twice with the same text.
func maskedDiff(before, after []byte, mask *textMask) (string, error) {
	was, err := maskEnvText(before, mask)
	if err != nil {
		return "", err
	}
	now, err := maskEnvText(after, mask)
	if err != nil {
		return "", err
	}
	ops := diffLines(was.original, now.original)

	var b strings.Builder
	for i := 0; i < len(ops); {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		// A hunk goes on while less than two contexts of equal lines follow.
		start, last := max(i-diffContext, 0), i
		for i++; i < len(ops) && i-last <= 2*diffContext; i++ {
			if ops[i].kind != ' ' {
				last = i
			}
		}
		i = last + 1
		hunk := ops[start:min(last+1+diffContext, len(ops))]

		var lines strings.Builder
		oldCount, newCount := 0, 0
		for _, op := range hunk {
			text := ""
			if op.kind != '+' {
				oldCount++
				text = was.lines[op.old]
			}
			if op.kind != '-' {
				newCount++
				text = now.lines[op.new]
			}
			lines.WriteString(string(op.kind) + text + "\n")
		}
		b.WriteString("@@ -" + hunkRange(hunk[0].old, oldCount) + " +" + hunkRange(hunk[0].new, newCount) + " @@\n")
		b.WriteString(lines.String())
	}
	return b.String(), nil
}

func hunkRange(first, count int) string {
	if count > 0 {
		first++
	}
	return strconv.Itoa(first) + "," + strconv.Itoa(count)
}

// lineOp is a line of a diff: ' ' is in both texts, '-' only in the old one and
// '+' only in the new one. old and new are the positions reached in each.
type lineOp struct {
	kind     rune
	old, new int
}

func diffLines(before, after []string) []lineOp {
	head := 0
	for head < len(before) && head < len(after) && before[head] == after[head] {
		head++
	}
	tail := 0
	for tail < len(before)-head && tail < len(after)-head && before[len(before)-1-tail] == after[len(after)-1-tail] {
		tail++
	}
	a, b := before[head:len(before)-tail], after[head:len(after)-tail]

	// common[i][j] is the length of the longest common part of a[i:] and b[j:].
	common := make([][]int, len(a)+1)
	for i := range common {
		common[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				common[i][j] = common[i+1][j+1] + 1
			} else {
				common[i][j] = max(common[i+1][j], common[i][j+1])
			}
		}
	}

	ops := make([]lineOp, 0, len(before)+len(b))
	for i := range head {
		ops = append(ops, lineOp{' ', i, i})
	}
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			ops = append(ops, lineOp{' ', head + i, head + j})
			i++
			j++
		case i < len(a) && (j == len(b) || common[i+1][j] >= common[i][j+1]):
			ops = append(ops, lineOp{'-', head + i, head + j})
			i++
		default:
			ops = append(ops, lineOp{'+', head + i, head + j})
			j++
		}
	}
	for k := range tail {
		ops = append(ops, lineOp{' ', len(before) - tail + k, len(after) - tail + k})
	}
	return ops
}

// originalLines returns for each line of edited its number in original, counted
// from 1, or 0 for a line that is not in it.
func originalLines(original, edited []string) []int {
	lines := make([]int, len(edited))
	for _, op := range diffLines(original, edited) {
		if op.kind == ' ' {
			lines[op.new] = op.old + 1
		}
	}
	return lines
}
