package tfinstall_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	tf "madappgang.com/meroku/tfinstall"
)

const payload = "synthetic terraform bytes"
const zipName = "terraform_" + version + "_linux_amd64.zip"
const prefix = "/terraform/" + version + "/"
const sumsName = "terraform_" + version + "_SHA256SUMS"

func digest(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
func read(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	must(t, err)
	return b
}

type release struct {
	o           tf.Options
	archive     []byte
	fingerprint string
	zips        atomic.Int32
}

func signedRelease(t *testing.T, key *openpgp.Entity, fault string) *release {
	t.Helper()
	r := &release{o: options(t), fingerprint: fmt.Sprintf("%X", key.PrimaryKey.Fingerprint)}
	var pub, archive, sig bytes.Buffer
	a, err := armor.Encode(&pub, openpgp.PublicKeyType, nil)
	must(t, err)
	must(t, key.Serialize(a))
	must(t, a.Close())
	r.o.Keyring = pub.Bytes()
	z := zip.NewWriter(&archive)
	entry := "terraform"
	if fault == "missing" {
		entry = "nested/terraform"
	}
	for _, name := range []string{"LICENSE.txt", entry} {
		w, err := z.Create(name)
		must(t, err)
		_, err = io.WriteString(w, payload)
		must(t, err)
	}
	must(t, z.Close())
	r.archive = archive.Bytes()
	if fault == "archive" {
		r.archive = []byte("not a zip")
	}
	name := zipName
	if fault == "build" {
		name = "terraform_" + version + "_darwin_arm64.zip"
	}
	sums := []byte(digest(r.archive) + "  " + name + "\n")
	must(t, openpgp.DetachSign(&sig, key, bytes.NewReader(sums), nil))
	switch fault {
	case "signature":
		sums = append(sums, '\n')
	case "checksum":
		r.archive = append(r.archive, 0)
	case "size":
		sums = bytes.Repeat([]byte("x"), 65537)
	case "sigsize":
		sig.Reset()
		sig.Write(bytes.Repeat([]byte("x"), 16385))
	case "version":
		r.o.RunVersion = func(context.Context, string, string, []string) (tf.VersionInfo, error) {
			return tf.VersionInfo{Version: "1.20.0", Platform: "linux_amd64"}, nil
		}
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Method != "GET" {
			t.Errorf("unexpected method %s", q.Method)
			w.WriteHeader(405)
			return
		}
		switch q.URL.Path {
		case prefix + sumsName:
			switch fault {
			case "404":
				w.WriteHeader(404)
				return
			case "503":
				w.WriteHeader(503)
				return
			case "redirect":
				http.Redirect(w, q, q.URL.Path, 302)
				return
			}
			w.Write(sums)
		case prefix + sumsName + ".sig":
			w.Write(sig.Bytes())
		case prefix + zipName:
			r.zips.Add(1)
			w.Write(r.archive)
		default:
			t.Errorf("unexpected release path %s", q.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	r.o.BaseURL = srv.URL + "/terraform"
	r.o.HTTPClient = srv.Client()
	return r
}

func signingKey(t *testing.T) *openpgp.Entity {
	t.Helper()
	k, err := openpgp.NewEntity("Fixture", "", "fixture@example.invalid", nil)
	must(t, err)
	return k
}

func sameRecord(t *testing.T, got, want *tf.InstallRecord) bool {
	t.Helper()
	if got == nil {
		return false
	}
	a, b := *got, *want
	a.InstalledAt = a.InstalledAt.UTC()
	b.InstalledAt = b.InstalledAt.UTC()
	return a == b
}

func TestTFVersionRelease(t *testing.T) {
	r := signedRelease(t, signingKey(t), "")
	in := installer(t, r.o)
	ctx := context.Background()
	var last int64
	req := tf.Request{Version: version, Progress: func(done, total int64) {
		if done <= last || total != -1 && total != int64(len(r.archive)) {
			t.Errorf("progress %d/%d after %d", done, total, last)
		}
		last = done
	}}
	got, err := in.Ensure(ctx, req)
	must(t, err)
	dir := filepath.Join(r.o.CacheDir, version, "linux_amd64")
	bin, rec := filepath.Join(dir, "terraform"), filepath.Join(dir, "install.json")
	if got.Binary.Path != bin || got.Binary.Source != tf.SourceDownload || got.Binary.Version != version || in.BinaryPath(version) != bin || in.RecordPath(version) != rec || string(read(t, bin)) != payload {
		t.Fatalf("publication: %+v", got)
	}
	for p, mode := range map[string]os.FileMode{r.o.CacheDir: 0700, filepath.Dir(dir): 0700, dir: 0700, bin: 0700, rec: 0600} {
		s, err := os.Stat(p)
		must(t, err)
		if s.Mode().Perm() != mode {
			t.Errorf("%s mode %o", p, s.Mode().Perm())
		}
	}
	var record tf.InstallRecord
	must(t, json.Unmarshal(read(t, rec), &record))
	base := r.o.BaseURL + "/" + version + "/"
	if !sameRecord(t, got.Record, &record) || record.Version != version || record.Platform != "linux_amd64" || record.Size != int64(len(payload)) || record.SHA256 != digest([]byte(payload)) || record.ZipSHA256 != digest(r.archive) || record.KeyFingerprint != r.fingerprint || record.ZipURL != base+zipName || record.SumsURL != base+sumsName {
		t.Errorf("record: %+v vs %+v", record, got.Record)
	}
	if got.Download == nil || got.Download.Bytes != int64(len(r.archive)) || last == 0 {
		t.Errorf("download %+v progress %d", got.Download, last)
	}
	o := options(t)
	o.CacheDir = r.o.CacheDir
	o.Keyring = r.o.Keyring
	candidate := filepath.Join(t.TempDir(), "terraform")
	must(t, os.WriteFile(candidate, []byte("other"), 0700))
	o.LookPath = func(string) (string, error) { return candidate, nil }
	hit, err := installer(t, o).Ensure(ctx, tf.Request{Version: version})
	must(t, err)
	if hit.Binary.Path != bin || hit.Binary.Source != tf.SourceCache || hit.Download != nil || !sameRecord(t, hit.Record, &record) {
		t.Errorf("offline hit: %+v", hit)
	}
}

func damaged(t *testing.T, in *tf.Installer) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(in.BinaryPath(version)), 0700))
	must(t, os.WriteFile(in.BinaryPath(version), []byte("old"), 0700))
	must(t, os.WriteFile(in.RecordPath(version), []byte("{}"), 0600))
}

func TestTFVersionRefusal(t *testing.T) {
	key := signingKey(t)
	for _, fault := range strings.Fields("404 503 redirect size sigsize build signature checksum missing archive version") {
		t.Run(fault, func(t *testing.T) {
			r := signedRelease(t, key, fault)
			marker := filepath.Join(t.TempDir(), "executed")
			if fault != "version" {
				r.o.RunVersion = func(context.Context, string, string, []string) (tf.VersionInfo, error) {
					return tf.VersionInfo{}, os.WriteFile(marker, []byte("started"), 0600)
				}
			}
			in := installer(t, r.o)
			damaged(t, in)
			_, err := in.Ensure(context.Background(), tf.Request{Version: version})
			var download *tf.DownloadError
			var missing *tf.NoReleaseError
			var build *tf.NoBuildError
			var bad *tf.VerifyError
			ok := false
			switch fault {
			case "404":
				ok = errors.As(err, &missing) && missing.Version == version
			case "503", "redirect", "size", "sigsize":
				ok = errors.As(err, &download) && download.Version == version && strings.HasPrefix(download.URL, r.o.BaseURL)
			case "build":
				ok = errors.As(err, &build) && build.Platform == linux && build.Version == version
			default:
				kind := map[string]tf.VerifyKind{"signature": tf.KindSignature, "checksum": tf.KindChecksum, "missing": tf.KindArchive, "archive": tf.KindArchive, "version": tf.KindVersionMismatch}[fault]
				ok = errors.As(err, &bad) && bad.Kind == kind && bad.Version == version
			}
			absent(t, marker)
			if !ok {
				t.Errorf("wrong failure: %T %v", err, err)
			}
			if fault == "signature" && r.zips.Load() != 0 {
				t.Error("served zip despite invalid signature")
			}
			if string(read(t, in.BinaryPath(version))) != "old" || string(read(t, in.RecordPath(version))) != "{}" {
				t.Error("failed verification replaced cache")
			}
			must(t, filepath.WalkDir(r.o.CacheDir, func(p string, d os.DirEntry, err error) error {
				if err == nil && strings.HasPrefix(d.Name(), ".tmp-") {
					t.Errorf("left temporary entry %s", p)
				}
				return err
			}))
		})
	}
}
