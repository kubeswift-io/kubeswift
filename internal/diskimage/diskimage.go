// Package diskimage reads the disk image formats KubeSwift accepts from
// outside the cluster: raw and qcow2, each also gzip- or xz-compressed. Formats
// are recognised by content, not by file name.
package diskimage

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/ulikunitz/xz"
)

// qcow2Magic is the 4-byte qcow2 header ("QFI\xfb").
var qcow2Magic = []byte{0x51, 0x46, 0x49, 0xfb}

var compressions = []struct {
	name  string
	magic []byte
	open  func(io.Reader) (io.Reader, error) // nil: recognised, not supported
}{
	{"gzip", []byte{0x1f, 0x8b, 0x08}, func(r io.Reader) (io.Reader, error) { return gzip.NewReader(r) }},
	{"xz", []byte{0xfd, '7', 'z', 'X', 'Z', 0x00}, func(r io.Reader) (io.Reader, error) { return xz.NewReader(r) }},
	{"zstd", []byte{0x28, 0xb5, 0x2f, 0xfd}, nil},
	{"bzip2", []byte("BZh"), nil},
}

// CorruptError is compressed data that is damaged or ends early.
type CorruptError struct {
	Compression string
	Err         error
}

func (e *CorruptError) Error() string {
	if errors.Is(e.Err, io.ErrUnexpectedEOF) {
		return fmt.Sprintf("the %s data is truncated", e.Compression)
	}
	return fmt.Sprintf("the %s data is corrupt: %v", e.Compression, e.Err)
}

func (e *CorruptError) Unwrap() error { return e.Err }

// Decompress returns the disk image in r and the name of the compression it was
// in ("" for none). An error in the compressed data surfaces as a *CorruptError
// from this call or from Read; only a Read that ends in io.EOF has seen a
// complete, checked stream.
func Decompress(r io.Reader) (io.Reader, string, error) {
	br := bufio.NewReaderSize(r, 1<<20)
	head, err := br.Peek(6)
	if err != nil && err != io.EOF {
		return nil, "", err
	}
	for _, c := range compressions {
		if !bytes.HasPrefix(head, c.magic) {
			continue
		}
		if c.open == nil {
			return nil, c.name, fmt.Errorf("%s-compressed disk images are not supported; use raw or qcow2, plain or compressed with gzip or xz", c.name)
		}
		d, err := c.open(br)
		if err != nil {
			return nil, c.name, corrupt(c.name, err)
		}
		return &decompressor{r: d, name: c.name}, c.name, nil
	}
	return br, "", nil
}

type decompressor struct {
	r    io.Reader
	name string
}

func (d *decompressor) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	if err != nil && err != io.EOF {
		err = corrupt(d.name, err)
	}
	return n, err
}

func corrupt(name string, err error) error {
	if err == io.EOF { // inside a header
		err = io.ErrUnexpectedEOF
	}
	return &CorruptError{Compression: name, Err: err}
}

// IsQCOW2 reports whether head, the start of an image, is a qcow2 header.
func IsQCOW2(head []byte) bool { return bytes.HasPrefix(head, qcow2Magic) }

// QCOW2VirtualSize returns the size of the disk in a qcow2 image, whose first
// 104 bytes are head. An image that refers to another file is refused: reading
// it would read that file.
func QCOW2VirtualSize(head []byte) (int64, error) {
	if len(head) < 104 || !IsQCOW2(head) {
		return 0, errors.New("not a complete qcow2 header")
	}
	version := binary.BigEndian.Uint32(head[4:])
	if version != 2 && version != 3 {
		return 0, fmt.Errorf("qcow2 version %d is not supported", version)
	}
	if binary.BigEndian.Uint64(head[8:]) != 0 {
		return 0, errors.New("the qcow2 image has a backing file; flatten it first (qemu-img convert)")
	}
	const externalData = 1 << 2
	if version == 3 && binary.BigEndian.Uint64(head[72:])&externalData != 0 {
		return 0, errors.New("the qcow2 image has an external data file; flatten it first (qemu-img convert)")
	}
	size := binary.BigEndian.Uint64(head[24:])
	if size == 0 || size > 1<<62 {
		return 0, fmt.Errorf("the qcow2 header gives a disk size of %d bytes", size)
	}
	return int64(size), nil
}

// HasPartitionTable reports whether head, at least the first 4104 bytes of a
// raw disk, has an MBR or GPT. It is the check the launcher makes before it
// boots a disk (rust/swiftletd/src/existing_disk.rs).
func HasPartitionTable(head []byte) bool {
	at := func(off int, want string) bool {
		return len(head) >= off+len(want) && string(head[off:off+len(want)]) == want
	}
	return at(510, "\x55\xaa") || at(512, "EFI PART") || at(4096, "EFI PART")
}

const blockSize = 1 << 20

// CopySparse writes r to f from offset off and returns the bytes r held.
// All-zero blocks go to zero, or are skipped when zero is nil (a new file reads
// as zeros there; the caller sets its final size).
func CopySparse(f *os.File, off int64, r io.Reader, zero func(off, n int64) error) (int64, error) {
	buf := make([]byte, blockSize)
	empty := make([]byte, blockSize)
	var total int64
	for {
		// Not io.ReadFull: it reports a short last block and a reader that
		// failed with ErrUnexpectedEOF alike.
		n, err := 0, error(nil)
		for n < len(buf) && err == nil {
			var m int
			m, err = r.Read(buf[n:])
			n += m
		}
		if err != nil && err != io.EOF {
			return total, err
		}
		if n > 0 {
			var werr error
			if !bytes.Equal(buf[:n], empty[:n]) {
				_, werr = f.WriteAt(buf[:n], off+total)
			} else if zero != nil {
				werr = zero(off+total, int64(n))
			}
			if werr != nil {
				return total, werr
			}
			total += int64(n)
		}
		if err == io.EOF {
			return total, nil
		}
	}
}
