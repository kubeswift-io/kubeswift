// Package diskimport writes a disk image from a URL to a PersistentVolume. It
// runs in the Job that "swiftctl volume import" creates.
//
// Until the import has succeeded the volume does not look like a disk: on a
// block device the first MiB, with the partition table, is written last; on a
// filesystem the disk is named image.raw last. The launcher refuses both.
package diskimport

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kubeswift-io/kubeswift/internal/diskimage"
)

const (
	// ImageFile is the disk's name on a filesystem volume.
	ImageFile = "image.raw"

	headSize   = 1 << 20
	sectorSize = 512
)

// Options is one import.
type Options struct {
	URL    string
	SHA256 string // of the file as downloaded; "" skips the check

	// Device is a block device, or Dir a mounted filesystem. One is set.
	Device string
	Dir    string
	// Scratch is a directory for a qcow2 image while it is converted.
	Scratch string

	Log io.Writer

	client   *http.Client  // tests
	idle     time.Duration // tests
	progress time.Duration // tests
}

// PermanentError is a failure that a retry would repeat.
type PermanentError struct{ Err error }

func (e *PermanentError) Error() string { return e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

func permanent(format string, args ...any) error {
	return &PermanentError{fmt.Errorf(format, args...)}
}

// Run imports the image.
func Run(ctx context.Context, o Options) error {
	if o.idle == 0 {
		o.idle = time.Minute
	}
	if o.progress == 0 {
		o.progress = 5 * time.Second
	}
	if o.client == nil {
		o.client = newClient()
	}
	t, done, err := openTarget(o)
	if err != nil {
		return err
	}
	if done {
		fmt.Fprintln(o.Log, "the volume already holds the imported disk")
		return nil
	}
	defer t.f.Close()

	dl, err := start(ctx, o)
	if err != nil {
		return err
	}
	defer dl.close()
	if err := o.importFrom(ctx, dl, t); err != nil {
		if errors.Is(err, syscall.ENOSPC) {
			return permanent("the disk does not fit the volume: %w", err)
		}
		return err
	}
	return nil
}

func (o *Options) importFrom(ctx context.Context, dl *download, t *target) error {
	img, compression, err := diskimage.Decompress(dl)
	if err != nil {
		return dl.explain(err)
	}
	r := bufio.NewReaderSize(img, headSize)
	head, err := r.Peek(headSize)
	if err != nil && err != io.EOF {
		return dl.explain(err)
	}
	if compression != "" {
		fmt.Fprintf(o.Log, "the image is %s-compressed\n", compression)
	}
	if diskimage.IsQCOW2(head) {
		return o.importQCOW2(ctx, dl, r, head, t)
	}

	if !diskimage.HasPartitionTable(head) {
		return permanent("the image is neither qcow2 nor a raw disk with a partition table")
	}
	if compression == "" && dl.size > t.size {
		return tooBig(dl.size, t.size)
	}
	fmt.Fprintln(o.Log, "writing the raw disk to the volume")
	head = bytes.Clone(head)
	if _, err := r.Discard(len(head)); err != nil {
		return err
	}
	n, err := diskimage.CopySparse(t.f, int64(len(head)), &limited{r: r, left: t.size - int64(len(head)), size: t.size}, t.zero)
	if err != nil {
		return dl.explain(err)
	}
	if err := dl.verify(); err != nil {
		return err
	}
	return t.commit(head, int64(len(head))+n)
}

func (o *Options) importQCOW2(ctx context.Context, dl *download, r io.Reader, head []byte, t *target) error {
	size, err := diskimage.QCOW2VirtualSize(head)
	if err != nil {
		return &PermanentError{err}
	}
	if size > t.size {
		return tooBig(size, t.size)
	}
	src := filepath.Join(o.Scratch, "source.qcow2")
	f, err := os.OpenFile(src, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(src)
	defer f.Close()
	fmt.Fprintln(o.Log, "downloading the qcow2 image to the node")
	n, err := diskimage.CopySparse(f, 0, r, nil)
	if errors.Is(err, syscall.ENOSPC) {
		// Not %w: it is the node that is full, not the volume.
		return permanent("the node has no room for the qcow2 image while it is converted: %v", err)
	}
	if err != nil {
		return dl.explain(err)
	}
	if err := f.Truncate(n); err != nil {
		return err
	}
	if err := dl.verify(); err != nil {
		return err
	}

	// The format is named, never probed: a qcow2 image holds tenant data.
	source := "driver=raw,file.driver=qcow2,file.file.driver=file,file.file.filename=" + src
	headFile := filepath.Join(o.Scratch, "head.raw")
	defer os.Remove(headFile)
	if err := o.qemuImg(ctx, "convert", "--image-opts", "-O", "raw",
		fmt.Sprintf("%s,offset=0,size=%d", source, min(size, headSize)), headFile); err != nil {
		return err
	}
	diskHead, err := os.ReadFile(headFile)
	if err != nil {
		return err
	}
	if !diskimage.HasPartitionTable(diskHead) {
		return permanent("the qcow2 image has no partition table: it is not a bootable disk")
	}
	if size > headSize {
		if !t.block {
			// qemu-img does not extend a file it did not create.
			if err := t.f.Truncate(size); err != nil {
				return err
			}
		}
		fmt.Fprintf(o.Log, "converting to raw (%s)\n", Bytes(size))
		driver := "file"
		if t.block {
			driver = "host_device"
		}
		if err := o.qemuImg(ctx, "convert", "-p", "-n", "--image-opts", "--target-image-opts",
			fmt.Sprintf("%s,offset=%d", source, headSize),
			fmt.Sprintf("driver=raw,offset=%d,size=%d,file.driver=%s,file.filename=%s", headSize, size-headSize, driver, t.f.Name())); err != nil {
			return err
		}
	}
	return t.commit(diskHead, size)
}

// qemuImg runs qemu-img, logging its progress in steps of 10%.
func (o *Options) qemuImg(ctx context.Context, args ...string) error {
	c := exec.CommandContext(ctx, "qemu-img", args...)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	c.Stdout = &qemuProgress{w: o.Log}
	err := c.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(stderr.String())
	if strings.Contains(msg, "No space left") {
		return permanent("the disk does not fit the volume: %s", msg)
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return fmt.Errorf("run qemu-img: %w", err)
	}
	if !ee.Exited() { // killed, such as out of memory
		return fmt.Errorf("converting the qcow2 image: qemu-img: %w", err)
	}
	return permanent("converting the qcow2 image: %s", msg)
}

// qemuProgress turns "(12.34/100%)\r" into a line per 10%.
type qemuProgress struct {
	w    io.Writer
	next int
}

func (q *qemuProgress) Write(p []byte) (int, error) {
	for _, s := range strings.FieldsFunc(string(p), func(r rune) bool { return r == '\r' || r == '\n' }) {
		var pct float64
		if _, err := fmt.Sscanf(strings.TrimSpace(s), "(%f/100%%)", &pct); err == nil && int(pct) >= q.next {
			fmt.Fprintf(q.w, "converted %d%%\n", int(pct))
			q.next = int(pct)/10*10 + 10
		}
	}
	return len(p), nil
}

func tooBig(disk, volume int64) error {
	return permanent("the disk is %s and the volume holds %s; import it into a bigger volume", Bytes(disk), Bytes(volume))
}

// limited fails, rather than ends, when r holds more than fits.
type limited struct {
	r    io.Reader
	left int64
	size int64
}

func (l *limited) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	if l.left -= int64(n); l.left < 0 {
		return 0, permanent("the disk is bigger than the volume, which holds %s; import it into a bigger volume", Bytes(l.size))
	}
	return n, err
}

// target is the volume.
type target struct {
	f     *os.File
	block bool
	final string // filesystem: the disk's name once complete
	size  int64  // what fits
}

// openTarget opens the volume and takes away what could make it look like a
// disk. done means an earlier attempt of this import completed it.
func openTarget(o Options) (t *target, done bool, err error) {
	if o.Device != "" {
		f, err := os.OpenFile(o.Device, os.O_RDWR, 0)
		if err != nil {
			return nil, false, err
		}
		size, err := f.Seek(0, io.SeekEnd)
		if err == nil && size < headSize {
			err = permanent("the volume holds only %d bytes", size)
		}
		if err == nil {
			_, err = f.WriteAt(make([]byte, headSize), 0)
		}
		if err == nil {
			err = f.Sync()
		}
		if err != nil {
			f.Close()
			return nil, false, err
		}
		return &target{f: f, block: true, size: size}, false, nil
	}

	final := filepath.Join(o.Dir, ImageFile)
	if _, err := os.Lstat(final); err == nil {
		return nil, true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	part := final + ".part"
	if err := os.Remove(part); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	var st unix.Statfs_t
	if err := unix.Statfs(o.Dir, &st); err != nil {
		return nil, false, fmt.Errorf("statfs %s: %w", o.Dir, err)
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false, err
	}
	return &target{f: f, final: final, size: int64(st.Bavail) * st.Bsize}, false, nil
}

// zero clears a range: the volume may hold old data.
func (t *target) zero(off, n int64) error {
	if !t.block {
		return nil // a hole in a new file
	}
	if err := unix.Fallocate(int(t.f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off, n); err == nil {
		return nil
	}
	_, err := t.f.WriteAt(make([]byte, n), off)
	return err
}

// commit makes the volume a disk of size bytes, of which head was held back.
func (t *target) commit(head []byte, size int64) error {
	if !t.block {
		// Hypervisors want whole sectors.
		if err := t.f.Truncate((size + sectorSize - 1) / sectorSize * sectorSize); err != nil {
			return err
		}
	}
	if err := t.f.Sync(); err != nil {
		return fmt.Errorf("flush the volume: %w", err)
	}
	if _, err := t.f.WriteAt(head, 0); err != nil {
		return err
	}
	if err := t.f.Sync(); err != nil {
		return fmt.Errorf("flush the volume: %w", err)
	}
	if t.block {
		return nil
	}
	if err := os.Rename(t.f.Name(), t.final); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(t.final))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func newClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// The checksum is of the file as served, and the image's own
	// compression is handled here.
	tr.DisableCompression = true
	tr.ResponseHeaderTimeout = time.Minute
	return &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return permanent("the server redirects to %s, which is not https", req.URL.Redacted())
		}
		if len(via) > 10 {
			return permanent("the server redirects more than 10 times")
		}
		return nil
	}}
}

// download is the file being downloaded. Its Read counts and hashes.
type download struct {
	body   io.ReadCloser
	cancel context.CancelCauseFunc
	ctx    context.Context
	stop   func() // ends watch
	log    io.Writer
	size   int64 // -1 when the server does not say
	want   string
	sum    hash.Hash
	n      atomic.Int64
	asked  atomic.Int64 // when the Read in progress began (UnixNano), or 0
	err    error        // what ended the body, if not its end
}

func start(ctx context.Context, o Options) (*download, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	d := &download{ctx: ctx, cancel: cancel, log: o.Log, stop: func() {}, want: strings.ToLower(o.SHA256), sum: sha256.New()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.URL, nil)
	if err != nil {
		cancel(nil)
		return nil, &PermanentError{err}
	}
	if req.URL.Scheme != "https" {
		cancel(nil)
		return nil, permanent("the image URL must be https")
	}
	resp, err := o.client.Do(req)
	if err != nil {
		cancel(nil)
		// Without the URL, which can carry a token.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("download from %s: %w", req.URL.Host, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		cancel(nil)
		err := fmt.Errorf("download from %s: the server answered %s", req.URL.Host, resp.Status)
		switch c := resp.StatusCode; {
		case c >= 500, c == http.StatusTooManyRequests, c == http.StatusRequestTimeout:
			return nil, err
		}
		return nil, &PermanentError{err}
	}
	d.body, d.size = resp.Body, resp.ContentLength
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		d.watch(o, stop)
	}()
	d.stop = sync.OnceFunc(func() { close(stop); <-stopped })
	return d, nil
}

// watch logs progress and ends a download that stalls.
func (d *download) watch(o Options, stop <-chan struct{}) {
	tick := time.NewTicker(o.progress)
	defer tick.Stop()
	last := int64(0)
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
		}
		// Only a Read that waits is a stall; a slow volume is not.
		if t := d.asked.Load(); t != 0 && time.Since(time.Unix(0, t)) >= o.idle {
			d.cancel(fmt.Errorf("the download stalled: nothing received for %s", o.idle))
			return
		}
		n := d.n.Load()
		if n == last {
			continue
		}
		last = n
		if d.size > 0 {
			fmt.Fprintf(o.Log, "downloaded %s of %s (%d%%)\n", Bytes(n), Bytes(d.size), n*100/d.size)
		} else {
			fmt.Fprintf(o.Log, "downloaded %s\n", Bytes(n))
		}
	}
}

func (d *download) close() {
	d.stop()
	d.cancel(nil)
	d.body.Close()
}

func (d *download) Read(p []byte) (int, error) {
	d.asked.Store(time.Now().UnixNano())
	n, err := d.body.Read(p)
	d.asked.Store(0)
	d.sum.Write(p[:n])
	d.n.Add(int64(n))
	if err != nil && err != io.EOF {
		if cause := context.Cause(d.ctx); cause != nil {
			err = cause
		}
		d.err = fmt.Errorf("the download broke off after %s: %w", Bytes(d.n.Load()), err)
		return n, d.err
	}
	return n, err
}

// explain returns why reading the image failed: the download, its checksum, or
// the image itself.
func (d *download) explain(err error) error {
	if d.err != nil {
		return d.err
	}
	var bad *diskimage.CorruptError
	if !errors.As(err, &bad) {
		return err
	}
	if verr := d.verify(); verr != nil {
		return verr
	}
	return &PermanentError{err}
}

// verify reads what is left of the file and checks it.
func (d *download) verify() error {
	if _, err := io.Copy(io.Discard, d); err != nil {
		return err
	}
	d.stop()
	fmt.Fprintf(d.log, "download complete (%s)\n", Bytes(d.n.Load()))
	if got := hex.EncodeToString(d.sum.Sum(nil)); d.want != "" && got != d.want {
		return permanent("checksum mismatch: the downloaded file has sha256 %s, expected %s", got, d.want)
	}
	return nil
}

// Bytes formats a size.
func Bytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	v, i := float64(n)/unit, 0
	for ; v >= unit && i < 5; i++ {
		v /= unit
	}
	return fmt.Sprintf("%.1f %ciB", v, "KMGTPE"[i])
}
