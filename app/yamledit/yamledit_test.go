package yamledit

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const sample = `# About the file.
project: acme # the project

# The network.
network:
  cidr: "10.1.0.0/16"   # fixed
  zones: [a, b]

services:
  # The public API.
  - name: api # one
    cpu: 256
    env:
      MODE: fast # how
      # Below MODE.
  # The worker.
  - name: worker
    cpu: 512
notes: |
  # not a comment
  text
`

func byName(_ Path, entry map[string]interface{}) (string, bool) {
	name, ok := entry["name"].(string)
	return name, ok
}

func sampleOrder(parent Path) []string {
	if len(parent) == 0 {
		return []string{"project", "region", "network", "services", "notes"}
	}
	return nil
}

func service(i int, keys ...string) Path {
	p := Keys("services").Append(Index(i))
	for _, k := range keys {
		p = p.Append(Key(k))
	}
	return p
}

func texts(comments []LostComment) []string {
	var out []string
	for _, c := range comments {
		out = append(out, fmt.Sprintf("%d %s", c.Line, c.Text))
	}
	return out
}

func TestApplyChangesOnlyItsPlace(t *testing.T) {
	for _, tc := range []struct {
		name     string
		edits    []Edit
		old, new string // the one part of sample that changes
		lost     []string
	}{
		{"scalar", []Edit{{Op: Set, Path: service(0, "cpu"), Value: 1024}}, "cpu: 256", "cpu: 1024", nil},
		{"quotes stay", []Edit{{Op: Set, Path: Keys("network", "cidr"), Value: "10.2.0.0/16"}},
			`"10.1.0.0/16"   # fixed`, `"10.2.0.0/16"   # fixed`, nil},
		{"text that looks like another type", []Edit{{Op: Set, Path: Keys("project"), Value: "yes"}},
			"project: acme", `project: "yes"`, nil},
		{"flow list", []Edit{{Op: Insert, Path: Keys("network", "zones").Append(Index(1)), Value: "x"}},
			"[a, b]", `[a, "x", b]`, nil},
		{"new key in its order", []Edit{{Op: Set, Path: Keys("region"), Value: "eu-west-1"}},
			"# the project\n", "# the project\nregion: eu-west-1\n", nil},
		{"entry with its comments", []Edit{{Op: Remove, Path: service(0)}},
			"  - name: api # one\n    cpu: 256\n    env:\n      MODE: fast # how\n      # Below MODE.\n", "",
			[]string{"11 # one", "14 # how", "15 # Below MODE."}},
		{"last key of a map", []Edit{{Op: Remove, Path: service(0, "env", "MODE")}},
			"env:\n      MODE: fast # how\n", "env: {}\n", []string{"14 # how"}},
		{"new entry", []Edit{{Op: Insert, Path: service(2), Value: map[string]interface{}{"name": "cron"}}},
			"    cpu: 512\n", "    cpu: 512\n  - name: cron\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strings.Count(sample, tc.old) != 1 {
				t.Fatalf("%q is not once in the sample", tc.old)
			}
			for form, convert := range map[string]func(string) string{
				"LF":                   func(s string) string { return s },
				"CRLF":                 func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") },
				"byte order mark":      func(s string) string { return "\xef\xbb\xbf" + s },
				"no line break at end": func(s string) string { return strings.TrimSuffix(s, "\n") },
			} {
				out, lost, err := Apply([]byte(convert(sample)), tc.edits, sampleOrder)
				if err != nil {
					t.Fatalf("%s: %v", form, err)
				}
				if want := convert(strings.Replace(sample, tc.old, tc.new, 1)); string(out) != want {
					t.Errorf("%s: got\n%q\nwant\n%q", form, out, want)
				}
				if got := texts(lost); !reflect.DeepEqual(got, tc.lost) {
					t.Errorf("%s: lost comments %q, want %q", form, got, tc.lost)
				}
			}
		})
	}
}

func TestCommentsAboveARemovedEntryStayAndAreNamed(t *testing.T) {
	left, err := CommentsLeft([]byte(sample), []Edit{{Op: Remove, Path: service(1)}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := texts(left), []string{"16 # The worker."}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestMoveTakesTheCommentsAlong(t *testing.T) {
	out, lost, err := Apply([]byte(sample), []Edit{{Op: Move, From: service(1), Path: service(0)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	api, worker := strings.Index(string(out), "name: api"), strings.Index(string(out), "  # The worker.\n  - name: worker")
	if worker < 0 || api < worker || len(lost) != 0 {
		t.Errorf("lost %q, text\n%s", texts(lost), out)
	}
}

func TestSharedTextIsNotEdited(t *testing.T) {
	const doc = "base: &base\n  cpu: 256\none: *base\ntwo:\n  <<: *base\n  memory: 512\nfree: 1\n"
	for name, edit := range map[string]Edit{
		"anchor":               {Op: Set, Path: Keys("base", "cpu"), Value: 1},
		"alias":                {Op: Set, Path: Keys("one"), Value: 1},
		"key from a merge":     {Op: Set, Path: Keys("two", "cpu"), Value: 1},
		"map that has a merge": {Op: Set, Path: Keys("two"), Value: 1},
	} {
		out, _, err := Apply([]byte(doc), []Edit{edit}, nil)
		var unsupported *UnsupportedError
		if !errors.As(err, &unsupported) || out != nil {
			t.Errorf("%s: err = %v, text %q; want an UnsupportedError and no text", name, err, out)
		}
	}
	out, _, err := Apply([]byte(doc), []Edit{{Op: Set, Path: Keys("free"), Value: 2}}, nil)
	if want := strings.Replace(doc, "free: 1", "free: 2", 1); err != nil || string(out) != want {
		t.Errorf("an edit beside the anchor: %v\n%s", err, out)
	}
}

func TestDocumentsWithDoubtfulDataAreRefused(t *testing.T) {
	for name, doc := range map[string]string{
		"duplicate key": "a: 1\na: 2\n",
		"two documents": "a: 1\n---\na: 2\n",
		"list as root":  "- a\n",
		"broken":        "a: [1\n",
	} {
		_, _, err := Apply([]byte(doc), []Edit{{Op: Set, Path: Keys("a"), Value: 3}}, nil)
		var ambiguous *AmbiguousError
		if !errors.As(err, &ambiguous) {
			t.Errorf("%s: err = %v, want an AmbiguousError", name, err)
		}
	}
	twins := "services:\n  - name: api\n    cpu: 1\n  - name: api\n    cpu: 2\n"
	want := map[string]interface{}{"services": []interface{}{
		map[string]interface{}{"name": "api", "cpu": 1}, map[string]interface{}{"name": "api", "cpu": 3}}}
	_, _, err := ApplyMap([]byte(twins), nil, want, nil, byName)
	var ambiguous *AmbiguousError
	if !errors.As(err, &ambiguous) {
		t.Errorf("entries with one name: err = %v, want an AmbiguousError", err)
	}
}

// randomDocument writes a commented document with its lines ended by eol.
func randomDocument(r *rand.Rand, eol string) string {
	scalars := []string{"1", "true", "text", "'it''s'", `"a # b"`, "0755", "yes", "2026-12-29", "", "1.50", "[x, 2]", "{k: v}", "[]", "{}"}
	var b strings.Builder
	comment := func(indent string) {
		if r.Intn(3) == 0 {
			b.WriteString(indent + "# note " + fmt.Sprint(r.Intn(1000)) + eol)
		}
	}
	end := func() {
		if r.Intn(4) == 0 {
			b.WriteString(" # end " + fmt.Sprint(r.Intn(1000)))
		}
		b.WriteString(eol)
	}
	for i := 0; i < 2+r.Intn(4); i++ {
		comment("")
		key := fmt.Sprintf("key%d:", i)
		switch r.Intn(5) {
		case 0:
			b.WriteString(key)
			end()
			for j := 0; j < 1+r.Intn(3); j++ {
				comment("  ")
				b.WriteString(fmt.Sprintf("  sub%d: %s", j, scalars[r.Intn(len(scalars))]))
				end()
			}
		case 1:
			b.WriteString(key)
			end()
			for j := 0; j < 1+r.Intn(3); j++ {
				comment("  ")
				b.WriteString(fmt.Sprintf("  - name: n%d", j))
				end()
				b.WriteString("    size: " + scalars[r.Intn(len(scalars))])
				end()
			}
		case 2:
			b.WriteString(key + " |" + eol + "  # text" + eol + eol + "  more" + eol)
		default:
			b.WriteString(key + " " + scalars[r.Intn(len(scalars))])
			end()
		}
		if r.Intn(4) == 0 {
			b.WriteString(eol)
		}
	}
	return b.String()
}

// mutate edits data at random and returns the result.
func mutate(r *rand.Rand, v interface{}) interface{} {
	fresh := []interface{}{7, "new", "two\nlines\n", "# hash", false, nil, 2.5, "no", []interface{}{"p", 1}, map[string]interface{}{"q": "r"}}
	switch x := v.(type) {
	case map[string]interface{}:
		for _, k := range sortedStrings(x) {
			switch r.Intn(6) {
			case 0:
				delete(x, k)
			case 1, 2:
				x[k] = mutate(r, x[k])
			}
		}
		if r.Intn(3) == 0 {
			x["added"] = fresh[r.Intn(len(fresh))]
		}
		return x
	case anyMap:
		for _, k := range sortedKeys(x) {
			if r.Intn(3) == 0 {
				x[k] = mutate(r, x[k])
			}
		}
		return x
	case []interface{}:
		r.Shuffle(len(x), func(i, j int) { x[i], x[j] = x[j], x[i] })
		if len(x) > 0 && r.Intn(3) == 0 {
			x = x[1:]
		}
		if r.Intn(3) == 0 {
			x = append(x, map[string]interface{}{"name": "added"})
		}
		return x
	}
	return fresh[r.Intn(len(fresh))]
}

func sortedStrings(m map[string]interface{}) []string {
	plain := anyMap{}
	for k := range m {
		plain[k] = nil
	}
	var out []string
	for _, k := range sortedKeys(plain) {
		out = append(out, k.(string))
	}
	return out
}

func TestRandomChangesReadBackAndLoseNoCommentSilently(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	const rounds = 1500
	refused := 0
	for i := 0; i < rounds; i++ {
		eol := "\n"
		if r.Intn(4) == 0 {
			eol = "\r\n"
		}
		src := randomDocument(r, eol)
		if r.Intn(5) == 0 {
			src = strings.TrimSuffix(src, eol)
		}
		data, err := Decode([]byte(src))
		if err != nil {
			t.Fatalf("round %d: %v\n%s", i, err, src)
		}
		same, _, err := ApplyMap([]byte(src), nil, data, nil, byName)
		if err != nil || string(same) != src {
			t.Fatalf("round %d: the same data changed the text: %v\n%s\n---\n%s", i, err, src, same)
		}
		want := mutate(r, data).(map[string]interface{})
		out, lost, err := ApplyMap([]byte(src), nil, want, nil, byName)
		var unsupported *UnsupportedError
		if errors.As(err, &unsupported) {
			refused++
			continue
		}
		if err != nil {
			t.Fatalf("round %d: %v\n%s", i, err, src)
		}
		if err := Verify(out, want); err != nil {
			t.Fatalf("round %d: %v\n%s\n---\n%s", i, err, src, out)
		}
		if a, b := commentCount(t, []byte(src)), commentCount(t, out); a != b+len(lost) {
			t.Fatalf("round %d: %d comments became %d with %d reported lost\n%s\n---\n%s", i, a, b, len(lost), src, out)
		}
		if eol == "\r\n" && bytes.Count(out, []byte("\n")) != bytes.Count(out, []byte("\r\n")) {
			t.Fatalf("round %d: mixed line endings\n%q", i, out)
		}
	}
	if refused > rounds/20 {
		t.Errorf("%d of %d changes were refused", refused, rounds)
	}
}

func commentCount(t *testing.T, text []byte) int {
	t.Helper()
	d, err := load(text)
	if err != nil {
		t.Fatal(err)
	}
	return len(d.comments)
}

func TestWriteFileReplacesOnlyTheTextItWasMadeFrom(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dev.yaml")
	if err := os.WriteFile(path, []byte("a: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.yaml")
	if err := os.Symlink("dev.yaml", link); err != nil {
		t.Skip("no symlinks here")
	}
	if err := WriteFile(link, DigestOf([]byte("a: 1\n")), []byte("a: 2\n")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was replaced: %v %v", info, err)
	}
	var changed *ChangedError
	if err := WriteFile(path, DigestOf([]byte("a: 1\n")), []byte("a: 3\n")); !errors.As(err, &changed) {
		t.Errorf("err = %v, want a ChangedError", err)
	}
	data, _ := os.ReadFile(path)
	if info, err = os.Stat(path); err != nil || info.Mode().Perm() != 0o600 || string(data) != "a: 2\n" {
		t.Errorf("mode %v, text %q, %v", info.Mode(), data, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("temporary files were left: %v", entries)
	}
}
