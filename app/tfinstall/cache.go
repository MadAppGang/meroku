package tfinstall

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// InstallRecord is the content of install.json beside a cached binary.
type InstallRecord struct {
	Version        string    `json:"version"`
	Platform       string    `json:"platform"`
	SHA256         string    `json:"sha256"`
	Size           int64     `json:"size"`
	ZipURL         string    `json:"zip_url"`
	ZipSHA256      string    `json:"zip_sha256"`
	SumsURL        string    `json:"sums_url"`
	KeyFingerprint string    `json:"key_fingerprint"`
	InstalledAt    time.Time `json:"installed_at"`
}

const (
	recordName    = "install.json"
	tempPrefix    = ".tmp-"
	staleTempAge  = 24 * time.Hour
	dirMode       = 0o700
	binaryMode    = 0o700
	recordMode    = 0o600
	maxRecordSize = 64 << 10
)

// fileHash is a binary's SHA-256 as computed once, with the size and
// modification time it had then.
type fileHash struct {
	size    int64
	modTime time.Time
	sum     string
}

func checkType(fi fs.FileInfo, wantDir bool) error {
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return errors.New("it is a symbolic link")
	case wantDir && !fi.IsDir():
		return errors.New("it is not a directory")
	case !wantDir && !fi.Mode().IsRegular():
		return errors.New("it is not a regular file")
	}
	return nil
}

func (in *Installer) versionDir(version string) string {
	return filepath.Join(in.cacheDir, version)
}

func (in *Installer) platformDir(version string) string {
	return filepath.Join(in.cacheDir, version, in.platform.String())
}

// lstatTrusted returns whether path exists, and a *CacheError when it exists
// and fails the trust check.
func lstatTrusted(path string, wantDir bool) (bool, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, &CacheError{Path: path, Err: err}
	}
	if err := checkTrusted(fi, wantDir); err != nil {
		return true, &CacheError{Path: path, Err: err}
	}
	return true, nil
}

// findCache looks up version in the cache without executing anything. It
// returns a hit, or a rejection for an entry that is there and not usable, or
// neither for a miss. A path that fails the trust check is a *CacheError.
func (in *Installer) findCache(version string) (*Result, *Rejection, error) {
	for _, dir := range []string{in.cacheDir, in.versionDir(version), in.platformDir(version)} {
		ok, err := lstatTrusted(dir, true)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			return nil, nil, nil
		}
	}
	bin := in.BinaryPath(version)
	rec := in.RecordPath(version)
	binOK, err := lstatTrusted(bin, false)
	if err != nil {
		return nil, nil, err
	}
	recOK, err := lstatTrusted(rec, false)
	if err != nil {
		return nil, nil, err
	}
	if !binOK && !recOK {
		return nil, nil, nil
	}
	reject := &Rejection{Path: bin, Reason: RejectCacheRecord}
	if !binOK || !recOK {
		return nil, reject, nil
	}
	record, err := readRecord(rec)
	if err != nil || !versionsEqual(record.Version, version) || record.Platform != in.platform.String() {
		return nil, reject, nil
	}
	sum, size, err := in.hashOf(bin)
	if err != nil || size != record.Size || !strings.EqualFold(sum, record.SHA256) {
		return nil, reject, nil
	}
	return &Result{
		Binary: Binary{Path: bin, Version: version, Source: SourceCache},
		Record: &record,
	}, nil, nil
}

func readRecord(path string) (InstallRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		return InstallRecord{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxRecordSize+1))
	if err != nil {
		return InstallRecord{}, err
	}
	if len(data) > maxRecordSize {
		return InstallRecord{}, errors.New("install record too large")
	}
	var r InstallRecord
	if err := json.Unmarshal(data, &r); err != nil {
		return InstallRecord{}, err
	}
	return r, nil
}

// hashOf returns the SHA-256 and size of path, computed once per path for as
// long as its size and modification time stay the same.
func (in *Installer) hashOf(path string) (string, int64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", 0, err
	}
	in.hashMu.Lock()
	h, ok := in.hashes[path]
	in.hashMu.Unlock()
	if ok && h.size == fi.Size() && h.modTime.Equal(fi.ModTime()) {
		return h.sum, h.size, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	hasher := sha256.New()
	n, err := io.Copy(hasher, f)
	if err != nil {
		return "", 0, err
	}
	sum := hex.EncodeToString(hasher.Sum(nil))
	in.rememberHash(path, fi, sum)
	return sum, n, nil
}

func (in *Installer) rememberHash(path string, fi fs.FileInfo, sum string) {
	in.hashMu.Lock()
	in.hashes[path] = fileHash{size: fi.Size(), modTime: fi.ModTime(), sum: sum}
	in.hashMu.Unlock()
}

// ensureDir creates dir with mode 0700 when absent and checks it either way.
// An existing directory is never chmod'ed.
func ensureDir(dir string) error {
	if err := os.Mkdir(dir, dirMode); err != nil && !errors.Is(err, fs.ErrExist) {
		return &CacheError{Path: dir, Err: err}
	}
	if _, err := lstatTrusted(dir, true); err != nil {
		return err
	}
	return nil
}

// prepareVersionDir creates the cache root and the version directory when
// absent, checks both, and removes install directories of this version that
// were abandoned more than a day ago.
func (in *Installer) prepareVersionDir(version string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(in.cacheDir), dirMode); err != nil {
		return "", &CacheError{Path: filepath.Dir(in.cacheDir), Err: err}
	}
	if err := ensureDir(in.cacheDir); err != nil {
		return "", err
	}
	dir := in.versionDir(version)
	if err := ensureDir(dir); err != nil {
		return "", err
	}
	removeStaleTemps(dir, in.now())
	return dir, nil
}

func removeStaleTemps(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), tempPrefix) {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < staleTempAge {
			continue
		}
		_ = os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}

// writeRecord writes record to path (mode 0600, exclusive create) and syncs it.
func writeRecord(path string, record InstallRecord) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, recordMode)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(recordMode); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// publish moves a verified install from tmp into the platform directory: the
// binary first, then its record. Each rename replaces a file of that name
// atomically, so a path another process holds always exists; nothing in the
// platform directory is ever removed.
func (in *Installer) publish(version, tmp string) error {
	dir := in.platformDir(version)
	if err := ensureDir(dir); err != nil {
		return err
	}
	bin := in.BinaryPath(version)
	if err := os.Rename(filepath.Join(tmp, in.binaryName()), bin); err != nil {
		return &CacheError{Path: bin, Err: err}
	}
	rec := in.RecordPath(version)
	if err := os.Rename(filepath.Join(tmp, recordName), rec); err != nil {
		return &CacheError{Path: rec, Err: err}
	}
	// Best effort: both renames are done, and a directory that cannot be
	// synced does not make the published entry wrong.
	_ = syncDir(dir)
	return nil
}
