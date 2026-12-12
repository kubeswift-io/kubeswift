package swiftguest

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	imagev1alpha1 "github.com/kubeswift-io/kubeswift/api/image/v1alpha1"
	snapshotv1alpha1 "github.com/kubeswift-io/kubeswift/api/snapshot/v1alpha1"
	swiftv1alpha1 "github.com/kubeswift-io/kubeswift/api/swift/v1alpha1"
	"github.com/kubeswift-io/kubeswift/internal/runtimeintent"
)

var rootPVCEpoch = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// rootPVCGuest is the test guest booting from PVC "appliance", created at
// minute 10.
func rootPVCGuest() *swiftv1alpha1.SwiftGuest {
	g := kernelGuest()
	g.Spec.KernelRef = nil
	g.Spec.RootPVCRef = &corev1.LocalObjectReference{Name: "appliance"}
	g.CreationTimestamp = metav1.NewTime(rootPVCEpoch.Add(10 * time.Minute))
	return g
}

func appliancePVC(mode corev1.PersistentVolumeMode) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "appliance", Namespace: "ns", UID: "pvc-uid"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			VolumeMode:       &mode,
			StorageClassName: ptr.To("fast"),
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase:    corev1.ClaimBound,
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("7Gi")},
		},
	}
}

// otherGuest boots from the same PVC and was created at the given minute.
func otherGuest(minute int, policy swiftv1alpha1.RunPolicy) *swiftv1alpha1.SwiftGuest {
	g := rootPVCGuest()
	g.Name, g.UID = "other", "other-uid"
	g.CreationTimestamp = metav1.NewTime(rootPVCEpoch.Add(time.Duration(minute) * time.Minute))
	g.Spec.RunPolicy = policy
	return g
}

func podUsingAppliance(name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "appliance"}}}}},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func rootPVCReconciler(objs ...client.Object) *SwiftGuestReconciler {
	c := guestClientBuilder(append(objs, testGuestClass())...).Build()
	return &SwiftGuestReconciler{Client: c, APIReader: c, Scheme: c.Scheme()}
}

func TestRootPVC_BootsFromThePVCAsItIs(t *testing.T) {
	for _, mode := range []corev1.PersistentVolumeMode{corev1.PersistentVolumeBlock, corev1.PersistentVolumeFilesystem} {
		t.Run(string(mode), func(t *testing.T) {
			r := rootPVCReconciler(rootPVCGuest(), appliancePVC(mode))
			var before corev1.PersistentVolumeClaim
			key := client.ObjectKey{Namespace: "ns", Name: "appliance"}
			if err := r.Get(t.Context(), key, &before); err != nil {
				t.Fatal(err)
			}
			got, _, err := reconcileGuest(t, r)
			if err != nil {
				t.Fatal(err)
			}
			pods := launcherPods(t, r.Client)
			if len(pods) != 1 {
				t.Fatalf("launcher pods = %d, want 1; status %+v", len(pods), got.Status)
			}
			if claim := rootDiskClaim(&pods[0]); claim != "appliance" {
				t.Errorf("root disk PVC = %q", claim)
			}
			c := pods[0].Spec.Containers[0]
			if mode == corev1.PersistentVolumeBlock {
				if len(c.VolumeDevices) != 1 || c.VolumeDevices[0].DevicePath != DiskRootDevicePath {
					t.Errorf("devices = %+v", c.VolumeDevices)
				}
			} else {
				found := false
				for _, m := range c.VolumeMounts {
					if m.Name == "root-disk" {
						found = m.MountPath == runtimeintent.ExistingRootPath
					}
				}
				if !found {
					t.Errorf("root-disk is not mounted at %s: %+v", runtimeintent.ExistingRootPath, c.VolumeMounts)
				}
			}
			for _, ic := range pods[0].Spec.InitContainers {
				if ic.Name == "clone-grow-init" {
					t.Error("the operator's disk would be resized")
				}
			}
			if got.Status.Storage == nil || got.Status.Storage.VolumeMode != mode || got.Status.Storage.StorageClassName != "fast" {
				t.Errorf("status.storage = %+v, want the PVC's", got.Status.Storage)
			}

			// KubeSwift never writes the PVC, and makes no other.
			var pvcs corev1.PersistentVolumeClaimList
			if err := r.List(t.Context(), &pvcs); err != nil {
				t.Fatal(err)
			}
			if len(pvcs.Items) != 1 || !equality.Semantic.DeepEqual(pvcs.Items[0].ObjectMeta, before.ObjectMeta) {
				t.Errorf("PVCs after reconcile = %+v", pvcs.Items)
			}
		})
	}
}

func TestRootPVC_MissingWaitsAndStartsLater(t *testing.T) {
	r := rootPVCReconciler(rootPVCGuest())
	got, res, err := reconcileGuest(t, r)
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("res = %+v, err = %v; want a retry", res, err)
	}
	if got.Status.Phase != swiftv1alpha1.SwiftGuestPhasePending || len(launcherPods(t, r.Client)) != 0 {
		t.Fatalf("phase = %s", got.Status.Phase)
	}
	if c := guestCondition(t, got, ConditionResolved); !strings.Contains(c.Message, "RootDiskNotFound") {
		t.Errorf("Resolved = %+v", c)
	}
	if err := r.Create(t.Context(), appliancePVC(corev1.PersistentVolumeBlock)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reconcileGuest(t, r); err != nil {
		t.Fatal(err)
	}
	if n := len(launcherPods(t, r.Client)); n != 1 {
		t.Fatalf("launcher pods = %d, want 1", n)
	}
}

func TestRootPVC_InUse(t *testing.T) {
	owned := func(apiVersion, kind string) *corev1.PersistentVolumeClaim {
		p := appliancePVC(corev1.PersistentVolumeBlock)
		p.OwnerReferences = []metav1.OwnerReference{{APIVersion: apiVersion, Kind: kind, Name: "x", UID: "x-uid", Controller: ptr.To(true)}}
		return p
	}
	dataDisk := otherGuest(1, swiftv1alpha1.RunPolicyRunning)
	dataDisk.Spec.RootPVCRef = nil
	dataDisk.Spec.ImageRef = &corev1.LocalObjectReference{Name: "img"}
	dataDisk.Spec.DataDiskRefs = []swiftv1alpha1.DataDiskRef{{Name: "d", AttachAsDisk: true, PVCRef: &corev1.LocalObjectReference{Name: "appliance"}}}
	held := otherGuest(20, swiftv1alpha1.RunPolicyStopped)
	held.Annotations = map[string]string{imagev1alpha1.AnnotationPublishHold: "pub"}
	publish := &imagev1alpha1.SwiftImagePublish{
		ObjectMeta: metav1.ObjectMeta{Name: "pub", Namespace: "ns"},
		Spec:       imagev1alpha1.SwiftImagePublishSpec{Source: imagev1alpha1.ImagePublishSource{GuestRef: &corev1.LocalObjectReference{Name: "other"}}},
		Status:     imagev1alpha1.SwiftImagePublishStatus{Phase: imagev1alpha1.SwiftImagePublishPublishing},
	}
	capture := &snapshotv1alpha1.SwiftSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap", Namespace: "ns"},
		Spec:       snapshotv1alpha1.SwiftSnapshotSpec{GuestRef: snapshotv1alpha1.SwiftSnapshotGuestRef{Name: "other"}},
		Status:     snapshotv1alpha1.SwiftSnapshotStatus{Phase: snapshotv1alpha1.SwiftSnapshotPhaseCapturing},
	}
	sva := func(minute int) *swiftv1alpha1.SwiftVolumeAttachment {
		return &swiftv1alpha1.SwiftVolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "att", Namespace: "ns", CreationTimestamp: metav1.NewTime(rootPVCEpoch.Add(time.Duration(minute) * time.Minute))},
			Spec: swiftv1alpha1.SwiftVolumeAttachmentSpec{
				GuestRef: corev1.LocalObjectReference{Name: "vm"}, PVCRef: corev1.LocalObjectReference{Name: "appliance"}},
		}
	}
	pvc := appliancePVC(corev1.PersistentVolumeBlock)
	cases := []struct {
		name string
		objs []client.Object
		want string // in the message; "" means the launcher starts
	}{
		{"free", []client.Object{pvc}, ""},
		{"older running guest", []client.Object{pvc, otherGuest(1, swiftv1alpha1.RunPolicyRunning)}, "SwiftGuest other"},
		{"older guest, default run policy", []client.Object{pvc, otherGuest(1, "")}, "SwiftGuest other"},
		{"older stopped guest", []client.Object{pvc, otherGuest(1, swiftv1alpha1.RunPolicyStopped)}, ""},
		{"younger guest", []client.Object{pvc, otherGuest(20, swiftv1alpha1.RunPolicyRunning)}, ""},
		{"same second, name decides", []client.Object{pvc, otherGuest(10, swiftv1alpha1.RunPolicyRunning)}, sameSecondWant()},
		{"older guest's data disk", []client.Object{pvc, dataDisk}, `data disk "d" of SwiftGuest other`},
		{"stopped guest being published", []client.Object{pvc, held, publish}, "SwiftImagePublish pub"},
		{"stopped guest being captured", []client.Object{pvc, otherGuest(20, swiftv1alpha1.RunPolicyStopped), capture}, "SwiftSnapshot snap"},
		{"running pod", []client.Object{pvc, podUsingAppliance("backup", corev1.PodRunning)}, "pod backup"},
		{"pending pod", []client.Object{pvc, podUsingAppliance("backup", corev1.PodPending)}, "pod backup"},
		{"finished pod", []client.Object{pvc, podUsingAppliance("backup", corev1.PodSucceeded)}, ""},
		{"older attachment", []client.Object{pvc, sva(1)}, "SwiftVolumeAttachment att"},
		{"younger attachment is refused, not waited for", []client.Object{pvc, sva(20)}, ""},
		{"another guest's own root disk", []client.Object{owned("swift.kubeswift.io/v1alpha1", "SwiftGuest")}, "belongs to SwiftGuest x"},
		{"an image's disk", []client.Object{owned("image.kubeswift.io/v1alpha1", "SwiftImage")}, "belongs to SwiftImage x"},
		{"a restore's disk", []client.Object{owned("snapshot.kubeswift.io/v1alpha1", "SwiftRestore")}, ""},
		{"an importer's disk", []client.Object{owned("example.com/v1", "Import")}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objs := []client.Object{rootPVCGuest()}
			for _, o := range tc.objs {
				objs = append(objs, o.DeepCopyObject().(client.Object))
			}
			r := rootPVCReconciler(objs...)
			got, res, err := reconcileGuest(t, r)
			if err != nil {
				t.Fatal(err)
			}
			started := false
			for _, p := range launcherPods(t, r.Client) {
				started = started || metav1.IsControlledBy(&p, got)
			}
			if started != (tc.want == "") {
				t.Fatalf("launcher started = %v; status %+v", started, got.Status)
			}
			if tc.want == "" {
				return
			}
			c := guestCondition(t, got, ConditionStorageReady)
			if c.Status != metav1.ConditionFalse || c.Reason != reasonRootDiskInUse || !strings.Contains(c.Message, tc.want) {
				t.Errorf("StorageReady = %+v, want %q", c, tc.want)
			}
			if got.Status.Phase != swiftv1alpha1.SwiftGuestPhaseScheduling || res.RequeueAfter == 0 {
				t.Errorf("phase = %s, requeue = %s", got.Status.Phase, res.RequeueAfter)
			}
		})
	}
}

func sameSecondWant() string {
	if "other" < testGuestName {
		return "SwiftGuest other"
	}
	return ""
}

// A guest whose data disk is another guest's root disk waits the same way.
func TestRootPVC_DataDiskOfAnotherGuestsRoot(t *testing.T) {
	g := kernelGuest()
	g.CreationTimestamp = metav1.NewTime(rootPVCEpoch.Add(10 * time.Minute))
	g.Spec.DataDiskRefs = []swiftv1alpha1.DataDiskRef{{Name: "d", AttachAsDisk: true, PVCRef: &corev1.LocalObjectReference{Name: "appliance"}}}
	r := rootPVCReconciler(g, readyKernel(), appliancePVC(corev1.PersistentVolumeBlock), otherGuest(1, swiftv1alpha1.RunPolicyRunning))
	got, _, err := reconcileGuest(t, r)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(launcherPods(t, r.Client)); n != 0 {
		t.Fatalf("launcher pods = %d, want 0", n)
	}
	if c := guestCondition(t, got, ConditionStorageReady); c.Reason != reasonRootDiskInUse {
		t.Errorf("StorageReady = %+v", c)
	}
}

func TestRootPVC_SharedBaseClassRefused(t *testing.T) {
	cls := testGuestClass()
	cls.Spec.SharedBaseDisk = true
	c := guestClientBuilder(rootPVCGuest(), appliancePVC(corev1.PersistentVolumeBlock), cls).Build()
	r := &SwiftGuestReconciler{Client: c, APIReader: c, Scheme: c.Scheme()}
	got, _, err := reconcileGuest(t, r)
	if err != nil {
		t.Fatal(err)
	}
	if c := guestCondition(t, got, ConditionResolved); !strings.Contains(c.Message, "sharedBaseDisk") || got.Status.Phase != swiftv1alpha1.SwiftGuestPhaseFailed {
		t.Errorf("phase %s, Resolved = %+v", got.Status.Phase, c)
	}
}

func TestRootPVC_UnsupportedDiskIsReported(t *testing.T) {
	g := rootPVCGuest()
	g.Status.PodRef = &corev1.ObjectReference{Name: testGuestName, UID: types.UID("pod-uid")}
	pod := runningLauncher("n1")
	pod.UID = "pod-uid"
	pod.Status = corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{
		Name: "launcher", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: 1, Reason: "Error", Message: "RootDiskUnsupported: image.raw holds a qcow2 image"}}}}}
	r := rootPVCReconciler(g, appliancePVC(corev1.PersistentVolumeFilesystem), pod)
	got, _, err := reconcileGuest(t, r)
	if err != nil {
		t.Fatal(err)
	}
	c := guestCondition(t, got, ConditionStorageReady)
	if got.Status.Phase != swiftv1alpha1.SwiftGuestPhaseFailed || c.Reason != reasonRootDiskUnsupported ||
		c.Message != "image.raw holds a qcow2 image" {
		t.Errorf("phase %s, StorageReady = %+v", got.Status.Phase, c)
	}
}
