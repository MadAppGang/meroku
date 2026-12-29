package yamledit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	yamlv2 "gopkg.in/yaml.v2"
	"gopkg.in/yaml.v3"
)

// Inside the package all data has one form: maps are map[interface{}]interface{},
// lists are []interface{}, and scalars are nil, bool, string, int64, uint64 or
// float64.
type anyMap = map[interface{}]interface{}

// normalize brings plain Go data to that form.
func normalize(v interface{}) (interface{}, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, nil
		}
		f, err := x.Float64()
		return f, err
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Bool:
		return rv.Bool(), nil
	case reflect.String:
		return rv.String(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if u := rv.Uint(); u > math.MaxInt64 {
			return u, nil
		}
		return int64(rv.Uint()), nil
	case reflect.Float32, reflect.Float64:
		return rv.Float(), nil
	case reflect.Map:
		out := make(anyMap, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			key, err := normalize(iter.Key().Interface())
			if err != nil {
				return nil, err
			}
			if !isScalar(key) {
				return nil, errors.New("a map key is not a scalar")
			}
			value, err := normalize(iter.Value().Interface())
			if err != nil {
				return nil, err
			}
			out[key] = value
		}
		return out, nil
	case reflect.Slice, reflect.Array:
		out := make([]interface{}, rv.Len())
		for i := range out {
			value, err := normalize(rv.Index(i).Interface())
			if err != nil {
				return nil, err
			}
			out[i] = value
		}
		return out, nil
	}
	return nil, fmt.Errorf("a value of type %T cannot be written as YAML", v)
}

func isScalar(v interface{}) bool {
	switch v.(type) {
	case anyMap, []interface{}:
		return false
	}
	return true
}

func isEmptyValue(v interface{}) bool {
	switch x := v.(type) {
	case nil:
		return true
	case anyMap:
		return len(x) == 0
	case []interface{}:
		return len(x) == 0
	}
	return false
}

// canon returns a text that is equal for equal data. Scalars of different types
// differ, except an integer and a float with the same value.
func canon(v interface{}) string {
	var b strings.Builder
	writeCanon(&b, v)
	return b.String()
}

func writeCanon(b *strings.Builder, v interface{}) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case string:
		b.WriteString(strconv.Quote(x))
	case int64:
		b.WriteString("#" + strconv.FormatInt(x, 10))
	case uint64:
		b.WriteString("#" + strconv.FormatUint(x, 10))
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x == math.Trunc(x) {
			whole, _ := big.NewFloat(x).Int(nil)
			b.WriteString("#" + whole.String())
			return
		}
		b.WriteString("#" + strconv.FormatFloat(x, 'g', -1, 64))
	case []interface{}:
		b.WriteByte('[')
		for _, item := range x {
			writeCanon(b, item)
			b.WriteByte(',')
		}
		b.WriteByte(']')
	case anyMap:
		b.WriteByte('{')
		for _, key := range sortedKeys(x) {
			writeCanon(b, key)
			b.WriteByte(':')
			writeCanon(b, x[key])
			b.WriteByte(',')
		}
		b.WriteByte('}')
	}
}

func equalData(a, b interface{}) bool { return canon(a) == canon(b) }

func sortedKeys(m anyMap) []interface{} {
	keys := make([]interface{}, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return canon(keys[i]) < canon(keys[j]) })
	return keys
}

// firstDifference returns the path to the first value that is not equal.
func firstDifference(a, b interface{}, at Path) (Path, bool) {
	if equalData(a, b) {
		return nil, false
	}
	switch x := a.(type) {
	case anyMap:
		y, ok := b.(anyMap)
		if !ok {
			return at, true
		}
		for _, key := range sortedKeys(x) {
			other, exists := y[key]
			next := at.Append(Key(keyText(key)))
			if !exists {
				return next, true
			}
			if p, differs := firstDifference(x[key], other, next); differs {
				return p, true
			}
		}
		for _, key := range sortedKeys(y) {
			if _, exists := x[key]; !exists {
				return at.Append(Key(keyText(key))), true
			}
		}
	case []interface{}:
		y, ok := b.([]interface{})
		if !ok {
			return at, true
		}
		for i := 0; i < len(x) && i < len(y); i++ {
			if p, differs := firstDifference(x[i], y[i], at.Append(Index(i))); differs {
				return p, true
			}
		}
		return at.Append(Index(min(len(x), len(y)))), true
	}
	return at, true
}

// keyText returns the text under which a Step addresses a map key.
func keyText(key interface{}) string {
	if s, ok := key.(string); ok {
		return s
	}
	text, err := yamlv2.Marshal(key)
	if err != nil {
		return fmt.Sprint(key)
	}
	return strings.TrimSpace(string(text))
}

// findKey returns the key of m that text addresses: the string itself, or the
// key of another type that is written like this.
func findKey(m anyMap, text string) (interface{}, bool) {
	if _, ok := m[text]; ok {
		return text, true
	}
	typed := resolvePlain(text)
	if _, isString := typed.(string); isString {
		return text, false
	}
	if _, ok := m[typed]; ok {
		return typed, true
	}
	return text, false
}

// resolvePlain returns the value yaml.v2 reads from an unquoted scalar. The
// package follows yaml.v2, which reads y and n as booleans and 010 as 8.
func resolvePlain(text string) interface{} {
	if text != "" && strings.IndexByte("yYnNtTfFoO", text[0]) < 0 &&
		(text[0] >= 'a' && text[0] <= 'z' || text[0] >= 'A' && text[0] <= 'Z') {
		return text
	}
	var v interface{}
	if err := yamlv2.Unmarshal([]byte(text), &v); err != nil {
		return text
	}
	n, err := normalize(v)
	if err != nil || !isScalar(n) {
		return text
	}
	return n
}

// typedKey returns the key as yaml.v2 decodes it. The root map has string keys
// only.
func typedKey(n *yaml.Node, atRoot bool) interface{} {
	const quoted = yaml.DoubleQuotedStyle | yaml.SingleQuotedStyle | yaml.LiteralStyle | yaml.FoldedStyle
	if atRoot || n.Style&(quoted|yaml.TaggedStyle) != 0 {
		return n.Value
	}
	return resolvePlain(n.Value)
}

var errorLine = regexp.MustCompile(`line (\d+): `)

func ambiguous(err error) *AmbiguousError {
	text := strings.TrimPrefix(err.Error(), "yaml: ")
	line := 0
	if m := errorLine.FindStringSubmatchIndex(text); m != nil {
		line, _ = strconv.Atoi(text[m[2]:m[3]])
		text = text[m[1]:]
	}
	if strings.HasPrefix(text, "invalid map key") {
		text = "a map key is a list or a map" // the parser prints the key's content
	}
	return &AmbiguousError{Reason: "the YAML does not parse: " + text, Line: line}
}

// parse returns the root node, or nil for a document without data, and the data
// as yaml.v2 reads it.
func parse(src []byte) (*yaml.Node, anyMap, error) {
	dec := yaml.NewDecoder(bytes.NewReader(src))
	var document yaml.Node
	err := dec.Decode(&document)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, ambiguous(err)
	}
	var root *yaml.Node
	if err == nil {
		var next yaml.Node
		switch err := dec.Decode(&next); {
		case err == nil:
			return nil, nil, &AmbiguousError{Reason: "the file holds more than one YAML document", Line: next.Line}
		case !errors.Is(err, io.EOF):
			return nil, nil, ambiguous(err)
		}
		root = document.Content[0]
		isNull := root.Kind == yaml.ScalarNode && root.Tag == "!!null"
		if root.Kind != yaml.MappingNode && !isNull {
			return nil, nil, &AmbiguousError{Reason: "the top level of the file is not a map", Line: root.Line}
		}
		if err := checkDuplicates(root, true); err != nil {
			return nil, nil, err
		}
	}

	raw := map[string]interface{}{}
	if err := yamlv2.Unmarshal(src, &raw); err != nil {
		return nil, nil, ambiguous(err)
	}
	data, err := normalize(raw)
	if err != nil {
		return nil, nil, &AmbiguousError{Reason: err.Error()}
	}
	return root, data.(anyMap), nil
}

// checkDuplicates finds repeated keys. The strict mode of yaml.v2 is not used,
// because it also refuses a key that overrides a merged one.
func checkDuplicates(n *yaml.Node, atRoot bool) error {
	if n.Kind == yaml.MappingNode {
		seen := make(map[string]bool, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode || isMergeKey(key) {
				continue
			}
			id := canon(typedKey(key, atRoot))
			if seen[id] {
				return &AmbiguousError{Reason: fmt.Sprintf("the key %q appears twice in one map", key.Value), Line: key.Line}
			}
			seen[id] = true
		}
	}
	for _, child := range n.Content {
		if err := checkDuplicates(child, false); err != nil {
			return err
		}
	}
	return nil
}

func isMergeKey(n *yaml.Node) bool { return n.Kind == yaml.ScalarNode && n.Tag == "!!merge" }

// Decode returns the data of the document as yaml.v2 reads it. Everything that
// makes the data doubtful is an *AmbiguousError.
func Decode(src []byte) (map[string]interface{}, error) {
	if _, _, err := parse(src); err != nil {
		return nil, err
	}
	data := map[string]interface{}{}
	if err := yamlv2.Unmarshal(src, &data); err != nil {
		return nil, ambiguous(err)
	}
	return data, nil
}

// Verify reports the first path at which the data of the document differs from
// want, as an *UnsupportedError. Container types are not compared, scalar types
// are; an integer equals a float of the same value.
func Verify(data []byte, want map[string]interface{}) error {
	_, got, err := parse(data)
	if err != nil {
		return err
	}
	wanted, err := normalizeMap(want)
	if err != nil {
		return err
	}
	return proveEqual(got, wanted)
}

func normalizeMap(m map[string]interface{}) (anyMap, error) {
	n, err := normalize(m)
	if err != nil {
		return nil, &UnsupportedError{Reason: err.Error()}
	}
	return n.(anyMap), nil
}

// proveEqual names the path only: the values can be secret.
func proveEqual(got, want anyMap) error {
	if p, differs := firstDifference(want, got, nil); differs {
		return &UnsupportedError{Reason: fmt.Sprintf("the edited text does not read back as the wanted data at %s", p)}
	}
	return nil
}
