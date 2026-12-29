package main

import "testing"

func TestEnvTemplateIsParsedOnceForTheSameText(t *testing.T) {
	render := func(source string) string {
		t.Helper()
		tmpl, err := parseEnvTemplate(source)
		if err != nil {
			t.Fatal(err)
		}
		out, err := tmpl.Exec(map[string]interface{}{"name": "acme"})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const first, second = "first {{name}}", "second {{name}}"
	one, err := parseEnvTemplate(first)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := parseEnvTemplate(first); err != nil || again != one {
		t.Errorf("the same text was parsed again (%v)", err)
	}
	if got := render(second); got != "second acme" {
		t.Errorf("after the text changed: %q", got)
	}
	if _, err := parseEnvTemplate("{{#if name}}"); err == nil {
		t.Error("a broken template is accepted")
	}
	if got := render(second); got != "second acme" {
		t.Errorf("after a broken template: %q", got)
	}
	if got := render(first); got != "first acme" {
		t.Errorf("back at the first text: %q", got)
	}
}
