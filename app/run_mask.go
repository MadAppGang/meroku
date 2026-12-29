package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Masking of what a run writes and returns.
//
// Free text (what Terraform, AWS and Neon print, error messages) goes through
// textMask.text, which replaces known values. Fields that Terraform or meroku
// defines, such as an address, an action, an attribute name, a stage or a path,
// never do: an environment variable DB_USER with the value postgres would make
// module.postgres[0] unreadable.

// secretRule names a place in an env YAML that holds secret values.
type secretRule struct {
	// Path leads from the top of the file, as in services[].env_vars. "[]" is
	// every entry of a list. Everything below the place is secret.
	Path string
	// Field is set for a secret field, and not for environment variables. The
	// value of a field is masked even when it equals a name that is otherwise
	// left alone, and also as a for_each key in an address.
	Field bool
}

// configSecretRules are the places in an env YAML that hold secret values.
var configSecretRules = []secretRule{
	{Path: "workload.backend_env_variables"},
	{Path: "workload.slack_webhook", Field: true},
	{Path: "services[].env_vars"},
	{Path: "services[].env_variables"},
	{Path: "scheduled_tasks[].environment_variables"},
	{Path: "event_processor_tasks[].environment_variables"},
	{Path: "amplify_apps[].environment_variables"},
	{Path: "amplify_apps[].branches[].environment_variables"},
	{Path: "amplify_apps[].github_oauth_token", Field: true},
	{Path: "cloudfront_distributions[].origins[].custom_headers", Field: true},
	{Path: "github_runners.runners[].env_variables"},
	{Path: "compute.pools[].user_data_extra", Field: true},
}

// secretValue is one value that must not be shown.
type secretValue struct {
	// Name is the variable or key that holds it.
	Name  string
	Value string
	// Field is secretRule.Field.
	Field bool
}

// configSecrets finds the secret values of an env YAML: those at the places
// the rules name, and every value below a key the config structs do not
// declare. keep are the names that free text may show even when an environment
// variable has the same value.
func configSecrets(data map[string]interface{}, rules []secretRule) (secrets []secretValue, keep []string) {
	c := collectSecrets(data, rules)

	for _, key := range []string{"project", "env", "region", "account_id"} {
		keep = append(keep, scalarText(data[key]))
	}
	for _, list := range []string{"services", "scheduled_tasks", "event_processor_tasks"} {
		entries, _ := data[list].([]interface{})
		for _, raw := range entries {
			if entry, ok := asYAMLMapping(raw); ok {
				name, _ := entry.lookup("name")
				keep = append(keep, scalarText(name))
			}
		}
	}
	return c.found, keep
}

// envFileSecrets are the secrets of an env YAML's text, for newTextMask. A file
// of an older schema version is migrated in memory; its own values count too,
// because a migration can drop or move them. An error of this function can
// quote the file.
func envFileSecrets(text []byte, name string) (secrets []secretValue, keep []string, err error) {
	data, err := loadEnvMapFromBytes(text, name)
	if err != nil {
		return nil, nil, err
	}
	secrets, keep = configSecrets(data, configSecretRules)
	old, err := envFile{Path: name, Data: text}.decode()
	if err != nil {
		return nil, nil, err
	}
	if detectSchemaVersion(old) >= CurrentSchemaVersion {
		return secrets, keep, nil
	}
	// A key of the old schema looks undeclared. Its value is no secret when
	// the migrated file has it at a declared place.
	plain := collectSecrets(data, configSecretRules).plain
	for _, s := range collectSecrets(old, configSecretRules).found {
		if _, declared := plain[s.Value]; s.Field || !declared {
			secrets = append(secrets, s)
		}
	}
	return secrets, keep, nil
}

type secretCollector struct {
	rules map[string]secretRule
	found []secretValue
	// plain are the other values.
	plain map[string]struct{}
}

func collectSecrets(data map[string]interface{}, rules []secretRule) secretCollector {
	c := secretCollector{rules: map[string]secretRule{}, plain: map[string]struct{}{}}
	for _, r := range rules {
		c.rules[r.Path] = r
	}
	c.walk("", data, reflect.TypeOf(Env{}))
	return c
}

// walk looks for secrets in value. t is its declared type; nil means that the
// structs do not say.
func (c *secretCollector) walk(path string, value interface{}, t reflect.Type) {
	if r, ok := c.rules[path]; ok {
		c.collect(path[strings.LastIndexByte(path, '.')+1:], value, r.Field)
		return
	}
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if m, ok := asYAMLMapping(value); ok {
		for _, key := range unionKeys(m, yamlMapping{}) {
			child, _ := m.lookup(key)
			at := strings.TrimPrefix(path+"."+key, ".")
			var childType reflect.Type
			switch {
			case t == nil:
			case t.Kind() == reflect.Map:
				childType = t.Elem()
			case t.Kind() == reflect.Struct:
				var declared bool
				if childType, declared = yamlFieldType(t, key); !declared {
					if _, ruled := c.rules[at]; !ruled {
						c.collect(key, child, false)
						continue
					}
				}
			}
			c.walk(at, child, childType)
		}
		return
	}
	if list, ok := value.([]interface{}); ok {
		var entryType reflect.Type
		if t != nil && (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
			entryType = t.Elem()
		}
		for _, entry := range list {
			c.walk(path+"[]", entry, entryType)
		}
		return
	}
	c.plain[scalarText(value)] = struct{}{}
}

func yamlFieldType(t reflect.Type, key string) (reflect.Type, bool) {
	for i := 0; i < t.NumField(); i++ {
		if yamlFieldName(t.Field(i)) == key {
			return t.Field(i).Type, true
		}
	}
	return nil, false
}

// collect takes every scalar below value. An entry with a name and a value is
// one variable.
func (c *secretCollector) collect(name string, value interface{}, field bool) {
	if m, ok := asYAMLMapping(value); ok {
		if entryName, _ := m.lookup("name"); m.has("value") && scalarText(entryName) != "" {
			v, _ := m.lookup("value")
			c.collect(scalarText(entryName), v, field)
			return
		}
		for _, key := range unionKeys(m, yamlMapping{}) {
			child, _ := m.lookup(key)
			c.collect(key, child, field)
		}
		return
	}
	if list, ok := value.([]interface{}); ok {
		for _, entry := range list {
			c.collect(name, entry, field)
		}
		return
	}
	if text := scalarText(value); text != "" {
		c.found = append(c.found, secretValue{Name: name, Value: text, Field: field})
		for _, s := range headerCredentials(name, text) {
			s.Field = field
			c.found = append(c.found, s)
		}
	}
}

// Credentials inside a value. A message can quote the token of a header without
// the word before it.
var (
	reCredential   = regexp.MustCompile(`(?i)^(bearer|basic|token|apikey|digest)[ \t]+(\S.*)$`)
	reBearer       = regexp.MustCompile(`(?i)\b(?:bearer|basic)[ \t]+([a-z0-9._~+/=-]+)`)
	reSecretHeader = regexp.MustCompile(`(?i)\b([a-z0-9_-]*(?:auth|authorization|cookie|credentials?|key|password|secret|signature|token|value))(?::[ \t]+["']?|["'][ \t]*:[ \t]*["'])([^\r\n"']+)`)
)

// reCredentialScheme is the word before a credential, which is none itself.
var reCredentialScheme = regexp.MustCompile(`(?i)^(bearer|basic|token|apikey|digest)$`)

// proseLen is the first length at which a word after "bearer" is a token also
// without a digit in it.
const proseLen = 20

// headerCredentials are the credentials that the value called name has as an
// HTTP header, or as text with such headers, each by itself.
func headerCredentials(name, value string) []secretValue {
	var out []secretValue
	add := func(name, text string) {
		// A reference to a variable is no value.
		if text = strings.TrimSpace(text); text != "" && !strings.HasPrefix(text, "$") {
			out = append(out, secretValue{Name: name, Value: text})
		}
	}
	credential := func(name, text string) bool {
		m := reCredential.FindStringSubmatch(strings.TrimSpace(text))
		if m == nil {
			return false
		}
		add(name, m[2])
		if strings.EqualFold(m[1], "basic") {
			if login, err := base64.StdEncoding.DecodeString(m[2]); err == nil && utf8.Valid(login) {
				_, password, _ := strings.Cut(string(login), ":")
				add(name, password)
			}
		}
		return true
	}
	if !strings.Contains(value, "\n") && credential(name, value) {
		return out
	}
	for _, m := range reSecretHeader.FindAllStringSubmatch(value, -1) {
		add(m[1], m[2])
		credential(m[1], m[2])
	}
	for _, m := range reBearer.FindAllStringSubmatch(value, -1) {
		if len(m[1]) >= proseLen || strings.ContainsAny(m[1], "0123456789") {
			credential(name, m[0])
		}
	}
	return out
}

// scalarText is the text of a YAML scalar as the generated Terraform has it.
func scalarText(value interface{}) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return fmt.Sprint(value)
}

// shortSecretLen is the first length at which a value is replaced wherever it
// occurs. A shorter one is replaced only where it stands as a value.
const shortSecretLen = 4

// textMask replaces known secret values in free text. Values registered with
// registerSecret are always among them, also for a nil mask.
type textMask struct {
	mu sync.RWMutex
	// anywhere are the texts replaced wherever they occur.
	anywhere map[string]struct{}
	short    map[shortSecret]struct{}
	keep     map[string]struct{}
	fields   map[string]struct{}
}

type shortSecret struct{ name, value string }

// newTextMask returns a mask for values. A value or a line of one that equals
// an entry of keep is left, unless it belongs to a secret field.
func newTextMask(values []secretValue, keep ...string) *textMask {
	m := &textMask{
		anywhere: map[string]struct{}{},
		short:    map[shortSecret]struct{}{},
		keep:     map[string]struct{}{},
		fields:   map[string]struct{}{},
	}
	m.add(values, keep...)
	return m
}

// add makes the mask know more values. Names in keep apply to these values and
// later ones.
func (m *textMask) add(values []secretValue, keep ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range keep {
		if k != "" {
			m.keep[k] = struct{}{}
		}
	}
	for _, v := range values {
		if v.Field {
			m.fields[v.Value] = struct{}{}
		}
		parts := []string{v.Value}
		if strings.Contains(v.Value, "\n") {
			parts = append(parts, strings.Split(v.Value, "\n")...)
		}
		for _, part := range parts {
			m.addPart(v.Name, strings.TrimSpace(part), v.Field)
		}
	}
}

func (m *textMask) addPart(name, value string, field bool) {
	if value == "" {
		return
	}
	if _, keep := m.keep[value]; keep && !field {
		return
	}
	short := utf8.RuneCountInString(value) < shortSecretLen
	for _, form := range writtenForms(value) {
		if short {
			m.short[shortSecret{name, form}] = struct{}{}
		} else {
			m.anywhere[form] = struct{}{}
		}
	}
}

// writtenForms are the ways a value is written inside other text: as it is, in
// a JSON string, in a JSON document that is itself a JSON string, in a quoted
// Go or HCL string, and in a URL.
func writtenForms(value string) []string {
	forms := []string{value}
	inJSON := []string{jsonStringBody(value, true), jsonStringBody(value, false)}
	forms = append(forms, inJSON...)
	for _, s := range inJSON {
		forms = append(forms, jsonStringBody(s, true), jsonStringBody(s, false))
	}
	quoted := strconv.Quote(value)
	forms = append(forms, quoted[1:len(quoted)-1])
	hcl := strings.NewReplacer("${", "$${", "%{", "%%{").Replace(value)
	forms = append(forms, hcl, jsonStringBody(hcl, true), jsonStringBody(hcl, false))
	query := url.QueryEscape(value)
	forms = append(forms, query, strings.ReplaceAll(query, "+", "%20"), url.PathEscape(value))
	slices.Sort(forms)
	return slices.Compact(forms)
}

// jsonStringBody is s as the inside of a JSON string.
func jsonStringBody(s string, escapeHTML bool) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(escapeHTML)
	if err := enc.Encode(s); err != nil {
		return s
	}
	text := strings.TrimSuffix(b.String(), "\n")
	return text[1 : len(text)-1]
}

type textSpan struct{ start, end int }

// text returns s with every known value replaced by redactedMarker.
//
// All values are looked up in s itself and overlapping finds are replaced as
// one. Replacing them one after the other would leave the end of a value whose
// start belongs to another one.
func (m *textMask) text(s string) string {
	if s == "" {
		return s
	}
	var spans []textSpan
	find := func(value string) {
		for from := 0; ; {
			i := strings.Index(s[from:], value)
			if i < 0 {
				return
			}
			start := from + i
			spans = append(spans, textSpan{start, start + len(value)})
			from = start + 1
		}
	}

	secretRegistry.mu.RLock()
	for _, value := range secretRegistry.sorted {
		find(value)
	}
	secretRegistry.mu.RUnlock()
	if m != nil {
		m.mu.RLock()
		for value := range m.anywhere {
			find(value)
		}
		for secret := range m.short {
			spans = append(spans, secret.find(s)...)
		}
		if len(m.short) > 0 {
			spans = append(spans, m.shortLines(s)...)
		}
		m.mu.RUnlock()
	}
	if len(spans) == 0 {
		return s
	}
	return replaceSpans(s, spans)
}

// shortLines finds the lines of s that are nothing but a short value, as a line
// of a longer value is when that is printed. A line without a letter or digit
// is left: it is a bracket far more often than a secret. The caller holds mu.
func (m *textMask) shortLines(s string) []textSpan {
	var spans []textSpan
	at := 0
	for _, line := range strings.SplitAfter(s, "\n") {
		word := strings.TrimSpace(line)
		if word != "" && len(word) < shortSecretLen*utf8.UTFMax && strings.ContainsFunc(word, isLetterOrDigit) {
			for secret := range m.short {
				if secret.value == word {
					start := at + strings.Index(line, word)
					spans = append(spans, textSpan{start, start + len(word)})
					break
				}
			}
		}
		at += len(line)
	}
	return spans
}

func isLetterOrDigit(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func replaceSpans(s string, spans []textSpan) string {
	// A marker that is already there stays, also when a value is part of it.
	var markers []textSpan
	for from := 0; ; {
		i := strings.Index(s[from:], redactedMarker)
		if i < 0 {
			break
		}
		markers = append(markers, textSpan{from + i, from + i + len(redactedMarker)})
		from += i + len(redactedMarker)
	}
	spans = slices.DeleteFunc(spans, func(sp textSpan) bool {
		return slices.ContainsFunc(markers, func(mk textSpan) bool { return mk.start <= sp.start && sp.end <= mk.end })
	})
	slices.SortFunc(spans, func(a, b textSpan) int { return a.start - b.start })

	var b strings.Builder
	at := 0
	for i := 0; i < len(spans); {
		start, end := spans[i].start, spans[i].end
		for i++; i < len(spans) && spans[i].start <= end; i++ {
			end = max(end, spans[i].end)
		}
		b.WriteString(s[at:start])
		b.WriteString(redactedMarker)
		at = end
	}
	b.WriteString(s[at:])
	return b.String()
}

const quoteChars = "\"'`"

// find returns the places in s where the value stands in quotes or right after
// its name, as in NAME=value and "NAME": "value".
func (v shortSecret) find(s string) []textSpan {
	var spans []textSpan
	for from := 0; ; {
		i := strings.Index(s[from:], v.value)
		if i < 0 {
			return spans
		}
		start := from + i
		end := start + len(v.value)
		if isQuoted(s, start, end) || v.followsName(s, start, end) {
			spans = append(spans, textSpan{start, end})
		}
		from = start + 1
	}
}

func isQuoted(s string, start, end int) bool {
	if start == 0 || !strings.ContainsRune(quoteChars, rune(s[start-1])) {
		return false
	}
	rest := strings.TrimLeft(s[end:], "\\")
	return rest != "" && rest[0] == s[start-1]
}

func (v shortSecret) followsName(s string, start, end int) bool {
	if v.name == "" || end < len(s) && isWordByte(s[end]) {
		return false
	}
	left := strings.TrimRight(s[:start], quoteChars+"\\")
	left = strings.TrimRight(left, " \t")
	sign := strings.TrimRight(left, "=:>")
	if sign == left {
		return false
	}
	left = strings.TrimRight(strings.TrimRight(sign, " \t"), quoteChars+"\\")
	before, found := strings.CutSuffix(left, v.name)
	return found && (before == "" || !isWordByte(before[len(before)-1]) || reEscapedSpace.MatchString(before))
}

// reEscapedSpace is a line break or tab in a JSON string, which ends in a
// letter but separates words.
var reEscapedSpace = regexp.MustCompile("\\\\[nrt]$")

func isWordByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= utf8.RuneSelf
}

var reAddressKey = regexp.MustCompile(`\["((?:[^"\\]|\\.)*)"\]`)

// address returns a resource address as it is, except for a for_each key that
// is the value of a secret field.
func (m *textMask) address(a string) string {
	if m == nil || !strings.Contains(a, "[\"") {
		return a
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return reAddressKey.ReplaceAllStringFunc(a, func(step string) string {
		key, err := strconv.Unquote(step[1 : len(step)-1])
		if err != nil {
			key = step[2 : len(step)-2]
		}
		if _, secret := m.fields[key]; secret {
			return "[\"" + redactedMarker + "\"]"
		}
		return step
	})
}

// envCarryingAttributes are resource attributes that are masked as a whole:
// they hold environment variables, scripts or headers.
var envCarryingAttributes = map[string]bool{
	"container_definitions": true,
	"environment":           true,
	"environment_variable":  true,
	"environment_variables": true,
	"variables":             true,
	"user_data":             true,
	"user_data_base64":      true,
	"custom_header":         true,
	"custom_headers":        true,
}

// value masks the strings at any depth of a decoded JSON value, and whole
// attributes that carry environment variables. Names of attributes stay.
func (m *textMask) value(v interface{}) interface{} {
	switch x := v.(type) {
	case string:
		return m.wholeValue(x)
	case []interface{}:
		out := make([]interface{}, len(x))
		for i := range x {
			out[i] = m.value(x[i])
		}
		return out
	case map[string]interface{}:
		return m.attributes(x)
	}
	return v
}

func (m *textMask) attributes(values map[string]interface{}) map[string]interface{} {
	if values == nil {
		return nil
	}
	out := make(map[string]interface{}, len(values))
	for name, v := range values {
		if envCarryingAttributes[name] && v != nil {
			out[name] = redactedMarker
			continue
		}
		out[name] = m.value(v)
	}
	return out
}

// wholeValue masks a string that is a complete value, so a short secret equal
// to it counts as quoted.
func (m *textMask) wholeValue(s string) string {
	if m.isShortSecret(s) {
		return redactedMarker
	}
	return m.text(s)
}

func (m *textMask) isShortSecret(s string) bool {
	if m == nil || len(s) > shortSecretLen*utf8.UTFMax {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for secret := range m.short {
		if secret.value == s {
			return true
		}
	}
	return false
}

// plan masks the values of a plan from readPlan, in place. Addresses, actions
// and attribute names stay, except for a for_each key that is a secret.
func (m *textMask) plan(p *TerraformPlanVisual) {
	for _, changes := range [][]ResourceChange{p.ResourceChanges, p.ResourceDrift} {
		for i := range changes {
			rc := &changes[i]
			rc.Address = m.address(rc.Address)
			rc.PreviousAddress = m.address(rc.PreviousAddress)
			rc.Change.Before = m.attributes(rc.Change.Before)
			rc.Change.After = m.attributes(rc.Change.After)
			rc.Change.Importing = m.attributes(rc.Change.Importing)
			m.containers(rc.Change.Containers)
		}
	}
}

// runDiagnostic is an error or warning of Terraform without the source snippet
// and its values, which quote the generated configuration.
type runDiagnostic struct {
	Severity string `json:"severity"`
	Summary  string `json:"summary"`
	Detail   string `json:"detail,omitempty"`
	Address  string `json:"address,omitempty"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
}

func (m *textMask) diagnostic(d DiagnosticInfo) runDiagnostic {
	out := runDiagnostic{
		Severity: d.Severity,
		Summary:  m.text(stripAnsiEscapeCodes(d.Summary)),
		Detail:   m.text(stripAnsiEscapeCodes(d.Detail)),
		Address:  m.address(d.Address),
	}
	if d.Range != nil {
		out.File, out.Line = d.Range.Filename, d.Range.Start.Line
	}
	return out
}

func (m *textMask) diagnostics(list []DiagnosticInfo) []runDiagnostic {
	out := make([]runDiagnostic, 0, len(list))
	for _, d := range list {
		out = append(out, m.diagnostic(d))
	}
	return out
}

// definedDetailKeys are the keys of toolError.Details whose text meroku or
// Terraform defines.
var definedDetailKeys = map[string]bool{
	"action": true, "address": true, "changed": true, "code": true, "env": true, "expected": true, "actual": true,
	"field": true, "fields": true, "file": true, "files": true, "id": true, "kind": true, "line": true, "name": true,
	"path": true, "pid": true, "plan_id": true, "region": true, "run_id": true, "severity": true, "stage": true,
	"started_at": true, "surface": true, "total": true,
}

// toolError masks the free text of an error: its message, and every detail
// that is not one of the defined ones. The next step is meroku's own text.
func (m *textMask) toolError(e *toolError) *toolError {
	if e == nil {
		return nil
	}
	out := *e
	out.Message = m.text(stripAnsiEscapeCodes(e.Message))
	out.Details = nil
	if len(e.Details) > 0 {
		var plain map[string]interface{}
		data, err := json.Marshal(e.Details)
		if err == nil {
			err = json.Unmarshal(data, &plain)
		}
		if err != nil {
			// Details that are not JSON could not be shown anyway.
			return &out
		}
		out.Details = m.details(plain).(map[string]interface{})
	}
	return &out
}

func (m *textMask) details(v interface{}) interface{} {
	switch x := v.(type) {
	case string:
		return m.text(stripAnsiEscapeCodes(x))
	case []interface{}:
		for i := range x {
			x[i] = m.details(x[i])
		}
	case map[string]interface{}:
		for key, child := range x {
			switch {
			case key == "address":
				if address, ok := child.(string); ok {
					x[key] = m.address(address)
				}
			case !definedDetailKeys[key]:
				x[key] = m.details(child)
			}
		}
	}
	return v
}

// maxLogLine is the longest line maskingWriter keeps in memory.
const maxLogLine = 1 << 20

// maskingWriter passes text on in whole, masked lines, so a value that arrives
// in two writes is still recognised.
type maskingWriter struct {
	mask *textMask
	to   io.Writer
	mu   sync.Mutex
	buf  []byte
	// tooLong is set while the rest of an overlong line is dropped.
	tooLong bool
}

func (w *maskingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		end := slices.Index(p, '\n')
		piece := p
		if end >= 0 {
			piece = p[:end]
		}
		if len(w.buf)+len(piece) > maxLogLine {
			w.buf, w.tooLong = nil, true
		}
		if !w.tooLong {
			w.buf = append(w.buf, piece...)
		}
		if end < 0 {
			break
		}
		p = p[end+1:]
		if err := w.emit(); err != nil {
			return n, err
		}
	}
	return n, nil
}

func (w *maskingWriter) emit() error {
	line := w.mask.text(stripAnsiEscapeCodes(string(w.buf)))
	if w.tooLong {
		line = "(a line of more than 1 MB was left out)"
	}
	w.buf, w.tooLong = w.buf[:0], false
	_, err := w.to.Write([]byte(line + "\n"))
	return err
}

// flush passes on a last line that has no line ending.
func (w *maskingWriter) flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) == 0 && !w.tooLong {
		return nil
	}
	return w.emit()
}
