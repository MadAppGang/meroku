package main

// terraform_messages.go turns resolutions and Terraform resolution errors
// into the lines meroku prints.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"madappgang.com/meroku/tfinstall"
)

// terraformReasonClause says why a resolution chose its version.
func terraformReasonClause(name string, need terraformNeed, stateURL string) string {
	switch need.Reason {
	case terraformNeedNoState:
		return fmt.Sprintf("this meroku's pinned version; %s has no state yet", name)
	case terraformNeedEmptyState:
		return fmt.Sprintf("this meroku's pinned version; the state object at %s is empty", stateURL)
	}
	return fmt.Sprintf("the version in its state (%s)", stateURL)
}

// terraformResolutionHeader is the first line of a resolution.
func terraformResolutionHeader(res terraformResolution) string {
	return fmt.Sprintf("🔧 Terraform %s for %s: %s", res.Need.Version, res.EnvName, terraformReasonClause(res.EnvName, res.Need, res.State.URL))
}

// printTerraformResolution writes the lines of a fresh resolution.
func printTerraformResolution(out io.Writer, res terraformResolution) {
	printTerraformResolutionLines(out, res, false, false)
}

// printTerraformResolutionLines writes a resolution's lines, without the
// header or the download line when a progress printer already wrote them.
func printTerraformResolutionLines(out io.Writer, res terraformResolution, headerDone, downloadLineDone bool) {
	v := res.Need.Version
	if !headerDone {
		fmt.Fprintln(out, terraformResolutionHeader(res))
	}
	printTerraformInstallLines(out, res.EnvName, v, res.Install, downloadLineDone)

	if res.Need.Reason == terraformNeedState {
		if newer, err := parseTerraformSemver(v); err == nil {
			if pinned, err := parseTerraformSemver(pinnedTerraformVersion); err == nil && newer.Compare(pinned) > 0 {
				fmt.Fprintf(out, "ℹ️  Terraform %s is newer than %s, the version this meroku was tested with.\n", v, pinnedTerraformVersion)
			}
		}
		if !terraformVersionIsPlainRelease(v) {
			fmt.Fprintf(out, "ℹ️  %s's state is stamped Terraform %s, which is not a plain release. meroku reads it with that version and will not write it. To move it to a release: meroku terraform upgrade %s\n",
				res.EnvName, v, res.EnvName)
		}
	}
}

// printTerraformInstallLines writes where the binary came from: the
// candidates that were not used, then the cache, PATH or download lines.
func printTerraformInstallLines(out io.Writer, name, v string, result tfinstall.Result, downloadLineDone bool) {
	for _, rej := range result.Rejections {
		if line := terraformRejectionLine(name, v, rej); line != "" {
			fmt.Fprintln(out, line)
		}
	}

	bin := result.Binary
	switch bin.Source {
	case tfinstall.SourceCache:
		fmt.Fprintf(out, "   using %s (meroku's cache)\n", bin.Path)
	case tfinstall.SourcePath:
		fmt.Fprintf(out, "   using %s (found on PATH, same version)\n", bin.Path)
	case tfinstall.SourceDownload:
		zipURL := terraformZipURL(v)
		var size int64
		if d := result.Download; d != nil {
			if d.ZipURL != "" {
				zipURL = d.ZipURL
			}
			size = d.Bytes
		}
		if !downloadLineDone {
			fmt.Fprintf(out, "⬇️  Downloading Terraform %s (%s) from %s\n", v, tfinstall.CurrentPlatform(), zipURL)
		}
		signer := "HashiCorp signature"
		if rec := result.Record; rec != nil && rec.KeyFingerprint != "" && !terraformFingerprintEmbedded(rec.KeyFingerprint) {
			signer = "signature by the key " + rec.KeyFingerprint
		}
		fmt.Fprintf(out, "✅ Verified: %s on SHA256SUMS, SHA-256 of the zip (%.1f MB)\n", signer, float64(size)/1e6)
		fmt.Fprintf(out, "   installed to %s\n", bin.Path)
	}

	if rec := result.Record; rec != nil && rec.KeyFingerprint != "" && !terraformFingerprintEmbedded(rec.KeyFingerprint) {
		fmt.Fprintf(out, "⚠️  This Terraform was verified with the key %s from a key file, not with the built-in HashiCorp key.\n", rec.KeyFingerprint)
	}
}

// terraformZipURL is the release zip of version v for this platform.
func terraformZipURL(v string) string {
	p := tfinstall.CurrentPlatform().String()
	return fmt.Sprintf("%s/%s/terraform_%s_%s.zip", tfinstall.DefaultBaseURL, v, v, p)
}

// terraformProgressInterval is how often the progress line is rewritten.
const terraformProgressInterval = 250 * time.Millisecond

// terraformResolutionPrinter prints a download as it happens: the header
// and the download line when the first bytes arrive, then, on a terminal, one
// line rewritten in place. Without a terminal, with CI set, or on the lazy
// path there is no carriage return.
type terraformResolutionPrinter struct {
	mu      sync.Mutex
	out     io.Writer
	version string
	live    bool
	header  string // printed before the download line; "" for none
	started bool   // the header and the download line were printed
	drawn   bool   // a progress line is on the screen
	last    time.Time
}

func newTerraformResolutionPrinter(out io.Writer, version string) *terraformResolutionPrinter {
	return &terraformResolutionPrinter{
		out:     out,
		version: version,
		live:    out == io.Writer(os.Stdout) && interactiveTerminal(),
	}
}

// progress is the installer's download callback.
func (p *terraformResolutionPrinter) progress(done, total int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.started {
		p.started = true
		if p.header != "" {
			fmt.Fprintln(p.out, p.header)
		}
		fmt.Fprintf(p.out, "⬇️  Downloading Terraform %s (%s) from %s\n", p.version, tfinstall.CurrentPlatform(), terraformZipURL(p.version))
	}
	if !p.live {
		return
	}
	now := time.Now()
	if p.drawn && now.Sub(p.last) < terraformProgressInterval && done != total {
		return
	}
	p.last = now
	p.drawn = true
	if total > 0 {
		fmt.Fprintf(p.out, "\r   %.1f / %.1f MB", float64(done)/1e6, float64(total)/1e6)
	} else {
		fmt.Fprintf(p.out, "\r   %.1f MB", float64(done)/1e6)
	}
}

// finish ends a progress line that is still on the screen.
func (p *terraformResolutionPrinter) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.drawn {
		fmt.Fprintln(p.out)
		p.drawn = false
	}
}

// downloadLinePrinted reports that the header and the download line are
// already out.
func (p *terraformResolutionPrinter) downloadLinePrinted() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.started
}

// printSource writes where the binary came from, for a caller that printed
// its own header.
func (p *terraformResolutionPrinter) printSource(name string, result tfinstall.Result) {
	printTerraformInstallLines(p.out, name, p.version, result, p.downloadLinePrinted())
}

// terraformHintCommand is a Terraform command line a person can paste: the
// environment's directory, the YAML's profile and region, the resolved
// workspace, and the binary this operation resolved, so the command runs the
// version the state needs against the state this operation used, whatever
// the shell it is pasted into has set.
func terraformHintCommand(res terraformResolution, args ...string) string {
	var env []string
	if res.Env.AWSProfile != "" {
		env = append(env, "AWS_PROFILE="+res.Env.AWSProfile)
	}
	if res.Env.Region != "" {
		env = append(env, "AWS_REGION="+res.Env.Region, "AWS_DEFAULT_REGION="+res.Env.Region)
	}
	if res.Backend.Workspace != "" {
		env = append(env, "TF_WORKSPACE="+res.Backend.Workspace)
	}
	bin := res.Install.Binary.Path
	if bin == "" {
		bin = "terraform"
	}
	return terraformShellCommand(res.EnvDir, env, bin, args...)
}

// terraformShellCommand is "cd <dir> && <NAME=value>... <bin> <args>...",
// with every word that needs it quoted for a POSIX shell, so a path with a
// space or a quote still pastes as one argument.
func terraformShellCommand(dir string, env []string, bin string, args ...string) string {
	words := make([]string, 0, len(env)+1+len(args))
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		words = append(words, name+"="+shellWord(value))
	}
	words = append(words, shellWord(bin))
	for _, a := range args {
		words = append(words, shellWord(a))
	}
	line := strings.Join(words, " ")
	if dir == "" {
		return line
	}
	return "cd " + shellWord(dir) + " && " + line
}

// shellWord leaves a word made only of characters no POSIX shell treats
// specially as it is, and quotes any other.
func shellWord(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("@%+=:,./_-", r):
		default:
			return shellQuote(s)
		}
	}
	return s
}

// terraformHintVersionNote names the version a hint runs, so a later reader
// can compare it with meroku terraform version <env>.
func terraformHintVersionNote(res terraformResolution) string {
	if res.Need.Reason == terraformNeedState {
		return fmt.Sprintf("this is Terraform %s, the version %s's state needs", res.Need.Version, res.EnvName)
	}
	return fmt.Sprintf("this is Terraform %s, the version meroku uses for %s", res.Need.Version, res.EnvName)
}

// printTerraformImportHint prints the command a person runs to import a
// resource meroku could not find by itself. lead ends without punctuation,
// e.g. "You'll need to find the security group ID manually". The command
// uses the binary resolved for dir; without a resolution it names
// meroku terraform version, which tells which binary to use.
func printTerraformImportHint(out io.Writer, dir, lead string, args ...string) {
	full := append([]string{"import"}, args...)
	if res, ok := terraformOperationFor(context.Background()).held(terraformKeyFor(terraformDirKey(dir))); ok {
		fmt.Fprintf(out, "\n%s and run (%s):\n", lead, terraformHintVersionNote(res))
		fmt.Fprintf(out, "  %s\n", terraformHintCommand(res, full...))
		return
	}
	env := filepath.Base(dir)
	quoted := make([]string, len(full))
	for i, a := range full {
		quoted[i] = shellWord(a)
	}
	fmt.Fprintf(out, "\n%s and run, in env/%s, the binary that meroku terraform version %s --json names (\"binary\"; run meroku terraform install %s first if it says installed: false), with AWS_PROFILE, AWS_REGION and TF_WORKSPACE as %s's YAML sets them, and these arguments:\n", lead, env, env, env, env)
	fmt.Fprintf(out, "  %s\n", strings.Join(quoted, " "))
}

// terraformRejectionLine explains a candidate the installer did not use.
func terraformRejectionLine(name, version string, rej tfinstall.Rejection) string {
	switch rej.Reason {
	case tfinstall.RejectOtherVersion:
		return fmt.Sprintf("ℹ️  terraform on PATH (%s) is %s; %s needs %s, so it is not used.", rej.Path, rej.Reported.Version, name, version)
	case tfinstall.RejectWrapperScript:
		return fmt.Sprintf("ℹ️  terraform on PATH (%s) is a wrapper script, so it is not used.", rej.Path)
	case tfinstall.RejectNotTerraform:
		return fmt.Sprintf("ℹ️  terraform on PATH (%s) points to %s, which is not named terraform, so it is not used.", rej.Path, rej.Resolved)
	case tfinstall.RejectNotRegular:
		return fmt.Sprintf("ℹ️  terraform on PATH (%s) is not a regular file, so it is not used.", rej.Path)
	case tfinstall.RejectProbeFailed:
		return fmt.Sprintf("ℹ️  terraform on PATH (%s) did not answer terraform version, so it is not used.", rej.Path)
	case tfinstall.RejectCacheRecord:
		return fmt.Sprintf("ℹ️  The cached Terraform %s does not match its install record, so it is not used as it is.", version)
	}
	return ""
}

// terraformFingerprintEmbedded reports a fingerprint of the key built into
// meroku.
func terraformFingerprintEmbedded(fp string) bool {
	fps, err := tfinstall.KeyFingerprints(tfinstall.EmbeddedKey())
	if err != nil {
		return false
	}
	for _, f := range fps {
		if strings.EqualFold(f, fp) {
			return true
		}
	}
	return false
}

// terraformKeyFileFingerprints reads the fingerprints of the keys in file.
func terraformKeyFileFingerprints(file string) ([]string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return tfinstall.KeyFingerprints(data)
}

func joinFingerprints(fps []string) string {
	return strings.Join(fps, ", ")
}

// terraformTrustedKey is the key material downloads are checked with, and
// where it came from ("" for the built-in key).
func terraformTrustedKey() ([]byte, string) {
	if file := os.Getenv(terraformKeyFileEnv); file != "" {
		if data, err := os.ReadFile(file); err == nil {
			return data, file
		}
		return nil, file
	}
	return tfinstall.EmbeddedKey(), ""
}

// terraformKeyExpiry is the latest expiry of a signing key in armored, or
// false when no signing key in it expires.
func terraformKeyExpiry(armored []byte) (time.Time, bool) {
	var latest time.Time
	for _, block := range terraformArmoredBlocks(armored) {
		ring, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(block))
		if err != nil {
			continue
		}
		for _, e := range ring {
			// A subkey can sign no later than its primary key is valid.
			var primaryExp time.Time
			if id := e.PrimaryIdentity(); id != nil && id.SelfSignature != nil && e.PrimaryKey != nil {
				if l := id.SelfSignature.KeyLifetimeSecs; l != nil && *l != 0 {
					primaryExp = e.PrimaryKey.CreationTime.Add(time.Duration(*l) * time.Second)
				}
			}
			found := false
			for _, sub := range e.Subkeys {
				if sub.Sig == nil || sub.PublicKey == nil || !sub.Sig.FlagSign {
					continue
				}
				exp := primaryExp
				if l := sub.Sig.KeyLifetimeSecs; l != nil && *l != 0 {
					subExp := sub.PublicKey.CreationTime.Add(time.Duration(*l) * time.Second)
					if exp.IsZero() || subExp.Before(exp) {
						exp = subExp
					}
				}
				found = true
				if exp.After(latest) {
					latest = exp
				}
			}
			if !found && primaryExp.After(latest) {
				latest = primaryExp
			}
		}
	}
	return latest, !latest.IsZero()
}

// terraformArmoredBlocks splits armored into its public key blocks; a file
// may hold a refreshed key after an old one.
func terraformArmoredBlocks(armored []byte) [][]byte {
	const begin, end = "-----BEGIN PGP PUBLIC KEY BLOCK-----", "-----END PGP PUBLIC KEY BLOCK-----"
	var blocks [][]byte
	rest := armored
	for {
		start := bytes.Index(rest, []byte(begin))
		if start < 0 {
			return blocks
		}
		stop := bytes.Index(rest[start:], []byte(end))
		if stop < 0 {
			return blocks
		}
		blocks = append(blocks, rest[start:start+stop+len(end)])
		rest = rest[start+stop+len(end):]
	}
}

// terraformCacheRootText is the cache root for texts.
func terraformCacheRootText() string {
	if dir, err := terraformCacheDir(); err == nil {
		return dir
	}
	return "meroku's Terraform cache"
}

// terraformStepError prints as describeTerraformError of its cause, so a
// caller that prints err.Error() prints the full text.
type terraformStepError struct{ Err error }

func (e *terraformStepError) Error() string { return describeTerraformError(e.Err) }
func (e *terraformStepError) Unwrap() error { return e.Err }

// terraformUnavailableVerdict is the sync verdict for an environment left
// unlinked because no Terraform could be started for it.
func terraformUnavailableVerdict(err error) string {
	if v := terraformErrorVersion(err); v != "" {
		return fmt.Sprintf("Terraform %s is not available, so this environment is still unlinked.", v)
	}
	return "Terraform could not be started, so this environment is still unlinked."
}

// isTerraformUnavailable reports an error that means meroku could not settle
// on a Terraform binary for an environment, or refused to start one.
func isTerraformUnavailable(err error) bool {
	if err == nil {
		return false
	}
	var (
		unreadable *terraformStateUnreadableError
		mismatch   *terraformBackendMismatchError
		floor      *terraformBelowFloorError
		dir        *terraformDirError
		changed    *terraformVersionChangedError
		downgrade  *terraformDowngradeError
		install    *terraformInstallError
		keyFile    *terraformKeyFileError
		dl         *tfinstall.DownloadError
		verify     *tfinstall.VerifyError
		noRelease  *tfinstall.NoReleaseError
		noBuild    *tfinstall.NoBuildError
		platform   *tfinstall.UnsupportedPlatformError
		cache      *tfinstall.CacheError
	)
	return errors.As(err, &unreadable) || errors.As(err, &mismatch) || errors.As(err, &floor) ||
		errors.As(err, &dir) || errors.As(err, &changed) || errors.As(err, &downgrade) ||
		errors.As(err, &install) || errors.As(err, &keyFile) || errors.As(err, &dl) ||
		errors.As(err, &verify) || errors.As(err, &noRelease) || errors.As(err, &noBuild) ||
		errors.As(err, &platform) || errors.As(err, &cache)
}

// terraformErrorVersion is the Terraform version an error is about, or "".
func terraformErrorVersion(err error) string {
	if err == nil {
		return ""
	}
	var (
		cache     *tfinstall.CacheError
		keyFile   *terraformKeyFileError
		install   *terraformInstallError
		floor     *terraformBelowFloorError
		changed   *terraformVersionChangedError
		downgrade *terraformDowngradeError
		dl        *tfinstall.DownloadError
		verify    *tfinstall.VerifyError
		noRelease *tfinstall.NoReleaseError
		noBuild   *tfinstall.NoBuildError
		platform  *tfinstall.UnsupportedPlatformError
	)
	switch {
	case errors.As(err, &cache), errors.As(err, &keyFile):
		return ""
	case errors.As(err, &install):
		return install.Need.Version
	case errors.As(err, &floor):
		return floor.Version
	case errors.As(err, &changed):
		if changed.Now != "" {
			return changed.Now
		}
		return changed.Before
	case errors.As(err, &downgrade):
		return downgrade.StateVersion
	case errors.As(err, &noRelease):
		return noRelease.Version
	case errors.As(err, &noBuild):
		return noBuild.Version
	case errors.As(err, &platform):
		return platform.Version
	case errors.As(err, &verify):
		return verify.Version
	case errors.As(err, &dl):
		return dl.Version
	}
	return ""
}

// describeTerraformError is the text printed for a Terraform resolution or
// guard error.
func describeTerraformError(err error) string {
	if err == nil {
		return ""
	}
	var (
		unreadable *terraformStateUnreadableError
		mismatch   *terraformBackendMismatchError
		floor      *terraformBelowFloorError
		dir        *terraformDirError
		changed    *terraformVersionChangedError
		notPlain   *terraformStateVersionNotPlainError
		keyFile    *terraformKeyFileError
		install    *terraformInstallError
		downgrade  *terraformDowngradeError
		refused    *terraformUpgradeRefusedError
		unconfirm  *terraformUpgradeUnconfirmedError
		lockChange *terraformLockChangedError
	)
	switch {
	case errors.As(err, &unconfirm):
		return unconfirm.Error()
	case errors.As(err, &refused):
		return refused.Error()
	case errors.As(err, &downgrade):
		return downgrade.Error()
	case errors.As(err, &lockChange):
		return lockChange.Error()
	case errors.As(err, &notPlain):
		return notPlain.Error()
	case errors.As(err, &changed):
		return changed.Error()
	case errors.As(err, &mismatch):
		return mismatch.Error()
	case errors.As(err, &floor):
		return fmt.Sprintf("%s's state was written by Terraform %s, and this environment's configuration needs Terraform >= %s.\n"+
			"meroku does not raise a state's Terraform version by itself. To raise it, run:\n"+
			"  meroku terraform upgrade %s\n"+
			"Every machine and CI job that runs Terraform on %s will then need the new version.",
			floor.EnvName, floor.Version, floor.Floor, floor.EnvName, floor.EnvName)
	case errors.As(err, &unreadable):
		return describeStateUnreadable(unreadable)
	case errors.As(err, &dir):
		if dir.Kind == dirNoYAML {
			name := baseName(dir.Dir)
			return fmt.Sprintf("terraform: no %s.yaml for %s. Looked in: %s. meroku cannot tell which Terraform version %s needs. Nothing was run.",
				name, dir.Dir, strings.Join(dir.Tried, ", "), name)
		}
		return fmt.Sprintf("terraform: %s is not an environment directory (<project>/env/<name>), so meroku cannot tell which Terraform version it needs. Nothing was run.", dir.Dir)
	case errors.As(err, &keyFile):
		return fmt.Sprintf("%s=%s: %v. meroku did not fall back to its built-in key.", terraformKeyFileEnv, keyFile.File, keyFile.Err)
	case errors.As(err, &install):
		return describeInstallError(install)
	}
	return describeInstallError(&terraformInstallError{Err: err, Need: terraformNeed{Version: terraformErrorVersion(err)}})
}

func baseName(p string) string {
	p = strings.TrimRight(p, "/\\")
	if i := strings.LastIndexAny(p, "/\\"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func describeStateUnreadable(e *terraformStateUnreadableError) string {
	cause := ""
	if e.Err != nil {
		cause = redactSecrets(e.Err.Error())
	}
	switch e.Kind {
	case stateUnreadableConfig:
		return fmt.Sprintf("Terraform version unknown: %s.yaml sets no state_bucket, state_file and region, so meroku cannot find %s's state. Nothing was run.",
			e.EnvName, e.EnvName)
	case stateUnreadableInvalid:
		return fmt.Sprintf("Terraform version unknown: %s is not a Terraform state meroku can read: %s\n"+
			"meroku will not guess a Terraform version for a state that exists. Nothing was run.", e.URL, cause)
	case stateUnreadableWorkspace:
		if e.DirWorkspace == "" && cause != "" {
			return e.Error() + " Nothing was run."
		}
		return fmt.Sprintf("Terraform version unknown: env/%s has workspace %q selected, and meroku reads the state of the workspace named by TF_WORKSPACE (%q).\n"+
			"Set TF_WORKSPACE=%s, or select the default workspace. Nothing was run.",
			e.EnvName, e.DirWorkspace, e.Workspace, e.DirWorkspace)
	}
	profile := e.Profile
	if profile == "" {
		profile = "default"
	}
	return fmt.Sprintf("Terraform version unknown: meroku could not read %s's state at %s (profile %s, region %s): %s\n"+
		"A state may exist there, so meroku will not guess a Terraform version. Nothing was run.\n"+
		"Fix the access (for SSO: aws sso login --profile %s), then run the command again.",
		e.EnvName, e.URL, profile, e.Region, cause, profile)
}

func describeInstallError(e *terraformInstallError) string {
	v := e.Need.Version
	name := e.EnvName
	if name == "" {
		name = "<env>"
	}
	var (
		noRelease *tfinstall.NoReleaseError
		noBuild   *tfinstall.NoBuildError
		platform  *tfinstall.UnsupportedPlatformError
		cache     *tfinstall.CacheError
		verify    *tfinstall.VerifyError
		dl        *tfinstall.DownloadError
		keyFile   *terraformKeyFileError
	)
	switch {
	case errors.As(e.Err, &keyFile):
		return fmt.Sprintf("%s=%s: %v. meroku did not fall back to its built-in key.", terraformKeyFileEnv, keyFile.File, keyFile.Err)
	case errors.As(e.Err, &noRelease):
		return fmt.Sprintf("Terraform %s is not a published release, so meroku cannot download it.\n"+
			"To use it, have that exact build on PATH as terraform. To move %s to a release, run: meroku terraform upgrade %s",
			noRelease.Version, name, name)
	case errors.As(e.Err, &noBuild):
		return fmt.Sprintf("Terraform %s has no build for %s (it is not listed in %s).\n"+
			"To use it, have that exact version on PATH as terraform. To move %s to a version that has one, run: meroku terraform upgrade %s",
			noBuild.Version, noBuild.Platform, noBuild.SumsURL, name, name)
	case errors.As(e.Err, &platform):
		return fmt.Sprintf("meroku does not download Terraform on %s. %s needs Terraform %s: install that exact version so that it is on PATH as terraform (https://releases.hashicorp.com/terraform/%s/).",
			platform.Platform, name, platform.Version, platform.Version)
	case errors.As(e.Err, &cache):
		root := terraformCacheRootText()
		return fmt.Sprintf("%s is not safe to run Terraform from: %v (it must be a real directory or file that belongs to you and that only you can write).\n"+
			"meroku keeps the Terraform it verified there and runs it. Fix the owner and mode, or delete %s; meroku builds it again.",
			cache.Path, cache.Err, root)
	case errors.As(e.Err, &verify):
		return describeVerifyError(verify)
	case errors.As(e.Err, &dl):
		ver := dl.Version
		if ver == "" {
			ver = v
		}
		return fmt.Sprintf("Terraform %s is not installed and could not be downloaded: %v\n"+
			"  needed by: %s (%s)\n"+
			"  URL:       %s\n"+
			"To supply it yourself, install Terraform %s so that it is on PATH as terraform. meroku uses a PATH terraform only when it reports exactly %s.\n"+
			"Versions already in %s keep working offline.",
			ver, dl.Err, name, terraformReasonClause(name, e.Need, e.StateURL), dl.URL, ver, ver, terraformCacheRootText())
	}
	return e.Err.Error()
}

func describeVerifyError(e *tfinstall.VerifyError) string {
	switch e.Kind {
	case tfinstall.KindChecksum:
		return fmt.Sprintf("Terraform %s was downloaded and refused: the SHA-256 of %s does not match the signed SHA256SUMS. The download was deleted and nothing was run.", e.Version, e.URL)
	case tfinstall.KindSignature:
		key, file := terraformTrustedKey()
		fps, _ := tfinstall.KeyFingerprints(key)
		signer := "the HashiCorp release key"
		if file != "" {
			signer = "the key in " + file
		}
		return fmt.Sprintf("Terraform %s was refused: %s does not carry a valid signature by %s (%s). Nothing was downloaded or run.",
			e.Version, e.URL, signer, joinFingerprints(fps))
	case tfinstall.KindKeyExpired:
		key, file := terraformTrustedKey()
		date := "an earlier date"
		if exp, ok := terraformKeyExpiry(key); ok {
			date = exp.UTC().Format("2006-01-02")
		}
		first := fmt.Sprintf("Terraform %s could not be verified: the HashiCorp signing key built into this meroku expired on %s.", e.Version, date)
		if file != "" {
			first = fmt.Sprintf("Terraform %s could not be verified: the signing key in %s expired on %s.", e.Version, file, date)
		}
		return first + "\n" +
			"Update meroku. Until then, if you accept trusting a key you fetched yourself, save HashiCorp's current public key (https://www.hashicorp.com/.well-known/pgp-key.txt) to a file and set " + terraformKeyFileEnv + " to its path.\n" +
			fmt.Sprintf("Terraform versions already in %s keep working.", terraformCacheRootText())
	case tfinstall.KindArchive:
		return fmt.Sprintf("Terraform %s was downloaded and refused: %s. The download was deleted and nothing was run.", e.Version, e.Detail)
	case tfinstall.KindVersionMismatch:
		reported := e.Detail
		if reported == "" && e.Err != nil {
			reported = e.Err.Error()
		}
		reported = strings.TrimPrefix(reported, "the binary reports ")
		return fmt.Sprintf("Terraform %s was downloaded and refused: the binary reports %s. It was deleted.", e.Version, reported)
	}
	return e.Error()
}
