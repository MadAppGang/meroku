// Package tfinstall provides an exact Terraform version: from its own cache of
// binaries it verified, from an exact-match terraform on PATH, or by a
// download from the HashiCorp release server whose SHA256SUMS signature and
// zip checksum are verified in Go before anything is unzipped or run.
//
// The package writes nothing to stdout or stderr. Everything a caller may
// want to show is in the returned values and errors.
package tfinstall

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
)

// DefaultBaseURL is the HashiCorp release server's Terraform directory.
const DefaultBaseURL = "https://releases.hashicorp.com/terraform"

// Platform is an operating system and architecture as Go names them.
type Platform struct{ OS, Arch string }

// CurrentPlatform is the platform this binary runs on.
func CurrentPlatform() Platform { return Platform{OS: runtime.GOOS, Arch: runtime.GOARCH} }

// String is the release file name form, e.g. "darwin_arm64".
func (p Platform) String() string { return p.OS + "_" + p.Arch }

// Downloadable is true only for darwin or linux on amd64 or arm64.
func (p Platform) Downloadable() bool {
	return (p.OS == "darwin" || p.OS == "linux") && (p.Arch == "amd64" || p.Arch == "arm64")
}

// Source says where a binary came from.
type Source string

const (
	SourceCache    Source = "cache"
	SourcePath     Source = "path"
	SourceDownload Source = "download"
)

// Binary is a Terraform executable of a known version.
type Binary struct {
	Path    string // absolute; its base name is "terraform" ("terraform.exe" on Windows)
	Version string // the version asked for
	Source  Source
}

// Download is set only when Source is SourceDownload.
type Download struct {
	ZipURL, SumsURL string
	Bytes           int64 // size of the zip
}

// Result is the binary Ensure or Find settled on, and the facts behind it.
type Result struct {
	Binary     Binary
	Record     *InstallRecord // cache and download sources; nil for a PATH binary
	Download   *Download
	Rejections []Rejection
}

// Options configures an Installer. Only CacheDir is required.
type Options struct {
	CacheDir   string                            // required; versions are kept under it
	Keyring    []byte                            // armored OpenPGP public key(s); nil means the embedded HashiCorp key
	Platform   Platform                          // zero value means CurrentPlatform()
	BaseURL    string                            // "" means DefaultBaseURL; the scheme must be https
	HTTPClient *http.Client                      // nil means the package's own client
	Now        func() time.Time                  // nil means time.Now; decides key expiry
	LookPath   func(file string) (string, error) // nil means exec.LookPath
	// nil runs binary with "version -json" in dir with env plus CHECKPOINT_DISABLE=1;
	// a nil env is an environment holding only that variable.
	RunVersion func(ctx context.Context, binary, dir string, env []string) (VersionInfo, error)
	// UserAgent is sent with every request; "" means "meroku".
	UserAgent string
}

// Request asks for one exact version.
type Request struct {
	Version  string
	ProbeDir string                  // working directory for the PATH question
	ProbeEnv []string                // environment for the PATH question
	Progress func(done, total int64) // zip download progress; may be nil; total is -1 when unknown
}

// Installer finds, verifies and caches Terraform binaries. It is safe for
// concurrent use.
type Installer struct {
	cacheDir   string
	keyring    openpgp.EntityList
	platform   Platform
	baseURL    string
	client     *http.Client
	now        func() time.Time
	lookPath   func(string) (string, error)
	runVersion func(context.Context, string, string, []string) (VersionInfo, error)
	userAgent  string

	hashMu sync.Mutex
	hashes map[string]fileHash

	flightMu sync.Mutex
	flights  map[string]*flight
}

// flight is one download in progress, shared by every Ensure for its version.
// Each waiting caller registers its own progress callback and is detached
// from it when its context ends; when the last waiter has gone, the download
// is cancelled and its temporary directory removed before that caller
// returns.
type flight struct {
	done   chan struct{}
	res    Result
	err    error
	cancel context.CancelFunc

	mu      sync.Mutex
	nextID  int
	waiters map[int]func(done, total int64)
}

// join registers a waiter and returns its id.
func (f *flight) join(progress func(done, total int64)) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.nextID
	f.nextID++
	f.waiters[id] = progress
	return id
}

// leave detaches a waiter; after it returns, that waiter's progress callback
// is never called again. It reports whether no waiter is left.
func (f *flight) leave(id int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.waiters, id)
	return len(f.waiters) == 0
}

// progress forwards the download's progress to every waiter still attached.
func (f *flight) progress(done, total int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.waiters {
		if p != nil {
			p(done, total)
		}
	}
}

// New checks o and returns an Installer.
func New(o Options) (*Installer, error) {
	if o.CacheDir == "" {
		return nil, errors.New("tfinstall: CacheDir is required")
	}
	cacheDir, err := filepath.Abs(o.CacheDir)
	if err != nil {
		return nil, fmt.Errorf("tfinstall: CacheDir: %w", err)
	}
	base := o.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, &DownloadError{URL: base, Err: errors.New("the release source must be an https URL")}
	}
	armored := o.Keyring
	if armored == nil {
		armored = hashicorpKey
	}
	keyring, err := parseKeyring(armored)
	if err != nil {
		return nil, err
	}
	in := &Installer{
		cacheDir:   cacheDir,
		keyring:    keyring,
		platform:   o.Platform,
		baseURL:    strings.TrimRight(base, "/"),
		now:        o.Now,
		lookPath:   o.LookPath,
		runVersion: o.RunVersion,
		userAgent:  o.UserAgent,
		hashes:     map[string]fileHash{},
		flights:    map[string]*flight{},
	}
	if in.platform == (Platform{}) {
		in.platform = CurrentPlatform()
	}
	if in.now == nil {
		in.now = time.Now
	}
	if in.lookPath == nil {
		in.lookPath = exec.LookPath
	}
	if in.runVersion == nil {
		in.runVersion = runVersionDefault
	}
	if in.userAgent == "" {
		in.userAgent = "meroku"
	}
	client := newHTTPClient()
	if o.HTTPClient != nil {
		c := *o.HTTPClient
		client = &c
	}
	client.CheckRedirect = checkRedirect
	in.client = client
	return in, nil
}

var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)

// normalizeVersion removes one leading "v" and reports whether the rest has
// the shape of a version. Only such a string becomes a path or a URL.
func normalizeVersion(v string) (string, bool) {
	v = strings.TrimPrefix(v, "v")
	return v, versionPattern.MatchString(v)
}

// versionsEqual is version identity: the same string after one leading "v"
// is removed, so build metadata and pre-release parts count.
func versionsEqual(a, b string) bool {
	return strings.TrimPrefix(a, "v") == strings.TrimPrefix(b, "v")
}

// unpublished reports a version the release server never has: a "-dev"
// pre-release or one with build metadata.
func unpublished(v string) bool {
	if strings.Contains(v, "+") {
		return true
	}
	_, pre, ok := strings.Cut(v, "-")
	if !ok {
		return false
	}
	for _, id := range strings.Split(pre, ".") {
		if strings.HasPrefix(id, "dev") {
			return true
		}
	}
	return false
}

func (in *Installer) binaryName() string {
	if in.platform.OS == "windows" {
		return "terraform.exe"
	}
	return "terraform"
}

// BinaryPath is <CacheDir>/<version>/<os>_<arch>/terraform.
func (in *Installer) BinaryPath(version string) string {
	v, _ := normalizeVersion(version)
	return filepath.Join(in.platformDir(v), in.binaryName())
}

// RecordPath is <CacheDir>/<version>/<os>_<arch>/install.json.
func (in *Installer) RecordPath(version string) string {
	v, _ := normalizeVersion(version)
	return filepath.Join(in.platformDir(v), recordName)
}

// Find looks in the cache and on PATH only. It makes no request and creates
// nothing.
func (in *Installer) Find(ctx context.Context, r Request) (Result, bool, error) {
	v, ok := normalizeVersion(r.Version)
	if !ok {
		return Result{}, false, nil
	}
	return in.find(ctx, v, r)
}

func (in *Installer) find(ctx context.Context, v string, r Request) (Result, bool, error) {
	var rejections []Rejection
	if in.platform.Downloadable() {
		hit, rej, err := in.findCache(v)
		if err != nil {
			return Result{}, false, err
		}
		if hit != nil {
			return *hit, true, nil
		}
		if rej != nil {
			rejections = append(rejections, *rej)
		}
	}
	hit, rej := in.findPath(ctx, v, r)
	if hit != nil {
		hit.Rejections = rejections
		return *hit, true, nil
	}
	if rej != nil {
		rejections = append(rejections, *rej)
	}
	return Result{Rejections: rejections}, false, nil
}

// Ensure returns a binary of exactly r.Version: from the cache, from PATH, or
// by a verified download into the cache.
func (in *Installer) Ensure(ctx context.Context, r Request) (Result, error) {
	v, ok := normalizeVersion(r.Version)
	if !ok {
		return Result{}, &NoReleaseError{Version: r.Version}
	}
	res, hit, err := in.find(ctx, v, r)
	if err != nil || hit {
		return res, err
	}
	rejections := res.Rejections
	if !in.platform.Downloadable() {
		return Result{Rejections: rejections}, &UnsupportedPlatformError{Version: v, Platform: in.platform}
	}
	if unpublished(v) {
		return Result{Rejections: rejections}, &NoReleaseError{Version: v}
	}
	res, err = in.sharedDownload(ctx, v, r.Progress)
	res.Rejections = append(rejections, res.Rejections...)
	if err != nil {
		return Result{Rejections: res.Rejections}, err
	}
	return res, nil
}

// sharedDownload performs one download per version at a time in this
// Installer. The download runs under its own deadline, so a caller that gives
// up does not abort it while others still wait for it. A caller whose
// context ends is detached from the progress at once; the last one to leave
// cancels the download and waits until its temporary directory is gone.
func (in *Installer) sharedDownload(ctx context.Context, v string, progress func(done, total int64)) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, &DownloadError{Version: v, URL: in.zipURL(v), Err: err}
	}
	in.flightMu.Lock()
	f, running := in.flights[v]
	if !running {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), zipTimeout)
		f = &flight{done: make(chan struct{}), cancel: cancel, waiters: map[int]func(int64, int64){}}
		in.flights[v] = f
		go func() {
			defer cancel()
			f.res, f.err = in.download(dctx, v, f.progress)
			in.forgetFlight(v, f)
			close(f.done)
		}()
	}
	id := f.join(progress)
	in.flightMu.Unlock()

	select {
	case <-f.done:
		f.leave(id)
		res := f.res
		res.Rejections = nil
		return res, f.err
	case <-ctx.Done():
		in.flightMu.Lock()
		last := f.leave(id)
		if last {
			// No one waits for this download any more: a later caller starts
			// a fresh one instead of joining a cancelled one.
			if in.flights[v] == f {
				delete(in.flights, v)
			}
		}
		in.flightMu.Unlock()
		if last {
			f.cancel()
			<-f.done
		}
		return Result{}, &DownloadError{Version: v, URL: in.zipURL(v), Err: ctx.Err()}
	}
}

// forgetFlight removes f from the in-flight downloads if it is still the one
// recorded for v.
func (in *Installer) forgetFlight(v string, f *flight) {
	in.flightMu.Lock()
	defer in.flightMu.Unlock()
	if in.flights[v] == f {
		delete(in.flights, v)
	}
}

func (in *Installer) sumsURL(v string) string {
	return fmt.Sprintf("%s/%s/terraform_%s_SHA256SUMS", in.baseURL, v, v)
}

func (in *Installer) zipName(v string) string {
	return fmt.Sprintf("terraform_%s_%s.zip", v, in.platform)
}

func (in *Installer) zipURL(v string) string {
	return fmt.Sprintf("%s/%s/%s", in.baseURL, v, in.zipName(v))
}

// download fetches, verifies and publishes version v. Every check stops on
// failure, and nothing unverified is parsed as checksums, unzipped or run.
func (in *Installer) download(ctx context.Context, v string, progress func(done, total int64)) (Result, error) {
	sumsURL := in.sumsURL(v)
	sigURL := sumsURL + ".sig"
	zipURL := in.zipURL(v)

	sums, err := in.fetchSmall(ctx, sumsURL, maxSumsBytes)
	if errors.Is(err, errNotFound) {
		return Result{}, &NoReleaseError{Version: v}
	}
	if err != nil {
		return Result{}, &DownloadError{Version: v, URL: sumsURL, Err: err}
	}
	sig, err := in.fetchSmall(ctx, sigURL, maxSigBytes)
	if err != nil {
		return Result{}, &DownloadError{Version: v, URL: sigURL, Err: err}
	}
	fingerprint, err := in.verifySums(v, sumsURL, sums, sig)
	if err != nil {
		return Result{}, err
	}
	wantZip, ok := sumFor(sums, in.zipName(v))
	if !ok {
		return Result{}, &NoBuildError{Version: v, Platform: in.platform, SumsURL: sumsURL}
	}

	versionDir, err := in.prepareVersionDir(v)
	if err != nil {
		return Result{}, err
	}
	tmp, err := os.MkdirTemp(versionDir, tempPrefix+in.platform.String()+"-")
	if err != nil {
		return Result{}, &CacheError{Path: versionDir, Err: err}
	}
	defer os.RemoveAll(tmp)

	zipPath := filepath.Join(tmp, "download.zip")
	zipSum, zipBytes, err := in.fetchZip(ctx, zipURL, zipPath, progress)
	if err != nil {
		return Result{}, &DownloadError{Version: v, URL: zipURL, Err: err}
	}
	want, _ := hex.DecodeString(wantZip)
	if subtle.ConstantTimeCompare(zipSum, want) != 1 {
		return Result{}, &VerifyError{Version: v, URL: zipURL, Kind: KindChecksum,
			Detail: fmt.Sprintf("sha256 %x, signed %s", zipSum, wantZip)}
	}

	binPath := filepath.Join(tmp, in.binaryName())
	binSum, binSize, err := extractBinary(zipPath, in.binaryName(), binPath)
	if err != nil {
		return Result{}, &VerifyError{Version: v, URL: zipURL, Kind: KindArchive, Detail: err.Error()}
	}

	info, err := in.probe(ctx, binPath, tmp, nil, downloadProbeTimeout)
	if err != nil {
		return Result{}, &VerifyError{Version: v, URL: zipURL, Kind: KindVersionMismatch, Err: err}
	}
	if !in.matches(info, v) {
		return Result{}, &VerifyError{Version: v, URL: zipURL, Kind: KindVersionMismatch,
			Detail: fmt.Sprintf("the binary reports %s for %s", info.Version, info.Platform)}
	}

	record := InstallRecord{
		Version:        v,
		Platform:       in.platform.String(),
		SHA256:         binSum,
		Size:           binSize,
		ZipURL:         zipURL,
		ZipSHA256:      wantZip,
		SumsURL:        sumsURL,
		KeyFingerprint: fingerprint,
		InstalledAt:    in.now().UTC(),
	}
	if err := writeRecord(filepath.Join(tmp, recordName), record); err != nil {
		return Result{}, &CacheError{Path: tmp, Err: err}
	}
	if err := os.Remove(zipPath); err != nil {
		return Result{}, &CacheError{Path: zipPath, Err: err}
	}
	_ = syncDir(tmp)

	if err := in.publish(v, tmp); err != nil {
		return Result{}, err
	}
	bin := in.BinaryPath(v)
	if fi, err := os.Stat(bin); err == nil {
		in.rememberHash(bin, fi, binSum)
	}
	return Result{
		Binary:   Binary{Path: bin, Version: v, Source: SourceDownload},
		Record:   &record,
		Download: &Download{ZipURL: zipURL, SumsURL: sumsURL, Bytes: zipBytes},
	}, nil
}

// fetchZip streams the zip into path (mode 0600) through a SHA-256 hasher.
func (in *Installer) fetchZip(ctx context.Context, zipURL, path string, progress func(done, total int64)) ([]byte, int64, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, 0, err
	}
	hasher := sha256.New()
	n, err := in.fetchTo(ctx, zipURL, maxZipBytes, io.MultiWriter(f, hasher), progress)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, n, err
	}
	return hasher.Sum(nil), n, nil
}

// Verify checks b again just before a caller relies on it for a write: a
// PATH binary is asked its version again (Reprobe); a cache or download
// binary must still be the cache entry of its version and platform, through
// a trusted path, matching its install record. It downloads nothing and runs
// only a PATH binary.
func (in *Installer) Verify(ctx context.Context, b Binary, r Request) error {
	if b.Source == SourcePath {
		return in.Reprobe(ctx, b, r)
	}
	v, ok := normalizeVersion(b.Version)
	if !ok {
		return &NoReleaseError{Version: b.Version}
	}
	hit, rej, err := in.findCache(v)
	if err != nil {
		return err
	}
	if hit == nil || hit.Binary.Path != b.Path {
		detail := "the cache entry is gone"
		if rej != nil {
			detail = "the cache entry no longer matches its install record"
		}
		return &VerifyError{Version: v, URL: b.Path, Kind: KindChecksum, Detail: detail}
	}
	return nil
}

// Reprobe asks a PATH binary again, in the request's directory and
// environment, whether it still reports its version. Other sources are not
// run.
func (in *Installer) Reprobe(ctx context.Context, b Binary, r Request) error {
	if b.Source != SourcePath {
		return nil
	}
	info, err := in.probe(ctx, b.Path, r.ProbeDir, r.ProbeEnv, pathProbeTimeout)
	if err != nil {
		return &VerifyError{Version: b.Version, URL: b.Path, Kind: KindVersionMismatch, Err: err}
	}
	if !in.matches(info, b.Version) {
		return &VerifyError{Version: b.Version, URL: b.Path, Kind: KindVersionMismatch, Detail: info.Version}
	}
	return nil
}
