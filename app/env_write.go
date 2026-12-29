package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v2"
	"madappgang.com/meroku/filelock"
	"madappgang.com/meroku/yamledit"
)

// envFile is an environment's YAML as it was read. Every change of an env YAML
// starts from one, so the file that is written is the file that was read, and
// what a change does not touch keeps its bytes.
type envFile struct {
	Path   string
	Root   string // project root, which holds the lock of the YAML files
	Data   []byte
	Digest yamledit.Digest // of the content on disk that Data was made from
	Mode   os.FileMode

	// within is the directory the file was proven to be in, for a file that
	// must not be read from anywhere else. "" is no such limit.
	within string
}

// readEnvFile reads the YAML of environment name from where the loaders find
// it, seen from the project directory root ("" is the working directory).
func readEnvFile(root, name string) (envFile, error) {
	if err := validEnvName(name); err != nil {
		return envFile{}, err
	}
	paths := envFileSearchPaths(name)
	for _, rel := range paths {
		f, err := readEnvFileAt(filepath.Join(root, rel))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		return f, err
	}
	return envFile{}, fmt.Errorf("environment file '%s.yaml' not found — looked in: %s: %w",
		name, strings.Join(paths, ", "), os.ErrNotExist)
}

// projectEnvDirs are the directories below the project directory that hold env
// YAMLs, in the order they are used.
var projectEnvDirs = []string{"", "project"}

// readProjectEnvFile is readEnvFile for a caller that serves one project: it
// reads only a YAML of the project at root, also when a symlink leads
// elsewhere. The web server uses it for every environment name it is sent.
func readProjectEnvFile(root, name string) (envFile, error) {
	if err := validEnvName(name); err != nil {
		return envFile{}, err
	}
	for _, dir := range projectEnvDirs {
		path := filepath.Join(root, dir, name+".yaml")
		inside, err := insideProject(root, path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return envFile{}, err
		}
		if !inside {
			return envFile{}, fmt.Errorf("%s leads out of the project: %w", path, os.ErrNotExist)
		}
		f, err := readEnvFileAt(path)
		f.within = cmp.Or(root, ".")
		return f, err
	}
	return envFile{}, fmt.Errorf("environment file '%s.yaml' not found in the project: %w", name, os.ErrNotExist)
}

// reread reads the file again from the path it was read from. It looks nowhere
// else when the file is gone, and a file of readProjectEnvFile must still be in
// its project.
func (f envFile) reread() (envFile, error) {
	if f.within != "" {
		inside, err := insideProject(f.within, f.Path)
		if err != nil {
			return envFile{}, err
		}
		if !inside {
			return envFile{}, fmt.Errorf("%s leads out of the project: %w", f.Path, os.ErrNotExist)
		}
	}
	fresh, err := readEnvFileAt(f.Path)
	fresh.within = f.within
	return fresh, err
}

// insideProject reports whether the file at path is in the project directory
// root once all symlinks are followed.
func insideProject(root, path string) (bool, error) {
	real := make([]string, 0, 2)
	for _, p := range []string{root, path} {
		p, err := filepath.Abs(p)
		if err != nil {
			return false, err
		}
		if p, err = filepath.EvalSymlinks(p); err != nil {
			return false, err
		}
		real = append(real, p)
	}
	return pathWithin(real[0], real[1]), nil
}

// projectEnvFiles returns the names of the YAMLs that readProjectEnvFile reads
// in the project at root, those in the project directory first, and the path of
// each, relative to root.
func projectEnvFiles(root string) (names []string, paths map[string]string, err error) {
	paths = map[string]string{}
	for _, dir := range projectEnvDirs {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			if dir != "" {
				continue // there need not be a project/
			}
			return nil, nil, err
		}
		for _, entry := range entries {
			name, isYAML := strings.CutSuffix(entry.Name(), ".yaml")
			if !isYAML || entry.IsDir() || paths[name] != "" || validEnvName(name) != nil {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			if inside, err := insideProject(root, filepath.Join(root, path)); err != nil || !inside {
				continue
			}
			names, paths[name] = append(names, name), path
		}
	}
	return names, paths, nil
}

// readEnvFileAt reads the env YAML at path.
func readEnvFileAt(path string) (envFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return envFile{}, fmt.Errorf("could not read %s: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return envFile{}, fmt.Errorf("could not read %s: %w", path, err)
	}
	return envFile{
		Path:   path,
		Root:   projectRootOfEnvFile(path),
		Data:   data,
		Digest: yamledit.DigestOf(data),
		Mode:   info.Mode().Perm(),
	}, nil
}

// projectRootOfEnvFile returns the project directory an env YAML belongs to:
// the directory it is in, or the parent of project/. A project whose own
// directory is called project is told apart by its infrastructure/.
func projectRootOfEnvFile(path string) string {
	dir := filepath.Dir(path)
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	if filepath.Base(abs) != "project" {
		return dir
	}
	if _, err := os.Lstat(filepath.Join(dir, "infrastructure")); err == nil {
		return dir
	}
	return filepath.Dir(abs)
}

// validEnvName refuses a name that cannot be the stem of an env YAML: one with
// path characters, and dns, whose file holds the DNS configuration.
func validEnvName(name string) error {
	if name == "" {
		return errors.New("the environment name is empty")
	}
	if name == "dns" {
		return errors.New("'dns' is not an environment: dns.yaml holds the DNS configuration")
	}
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "-") {
		return fmt.Errorf("invalid environment name %q: it starts with %q", name, name[:1])
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return fmt.Errorf("invalid environment name %q: only letters, digits, '-', '_' and '.' are allowed", name)
		}
	}
	return nil
}

// decode returns the data of the file. A file whose data is in doubt is a
// *yamledit.AmbiguousError, and one from a newer meroku is refused.
func (f envFile) decode() (map[string]interface{}, error) {
	data, err := yamledit.Decode(f.Data)
	if err != nil {
		return nil, err
	}
	if err := checkSchemaNotNewer(f.Path, detectSchemaVersion(data)); err != nil {
		return nil, err
	}
	return data, nil
}

// name returns the name of the environment.
func (f envFile) name() string { return strings.TrimSuffix(filepath.Base(f.Path), ".yaml") }

// loadEnv returns the environment as loadEnvWithMigration does, but migrates it
// in memory only: no backup, no write and no output. It is for callers that
// only read the config, such as a GET handler, which must not rewrite the
// user's YAML as a side effect.
func (f envFile) loadEnv() (Env, error) {
	var e Env

	data := f.Data
	dataMap := map[string]interface{}{}
	if err := yaml.Unmarshal(data, &dataMap); err != nil {
		return e, fmt.Errorf("error unmarshaling YAML: %v", err)
	}
	currentVersion := detectSchemaVersion(dataMap)
	if err := checkSchemaNotNewer(f.Path, currentVersion); err != nil {
		return e, err
	}
	if currentVersion < CurrentSchemaVersion {
		if err := applyMigrations(dataMap, currentVersion, io.Discard); err != nil {
			return e, fmt.Errorf("migration failed: %w", err)
		}
		var err error
		if data, err = yaml.Marshal(dataMap); err != nil {
			return e, fmt.Errorf("error marshaling migrated data: %v", err)
		}
	}

	if err := yaml.Unmarshal(data, &e); err != nil {
		return e, fmt.Errorf("error unmarshaling YAML to Env struct: %v", err)
	}
	applySessionIdentity(f.name(), &e)
	return e, nil
}

// loadEnvMap returns the map applyTemplate renders from, migrated in memory
// only.
func (f envFile) loadEnvMap() (map[string]interface{}, error) {
	envMap, err := loadEnvMapFromBytes(f.Data, f.Path)
	if err != nil {
		return nil, err
	}
	applySessionIdentityMap(f.name(), envMap)
	return envMap, nil
}

// yamlChange is a proven new text for an env YAML that has not been written.
type yamlChange struct {
	From envFile
	Data []byte
	// Lost are the comments that go with what the change removes or replaces.
	Lost []yamledit.LostComment
	// Left are the comments directly above a removed entry, which stay.
	Left []yamledit.LostComment
}

// applyMap changes the file so that its data equals want.
func (f envFile) applyMap(want map[string]interface{}) (yamlChange, error) {
	return f.applyMovesAndMap(nil, want, envEntryIdentity)
}

// applyMovesAndMap is applyMap with blocks that move, comments included, before
// the rest of the differences is applied.
func (f envFile) applyMovesAndMap(moves []yamledit.Edit, want map[string]interface{}, ids yamledit.Identity) (yamlChange, error) {
	out, lost, err := yamledit.ApplyMap(f.Data, moves, want, envKeyOrder, ids)
	if err != nil {
		return yamlChange{}, err
	}
	return yamlChange{From: f, Data: out, Lost: lost}, nil
}

// applyEdits changes exactly the given paths.
func (f envFile) applyEdits(edits []yamledit.Edit) (yamlChange, error) {
	out, lost, err := yamledit.Apply(f.Data, edits, envKeyOrder)
	if err != nil {
		return yamlChange{}, err
	}
	left, err := yamledit.CommentsLeft(f.Data, edits)
	if err != nil {
		return yamlChange{}, err
	}
	return yamlChange{From: f, Data: out, Lost: lost, Left: left}, nil
}

// commentNotes describes comments of the file without what they may hide: a
// comment can hold a setting that was switched off, and its value.
func (f envFile) commentNotes(comments []yamledit.LostComment) []commentNote {
	if len(comments) == 0 {
		return nil
	}
	texts, err := maskedComments(f, f.name(), comments)
	data, _ := yamledit.Decode(f.Data)
	notes := make([]commentNote, len(comments))
	for i, c := range comments {
		notes[i] = commentNote{Path: pathOfSteps(data, c.Owner), Line: c.Line, Text: redactedMarker}
		if err == nil {
			notes[i].Text = texts[i]
		}
	}
	return notes
}

// changed reports whether the change alters the text.
func (c yamlChange) changed() bool { return string(c.Data) != string(c.From.Data) }

// file returns the changed text as a file, for a further change before
// anything is written. It is still written over the content that was read.
func (c yamlChange) file() envFile {
	f := c.From
	f.Data = c.Data
	return f
}

// envWriteOptions says how write replaces the file.
type envWriteOptions struct {
	// Backup copies the file to backup/ beside it first.
	Backup bool
	// Announce is called right before the file is replaced, with the path of
	// the backup ("" without one).
	Announce func(backupPath string)
	// Locked says that the caller holds the lock of withEnvYAMLLock.
	Locked bool
}

// write replaces the file, if its content is still what the change was made
// from, and returns the path of the backup. A changed file is a
// *yamledit.ChangedError.
func (c yamlChange) write(opts envWriteOptions) (backup string, err error) {
	if !opts.Locked {
		opts.Locked = true
		err = withEnvYAMLLock(c.From.Root, func() error {
			backup, err = c.write(opts)
			return err
		})
		return backup, err
	}

	// Asked before the backup, so that a refused write leaves nothing behind.
	current, err := os.ReadFile(c.From.Path)
	if err != nil {
		return "", fmt.Errorf("could not read %s: %w", c.From.Path, err)
	}
	if yamledit.DigestOf(current) != c.From.Digest {
		return "", &yamledit.ChangedError{Path: c.From.Path}
	}
	if opts.Backup {
		if backup, err = CreateProjectBackup(c.From.Path); err != nil {
			return "", fmt.Errorf("could not back up %s: %w", c.From.Path, err)
		}
	}
	if opts.Announce != nil {
		opts.Announce(backup)
	}
	return backup, yamledit.WriteFile(c.From.Path, c.From.Digest, c.Data)
}

// errEnvYAMLBusy means that another meroku process kept the lock of the
// project's YAML files.
var errEnvYAMLBusy = errors.New("another meroku process is writing the environment files of this project; try again")

// envYAMLLockWait is how long a writer waits for another one.
const envYAMLLockWait = 5 * time.Second

// withEnvYAMLLock runs fn while no other meroku process, and no other goroutine
// of this one, writes an env YAML of the project. fn must not take the lock
// again.
func withEnvYAMLLock(root string, fn func() error) error {
	if root == "" {
		root = "."
	}
	dir, err := ensureMerokuDir(root)
	if err != nil {
		return err
	}
	// Not in locks/, where every name belongs to an environment.
	lock, err := filelock.Acquire(filepath.Join(dir, "yaml.lock"), envYAMLLockWait)
	if errors.Is(err, filelock.ErrLocked) {
		return errEnvYAMLBusy
	}
	if err != nil {
		return err
	}
	defer lock.Release()
	return fn()
}

// editEnvFields sets fields of environment name in its YAML. A key of set is a
// path of map keys, such as domain.zone_id. Fields that already have the value
// are left alone, and without a difference nothing is written.
func editEnvFields(root, name string, set map[string]interface{}) error {
	f, err := readEnvFile(root, name)
	if err != nil {
		return err
	}
	_, err = editEnvFileFields(f, set, envWriteOptions{})
	return err
}

// editEnvFileFields is editEnvFields for a file that was found already. It
// reads the file again under the lock, so a change that another meroku process
// makes meanwhile is kept. The backup path is empty when nothing was written.
func editEnvFileFields(f envFile, set map[string]interface{}, opts envWriteOptions) (backup string, err error) {
	opts.Locked = true
	err = withEnvYAMLLock(f.Root, func() error {
		fresh, err := f.reread()
		if err != nil {
			return err
		}
		want, err := fresh.decode()
		if err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}
		for path, value := range set {
			if err := setYAMLField(want, strings.Split(path, "."), value); err != nil {
				return fmt.Errorf("%s: %s: %w", f.Path, path, err)
			}
		}
		change, err := fresh.applyMap(want)
		if err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}
		if !change.changed() {
			return nil
		}
		backup, err = change.write(opts)
		return err
	})
	return backup, err
}

// setYAMLField sets the value at a path of map keys and creates missing maps.
func setYAMLField(data map[string]interface{}, path []string, value interface{}) error {
	m := yamlMapping{stringKeyed: data}
	for _, key := range path[:len(path)-1] {
		child, _ := m.lookup(key)
		if child == nil {
			child = map[string]interface{}{}
			m.set(key, child)
		}
		next, ok := asYAMLMapping(child)
		if !ok {
			return fmt.Errorf("%s is not a map", key)
		}
		m = next
	}
	m.set(path[len(path)-1], value)
	return nil
}

// envKeyOrder places new keys: in the order in which the config structs
// declare them.
func envKeyOrder(parent yamledit.Path) []string {
	t := reflect.TypeOf(Env{})
	for _, step := range parent {
		if t = configTypeAt(t, step); t == nil {
			return nil
		}
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	var keys []string
	for i := 0; i < t.NumField(); i++ {
		if name := yamlFieldName(t.Field(i)); name != "" {
			keys = append(keys, name)
		}
	}
	return keys
}

// configTypeAt returns the type of what step leads to from a value of type t,
// or nil when the structs do not declare it.
func configTypeAt(t reflect.Type, step yamledit.Step) reflect.Type {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Slice:
		if step.IsIndex {
			return t.Elem()
		}
	case reflect.Map:
		if !step.IsIndex {
			return t.Elem()
		}
	case reflect.Struct:
		for i := 0; i < t.NumField() && !step.IsIndex; i++ {
			if yamlFieldName(t.Field(i)) == step.Key {
				return t.Field(i).Type
			}
		}
	}
	return nil
}

// yamlFieldName returns the key of a struct field, or "" when it has none.
func yamlFieldName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
	if name == "-" || !f.IsExported() {
		return ""
	}
	if name == "" {
		return strings.ToLower(f.Name)
	}
	return name
}

// envListKeys names the field that tells the entries of a list apart, by the
// path of the list without positions. A list that is not here has entries
// without an identity, or an order that has a meaning of its own.
var envListKeys = map[string]string{
	"services":                                  "name",
	"services.env_variables":                    "name",
	"services.vaults":                           "name",
	"services.kms_keys":                         "name",
	"scheduled_tasks":                           "name",
	"scheduled_tasks.vaults":                    "name",
	"scheduled_tasks.kms_keys":                  "name",
	"event_processor_tasks":                     "name",
	"event_processor_tasks.rules":               "name",
	"event_processor_tasks.vaults":              "name",
	"event_processor_tasks.kms_keys":            "name",
	"workload.efs":                              "name",
	"workload.vaults":                           "name",
	"workload.kms_keys":                         "name",
	"buckets":                                   "name",
	"efs":                                       "name",
	"compute.pools":                             "name",
	"compute.pools.extra_volumes":               "device_name",
	"amplify_apps":                              "name",
	"amplify_apps.branches":                     "name",
	"cloudfront_distributions":                  "name",
	"cloudfront_distributions.origins":          "name",
	"extensions.sns_topics":                     "name",
	"extensions.sns_topics.webhooks":            "path",
	"extensions.sqs_queues":                     "name",
	"github_runners.runners":                    "name",
	"github_runners.runners.env_variables":      "name",
	"github_runners.runners.secrets":            "name",
	"neon.databases":                            "name",
	"data_bucket.shared":                        "name",
	"vaults":                                    "name",
	"kms_keys":                                  "name",
	"ses.domains":                               "domain",
	"ses.domains.txt_records":                   "name",
	"domain.additional_domains":                 "domain",
	"cloudfront_distributions.additional_zones": "domain",
}

// envEntryIdentity tells an entry of an env YAML list from its siblings.
func envEntryIdentity(list yamledit.Path, entry map[string]interface{}) (string, bool) {
	names := make([]string, 0, len(list))
	for _, step := range list {
		if !step.IsIndex {
			names = append(names, step.Key)
		}
	}
	path := strings.Join(names, ".")
	switch {
	case path == "ecr_trusted_accounts":
		account, okAccount := identityText(entry["account_id"])
		env, okEnv := identityText(entry["env"])
		return account + "/" + env, okAccount && okEnv
	case strings.HasSuffix(path, ".events.subscribes"):
		if name, ok := identityText(entry["name"]); ok {
			return name, true
		}
		detailType, _ := entry["detail_type"].(string)
		prefix, _ := entry["detail_type_prefix"].(string)
		bus, _ := entry["bus"].(string)
		if detailType == "" && prefix == "" {
			return "", false
		}
		return deriveEventSubscriptionKey(detailType, prefix, bus), true
	case strings.HasSuffix(path, ".events.subscribes.filters"):
		return identityText(entry["field"])
	}
	key, ok := envListKeys[path]
	if !ok {
		return "", false
	}
	return identityText(entry[key])
}

// identityText returns a scalar as the text that identifies an entry.
func identityText(v interface{}) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, x != ""
	case int:
		return strconv.Itoa(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	}
	return "", false
}
