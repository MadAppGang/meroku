package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// maskedEnvFile has a marker, sNsecret, in every place that must not be shown.
const maskedEnvFile = `project: acme
env: dev
schema_version: %d
workload:
  slack_webhook: https://example.com/s1secret # the s2secret channel: s3secret
  backend_env_variables:
    PLAIN: s4secret
    QUOTED: "s5secret \"x\""
    BLOCK: |
      s6secret
        s7secret # not a comment

      s8secret
    FOLDED: >-
      s9secret
      s10secret
    # OLD_KEY: s11secret
    LAST: s12secret
  # Used to be s4secret here.
services:
  - name: api
    env_vars: {A: s13secret, B: [s14secret]}
    env_variables:
      - name: C
        value: s15secret
#   - name: old
#     env_vars:
#       KEY: |
#         s16secret
compute:
  pools:
    - name: main
      user_data_extra: |
        echo s17secret
unknown_block:
  anything: s18secret
`

func maskedFixture(t *testing.T, convert func(string) string) (string, *textMask) {
	t.Helper()
	text := convert(fmt.Sprintf(maskedEnvFile, CurrentSchemaVersion))
	secrets, keep, err := envFileSecrets([]byte(text), "dev")
	if err != nil {
		t.Fatal(err)
	}
	return text, newTextMask(secrets, keep...)
}

func TestMaskedFileShowsNoSecret(t *testing.T) {
	for form, convert := range map[string]func(string) string{
		"LF":              func(s string) string { return s },
		"CRLF":            func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") },
		"byte order mark": func(s string) string { return byteOrderMark + s },
	} {
		text, mask := maskedFixture(t, convert)
		masked, err := maskEnvText([]byte(text), mask)
		if err != nil {
			t.Fatalf("%s: %v", form, err)
		}
		shown := strings.Join(masked.lines, "\n")
		if strings.Contains(shown, "secret") {
			t.Errorf("%s: a secret is left:\n%s", form, shown)
		}
		if len(masked.lines) != len(masked.original) {
			t.Errorf("%s: %d lines became %d", form, len(masked.original), len(masked.lines))
		}
		for _, visible := range []string{"project: acme", "PLAIN: " + redactedMarker, "- name: api", "unknown_block:"} {
			if !strings.Contains(shown, visible) {
				t.Errorf("%s: %q is not shown:\n%s", form, visible, shown)
			}
		}

		diff, err := maskedDiff([]byte(strings.ReplaceAll(text, "acme", "other")), []byte(text), mask)
		if err != nil || strings.Contains(diff, "secret") || !strings.Contains(diff, "+") {
			t.Errorf("%s: %v, diff:\n%s", form, err, diff)
		}
	}
}

func TestTextMaskFindsEveryWrittenForm(t *testing.T) {
	const value = "p<ss \"w\" ${x}&y/z"
	mask := newTextMask([]secretValue{{Name: "KEY", Value: value}, {Name: "MODE", Value: "on"}, {Name: "PEM", Value: "first line\r\nsecond line\n"},
		{Name: "REGION", Value: "eu-west-1"}}, "eu-west-1")
	inJSON, _ := json.Marshal(value)
	twice, _ := json.Marshal(string(inJSON))
	for name, text := range map[string]string{
		"plain": value, "JSON": string(inJSON), "JSON in JSON": string(twice), "Go": strconv.Quote(value),
		"HCL": strings.ReplaceAll(value, "${", "$${"), "query": url.QueryEscape(value), "path": url.PathEscape(value),
	} {
		if got := mask.text("a " + text + " z"); strings.Contains(got, "ss") || !strings.HasPrefix(got, "a ") || !strings.HasSuffix(got, " z") {
			t.Errorf("%s: %q", name, got)
		}
	}
	for text, want := range map[string]string{
		"it says second line.": "it says " + redactedMarker + ".",
		"MODE=on":              "MODE=" + redactedMarker,
		`"MODE": "on"`:         `"MODE": "` + redactedMarker + `"`,
		"based on this":        "based on this",
		"in eu-west-1":         "in eu-west-1",
	} {
		if got := mask.text(text); got != want {
			t.Errorf("%q became %q, want %q", text, got, want)
		}
	}
}

func TestPlanAndErrorsAreMasked(t *testing.T) {
	_, mask := maskedFixture(t, func(s string) string { return s })
	plan := TerraformPlanVisual{ResourceChanges: []ResourceChange{{Address: `module.api["one"]`}}}
	plan.ResourceChanges[0].Change.Before = map[string]interface{}{"note": "was s4secret", "container_definitions": "new-value"}
	plan.ResourceChanges[0].Change.After = map[string]interface{}{"list": []interface{}{"s5secret \"x\""}, "name": "api"}
	mask.plan(&plan)
	text, _ := json.Marshal(plan)
	if strings.Contains(string(text), "secret") || strings.Contains(string(text), "new-value") ||
		plan.ResourceChanges[0].Address != `module.api["one"]` || plan.ResourceChanges[0].Change.After["name"] != "api" {
		t.Errorf("plan: %s", text)
	}

	masked := mask.toolError(&toolError{Code: "x", Message: "value s4secret", Details: map[string]interface{}{
		"output": []string{"s12secret"}, "path": "workload.cpu"}})
	text, _ = json.Marshal(masked)
	if strings.Contains(string(text), "secret") || masked.Details["path"] != "workload.cpu" {
		t.Errorf("error: %s", text)
	}
}

func TestMaskingWriterSeesValuesAcrossWrites(t *testing.T) {
	var out bytes.Buffer
	w := &maskingWriter{mask: newTextMask([]secretValue{{Name: "K", Value: "s1secret"}}), to: &out}
	for _, part := range []string{"a s1se", "cret b\r\ns1", "secret"} {
		if n, err := w.Write([]byte(part)); n != len(part) || err != nil {
			t.Fatal(n, err)
		}
	}
	if err := w.flush(); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Contains(got, "secret") || strings.Count(got, redactedMarker) != 2 || !strings.HasPrefix(got, "a ") {
		t.Errorf("wrote %q", got)
	}
}
