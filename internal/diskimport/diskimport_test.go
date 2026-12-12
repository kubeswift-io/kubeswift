package diskimport

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const mib = 1 << 20

// disk is a raw disk with an MBR signature, data, and a hole.
func disk() []byte {
	b := make([]byte, 6*mib)
	rand.New(rand.NewSource(1)).Read(b[:2*mib])
	rand.New(rand.NewSource(2)).Read(b[5*mib:])
	b[510], b[511] = 0x55, 0xaa
	return b
}

func gz(b []byte) []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	_, _ = w.Write(b)
	_ = w.Close()
	return out.Bytes()
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func serve(t *testing.T, h http.HandlerFunc) (string, *http.Client) {
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	c := newClient()
	c.Transport.(*http.Transport).TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	return srv.URL + "/disk?token=secret", c
}

func body(b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		_, _ = w.Write(b)
	}
}

// volume is a stand-in for a PVC that already holds old data.
type volume struct {
	opts Options
	read func(t *testing.T, n int) []byte
}

// volumes returns one block volume of size bytes and one filesystem.
func volumes(t *testing.T, size int) map[string]volume {
	dir := t.TempDir()
	dev := filepath.Join(dir, "dev")
	old := bytes.Repeat([]byte{0xee}, size)
	old[510], old[511] = 0x55, 0xaa
	if err := os.WriteFile(dev, old, 0o600); err != nil {
		t.Fatal(err)
	}
	fs := filepath.Join(dir, "fs")
	if err := os.Mkdir(fs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fs, ImageFile+".part"), old, 0o600); err != nil {
		t.Fatal(err)
	}
	return map[string]volume{
		"block": {Options{Device: dev, Scratch: t.TempDir()}, func(t *testing.T, n int) []byte {
			b, err := os.ReadFile(dev)
			if err != nil || len(b) != size {
				t.Fatalf("device: %d bytes, %v", len(b), err)
			}
			return b[:n]
		}},
		"filesystem": {Options{Dir: fs, Scratch: t.TempDir()}, func(t *testing.T, n int) []byte {
			b, err := os.ReadFile(filepath.Join(fs, ImageFile))
			if err != nil {
				t.Fatal(err)
			}
			return b
		}},
	}
}

// looksImported reports whether the launcher could take the volume for a disk.
func looksImported(v volume) bool {
	if v.opts.Dir != "" {
		_, err := os.Stat(filepath.Join(v.opts.Dir, ImageFile))
		return err == nil
	}
	b, _ := os.ReadFile(v.opts.Device)
	return !bytes.Equal(b[:headSize], make([]byte, headSize))
}

func (v volume) run(url string, c *http.Client, sha string) (string, error) {
	var log bytes.Buffer
	o := v.opts
	o.URL, o.client, o.SHA256, o.Log = url, c, sha, &log
	err := Run(context.Background(), o)
	return log.String(), err
}

func TestImportRaw(t *testing.T) {
	want := disk()
	for name, served := range map[string][]byte{"plain": want, "gzip": gz(want)} {
		url, c := serve(t, body(served))
		for mode, v := range volumes(t, 8*mib) {
			if _, err := v.run(url, c, strings.ToUpper(sum(served))); err != nil {
				t.Errorf("%s, %s: %v", name, mode, err)
				continue
			}
			if !bytes.Equal(v.read(t, len(want)), want) {
				t.Errorf("%s, %s: the disk differs", name, mode)
			}
			// A retry of a finished import must leave it alone or redo it.
			if _, err := v.run(url, c, sum(served)); err != nil || !bytes.Equal(v.read(t, len(want)), want) {
				t.Errorf("%s, %s: second run: %v", name, mode, err)
			}
		}
	}
}

func TestImportQCOW2(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("no qemu-img")
	}
	want := disk()
	dir := t.TempDir()
	raw, q := filepath.Join(dir, "d.raw"), filepath.Join(dir, "d.qcow2")
	if err := os.WriteFile(raw, want, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("qemu-img", "convert", "-f", "raw", "-O", "qcow2", raw, q).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	qcow, _ := os.ReadFile(q)
	for name, served := range map[string][]byte{"plain": qcow, "gzip": gz(qcow)} {
		url, c := serve(t, body(served))
		vs := volumes(t, 8*mib)
		// A regular file stands in for the device, which qemu-img's
		// host_device driver refuses; the cluster test covers that one.
		v := vs["filesystem"]
		if log, err := v.run(url, c, sum(served)); err != nil || !bytes.Equal(v.read(t, 0), want) {
			t.Errorf("%s: %v\n%s", name, err, log)
		}
		if left, _ := os.ReadDir(v.opts.Scratch); len(left) != 0 {
			t.Errorf("%s: scratch not cleaned: %v", name, left)
		}
		for mode, small := range volumes(t, 4*mib) {
			if mode == "filesystem" {
				continue
			}
			if _, err := small.run(url, c, ""); err == nil || !strings.Contains(err.Error(), "the disk is 6.0 MiB and the volume holds 4.0 MiB") {
				t.Errorf("%s: too small: %v", name, err)
			}
		}
	}
}

func TestImportFailures(t *testing.T) {
	good := disk()
	noTable := bytes.Clone(good)
	noTable[510] = 0
	packed := gz(good)
	corrupt := bytes.Clone(packed)
	corrupt[len(corrupt)/2] ^= 0xff

	for _, tc := range []struct {
		name, sha string
		h         http.HandlerFunc
		want      string
		permanent bool
	}{
		{"checksum", sum([]byte("other")), body(good), "checksum mismatch", true},
		{"checksum of a corrupt file", sum(packed), body(corrupt), "checksum mismatch", true},
		{"corrupt", "", body(corrupt), "the gzip data is corrupt", true},
		{"truncated gzip", "", body(packed[:len(packed)/2]), "the gzip data is truncated", true},
		{"a web page", "", body([]byte("<html>login</html>")), "neither qcow2 nor a raw disk", true},
		{"no partition table", "", body(noTable), "neither qcow2 nor a raw disk", true},
		{"not found", "", http.NotFound, "the server answered 404 Not Found", true},
		{"unavailable", "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }, "503 Service Unavailable", false},
		{"redirect to http", "", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://example.com/x", http.StatusFound)
		}, "not https", true},
		{"connection lost", "", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(good)))
			_, _ = w.Write(good[:3*mib])
		}, "the download broke off after", false},
		{"connection lost inside gzip", "", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(packed)))
			_, _ = w.Write(packed[:len(packed)/2])
		}, "the download broke off after", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, c := serve(t, tc.h)
			for mode, v := range volumes(t, 8*mib) {
				_, err := v.run(url, c, tc.sha)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s: got %v, want %q", mode, err, tc.want)
					continue
				}
				var perm *PermanentError
				if errors.As(err, &perm) != tc.permanent {
					t.Errorf("%s: permanent = %v, want %v", mode, !tc.permanent, tc.permanent)
				}
				if strings.Contains(err.Error(), "secret") {
					t.Errorf("%s: the error shows the URL's query: %v", mode, err)
				}
				if looksImported(v) {
					t.Errorf("%s: a failed import looks like a disk", mode)
				}
			}
		})
	}

	// The compressed size says nothing about the disk's: found while writing.
	for name, served := range map[string][]byte{"plain": good, "gzip": packed} {
		url, c := serve(t, body(served))
		v := volumes(t, 4*mib)["block"]
		_, err := v.run(url, c, "")
		var perm *PermanentError
		if !errors.As(err, &perm) || !strings.Contains(err.Error(), "import it into a bigger volume") || looksImported(v) {
			t.Errorf("%s, small volume: %v", name, err)
		}
	}
}

func TestStalledDownload(t *testing.T) {
	release := make(chan struct{})
	url, c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(disk()[:2*mib])
		w.(http.Flusher).Flush()
		<-release
	})
	defer close(release)
	v := volumes(t, 8*mib)["block"]
	o := v.opts
	o.URL, o.client, o.Log, o.idle, o.progress = url, c, io.Discard, 100*time.Millisecond, 10*time.Millisecond
	err := Run(context.Background(), o)
	if err == nil || !strings.Contains(err.Error(), "nothing received for 100ms") {
		t.Errorf("got %v", err)
	}
}

func TestPlainHTTPIsRefused(t *testing.T) {
	v := volumes(t, 2*mib)["block"]
	if _, err := v.run("http://example.com/x", newClient(), ""); err == nil || !strings.Contains(err.Error(), "must be https") {
		t.Errorf("got %v", err)
	}
}
