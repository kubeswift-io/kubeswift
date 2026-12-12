// snapshot-oras — the OCI-registry (ORAS) uploader/downloader for KubeSwift
// SwiftSnapshot/SwiftRestore (Snapshot "oci" backend).
//
// It packages a node-local snapshot directory (config.json/state.json/
// memory-ranges) as an OCI artifact and pushes/pulls it to/from any OCI
// registry via ORAS. Each file becomes one title-annotated layer, so a shared
// golden base dedups by digest and ORAS verifies every blob on pull. The
// registry is a declared external dependency (Harbor / Zot / a cloud registry),
// never embedded. Run as a short-lived Job container:
//
//	snapshot-oras --mode=upload   --dir=/snap --repository=REPO --tag=TAG [--insecure] [--snapshot=ns/name] [--include-memory]
//	snapshot-oras --mode=download --dir=/snap --repository=REPO --tag=TAG [--digest=sha256:...] [--insecure]
//	snapshot-oras --mode=delete   --repository=REPO --digest=sha256:... [--tag=TAG] [--insecure]
//
// It also chunks/reassembles a golden raw VM disk (P3 — sparse, zero-skipping,
// content-addressed chunks that dedup zero regions + unchanged cross-version
// blocks):
//
//	snapshot-oras --mode=upload-image   --file=/data/image.raw --repository=REPO --tag=TAG [--chunk-size-mib=64] [--os-type=linux] [--annotation=k=v ...] [--immutable-tag] [--insecure]
//	snapshot-oras --mode=copy-image     --from-repository=SRC --from-digest=sha256:... [--from-insecure] [--from-docker-config=PATH] --repository=REPO --tag=TAG [--annotation=k=v ...] [--immutable-tag] [--insecure]
//	snapshot-oras --mode=download-image --file=/data/image.raw --repository=REPO --tag=TAG [--digest=sha256:...] [--insecure]
//
// Registry credentials come from a Docker config (DOCKER_CONFIG points at the
// dockerconfigjson pull-secret the controller mounts) — never from flags or logs.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"oras.land/oras-go/v2/registry/remote"

	"github.com/kubeswift-io/kubeswift/internal/oci"
)

// terminationMessagePath is the default Kubernetes terminationMessagePath. On a
// successful transfer we write the transferStats JSON here; the kubelet copies
// it into pod.status.containerStatuses[].state.terminated.message, which the
// controller reads to stamp status.oci + the byte counters — no kube client or
// RBAC in this Job. Overridable for tests.
var terminationMessagePath = "/dev/termination-log"

// reportTransfer best-effort writes the transfer stats to the termination
// message file. A write failure is non-fatal: the transfer already succeeded
// and the report is a metrics/status surface only (the controller treats a
// missing report as nil, never a failure).
func reportTransfer(s transferStats) {
	data, err := json.Marshal(s)
	if err != nil {
		return
	}
	_ = os.WriteFile(terminationMessagePath, data, 0o644)
}

func main() {
	mode := flag.String("mode", "", "upload | download | upload-image | download-image | delete")
	dir := flag.String("dir", "", "local snapshot directory (source for upload, destination for download)")
	repository := flag.String("repository", "", "OCI repository without a tag (e.g. ghcr.io/org/vm-snapshots)")
	tag := flag.String("tag", "", "artifact tag")
	digest := flag.String("digest", "", "pull by this manifest digest instead of the tag — pins the artifact (download / download-image)")
	insecure := flag.Bool("insecure", false, "allow a plaintext (http) registry — UNSAFE; in-cluster / test registry only")
	snapName := flag.String("snapshot", "", "ns/name of the SwiftSnapshot, recorded in the manifest annotations (upload only)")
	includeMemory := flag.Bool("include-memory", false, "record includeMemory=true in the manifest (upload only)")
	signKey := flag.String("sign-key", "", "path to a cosign private key; when set, cosign-sign the pushed artifact as an OCI referrer (upload, upload-image; COSIGN_PASSWORD from env)")
	verifyKey := flag.String("verify-key", "", "path to a cosign public key; when set, cosign-verify the artifact before pulling (download, download-image; requires a TLS registry). A PEM key in $"+verifyKeyEnv+" is used when this is empty")
	file := flag.String("file", "", "raw disk image path — golden-image chunking (upload-image: source; download-image: destination)")
	chunkSizeMiB := flag.Int("chunk-size-mib", 64, "chunk size in MiB for golden-image chunking (upload-image only)")
	osType := flag.String("os-type", "linux", "os family recorded in the golden-image config: linux | windows (upload-image only)")
	format := flag.String("format", "raw", "disk format recorded in the golden-image config (upload-image only)")
	var annotations annotationFlag
	flag.Var(&annotations, "annotation", "key=value recorded on the image manifest and, with --sign-key, signed into the signature as a claim; repeatable (upload-image only)")
	fromRepository := flag.String("from-repository", "", "source repository of a golden image (copy-image only)")
	fromDigest := flag.String("from-digest", "", "source manifest digest (copy-image only)")
	fromInsecure := flag.Bool("from-insecure", false, "the source registry is plaintext http (copy-image only)")
	fromDockerConfig := flag.String("from-docker-config", "", "Docker config.json with the source registry's credentials (copy-image only; DOCKER_CONFIG is the destination's)")
	immutableTag := flag.Bool("immutable-tag", false, "fail with \"tag in use\" instead of moving a tag that names a different manifest (upload-image only)")
	flag.Parse()

	// A registry behind a private CA: the controller passes the bundle the
	// snapshot's storage location recorded. It is added to the system roots.
	if err := oci.SetRegistryCA(os.Getenv(oci.RegistryCAEnv)); err != nil {
		fmt.Fprintln(os.Stderr, "snapshot-oras:", err)
		os.Exit(1)
	}

	if *verifyKey == "" && os.Getenv(verifyKeyEnv) != "" {
		path, err := writeVerifyKey(os.Getenv(verifyKeyEnv))
		if err != nil {
			fmt.Fprintln(os.Stderr, "snapshot-oras:", err)
			os.Exit(1)
		}
		*verifyKey = path
	}

	if err := run(runArgs{
		mode: *mode, dir: *dir, repository: *repository, tag: *tag, digest: *digest,
		insecure: *insecure, snapName: *snapName, includeMemory: *includeMemory, signKey: *signKey,
		verifyKey: *verifyKey, file: *file, chunkSizeMiB: *chunkSizeMiB, osType: *osType, format: *format,
		annotations: annotations.m, immutableTag: *immutableTag,
		fromRepository: *fromRepository, fromDigest: *fromDigest, fromInsecure: *fromInsecure, fromDockerConfig: *fromDockerConfig,
	}); err != nil {
		fmt.Fprintln(os.Stderr, "snapshot-oras:", err)
		if errors.Is(err, oci.ErrTagInUse) {
			// Retrying cannot help: a Job fails at once on this code.
			os.Exit(exitTagInUse)
		}
		os.Exit(1)
	}
}

// exitTagInUse is the exit code for --immutable-tag refusing to move a tag.
const exitTagInUse = 3

type runArgs struct {
	mode, dir, repository, tag, digest, snapName, signKey string
	verifyKey, file, osType, format                       string
	chunkSizeMiB                                          int
	insecure, includeMemory, immutableTag                 bool
	annotations                                           map[string]string
	fromRepository, fromDigest, fromDockerConfig          string
	fromInsecure                                          bool
}

// annotationFlag collects repeated --annotation key=value flags.
type annotationFlag struct{ m map[string]string }

func (f *annotationFlag) String() string { return fmt.Sprint(f.m) }

func (f *annotationFlag) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" {
		return fmt.Errorf("--annotation %q: want key=value", v)
	}
	if f.m == nil {
		f.m = map[string]string{}
	}
	if _, dup := f.m[k]; dup {
		return fmt.Errorf("--annotation %q given twice", k)
	}
	f.m[k] = val
	return nil
}

func (a runArgs) validate() error {
	if a.repository == "" {
		return fmt.Errorf("--repository is required")
	}
	switch a.mode {
	case "upload", "download":
		if a.dir == "" {
			return fmt.Errorf("--dir is required for %s", a.mode)
		}
		if a.tag == "" {
			return fmt.Errorf("--tag is required")
		}
	case "upload-image":
		if a.file == "" {
			return fmt.Errorf("--file is required for upload-image")
		}
		if a.tag == "" {
			return fmt.Errorf("--tag is required")
		}
		if a.chunkSizeMiB <= 0 {
			return fmt.Errorf("--chunk-size-mib must be positive")
		}
	case "copy-image":
		if a.fromRepository == "" || a.fromDigest == "" {
			return fmt.Errorf("--from-repository and --from-digest are required for copy-image")
		}
		if a.tag == "" {
			return fmt.Errorf("--tag is required")
		}
	case "download-image":
		if a.file == "" {
			return fmt.Errorf("--file is required for download-image")
		}
		if a.tag == "" && a.digest == "" {
			return fmt.Errorf("--tag or --digest is required for download-image")
		}
	case "delete":
		// By digest only: a tag names whatever was pushed to it last, which can
		// be another snapshot's artifact by now (#705).
		if a.digest == "" {
			return fmt.Errorf("--digest is required for delete")
		}
	default:
		return fmt.Errorf("--mode must be \"upload\", \"download\", \"upload-image\", \"copy-image\", \"download-image\", or \"delete\"")
	}
	return nil
}

func run(a runArgs) error {
	if err := a.validate(); err != nil {
		return err
	}
	repo, err := oci.NewRepository(a.repository, a.insecure)
	if err != nil {
		return err
	}
	ctx := context.Background()
	ref := a.repository + ":" + a.tag

	switch a.mode {
	case "upload":
		_, stats, err := packAndPush(ctx, a.dir, repo, a.tag, a.snapName, a.includeMemory)
		if err != nil {
			return err
		}
		stats.Reference = ref
		if a.signKey != "" {
			// Sign the pushed digest. Strict: a signing failure fails the Job
			// (and the snapshot) — never report an unsigned artifact as signed.
			if err := oci.Sign(ctx, a.repository, stats.ManifestDigest, a.signKey, a.insecure); err != nil {
				return err
			}
			stats.Signed = true
		}
		reportTransfer(stats)
	case "download":
		pullRef := a.tag
		if a.digest != "" {
			pullRef = a.digest // pinned pull by digest
		}
		pullRef, err := a.verified(ctx, repo, pullRef)
		if err != nil {
			return err
		}
		desc, err := pullAndMaterialize(ctx, repo, pullRef, a.dir)
		if err != nil {
			return err
		}
		// Download reports the footprint on the status side; wire-vs-skip byte
		// accounting is an upload-side concern.
		reportTransfer(transferStats{Reference: ref, ManifestDigest: desc.Digest.String()})
	case "upload-image":
		format := a.format
		if format == "" {
			format = "raw"
		}
		opts := []oci.PushOption{oci.WithManifestAnnotations(a.annotations)}
		if a.immutableTag {
			opts = append(opts, oci.WithImmutableTag())
		}
		_, r, err := oci.ChunkAndPush(ctx, diskFile(a.file), repo, a.tag, int64(a.chunkSizeMiB)*1024*1024, format, a.osType, opts...)
		if err != nil {
			return err
		}
		stats := transferStats{
			TransferredBytes: r.TransferredBytes,
			SkippedBytes:     r.SkippedBytes,
			TotalBytes:       r.TotalBytes,
			Reference:        ref,
			ManifestDigest:   r.ManifestDigest,
		}
		if a.signKey != "" {
			// Strict, as for upload: never report an unsigned disk as signed.
			if err := oci.SignAnnotated(ctx, a.repository, r.ManifestDigest, a.signKey, a.insecure, a.annotations); err != nil {
				return err
			}
			stats.Signed = true
		}
		reportTransfer(stats)
	case "copy-image":
		src, err := oci.NewRepositoryWithConfig(a.fromRepository, a.fromInsecure, a.fromDockerConfig)
		if err != nil {
			return err
		}
		if a.verifyKey != "" {
			if err := a.verifySource(ctx); err != nil {
				return err
			}
		}
		opts := []oci.PushOption{oci.WithManifestAnnotations(a.annotations)}
		if a.immutableTag {
			opts = append(opts, oci.WithImmutableTag())
		}
		if src.Reference.Registry == repo.Reference.Registry {
			// Same registry: mount the blobs instead of streaming them.
			opts = append(opts, oci.WithMountFrom(src.Reference.Repository))
		}
		_, r, err := oci.CopyImage(ctx, src, a.fromDigest, repo, a.tag, opts...)
		if err != nil {
			return err
		}
		stats := transferStats{
			TransferredBytes: r.TransferredBytes,
			SkippedBytes:     r.SkippedBytes,
			TotalBytes:       r.TotalBytes,
			Reference:        ref,
			ManifestDigest:   r.ManifestDigest,
		}
		if a.signKey != "" {
			if err := oci.SignAnnotated(ctx, a.repository, r.ManifestDigest, a.signKey, a.insecure, a.annotations); err != nil {
				return err
			}
			stats.Signed = true
		}
		reportTransfer(stats)
	case "download-image":
		pullRef := a.tag
		if a.digest != "" {
			pullRef = a.digest // pinned pull by digest
		}
		pullRef, err := a.verified(ctx, repo, pullRef)
		if err != nil {
			return err
		}
		desc, err := oci.PullAndReassemble(ctx, repo, pullRef, a.file)
		if err != nil {
			return err
		}
		reportTransfer(transferStats{Reference: ref, ManifestDigest: desc.Digest.String()})
	case "delete":
		return deleteArtifact(ctx, repo, a.digest)
	}
	return nil
}

// verifyKeyEnv carries a PEM cosign public key (the controller's
// clonecommon.VerifyKeyEnvName): a snapshot's key comes from its storage
// location, inline, not from a Secret file.
const verifyKeyEnv = "KUBESWIFT_VERIFY_KEY"

// writeVerifyKey writes a PEM key to a file under TMPDIR for cosign.
func writeVerifyKey(pem string) (string, error) {
	f, err := os.CreateTemp("", "verify-*.pub")
	if err != nil {
		return "", fmt.Errorf("write verify key: %w", err)
	}
	defer f.Close()
	if _, err := f.WriteString(pem); err != nil {
		return "", fmt.Errorf("write verify key: %w", err)
	}
	return f.Name(), nil
}

// verified returns the reference to pull. With a verify key it verifies BEFORE
// trusting any bytes: resolve the ref to a digest, cosign-verify that digest,
// then pull by the SAME digest, so a tag cannot be swapped between the verify
// and the pull. A failed verify returns an error and nothing is written.
// verifySource cosign-verifies the copy source by digest, with the source's
// credentials: cosign reads DOCKER_CONFIG, which is the destination's here.
func (a runArgs) verifySource(ctx context.Context) error {
	if a.fromInsecure {
		return fmt.Errorf("signature verification needs a TLS registry: %s is plaintext (insecure)", a.fromRepository)
	}
	if a.fromDockerConfig != "" {
		prev, had := os.LookupEnv("DOCKER_CONFIG")
		_ = os.Setenv("DOCKER_CONFIG", filepath.Dir(a.fromDockerConfig))
		defer func() {
			if had {
				_ = os.Setenv("DOCKER_CONFIG", prev)
			} else {
				_ = os.Unsetenv("DOCKER_CONFIG")
			}
		}()
	}
	return oci.Verify(ctx, a.fromRepository, a.fromDigest, a.verifyKey)
}

func (a runArgs) verified(ctx context.Context, repo *remote.Repository, pullRef string) (string, error) {
	if a.verifyKey == "" {
		return pullRef, nil
	}
	if a.insecure {
		return "", fmt.Errorf("signature verification needs a TLS registry: %s is plaintext (insecure)", a.repository)
	}
	vdesc, err := repo.Resolve(ctx, pullRef)
	if err != nil {
		return "", fmt.Errorf("resolve %s for verify: %w", pullRef, err)
	}
	if err := oci.Verify(ctx, a.repository, vdesc.Digest.String(), a.verifyKey); err != nil {
		return "", err
	}
	return vdesc.Digest.String(), nil
}

// diskFile returns the disk to read for file. A guest's own volume
// (spec.rootPVCRef) may name its disk disk.img instead of image.raw; that name
// counts only when image.raw is absent, as in swiftletd.
func diskFile(file string) string {
	if filepath.Base(file) != "image.raw" {
		return file
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		return file
	}
	alt := filepath.Join(filepath.Dir(file), "disk.img")
	if _, err := os.Stat(alt); err != nil {
		return file
	}
	return alt
}
