// Command mkzip packages a compiled Lambda bootstrap into a deployment zip.
//
// Terraform's local-exec provisioner runs it instead of the `zip` CLI, which is
// absent from plenty of build images. Go is already a hard requirement for
// building the function, so this adds no new dependency and it sets the
// executable bit portably — a bootstrap without 0755 fails at runtime with
// Runtime.InvalidEntrypoint.
//
// Data files the function reads at startup (targets.json) are added with -add,
// which may be repeated. Each is stored at the root of the archive under its
// base name, mode 0644.
//
//	go run ./tools/mkzip -in .build/dev/bootstrap -add .build/dev/targets.json -out .build/dev/ci_lambda.zip
package main

import (
	"archive/zip"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// fileList is a repeatable string flag.
type fileList []string

func (f *fileList) String() string { return strings.Join(*f, ",") }

func (f *fileList) Set(v string) error {
	*f = append(*f, v)
	return nil
}

func main() {
	in := flag.String("in", "", "path to the compiled bootstrap binary")
	out := flag.String("out", "", "path of the zip to write")
	var extra fileList
	flag.Var(&extra, "add", "path of a data file to store at the zip root (repeatable)")
	flag.Parse()

	if *in == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "mkzip: both -in and -out are required")
		os.Exit(2)
	}

	if err := run(*in, *out, extra...); err != nil {
		fmt.Fprintf(os.Stderr, "mkzip: %v\n", err)
		os.Exit(1)
	}
}

func run(in, out string, extra ...string) error {
	info, err := os.Stat(in)
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		return fmt.Errorf("%s is empty", in)
	}

	names := map[string]string{filepath.Base(in): in}
	for _, path := range extra {
		name := filepath.Base(path)
		if prev, ok := names[name]; ok {
			return fmt.Errorf("%s and %s would both be stored as %s", prev, path, name)
		}
		names[name] = path
	}

	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}

	// Write to a temporary file and rename, so a concurrent reader never sees
	// a half-written archive.
	tmp, err := os.CreateTemp(filepath.Dir(out), ".mkzip-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	zw := zip.NewWriter(tmp)
	if err := addFile(zw, in, 0o755); err != nil {
		_ = tmp.Close()
		return err
	}
	for _, path := range extra {
		if err := addFile(zw, path, 0o644); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := zw.Close(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// CreateTemp makes the file 0600; the archive is not a secret and may be
	// read by a different user in CI.
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}

	return os.Rename(tmpName, out)
}

// addFile stores path at the root of the archive under its base name.
func addFile(zw *zip.Writer, path string, mode os.FileMode) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	info, err := src.Stat()
	if err != nil {
		return err
	}

	hdr := &zip.FileHeader{
		Name:     filepath.Base(path),
		Method:   zip.Deflate,
		Modified: info.ModTime(),
	}
	hdr.SetMode(mode)

	w, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, src)
	return err
}
