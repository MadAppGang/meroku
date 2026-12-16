package tfinstall_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tf "madappgang.com/meroku/tfinstall"
)

func TestTFVersionCache(t *testing.T) {
	ctx := context.Background()
	req := tf.Request{Version: version}
	for _, fault := range strings.Fields("root version platform binary record symlink hash size platformID versionID absent malformed") {
		t.Run(fault, func(t *testing.T) {
			o := options(t)
			in := installer(t, o)
			damaged(t, in)
			bin, rec := in.BinaryPath(version), in.RecordPath(version)
			dir := filepath.Dir(bin)
			unsafe := map[string]string{"root": o.CacheDir, "version": filepath.Dir(dir), "platform": dir, "binary": bin, "record": rec, "symlink": bin}[fault]
			if unsafe != "" {
				if fault == "symlink" {
					must(t, os.Rename(bin, bin+".other"))
					must(t, os.Symlink(bin+".other", bin))
				} else {
					must(t, os.Chmod(unsafe, 0770))
				}
				_, err := in.Ensure(ctx, req)
				var bad *tf.CacheError
				if !errors.As(err, &bad) || bad.Path != unsafe {
					t.Errorf("unsafe path %s: %v", unsafe, err)
				}
				if string(read(t, bin)) != "old" || string(read(t, rec)) != "{}" {
					t.Error("unsafe cache modified")
				}
				return
			}
			record := tf.InstallRecord{Version: version, Platform: "linux_amd64", SHA256: digest([]byte("old")), Size: 3}
			switch fault {
			case "hash":
				record.SHA256 = digest([]byte("new"))
			case "size":
				record.Size++
			case "platformID":
				record.Platform = "darwin_arm64"
			case "versionID":
				record.Version = "1.17.3"
			}
			data, err := json.Marshal(record)
			must(t, err)
			if fault == "malformed" {
				data = []byte("{")
			}
			if fault == "absent" {
				must(t, os.Remove(rec))
			} else {
				must(t, os.WriteFile(rec, data, 0600))
			}
			got, found, err := in.Find(ctx, req)
			must(t, err)
			if found || len(got.Rejections) != 1 || got.Rejections[0].Reason != tf.RejectCacheRecord {
				t.Errorf("corruption: %+v found=%v", got, found)
			}
			if string(read(t, bin)) != "old" {
				t.Error("invalid binary altered")
			}
		})
	}
}

func TestTFVersionConcurrent(t *testing.T) {
	key := signingKey(t)
	for _, shared := range []bool{true, false} {
		r := signedRelease(t, key, "")
		first := installer(t, r.o)
		damaged(t, first)
		start := make(chan struct{})
		type outcome struct {
			result tf.Result
			err    error
		}
		results := make(chan outcome, 6)
		for range cap(results) {
			in := first
			if !shared {
				in = installer(t, r.o)
			}
			go func() {
				<-start
				got, err := in.Ensure(context.Background(), tf.Request{Version: version})
				results <- outcome{got, err}
			}()
		}
		close(start)
		for range cap(results) {
			out := <-results
			if out.err != nil || out.result.Binary.Path != first.BinaryPath(version) || out.result.Record == nil || out.result.Record.SHA256 != digest([]byte(payload)) {
				t.Errorf("shared=%t: %+v, %v", shared, out.result, out.err)
				continue
			}
			if string(read(t, out.result.Binary.Path)) != payload {
				t.Error("incomplete binary")
			}
		}
		if shared && r.zips.Load() != 1 {
			t.Errorf("shared installer downloaded %d archives", r.zips.Load())
		}
	}
}
