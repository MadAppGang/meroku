package tfinstall

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
)

// extractBinary copies the one regular entry named name out of the zip at
// zipPath to dest (mode 0700, exclusive create) and returns its SHA-256 and
// size. Every other entry is ignored and never written.
func extractBinary(zipPath, name, dest string) (string, int64, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", 0, fmt.Errorf("the zip cannot be read: %w", err)
	}
	defer zr.Close()
	var entry *zip.File
	for _, f := range zr.File {
		if f.Name == name && f.Mode().IsRegular() {
			entry = f
			break
		}
	}
	if entry == nil {
		return "", 0, fmt.Errorf("the zip has no entry named %s", name)
	}
	if entry.UncompressedSize64 > maxBinaryBytes {
		return "", 0, fmt.Errorf("the binary is larger than %d MiB", maxBinaryBytes>>20)
	}
	size := int64(entry.UncompressedSize64)
	rc, err := entry.Open()
	if err != nil {
		return "", 0, fmt.Errorf("the zip entry cannot be opened: %w", err)
	}
	defer rc.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, binaryMode)
	if err != nil {
		return "", 0, err
	}
	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, hasher), io.LimitReader(rc, size+1))
	if err == nil && n != size {
		err = fmt.Errorf("the entry holds %d bytes, not the %d it declares", n, size)
	}
	if err == nil {
		err = out.Chmod(binaryMode)
	}
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		if errors.Is(err, zip.ErrChecksum) {
			err = errors.New("the zip entry fails its CRC check")
		}
		return "", 0, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), n, nil
}
