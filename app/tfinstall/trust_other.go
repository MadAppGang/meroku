//go:build !unix

package tfinstall

import (
	"errors"
	"io/fs"
)

// checkTrusted trusts no cache entry: ownership and mode bits are Unix
// notions, so nothing here can show that another account did not write the
// file. The installer does not download on these platforms either.
func checkTrusted(fi fs.FileInfo, wantDir bool) error {
	if err := checkType(fi, wantDir); err != nil {
		return err
	}
	return errors.New("cache entries are trusted only on Unix")
}
