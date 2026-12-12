package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func testImport(objs ...runtime.Object) (*volumeImport, *fake.Clientset, *bytes.Buffer) {
	c, out := fake.NewClientset(objs...), &bytes.Buffer{}
	// The fake API server gives no UIDs.
	c.PrependReactor("create", "persistentvolumeclaims", func(a ktesting.Action) (bool, runtime.Object, error) {
		a.(ktesting.CreateAction).GetObject().(*corev1.PersistentVolumeClaim).UID = "pvc-uid"
		return false, nil, nil
	})
	return &volumeImport{
		namespace: "ns", pvc: "disk", url: "https://example.com/d.img", size: resource.MustParse("10Gi"),
		volumeMode: corev1.PersistentVolumeBlock, accessMode: corev1.ReadWriteOnce,
		image: "importer:1", client: c, out: out, poll: time.Millisecond,
	}, c, out
}

func TestVolumeImportCreates(t *testing.T) {
	for _, mode := range []corev1.PersistentVolumeMode{corev1.PersistentVolumeBlock, corev1.PersistentVolumeFilesystem} {
		v, c, _ := testImport()
		v.volumeMode, v.storageClass, v.sha256 = mode, "fast", strings.Repeat("a", 64)
		v.nodeSelector = map[string]string{"zone": "a"}
		if err := v.create(context.Background()); err != nil {
			t.Fatal(err)
		}
		pvc, err := c.CoreV1().PersistentVolumeClaims("ns").Get(context.Background(), "disk", metav1.GetOptions{})
		if err != nil || *pvc.Spec.VolumeMode != mode || *pvc.Spec.StorageClassName != "fast" {
			t.Fatalf("%s: pvc %+v, %v", mode, pvc, err)
		}
		job, err := c.BatchV1().Jobs("ns").Get(context.Background(), "disk-import", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(job.OwnerReferences) != 1 || job.OwnerReferences[0].UID != pvc.UID {
			t.Errorf("%s: the Job does not belong to the PVC: %+v", mode, job.OwnerReferences)
		}
		pod := job.Spec.Template.Spec
		ctr := pod.Containers[0]
		if pod.NodeSelector["zone"] != "a" || *pod.AutomountServiceAccountToken ||
			ctr.SecurityContext.Privileged != nil || *ctr.SecurityContext.AllowPrivilegeEscalation ||
			len(ctr.SecurityContext.Capabilities.Drop) != 1 {
			t.Errorf("%s: pod %+v", mode, pod)
		}
		args := strings.Join(ctr.Args, " ")
		want := "--device=/dev/kubeswift-disk"
		if mode == corev1.PersistentVolumeFilesystem {
			want = "--dir=/disk"
		}
		if !strings.Contains(args, want) || !strings.Contains(args, "--sha256="+v.sha256) || !strings.Contains(args, "--url="+v.url) {
			t.Errorf("%s: args %s", mode, args)
		}
		if (len(ctr.VolumeDevices) == 1) != (mode == corev1.PersistentVolumeBlock) {
			t.Errorf("%s: devices %+v", mode, ctr.VolumeDevices)
		}
	}
}

func importJob(cond ...batchv1.JobCondition) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "disk-import", Namespace: "ns", UID: "job-uid",
			OwnerReferences: []metav1.OwnerReference{{Kind: "PersistentVolumeClaim", Name: "disk", UID: "pvc-uid"}}},
		Status: batchv1.JobStatus{Conditions: cond},
	}
}

func importPod(msg string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "disk-import-x", Namespace: "ns", UID: "pod-uid",
			Labels:          map[string]string{batchv1.JobNameLabel: "disk-import"},
			OwnerReferences: []metav1.OwnerReference{{Kind: "Job", Name: "disk-import", UID: "job-uid", Controller: ptr.To(true)}}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 42, Message: msg}}}}},
	}
}

var (
	jobComplete = batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
	jobFailed   = batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "Container import failed with exit code 42"}
)

// An existing PVC is never written, and the error says what it is.
func TestVolumeImportExistingPVC(t *testing.T) {
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "disk", Namespace: "ns", UID: "pvc-uid"}}
	other := importJob()
	other.OwnerReferences[0].UID = "an-earlier-pvc"
	deleting := pvc.DeepCopy()
	deleting.DeletionTimestamp, deleting.Finalizers = &metav1.Time{Time: time.Now()}, []string{"kubernetes.io/pvc-protection"}
	for _, tc := range []struct {
		name string
		objs []runtime.Object
		want string
	}{
		{"not from an import", []runtime.Object{pvc}, "has no import Job"},
		{"a Job of an earlier PVC", []runtime.Object{pvc, other}, "has no import Job"},
		{"running", []runtime.Object{pvc, importJob()}, "is still being imported"},
		{"failed", []runtime.Object{pvc, importJob(jobFailed), importPod("checksum mismatch: x\n")}, "failed: checksum mismatch: x\n"},
		{"complete", []runtime.Object{pvc, importJob(jobComplete)}, "holds a completed import"},
		{"being deleted", []runtime.Object{deleting}, "is being deleted"},
	} {
		v, c, _ := testImport(tc.objs...)
		err := v.create(context.Background())
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", tc.name, err, tc.want)
		}
		for _, a := range c.Actions() {
			if a.GetVerb() != "get" && a.GetVerb() != "list" && !(a.GetVerb() == "create" && a.GetResource().Resource == "persistentvolumeclaims") {
				t.Errorf("%s: %s %s", tc.name, a.GetVerb(), a.GetResource().Resource)
			}
		}
	}
}

// Without its Job the PVC would be an empty disk that looks imported.
func TestVolumeImportJobRefused(t *testing.T) {
	v, c, _ := testImport()
	c.PrependReactor("create", "jobs", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("quota")
	})
	if err := v.create(context.Background()); err == nil || !strings.Contains(err.Error(), "quota") {
		t.Errorf("got %v", err)
	}
	if l, _ := c.CoreV1().PersistentVolumeClaims("ns").List(context.Background(), metav1.ListOptions{}); len(l.Items) != 0 {
		t.Error("the PVC was left behind")
	}
}

func TestVolumeImportWait(t *testing.T) {
	v, _, _ := testImport(importJob(jobComplete))
	if err := v.wait(context.Background()); err != nil {
		t.Errorf("complete: %v", err)
	}
	v, _, _ = testImport(importJob(jobFailed), importPod("the disk is 12.0 GiB and the volume holds 10.0 GiB"))
	if err := v.wait(context.Background()); err == nil || !strings.Contains(err.Error(), "the disk is 12.0 GiB") {
		t.Errorf("failed: %v", err)
	}

	pending := importPod("")
	pending.Status = corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: "0/3 nodes are available"}}}
	v, _, out := testImport(importJob(), pending)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := v.wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("pending: %v", err)
	}
	if strings.Count(out.String(), "waiting: 0/3 nodes are available") != 1 {
		t.Errorf("the reason is not shown once:\n%s", out)
	}
}

func TestVolumeImportValidate(t *testing.T) {
	ok := func() *volumeImport { v, _, _ := testImport(); return v }
	if err := ok().validate(); err != nil {
		t.Error(err)
	}
	for name, change := range map[string]func(*volumeImport){
		"http":        func(v *volumeImport) { v.url = "http://example.com/d" },
		"no host":     func(v *volumeImport) { v.url = "https:///d" },
		"sha256":      func(v *volumeImport) { v.sha256 = "abc" },
		"size":        func(v *volumeImport) { v.size = resource.MustParse("0") },
		"volume mode": func(v *volumeImport) { v.volumeMode = "block" },
		"access mode": func(v *volumeImport) { v.accessMode = corev1.ReadOnlyMany },
	} {
		v := ok()
		change(v)
		if v.validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDefaultImportImage(t *testing.T) {
	// Release CI stamps the version without the "v" (hack/version.sh).
	for v, tag := range map[string]string{"0.33.1": "v0.33.1", "v0.33.1": "v0.33.1", "0.34.0-rc.1": "v0.34.0-rc.1"} {
		if got, err := defaultImportImage(v); got != importImageRepo+":"+tag || err != nil {
			t.Errorf("release %q: %q, %v", v, got, err)
		}
	}
	for _, v := range []string{"dev", "0.0.0-dev.a48b4c0", "v0.33", "v0.33.0/x", ""} {
		if got, err := defaultImportImage(v); err == nil {
			t.Errorf("%q: %q", v, got)
		}
	}
}

// A finished pod would keep the PVC from being deleted.
func TestVolumeImportReleasesPVC(t *testing.T) {
	v, c, out := testImport(importJob(jobComplete), importPod(""))
	v.releasePVC()
	if l, _ := c.CoreV1().Pods("ns").List(context.Background(), metav1.ListOptions{}); len(l.Items) != 0 || out.Len() != 0 {
		t.Errorf("%d pods left; output %q", len(l.Items), out)
	}
	v, c, out = testImport(importJob(jobComplete), importPod(""))
	c.PrependReactor("delete", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	v.releasePVC()
	if !strings.Contains(out.String(), "cannot be deleted before job/disk-import is") {
		t.Errorf("output %q", out)
	}
}
