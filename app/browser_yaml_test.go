package main

import (
	"errors"
	"strings"
	"testing"

	"madappgang.com/meroku/yamledit"
)

// The visual editor posts the whole file as js-yaml writes it. Each pair is a
// scalar in the file and what js-yaml 4 writes for it.
var browserSpellings = []struct{ file, posted string }{
	{"yes", "'yes'"},
	{"off", "'off'"},
	{"0755", "755"},
	{"0o755", "493"},
	{"0x1F", "31"},
	{"1_000", "1000"},
	{"012345678901", "12345678901"},
	{"1.50", "1.5"},
	{"1e3", "1000"},
	{"2026-12-29", "2026-12-29T00:00:00.000Z"},
	{"2026-12-29", "{}"},
	{"~", "null"},
	{"", "null"},
	{"TRUE", "true"},
	{`"a # b"`, "'a # b'"},
	{"'it''s'", "it's"},
	{"12:30:45", "'12:30:45'"},
	{"[a, 0755]", "\n    - a\n    - 755"},
	{"{b: 1, a: yes}", "\n    b: 1\n    a: 'yes'"},
	{"|\n    two\n    lines", "|\n    two\n    lines"},
	{">-\n    one\n    line", "one line"},
}

func applyBrowser(t *testing.T, file, posted string) yamlChange {
	t.Helper()
	change, err := envFile{Path: "dev.yaml", Data: []byte(file)}.applyBrowserSave([]byte(posted))
	if err != nil {
		t.Fatalf("%v\nfile:\n%s\nposted:\n%s", err, file, posted)
	}
	return change
}

func TestBrowserSaveWithoutAnEditKeepsEveryByte(t *testing.T) {
	for _, s := range browserSpellings {
		file := "# top\nworkload:   # spaces\n  value: " + s.file + "\n  # below\n\nenv: dev\n"
		posted := "workload:\n  value: " + s.posted + "\nenv: dev\n"
		if change := applyBrowser(t, file, posted); string(change.Data) != file {
			t.Errorf("%q posted as %q wrote\n%s", s.file, s.posted, change.Data)
		}
	}
}

func TestBrowserSaveWritesOnlyWhatWasEdited(t *testing.T) {
	for _, s := range browserSpellings {
		file := "# top\nworkload:   # spaces\n  value: " + s.file + "\n  cpu: 256 # size\n\nenv: dev\n"
		posted := "workload:\n  value: " + s.posted + "\n  cpu: 512\nenv: dev\n"
		change := applyBrowser(t, file, posted)
		if want := strings.Replace(file, "256", "512", 1); string(change.Data) != want || len(change.Lost) != 0 {
			t.Errorf("%q posted as %q wrote\n%s", s.file, s.posted, change.Data)
		}
	}
	// A value that was edited gets the type the browser gave it.
	for posted, want := range map[string]string{"'no'": `"no"`, "'0755'": `"0755"`, "8": "8", "true": "true"} {
		if change := applyBrowser(t, "mode: old # how\n", "mode: "+posted+"\n"); string(change.Data) != "mode: "+want+" # how\n" {
			t.Errorf("mode set to %s wrote %q", posted, change.Data)
		}
	}
}

func TestBrowserSaveKeepsTheCommentsOfARenamedEntry(t *testing.T) {
	const file = "services:\n  # Public.\n  - name: api # one\n    cpu: 256 # small\n  - name: worker # two\n"
	change := applyBrowser(t, file, "services:\n  - name: web\n    cpu: 256\n  - name: worker\n")
	if want := strings.Replace(file, "name: api", "name: web", 1); string(change.Data) != want {
		t.Errorf("got\n%s", change.Data)
	}
	change = applyBrowser(t, file, "services:\n  - name: worker\n")
	if want := "services:\n  # Public.\n  - name: worker # two\n"; string(change.Data) != want || len(change.Lost) != 2 {
		t.Errorf("lost %v, got\n%s", change.Lost, change.Data)
	}
}

func TestBrowserSaveRefusesWhatItCannotKeep(t *testing.T) {
	const anchored = "a: &x\n  k: 1\nb: *x\n"
	_, err := envFile{Data: []byte(anchored)}.applyBrowserSave([]byte("a:\n  k: 2\nb:\n  k: 1\n"))
	var unsupported *yamledit.UnsupportedError
	if !errors.As(err, &unsupported) {
		t.Errorf("an edit below an anchor: %v", err)
	}
	for _, posted := range []string{"", "[]", "a: 1\na: 2\n", "a: [", "text"} {
		if _, err := (envFile{Data: []byte("a: 1\n")}).applyBrowserSave([]byte(posted)); err == nil {
			t.Errorf("%q was accepted", posted)
		}
	}
}
