// disk-import writes a disk image from a URL to a PVC. "swiftctl volume import"
// runs it as a Job.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/kubeswift-io/kubeswift/internal/diskimport"
)

// exitPermanent tells the Job not to retry (its podFailurePolicy).
const exitPermanent = 42

func main() {
	o := diskimport.Options{Log: os.Stdout}
	flag.StringVar(&o.URL, "url", "", "https URL of the image: raw or qcow2, plain or compressed with gzip or xz")
	flag.StringVar(&o.SHA256, "sha256", "", "expected sha256 of the file as downloaded")
	flag.StringVar(&o.Device, "device", "", "block device to write")
	flag.StringVar(&o.Dir, "dir", "", "filesystem to write "+diskimport.ImageFile+" in")
	flag.StringVar(&o.Scratch, "scratch", os.TempDir(), "directory for a qcow2 image while it is converted")
	flag.Parse()
	if o.URL == "" || (o.Device == "") == (o.Dir == "") {
		fmt.Fprintln(os.Stderr, "need --url and one of --device and --dir")
		os.Exit(exitPermanent)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	err := diskimport.Run(ctx, o)
	if err == nil {
		fmt.Println("import complete")
		return
	}
	fmt.Fprintln(os.Stderr, "import failed:", err)
	// swiftctl reads the reason from the pod's status.
	_ = os.WriteFile("/dev/termination-log", []byte(err.Error()), 0o644)
	var perm *diskimport.PermanentError
	if errors.As(err, &perm) {
		os.Exit(exitPermanent)
	}
	os.Exit(1)
}
