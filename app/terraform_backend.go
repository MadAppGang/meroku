package main

// terraform_backend.go makes the state meroku reads, the lock it takes and the
// object every Terraform child uses one and the same S3 object: one key rule
// (the S3 backend's own), one workspace, and a check that the directory's
// backend document says what the YAML says.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// terraformBackend is the S3 object an environment's state lives in, for one
// workspace.
type terraformBackend struct {
	Bucket, Key, Region, Profile, Workspace string
}

// terraformSelectedWorkspace is TF_WORKSPACE, or "default" when it is unset
// or empty.
func terraformSelectedWorkspace() string {
	if ws := os.Getenv("TF_WORKSPACE"); ws != "" {
		return ws
	}
	return "default"
}

// terraformBackendFor builds the backend of e's YAML for workspace.
func terraformBackendFor(e Env, workspace string) (terraformBackend, error) {
	if e.StateBucket == "" || e.StateFile == "" || e.Region == "" {
		return terraformBackend{}, &terraformStateUnreadableError{
			Kind:    stateUnreadableConfig,
			EnvName: e.Env,
			Profile: e.AWSProfile,
			Region:  e.Region,
		}
	}
	ws := workspace
	if ws == "" {
		ws = "default"
	}
	return terraformBackend{
		Bucket:    e.StateBucket,
		Key:       eventsStateObjectKey(e.StateFile, workspace),
		Region:    e.Region,
		Profile:   e.AWSProfile,
		Workspace: ws,
	}, nil
}

// URL is s3://<bucket>/<key>.
func (b terraformBackend) URL() string {
	return "s3://" + b.Bucket + "/" + b.Key
}

// LockKey is the object Terraform's S3 lock file uses: <key>.tflock.
func (b terraformBackend) LockKey() string {
	return b.Key + ".tflock"
}

// checkTerraformWorkspace refuses a directory whose selected workspace
// (.terraform/environment) is not the one meroku reads (TF_WORKSPACE, or
// default): Terraform would use the file's workspace and meroku another.
func checkTerraformWorkspace(envDir string) error {
	want := terraformSelectedWorkspace()
	data, err := os.ReadFile(filepath.Join(envDir, ".terraform", "environment"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &terraformStateUnreadableError{
			Kind: stateUnreadableWorkspace, EnvName: filepath.Base(envDir),
			Workspace: os.Getenv("TF_WORKSPACE"), Err: err,
		}
	}
	got := strings.TrimSpace(string(data))
	if got == want {
		return nil
	}
	return &terraformStateUnreadableError{
		Kind:         stateUnreadableWorkspace,
		EnvName:      filepath.Base(envDir),
		DirWorkspace: got,
		Workspace:    os.Getenv("TF_WORKSPACE"),
	}
}

// terraformStateUnreadableKind says why the state's version is unknown.
type terraformStateUnreadableKind string

const (
	stateUnreadableAccess    terraformStateUnreadableKind = "access"
	stateUnreadableConfig    terraformStateUnreadableKind = "config"
	stateUnreadableInvalid   terraformStateUnreadableKind = "invalid"
	stateUnreadableWorkspace terraformStateUnreadableKind = "workspace"
)

// terraformStateUnreadableError is a state whose Terraform version cannot be
// known. A state may exist, so no version is guessed.
type terraformStateUnreadableError struct {
	Kind    terraformStateUnreadableKind
	EnvName string
	URL     string
	Profile string
	Region  string
	// DirWorkspace is the workspace .terraform/environment selects and
	// Workspace the TF_WORKSPACE value, for the workspace kind.
	DirWorkspace string
	Workspace    string
	Err          error
}

func (e *terraformStateUnreadableError) Error() string {
	cause := ""
	if e.Err != nil {
		cause = redactSecrets(e.Err.Error())
	}
	switch e.Kind {
	case stateUnreadableConfig:
		return fmt.Sprintf("Terraform version unknown: %s.yaml sets no state_bucket, state_file and region, so meroku cannot find %s's state",
			e.EnvName, e.EnvName)
	case stateUnreadableInvalid:
		return fmt.Sprintf("Terraform version unknown: %s is not a Terraform state meroku can read: %s", e.URL, cause)
	case stateUnreadableWorkspace:
		if e.DirWorkspace == "" && cause != "" {
			return fmt.Sprintf("Terraform version unknown: the workspace selected in env/%s cannot be read: %s", e.EnvName, cause)
		}
		return fmt.Sprintf("Terraform version unknown: env/%s has workspace %q selected, and meroku reads the state of the workspace named by TF_WORKSPACE (%q)",
			e.EnvName, e.DirWorkspace, e.Workspace)
	}
	profile := e.Profile
	if profile == "" {
		profile = "default"
	}
	return fmt.Sprintf("Terraform version unknown: meroku could not read %s's state at %s (profile %s, region %s): %s",
		e.EnvName, e.URL, profile, e.Region, cause)
}

func (e *terraformStateUnreadableError) Unwrap() error { return e.Err }

// terraformBackendMismatchError is a directory whose backend document names
// another state, or carries settings meroku does not generate.
type terraformBackendMismatchError struct {
	EnvName  string
	Where    string // the file the backend was read from
	YAMLPath string
	YAMLURL  string
	FoundURL string
	Setting  string // the first setting outside what meroku generates, if that is the difference
	// LockfileOff is true when the backend does not set use_lockfile = true:
	// Terraform would not take the S3 lock that meroku's own lock relies on.
	LockfileOff bool
	// Reconfigure is true when only .terraform disagrees and main.tf agrees:
	// init -reconfigure repairs it.
	Reconfigure bool
	// Override is the block ("backend" or "cloud") a file other than main.tf
	// declares in its terraform block; Where names that file.
	Override string
}

func (e *terraformBackendMismatchError) Error() string {
	if e.Reconfigure {
		saved := fmt.Sprintf("env/%s/.terraform was initialised for %s, and %s says %s", e.EnvName, e.FoundURL, e.YAMLPath, e.YAMLURL)
		switch {
		case e.Setting != "":
			saved = fmt.Sprintf("env/%s/.terraform was initialised with the backend option %s, which meroku does not generate", e.EnvName, e.Setting)
		case e.LockfileOff:
			saved = fmt.Sprintf("env/%s/.terraform was initialised without use_lockfile = true, which meroku generates", e.EnvName)
		}
		return fmt.Sprintf("Backend configuration changed: %s. Nothing was run.\n"+
			"Run a deploy of %s: it runs init -reconfigure by itself, and the other commands work again after it.",
			saved, e.EnvName)
	}
	first := fmt.Sprintf("%s is set up for the state at %s, and %s says %s.", e.Where, e.FoundURL, e.YAMLPath, e.YAMLURL)
	switch {
	case e.Override != "":
		first = fmt.Sprintf("%s declares a %s block of its own, which meroku does not generate: Terraform would take its state from there, not from main.tf.", e.Where, e.Override)
	case e.Setting != "":
		first = fmt.Sprintf("%s sets the backend option %s, which meroku does not generate.", e.Where, e.Setting)
	case e.LockfileOff:
		first = fmt.Sprintf("%s does not set use_lockfile = true, which meroku generates: Terraform would not take the S3 state lock.", e.Where)
	}
	return first + "\n" +
		fmt.Sprintf("meroku read %s's Terraform version from the YAML's state and will not run Terraform against another. Nothing was run.\n", e.EnvName) +
		fmt.Sprintf("Run meroku generate %s and run the command again. If the directory is right, correct state_bucket, state_file and region in the YAML.", e.EnvName)
}

// terraformBackendAgreement checks the backend document Terraform will take
// its backend from in dir: main.tf for init, .terraform/terraform.tfstate for
// every other verb. A file that does not exist passes. Before either, every
// other configuration file in dir (override files included) is checked for a
// backend or cloud block of its own, which would change the backend init
// connects to. A variable so tests can replace it.
var terraformBackendAgreement = func(dir, verb string, e Env) error {
	if err := backendAgreementOtherFiles(dir, e); err != nil {
		return err
	}
	if verb == "init" {
		return backendAgreementMainTF(dir, e)
	}
	err := backendAgreementSaved(dir, e)
	var mismatch *terraformBackendMismatchError
	if errors.As(err, &mismatch) && mainTFExists(dir) && backendAgreementMainTF(dir, e) == nil {
		mismatch.Reconfigure = true
	}
	return err
}

// mainTFExists reports a regular file main.tf in dir: only then can init
// -reconfigure take the backend from it.
func mainTFExists(dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, "main.tf"))
	return err == nil && fi.Mode().IsRegular()
}

// backendDoc is a backend as one of the two documents describes it.
type backendDoc struct {
	found    bool   // a backend is configured at all
	typ      string // "s3", "local", ...
	values   map[string]cty.Value
	unparsed string // why the document could not be read; "" when it was
}

func backendAgreementMainTF(dir string, e Env) error {
	file := filepath.Join(dir, "main.tf")
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	where := filepath.ToSlash(filepath.Join("env", filepath.Base(dir), "main.tf"))
	doc := backendDoc{}
	if err != nil {
		doc.unparsed = err.Error()
	} else {
		doc = parseMainTFBackend(data, file)
	}
	return compareBackend(dir, where, doc, e)
}

// backendAgreementOtherFiles refuses a configuration file in dir other than
// main.tf (*.tf, *.tf.json, override.tf, *_override.tf and their JSON forms)
// whose terraform block declares a backend or cloud block: Terraform merges
// override files into main.tf's terraform block, and two backend blocks in
// ordinary files are an error only after init has started. A file that
// cannot be parsed is refused too, since what it declares is unknown.
func backendAgreementOtherFiles(dir string, e Env) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		name := entry.Name()
		isHCL := strings.HasSuffix(name, ".tf")
		isJSON := strings.HasSuffix(name, ".tf.json")
		if name == "main.tf" || (!isHCL && !isJSON) || entry.IsDir() {
			continue
		}
		file := filepath.Join(dir, name)
		data, readErr := os.ReadFile(file)
		var block string
		switch {
		case readErr != nil:
			block = "backend (unreadable: " + readErr.Error() + ")"
		case isJSON:
			block = jsonTerraformBackendBlock(data)
		default:
			block = hclTerraformBackendBlock(data, file)
		}
		if block == "" {
			continue
		}
		return &terraformBackendMismatchError{
			EnvName:  filepath.Base(dir),
			Where:    filepath.ToSlash(filepath.Join("env", filepath.Base(dir), name)),
			YAMLPath: terraformYAMLDisplayPath(dir, e),
			YAMLURL:  fmt.Sprintf("s3://%s/%s (region %s)", e.StateBucket, e.StateFile, e.Region),
			Override: block,
		}
	}
	return nil
}

// hclTerraformBackendBlock returns "backend" or "cloud" when a terraform
// block of the native-syntax file declares one, a description when the file
// cannot be parsed, and "" otherwise.
func hclTerraformBackendBlock(data []byte, filename string) string {
	f, diags := hclsyntax.ParseConfig(data, filename, hcl.InitialPos)
	if diags.HasErrors() {
		return "backend (the file cannot be parsed)"
	}
	body, ok := f.Body.(*hclsyntax.Body)
	if !ok {
		return "backend (the file cannot be parsed)"
	}
	for _, tf := range body.Blocks {
		if tf.Type != "terraform" {
			continue
		}
		for _, b := range tf.Body.Blocks {
			if b.Type == "backend" || b.Type == "cloud" {
				return b.Type
			}
		}
	}
	return ""
}

// jsonTerraformBackendBlock is hclTerraformBackendBlock for the JSON syntax,
// where "terraform" is an object or a list of objects.
func jsonTerraformBackendBlock(data []byte) string {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return "backend (the file cannot be parsed)"
	}
	raw, ok := top["terraform"]
	if !ok {
		return ""
	}
	var blocks []map[string]json.RawMessage
	var one map[string]json.RawMessage
	if err := json.Unmarshal(raw, &one); err == nil {
		blocks = append(blocks, one)
	} else if err := json.Unmarshal(raw, &blocks); err != nil {
		return "backend (the file cannot be parsed)"
	}
	for _, b := range blocks {
		for _, name := range []string{"backend", "cloud"} {
			if _, ok := b[name]; ok {
				return name
			}
		}
	}
	return ""
}

func backendAgreementSaved(dir string, e Env) error {
	file := filepath.Join(dir, ".terraform", "terraform.tfstate")
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	where := filepath.ToSlash(filepath.Join("env", filepath.Base(dir), ".terraform", "terraform.tfstate"))
	doc := backendDoc{}
	if err != nil {
		doc.unparsed = err.Error()
	} else {
		doc = parseSavedBackend(data)
	}
	return compareBackend(dir, where, doc, e)
}

// parseMainTFBackend finds terraform { backend "<type>" { ... } } in main.tf.
func parseMainTFBackend(data []byte, filename string) backendDoc {
	f, diags := hclsyntax.ParseConfig(data, filename, hcl.InitialPos)
	if diags.HasErrors() {
		return backendDoc{unparsed: diags.Error()}
	}
	body, ok := f.Body.(*hclsyntax.Body)
	if !ok {
		return backendDoc{unparsed: "unexpected document structure"}
	}
	for _, tf := range body.Blocks {
		if tf.Type != "terraform" {
			continue
		}
		for _, b := range tf.Body.Blocks {
			if b.Type != "backend" || len(b.Labels) != 1 {
				continue
			}
			doc := backendDoc{found: true, typ: b.Labels[0], values: map[string]cty.Value{}}
			for name, attr := range b.Body.Attributes {
				v, diags := attr.Expr.Value(nil)
				if diags.HasErrors() {
					// An expression meroku cannot evaluate is set to something
					// meroku does not know.
					v = cty.DynamicVal
				}
				doc.values[name] = v
			}
			for _, nested := range b.Body.Blocks {
				doc.values[nested.Type] = cty.DynamicVal
			}
			return doc
		}
	}
	return backendDoc{}
}

// parseSavedBackend reads backend.type and backend.config of
// .terraform/terraform.tfstate.
func parseSavedBackend(data []byte) backendDoc {
	var saved struct {
		Backend *struct {
			Type   string                     `json:"type"`
			Config map[string]json.RawMessage `json:"config"`
		} `json:"backend"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		return backendDoc{unparsed: err.Error()}
	}
	if saved.Backend == nil || saved.Backend.Type == "" {
		return backendDoc{}
	}
	doc := backendDoc{found: true, typ: saved.Backend.Type, values: map[string]cty.Value{}}
	for name, raw := range saved.Backend.Config {
		doc.values[name] = jsonSettingValue(raw)
	}
	return doc
}

// jsonSettingValue maps a saved backend setting to a cty value: strings and
// booleans as themselves, null as null, empty lists and objects as empty, and
// anything else as an unknown value that counts as set.
func jsonSettingValue(raw json.RawMessage) cty.Value {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return cty.DynamicVal
	}
	switch t := v.(type) {
	case nil:
		return cty.NullVal(cty.DynamicPseudoType)
	case string:
		return cty.StringVal(t)
	case bool:
		return cty.BoolVal(t)
	case []any:
		if len(t) == 0 {
			return cty.EmptyTupleVal
		}
	case map[string]any:
		if len(t) == 0 {
			return cty.EmptyObjectVal
		}
	}
	return cty.DynamicVal
}

// backendSettingSet is "set" as the rule means it: not null, not "", not
// false, not an empty list or object.
func backendSettingSet(v cty.Value) bool {
	if !v.IsKnown() {
		return true
	}
	if v.IsNull() {
		return false
	}
	ty := v.Type()
	switch {
	case ty == cty.String:
		return v.AsString() != ""
	case ty == cty.Bool:
		return v.True()
	case ty.IsTupleType() || ty.IsListType() || ty.IsSetType() || ty.IsMapType() || ty.IsObjectType():
		return v.LengthInt() > 0
	}
	return true
}

func backendString(v cty.Value) string {
	if v.IsKnown() && !v.IsNull() && v.Type() == cty.String {
		return v.AsString()
	}
	return ""
}

// backendSettingsMerokuRenders are the settings env/main.hbs renders.
var backendSettingsMerokuRenders = map[string]bool{
	"bucket": true, "key": true, "region": true, "encrypt": true, "use_lockfile": true,
}

func compareBackend(dir, where string, doc backendDoc, e Env) error {
	yamlURL := fmt.Sprintf("s3://%s/%s (region %s)", e.StateBucket, e.StateFile, e.Region)
	mismatch := &terraformBackendMismatchError{
		EnvName:  filepath.Base(dir),
		Where:    where,
		YAMLPath: terraformYAMLDisplayPath(dir, e),
		YAMLURL:  yamlURL,
	}
	switch {
	case doc.unparsed != "":
		mismatch.FoundURL = "a backend meroku cannot read (" + doc.unparsed + ")"
		return mismatch
	case !doc.found:
		mismatch.FoundURL = "no backend (local state)"
		return mismatch
	case doc.typ != "s3":
		mismatch.FoundURL = fmt.Sprintf("a %q backend", doc.typ)
		return mismatch
	}
	bucket := backendString(doc.values["bucket"])
	key := backendString(doc.values["key"])
	region := backendString(doc.values["region"])
	mismatch.FoundURL = fmt.Sprintf("s3://%s/%s (region %s)", bucket, key, region)
	if bucket != e.StateBucket || key != e.StateFile || region != e.Region {
		return mismatch
	}
	// Absent or null is the S3 backend's default "env:", which meroku's keys
	// use; any other value, the empty string included, names other objects.
	if v, ok := doc.values["workspace_key_prefix"]; ok && !(v.IsKnown() && v.IsNull()) && backendString(v) != s3WorkspaceKeyPrefix {
		mismatch.Setting = "workspace_key_prefix"
		return mismatch
	}
	names := make([]string, 0, len(doc.values))
	for name := range doc.values {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if backendSettingsMerokuRenders[name] || name == "workspace_key_prefix" {
			continue
		}
		if backendSettingSet(doc.values[name]) {
			mismatch.Setting = name
			return mismatch
		}
	}
	if v, ok := doc.values["use_lockfile"]; !ok || !backendBoolTrue(v) {
		mismatch.LockfileOff = true
		return mismatch
	}
	return nil
}

// backendBoolTrue is a setting known to be the boolean true.
func backendBoolTrue(v cty.Value) bool {
	return v.IsKnown() && !v.IsNull() && v.Type() == cty.Bool && v.True()
}

// terraformYAMLDisplayPath names the env YAML for an environment directory
// <root>/env/<name>: the first candidate that exists, relative to the
// project root, or <name>.yaml when none does.
func terraformYAMLDisplayPath(dir string, e Env) string {
	name := filepath.Base(dir)
	if e.Env != "" {
		name = e.Env
	}
	root := filepath.Dir(filepath.Dir(dir))
	if found, _ := terraformEnvYAMLForRoot(root, name); found != "" {
		if rel, err := filepath.Rel(root, found); err == nil {
			return filepath.ToSlash(rel)
		}
		return found
	}
	return name + ".yaml"
}

// terraformEnvYAMLForRoot finds name's YAML under the project root, in the
// order <root>/<name>.yaml, <root>/<name>.yml, <root>/project/<name>.yaml,
// <root>/project/<name>.yml, and nowhere outside root. It returns the path
// found ("" for none) and every path tried.
func terraformEnvYAMLForRoot(root, name string) (string, []string) {
	var tried []string
	for _, rel := range envFileSearchPaths(name) {
		base := strings.TrimSuffix(filepath.Join(root, rel), ".yaml")
		if !pathWithin(root, base) {
			continue
		}
		for _, ext := range []string{".yaml", ".yml"} {
			p := base + ext
			tried = append(tried, p)
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
				return p, tried
			}
		}
	}
	return "", tried
}

// pathWithin reports whether p is root or below it, judged lexically.
func pathWithin(root, p string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(p))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
