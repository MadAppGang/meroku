package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/config"
)

// What a plan was made from, and whether that is still what is there.
//
// A plan is applied only while everything behind it is unchanged. The record of
// its run holds one checksum for each group of files, and inputs.json the
// checksum of every file, so a refusal can name the files that changed.

// Words of a plan_stale error for what has changed.
const (
	staleArchives         = "archives"
	staleCustom           = "custom"
	staleGenerated        = "generated"
	staleInfrastructure   = "infrastructure"
	staleLockFile         = "lock_file"
	staleMerokuVersion    = "meroku_version"
	stalePlanFile         = "plan_file"
	staleStage            = "stage"
	staleState            = "state"
	staleTarget           = "target"
	staleTerraformVersion = "terraform_version"
	staleYAML             = "yaml"

	staleFilesShown = 20
)

// fileSums are SHA-256 sums by path from the project root, with slashes.
type fileSums map[string]string

// digest is one checksum for all of them, or "" for none.
func (s fileSums) digest() string {
	if len(s) == 0 {
		return ""
	}
	paths := make([]string, 0, len(s))
	for p := range s {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		fmt.Fprintf(h, "%s\x00%s\n", p, s[p])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// changedSince returns the paths that differ from then. With added unset, a
// path that then did not have is no difference.
func (s fileSums) changedSince(then fileSums, added bool) []string {
	var out []string
	for p, sum := range then {
		if s[p] != sum {
			out = append(out, p)
		}
	}
	for p := range s {
		if _, known := then[p]; !known && added {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// planInputs are the files behind a plan. It is the content of inputs.json.
type planInputs struct {
	YAML fileSums `json:"yaml"`
	// Generated are Terraform's own files in env/<env>/.
	Generated fileSums `json:"generated"`
	LockFile  fileSums `json:"lock_file"`
	// Infrastructure and Custom are the sources in those directories.
	Infrastructure fileSums `json:"infrastructure"`
	Custom         fileSums `json:"custom"`
	// Archives are build outputs in both directories and in env/<env>/, and the
	// other files that the plan uploads. An apply uploads the file it finds, and
	// planning can write them.
	Archives fileSums `json:"archives"`
	// Stage are the files in env/<env>/ that exist only while a plan is made.
	Stage fileSums `json:"-"`
}

// changedSince compares s with what it was, and returns the groups that differ
// and their files. An archive that was not there then is not compared: the
// apply builds it.
func (s planInputs) changedSince(then planInputs) (changed, files []string) {
	for _, g := range []struct {
		name      string
		then, now fileSums
		added     bool
	}{
		{staleYAML, then.YAML, s.YAML, true},
		{staleGenerated, then.Generated, s.Generated, true},
		{staleInfrastructure, then.Infrastructure, s.Infrastructure, true},
		{staleCustom, then.Custom, s.Custom, true},
		{staleLockFile, then.LockFile, s.LockFile, true},
		{staleArchives, then.Archives, s.Archives, false},
		{staleStage, then.Stage, s.Stage, true},
	} {
		if diff := g.now.changedSince(g.then, g.added); len(diff) > 0 {
			changed = append(changed, g.name)
			files = append(files, diff...)
		}
	}
	return changed, files
}

// record writes the checksums of the groups into fp.
func (s planInputs) record(fp *planFingerprint) {
	fp.YAML, fp.Generated, fp.LockFile = s.YAML.digest(), s.Generated.digest(), s.LockFile.digest()
	fp.Infrastructure, fp.Custom, fp.Archives = s.Infrastructure.digest(), s.Custom.digest(), s.Archives.digest()
}

// readPlanInputs reads every file behind a plan of env as it is now.
func readPlanInputs(root, env string) (planInputs, error) {
	var in planInputs
	f, err := readEnvFileInside(root, env)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return in, err
	default:
		in.YAML = yamlSum(root, f)
	}
	return in, errors.Join(in.readSources(root, env), in.readEnvDir(root, env))
}

func yamlSum(root string, f envFile) fileSums {
	return fileSums{projectPath(root, f.Path): sumOf(f.Data)}
}

// projectPath is path as seen from root, with slashes.
func projectPath(root, path string) string {
	absRoot, rootErr := filepath.Abs(root)
	abs, err := filepath.Abs(path)
	if rootErr == nil && err == nil {
		if rel, err := filepath.Rel(absRoot, abs); err == nil {
			path = rel
		}
	}
	return filepath.ToSlash(path)
}

func sumOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func sumOfFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// stageFiles are the files in env/<env>/ that exist only while a stage is
// planned.
var stageFiles = []string{zoneImportFile, neonRetiredFile, neonRetiredOverrideFile}

// readEnvDir reads Terraform's files in env/<env>/ and the archives below it.
func (in *planInputs) readEnvDir(root, env string) error {
	in.Generated, in.LockFile, in.Stage = fileSums{}, fileSums{}, fileSums{}
	if in.Archives == nil {
		in.Archives = fileSums{}
	}
	dir := filepath.Join(root, "env", env)
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	w := sourceWalk{root: root, env: env, archives: in.Archives}
	if err := w.walk(filepath.Join("env", env), false, []fs.FileInfo{info}); err != nil {
		return fmt.Errorf("reading env/%s/: %w", env, err)
	}
	for _, e := range entries {
		var group fileSums
		switch name := e.Name(); {
		case slices.Contains(stageFiles, name):
			group = in.Stage
		case name == ".terraform.lock.hcl":
			group = in.LockFile
		case isTerraformInput(name):
			group = in.Generated
		default:
			continue
		}
		path := filepath.Join(dir, e.Name())
		sum, err := sumOfFile(path)
		if err != nil {
			return err
		}
		group[projectPath(root, path)] = sum
	}
	return nil
}

// isTerraformInput reports a file that Terraform reads from its working
// directory by itself.
func isTerraformInput(name string) bool {
	for _, end := range []string{".tf", ".tf.json", ".tfvars", ".tfvars.json"} {
		if strings.HasSuffix(name, end) {
			return true
		}
	}
	return false
}

// readSources reads infrastructure/ and custom/.
func (in *planInputs) readSources(root, env string) error {
	in.Infrastructure, in.Custom, in.Archives = fileSums{}, fileSums{}, fileSums{}
	for _, dir := range []struct {
		name  string
		files fileSums
	}{{"infrastructure", in.Infrastructure}, {"custom", in.Custom}} {
		info, err := os.Stat(filepath.Join(root, dir.name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		w := sourceWalk{root: root, env: env, files: dir.files, archives: in.Archives}
		if err := w.walk(dir.name, false, []fs.FileInfo{info}); err != nil {
			return fmt.Errorf("reading %s/: %w", dir.name, err)
		}
	}
	return nil
}

const buildDirName = ".build"

// isArchive reports a file that is built from others, by its name.
func isArchive(name string) bool {
	name = strings.ToLower(name)
	for _, end := range []string{".zip", ".jar", ".war", ".tar", ".gz", ".tgz", ".bz2", ".xz", ".zst", ".7z"} {
		if strings.HasSuffix(name, end) {
			return true
		}
	}
	return false
}

// sourceWalk reads a directory of sources and of what is built from them.
// Without files it reads the archives only.
type sourceWalk struct {
	root, env       string
	files, archives fileSums
}

// walk reads the directory at path, seen from the root. built is set inside a
// .build directory. Links are followed, as Terraform does; above are the
// directories on the way, so that a link back to one of them ends there.
func (w sourceWalk) walk(path string, built bool, above []fs.FileInfo) error {
	entries, err := os.ReadDir(filepath.Join(w.root, path))
	if err != nil {
		return err
	}
	for _, e := range entries {
		child := filepath.Join(path, e.Name())
		full := filepath.Join(w.root, child)
		key := filepath.ToSlash(child)
		if !built && isNoSource(e.Name()) {
			continue
		}
		info, err := os.Stat(full)
		if errors.Is(err, fs.ErrNotExist) {
			// A link to nothing, or a file that was just deleted.
			if target, err := os.Readlink(full); err == nil && w.files != nil {
				w.files[key] = sumOf([]byte(target))
			}
			continue
		}
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			if w.builtForAnotherEnv(path, e.Name()) ||
				slices.ContainsFunc(above, func(a fs.FileInfo) bool { return os.SameFile(a, info) }) {
				continue
			}
			if err := w.walk(child, built || e.Name() == buildDirName, append(slices.Clip(above), info)); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			group := w.files
			if built || isArchive(e.Name()) {
				group = w.archives
			}
			if group == nil {
				continue
			}
			if group[key], err = sumOfFile(full); err != nil {
				return err
			}
		}
	}
	return nil
}

// uploadAttributes are the attributes that name a local file which an apply
// reads and uploads.
var uploadAttributes = map[string]string{
	"aws_lambda_function":      "filename",
	"aws_lambda_layer_version": "filename",
	"aws_s3_bucket_object":     "source",
	"aws_s3_object":            "source",
	"aws_synthetics_canary":    "zip_file",
}

// uploadsOfPlan are the paths of the files that the apply of plan uploads.
// Terraform reads them from dir.
func uploadsOfPlan(dir string, plan TerraformPlanVisual) []string {
	var out []string
	for _, rc := range plan.ResourceChanges {
		switch classifyActions(rc.Change.Actions) {
		case planCreate, planUpdate, planReplace:
		default:
			continue
		}
		path, _ := rc.Change.After[uploadAttributes[rc.Type]].(string)
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		out = append(out, path)
	}
	return out
}

// addUploads adds the files at paths that no group has yet to the archives. A
// file that is not there yet is left out: the apply builds it.
func (in *planInputs) addUploads(root string, paths []string) error {
	for _, path := range paths {
		key := projectPath(root, path)
		if slices.ContainsFunc([]fileSums{in.Archives, in.Infrastructure, in.Custom, in.Generated, in.LockFile, in.YAML},
			func(s fileSums) bool { return s[key] != "" }) {
			continue
		}
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
			continue
		}
		if err != nil {
			return err
		}
		if in.Archives[key], err = sumOfFile(path); err != nil {
			return err
		}
	}
	return nil
}

// isNoSource reports a file or directory that no Terraform run takes its input
// from.
func isNoSource(name string) bool {
	switch name {
	case ".git", ".terraform", "node_modules", ".yarn", ".DS_Store":
		return true
	}
	return false
}

// builtForAnotherEnv reports the build directory of the CI Lambda of another
// environment, .build/<env>/ in its module: meroku writes it while it works on
// that one.
func (w sourceWalk) builtForAnotherEnv(parent, name string) bool {
	return name != w.env && filepath.Base(parent) == buildDirName && filepath.Base(filepath.Dir(parent)) == "ci_lambda"
}

// readPlanTarget is the part of a fingerprint that says where a plan goes. The
// account is the one of the YAML, which preparedEnv.checkTarget compares with
// the profile's.
func readPlanTarget(e Env) (planFingerprint, error) {
	backend, err := terraformBackendFor(e, terraformSelectedWorkspace())
	if err != nil {
		return planFingerprint{}, err
	}
	endpoints, err := awsEndpointSettings()
	if err != nil {
		return planFingerprint{}, err
	}
	fp := planFingerprint{
		AccountID: e.AccountID, Region: e.Region, Workspace: backend.Workspace,
		StateBucket: backend.Bucket, StateKey: backend.Key, MerokuVersion: version,
	}
	if len(endpoints) > 0 {
		fp.Endpoints = sumOf([]byte(strings.Join(endpoints, "\n")))
	}
	return fp, nil
}

// awsEndpointSettings are the settings that send AWS requests to another
// address: environment variables, and lines of the AWS config file.
func awsEndpointSettings() ([]string, error) {
	var out []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if name == "AWS_ENDPOINT_URL" || strings.HasPrefix(name, "AWS_ENDPOINT_URL_") || name == "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS" {
			out = append(out, kv)
		}
	}
	sort.Strings(out)

	path := os.Getenv("AWS_CONFIG_FILE")
	if path == "" {
		path = config.DefaultSharedConfigFilename()
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the AWS config file: %w", err)
	}
	section, service := "", ""
	for _, line := range strings.Split(string(data), "\n") {
		text := strings.TrimSpace(line)
		if strings.HasPrefix(text, "[") {
			section, service = text, ""
			continue
		}
		name, value, _ := strings.Cut(text, "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		switch name {
		case "endpoint_url", "services", "ignore_configured_endpoint_urls":
			out = append(out, section+service+name+"="+value)
		default:
			if value == "" {
				service = name + "." // the settings of one service follow, indented
			}
		}
	}
	return out, nil
}

// recordState writes what read says about the state into fp.
func (fp *planFingerprint) recordState(read stateVersionRead) error {
	need, err := terraformVersionNeeded(read, pinnedTerraformVersion)
	if err != nil {
		return err
	}
	fp.StateExists, fp.StateSerial, fp.StateLineage = read.Exists, read.Serial, read.Lineage
	fp.TerraformVersion = need.Version
	return nil
}

// changedSince compares the state and the target of fp with those of then.
// changed are the words of a plan_stale error, and why says it in a sentence.
func (fp planFingerprint) changedSince(then planFingerprint) (changed, why []string) {
	if fp.StateExists != then.StateExists || fp.StateSerial != then.StateSerial || fp.StateLineage != then.StateLineage {
		changed = append(changed, staleState)
		switch {
		case !fp.StateExists:
			why = append(why, "the Terraform state is gone")
		case !then.StateExists:
			why = append(why, "there was no Terraform state, and now there is one")
		case fp.StateLineage != then.StateLineage:
			why = append(why, "another Terraform state is in its place")
		default:
			why = append(why, fmt.Sprintf("the Terraform state was at serial %d and is at serial %d", then.StateSerial, fp.StateSerial))
		}
	}
	if fp.TerraformVersion != then.TerraformVersion {
		changed = append(changed, staleTerraformVersion)
		why = append(why, fmt.Sprintf("the environment needed Terraform %s and needs %s", then.TerraformVersion, fp.TerraformVersion))
	}
	var target []string
	for _, f := range []struct{ name, then, now string }{
		{"account", then.AccountID, fp.AccountID},
		{"region", then.Region, fp.Region},
		{"workspace", then.Workspace, fp.Workspace},
		{"state bucket", then.StateBucket, fp.StateBucket},
		{"state file", then.StateKey, fp.StateKey},
		{"AWS endpoints", then.Endpoints, fp.Endpoints},
	} {
		if f.then != f.now {
			target = append(target, f.name)
		}
	}
	if len(target) > 0 {
		changed = append(changed, staleTarget)
		why = append(why, "the "+strings.Join(target, ", ")+" changed")
	}
	return changed, why
}

var staleReasons = map[string]string{
	staleArchives:       "a build output that the apply uploads changed",
	staleCustom:         "custom/ changed",
	staleInfrastructure: "infrastructure/ changed",
	staleLockFile:       "the provider lock file changed",
	stalePlanFile:       "the saved Terraform plan is not the one that was made",
	staleStage:          "what this stage would do changed",
	staleYAML:           "the environment's YAML changed",
}

// planStaleError refuses a plan because of what changed. why adds reasons that
// have details of their own.
func planStaleError(plan runRecord, changed, files, why []string) *toolError {
	reasons := []string{}
	for _, c := range changed {
		if c == staleGenerated {
			reasons = append(reasons, fmt.Sprintf("the Terraform files in env/%s/ changed", plan.Env))
		} else if r := staleReasons[c]; r != "" {
			reasons = append(reasons, r)
		}
	}
	e := &toolError{
		Code:     codePlanStale,
		Message:  "the plan is out of date: " + strings.Join(append(reasons, why...), "; ") + ". Nothing was applied.",
		Details:  map[string]interface{}{"changed": changed},
		NextStep: planAgain(plan),
	}
	if len(files) > 0 {
		e.Details["files"] = files[:min(len(files), staleFilesShown)]
		if len(files) > staleFilesShown {
			e.Details["total"] = len(files)
		}
	}
	return e
}

// checkPlanCurrent refuses a plan that was made from something else than what
// is there now. It changes nothing.
func checkPlanCurrent(ctx context.Context, root string, plan runRecord) error {
	// Whoever holds the lock may be writing these files at this moment. The run
	// that wants to use the plan is refused because of the lock.
	if _, held, err := envLockHolder(root, plan.Env); err == nil && held {
		return nil
	}
	if err := checkPlanFiles(root, plan); err != nil {
		return err
	}
	e, err := loadEnvOfRoot(root, plan.Env)
	if err != nil {
		return &toolError{Code: codeValidationFailed, Message: err.Error()}
	}
	dir, err := filepath.Abs(filepath.Join(root, "env", plan.Env))
	if err != nil {
		return err
	}
	ctx = withTerraformOperation(ctx, newTerraformOperation())
	p := &preparedEnv{Root: root, Name: plan.Env, Dir: dir, Env: e, out: io.Discard}
	if err := p.checkTarget(ctx); err != nil {
		return err
	}
	return checkPlanTarget(ctx, p, plan)
}

// checkPlanFiles is the part of checkPlanCurrent that needs no network.
func checkPlanFiles(root string, plan runRecord) error {
	if made := plan.Fingerprint.MerokuVersion; made != version {
		return planStaleError(plan, []string{staleMerokuVersion}, nil,
			[]string{fmt.Sprintf("meroku %s made it, and this is meroku %s", made, version)})
	}
	store := newRunStore(root)
	var then planInputs
	if err := store.inputs(plan.ID, &then); err != nil {
		return err
	}
	now, err := readPlanInputs(root, plan.Env)
	if err != nil {
		return fmt.Errorf("reading what the plan was made from: %w", err)
	}
	now.Stage = nil // the saved plan has their content
	uploads := []string{}
	for path := range then.Archives {
		if path = filepath.FromSlash(path); !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		uploads = append(uploads, path)
	}
	if err := now.addUploads(root, uploads); err != nil {
		return fmt.Errorf("reading what the plan uploads: %w", err)
	}
	changed, files := now.changedSince(then)

	if plan.Fingerprint.PlanFile != "" {
		path, err := store.planFile(plan.ID)
		if err != nil {
			return err
		}
		sum, err := sumOfFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if sum != plan.Fingerprint.PlanFile {
			changed = append(changed, stalePlanFile)
		}
		// The saved plan needs the providers and modules of init.
		init := filepath.Join(root, "env", plan.Env, ".terraform")
		if _, err := os.Stat(init); errors.Is(err, fs.ErrNotExist) && !slices.Contains(changed, staleGenerated) {
			changed, files = append(changed, staleGenerated), append(files, projectPath(root, init))
		}
	}
	if len(changed) > 0 {
		return planStaleError(plan, changed, files, nil)
	}
	return nil
}

// checkPlanTarget compares where p points, and the state there, with what the
// plan was made for.
func checkPlanTarget(ctx context.Context, p *preparedEnv, plan runRecord) error {
	now, err := readPlanTarget(p.Env)
	if err != nil {
		return p.toolError(err)
	}
	read, err := readTerraformStateVersion(ctx, p.Env)
	if err != nil {
		return p.toolError(err)
	}
	if err := now.recordState(read); err != nil {
		return p.toolError(err)
	}
	if changed, why := now.changedSince(plan.Fingerprint); len(changed) > 0 {
		return planStaleError(plan, changed, nil, why)
	}
	return nil
}
