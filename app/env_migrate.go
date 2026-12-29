package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"

	"gopkg.in/yaml.v2"

	"madappgang.com/meroku/yamledit"
)

// migrateEnvFile brings the env YAML at path to the current schema version on
// disk and returns its new text. Progress goes to out: the backup, and before
// the file is touched, every comment the migration drops.
//
// A file whose formatting the editor cannot keep is written whole, after saying
// so. A file whose data is in doubt is refused and stays as it is, because
// writing it whole would drop a duplicate key or a second document.
func migrateEnvFile(path string, out io.Writer) (data []byte, err error) {
	first, err := readEnvFileAt(path)
	if err != nil {
		return nil, err
	}
	err = withEnvYAMLLock(first.Root, func() error {
		// Another meroku process may have migrated the file while this one
		// waited for the lock.
		f, err := readEnvFileAt(path)
		if err != nil {
			return err
		}
		migrated, err := f.migrate(out)
		var ambiguous *yamledit.AmbiguousError
		var unsupported *yamledit.UnsupportedError
		switch {
		case errors.As(err, &ambiguous):
			return fmt.Errorf("%s needs a migration to schema v%d, but its content is ambiguous: %w. The file was not changed. Correct it and run meroku again",
				path, CurrentSchemaVersion, err)
		case errors.As(err, &unsupported):
			text, marshalErr := yaml.Marshal(migrated.Want)
			if marshalErr != nil {
				return fmt.Errorf("error marshaling migrated data: %w", marshalErr)
			}
			migrated.Change = yamlChange{From: f, Data: text}
		case err != nil:
			return err
		}

		data = migrated.Change.Data
		if !migrated.Change.changed() {
			return nil
		}
		_, err = migrated.Change.write(envWriteOptions{
			Backup: true,
			Locked: true,
			Announce: func(backup string) {
				fmt.Fprintf(out, "  ✓ Backup created: %s\n", backup)
				if unsupported != nil {
					fmt.Fprintf(out, "  ⚠️  %s cannot be edited in place (%v).\n", path, unsupported)
					fmt.Fprintln(out, "     The migrated file loses its comments, key order and formatting. The backup keeps them.")
				}
				printLostComments(out, f.commentNotes(migrated.Change.Lost))
			},
		})
		if err != nil {
			return fmt.Errorf("error writing migrated file: %w", err)
		}
		return nil
	})
	return data, err
}

func printLostComments(out io.Writer, lost []commentNote) {
	if len(lost) == 0 {
		return
	}
	fmt.Fprintf(out, "  ⚠️  %d comment(s) go with the settings this migration removes or rewrites. The backup keeps them:\n", len(lost))
	for _, c := range lost {
		fmt.Fprintf(out, "     line %d: %s\n", c.Line, c.Text)
	}
}

// envMigration is an env YAML brought to the current schema version, not
// written yet.
type envMigration struct {
	Change yamlChange
	Notes  []migrationNote
	// Want is the migrated data. It is also set when migrate returns a
	// *yamledit.UnsupportedError.
	Want map[string]interface{}
}

// migrate computes the text of the file at the current schema version, with
// comments, key order and untouched bytes kept. A current file comes back
// unchanged. What the migrations print goes to out and can contain values.
func (f envFile) migrate(out io.Writer) (envMigration, error) {
	before, err := f.decode()
	if err != nil {
		return envMigration{}, err
	}
	version := detectSchemaVersion(before)
	if version >= CurrentSchemaVersion {
		return envMigration{Change: yamlChange{From: f, Data: f.Data}, Want: before}, nil
	}
	after, _ := copyYAMLValue(before).(map[string]interface{})
	notes, err := applyMigrationsNoted(after, version, out)
	if err != nil {
		return envMigration{}, fmt.Errorf("migration failed: %w", err)
	}
	m := envMigration{Notes: notes, Want: after}
	moves := movesOfMigration(version, before, after)
	prepared, err := f.prepareMoves(moves)
	if err != nil {
		return m, err
	}
	change, err := prepared.applyMovesAndMap(moves, after, identityDuringMoves(moves, after))
	if err != nil {
		return m, err
	}
	change.From = f
	for i := range change.Lost {
		change.Lost[i].Line = lineBeforeInsertion(f.Data, prepared.Data, change.Lost[i].Line)
	}
	m.Change = change
	return m, nil
}

// sesFirstDomain is where the single domain of an old ses block goes.
var sesFirstDomain = yamledit.Keys("ses", "domains").Append(yamledit.Index(0), yamledit.Key("domain"))

// prepareMoves returns the file with an empty place for the one move whose
// target is inside a list entry that does not exist yet. The editor moves only
// into entries that are there.
func (f envFile) prepareMoves(moves []yamledit.Edit) (envFile, error) {
	for _, m := range moves {
		if m.Path.String() != sesFirstDomain.String() {
			continue
		}
		change, err := f.applyEdits([]yamledit.Edit{{
			Op:    yamledit.Set,
			Path:  yamledit.Keys("ses", "domains"),
			Value: []interface{}{map[string]interface{}{"domain": nil}},
		}})
		if err != nil {
			return f, err
		}
		return change.file(), nil
	}
	return f, nil
}

// identityDuringMoves is envEntryIdentity for a file in which the moves were
// made. The old cloudfront block has no name, so as the only distribution it
// stands for the one that gets a name.
func identityDuringMoves(moves []yamledit.Edit, after map[string]interface{}) yamledit.Identity {
	for _, m := range moves {
		if m.From.String() != "cloudfront" {
			continue
		}
		distributions := yamlMapping{stringKeyed: after}.list("cloudfront_distributions")
		moved, _ := asYAMLMapping(distributions[0])
		name, _ := moved.lookup("name")
		return func(list yamledit.Path, entry map[string]interface{}) (string, bool) {
			if _, named := entry["name"]; !named && list.String() == "cloudfront_distributions" {
				return identityText(name)
			}
			return envEntryIdentity(list, entry)
		}
	}
	return envEntryIdentity
}

// lineBeforeInsertion returns the line of original that is at line of edited,
// where edited is original with one block of lines inserted.
func lineBeforeInsertion(original, edited []byte, line int) int {
	added := bytes.Count(edited, []byte("\n")) - bytes.Count(original, []byte("\n"))
	if added <= 0 || line == 0 {
		return line
	}
	old, updated := bytes.Split(original, []byte("\n")), bytes.Split(edited, []byte("\n"))
	same := 0
	for same < len(old) && bytes.Equal(old[same], updated[same]) {
		same++
	}
	if line <= same {
		return line
	}
	return line - added
}

// migrationMoves lists the blocks a migration puts in another place. A
// migration changes a map, which cannot say that a value came from another key;
// with the move the editor takes the block over together with its comments.
// Each function compares the data before and after the whole migration.
var migrationMoves = map[int]func(before, after yamlMapping) []yamledit.Edit{
	9:  movesOfV9,
	15: movesOfV15,
	17: movesOfV17,
	18: movesOfV18,
	24: movesOfV24,
	33: movesOfV33,
}

func movesOfMigration(version int, before, after map[string]interface{}) []yamledit.Edit {
	var moves []yamledit.Edit
	for _, m := range AllMigrations {
		if find := migrationMoves[m.Version]; find != nil && m.Version > version {
			moves = append(moves, find(yamlMapping{stringKeyed: before}, yamlMapping{stringKeyed: after})...)
		}
	}
	return moves
}

func moveEdit(from, to yamledit.Path) yamledit.Edit {
	return yamledit.Edit{Op: yamledit.Move, From: from, Path: to}
}

// movedKey reports that key left the map and that other arrived in it.
func movedKey(before, after yamlMapping, key, other string) bool {
	return before.has(key) && !after.has(key) && !before.has(other) && after.has(other)
}

// movesOfV9: amplify_apps[].custom_domain becomes subdomain_prefix.
func movesOfV9(before, after yamlMapping) []yamledit.Edit {
	var moves []yamledit.Edit
	old, updated := before.list("amplify_apps"), after.list("amplify_apps")
	for i := 0; i < len(old) && i < len(updated); i++ {
		a, okA := asYAMLMapping(old[i])
		b, okB := asYAMLMapping(updated[i])
		if okA && okB && movedKey(a, b, "custom_domain", "subdomain_prefix") {
			app := yamledit.Keys("amplify_apps").Append(yamledit.Index(i))
			moves = append(moves, moveEdit(app.Append(yamledit.Key("custom_domain")), app.Append(yamledit.Key("subdomain_prefix"))))
		}
	}
	return moves
}

// movesOfV15: an enabled cloudfront block becomes the first distribution.
func movesOfV15(before, after yamlMapping) []yamledit.Edit {
	if !movedKey(before, after, "cloudfront", "cloudfront_distributions") || len(after.list("cloudfront_distributions")) != 1 {
		return nil
	}
	return []yamledit.Edit{moveEdit(yamledit.Keys("cloudfront"), yamledit.Keys("cloudfront_distributions").Append(yamledit.Index(0)))}
}

// movesOfV17: ses.domain_name becomes the domain of the first ses.domains entry.
func movesOfV17(before, after yamlMapping) []yamledit.Edit {
	a, okA := before.mapping("ses")
	b, okB := after.mapping("ses")
	if !okA || !okB || !movedKey(a, b, "domain_name", "domains") {
		return nil
	}
	return []yamledit.Edit{moveEdit(yamledit.Keys("ses", "domain_name"), sesFirstDomain)}
}

// movesOfV18: the test_emails of the only domain that has some become
// ses.test_emails. Lists of several domains are merged, which no move can do.
func movesOfV18(before, after yamlMapping) []yamledit.Edit {
	a, okA := before.mapping("ses")
	b, okB := after.mapping("ses")
	if !okA || !okB || a.has("test_emails") || !b.has("test_emails") {
		return nil
	}
	var from []yamledit.Path
	for i, raw := range a.list("domains") {
		if d, ok := asYAMLMapping(raw); ok && len(d.list("test_emails")) > 0 {
			from = append(from, yamledit.Keys("ses", "domains").Append(yamledit.Index(i), yamledit.Key("test_emails")))
		}
	}
	if len(from) != 1 {
		return nil
	}
	return []yamledit.Edit{moveEdit(from[0], yamledit.Keys("ses", "test_emails"))}
}

// movesOfV24: cognito.dashboard_callback_ur_ls gets its right name, unless the
// right name already holds a list.
func movesOfV24(before, after yamlMapping) []yamledit.Edit {
	a, okA := before.mapping("cognito")
	b, okB := after.mapping("cognito")
	if !okA || !okB || !a.has(legacyDashboardCallbackURLsKey) || b.has(legacyDashboardCallbackURLsKey) ||
		len(a.list(dashboardCallbackURLsKey)) > 0 || len(b.list(dashboardCallbackURLsKey)) == 0 {
		return nil
	}
	return []yamledit.Edit{moveEdit(yamledit.Keys("cognito", legacyDashboardCallbackURLsKey),
		yamledit.Keys("cognito", dashboardCallbackURLsKey))}
}

// movesOfV33: the statements of workload.backend_policies go to the end of
// workload.policy.
func movesOfV33(before, after yamlMapping) []yamledit.Edit {
	a, okA := before.mapping("workload")
	b, okB := after.mapping("workload")
	if !okA || !okB || b.has(legacyBackendPoliciesKey) {
		return nil
	}
	legacy := yamledit.Keys("workload", legacyBackendPoliciesKey)
	policy := yamledit.Keys("workload", "policy")
	if movedKey(a, b, legacyBackendPoliciesKey, "policy") {
		return []yamledit.Edit{moveEdit(legacy, policy)}
	}
	existing := len(a.list("policy"))
	if existing == 0 {
		return nil
	}
	var moves []yamledit.Edit
	for i := range a.list(legacyBackendPoliciesKey) {
		moves = append(moves, moveEdit(legacy.Append(yamledit.Index(i)), policy.Append(yamledit.Index(existing))))
	}
	return moves
}

func (m yamlMapping) has(key string) bool {
	_, ok := m.lookup(key)
	return ok
}

// list returns the list at key, or nil.
func (m yamlMapping) list(key string) []interface{} {
	value, _ := m.lookup(key)
	list, _ := value.([]interface{})
	return list
}

func (m yamlMapping) mapping(key string) (yamlMapping, bool) {
	value, _ := m.lookup(key)
	return asYAMLMapping(value)
}

// migrationNote names the paths one schema version changed in a file. It holds
// no values, because they can be secret.
type migrationNote struct {
	Version int      `json:"version"`
	Added   []string `json:"added,omitempty"`
	Changed []string `json:"changed,omitempty"`
	Removed []string `json:"removed,omitempty"`
}

func (n migrationNote) empty() bool {
	return len(n.Added)+len(n.Changed)+len(n.Removed) == 0
}

// compare records the differences below path. A value that is new or gone is
// one path, whatever it contains.
func (n *migrationNote) compare(path string, before, after interface{}) {
	a, okA := asYAMLMapping(before)
	b, okB := asYAMLMapping(after)
	if okA && okB {
		for _, key := range unionKeys(a, b) {
			at := key
			if path != "" {
				at = path + "." + key
			}
			switch {
			case !a.has(key):
				n.Added = append(n.Added, at)
			case !b.has(key):
				n.Removed = append(n.Removed, at)
			default:
				old, _ := a.lookup(key)
				updated, _ := b.lookup(key)
				n.compare(at, old, updated)
			}
		}
		return
	}
	listA, okA := before.([]interface{})
	listB, okB := after.([]interface{})
	if okA && okB && len(listA) == len(listB) {
		for i := range listA {
			n.compare(fmt.Sprintf("%s[%d]", path, i), listA[i], listB[i])
		}
		return
	}
	if !reflect.DeepEqual(before, after) {
		n.Changed = append(n.Changed, path)
	}
}

func unionKeys(a, b yamlMapping) []string {
	seen := map[string]bool{}
	for _, m := range []yamlMapping{a, b} {
		for key := range m.anyKeyed {
			if name, ok := key.(string); ok {
				seen[name] = true
			}
		}
		for key := range m.stringKeyed {
			seen[key] = true
		}
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// copyYAMLValue copies decoded YAML data, so that changing the copy leaves the
// original as it is.
func copyYAMLValue(v interface{}) interface{} {
	switch x := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for key, value := range x {
			out[key] = copyYAMLValue(value)
		}
		return out
	case map[interface{}]interface{}:
		out := make(map[interface{}]interface{}, len(x))
		for key, value := range x {
			out[key] = copyYAMLValue(value)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, value := range x {
			out[i] = copyYAMLValue(value)
		}
		return out
	}
	return v
}
