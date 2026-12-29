package yamledit

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"

	yamlv2 "gopkg.in/yaml.v2"
	"gopkg.in/yaml.v3"
)

// encodeScalar returns a one-line text that yaml.v2 reads back as v.
func encodeScalar(v interface{}) string {
	if s, ok := v.(string); ok && !utf8.ValidString(s) {
		fail(&UnsupportedError{Reason: "a string is not valid UTF-8"})
	}
	if f, ok := v.(float64); ok && f == math.Trunc(f) && math.Abs(f) < 1e15 {
		// The encoder would write 1048576 as 1.048576e+06.
		v = int64(f)
	}
	raw, err := yamlv2.Marshal(v)
	if err != nil {
		fail(&UnsupportedError{Reason: err.Error()})
	}
	text := strings.TrimSuffix(string(raw), "\n")
	if s, ok := v.(string); ok && strings.Contains(text, "\n") {
		return doubleQuoted(s)
	}
	return text
}

// encodeFlowScalar is encodeScalar for a place inside [] or {}.
func encodeFlowScalar(v interface{}) string {
	if s, ok := v.(string); ok {
		if !utf8.ValidString(s) {
			fail(&UnsupportedError{Reason: "a string is not valid UTF-8"})
		}
		return doubleQuoted(s)
	}
	return encodeScalar(v)
}

var simpleKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_./-]*$`)

func encodeFlowKey(key interface{}) string {
	if s, ok := key.(string); ok && simpleKey.MatchString(s) {
		return encodeScalar(s)
	}
	return encodeFlowScalar(key)
}

// encodeLike keeps the quotes of the scalar that is replaced when the new text
// allows them.
func encodeLike(old *yaml.Node, v interface{}) string {
	s, ok := v.(string)
	if !ok || old == nil || old.Kind != yaml.ScalarNode || old.Style&yaml.TaggedStyle != 0 || !utf8.ValidString(s) {
		return encodeScalar(v)
	}
	switch {
	case old.Style&yaml.DoubleQuotedStyle != 0:
		return doubleQuoted(s)
	case old.Style&yaml.SingleQuotedStyle != 0 && allPrintable(s) && !strings.Contains(s, "\n"):
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	case old.Style&yaml.SingleQuotedStyle != 0:
		return doubleQuoted(s)
	}
	return encodeScalar(v)
}

func hasQuotes(n *yaml.Node) bool {
	return n != nil && n.Kind == yaml.ScalarNode && n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0
}

func doubleQuoted(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\r':
			b.WriteString(`\r`)
		case isPrintable(r):
			b.WriteRune(r)
		case r <= 0xff:
			fmt.Fprintf(&b, `\x%02X`, r)
		default:
			b.WriteByte('\\')
			fmt.Fprintf(&b, "u%04X", r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// isPrintable excludes control characters, the line breaks other than \n and the
// byte order mark.
func isPrintable(r rune) bool {
	switch {
	case r < 0x20, r >= 0x7f && r <= 0x9f, r == 0x2028, r == 0x2029, r == 0xfeff, r == 0xfffe, r == 0xffff:
		return false
	}
	return true
}

func allPrintable(s string) bool {
	for _, r := range s {
		if !isPrintable(r) && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}

// literalBlock returns the header and the content lines of a literal block
// scalar for s, or false when s has no line break or a block would not hold it.
func literalBlock(s string) (header string, content []string, ok bool) {
	body := strings.TrimSuffix(s, "\n")
	if !strings.Contains(s, "\n") || body == "" || strings.HasSuffix(body, "\n") ||
		strings.ContainsRune(" \t\n", rune(s[0])) || !utf8.ValidString(s) || !allPrintable(s) {
		return "", nil, false
	}
	content = strings.Split(body, "\n")
	if strings.Trim(content[len(content)-1], " \t") == "" {
		return "", nil, false
	}
	if body == s {
		return "|-", content, true
	}
	return "|", content, true
}
