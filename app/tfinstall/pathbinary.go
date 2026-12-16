package tfinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	pathProbeTimeout     = 10 * time.Second
	downloadProbeTimeout = 30 * time.Second
	maxVersionOutput     = 1 << 20
)

// RejectReason says why a candidate binary was not used.
type RejectReason string

const (
	RejectWrapperScript RejectReason = "wrapper-script"
	RejectNotTerraform  RejectReason = "not-named-terraform"
	RejectNotRegular    RejectReason = "not-regular"
	RejectOtherVersion  RejectReason = "other-version"
	RejectProbeFailed   RejectReason = "probe-failed"
	RejectCacheRecord   RejectReason = "cache-record"
)

// Rejection is a candidate that was looked at and not used.
type Rejection struct {
	Path     string
	Resolved string
	Reported VersionInfo
	Reason   RejectReason
}

// VersionInfo is what a binary answers to "version -json".
type VersionInfo struct {
	Version  string
	Platform string
}

// runVersionDefault runs binary with "version -json" in dir, with env plus
// CHECKPOINT_DISABLE=1, and reads its version document.
func runVersionDefault(ctx context.Context, binary, dir string, env []string) (VersionInfo, error) {
	cmd := exec.CommandContext(ctx, binary, "version", "-json")
	cmd.Dir = dir
	cmd.Env = append(append(make([]string, 0, len(env)+1), env...), "CHECKPOINT_DISABLE=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedBuffer{buf: &stdout, left: maxVersionOutput}
	cmd.Stderr = &limitedBuffer{buf: &stderr, left: 4096}
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return VersionInfo{}, fmt.Errorf("%w: %s", err, msg)
		}
		return VersionInfo{}, err
	}
	var doc struct {
		Version  string `json:"terraform_version"`
		Platform string `json:"platform"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		return VersionInfo{}, fmt.Errorf("reading its version document: %w", err)
	}
	if doc.Version == "" {
		return VersionInfo{}, errors.New("its version document has no terraform_version")
	}
	return VersionInfo{Version: doc.Version, Platform: doc.Platform}, nil
}

// limitedBuffer keeps the first left bytes written and drops the rest.
type limitedBuffer struct {
	buf  *bytes.Buffer
	left int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.left > 0 {
		n := min(len(p), b.left)
		b.buf.Write(p[:n])
		b.left -= n
	}
	return len(p), nil
}

// probe asks binary for its version with a timeout.
func (in *Installer) probe(ctx context.Context, binary, dir string, env []string, timeout time.Duration) (VersionInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return in.runVersion(ctx, binary, dir, env)
}

func (in *Installer) matches(info VersionInfo, version string) bool {
	return versionsEqual(info.Version, version) && info.Platform == in.platform.String()
}

// findPath looks for terraform on PATH and accepts it only as a regular file
// named terraform, not a script, that reports exactly version for this
// platform in the probe directory and environment.
func (in *Installer) findPath(ctx context.Context, version string, r Request) (*Result, *Rejection) {
	name := in.binaryName()
	found, err := in.lookPath(name)
	if err != nil || found == "" {
		return nil, nil
	}
	if abs, err := filepath.Abs(found); err == nil {
		found = abs
	}
	resolved, err := filepath.EvalSymlinks(found)
	if err != nil {
		return nil, &Rejection{Path: found, Reason: RejectNotRegular}
	}
	reject := func(reason RejectReason) (*Result, *Rejection) {
		return nil, &Rejection{Path: found, Resolved: resolved, Reason: reason}
	}
	fi, err := os.Stat(resolved)
	if err != nil || !fi.Mode().IsRegular() {
		return reject(RejectNotRegular)
	}
	if !sameBinaryName(filepath.Base(resolved), name, in.platform.OS) {
		return reject(RejectNotTerraform)
	}
	script, err := startsWithShebang(resolved)
	if err != nil {
		return reject(RejectNotRegular)
	}
	if script {
		return reject(RejectWrapperScript)
	}
	info, err := in.probe(ctx, resolved, r.ProbeDir, r.ProbeEnv, pathProbeTimeout)
	if err != nil {
		return reject(RejectProbeFailed)
	}
	if !in.matches(info, version) {
		return nil, &Rejection{Path: found, Resolved: resolved, Reported: info, Reason: RejectOtherVersion}
	}
	return &Result{Binary: Binary{Path: resolved, Version: version, Source: SourcePath}}, nil
}

func sameBinaryName(base, want, goos string) bool {
	if goos == "windows" {
		return strings.EqualFold(base, want)
	}
	return base == want
}

func startsWithShebang(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	head := make([]byte, 2)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return false, err
	}
	return n == 2 && head[0] == '#' && head[1] == '!', nil
}
