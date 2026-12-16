//go:build unix

package tfinstall

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// checkTrusted refuses a cache path another local user could have planted or
// could change: a symlink, the wrong file type, another owner, or a mode that
// lets group or others write.
func checkTrusted(fi fs.FileInfo, wantDir bool) error {
	if err := checkType(fi, wantDir); err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("its owner cannot be read")
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("it belongs to uid %d, not to the current user (uid %d)", st.Uid, os.Getuid())
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("its mode %04o lets group or others write it", fi.Mode().Perm())
	}
	return nil
}
