package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/kubeswift-io/kubeswift/internal/diskimage"
	"github.com/kubeswift-io/kubeswift/internal/oci"
)

// Golden-image publishing CLI (P3 producer side). `image publish` chunks a local
// raw/qcow2 golden VM disk and pushes it to an OCI registry as a sparse,
// zero-skipping, content-addressed artifact — the producer half of the
// SwiftImage.spec.source.oci consumer the controller already ships. It runs
// entirely client-side (no cluster needed), so it composes with packer /
// virt-install / CI pipelines. See docs/registry/golden-images.md.

var (
	publishTo        string
	publishTag       string
	publishChunkMiB  int
	publishOSType    string
	publishInsecure  bool
	publishSignKey   string
	publishKeepInput bool
)

var imageCmd = &cobra.Command{
	Use:   "image",
	Short: "Publish and manage golden VM disk images in an OCI registry",
	Long: `Golden VM disk images in an OCI registry. "image publish" chunks a local raw
or qcow2 disk and pushes it as a content-addressed, zero-skipping artifact that a
SwiftImage can consume via spec.source.oci.`,
	RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
}

var imagePublishCmd = &cobra.Command{
	Use:          "publish [disk | --from-snapshot NAME | --from-guest NAME | --from-image NAME]",
	Short:        "Push a golden disk to an OCI registry: a local raw/qcow2 file, or a disk in the cluster",
	SilenceUsage: true,
	Long: `Chunk a local golden VM disk (raw or qcow2, also gzip- or xz-compressed) and push it to an OCI registry as
a sparse, content-addressed artifact.

The disk is streamed in fixed-size windows: all-zero windows are never stored
(a raw disk is ~90% sparse) and windows already present in the registry are
deduped by content digest — so re-publishing a lightly-changed v1.1 transfers
only the changed blocks. The artifact always stores raw, which is what the
SwiftImage import expects: a gzip or xz input is decompressed first (recognised
by content, not by name), and a qcow2 one converted with qemu-img, in $TMPDIR.

Credentials come from your Docker config (run "docker login <registry>" first);
the push is anonymous if none are present. --sign-key cosign-signs the pushed
artifact (COSIGN_PASSWORD from the environment) so a consumer can verify it.

With --from-snapshot, --from-guest or --from-image the disk is already in the
cluster: swiftctl creates a SwiftImagePublish in the namespace and the
controller publishes it (to a storage location, or --to with its own
connection flags). --tag is required, tags do not move unless
--overwrite-tag, and --wait follows it to the end.

Consume the result from a SwiftImage:

  spec:
    source:
      oci:
        repository: REPO
        tag: TAG`,
	Example: `  swiftctl image publish ubuntu-noble.qcow2 --to ghcr.io/acme/vm-images --tag noble-24.04
  swiftctl image publish appliance.raw.xz --to ghcr.io/acme/vm-images --tag appliance-2
  swiftctl image publish golden.raw --to zot.registry.svc:5000/vm-images --tag base --insecure
  COSIGN_PASSWORD=... swiftctl image publish golden.raw \
    --to ghcr.io/acme/vm-images --tag base --sign-key cosign.key
  swiftctl image publish --from-snapshot web-snap --image web --tag 2026.10 --create-image web-2026-10 --wait
  swiftctl image publish --from-guest web-template --image web --tag 2026.11 --location cluster/registry`,
	Args: func(cmd *cobra.Command, args []string) error {
		if _, _, n := clusterSource(); n > 0 {
			return cobra.NoArgs(cmd, args)
		}
		return cobra.ExactArgs(1)(cmd, args)
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, _, n := clusterSource(); n > 0 {
			return runClusterPublish(cmd)
		}
		if publishTo == "" {
			return fmt.Errorf("--to is required for a local disk")
		}
		return runImagePublish(cmd, args)
	},
}

func init() {
	imagePublishCmd.Flags().StringVar(&publishTo, "to", "", "Target OCI repository WITHOUT a tag, e.g. ghcr.io/acme/vm-images (required for a local disk; with --from-*, an explicit repository instead of a storage location)")
	imagePublishCmd.Flags().StringVar(&publishTag, "tag", "latest", "Artifact tag")
	// 0 means "choose from the disk size" — see chunkSizeFor. A fixed 64 MiB
	// default is right for a small image and wrong for a 30 GiB one, where it
	// means enough sequential blob PUTs to trip a registry's request-rate limit.
	imagePublishCmd.Flags().IntVar(&publishChunkMiB, "chunk-size-mib", 0,
		"Chunk size in MiB (default: scaled to disk size, 64-256). Larger = fewer requests; "+
			"smaller = finer cross-version dedup, but a small size on a large disk can trip a registry rate limit")
	imagePublishCmd.Flags().StringVar(&publishOSType, "os-type", "linux", "OS family recorded in the artifact config: linux | windows")
	imagePublishCmd.Flags().BoolVar(&publishInsecure, "insecure", false, "Allow a plaintext (http) registry — UNSAFE; in-cluster / test registry only")
	imagePublishCmd.Flags().StringVar(&publishSignKey, "sign-key", "", "Path to a cosign private key; when set, cosign-sign the pushed artifact (COSIGN_PASSWORD from env)")
	imagePublishCmd.Flags().BoolVar(&publishKeepInput, "keep-converted", false, "Keep the temporary raw file made from a qcow2 or compressed input (default: delete it)")
	imageCmd.AddCommand(imagePublishCmd)
}

// chunkSizeFor picks a chunk size in MiB from the disk size.
//
// The two costs pull opposite ways. Small chunks dedup better across image
// versions (a changed byte re-uploads one window, not one big one), but a chunk
// is one blob PUT plus one HEAD, and registries rate-limit on request COUNT,
// not bytes. A 30 GiB sparse image is ~8.5 GiB real, which at 64 MiB is ~135
// sequential PUTs — enough to trip GitHub's secondary rate limit partway
// through (#452).
//
// So keep 64 MiB where dedup is what matters and the request count is small,
// and step up for the large golden images where it is the request count that
// decides whether the publish finishes at all. Retry/backoff handles the limit
// when it is hit anyway; this just stops provoking it by default.
//
// An explicit --chunk-size-mib always wins — this is only the default.
func chunkSizeFor(path string) int {
	fi, err := os.Stat(path)
	if err != nil {
		// Sizing is an optimisation; a stat failure here is not worth failing
		// the publish over, and the real open happens moments later anyway.
		return oci.DefaultChunkSizeMiB(0)
	}
	return oci.DefaultChunkSizeMiB(fi.Size())
}

func runImagePublish(cmd *cobra.Command, args []string) error {
	inputPath := args[0]
	out := cmd.OutOrStdout()
	if cmd.Flags().Changed("chunk-size-mib") && publishChunkMiB <= 0 {
		return fmt.Errorf("--chunk-size-mib must be positive")
	}
	if _, err := os.Stat(inputPath); err != nil {
		return fmt.Errorf("input disk %q: %w", inputPath, err)
	}

	// A compressed or qcow2 input is turned into raw first — the artifact stores raw, which is
	// what the SwiftImage import pipeline (download-image -> image.raw) expects.
	rawPath, cleanup, err := ensureRaw(cmd, inputPath)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx := context.Background()
	repo, err := oci.NewRepository(publishTo, publishInsecure)
	if err != nil {
		return err
	}
	ref := publishTo + ":" + publishTag

	chunkMiB := publishChunkMiB
	chosen := ""
	if !cmd.Flags().Changed("chunk-size-mib") {
		chunkMiB = chunkSizeFor(rawPath)
		chosen = " [auto]"
	}
	fmt.Fprintf(out, "Publishing %s -> %s (chunk %d MiB%s)\n", filepath.Base(inputPath), ref, chunkMiB, chosen)

	// A rate-limit backoff can pause for a minute at a time; without this the
	// publish is indistinguishable from a hang.
	notify := oci.WithRetryNotify(func(attempt int, delay time.Duration, err error) {
		fmt.Fprintf(cmd.ErrOrStderr(),
			"  registry rate limit (attempt %d) — waiting %s before retrying: %v\n", attempt, delay.Round(time.Second), err)
	})

	_, res, err := oci.ChunkAndPush(ctx, rawPath, repo, publishTag, int64(chunkMiB)*1024*1024, "raw", publishOSType, notify)
	if err != nil {
		return fmt.Errorf("publish: %w", err)
	}

	// "Not transferred" = sparse (all-zero) windows never stored + chunks already
	// in the registry (deduped). SkippedBytes counts only the deduped subset.
	notTransferred := res.TotalBytes - res.TransferredBytes
	if notTransferred < 0 {
		notTransferred = 0
	}
	savedPct := 0.0
	if res.TotalBytes > 0 {
		savedPct = 100 * float64(notTransferred) / float64(res.TotalBytes)
	}
	fmt.Fprintf(out, "\nPushed %s\n", ref)
	fmt.Fprintf(out, "  digest:      %s\n", res.ManifestDigest)
	fmt.Fprintf(out, "  disk size:   %s\n", humanizeBytes(res.TotalBytes))
	fmt.Fprintf(out, "  transferred: %s (%.1f%% skipped — sparse + deduped)\n",
		humanizeBytes(res.TransferredBytes), savedPct)
	if res.SkippedBytes > 0 {
		fmt.Fprintf(out, "  deduped:     %s already present in the registry\n", humanizeBytes(res.SkippedBytes))
	}

	if publishSignKey != "" {
		// Strict: a signing failure is an error — never report an unsigned push
		// as signed. cosign verify is HTTPS-only, so an --insecure push cannot be
		// verified later (documented in docs/registry/golden-images.md).
		if err := oci.Sign(ctx, publishTo, res.ManifestDigest, publishSignKey, publishInsecure); err != nil {
			return err
		}
		fmt.Fprintf(out, "  signed:      true (cosign, key %s)\n", publishSignKey)
	}

	fmt.Fprintf(out, "\nConsume from a SwiftImage:\n")
	fmt.Fprintf(out, "  spec:\n    source:\n      oci:\n        repository: %s\n        tag: %s\n", publishTo, publishTag)
	if publishInsecure {
		fmt.Fprintf(out, "        insecure: true\n")
	}
	return nil
}

// ensureRaw returns a path to a RAW disk for chunking. A gzip or xz input is
// decompressed and a qcow2 one converted with qemu-img, to temporary files that
// cleanup removes (unless --keep-converted); a raw input is used in place. A
// corrupt or truncated compressed file fails here, before anything is pushed.
func ensureRaw(cmd *cobra.Command, input string) (rawPath string, cleanup func(), err error) {
	var tmps []string
	cleanup = func() {
		for _, p := range tmps {
			_ = os.Remove(p)
		}
	}
	defer func() {
		if err != nil {
			cleanup()
			cleanup = func() {}
		}
	}()

	disk, compressed, err := decompressDisk(cmd, input)
	if err != nil {
		return "", cleanup, err
	}
	if compressed {
		tmps = append(tmps, disk)
	}
	isQcow2, err := looksLikeQCOW2(disk)
	if err != nil {
		return "", cleanup, err
	}
	if isQcow2 {
		qemuImg, lerr := exec.LookPath("qemu-img")
		if lerr != nil {
			return "", cleanup, fmt.Errorf("input %q is qcow2 but qemu-img is not on PATH; install it, or convert the (decompressed) image first:\n  qemu-img convert -f qcow2 -O raw disk.qcow2 golden.raw\nthen: swiftctl image publish golden.raw ...", input)
		}
		raw, err := tempRaw()
		if err != nil {
			return "", cleanup, err
		}
		tmps = append(tmps, raw)
		fmt.Fprintf(cmd.OutOrStdout(), "Converting qcow2 -> raw (qemu-img)...\n")
		conv := exec.CommandContext(context.Background(), qemuImg, "convert", "-f", "qcow2", "-O", "raw", disk, raw)
		conv.Stderr = cmd.ErrOrStderr()
		if err := conv.Run(); err != nil {
			return "", cleanup, fmt.Errorf("qemu-img convert: %w", err)
		}
		if compressed { // the qcow2 is not needed while the push runs
			_ = os.Remove(disk)
			tmps = tmps[1:]
		}
		disk = raw
	}
	if len(tmps) > 0 && publishKeepInput {
		cleanup = func() { fmt.Fprintf(cmd.OutOrStdout(), "(kept converted raw: %s)\n", disk) }
	}
	return disk, cleanup, nil
}

// decompressDisk decompresses a gzip or xz input to a temporary file; any other
// input is returned as it is.
func decompressDisk(cmd *cobra.Command, input string) (path string, compressed bool, err error) {
	in, err := os.Open(input)
	if err != nil {
		return "", false, err
	}
	defer in.Close()
	r, name, err := diskimage.Decompress(in)
	if err != nil {
		return "", false, fmt.Errorf("input %q: %w", input, err)
	}
	if name == "" {
		return input, false, nil
	}
	if path, err = tempRaw(); err != nil {
		return "", false, err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Decompressing %s (%s)...\n", filepath.Base(input), name)
	if err := decompressTo(path, r); err != nil {
		_ = os.Remove(path)
		return "", false, fmt.Errorf("input %q: %w", input, err)
	}
	return path, true, nil
}

func decompressTo(path string, r io.Reader) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	n, err := diskimage.CopySparse(f, 0, r, nil)
	if err != nil {
		return err
	}
	if err := f.Truncate(n); err != nil {
		return err
	}
	return f.Close()
}

func tempRaw() (string, error) {
	tmp, err := os.CreateTemp("", "swiftctl-golden-*.raw")
	if err != nil {
		return "", err
	}
	return tmp.Name(), tmp.Close()
}

// looksLikeQCOW2 reports whether the file begins with the qcow2 magic. A file
// shorter than the magic is not qcow2.
func looksLikeQCOW2(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	head := make([]byte, 4)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return false, err
	}
	return diskimage.IsQCOW2(head[:n]), nil
}

// humanizeBytes renders a byte count as a human-readable string (binary units).
func humanizeBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
