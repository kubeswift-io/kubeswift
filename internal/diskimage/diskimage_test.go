package diskimage

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ulikunitz/xz"
)

func gz(t *testing.T, b []byte) []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	_, _ = w.Write(b)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func xzip(t *testing.T, b []byte) []byte {
	var out bytes.Buffer
	w, err := xz.NewWriter(&out)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(b)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func readAll(b []byte) ([]byte, string, error) {
	r, name, err := Decompress(bytes.NewReader(b))
	if err != nil {
		return nil, name, err
	}
	got, err := io.ReadAll(r)
	return got, name, err
}

func TestDecompress(t *testing.T) {
	data := make([]byte, 300_000)
	rand.New(rand.NewSource(1)).Read(data)
	flip := func(b []byte, i int) []byte {
		b = bytes.Clone(b)
		b[i] ^= 0xff
		return b
	}
	g, x := gz(t, data), xzip(t, data)

	for _, tc := range []struct {
		name, compression string
		in                []byte
	}{
		{"plain", "", data},
		{"short plain", "", data[:3]},
		{"gzip", "gzip", g},
		{"gzip in two members", "gzip", append(gz(t, data[:1000]), gz(t, data[1000:])...)},
		{"xz", "xz", x},
		{"xz in two streams", "xz", append(xzip(t, data[:1000]), xzip(t, data[1000:])...)},
	} {
		got, name, err := readAll(tc.in)
		want := data
		if tc.name == "short plain" {
			want = data[:3]
		}
		if err != nil || name != tc.compression || !bytes.Equal(got, want) {
			t.Errorf("%s: compression %q, %d bytes, err %v", tc.name, name, len(got), err)
		}
	}

	for _, tc := range []struct {
		name, want string
		in         []byte
	}{
		{"gzip cut in the data", "the gzip data is truncated", g[:len(g)/2]},
		{"gzip cut in the header", "the gzip data is truncated", g[:5]},
		{"gzip without its checksum", "the gzip data is truncated", g[:len(g)-8]},
		{"gzip with a changed byte", "the gzip data is corrupt", flip(g, len(g)/2)},
		{"gzip with a wrong checksum", "the gzip data is corrupt", flip(g, len(g)-6)},
		{"xz cut in the data", "the xz data is truncated", x[:len(x)/2]},
		{"xz cut in the header", "the xz data is truncated", x[:8]},
		{"xz without its footer", "the xz data is truncated", x[:len(x)-12]},
		{"xz with a changed byte", "the xz data is corrupt", flip(x, len(x)/2)},
	} {
		_, _, err := readAll(tc.in)
		var bad *CorruptError
		if !errors.As(err, &bad) || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", tc.name, err, tc.want)
		}
	}

	if _, _, err := readAll([]byte("\x28\xb5\x2f\xfdxxxx")); err == nil || !strings.Contains(err.Error(), "zstd-compressed") {
		t.Errorf("zstd: %v", err)
	}
}

func TestQCOW2VirtualSize(t *testing.T) {
	hdr := func(version uint32, backing, size, features uint64) []byte {
		h := make([]byte, 104)
		copy(h, qcow2Magic)
		binary.BigEndian.PutUint32(h[4:], version)
		binary.BigEndian.PutUint64(h[8:], backing)
		binary.BigEndian.PutUint64(h[24:], size)
		binary.BigEndian.PutUint64(h[72:], features)
		return h
	}
	if n, err := QCOW2VirtualSize(hdr(3, 0, 1<<30, 1)); n != 1<<30 || err != nil {
		t.Errorf("v3: %d, %v", n, err)
	}
	// Version 2 has no feature bits there.
	if n, err := QCOW2VirtualSize(hdr(2, 0, 1<<30, 4)); n != 1<<30 || err != nil {
		t.Errorf("v2: %d, %v", n, err)
	}
	for name, h := range map[string][]byte{
		"backing file":  hdr(3, 104, 1<<30, 0),
		"external data": hdr(3, 0, 1<<30, 4),
		"version 9":     hdr(9, 0, 1<<30, 0),
		"no size":       hdr(3, 0, 0, 0),
		"huge size":     hdr(3, 0, 1<<63, 0),
		"short":         hdr(3, 0, 1<<30, 0)[:80],
		"raw":           make([]byte, 104),
	} {
		if _, err := QCOW2VirtualSize(h); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCopySparse(t *testing.T) {
	data := make([]byte, 5*blockSize+100)
	for i := 2 * blockSize; i < 3*blockSize; i++ {
		data[i] = byte(i)
	}
	data[len(data)-1] = 1
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// One byte at a time would be slow; odd sizes are enough.
	n, err := CopySparse(f, 0, &oddReader{bytes.NewReader(data)}, nil)
	if n != int64(len(data)) || err != nil {
		t.Fatalf("copied %d, %v", n, err)
	}
	got, _ := os.ReadFile(f.Name())
	if !bytes.Equal(got, data) {
		t.Error("content differs")
	}

	if _, err := CopySparse(f, 0, io.MultiReader(strings.NewReader("abc"), failing{}), nil); err != io.ErrUnexpectedEOF {
		t.Errorf("a failed read passed for the end: %v", err)
	}
}

type oddReader struct{ r io.Reader }

func (o *oddReader) Read(p []byte) (int, error) { return o.r.Read(p[:min(len(p), 70_001)]) }

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
