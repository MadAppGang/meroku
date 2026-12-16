package main

// terraform_upgrade.go raises an environment's state to a newer Terraform
// version, on the user's explicit command. It is the only code that changes
// the version stamped in a state: it holds the state lock itself, pushes the
// same state with the serial raised by one through the target Terraform
// (which stamps its own version), and checks the result.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/charmbracelet/huh"
	"gopkg.in/yaml.v2"

	"madappgang.com/meroku/tfinstall"
)

// terraformUpgradeLockReleaseTimeout bounds the release of the upgrade's own
// lock, which runs after errors, signals and a cancelled context too.
const terraformUpgradeLockReleaseTimeout = 15 * time.Second

// terraformUpgradeExitUnconfirmed is the exit code of an upgrade whose push
// was started and whose result is not a verified success.
const terraformUpgradeExitUnconfirmed = 3

// errTerraformUpgradeNotConfirmed is an upgrade answered No, or run without
// a terminal and without --yes.
var errTerraformUpgradeNotConfirmed = errors.New("meroku terraform upgrade was not confirmed")

// errStateLockExists is a conditional create of the lock object that found
// one already there.
var errStateLockExists = errors.New("a state lock exists")

// terraformUpgradeRefusedReason says where an upgrade stopped before its push.
type terraformUpgradeRefusedReason string

const (
	backupNotIgnored terraformUpgradeRefusedReason = "backup-not-ignored"
	locked           terraformUpgradeRefusedReason = "locked"
	lockNotTaken     terraformUpgradeRefusedReason = "lock-not-taken"
	stateChanged     terraformUpgradeRefusedReason = "state-changed"
	backupNotWritten terraformUpgradeRefusedReason = "backup-not-written"
	targetChanged    terraformUpgradeRefusedReason = "target-changed"
	pushNotStarted   terraformUpgradeRefusedReason = "push-not-started"
)

// terraformUpgradeRefusedError is an upgrade that stopped at the backup
// destination, its lock, the read under the lock or its backup. The push was
// never started, so the state object is as it was.
type terraformUpgradeRefusedError struct {
	EnvName string
	Reason  terraformUpgradeRefusedReason
	// Lock is the lock found at the key (locked).
	Lock stateLock
	// Shown is the state the question showed; Found what the read under the
	// lock returned (stateChanged).
	Shown, Found stateVersionRead
	// BackupPath is the backup file the refusal is about.
	BackupPath string
	// LockURL is the lock object (lockNotTaken).
	LockURL string
	// InitWith is the Terraform version this run's init used, when the
	// refusal came after it: the state was not written, but the directory's
	// .terraform was initialised.
	InitWith string
	Err      error
}

// Error is the refusal's text, with what init left in the directory when it
// had run.
func (e *terraformUpgradeRefusedError) Error() string {
	text := e.reason()
	if e.InitWith != "" {
		text += fmt.Sprintf(" The state was not written; env/%s/.terraform was initialised with Terraform %s by this run.", e.EnvName, e.InitWith)
	}
	return text
}

func (e *terraformUpgradeRefusedError) reason() string {
	cause := ""
	if e.Err != nil {
		cause = redactSecrets(e.Err.Error())
	}
	switch e.Reason {
	case backupNotIgnored:
		dir := filepath.Dir(e.BackupPath)
		return fmt.Sprintf("%s is not ignored by git, and the backup holds the full state, secrets included. "+
			"Add a line with * to %s (or ignore .meroku/ in the project), then run the upgrade again. Nothing was changed.",
			e.BackupPath, filepath.Join(dir, ".gitignore"))
	case locked:
		return fmt.Sprintf("%s's state is locked (%s, %s, %s). Nothing was changed. Run the upgrade when no deploy is running.",
			e.EnvName, e.Lock.Who, e.Lock.Created, e.Lock.Operation)
	case lockNotTaken:
		return fmt.Sprintf("meroku could not lock %s's state (%s): %s. Nothing was changed.", e.EnvName, e.LockURL, cause)
	case stateChanged:
		now := ""
		switch {
		case e.Err != nil:
			now = "unreadable: " + cause
		case !e.Found.Exists:
			now = "gone"
		case e.Found.Empty:
			now = "empty"
		default:
			now = fmt.Sprintf("at Terraform %s, serial %d", e.Found.Version, e.Found.Serial)
		}
		if e.Err == nil && e.Found.Exists && !e.Found.Empty && e.Found.Version == e.Shown.Version && e.Found.Serial == e.Shown.Serial && e.Found.Lineage != e.Shown.Lineage {
			now = fmt.Sprintf("at Terraform %s, serial %d, but with lineage %s instead of %s: another state replaced it", e.Found.Version, e.Found.Serial, e.Found.Lineage, e.Shown.Lineage)
		}
		return fmt.Sprintf("%s's state changed after you were asked: it was at Terraform %s, serial %d, and is now %s. Nothing was written. Run the upgrade again.",
			e.EnvName, e.Shown.Version, e.Shown.Serial, now)
	case backupNotWritten:
		return fmt.Sprintf("meroku could not save %s's state to %s: %s. Nothing was changed.", e.EnvName, filepath.Dir(e.BackupPath), cause)
	case targetChanged:
		return fmt.Sprintf("The Terraform binary for the upgrade of %s is no longer the one meroku checked: %s. Nothing was written. Run the upgrade again.", e.EnvName, cause)
	case pushNotStarted:
		return fmt.Sprintf("Terraform could not be started for the push of %s's state: %s. Nothing was written.", e.EnvName, cause)
	}
	return fmt.Sprintf("meroku terraform upgrade of %s stopped: %s. Nothing was changed.", e.EnvName, cause)
}

func (e *terraformUpgradeRefusedError) Unwrap() error { return e.Err }

// terraformUpgradeUnconfirmedError is an upgrade whose push was started and
// whose result is not a verified success (exit 3).
type terraformUpgradeUnconfirmedError struct {
	EnvName     string
	URL         string
	Target      string
	Found       string // the version read afterwards; "" when nothing was read
	OldSerial   int64
	FoundSerial int64
	Backup      string
	Output      string // Terraform's last lines
	// Cause says what happened: "terraform exited 1", "interrupted", what
	// was read, or why the read failed.
	Cause string
	Err   error
}

func (e *terraformUpgradeUnconfirmedError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "The upgrade of %s to Terraform %s was started and meroku cannot confirm it: %s; expected Terraform %s, the same lineage, and a serial above %d.\n",
		e.EnvName, e.Target, e.Cause, e.Target, e.OldSerial)
	if out := strings.TrimSpace(e.Output); out != "" {
		b.WriteString(redactSecrets(out))
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "The state may have changed. Look at it before the next deploy: meroku terraform version %s\n", e.EnvName)
	fmt.Fprintf(&b, "The state as it was before the upgrade is saved at %s.", e.Backup)
	return b.String()
}

func (e *terraformUpgradeUnconfirmedError) Unwrap() error { return e.Err }

// terraformUpgradeOptions are the command line of meroku terraform upgrade.
type terraformUpgradeOptions struct {
	Root    string // project root
	EnvName string
	Target  string // "" means pinnedTerraformVersion
	Yes     bool
	Out     io.Writer
}

// terraformUpgradeInteractive reports a person at a terminal. A variable so
// tests can replace it.
var terraformUpgradeInteractive = interactiveTerminal

// terraformUpgradeConfirm asks the question on the terminal, default No. A
// variable so tests can replace it.
var terraformUpgradeConfirm = func(question string) (bool, error) {
	ok := false
	err := huh.NewConfirm().
		Title(question).
		Affirmative("Yes, upgrade").
		Negative("No").
		Value(&ok).
		Run()
	return ok, err
}

// terraformChildNotStartedError is a Terraform child that was never started
// (missing executable, a context already done): it wrote nothing.
type terraformChildNotStartedError struct{ Err error }

func (e *terraformChildNotStartedError) Error() string {
	return "terraform could not be started: " + e.Err.Error()
}

func (e *terraformChildNotStartedError) Unwrap() error { return e.Err }

// runTerraformUpgradeCommand runs a Terraform child of the upgrade and
// returns its combined output. A child that never started is
// *terraformChildNotStartedError. A variable so tests can replace it.
var runTerraformUpgradeCommand = func(cmd *exec.Cmd) ([]byte, error) {
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Start(); err != nil {
		return nil, &terraformChildNotStartedError{Err: err}
	}
	err := cmd.Wait()
	return buf.Bytes(), err
}

// gitBackupIgnored asks git whether p is ignored in the work tree around
// root. checked is false only when git is not installed or git itself says
// root is not in a repository: there is nothing to commit the file into. A
// git that fails for any other reason (ownership, configuration) cannot
// confirm that p is ignored, so the answer is checked and not ignored. A
// variable so tests can replace it.
var gitBackupIgnored = func(root, p string) (checked, ignored bool) {
	if _, err := exec.LookPath("git"); err != nil {
		return false, false
	}
	var stderr bytes.Buffer
	revParse := exec.Command("git", "-C", root, "rev-parse", "--is-inside-work-tree")
	revParse.Stderr = &stderr
	inside, err := revParse.Output()
	if err != nil {
		if strings.Contains(strings.ToLower(stderr.String()), "not a git repository") {
			return false, false
		}
		return true, false
	}
	if strings.TrimSpace(string(inside)) != "true" {
		return true, false
	}
	return true, exec.Command("git", "-C", root, "check-ignore", "-q", p).Run() == nil
}

// stateLockWriter creates the lock object at stateLockKey(e) only when none
// exists (PutObject with If-None-Match: *) and returns its ETag. An object
// already there is errStateLockExists. A variable so tests can replace it.
var stateLockWriter = func(ctx context.Context, e Env, body []byte) (string, error) {
	client, err := stateBucketClient(ctx, e)
	if err != nil {
		return "", err
	}
	out, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(e.StateBucket),
		Key:         aws.String(stateLockKey(e)),
		Body:        bytes.NewReader(body),
		ContentType: aws.String("application/json"),
		IfNoneMatch: aws.String("*"),
	})
	if err != nil {
		return "", classifyLockCreateError(err)
	}
	return aws.ToString(out.ETag), nil
}

// classifyLockCreateError maps a conditional create's refusal (412, or 409
// for a concurrent attempt) to errStateLockExists.
func classifyLockCreateError(err error) error {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "PreconditionFailed", "ConditionalRequestConflict":
			return errStateLockExists
		}
	}
	var respErr *awshttp.ResponseError
	if errors.As(err, &respErr) {
		switch respErr.HTTPStatusCode() {
		case 409, 412:
			return errStateLockExists
		}
	}
	return err
}

// terraformUpgradeLockDocument is the lock document meroku writes: the seven
// fields Terraform writes, in its order.
type terraformUpgradeLockDocument struct {
	ID        string
	Operation string
	Info      string
	Who       string
	Version   string
	Created   string
	Path      string
}

// newLockID is a random (version 4) UUID, as Terraform's lock IDs are.
func newLockID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("meroku-%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func newTerraformUpgradeLock(target, path string) terraformUpgradeLockDocument {
	host, _ := os.Hostname()
	exe := "meroku"
	if p, err := os.Executable(); err == nil {
		exe = filepath.Base(p)
	}
	name := os.Getenv("USER")
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	return terraformUpgradeLockDocument{
		ID:        newLockID(),
		Operation: merokuLockOperation,
		Info:      merokuLockInfo(os.Getpid(), host, exe),
		Who:       name + "@" + host,
		Version:   target,
		Created:   time.Now().UTC().Format(time.RFC3339Nano),
		Path:      path,
	}
}

// readTerraformStateObject reads e's state object and decodes it as
// readTerraformStateVersion does, returning the bytes too.
func readTerraformStateObject(ctx context.Context, e Env) ([]byte, stateVersionRead, error) {
	var data []byte
	reader := eventsRemoteStateReader
	captured := func(ctx context.Context, e Env) ([]byte, error) {
		b, err := reader(ctx, e)
		data = b
		return b, err
	}
	read, err := decodeTerraformStateVersion(ctx, e, captured)
	return data, read, err
}

// raiseTerraformStateSerial returns data with the top-level serial replaced
// by serial+1. Every other byte stays as it was.
func raiseTerraformStateSerial(data []byte) ([]byte, int64, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, 0, errors.New("the state is not a JSON object")
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, 0, err
		}
		key, _ := keyTok.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, 0, err
		}
		if key != "serial" {
			continue
		}
		end := int(dec.InputOffset())
		start := end - len(raw)
		if start < 0 || !bytes.Equal(data[start:end], raw) {
			return nil, 0, errors.New("could not locate the serial in the state")
		}
		n, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil {
			return nil, 0, fmt.Errorf("the state's serial %s is not an integer", raw)
		}
		out := make([]byte, 0, len(data)+2)
		out = append(out, data[:start]...)
		out = append(out, strconv.FormatInt(n+1, 10)...)
		out = append(out, data[end:]...)
		return out, n, nil
	}
	return nil, 0, errors.New("the state has no serial")
}

// terraformLoadEnvForCLI reads name's YAML under root, without migration and
// without writing anything.
func terraformLoadEnvForCLI(root, name string) (Env, error) {
	found, tried := terraformEnvYAMLForRoot(root, name)
	if found == "" {
		return Env{}, &terraformDirError{Kind: dirNoYAML, Dir: filepath.Join(root, "env", name), Tried: tried}
	}
	data, err := os.ReadFile(found)
	if err != nil {
		return Env{}, &terraformDirError{Kind: dirNoYAML, Dir: filepath.Join(root, "env", name), Tried: tried}
	}
	var e Env
	if err := yaml.Unmarshal(data, &e); err != nil {
		return Env{}, fmt.Errorf("terraform: reading %s: %w", found, err)
	}
	return e, nil
}

// terraformAgreementBothDocuments checks main.tf and .terraform against the
// YAML. allowReconfigure lets a mismatch that init -reconfigure repairs pass.
func terraformAgreementBothDocuments(envDir string, e Env, allowReconfigure bool) error {
	if err := terraformBackendAgreement(envDir, "init", e); err != nil {
		return err
	}
	if err := terraformBackendAgreement(envDir, "plan", e); err != nil {
		var mismatch *terraformBackendMismatchError
		if allowReconfigure && errors.As(err, &mismatch) && mismatch.Reconfigure {
			return nil
		}
		return err
	}
	return nil
}

// terraformUpgradeLockReadTimeout bounds a read of the lock object outside
// the locked sequence.
const terraformUpgradeLockReadTimeout = 30 * time.Second

// terraformUpgradeReadLock reads the lock object with a bounded context.
func terraformUpgradeReadLock(ctx context.Context, e Env) (stateLock, bool, error) {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terraformUpgradeLockReadTimeout)
	defer cancel()
	return stateLockReader(readCtx, e)
}

// terraformUpgradeRemoveAmbiguousLock handles a lock create whose answer
// leaves open whether this attempt's object was stored: an error other than
// "a lock exists", or "a lock exists" after an SDK retry of a request S3 had
// already stored. If the object at the key carries this attempt's ID, it is
// removed conditionally on the object just read. It returns the lock found
// (when it is another's), whether it was this attempt's, and a line to
// print when the lock may be left. hint is the manual removal command.
func terraformUpgradeRemoveAmbiguousLock(e Env, id string, hint func(id string) string) (found stateLock, own bool, note string) {
	found, held, err := terraformUpgradeReadLock(context.Background(), e)
	switch {
	case err != nil:
		return stateLock{}, false, fmt.Sprintf("⚠️  meroku could not check whether its lock (ID %s) was stored at s3://%s/%s: %s. If it is there, remove it with: %s",
			id, e.StateBucket, stateLockKey(e), redactSecrets(err.Error()), hint(id))
	case !held:
		return stateLock{}, false, ""
	case found.ID != id:
		return found, false, ""
	}
	releaseCtx, cancel := context.WithTimeout(context.Background(), terraformUpgradeLockReleaseTimeout)
	defer cancel()
	if err := stateLockRemover(releaseCtx, e, found.ETag); err != nil && !errors.Is(err, errStateLockChanged) {
		return stateLock{}, true, fmt.Sprintf("⚠️  meroku's lock (ID %s) was stored at s3://%s/%s and could not be removed: %s. Remove it with: %s",
			id, e.StateBucket, stateLockKey(e), redactSecrets(err.Error()), hint(id))
	}
	return stateLock{}, true, ""
}

// terraformUpgradeInitialisedBackend checks the backend init recorded in
// envDir (override files included) against the YAML, and the selected
// workspace against the resolved one. Unlike elsewhere the record must
// exist: the push runs with -lock=false and takes its backend from a copy of
// this record (terraformUpgradePushDataDir).
func terraformUpgradeInitialisedBackend(envDir string, e Env) error {
	if err := checkTerraformWorkspace(envDir); err != nil {
		return withTerraformEnvName(err, filepath.Base(envDir))
	}
	if err := backendAgreementOtherFiles(envDir, e); err != nil {
		return err
	}
	// The push runs with -lock=false, so the backend it writes to must be
	// the recorded one, not whatever main.tf would give a later init.
	if _, err := os.Stat(filepath.Join(envDir, ".terraform", "terraform.tfstate")); err != nil {
		return fmt.Errorf("terraform init left no backend record (env/%s/.terraform/terraform.tfstate): %v. Nothing was written to the state", filepath.Base(envDir), err)
	}
	return backendAgreementSaved(envDir, e)
}

// terraformUpgradePushDataDir copies the backend record of envDir (and the
// module manifest Terraform needs to load main.tf) into a new private
// directory and checks the copied record against the YAML. Used as the push's
// TF_DATA_DIR, it pins the backend the push writes to: a backend block in
// main.tf that no longer matches the record makes Terraform refuse before
// writing. The caller removes the directory.
func terraformUpgradePushDataDir(envDir string, e Env) (string, error) {
	name := filepath.Base(envDir)
	recordPath := filepath.Join(envDir, ".terraform", "terraform.tfstate")
	record, err := os.ReadFile(recordPath)
	if err != nil {
		return "", fmt.Errorf("reading the backend record env/%s/.terraform/terraform.tfstate: %v. Nothing was written to the state", name, err)
	}
	where := filepath.ToSlash(filepath.Join("env", name, ".terraform", "terraform.tfstate"))
	if err := compareBackend(envDir, where, parseSavedBackend(record), e); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "meroku-upgrade-")
	if err != nil {
		return "", fmt.Errorf("creating a data directory for the push: %v. Nothing was written to the state", err)
	}
	fail := func(err error) (string, error) {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("preparing the data directory for the push: %v. Nothing was written to the state", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "terraform.tfstate"), record, 0o600); err != nil {
		return fail(err)
	}
	manifest, err := os.ReadFile(filepath.Join(envDir, ".terraform", "modules", "modules.json"))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fail(err)
	default:
		if err := os.MkdirAll(filepath.Join(dir, "modules"), 0o700); err != nil {
			return fail(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "modules", "modules.json"), manifest, 0o600); err != nil {
			return fail(err)
		}
	}
	return dir, nil
}

// terraformBinaryVerifier is the part of the installer that checks a
// resolved binary again just before a write relies on it.
type terraformBinaryVerifier interface {
	Verify(ctx context.Context, b tfinstall.Binary, r tfinstall.Request) error
}

// terraformUpgradeVerifyTarget checks the upgrade's target binary again
// immediately before the push: the cache entry against its install record,
// or a PATH binary's version by asking it again.
func terraformUpgradeVerifyTarget(ctx context.Context, inst terraformBinaryInstaller, b tfinstall.Binary, r tfinstall.Request) error {
	if v, ok := inst.(terraformBinaryVerifier); ok {
		return v.Verify(ctx, b, r)
	}
	return inst.Reprobe(ctx, b, r)
}

// terraformUpgradeHintEnv is the environment a pasted Terraform command
// needs to address the same state as the upgrade.
func terraformUpgradeHintEnv(e Env, workspace string) []string {
	var env []string
	if e.AWSProfile != "" {
		env = append(env, "AWS_PROFILE="+e.AWSProfile)
	}
	if e.Region != "" {
		env = append(env, "AWS_REGION="+e.Region, "AWS_DEFAULT_REGION="+e.Region)
	}
	if workspace != "" {
		env = append(env, "TF_WORKSPACE="+workspace)
	}
	return env
}

// terraformUpgradeBackupName is <env>-<YYYYMMDD-HHMMSS>[-n].tfstate.
func terraformUpgradeBackupName(dir, env string, at time.Time, n int) string {
	base := fmt.Sprintf("%s-%s", env, at.Format("20060102-150405"))
	if n > 1 {
		base = fmt.Sprintf("%s-%d", base, n)
	}
	return filepath.Join(dir, base+".tfstate")
}

// prepareTerraformUpgradeBackupDir creates .meroku/terraform-upgrade (0700)
// with a .gitignore holding * when there is none.
func prepareTerraformUpgradeBackupDir(root string) (string, error) {
	meroku, err := ensureMerokuDir(root)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(meroku, "terraform-upgrade")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("creating %s: %w", dir, err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("checking %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		// The directory holds full states, secrets included: only its owner
		// may list or enter it.
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", fmt.Errorf("restricting %s to its owner: %w", dir, err)
		}
	}
	ignore := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(ignore); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(ignore, []byte("*\n"), 0o644); err != nil {
			return "", fmt.Errorf("writing %s: %w", ignore, err)
		}
	}
	return dir, nil
}

// writeTerraformUpgradeBackup writes data to the first free backup name,
// never over an existing file, asking git about each name it would create.
// first is the name the destination check already asked about.
func writeTerraformUpgradeBackup(root, dir, env string, at time.Time, first string, data []byte) (string, *terraformUpgradeRefusedError) {
	for n := 1; ; n++ {
		p := terraformUpgradeBackupName(dir, env, at, n)
		if _, err := os.Lstat(p); err == nil {
			continue
		}
		if p != first {
			if checked, ignored := gitBackupIgnored(root, p); checked && !ignored {
				return "", &terraformUpgradeRefusedError{EnvName: env, Reason: backupNotIgnored, BackupPath: p}
			}
		}
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", &terraformUpgradeRefusedError{EnvName: env, Reason: backupNotWritten, BackupPath: p, Err: err}
		}
		_, werr := f.Write(data)
		serr := f.Sync()
		cerr := f.Close()
		if werr = errors.Join(werr, serr, cerr); werr != nil {
			_ = os.Remove(p)
			return "", &terraformUpgradeRefusedError{EnvName: env, Reason: backupNotWritten, BackupPath: p, Err: werr}
		}
		return p, nil
	}
}

// runTerraformUpgrade is meroku terraform upgrade <env> [version] [--yes].
// It returns nil for an upgrade that was verified and for nothing to do,
// *terraformUpgradeUnconfirmedError when the push was started and not
// confirmed, and any other error for a refusal before the push.
func runTerraformUpgrade(ctx context.Context, o terraformUpgradeOptions) (retErr error) {
	out := o.Out
	if out == nil {
		out = os.Stdout
	}
	name := o.EnvName
	target := strings.TrimPrefix(o.Target, "v")
	if target == "" {
		target = pinnedTerraformVersion
	}

	// 1. Target, YAML, backend, workspace, main.tf, backend agreement.
	if !terraformVersionIsPlainRelease(target) {
		return fmt.Errorf("%w: %s", errTerraformUpgradeTargetNotStable, target)
	}
	e, err := terraformLoadEnvForCLI(o.Root, name)
	if err != nil {
		return err
	}
	backend, err := terraformBackendFor(e, os.Getenv("TF_WORKSPACE"))
	if err != nil {
		return withTerraformEnvName(err, name)
	}
	envDir := terraformEnvDirKey(o.Root, name)
	if err := checkTerraformWorkspace(envDir); err != nil {
		return withTerraformEnvName(err, name)
	}
	if fi, err := os.Stat(filepath.Join(envDir, "main.tf")); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("env/%s/main.tf does not exist, so there is no configuration to run Terraform with. Run meroku generate %s, then run the upgrade again. Nothing was changed.", name, name)
	}
	if err := terraformAgreementBothDocuments(envDir, e, true); err != nil {
		return err
	}
	floor := terraformFloorFor(e, envDir)
	if err := checkTerraformUpgradeTarget("", target, floor, name); err != nil {
		return err
	}

	// 2. The read before the question, without a lock.
	readCtx, cancel := context.WithTimeout(ctx, terraformStateReadTimeout)
	shown, err := readTerraformStateVersion(readCtx, e)
	cancel()
	if err != nil {
		return withTerraformEnvName(err, name)
	}
	if shown.URL == "" {
		shown.URL = backend.URL()
	}
	if !shown.Exists || shown.Empty {
		fmt.Fprintf(out, "%s has no state yet, so there is nothing to upgrade; the first deploy will use Terraform %s.\n", name, pinnedTerraformVersion)
		return nil
	}
	if err := checkTerraformUpgradeTarget(shown.Version, target, floor, name); err != nil {
		if errors.Is(err, errTerraformAlreadyAtVersion) {
			fmt.Fprintf(out, "%s's state is already at Terraform %s. Nothing was changed.\n", name, target)
			return nil
		}
		return err
	}

	// 3. The question. No lock is held while a person decides.
	fmt.Fprintf(out, "Upgrade %s's state (%s) from Terraform %s to %s (serial %d).\n", name, shown.URL, shown.Version, target, shown.Serial)
	fmt.Fprintf(out, "After this, every machine and every CI job that runs Terraform on %s needs Terraform %s. meroku installs it by itself; other tools do not. meroku cannot lower it again.\n", name, target)
	if !o.Yes {
		if !terraformUpgradeInteractive() {
			return errTerraformUpgradeNotConfirmed
		}
		ok, err := terraformUpgradeConfirm(fmt.Sprintf("Upgrade %s to Terraform %s?", name, target))
		if err != nil || !ok {
			return errTerraformUpgradeNotConfirmed
		}
	}

	// 4. The backup destination, checked with git before anything is locked.
	backupDir, err := prepareTerraformUpgradeBackupDir(o.Root)
	if err != nil {
		return &terraformUpgradeRefusedError{EnvName: name, Reason: backupNotWritten, BackupPath: filepath.Join(o.Root, ".meroku", "terraform-upgrade", "x"), Err: err}
	}
	startedAt := time.Now()
	firstBackup := ""
	for n := 1; ; n++ {
		p := terraformUpgradeBackupName(backupDir, name, startedAt, n)
		if _, err := os.Lstat(p); err != nil {
			firstBackup = p
			break
		}
	}
	if checked, ignored := gitBackupIgnored(o.Root, firstBackup); checked && !ignored {
		return &terraformUpgradeRefusedError{EnvName: name, Reason: backupNotIgnored, BackupPath: firstBackup}
	}

	// A lock already there is a refusal before init touches the directory:
	// a deploy holding it may be running in env/<env>.
	if found, held, err := terraformUpgradeReadLock(ctx, e); err == nil && held {
		return &terraformUpgradeRefusedError{EnvName: name, Reason: locked, Lock: found, LockURL: "s3://" + e.StateBucket + "/" + stateLockKey(e), Err: errStateLockExists}
	}

	// 5. The target binary, then init with it.
	printTerraformKeyFileWarning(out)
	inst, err := terraformInstaller()
	if err != nil {
		return &terraformInstallError{EnvName: name, Need: terraformNeed{Version: target, Reason: terraformNeedState}, StateURL: shown.URL, Err: err}
	}
	req := tfinstall.Request{
		Version:  target,
		ProbeDir: envDir,
		ProbeEnv: terraformChildEnvironment(childEnv(), e, backend.Workspace),
	}
	printer := newTerraformResolutionPrinter(out, target)
	req.Progress = printer.progress
	result, err := inst.Ensure(ctx, req)
	printer.finish()
	if err != nil {
		return &terraformInstallError{EnvName: name, Need: terraformNeed{Version: target, Reason: terraformNeedState}, StateURL: shown.URL, Err: err}
	}
	printer.printSource(name, result)
	bin := result.Binary.Path

	unlockHint := func(id string) string {
		return terraformShellCommand(envDir, terraformUpgradeHintEnv(e, backend.Workspace), bin, "force-unlock", id)
	}

	initArgs := terraformInitArgs(envDir, e, []string{"init", "-input=false"})
	initCmd, err := newTerraformCmdWithBinary(ctx, tfState, envDir, bin, e, initArgs...)
	if err != nil {
		return err
	}
	if initOut, err := runTerraformUpgradeCommand(initCmd); err != nil {
		return fmt.Errorf("terraform init with Terraform %s failed in env/%s: %v. Nothing was written to the state.\n%s",
			target, name, err, redactSecrets(lastLines(string(initOut), 20)))
	}
	// The backend init recorded is the one the push will use, override files
	// included: it must be the YAML's state, in the resolved workspace.
	if err := terraformUpgradeInitialisedBackend(envDir, e); err != nil {
		return err
	}

	// 6. The lock. From here on every exit releases it.
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	lockURL := "s3://" + e.StateBucket + "/" + stateLockKey(e)
	doc := newTerraformUpgradeLock(target, e.StateBucket+"/"+backend.Key)
	body, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	etag, err := stateLockWriter(sigCtx, e, body)
	if err != nil {
		// The create may have reached S3 even though its answer was lost, and
		// an SDK retry of it then finds that object as "a lock exists": a
		// lock with this attempt's ID is this attempt's, and is removed.
		found, own, note := terraformUpgradeRemoveAmbiguousLock(e, doc.ID, unlockHint)
		if note != "" {
			fmt.Fprintln(out, note)
		}
		if errors.Is(err, errStateLockExists) && !own {
			return &terraformUpgradeRefusedError{EnvName: name, Reason: locked, Lock: found, LockURL: lockURL, InitWith: target, Err: err}
		}
		return &terraformUpgradeRefusedError{EnvName: name, Reason: lockNotTaken, LockURL: lockURL, InitWith: target, Err: err}
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), terraformUpgradeLockReleaseTimeout)
		defer cancel()
		if err := stateLockRemover(releaseCtx, e, etag); err != nil {
			if errors.Is(err, errStateLockChanged) {
				fmt.Fprintf(out, "⚠️  meroku could not remove its lock on %s's state (%s, ID %s): the lock there is no longer the one meroku wrote; it was left in place\n",
					name, lockURL, doc.ID)
				return
			}
			fmt.Fprintf(out, "⚠️  meroku could not remove its lock on %s's state (%s, ID %s): %s\n", name, lockURL, doc.ID, redactSecrets(err.Error()))
			fmt.Fprintf(out, "   Remove it with: %s\n", unlockHint(doc.ID))
		}
	}()

	// The directory must still name the state that is locked before anything
	// is read for the push.
	if err := terraformUpgradeInitialisedBackend(envDir, e); err != nil {
		return err
	}

	// The push gets a data directory of its own holding the backend record
	// just checked, so a later init of env/<env> for another backend cannot
	// redirect the unlocked write.
	pushDataDir, err := terraformUpgradePushDataDir(envDir, e)
	if err != nil {
		return err
	}
	defer os.RemoveAll(pushDataDir)

	// 7. The read under the lock must show what the question showed.
	readCtx, cancel = context.WithTimeout(sigCtx, terraformStateReadTimeout)
	data, now, err := readTerraformStateObject(readCtx, e)
	cancel()
	if err != nil || !now.Exists || now.Empty || now.Version != shown.Version || now.Serial != shown.Serial || now.Lineage != shown.Lineage {
		return &terraformUpgradeRefusedError{EnvName: name, Reason: stateChanged, Shown: shown, Found: now, InitWith: target, Err: err}
	}

	// 8. The same document with serial + 1.
	pushed, oldSerial, err := raiseTerraformStateSerial(data)
	if err != nil {
		return &terraformUpgradeRefusedError{EnvName: name, Reason: stateChanged, Shown: shown, Found: now, InitWith: target, Err: err}
	}

	// 9. The backup of the bytes read under the lock.
	backupPath, refused := writeTerraformUpgradeBackup(o.Root, backupDir, name, startedAt, firstBackup, data)
	if refused != nil {
		refused.InitWith = target
		return refused
	}
	fmt.Fprintf(out, "💾 Saved %s's state as it is now to %s. The file holds the full state, secrets included.\n", name, backupPath)

	// 10. The push, with the target binary checked again, inside meroku's
	// lock.
	verifyBinCtx, cancel := context.WithTimeout(sigCtx, terraformStateReadTimeout)
	err = terraformUpgradeVerifyTarget(verifyBinCtx, inst, result.Binary, req)
	cancel()
	if err != nil {
		return &terraformUpgradeRefusedError{EnvName: name, Reason: targetChanged, InitWith: target, Err: err}
	}
	pushCmd, err := newTerraformCmdWithBinary(sigCtx, tfState, envDir, bin, e, "state", "push", "-lock=false", "-")
	if err != nil {
		return err
	}
	pushCmd.Env = append(pushCmd.Env, "TF_DATA_DIR="+pushDataDir)
	pushCmd.Stdin = bytes.NewReader(pushed)
	pushOut, pushErr := runTerraformUpgradeCommand(pushCmd)
	var notStarted *terraformChildNotStartedError
	if errors.As(pushErr, &notStarted) {
		return &terraformUpgradeRefusedError{EnvName: name, Reason: pushNotStarted, InitWith: target, Err: notStarted.Err}
	}

	unconfirmed := func(cause string, found stateVersionRead, err error) error {
		return &terraformUpgradeUnconfirmedError{
			EnvName: name, URL: shown.URL, Target: target,
			Found: found.Version, OldSerial: oldSerial, FoundSerial: found.Serial,
			Backup: backupPath, Output: lastLines(string(pushOut), 20), Cause: cause, Err: err,
		}
	}
	if sigCtx.Err() != nil {
		return unconfirmed("interrupted", stateVersionRead{}, sigCtx.Err())
	}
	if pushErr != nil {
		var exitErr *exec.ExitError
		if errors.As(pushErr, &exitErr) {
			return unconfirmed(fmt.Sprintf("terraform exited %d", exitErr.ExitCode()), stateVersionRead{}, pushErr)
		}
		return unconfirmed("terraform could not be run: "+pushErr.Error(), stateVersionRead{}, pushErr)
	}

	// 11. The read after the push, still under the lock.
	verifyCtx, cancel := context.WithTimeout(context.Background(), terraformStateReadTimeout)
	_, after, err := readTerraformStateObject(verifyCtx, e)
	cancel()
	switch {
	case err != nil:
		return unconfirmed("the state could not be read afterwards: "+redactSecrets(err.Error()), stateVersionRead{}, err)
	case !after.Exists:
		return unconfirmed("the state object is gone", after, nil)
	case after.Empty:
		return unconfirmed("the state object is empty", after, nil)
	case after.Version != target || after.Lineage != now.Lineage || after.Serial <= oldSerial:
		return unconfirmed(fmt.Sprintf("the state now shows Terraform %s, lineage %s, serial %d", after.Version, after.Lineage, after.Serial), after, nil)
	}

	fmt.Fprintf(out, "✅ %s's state is now at Terraform %s (was %s; serial %d -> %d).\n", name, target, shown.Version, oldSerial, after.Serial)
	fmt.Fprintf(out, "   The state as it was before is saved at %s. It holds secrets; delete it when you no longer need it.\n", backupPath)
	return nil
}
