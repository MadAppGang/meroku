package main

// terraform_resolve.go decides which Terraform binary runs for an environment.
// An operation (one deploy, destroy, sync, generate, menu action or web
// request) resolves an environment once and keeps the result: every
// Terraform child of that operation runs the same binary.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v2"

	"madappgang.com/meroku/tfinstall"
)

// terraformStateReadTimeout bounds one read of the state object.
const terraformStateReadTimeout = 30 * time.Second

// terraformKeyFileEnv names an armored public key used instead of the
// HashiCorp key built into meroku.
const terraformKeyFileEnv = "MEROKU_TERRAFORM_PGP_KEY_FILE"

// terraformEnvRef names an environment an entry point has already loaded.
type terraformEnvRef struct {
	ProjectRoot string
	EnvName     string
	Env         Env
}

// terraformResolution is the Terraform an operation runs for one
// environment, and the facts it was chosen from.
type terraformResolution struct {
	EnvName string
	EnvDir  string // <EvalSymlinks(project root)>/env/<name>
	Env     Env    // the YAML as read; the guard reads the state with it
	Backend terraformBackend
	State   stateVersionRead
	Need    terraformNeed
	Floor   string
	Install tfinstall.Result

	// probe is the directory and environment the PATH binary was asked in;
	// the guard asks it again in the same place.
	probe tfinstall.Request
}

// terraformOperation holds the resolutions of one operation. Nothing removes
// a resolution from it; a new operation starts empty.
type terraformOperation struct {
	mu      sync.Mutex
	entries map[terraformOperationKey]*terraformOperationEntry
}

type terraformOperationKey struct {
	envDir    string
	workspace string
}

// terraformOperationEntry is one resolution, finished or in progress, so
// concurrent callers of one operation share one state read and one
// installer call.
type terraformOperationEntry struct {
	done chan struct{}
	res  terraformResolution
	err  error
}

func newTerraformOperation() *terraformOperation {
	return &terraformOperation{entries: map[terraformOperationKey]*terraformOperationEntry{}}
}

// foregroundTerraformOperation is the operation of every call whose context
// carries none. It is never nil.
var foregroundTerraformOperation atomic.Pointer[terraformOperation]

func init() {
	foregroundTerraformOperation.Store(newTerraformOperation())
}

// beginTerraformOperation replaces the foreground operation with a new,
// empty one and returns it.
func beginTerraformOperation() *terraformOperation {
	op := newTerraformOperation()
	foregroundTerraformOperation.Store(op)
	return op
}

type terraformOperationCtxKey struct{}

// withTerraformOperation makes op the operation of every call made with the
// returned context.
func withTerraformOperation(ctx context.Context, op *terraformOperation) context.Context {
	return context.WithValue(ctx, terraformOperationCtxKey{}, op)
}

// terraformOperationFor is ctx's operation, else the foreground one.
func terraformOperationFor(ctx context.Context) *terraformOperation {
	if ctx != nil {
		if op, ok := ctx.Value(terraformOperationCtxKey{}).(*terraformOperation); ok && op != nil {
			return op
		}
	}
	return foregroundTerraformOperation.Load()
}

// withRequestTerraformOperation gives every request an operation of its own,
// so a request never reads, fills or replaces another operation's
// resolutions.
func withRequestTerraformOperation(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := withTerraformOperation(r.Context(), newTerraformOperation())
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// held returns the finished resolution for key, if there is one.
func (op *terraformOperation) held(key terraformOperationKey) (terraformResolution, bool) {
	op.mu.Lock()
	e, ok := op.entries[key]
	op.mu.Unlock()
	if !ok {
		return terraformResolution{}, false
	}
	select {
	case <-e.done:
		if e.err == nil {
			return e.res, true
		}
	default:
	}
	return terraformResolution{}, false
}

// resolve returns the resolution held for key, or runs fn once for every
// concurrent caller and holds its result. A failed resolution is not held.
// fresh is true for the caller whose fn ran.
func (op *terraformOperation) resolve(ctx context.Context, key terraformOperationKey, fn func() (terraformResolution, error)) (res terraformResolution, fresh bool, err error) {
	for {
		op.mu.Lock()
		e, ok := op.entries[key]
		if !ok {
			e = &terraformOperationEntry{done: make(chan struct{})}
			op.entries[key] = e
			op.mu.Unlock()
			e.res, e.err = fn()
			if e.err != nil {
				op.mu.Lock()
				delete(op.entries, key)
				op.mu.Unlock()
			}
			close(e.done)
			return e.res, true, e.err
		}
		op.mu.Unlock()
		select {
		case <-e.done:
			if e.err == nil {
				return e.res, false, nil
			}
			// The other caller failed and its entry is gone: resolve again.
		case <-ctx.Done():
			return terraformResolution{}, false, ctx.Err()
		}
	}
}

// terraformEnvDirKey is the operation key of a project root and environment
// name: only the root is resolved through symlinks, so the key is the same
// before and after env/<name> exists.
func terraformEnvDirKey(root, name string) string {
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = root
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	return filepath.Join(abs, "env", name)
}

// terraformDirKey is the operation key of a directory a child runs in.
func terraformDirKey(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	if filepath.Base(filepath.Dir(abs)) == "env" {
		return terraformEnvDirKey(filepath.Dir(filepath.Dir(abs)), filepath.Base(abs))
	}
	return abs
}

func terraformKeyFor(envDir string) terraformOperationKey {
	return terraformOperationKey{envDir: envDir, workspace: os.Getenv("TF_WORKSPACE")}
}

// terraformLazyOutput receives the lines of a resolution made for a child
// whose operation did not resolve first.
var terraformLazyOutput io.Writer = os.Stderr

// terraformRefForEnv is the reference of a loaded environment, with the
// project root taken from env/<env> as seen from the working directory.
func terraformRefForEnv(e Env) terraformEnvRef {
	dir := envTerraformDir(e.Env)
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	return terraformEnvRef{ProjectRoot: filepath.Dir(filepath.Dir(abs)), EnvName: e.Env, Env: e}
}

// ensureTerraformForEnv makes sure the operation of ctx holds a resolution
// for ref's environment. A held resolution is returned with nothing printed;
// otherwise it checks both backend documents (only a mismatch that
// init -reconfigure repairs passes), resolves, and prints the resolution to
// out.
func ensureTerraformForEnv(ctx context.Context, ref terraformEnvRef, out io.Writer) (terraformResolution, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if out == nil {
		out = io.Discard
	}
	name := ref.EnvName
	if name == "" {
		name = ref.Env.Env
	}
	if name == "" {
		return terraformResolution{}, errors.New("terraform: no environment name given")
	}
	envDir := terraformEnvDirKey(ref.ProjectRoot, name)
	op := terraformOperationFor(ctx)
	key := terraformKeyFor(envDir)
	if res, ok := op.held(key); ok {
		return res, nil
	}
	res, _, err := op.resolve(ctx, key, func() (terraformResolution, error) {
		if err := terraformBackendAgreement(envDir, "init", ref.Env); err != nil {
			return terraformResolution{}, err
		}
		if err := terraformBackendAgreement(envDir, "plan", ref.Env); err != nil {
			var mismatch *terraformBackendMismatchError
			if !errors.As(err, &mismatch) || !mismatch.Reconfigure {
				return terraformResolution{}, err
			}
		}
		return resolveTerraform(ctx, name, envDir, ref.ProjectRoot, ref.Env, out)
	})
	return res, err
}

// terraformResolver resolves a directory from nothing, for a child of the
// given verb. A variable so tests can replace it.
var terraformResolver = terraformResolutionForDir

// terraformDirErrorKind says why a directory has no resolution.
type terraformDirErrorKind string

const (
	dirNotEnv terraformDirErrorKind = "not-env"
	dirNoYAML terraformDirErrorKind = "no-yaml"
)

// terraformDirError is a directory meroku cannot map to an environment.
type terraformDirError struct {
	Kind  terraformDirErrorKind
	Dir   string
	Tried []string
}

func (e *terraformDirError) Error() string {
	if e.Kind == dirNoYAML {
		return fmt.Sprintf("terraform: no %s.yaml for %s", filepath.Base(e.Dir), e.Dir)
	}
	return fmt.Sprintf("terraform: %s is not an environment directory (<project>/env/<name>)", e.Dir)
}

// terraformResolutionForDir is the default terraformResolver: dir must be
// <root>/env/<name>; the YAML is found under root and read without
// migration; the backend document of verb is checked before the state is
// read; then the environment is resolved, with lines to terraformLazyOutput.
func terraformResolutionForDir(ctx context.Context, dir, verb string) (terraformResolution, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return terraformResolution{}, &terraformDirError{Kind: dirNotEnv, Dir: dir}
	}
	if filepath.Base(filepath.Dir(abs)) != "env" {
		return terraformResolution{}, &terraformDirError{Kind: dirNotEnv, Dir: abs}
	}
	name := filepath.Base(abs)
	root := filepath.Dir(filepath.Dir(abs))
	found, tried := terraformEnvYAMLForRoot(root, name)
	if found == "" {
		return terraformResolution{}, &terraformDirError{Kind: dirNoYAML, Dir: abs, Tried: tried}
	}
	data, err := os.ReadFile(found)
	if err != nil {
		return terraformResolution{}, &terraformDirError{Kind: dirNoYAML, Dir: abs, Tried: tried}
	}
	var e Env
	if err := yaml.Unmarshal(data, &e); err != nil {
		return terraformResolution{}, fmt.Errorf("terraform: reading %s: %w", found, err)
	}
	applySessionIdentity(name, &e)
	if err := terraformBackendAgreement(abs, verb, e); err != nil {
		return terraformResolution{}, err
	}
	return resolveTerraform(ctx, name, terraformEnvDirKey(root, name), root, e, terraformLazyOutput)
}

// resolveTerraform runs the resolution steps: backend, workspace check,
// state read, needed version, floor, installer. Nothing is downloaded before
// the floor holds, and the only process it may start is the installer's
// version question.
func resolveTerraform(ctx context.Context, name, envDir, root string, e Env, out io.Writer) (terraformResolution, error) {
	res := terraformResolution{EnvName: name, EnvDir: envDir, Env: e}

	backend, err := terraformBackendFor(e, os.Getenv("TF_WORKSPACE"))
	if err != nil {
		return res, withTerraformEnvName(err, name)
	}
	res.Backend = backend

	if err := checkTerraformWorkspace(envDir); err != nil {
		return res, withTerraformEnvName(err, name)
	}

	readCtx, cancel := context.WithTimeout(ctx, terraformStateReadTimeout)
	read, err := readTerraformStateVersion(readCtx, e)
	cancel()
	if err != nil {
		return res, withTerraformEnvName(err, name)
	}
	if read.URL == "" {
		read.URL = backend.URL()
	}
	res.State = read

	need, err := terraformVersionNeeded(read, pinnedTerraformVersion)
	if err != nil {
		return res, withTerraformEnvName(err, name)
	}
	res.Need = need

	res.Floor = terraformFloorFor(e, envDir)
	if err := checkTerraformFloor(need.Version, res.Floor, name); err != nil {
		return res, err
	}

	printTerraformKeyFileWarning(out)

	inst, err := terraformInstaller()
	if err != nil {
		return res, &terraformInstallError{EnvName: name, Need: need, StateURL: read.URL, Err: err}
	}
	probeDir := root
	if fi, err := os.Stat(envDir); err == nil && fi.IsDir() {
		probeDir = envDir
	}
	req := tfinstall.Request{
		Version:  need.Version,
		ProbeDir: probeDir,
		ProbeEnv: terraformChildEnvironment(childEnv(), e, backend.Workspace),
	}
	printer := newTerraformResolutionPrinter(out, need.Version)
	printer.header = terraformResolutionHeader(res)
	req.Progress = printer.progress
	result, err := inst.Ensure(ctx, req)
	printer.finish()
	if err != nil {
		return res, &terraformInstallError{EnvName: name, Need: need, StateURL: read.URL, Err: err}
	}
	res.Install = result
	req.Progress = nil
	res.probe = req

	done := printer.downloadLinePrinted()
	printTerraformResolutionLines(out, res, done, done)
	return res, nil
}

// printTerraformKeyFileWarning says, while MEROKU_TERRAFORM_PGP_KEY_FILE is
// set, which key decides what meroku accepts as Terraform.
func printTerraformKeyFileWarning(out io.Writer) {
	file := os.Getenv(terraformKeyFileEnv)
	if file == "" {
		return
	}
	fps, err := terraformKeyFileFingerprints(file)
	if err != nil {
		fmt.Fprintf(out, "⚠️  %s is set: Terraform downloads are checked against the key in %s, not against HashiCorp's key built into meroku, and that file cannot be read as a key (%s). Whoever controls that file decides which Terraform meroku accepts.\n",
			terraformKeyFileEnv, file, redactSecrets(err.Error()))
		return
	}
	fmt.Fprintf(out, "⚠️  %s is set: Terraform downloads are checked against the key in %s (fingerprint %s), not against HashiCorp's key built into meroku. Whoever controls that file decides which Terraform meroku accepts.\n",
		terraformKeyFileEnv, file, joinFingerprints(fps))
}

// withTerraformEnvName fills the environment name of a state error that was
// raised from a YAML without an env field.
func withTerraformEnvName(err error, name string) error {
	var unreadable *terraformStateUnreadableError
	if errors.As(err, &unreadable) && unreadable.EnvName == "" {
		unreadable.EnvName = name
	}
	return err
}

// terraformBinaryInstaller is what resolution and the guard need of the
// installer.
type terraformBinaryInstaller interface {
	Ensure(ctx context.Context, r tfinstall.Request) (tfinstall.Result, error)
	Reprobe(ctx context.Context, b tfinstall.Binary, r tfinstall.Request) error
}

// terraformInstaller returns the installer of this process. A variable so
// tests can replace it.
var terraformInstaller = defaultTerraformInstaller

var processTerraformInstaller struct {
	mu   sync.Mutex
	inst *tfinstall.Installer
	key  string // the key file it was built with and the SHA-256 of its content
}

// defaultTerraformInstaller builds the process's installer once, with the
// cache directory and, when MEROKU_TERRAFORM_PGP_KEY_FILE is set, the key in
// that file. A failure is not kept, so a corrected key file or cache
// directory is picked up by the next call.
func defaultTerraformInstaller() (terraformBinaryInstaller, error) {
	keyFile := os.Getenv(terraformKeyFileEnv)
	var keyData []byte
	key := ""
	if keyFile != "" {
		data, err := os.ReadFile(keyFile)
		if err != nil {
			return nil, &terraformKeyFileError{File: keyFile, Err: err}
		}
		keyData = data
		sum := sha256.Sum256(data)
		// Keyed on the content too, so the installer always checks against
		// the key the warning was printed from.
		key = keyFile + "\x00" + hex.EncodeToString(sum[:])
	}
	processTerraformInstaller.mu.Lock()
	defer processTerraformInstaller.mu.Unlock()
	if processTerraformInstaller.inst != nil && processTerraformInstaller.key == key {
		return processTerraformInstaller.inst, nil
	}
	cacheDir, err := terraformCacheDir()
	if err != nil {
		return nil, err
	}
	opts := tfinstall.Options{CacheDir: cacheDir, UserAgent: "meroku/" + version}
	if keyFile != "" {
		opts.Keyring = keyData
	}
	inst, err := tfinstall.New(opts)
	if err != nil {
		if keyFile != "" {
			return nil, &terraformKeyFileError{File: keyFile, Err: err}
		}
		return nil, err
	}
	processTerraformInstaller.inst = inst
	processTerraformInstaller.key = key
	return inst, nil
}

// terraformCacheDir is the root of meroku's Terraform cache:
// <os.UserCacheDir()>/meroku/terraform. A variable so tests can replace it.
var terraformCacheDir = func() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", &tfinstall.CacheError{
			Path: "the user cache directory",
			Err:  fmt.Errorf("%w; set HOME or XDG_CACHE_HOME", err),
		}
	}
	return filepath.Join(base, "meroku", "terraform"), nil
}

// terraformKeyFileError is a key file that cannot be read or holds no usable
// public key. meroku does not fall back to its built-in key.
type terraformKeyFileError struct {
	File string
	Err  error
}

func (e *terraformKeyFileError) Error() string {
	return fmt.Sprintf("%s=%s: %v", terraformKeyFileEnv, e.File, e.Err)
}

func (e *terraformKeyFileError) Unwrap() error { return e.Err }

// terraformInstallError is an installer failure with the environment and the
// need it was asked for, so the printed text can name both.
type terraformInstallError struct {
	EnvName  string
	Need     terraformNeed
	StateURL string
	Err      error
}

func (e *terraformInstallError) Error() string {
	return fmt.Sprintf("terraform %s for %s: %v", e.Need.Version, e.EnvName, e.Err)
}

func (e *terraformInstallError) Unwrap() error { return e.Err }
