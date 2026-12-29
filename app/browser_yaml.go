package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v2"
	yamlv3 "gopkg.in/yaml.v3"

	"madappgang.com/meroku/yamledit"
)

// The visual editor in the browser reads an env YAML with js-yaml and posts the
// whole config back as js-yaml writes it. js-yaml types some plain scalars
// differently from yaml.v2: yes is a string to it, 0755 is 755, and a date is
// a point in time. Compared as yaml.v2 reads them, the file and the posted text
// would differ in values nobody edited. So both are read here by the rules of
// js-yaml, and only what differs in that view counts as a change.

// browserValue is a YAML value as js-yaml loads it.
type browserValue struct {
	kind yamlv3.Kind // MappingNode, SequenceNode or ScalarNode
	// canon is equal for equal values.
	canon string
	// copied is the canon of what the page makes of the value. It copies a
	// config property by property before it posts it, and a date, which is an
	// object without properties, becomes an empty map.
	copied string

	scalar interface{} // plain Go value of a scalar

	fields map[string]browserField
	items  []*browserValue
}

type browserField struct {
	keyText string // the key as the YAML spells it, without quotes
	value   *browserValue
}

// readBrowserYAML returns the value js-yaml loads from src. Text js-yaml
// refuses is a *yamledit.AmbiguousError.
func readBrowserYAML(src []byte) (*browserValue, error) {
	// Refuses duplicate keys, several documents and anchors that contain
	// themselves, so the recursion below ends.
	if _, err := yamledit.Decode(src); err != nil {
		return nil, err
	}
	var document yamlv3.Node
	if err := yamlv3.Unmarshal(src, &document); err != nil {
		return nil, &yamledit.AmbiguousError{Reason: err.Error()}
	}
	if len(document.Content) == 0 {
		return browserScalar("null", nil), nil
	}
	r := browserReader{}
	return r.read(document.Content[0])
}

// browserReader keeps the values read so far, so that each alias of an anchor
// costs nothing.
type browserReader map[*yamlv3.Node]*browserValue

func (r browserReader) read(n *yamlv3.Node) (v *browserValue, err error) {
	if n.Kind == yamlv3.AliasNode {
		n = n.Alias
	}
	if v, ok := r[n]; ok {
		return v, nil
	}
	switch n.Kind {
	case yamlv3.MappingNode:
		v, err = r.readMap(n)
	case yamlv3.SequenceNode:
		v, err = r.readList(n)
	default:
		v, err = readBrowserScalar(n)
	}
	if err != nil {
		return nil, err
	}
	r[n] = v
	return v, nil
}

func (r browserReader) readList(n *yamlv3.Node) (*browserValue, error) {
	if tag := n.ShortTag(); tag != "!!seq" {
		return nil, unknownBrowserTag(n)
	}
	v := &browserValue{kind: yamlv3.SequenceNode}
	for _, child := range n.Content {
		item, err := r.read(child)
		if err != nil {
			return nil, err
		}
		v.items = append(v.items, item)
	}
	v.setCanon()
	return v, nil
}

func (r browserReader) readMap(n *yamlv3.Node) (*browserValue, error) {
	if tag := n.ShortTag(); tag != "!!map" {
		return nil, unknownBrowserTag(n)
	}
	v := &browserValue{kind: yamlv3.MappingNode, fields: map[string]browserField{}}
	merged := map[string]bool{} // keys from <<, which a key of the map itself replaces
	for i := 0; i < len(n.Content); i += 2 {
		key, valueNode := n.Content[i], n.Content[i+1]
		value, err := r.read(valueNode)
		if err != nil {
			return nil, err
		}
		if key.Kind == yamlv3.ScalarNode && key.Tag == "!!merge" {
			if err := v.merge(value, merged, valueNode.Line); err != nil {
				return nil, err
			}
			continue
		}
		name, err := r.keyName(key)
		if err != nil {
			return nil, err
		}
		if _, exists := v.fields[name]; exists && !merged[name] {
			return nil, &yamledit.AmbiguousError{Reason: fmt.Sprintf("the key %q appears twice in one map", name), Line: key.Line}
		}
		delete(merged, name)
		text := key.Value
		if key.Kind == yamlv3.AliasNode {
			text = key.Alias.Value
		}
		v.fields[name] = browserField{keyText: text, value: value}
	}
	v.setCanon()
	return v, nil
}

// setCanon derives canon and copied of a map or a list from its content.
func (v *browserValue) setCanon() {
	var canon, copied strings.Builder
	add := func(prefix string, child *browserValue) {
		canon.WriteString(prefix + child.canon + ",")
		copied.WriteString(prefix + child.copied + ",")
	}
	if v.kind == yamlv3.SequenceNode {
		for _, item := range v.items {
			add("", item)
		}
		v.canon, v.copied = "["+canon.String()+"]", "["+copied.String()+"]"
		return
	}
	for _, name := range v.names() {
		add(strconv.Quote(name)+":", v.fields[name].value)
	}
	v.canon, v.copied = "{"+canon.String()+"}", "{"+copied.String()+"}"
}

// unchangedIn reports whether posted is what the page posts for v when nobody
// edits it.
func (v *browserValue) unchangedIn(posted *browserValue) bool {
	return posted.canon == v.canon || posted.canon == v.copied
}

// merge adds the keys of the value of <<, a map or a list of maps, that v does
// not have yet.
func (v *browserValue) merge(source *browserValue, merged map[string]bool, line int) error {
	sources := []*browserValue{source}
	if source.kind == yamlv3.SequenceNode {
		sources = source.items
	}
	for _, s := range sources {
		if s.kind != yamlv3.MappingNode {
			return &yamledit.AmbiguousError{Reason: "the value of << is not a map", Line: line}
		}
		for name, field := range s.fields {
			if _, exists := v.fields[name]; !exists {
				v.fields[name] = field
				merged[name] = true
			}
		}
	}
	return nil
}

func (v *browserValue) names() []string {
	names := make([]string, 0, len(v.fields))
	for name := range v.fields {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// keyName returns the property name that JavaScript makes of a map key.
func (r browserReader) keyName(n *yamlv3.Node) (string, error) {
	key, err := r.read(n)
	if err != nil {
		return "", err
	}
	if key.kind != yamlv3.ScalarNode || key.canon != key.copied {
		return "", &yamledit.UnsupportedError{Reason: "the visual editor cannot keep a key that is a date, a list or a map", Line: n.Line}
	}
	if s, ok := key.scalar.(string); ok {
		return s, nil
	}
	return key.canon, nil
}

func unknownBrowserTag(n *yamlv3.Node) error {
	return &yamledit.AmbiguousError{Reason: fmt.Sprintf("the visual editor cannot read the tag %s", n.ShortTag()), Line: n.Line}
}

func readBrowserScalar(n *yamlv3.Node) (*browserValue, error) {
	const quoted = yamlv3.DoubleQuotedStyle | yamlv3.SingleQuotedStyle | yamlv3.LiteralStyle | yamlv3.FoldedStyle
	if n.Style&yamlv3.TaggedStyle != 0 {
		return readTaggedScalar(n)
	}
	if n.Style&quoted != 0 {
		return browserString(n.Value), nil
	}
	for _, resolve := range []func(string) *browserValue{browserNull, browserBool, browserNumber, browserDate} {
		if v := resolve(n.Value); v != nil {
			return v, nil
		}
	}
	return browserString(n.Value), nil
}

func readTaggedScalar(n *yamlv3.Node) (*browserValue, error) {
	var v *browserValue
	switch n.ShortTag() {
	case "!!str":
		v = browserString(n.Value)
	case "!!null":
		v = browserNull(n.Value)
	case "!!bool":
		v = browserBool(n.Value)
	case "!!int", "!!float":
		v = browserNumber(n.Value)
	case "!!timestamp":
		v = browserDate(n.Value)
	case "!!binary":
		text := strings.NewReplacer("\r", "", "\n", "").Replace(n.Value)
		if data, err := base64.StdEncoding.DecodeString(text); err == nil {
			v = browserBinary(data)
		}
	default:
		return nil, unknownBrowserTag(n)
	}
	if v == nil {
		return nil, &yamledit.AmbiguousError{Reason: fmt.Sprintf("the value does not fit its tag %s", n.ShortTag()), Line: n.Line}
	}
	return v, nil
}

func browserScalar(canon string, value interface{}) *browserValue {
	return &browserValue{kind: yamlv3.ScalarNode, canon: canon, copied: canon, scalar: value}
}

func browserString(s string) *browserValue { return browserScalar(strconv.Quote(s), s) }

// browserBinary is an array of bytes, whose copy is a map from position to byte.
func browserBinary(data []byte) *browserValue {
	asMap := &browserValue{kind: yamlv3.MappingNode, fields: map[string]browserField{}}
	for i, b := range data {
		asMap.fields[strconv.Itoa(i)] = browserField{value: browserNumber(strconv.Itoa(int(b)))}
	}
	asMap.setCanon()
	v := browserScalar("binary:"+string(data), string(data))
	v.copied = asMap.canon
	return v
}

func browserNull(text string) *browserValue {
	switch text {
	case "", "~", "null", "Null", "NULL":
		return browserScalar("null", nil)
	}
	return nil
}

func browserBool(text string) *browserValue {
	switch text {
	case "true", "True", "TRUE":
		return browserScalar("true", true)
	case "false", "False", "FALSE":
		return browserScalar("false", false)
	}
	return nil
}

var (
	browserRadixPattern = regexp.MustCompile(`^[-+]?0(?:b[01_]*[01]|o[0-7_]*[0-7]|x[0-9a-fA-F_]*[0-9a-fA-F])$`)
	browserWholePattern = regexp.MustCompile(`^[-+]?[0-9][0-9_]*$`)
	browserFloatPattern = regexp.MustCompile(`^(?:[-+]?[0-9][0-9_]*(?:\.[0-9_]*)?(?:[eE][-+]?[0-9]+)?|\.[0-9_]+(?:[eE][-+]?[0-9]+)?)$`)
)

// browserNumber reads a number. All numbers of JavaScript are floats, so two
// whole numbers that round to one float are equal in canon. The value itself
// keeps every digit.
func browserNumber(text string) *browserValue {
	switch text {
	case ".inf", ".Inf", ".INF", "+.inf", "+.Inf", "+.INF":
		return browserScalar("Infinity", math.Inf(1))
	case "-.inf", "-.Inf", "-.INF":
		return browserScalar("-Infinity", math.Inf(-1))
	case ".nan", ".NaN", ".NAN":
		return browserScalar("NaN", math.NaN())
	}
	if strings.HasSuffix(text, "_") {
		return nil
	}
	digits := strings.ReplaceAll(text, "_", "")
	switch {
	case browserRadixPattern.MatchString(text):
		whole, ok := new(big.Int).SetString(digits, 0)
		if !ok {
			return nil
		}
		return browserWhole(whole)
	case browserWholePattern.MatchString(text):
		// Base 10 also after a leading zero.
		whole, ok := new(big.Int).SetString(digits, 10)
		if !ok {
			return nil
		}
		return browserWhole(whole)
	case browserFloatPattern.MatchString(text):
		f, err := strconv.ParseFloat(digits, 64)
		if err != nil && !math.IsInf(f, 0) {
			return nil
		}
		return browserScalar(jsNumber(f), f)
	}
	return nil
}

func browserWhole(n *big.Int) *browserValue {
	f, _ := new(big.Float).SetInt(n).Float64()
	switch {
	case n.IsInt64():
		return browserScalar(jsNumber(f), n.Int64())
	case n.IsUint64():
		return browserScalar(jsNumber(f), n.Uint64())
	}
	return browserScalar(jsNumber(f), f)
}

// jsNumber writes a number as JavaScript does. -0 is written as 0.
func jsNumber(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		return "0"
	}
	text, err := json.Marshal(f)
	if err != nil {
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return string(text)
}

var (
	browserDatePattern = regexp.MustCompile(`^([0-9]{4})-([0-9]{2})-([0-9]{2})$`)
	browserTimePattern = regexp.MustCompile(`^([0-9]{4})-([0-9]{1,2})-([0-9]{1,2})(?:[Tt]|[ \t]+)([0-9]{1,2}):([0-9]{2}):([0-9]{2})(?:\.([0-9]*))?(?:[ \t]*(?:Z|([-+])([0-9]{1,2})(?::([0-9]{2}))?))?$`)
)

// browserDate reads a date with or without a time, to the millisecond. Its
// value is the text, which is what yaml.v2 makes of a date.
func browserDate(text string) *browserValue {
	m := browserDatePattern.FindStringSubmatch(text)
	if m == nil {
		m = browserTimePattern.FindStringSubmatch(text)
	}
	if m == nil {
		return nil
	}
	part := func(i int) int {
		if i >= len(m) {
			return 0
		}
		n, _ := strconv.Atoi(m[i]) // digits by the pattern, or empty
		return n
	}
	at := time.Date(part(1), time.Month(part(2)), part(3), part(4), part(5), part(6), 0, time.UTC)
	if len(m) > 7 {
		millis, _ := strconv.Atoi((m[7] + "000")[:3])
		offset := time.Duration(part(9))*time.Hour + time.Duration(part(10))*time.Minute
		if m[8] == "-" {
			offset = -offset
		}
		at = at.Add(time.Duration(millis)*time.Millisecond - offset)
	}
	v := browserScalar("date:"+strconv.FormatInt(at.UnixMilli(), 10), text)
	v.copied = "{}"
	return v
}

// data returns the value as plain Go data.
func (v *browserValue) data() interface{} {
	switch v.kind {
	case yamlv3.MappingNode:
		m := make(map[string]interface{}, len(v.fields))
		for name, field := range v.fields {
			m[name] = field.value.data()
		}
		return m
	case yamlv3.SequenceNode:
		list := make([]interface{}, len(v.items))
		for i, item := range v.items {
			list[i] = item.data()
		}
		return list
	}
	return v.scalar
}

// applyBrowserSave changes the file to what the visual editor posted. A value
// that js-yaml reads alike from both texts keeps its bytes, and a key that is
// not in the posted text is removed.
func (f envFile) applyBrowserSave(posted []byte) (yamlChange, error) {
	unchanged := yamlChange{From: f, Data: f.Data}
	was, err := readBrowserYAML(f.Data)
	if err != nil {
		return unchanged, fmt.Errorf("the file as it is now: %w", err)
	}
	now, err := readBrowserYAML(posted)
	if err != nil {
		return unchanged, fmt.Errorf("the posted text: %w", err)
	}
	if now.kind != yamlv3.MappingNode {
		return unchanged, &yamledit.AmbiguousError{Reason: "the posted text holds no configuration"}
	}
	if was.unchangedIn(now) {
		return unchanged, nil
	}

	decoded, err := yamledit.Decode(f.Data)
	if err != nil {
		return unchanged, err
	}
	data := make(map[interface{}]interface{}, len(decoded))
	for key, value := range decoded {
		data[key] = value
	}
	if was.kind != yamlv3.MappingNode {
		was = &browserValue{kind: yamlv3.MappingNode} // a file without data
	}
	m := browserMerge{byPosition: map[string]bool{}}
	want := map[string]interface{}{}
	for key, value := range m.maps(nil, was, data, now) {
		name, ok := key.(string)
		if !ok {
			return unchanged, fmt.Errorf("a top-level key is not a string: %v", key)
		}
		want[name] = value
	}
	return f.applyMovesAndMap(nil, want, m.identity)
}

// browserMerge builds the wanted data of a visual save: the data of the file as
// yaml.v2 reads it, with the values the browser changed in the browser's types.
type browserMerge struct {
	// byPosition holds the paths of lists whose entries were matched by their
	// position, because one was renamed or because two share a name.
	byPosition map[string]bool
}

func (m browserMerge) identity(list yamledit.Path, entry map[string]interface{}) (string, bool) {
	if m.byPosition[list.String()] {
		return "", false
	}
	return envEntryIdentity(list, entry)
}

// value returns the wanted data at a path. data is what yaml.v2 reads there
// from the file.
func (m browserMerge) value(at yamledit.Path, was *browserValue, data interface{}, now *browserValue) interface{} {
	if was.unchangedIn(now) {
		return data
	}
	if was.kind == now.kind {
		switch d := data.(type) {
		case map[interface{}]interface{}:
			return m.maps(at, was, d, now)
		case []interface{}:
			return m.lists(at, was, d, now)
		}
	}
	return now.data()
}

func (m browserMerge) maps(at yamledit.Path, was *browserValue, data map[interface{}]interface{}, now *browserValue) map[interface{}]interface{} {
	want := make(map[interface{}]interface{}, len(now.fields))
	for name, field := range now.fields {
		old, exists := was.fields[name]
		if !exists {
			want[name] = field.value.data()
			continue
		}
		key := yamlV2Key(data, old.keyText)
		want[key] = m.value(at.Append(yamledit.Key(yamlKeyText(key))), old.value, data[key], field.value)
	}
	return want
}

// yamlV2Key returns the key of m that text spells. An unquoted key such as 8080
// is a number to yaml.v2.
func yamlV2Key(m map[interface{}]interface{}, text string) interface{} {
	if _, ok := m[text]; ok {
		return text
	}
	var key interface{}
	if err := yaml.Unmarshal([]byte(text), &key); err != nil {
		return text
	}
	switch key.(type) {
	case nil, bool, int, int64, uint64, float64:
		return key
	}
	return text
}

// yamlKeyText returns the text of a key in a yamledit.Path.
func yamlKeyText(key interface{}) string {
	if s, ok := key.(string); ok {
		return s
	}
	text, err := yaml.Marshal(key)
	if err != nil {
		return fmt.Sprint(key)
	}
	return strings.TrimSpace(string(text))
}

func (m browserMerge) lists(at yamledit.Path, was *browserValue, data []interface{}, now *browserValue) []interface{} {
	want := make([]interface{}, len(now.items))
	pairs := m.pair(at, was, data, now)
	for j, item := range now.items {
		if i := pairs[j]; i >= 0 {
			want[j] = m.value(at.Append(yamledit.Index(i)), was.items[i], data[i], item)
		} else {
			want[j] = item.data()
		}
	}
	return want
}

// pair returns for each posted entry the position of the file's entry it comes
// from, or -1 for a new one: an equal entry, else the one with the same
// identity, else, in a list of the same length, the one at the same position.
func (m browserMerge) pair(at yamledit.Path, was *browserValue, data []interface{}, now *browserValue) []int {
	pairs := make([]int, len(now.items))
	used := make([]bool, len(was.items))
	take := func(j, i int) { pairs[j], used[i] = i, true }
	for j, item := range now.items {
		pairs[j] = -1
		if j < len(was.items) && was.items[j].unchangedIn(item) {
			take(j, j)
		}
	}
	match := func(equal func(i, j int) bool) {
		for j := range now.items {
			for i := 0; i < len(was.items) && pairs[j] < 0; i++ {
				if !used[i] && equal(i, j) {
					take(j, i)
				}
			}
		}
	}
	match(func(i, j int) bool { return was.items[i].unchangedIn(now.items[j]) })

	oldIDs, oldUnique := entryIdentities(at, len(was.items), func(i int) interface{} { return data[i] })
	newIDs, newUnique := entryIdentities(at, len(now.items), func(j int) interface{} { return now.items[j].data() })
	if oldUnique && newUnique {
		match(func(i, j int) bool { return oldIDs[i] != "" && oldIDs[i] == newIDs[j] })
	} else {
		m.byPosition[at.String()] = true
	}

	if len(was.items) == len(now.items) {
		for j := range pairs {
			if pairs[j] < 0 && !used[j] {
				take(j, j)
				if oldIDs[j] != newIDs[j] {
					m.byPosition[at.String()] = true
				}
			}
		}
	}
	return pairs
}

// entryIdentities returns the identity of each entry of a list, "" for one
// without, and whether no two entries share one.
func entryIdentities(at yamledit.Path, n int, entry func(int) interface{}) (ids []string, unique bool) {
	ids, unique = make([]string, n), true
	seen := map[string]bool{}
	for i := range ids {
		fields := map[string]interface{}{}
		switch m := entry(i).(type) {
		case map[string]interface{}:
			fields = m
		case map[interface{}]interface{}:
			for key, value := range m {
				if name, ok := key.(string); ok {
					fields[name] = value
				}
			}
		default:
			continue
		}
		id, ok := envEntryIdentity(at, fields)
		if !ok {
			continue
		}
		unique = unique && !seen[id]
		ids[i], seen[id] = id, true
	}
	return ids, unique
}
