/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

// These run against a real API server, whose admission decides whether a PVC
// may be expanded (StorageClass, quota, bound). Nothing really expands
// volumes: the tests play that part by writing the PVC status.
var _ = Describe("Cluster storage expansion", func() {
	const expandable, fixed, grown = "pgop-expandable", "pgop-fixed", "20Gi"
	var (
		ctx      context.Context
		ns       string
		recorder *events.FakeRecorder
		r        *ClusterReconciler
		cluster  *postgresv1alpha1.Cluster
	)

	BeforeEach(func() {
		ctx = context.Background()
		for name, allow := range map[string]bool{expandable: true, fixed: false} {
			sc := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Provisioner: "example.com/none", AllowVolumeExpansion: &allow}
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, sc))).To(Succeed())
		}
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "storage-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		ns = namespace.Name
		recorder = events.NewFakeRecorder(50)
		r = &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: recorder}
		cluster = &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: ns},
			Spec:       postgresv1alpha1.ClusterSpec{Storage: postgresv1alpha1.StorageSpec{Size: "5Gi"}},
		}
	})

	reconcileOnce := func() reconcile.Result {
		GinkgoHelper()
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		return res
	}
	condition := func() *metav1.Condition {
		return meta.FindStatusCondition(cluster.Status.Conditions, ConditionTypeStorageSizeApplied)
	}
	expectCondition := func(status metav1.ConditionStatus, reason, message string) {
		GinkgoHelper()
		Expect(condition()).NotTo(BeNil())
		Expect(condition().Reason).To(Equal(reason), condition().Message)
		Expect(condition().Status).To(Equal(status))
		Expect(condition().Message).To(ContainSubstring(message))
	}
	getPVC := func(name string) *corev1.PersistentVolumeClaim {
		GinkgoHelper()
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, pvc)).To(Succeed())
		return pvc
	}
	requestOf := func(name string) string {
		GinkgoHelper()
		q := getPVC(name).Spec.Resources.Requests[corev1.ResourceStorage]
		return q.String()
	}
	setCapacity := func(name, capacity string, conditions ...corev1.PersistentVolumeClaimCondition) {
		GinkgoHelper()
		pvc := getPVC(name)
		pvc.Status.Phase = corev1.ClaimBound
		pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(capacity)}
		pvc.Status.Conditions = conditions
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())
	}
	// createPVC plays the StatefulSet controller (which labels PVCs with the
	// selector only).
	createPVC := func(name, class, size string) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{
				LabelAppName: AppNamePostgresql, LabelAppInstance: cluster.Name,
			}},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				StorageClassName: &class,
				VolumeName:       "pv-" + ns + "-" + name,
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
				},
			},
		})).To(Succeed())
	}
	resize := func(size string) {
		GinkgoHelper()
		cluster.Spec.Storage.Size = size
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
	}
	// start creates the Cluster and its 5Gi primary volume.
	start := func(class string) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		reconcileOnce()
		Expect(condition()).To(BeNil(), "no volume exists yet")
		createPVC("data-db-0", class, "5Gi")
		setCapacity("data-db-0", "5Gi")
		reconcileOnce()
		expectCondition(metav1.ConditionTrue, ReasonStorageSizeApplied, "5Gi")
	}
	drainEvents := func() []string {
		var out []string
		for {
			select {
			case e := <-recorder.Events:
				out = append(out, e)
			default:
				return out
			}
		}
	}

	slotArg := func() string {
		GinkgoHelper()
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
		for _, a := range sts.Spec.Template.Spec.Containers[0].Args {
			if strings.HasPrefix(a, maxSlotWALKeepSizeArg) {
				return a
			}
		}
		return ""
	}
	queueEnv := func() []string {
		GinkgoHelper()
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
		var out []string
		for _, c := range sts.Spec.Template.Spec.Containers {
			for _, e := range c.Env {
				if e.Name == envArchivePushQueueMax {
					out = append(out, e.Value)
				}
			}
		}
		return out
	}
	stsGeneration := func() int64 {
		GinkgoHelper()
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
		return sts.Generation
	}
	startReplicatedWithBackup := func(class string) {
		GinkgoHelper()
		cluster.Spec.Replicas = 2
		Expect(k8sClient.Create(ctx, &postgresv1alpha1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: "wal", Namespace: ns}, Spec: physicalBackupSpec(cluster.Name),
		})).To(Succeed())
		start(class)
		Expect(slotArg()).To(Equal("max_slot_wal_keep_size=1280MB"))
		Expect(queueEnv()).To(Equal([]string{"1342177280", "1342177280"}))
	}

	It("does not touch the pods for a refused or invalid size", func() {
		startReplicatedWithBackup(fixed)
		before := stsGeneration()
		for size, reason := range map[string]string{
			"2Gi": ReasonShrinkNotSupported, "200GB": ReasonInvalidStorageSize, grown: ReasonExpansionNotAllowed,
		} {
			resize(size)
			reconcileOnce()
			Expect(condition().Reason).To(Equal(reason))
			Expect(stsGeneration()).To(Equal(before), size)
		}
	})

	It("restarts the pods once, when the volume has grown", func() {
		startReplicatedWithBackup(expandable)
		before := stsGeneration()
		resize(grown)
		reconcileOnce()
		reconcileOnce()
		Expect(stsGeneration()).To(Equal(before))
		setCapacity("data-db-0", grown)
		reconcileOnce()
		reconcileOnce()
		Expect(stsGeneration()).To(Equal(before + 1))
		Expect(slotArg()).To(Equal("max_slot_wal_keep_size=5120MB"))
		Expect(queueEnv()).To(Equal([]string{"5368709120", "5368709120"}))
	})

	// The state left by an older operator: the limits follow the raised spec,
	// the volume does not.
	upgraded := func(class string) {
		GinkgoHelper()
		cluster.Spec.Storage.Size = grown
		cluster.Spec.Replicas = 2
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		reconcileOnce()
		Expect(slotArg()).To(Equal("max_slot_wal_keep_size=5120MB"))
		createPVC("data-db-0", class, "5Gi")
		setCapacity("data-db-0", "5Gi")
	}

	It("keeps the WAL limits of an earlier raised size while the volume grows", func() {
		upgraded(expandable)
		before := stsGeneration()
		reconcileOnce()
		expectCondition(metav1.ConditionFalse, ReasonResizing, "")
		reconcileOnce()
		setCapacity("data-db-0", grown)
		reconcileOnce()
		expectCondition(metav1.ConditionTrue, ReasonStorageSizeApplied, "")
		Expect(stsGeneration()).To(Equal(before), "no restart at all")
	})

	It("lowers the WAL limits of an earlier raised size the volume cannot get", func() {
		upgraded(fixed)
		reconcileOnce()
		expectCondition(metav1.ConditionFalse, ReasonExpansionNotAllowed, "")
		Expect(slotArg()).To(Equal("max_slot_wal_keep_size=1280MB"))
	})

	It("keeps the WAL limits when only a standby's volume is refused", func() {
		upgraded(expandable)
		createPVC("data-db-1", fixed, "5Gi")
		setCapacity("data-db-1", "5Gi")
		before := stsGeneration()
		reconcileOnce()
		expectCondition(metav1.ConditionFalse, ReasonExpansionNotAllowed, "data-db-1")
		Expect(requestOf("data-db-0")).To(Equal(grown))
		setCapacity("data-db-0", grown)
		reconcileOnce()
		Expect(stsGeneration()).To(Equal(before))
	})

	It("keeps the WAL limits after a temporary error", func() {
		upgraded(expandable)
		before := stsGeneration()
		watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		r.Client = interceptor.NewClient(watching, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return apierrors.NewServiceUnavailable("try again")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		reconcileOnce()
		expectCondition(metav1.ConditionFalse, ReasonResizeFailed, "try again")
		Expect(stsGeneration()).To(Equal(before))
		r.Client = k8sClient
		reconcileOnce()
		expectCondition(metav1.ConditionFalse, ReasonResizing, "")
		Expect(stsGeneration()).To(Equal(before))
	})

	It("accepts a standby larger than the size the primary settled on", func() {
		cluster.Spec.Replicas = 2
		start(expandable)
		createPVC("data-db-1", expandable, grown)
		setCapacity("data-db-1", grown)
		reconcileOnce()
		expectCondition(metav1.ConditionTrue, ReasonStorageSizeApplied, "")
	})

	It("guides through taking back an expansion that failed", func() {
		start(expandable)
		resize(grown)
		reconcileOnce()
		setCapacity("data-db-0", "5Gi", corev1.PersistentVolumeClaimCondition{
			Type: corev1.PersistentVolumeClaimNodeResizeError, Status: corev1.ConditionTrue, Message: "pool is full"})
		resize("8Gi")
		reconcileOnce()
		expectCondition(metav1.ConditionFalse, ReasonResizeFailed, "of the PVC to 8Gi")
		Expect(condition().Message).To(ContainSubstring("pool is full"))
		Expect(requestOf("data-db-0")).To(Equal(grown), "the operator never lowers a request")
		resize("5Gi")
		reconcileOnce()
		expectCondition(metav1.ConditionFalse, ReasonResizeFailed, "slightly larger than 5Gi")
		Expect(condition().Message).To(ContainSubstring("pool is full"))
	})

	It("records a new event for another refused size with the same reason", func() {
		start(expandable)
		drainEvents()
		resize("2Gi")
		reconcileOnce()
		resize("3Gi")
		reconcileOnce()
		Expect(drainEvents()).To(ConsistOf(ContainSubstring("to 2Gi"), ContainSubstring("to 3Gi")))
	})

	It("expands a volume without pgop's labels", func() {
		start(expandable)
		pvc := getPVC("data-db-0")
		pvc.Labels = nil
		Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
		resize(grown)
		reconcileOnce()
		Expect(requestOf("data-db-0")).To(Equal(grown))
	})

	It("gives a standby the size of a primary larger than the spec", func() {
		cluster.Spec.Replicas = 2
		start(expandable)
		resize("2Gi")
		createPVC("data-db-1", expandable, "1Gi")
		setCapacity("data-db-1", "1Gi")
		reconcileOnce()
		Expect(requestOf("data-db-1")).To(Equal("5Gi"))
		expectCondition(metav1.ConditionFalse, ReasonShrinkNotSupported, "data-db-0")
	})

	It("reports a lost volume", func() {
		start(expandable)
		pvc := getPVC("data-db-0")
		pvc.Status.Phase = corev1.ClaimLost
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())
		reconcileOnce()
		expectCondition(metav1.ConditionFalse, ReasonVolumeLost, "pv-")
	})

	It("expands the existing volume in place and reports the progress", func() {
		start(expandable)
		uid := getPVC("data-db-0").UID
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
		drainEvents()

		resize(grown)
		reconcileOnce()
		Expect(requestOf("data-db-0")).To(Equal(grown))
		expectCondition(metav1.ConditionFalse, ReasonResizing, "from 5Gi to 20Gi")
		Expect(drainEvents()).To(ConsistOf(HavePrefix("Normal " + ReasonResizing)))

		setCapacity("data-db-0", "5Gi", corev1.PersistentVolumeClaimCondition{
			Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue})
		reconcileOnce()
		expectCondition(metav1.ConditionFalse, ReasonFileSystemResizePending, "data-db-0")

		setCapacity("data-db-0", grown)
		reconcileOnce()
		expectCondition(metav1.ConditionTrue, ReasonStorageSizeApplied, grown)
		Expect(drainEvents()).To(ConsistOf(HavePrefix("Normal " + ReasonStorageSizeApplied)))

		Expect(getPVC("data-db-0").UID).To(Equal(uid))
		after := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), after)).To(Succeed())
		Expect(after.UID).To(Equal(sts.UID))
		Expect(after.Generation).To(Equal(sts.Generation), "a single instance must not restart")
	})

	It("refuses a smaller size and leaves the volume alone", func() {
		start(expandable)
		drainEvents()
		resize("2Gi")
		reconcileOnce()
		Expect(requestOf("data-db-0")).To(Equal("5Gi"))
		expectCondition(metav1.ConditionFalse, ReasonShrinkNotSupported, "cannot be reduced to 2Gi")
		Expect(drainEvents()).To(ConsistOf(HavePrefix("Warning " + ReasonShrinkNotSupported)))
		reconcileOnce()
		Expect(drainEvents()).To(BeEmpty(), "reported once")
		Expect(meta.FindStatusCondition(cluster.Status.Conditions, ConditionTypeAvailable)).NotTo(BeNil())

		resize("5Gi")
		reconcileOnce()
		expectCondition(metav1.ConditionTrue, ReasonStorageSizeApplied, "5Gi")
	})

	It("reports a StorageClass that does not allow expansion", func() {
		start(fixed)
		drainEvents()
		resize(grown)
		res := reconcileOnce()
		Expect(requestOf("data-db-0")).To(Equal("5Gi"))
		expectCondition(metav1.ConditionFalse, ReasonExpansionNotAllowed, "storageclass")
		Expect(drainEvents()).To(ConsistOf(HavePrefix("Warning " + ReasonExpansionNotAllowed)))
		Expect(res.RequeueAfter).To(And(BeNumerically(">", 0), BeNumerically("<=", storageRecheck)))
	})

	It("reports an exceeded quota and retries", func() {
		start(expandable)
		quota := &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "storage", Namespace: ns},
			Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceRequestsStorage: resource.MustParse("10Gi")}},
		}
		Expect(k8sClient.Create(ctx, quota)).To(Succeed())
		quota.Status = corev1.ResourceQuotaStatus{
			Hard: quota.Spec.Hard,
			Used: corev1.ResourceList{corev1.ResourceRequestsStorage: resource.MustParse("5Gi")},
		}
		Expect(k8sClient.Status().Update(ctx, quota)).To(Succeed())

		resize(grown)
		// The admission plugin caches quotas.
		Eventually(func(g Gomega) {
			pvc := getPVC("data-db-0").DeepCopy()
			pvc.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse(grown)
			g.Expect(k8sClient.Update(ctx, pvc, client.DryRunAll)).To(MatchError(ContainSubstring("exceeded quota")))
		}).Should(Succeed())
		reconcileOnce()
		Expect(requestOf("data-db-0")).To(Equal("5Gi"))
		expectCondition(metav1.ConditionFalse, ReasonQuotaExceeded, "exceeded quota")

		Expect(k8sClient.Delete(ctx, quota)).To(Succeed())
		Eventually(func(g Gomega) {
			reconcileOnce()
			g.Expect(requestOf("data-db-0")).To(Equal(grown))
		}).Should(Succeed())
	})

	It("reports an error of the storage driver", func() {
		start(expandable)
		resize(grown)
		reconcileOnce()
		setCapacity("data-db-0", "5Gi", corev1.PersistentVolumeClaimCondition{
			Type: corev1.PersistentVolumeClaimControllerResizeError, Status: corev1.ConditionTrue, Message: "pool is full"})
		reconcileOnce()
		expectCondition(metav1.ConditionFalse, ReasonResizeFailed, "pool is full")
	})

	It("reports an invalid size instead of panicking", func() {
		start(expandable)
		resize("5 gigabytes")
		reconcileOnce()
		expectCondition(metav1.ConditionFalse, ReasonInvalidStorageSize, "5 gigabytes")

		other := &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "db-invalid", Namespace: ns},
			Spec:       postgresv1alpha1.ClusterSpec{Storage: postgresv1alpha1.StorageSpec{Size: "5 gigabytes!"}},
		}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(other)})
		Expect(err).To(MatchError(ContainSubstring("spec.storage.size")))
	})

	It("expands standby volumes, also one added later at the original size", func() {
		cluster.Spec.Replicas = 2
		start(expandable)
		Expect(slotArg()).To(Equal("max_slot_wal_keep_size=1280MB"))

		resize(grown)
		reconcileOnce()
		By("keeping the derived setting until the volume really has the size")
		Expect(slotArg()).To(Equal("max_slot_wal_keep_size=1280MB"))
		setCapacity("data-db-0", grown)
		reconcileOnce()
		Expect(slotArg()).To(Equal("max_slot_wal_keep_size=5120MB"))
		expectCondition(metav1.ConditionTrue, ReasonStorageSizeApplied, "")

		createPVC("data-db-1", expandable, "5Gi")
		reconcileOnce()
		Expect(requestOf("data-db-1")).To(Equal("5Gi"))
		expectCondition(metav1.ConditionFalse, ReasonVolumePending, "data-db-1")
		setCapacity("data-db-1", "5Gi")
		reconcileOnce()
		Expect(requestOf("data-db-1")).To(Equal(grown))
		expectCondition(metav1.ConditionFalse, ReasonResizing, "data-db-1")
		setCapacity("data-db-1", grown)
		reconcileOnce()
		expectCondition(metav1.ConditionTrue, ReasonStorageSizeApplied, "")
	})

	It("retries while the TLS Secret is missing", func() {
		start(fixed)
		cluster.Spec.TLS = &postgresv1alpha1.ClusterTLSSpec{SecretName: "no-such-secret"}
		resize(grown)
		res := reconcileOnce()
		expectCondition(metav1.ConditionFalse, ReasonExpansionNotAllowed, "")
		Expect(res.RequeueAfter).To(And(BeNumerically(">", 0), BeNumerically("<=", storageRecheck)))
	})

	It("expands the volume while the TLS Secret is missing", func() {
		start(expandable)
		cluster.Spec.TLS = &postgresv1alpha1.ClusterTLSSpec{SecretName: "no-such-secret"}
		resize(grown)
		reconcileOnce()
		Expect(requestOf("data-db-0")).To(Equal(grown))
		expectCondition(metav1.ConditionFalse, ReasonResizing, "")
	})

	It("maps data PVCs to their Cluster", func() {
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-db-0", Namespace: ns,
			Labels: map[string]string{LabelAppName: AppNamePostgresql, LabelAppInstance: "db"}}}
		Expect(clustersForDataPVC(ctx, pvc)).To(ConsistOf(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)}))
		pvc.Name = "other-db-0"
		Expect(clustersForDataPVC(ctx, pvc)).To(BeEmpty())
		pvc.Name, pvc.Labels = "data-db-0", nil
		Expect(clustersForDataPVC(ctx, pvc)).To(BeEmpty())
	})
})
