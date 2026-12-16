package tfinstall

import (
	"errors"
	"fmt"
)

// ErrKeyExpired is matched (errors.Is) by a *VerifyError whose Kind is
// KindKeyExpired: the signature is by a trusted key that is past its expiry
// at the installer's clock.
var ErrKeyExpired = errors.New("openpgp signing key expired")

// ErrKeyInvalid is matched (errors.Is) by the error New returns for key
// material that is not an armored OpenPGP public key.
var ErrKeyInvalid = errors.New("not an armored OpenPGP public key")

// VerifyKind names the check a download failed.
type VerifyKind string

const (
	KindSignature       VerifyKind = "signature"
	KindKeyExpired      VerifyKind = "key-expired"
	KindChecksum        VerifyKind = "checksum"
	KindArchive         VerifyKind = "archive"
	KindVersionMismatch VerifyKind = "version-mismatch"
)

// DownloadError is a failed request: the network, a status other than 200, a
// timeout, a size limit or a refused redirect.
type DownloadError struct {
	Version string
	URL     string
	Err     error
}

func (e *DownloadError) Error() string {
	if e.Version == "" {
		return fmt.Sprintf("terraform release source %s: %v", e.URL, e.Err)
	}
	return fmt.Sprintf("downloading terraform %s from %s: %v", e.Version, e.URL, e.Err)
}

func (e *DownloadError) Unwrap() error { return e.Err }

// VerifyError is a download that failed a check. Nothing it fetched was
// published or kept.
type VerifyError struct {
	Version string
	URL     string
	Kind    VerifyKind
	Detail  string
	Err     error
}

func (e *VerifyError) Error() string {
	msg := fmt.Sprintf("terraform %s from %s failed the %s check", e.Version, e.URL, e.Kind)
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *VerifyError) Unwrap() error { return e.Err }

// Is makes errors.Is(err, ErrKeyExpired) true for a key-expired failure.
func (e *VerifyError) Is(target error) bool {
	return target == ErrKeyExpired && e.Kind == KindKeyExpired
}

// NoReleaseError is a version the release server does not publish.
type NoReleaseError struct {
	Version string
}

func (e *NoReleaseError) Error() string {
	return fmt.Sprintf("terraform %s is not a published release", e.Version)
}

// NoBuildError is a release without a build for the platform.
type NoBuildError struct {
	Version  string
	Platform Platform
	SumsURL  string
}

func (e *NoBuildError) Error() string {
	return fmt.Sprintf("terraform %s has no build for %s in %s", e.Version, e.Platform, e.SumsURL)
}

// UnsupportedPlatformError is a platform the installer does not download
// for, with no matching terraform on PATH.
type UnsupportedPlatformError struct {
	Version  string
	Platform Platform
}

func (e *UnsupportedPlatformError) Error() string {
	return fmt.Sprintf("terraform %s is not downloaded on %s", e.Version, e.Platform)
}

// CacheError is a cache path that is not safe to run from, or a cache
// directory or file that could not be created or put in place.
type CacheError struct {
	Path string
	Err  error
}

func (e *CacheError) Error() string {
	return fmt.Sprintf("terraform cache %s: %v", e.Path, e.Err)
}

func (e *CacheError) Unwrap() error { return e.Err }
