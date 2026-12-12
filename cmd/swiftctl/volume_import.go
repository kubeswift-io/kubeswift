package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/kubeswift-io/kubeswift/internal/names"
	"github.com/kubeswift-io/kubeswift/internal/version"
)

// swiftctl volume import: a new PVC and a Job that writes a disk image to it
// (cmd/disk-import, in the swiftletd image). The PVC is the lock: creating it
// is atomic, and the command never touches one that exists.

const (
	importImageRepo = "ghcr.io/kubeswift-io/kubeswift/swiftletd"
	importContainer = "import"
	// importExitPermanent is disk-import's exit code for a failure that a
	// retry would repeat.
	importExitPermanent = 42
)

// volumeImport is one import.
type volumeImport struct {
	namespace, pvc  string
	url, sha256     string
	storageClass    string
	size            resource.Quantity
	volumeMode      corev1.PersistentVolumeMode
	accessMode      corev1.PersistentVolumeAccessMode
	nodeSelector    map[string]string
	image           string
	imagePullSecret string

	client kubernetes.Interface
	out    io.Writer
	poll   time.Duration
}

var (
	volImport         volumeImport
	volImportSize     string
	volImportMode     string
	volImportAccess   string
	volImportDetached bool
	volImportTimeout  time.Duration
)

var volumeImportCmd = &cobra.Command{
	Use:   "import PVC --from-url URL --size SIZE",
	Short: "Create a PVC and write a disk image to it, ready for spec.rootPVCRef",
	Long: `Create a PersistentVolumeClaim and write a disk image from an https URL to it.
When the command succeeds, a SwiftGuest can boot from the PVC with
spec.rootPVCRef.

The image is raw or qcow2, plain or compressed with gzip or xz; the format is
read from the content. --sha256 is checked against the file as downloaded. The
PVC holds a raw disk: the device itself with --volume-mode Block, the file
image.raw with Filesystem.

The import runs in the cluster, as the Job PVC-import. If swiftctl is
interrupted, the Job goes on. An existing PVC is never written: run the command
again to see whether its import is running, failed or finished. The volume of a
failed import does not look like a disk, so a guest cannot boot from half of one;
delete the Job and the PVC to start over. The Job is removed a day after it ends.

With a WaitForFirstConsumer storage class, the disk is provisioned for the node
the import runs on. Pass --node-selector to choose where the guest can run.

The Job downloads from inside the cluster and its URL can be read by anyone who
can read Jobs in the namespace. A qcow2 image needs room for the downloaded
(decompressed) file on the node. Needs create on persistentvolumeclaims and jobs,
get on both, list on pods, get on pods/log to show progress, and delete on pods.`,
	Example: `  swiftctl volume import ubuntu-disk --size 10Gi \
    --from-url https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img
  swiftctl volume import appliance --size 20Gi --from-url https://example.com/appliance.raw.xz \
    --sha256 "$sum" --storage-class fast --node-selector topology.kubernetes.io/zone=a`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE:         runVolumeImport,
}

func init() {
	f := volumeImportCmd.Flags()
	f.StringVar(&volImport.url, "from-url", "", "https URL of the disk image (required)")
	f.StringVar(&volImport.sha256, "sha256", "", "expected sha256 of the file as downloaded (before decompression)")
	f.StringVar(&volImportSize, "size", "", "size of the PVC, e.g. 10Gi (required)")
	f.StringVar(&volImport.storageClass, "storage-class", "", "StorageClass (default: the cluster's)")
	f.StringVar(&volImportMode, "volume-mode", "Block", "Block | Filesystem")
	f.StringVar(&volImportAccess, "access-mode", "ReadWriteOnce", "ReadWriteOnce | ReadWriteOncePod | ReadWriteMany (live migration needs ReadWriteMany and Block)")
	f.StringToStringVar(&volImport.nodeSelector, "node-selector", nil, "run the import on a node with these labels (key=value, repeatable)")
	f.StringVar(&volImport.image, "importer-image", "", "image that runs the import, e.g. in a mirror (default: "+importImageRepo+" of this swiftctl's version)")
	f.StringVar(&volImport.imagePullSecret, "image-pull-secret", "", "Secret to pull --importer-image with")
	f.BoolVar(&volImportDetached, "detach", false, "return once the import has been created, without waiting for it")
	f.DurationVar(&volImportTimeout, "timeout", time.Hour, "how long to wait for the import; it goes on afterwards")
	_ = volumeImportCmd.MarkFlagRequired("from-url")
	_ = volumeImportCmd.MarkFlagRequired("size")
	volumeCmd.AddCommand(volumeImportCmd)
}

func runVolumeImport(cmd *cobra.Command, args []string) error {
	v := volImport
	v.pvc, v.out, v.poll = args[0], cmd.OutOrStdout(), 2*time.Second
	var err error
	if v.size, err = resource.ParseQuantity(volImportSize); err != nil {
		return fmt.Errorf("--size %q: %w", volImportSize, err)
	}
	v.volumeMode, v.accessMode = corev1.PersistentVolumeMode(volImportMode), corev1.PersistentVolumeAccessMode(volImportAccess)
	if v.image == "" {
		if v.image, err = defaultImportImage(version.Version); err != nil {
			return err
		}
	}
	if err := v.validate(); err != nil {
		return err
	}
	v.namespace = getNamespace()
	cfg, err := kubeConfig.ToRESTConfig()
	if err != nil {
		return fmt.Errorf("kubeconfig: %w", err)
	}
	if v.client, err = kubernetes.NewForConfig(cfg); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := v.create(ctx); err != nil {
		return err
	}
	if volImportDetached {
		fmt.Fprintf(v.out, "The import runs as job/%s. Do not create the guest before it is complete:\n  kubectl wait -n %s --for=condition=complete job/%s --timeout=1h\n",
			v.jobName(), v.namespace, v.jobName())
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, volImportTimeout)
	defer cancel()
	err = v.wait(ctx)
	if err != nil && ctx.Err() != nil {
		why := "interrupted"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			why = fmt.Sprintf("timed out after %s", volImportTimeout)
		}
		return fmt.Errorf("%s; the import goes on as job/%s in namespace %s. Run the command again to see its state", why, v.jobName(), v.namespace)
	}
	if err != nil {
		return err
	}
	v.releasePVC()
	fmt.Fprintf(v.out, "PVC %s/%s is ready. Boot from it with:\n  spec:\n    rootPVCRef:\n      name: %s\n", v.namespace, v.pvc, v.pvc)
	return nil
}

var releaseVersion = regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?$`)

// defaultImportImage is the importer released with this swiftctl, whatever
// KubeSwift version the cluster runs. Release builds are stamped without the
// "v" their image tags have; 0.0.0-dev.<sha> is a build with no image.
func defaultImportImage(version string) (string, error) {
	v := strings.TrimPrefix(version, "v")
	if !releaseVersion.MatchString(v) || strings.HasPrefix(v, "0.0.0-") {
		return "", fmt.Errorf("this swiftctl is not a release (version %q): pass --importer-image", version)
	}
	return importImageRepo + ":v" + v, nil
}

func (v *volumeImport) validate() error {
	u, err := url.Parse(v.url)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("--from-url must be an https URL")
	}
	if v.sha256 != "" && !regexp.MustCompile(`^[0-9a-fA-F]{64}$`).MatchString(v.sha256) {
		return errors.New("--sha256 must be 64 hexadecimal digits")
	}
	if v.size.Sign() <= 0 {
		return errors.New("--size must be positive")
	}
	if v.volumeMode != corev1.PersistentVolumeBlock && v.volumeMode != corev1.PersistentVolumeFilesystem {
		return fmt.Errorf("--volume-mode %q: want Block or Filesystem", v.volumeMode)
	}
	switch v.accessMode {
	case corev1.ReadWriteOnce, corev1.ReadWriteOncePod, corev1.ReadWriteMany:
	default:
		return fmt.Errorf("--access-mode %q: want ReadWriteOnce, ReadWriteOncePod or ReadWriteMany", v.accessMode)
	}
	return nil
}

func (v *volumeImport) jobName() string { return names.JobName(v.pvc, "-import") }

// create makes the PVC, then the Job. The PVC must be new.
func (v *volumeImport) create(ctx context.Context) error {
	pvcs := v.client.CoreV1().PersistentVolumeClaims(v.namespace)
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: v.pvc, Namespace: v.namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{v.accessMode},
			VolumeMode:  &v.volumeMode,
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: v.size}},
		},
	}
	if v.storageClass != "" {
		pvc.Spec.StorageClassName = &v.storageClass
	}
	pvc, err := pvcs.Create(ctx, pvc, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return v.explainExisting(ctx)
	}
	if err != nil {
		return fmt.Errorf("create PVC %s/%s: %w", v.namespace, v.pvc, err)
	}
	if _, err := v.client.BatchV1().Jobs(v.namespace).Create(ctx, v.job(pvc), metav1.CreateOptions{}); err != nil {
		// Nothing has been written. ctx may be what ended the create.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if derr := pvcs.Delete(cctx, v.pvc, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pvc.UID}}); derr != nil {
			return fmt.Errorf("create the import Job: %w (and PVC %s/%s, still empty, could not be deleted: %v)", err, v.namespace, v.pvc, derr)
		}
		return fmt.Errorf("create the import Job: %w", err)
	}
	fmt.Fprintf(v.out, "persistentvolumeclaim/%s created\njob.batch/%s created\n", v.pvc, v.jobName())
	return nil
}

// explainExisting says what an existing PVC is, for a command that is run again.
func (v *volumeImport) explainExisting(ctx context.Context) error {
	head := fmt.Sprintf("PVC %s/%s already exists", v.namespace, v.pvc)
	pvc, err := v.client.CoreV1().PersistentVolumeClaims(v.namespace).Get(ctx, v.pvc, metav1.GetOptions{})
	if err != nil {
		return errors.New(head)
	}
	if pvc.DeletionTimestamp != nil {
		return fmt.Errorf("%s and is being deleted; try again once it is gone", head)
	}
	job, err := v.client.BatchV1().Jobs(v.namespace).Get(ctx, v.jobName(), metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("%s, and its import Job cannot be read: %w", head, err)
	}
	if err != nil || !slices.ContainsFunc(job.OwnerReferences, func(o metav1.OwnerReference) bool { return o.UID == pvc.UID }) {
		return fmt.Errorf("%s and has no import Job. It is never overwritten: choose another name", head)
	}
	switch done, jerr := jobResult(job); {
	case !done:
		return fmt.Errorf("%s and is still being imported. Follow it with: kubectl logs -n %s -f job/%s", head, v.namespace, job.Name)
	case jerr != nil:
		return v.failed(ctx, job)
	}
	return fmt.Errorf("%s and holds a completed import. It is never overwritten: choose another name", head)
}

// releasePVC deletes the pods of a completed import. Kubernetes keeps a PVC for
// as long as a pod refers to it, a finished one too, so "kubectl delete pvc"
// would hang until the Job is gone.
func (v *volumeImport) releasePVC() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pods := v.client.CoreV1().Pods(v.namespace)
	list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: batchv1.JobNameLabel + "=" + v.jobName()})
	if err == nil {
		for i := range list.Items {
			if derr := pods.Delete(ctx, list.Items[i].Name, metav1.DeleteOptions{}); derr != nil && !apierrors.IsNotFound(derr) {
				err = derr
			}
		}
	}
	if err != nil {
		fmt.Fprintf(v.out, "note: the finished importer pod could not be deleted (%v); the PVC cannot be deleted before job/%s is\n", err, v.jobName())
	}
}

// job writes the image to pvc. It records what became of the import, and is
// deleted with the PVC or a day after it ended.
func (v *volumeImport) job(pvc *corev1.PersistentVolumeClaim) *batchv1.Job {
	args := []string{"--url=" + v.url, "--scratch=/scratch"}
	if v.sha256 != "" {
		args = append(args, "--sha256="+v.sha256)
	}
	c := corev1.Container{
		Name:    importContainer,
		Image:   v.image,
		Command: []string{"/usr/local/bin/disk-import"},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("250m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
		},
		// Root, as the owner of the volume's device or filesystem, and
		// nothing more.
		SecurityContext: &corev1.SecurityContext{
			RunAsUser:                ptr.To(int64(0)),
			AllowPrivilegeEscalation: ptr.To(false),
			ReadOnlyRootFilesystem:   ptr.To(true),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		VolumeMounts: []corev1.VolumeMount{{Name: "scratch", MountPath: "/scratch"}},
	}
	if v.volumeMode == corev1.PersistentVolumeBlock {
		c.VolumeDevices = []corev1.VolumeDevice{{Name: "disk", DevicePath: "/dev/kubeswift-disk"}}
		args = append(args, "--device=/dev/kubeswift-disk")
	} else {
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "disk", MountPath: "/disk"})
		args = append(args, "--dir=/disk")
	}
	c.Args = args
	pod := corev1.PodSpec{
		RestartPolicy:                corev1.RestartPolicyNever,
		AutomountServiceAccountToken: ptr.To(false),
		EnableServiceLinks:           ptr.To(false),
		NodeSelector:                 v.nodeSelector,
		Containers:                   []corev1.Container{c},
		Volumes: []corev1.Volume{
			{Name: "disk", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: v.pvc}}},
			{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
	}
	if v.imagePullSecret != "" {
		pod.ImagePullSecrets = []corev1.LocalObjectReference{{Name: v.imagePullSecret}}
	}
	labels := map[string]string{"app.kubernetes.io/name": "kubeswift", "app.kubernetes.io/component": "volume-import"}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: v.jobName(), Namespace: v.namespace, Labels: labels,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "PersistentVolumeClaim", Name: pvc.Name, UID: pvc.UID}},
		},
		Spec: batchv1.JobSpec{
			// Each attempt starts the disk over.
			BackoffLimit:            ptr.To(int32(3)),
			TTLSecondsAfterFinished: ptr.To(int32(24 * 60 * 60)),
			// One writer at a time, also when a node stops answering.
			PodReplacementPolicy: ptr.To(batchv1.Failed),
			PodFailurePolicy: &batchv1.PodFailurePolicy{Rules: []batchv1.PodFailurePolicyRule{{
				Action: batchv1.PodFailurePolicyActionFailJob,
				OnExitCodes: &batchv1.PodFailurePolicyOnExitCodesRequirement{
					ContainerName: ptr.To(importContainer),
					Operator:      batchv1.PodFailurePolicyOnExitCodesOpIn,
					Values:        []int32{importExitPermanent},
				},
			}}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: pod},
		},
	}
}

// jobResult reports whether job has ended, and its error.
func jobResult(job *batchv1.Job) (done bool, err error) {
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return true, nil
		case batchv1.JobFailed:
			return true, errors.New(c.Message)
		}
	}
	return false, nil
}

// wait follows the import to its end.
func (v *volumeImport) wait(ctx context.Context) error {
	followed, said, readErrs := "", "", 0
	for {
		job, err := v.client.BatchV1().Jobs(v.namespace).Get(ctx, v.jobName(), metav1.GetOptions{})
		switch {
		case err == nil:
			readErrs = 0
		case ctx.Err() != nil:
			return ctx.Err()
		case apierrors.IsNotFound(err), apierrors.IsForbidden(err), readErrs >= 5:
			return fmt.Errorf("read import Job %s/%s: %w", v.namespace, v.jobName(), err)
		default:
			readErrs++ // the API server may be back in a moment
		}
		if err == nil {
			pod := v.newestPod(ctx, job)
			if pod != nil && string(pod.UID) != followed && pod.Status.Phase != corev1.PodPending {
				followed = string(pod.UID)
				v.followLogs(ctx, pod.Name)
				continue // the Job has news, or will in a moment
			}
			if done, jerr := jobResult(job); done {
				if jerr != nil {
					return v.failed(ctx, job)
				}
				return nil
			}
			if why := v.waitingFor(ctx, job, pod); why != "" && why != said {
				said = why
				fmt.Fprintln(v.out, "waiting:", why)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(v.poll):
		}
	}
}

func (v *volumeImport) newestPod(ctx context.Context, job *batchv1.Job) *corev1.Pod {
	pods, err := v.client.CoreV1().Pods(v.namespace).List(ctx, metav1.ListOptions{LabelSelector: batchv1.JobNameLabel + "=" + job.Name})
	if err != nil {
		return nil
	}
	var newest *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if metav1.IsControlledBy(p, job) && (newest == nil || newest.CreationTimestamp.Before(&p.CreationTimestamp)) {
			newest = p
		}
	}
	return newest
}

func (v *volumeImport) followLogs(ctx context.Context, pod string) {
	logs, err := v.client.CoreV1().Pods(v.namespace).GetLogs(pod, &corev1.PodLogOptions{Container: importContainer, Follow: true}).Stream(ctx)
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintf(v.out, "(no progress to show: %v)\n", err)
		}
		return
	}
	defer logs.Close()
	for s := bufio.NewScanner(logs); s.Scan(); {
		// The failure is the command's error, below.
		if !strings.HasPrefix(s.Text(), "import failed:") {
			fmt.Fprintln(v.out, s.Text())
		}
	}
}

// waitingFor says what keeps the import from running, or "".
func (v *volumeImport) waitingFor(ctx context.Context, job *batchv1.Job, pod *corev1.Pod) string {
	if pod == nil {
		// No pod yet, or none allowed: a quota or admission says so in an event.
		events, err := v.client.CoreV1().Events(v.namespace).List(ctx, metav1.ListOptions{
			FieldSelector: "involvedObject.kind=Job,involvedObject.name=" + job.Name + ",type=" + corev1.EventTypeWarning})
		if err != nil {
			return ""
		}
		for i := len(events.Items) - 1; i >= 0; i-- {
			if events.Items[i].InvolvedObject.UID == job.UID {
				return events.Items[i].Message
			}
		}
		return ""
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Message != "" {
			return w.Reason + ": " + w.Message
		}
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Message != "" {
			return c.Message
		}
	}
	if pod.Status.Phase == corev1.PodPending && pod.Spec.NodeName != "" {
		return "the importer is starting on node " + pod.Spec.NodeName
	}
	return ""
}

// failed is the error of a failed import.
func (v *volumeImport) failed(ctx context.Context, job *batchv1.Job) error {
	_, err := jobResult(job)
	why := err.Error()
	if pod := v.newestPod(ctx, job); pod != nil {
		if pod.Status.Message != "" { // such as an eviction
			why = pod.Status.Message
		}
		for _, cs := range pod.Status.ContainerStatuses {
			if t := cs.State.Terminated; t != nil && t.Message != "" {
				why = strings.TrimSpace(t.Message)
			} else if t != nil && t.Reason == "OOMKilled" {
				why = "the importer ran out of memory"
			}
		}
	}
	return fmt.Errorf("the import into PVC %s/%s failed: %s\nThe PVC does not hold a usable disk. To try again, delete both first: kubectl delete -n %s job/%s pvc/%s",
		v.namespace, v.pvc, why, v.namespace, job.Name, v.pvc)
}
