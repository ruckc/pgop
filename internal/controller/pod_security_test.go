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
	"slices"

	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

var _ = Describe("Cluster podSecurity and read-only root filesystem", func() {
	const ns = "default"
	ctx := context.Background()

	create := func(image string, ps *postgresv1alpha1.PodSecuritySpec) (*ClusterReconciler, types.NamespacedName) {
		name := fmt.Sprintf("test-podsec-%d", time.Now().UnixNano())
		cluster := &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       postgresv1alpha1.ClusterSpec{Image: image, PodSecurity: ps},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() {
			cluster.Finalizers = nil
			_ = k8sClient.Update(ctx, cluster)
			_ = k8sClient.Delete(ctx, cluster)
		})
		r := &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		nn := types.NamespacedName{Name: name, Namespace: ns}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		return r, nn
	}
	envOf := func(c corev1.Container) map[string]string {
		m := map[string]string{}
		for _, e := range c.Env {
			m[e.Name] = e.Value
		}
		return m
	}

	It("runs postgres read-only with writable socket and /tmp volumes and tolerant probes", func() {
		_, nn := create("postgres:18", nil)
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		spec := sts.Spec.Template.Spec
		pg := spec.Containers[0]
		Expect(*pg.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())
		Expect(pg.VolumeMounts).To(ContainElements(
			corev1.VolumeMount{Name: "pg-socket", MountPath: "/var/run/postgresql"},
			corev1.VolumeMount{Name: "tmp", MountPath: "/tmp"}))
		names := make([]string, 0, len(spec.Volumes))
		for _, v := range spec.Volumes {
			Expect(v.EmptyDir).NotTo(BeNil(), v.Name)
			names = append(names, v.Name)
		}
		Expect(names).To(ConsistOf("pg-socket", "tmp"))
		Expect(pg.StartupProbe).NotTo(BeNil())
		Expect(pg.StartupProbe.TimeoutSeconds).To(Equal(int32(5)))
		Expect(pg.StartupProbe.PeriodSeconds * pg.StartupProbe.FailureThreshold).To(Equal(int32(1800)))
		Expect(pg.LivenessProbe.TimeoutSeconds).To(Equal(int32(5)))
		Expect(pg.LivenessProbe.FailureThreshold).To(Equal(int32(6)))
		Expect(pg.LivenessProbe.InitialDelaySeconds).To(BeZero())
		Expect(pg.ReadinessProbe.TimeoutSeconds).To(Equal(int32(5)))
		// Default identity, no init container on PG18.
		Expect(*spec.SecurityContext.RunAsUser).To(Equal(int64(999)))
		Expect(*spec.SecurityContext.RunAsGroup).To(Equal(int64(999)))
		Expect(*spec.SecurityContext.FSGroup).To(Equal(int64(999)))
		Expect(withoutLayoutCheck(spec.InitContainers)).To(BeEmpty())
	})

	It("defaults podSecurity to 999:999 when set empty", func() {
		_, nn := create("postgres:18", &postgresv1alpha1.PodSecuritySpec{})
		c := &postgresv1alpha1.Cluster{}
		Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
		Expect(c.Spec.PodSecurity.RunAsUser).To(Equal(int64(999)))
		Expect(c.Spec.PodSecurity.RunAsGroup).To(Equal(int64(999)))
	})

	It("runs a new Cluster as the configured UID/GID without a root container", func() {
		_, nn := create("postgres:18-alpine", &postgresv1alpha1.PodSecuritySpec{RunAsUser: 70, RunAsGroup: 70})
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		spec := sts.Spec.Template.Spec
		Expect(*spec.SecurityContext.RunAsUser).To(Equal(int64(70)))
		Expect(*spec.SecurityContext.RunAsGroup).To(Equal(int64(70)))
		Expect(*spec.SecurityContext.FSGroup).To(Equal(int64(70)))
		Expect(withoutLayoutCheck(spec.InitContainers)).To(BeEmpty())
		Expect(sts.Annotations).To(HaveKeyWithValue(AnnotationDataOwner, "70:70"))
	})

	It("changes the volume ownership once, then drops the root init container", func() {
		r, nn := create("postgres:18", nil)
		reconcileOnce := func() {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
		}
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(sts.Annotations).To(HaveKeyWithValue(AnnotationDataOwner, "999:999"))

		c := &postgresv1alpha1.Cluster{}
		Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
		c.Spec.PodSecurity = &postgresv1alpha1.PodSecuritySpec{RunAsUser: 10999, RunAsGroup: 10999}
		Expect(k8sClient.Update(ctx, c)).To(Succeed())
		reconcileOnce()

		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(*sts.Spec.Template.Spec.SecurityContext.RunAsUser).To(Equal(int64(10999)))
		Expect(withoutLayoutCheck(sts.Spec.Template.Spec.InitContainers)).To(HaveLen(1))
		ic := withoutLayoutCheck(sts.Spec.Template.Spec.InitContainers)[0]
		Expect(ic.Name).To(Equal("volume-permissions"))
		Expect(*ic.SecurityContext.RunAsUser).To(Equal(int64(0)))
		Expect(*ic.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())
		env := envOf(ic)
		Expect(env).To(HaveKeyWithValue("PG_UID", "10999"))
		Expect(env).To(HaveKeyWithValue("PG_GID", "10999"))
		Expect(env).To(HaveKeyWithValue("DATA_DIR", "/var/lib/postgresql"))
		Expect(env).To(HaveKeyWithValue("PGDATA", "/var/lib/postgresql/18/docker"))
		Expect(env).To(HaveKeyWithValue("CHOWN_ALL", "true"))
		Expect(sts.Annotations).To(HaveKeyWithValue(AnnotationDataOwner, dataOwnerUnknown))

		// Not rolled out yet: nothing changes.
		gen := sts.Generation
		reconcileOnce()
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(sts.Generation).To(Equal(gen))
		Expect(sts.Annotations).To(HaveKeyWithValue(AnnotationDataOwner, dataOwnerUnknown))

		// The StatefulSet controller rolled every pod out: record the owner,
		// then drop the init container.
		sts.Status.ObservedGeneration = sts.Generation
		sts.Status.Replicas = *sts.Spec.Replicas
		sts.Status.UpdatedReplicas = *sts.Spec.Replicas
		sts.Status.ReadyReplicas = *sts.Spec.Replicas
		sts.Status.CurrentRevision = "rev-2"
		sts.Status.UpdateRevision = "rev-2"
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
		reconcileOnce()
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(sts.Annotations).To(HaveKeyWithValue(AnnotationDataOwner, "10999:10999"))
		reconcileOnce()
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(withoutLayoutCheck(sts.Spec.Template.Spec.InitContainers)).To(BeEmpty())
		Expect(*sts.Spec.Template.Spec.SecurityContext.RunAsUser).To(Equal(int64(10999)))

		gen = sts.Generation
		reconcileOnce()
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(sts.Generation).To(Equal(gen))
	})

	It("keeps the ownership change on a StatefulSet without the data-owner annotation", func() {
		r, nn := create("postgres:18", nil)
		reconcileOnce := func() {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
		}
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		// A StatefulSet created before the annotation existed.
		delete(sts.Annotations, AnnotationDataOwner)
		Expect(k8sClient.Update(ctx, sts)).To(Succeed())

		c := &postgresv1alpha1.Cluster{}
		Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
		c.Spec.PodSecurity = &postgresv1alpha1.PodSecuritySpec{RunAsUser: 1000, RunAsGroup: 1000}
		Expect(k8sClient.Update(ctx, c)).To(Succeed())
		// Reconciled repeatedly before the pods have rolled out: the
		// ownership change must stay in the template.
		for range 3 {
			reconcileOnce()
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			Expect(sts.Annotations).To(HaveKeyWithValue(AnnotationDataOwner, dataOwnerUnknown))
			Expect(withoutLayoutCheck(sts.Spec.Template.Spec.InitContainers)).To(HaveLen(1))
			Expect(envOf(withoutLayoutCheck(sts.Spec.Template.Spec.InitContainers)[0])).To(HaveKeyWithValue("CHOWN_ALL", "true"))
		}
	})

	It("keeps the ownership change when a UID change is reverted before it rolled out", func() {
		r, nn := create("postgres:18", nil)
		reconcileOnce := func() {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
		}
		c := &postgresv1alpha1.Cluster{}
		Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
		c.Spec.PodSecurity = &postgresv1alpha1.PodSecuritySpec{RunAsUser: 1000, RunAsGroup: 1000}
		Expect(k8sClient.Update(ctx, c)).To(Succeed())
		reconcileOnce()

		Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
		c.Spec.PodSecurity = &postgresv1alpha1.PodSecuritySpec{RunAsUser: 999, RunAsGroup: 999}
		Expect(k8sClient.Update(ctx, c)).To(Succeed())
		reconcileOnce()
		reconcileOnce()

		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(*sts.Spec.Template.Spec.SecurityContext.RunAsUser).To(Equal(int64(999)))
		Expect(sts.Annotations).To(HaveKeyWithValue(AnnotationDataOwner, dataOwnerUnknown))
		Expect(withoutLayoutCheck(sts.Spec.Template.Spec.InitContainers)).To(HaveLen(1))
		Expect(envOf(withoutLayoutCheck(sts.Spec.Template.Spec.InitContainers)[0])).To(HaveKeyWithValue("PG_UID", "999"))
		Expect(envOf(withoutLayoutCheck(sts.Spec.Template.Spec.InitContainers)[0])).To(HaveKeyWithValue("CHOWN_ALL", "true"))
	})

	It("stamps the data owner on an unannotated StatefulSet without restarting it", func() {
		r, nn := create("postgres:18", nil)
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		delete(sts.Annotations, AnnotationDataOwner)
		Expect(k8sClient.Update(ctx, sts)).To(Succeed())
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		gen := sts.Generation
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(sts.Annotations).To(HaveKeyWithValue(AnnotationDataOwner, "999:999"))
		Expect(withoutLayoutCheck(sts.Spec.Template.Spec.InitContainers)).To(BeEmpty())
		Expect(sts.Generation).To(Equal(gen))
	})

	It("mounts no ServiceAccount token, also on a StatefulSet created before", func() {
		r, nn := create("postgres:18", nil)
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.AutomountServiceAccountToken).To(HaveValue(BeFalse()))

		By("converging a StatefulSet without the field once")
		sts.Spec.Template.Spec.AutomountServiceAccountToken = nil
		Expect(k8sClient.Update(ctx, sts)).To(Succeed())
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
		gen := sts.Generation
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(sts.Generation).To(Equal(gen), "converged: no further rollout")
	})

	It("rolls an upgrade (token and password-sync hook) out to one existing Cluster at a time", func() {
		r, first := create("postgres:18", nil)
		_, second := create("postgres:18", nil)
		dropToken := func(nn types.NamespacedName) {
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			sts.Spec.Template.Spec.AutomountServiceAccountToken = nil
			sts.Spec.Template.Spec.Containers[0].Lifecycle.PostStart.Exec.Command = []string{"sh", "-c", "old-hook"}
			Expect(k8sClient.Update(ctx, sts)).To(Succeed())
		}
		hook := func(nn types.NamespacedName) string {
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			return sts.Spec.Template.Spec.Containers[0].Lifecycle.PostStart.Exec.Command[2]
		}
		token := func(nn types.NamespacedName) *bool {
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			return sts.Spec.Template.Spec.AutomountServiceAccountToken
		}
		dropToken(first)
		dropToken(second)

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: first})
		Expect(err).NotTo(HaveOccurred())
		Expect(token(first)).To(HaveValue(BeFalse()))

		By("waiting while the first one rolls out")
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: second})
		Expect(err).NotTo(HaveOccurred())
		Expect(token(second)).To(BeNil())
		Expect(hook(second)).To(Equal("old-hook"), "the whole upgrade waits, not only the token")
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(res.RequeueAfter).To(BeNumerically("<=", tokenRolloutRecheck))

		By("going once the first one's pods are updated and ready")
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, first, sts)).To(Succeed())
		sts.Status.ObservedGeneration = sts.Generation
		sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.UpdatedReplicas = 1, 1, 1
		sts.Status.CurrentRevision, sts.Status.UpdateRevision = "r2", "r2"
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: second})
		Expect(err).NotTo(HaveOccurred())
		Expect(token(second)).To(HaveValue(BeFalse()))
		Expect(hook(second)).To(Equal(passwordSyncScript))
	})

	It("makes the upgrade's changes in a parameters restart of a waiting Cluster", func() {
		r, first := create("postgres:18", nil)
		_, second := create("postgres:18", nil)
		for _, nn := range []types.NamespacedName{first, second} {
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			sts.Spec.Template.Spec.AutomountServiceAccountToken = nil
			sts.Spec.Template.Spec.Containers[0].Lifecycle.PostStart.Exec.Command = []string{"sh", "-c", "old-hook"}
			Expect(k8sClient.Update(ctx, sts)).To(Succeed())
		}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: first})
		Expect(err).NotTo(HaveOccurred())
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: second})
		Expect(err).NotTo(HaveOccurred())

		c := &postgresv1alpha1.Cluster{}
		Expect(k8sClient.Get(ctx, second, c)).To(Succeed())
		Expect(r.restartForParameters(ctx, c, "new-config")).To(Succeed())
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, second, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
		Expect(sts.Spec.Template.Spec.Containers[0].Lifecycle.PostStart.Exec.Command[2]).To(Equal(passwordSyncScript))
		gen := sts.Generation
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: second})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, second, sts)).To(Succeed())
		Expect(sts.Generation).To(Equal(gen), "no second rollout")
	})

	It("lets the token removal ride along, and moves on after a while or when the previous one is gone", func() {
		r, first := create("postgres:18", nil)
		_, second := create("postgres:18", nil)
		_, third := create("postgres:18", nil)
		clock := time.Now()
		r.Now = func() time.Time { return clock }
		token := func(nn types.NamespacedName) *bool {
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			return sts.Spec.Template.Spec.AutomountServiceAccountToken
		}
		for _, nn := range []types.NamespacedName{first, second, third} {
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			sts.Spec.Template.Spec.AutomountServiceAccountToken = nil
			Expect(k8sClient.Update(ctx, sts)).To(Succeed())
		}
		reconcileOK := func(nn types.NamespacedName) {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
		}
		reconcileOK(first)
		Expect(token(first)).To(HaveValue(BeFalse()))
		reconcileOK(second)
		Expect(token(second)).To(BeNil(), "waits: the first is not rolled out")

		By("riding along with another template change without waiting")
		c := &postgresv1alpha1.Cluster{}
		Expect(k8sClient.Get(ctx, third, c)).To(Succeed())
		c.Spec.Image = "postgres:18-trixie"
		Expect(k8sClient.Update(ctx, c)).To(Succeed())
		reconcileOK(third)
		Expect(token(third)).To(HaveValue(BeFalse()))

		By("moving on once the first has had tokenRolloutWait")
		clock = clock.Add(tokenRolloutWait + time.Second)
		reconcileOK(second)
		Expect(token(second)).To(HaveValue(BeFalse()))

		By("not waiting for a StatefulSet that is gone")
		_, fourth := create("postgres:18", nil)
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, fourth, sts)).To(Succeed())
		sts.Spec.Template.Spec.AutomountServiceAccountToken = nil
		Expect(k8sClient.Update(ctx, sts)).To(Succeed())
		Expect(k8sClient.Get(ctx, second, sts)).To(Succeed())
		Expect(k8sClient.Delete(ctx, sts)).To(Succeed())
		reconcileOK(fourth)
		Expect(token(fourth)).To(HaveValue(BeFalse()))
	})

	It("refuses to remove podSecurity unless it is 999:999", func() {
		_, nn := create("postgres:18", &postgresv1alpha1.PodSecuritySpec{RunAsUser: 70, RunAsGroup: 70})
		c := &postgresv1alpha1.Cluster{}
		Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
		c.Spec.PodSecurity = nil
		err := k8sClient.Update(ctx, c)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("podSecurity can only be removed while it is 999:999"))

		Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
		c.Spec.PodSecurity = &postgresv1alpha1.PodSecuritySpec{RunAsUser: 999, RunAsGroup: 999}
		Expect(k8sClient.Update(ctx, c)).To(Succeed())
		Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
		c.Spec.PodSecurity = nil
		Expect(k8sClient.Update(ctx, c)).To(Succeed())
	})

	It("rejects a negative UID", func() {
		cluster := &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("test-podsec-root-%d", time.Now().UnixNano()), Namespace: ns},
			Spec: postgresv1alpha1.ClusterSpec{Image: "postgres:18",
				PodSecurity: &postgresv1alpha1.PodSecuritySpec{RunAsUser: -1, RunAsGroup: 999}},
		}
		Expect(k8sClient.Create(ctx, cluster)).NotTo(Succeed())
	})
})

// withoutWritable drops the writable emptyDir volumes every PostgreSQL pod
// has (postgresWritableVolumes), so tests can assert the feature-specific
// volumes.
func withoutWritable(vols []corev1.Volume) []corev1.Volume {
	out := make([]corev1.Volume, 0, len(vols))
	for _, v := range vols {
		if v.Name != postgresSocketVolume && v.Name != postgresTmpVolume {
			out = append(out, v)
		}
	}
	return out
}

// mountsWithoutWritable is withoutWritable for container volume mounts.
func mountsWithoutWritable(mounts []corev1.VolumeMount) []corev1.VolumeMount {
	out := make([]corev1.VolumeMount, 0, len(mounts))
	for _, m := range mounts {
		if m.Name != postgresSocketVolume && m.Name != postgresTmpVolume {
			out = append(out, m)
		}
	}
	return out
}

// withoutLayoutCheck drops the data-layout-check init container, which new
// Clusters get first (see withDataLayoutCheck), from the init containers.
func withoutLayoutCheck(ics []corev1.Container) []corev1.Container {
	return slices.DeleteFunc(slices.Clone(ics), func(c corev1.Container) bool { return c.Name == dataLayoutCheckContainerName })
}
