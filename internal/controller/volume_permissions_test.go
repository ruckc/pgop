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
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

const (
	pg16Image = "postgres:16"
	pg17Image = "postgres:17"
	dbVolume  = "data-db-0"
)

var _ = Describe("Cluster volume-permissions init container", func() {
	const ClusterNamespace = "default"
	ctx := context.Background()

	// legacyVolume creates the retained primary volume of a Cluster created
	// before the subdirectory layout: data at the volume's root, no
	// AnnotationDataLayout.
	legacyVolume := func(name string) {
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "data-" + name + "-0", Namespace: ClusterNamespace},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			},
		}
		Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pvc) })
	}

	reconcileCluster := func(image string, legacy bool) (*ClusterReconciler, types.NamespacedName) {
		name := fmt.Sprintf("test-volperm-%d", time.Now().UnixNano())
		if legacy {
			legacyVolume(name)
		}
		cluster := &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ClusterNamespace},
			Spec:       postgresv1alpha1.ClusterSpec{Image: image},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() {
			cluster.Finalizers = nil
			_ = k8sClient.Update(ctx, cluster)
			_ = k8sClient.Delete(ctx, cluster)
		})
		r := &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		nn := types.NamespacedName{Name: name, Namespace: ClusterNamespace}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		return r, nn
	}
	expectOnlyLayoutCheck := func(ics []corev1.Container) {
		GinkgoHelper()
		Expect(ics).To(HaveLen(1))
		ic := ics[0]
		Expect(ic.Name).To(Equal(dataLayoutCheckContainerName))
		Expect(ic.SecurityContext.RunAsUser).To(BeNil())
		Expect(*ic.SecurityContext.RunAsNonRoot).To(BeTrue())
		Expect(ic.SecurityContext.Capabilities.Add).To(BeEmpty())
		Expect(ic.VolumeMounts).To(ConsistOf(corev1.VolumeMount{Name: dataVolumeName, MountPath: legacyPGDATA, ReadOnly: true}))
	}
	podSecurity := func(nn types.NamespacedName) *metav1.Condition {
		c := &postgresv1alpha1.Cluster{}
		Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
		return meta.FindStatusCondition(c.Status.Conditions, ConditionTypePodSecurityRestricted)
	}

	for _, image := range []string{pg16Image, pg17Image} {
		It("puts the data of a new "+image+" Cluster in a subdirectory, without a root container", func() {
			_, nn := reconcileCluster(image, false)
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			spec := sts.Spec.Template.Spec
			expectOnlyLayoutCheck(spec.InitContainers)
			Expect(templatePGDATA(sts)).To(Equal("/var/lib/postgresql/data/pgdata"))
			Expect(spec.Containers[0].VolumeMounts).To(ContainElement(HaveField("MountPath", "/var/lib/postgresql/data")))
			Expect(sts.Spec.VolumeClaimTemplates[0].Annotations).To(HaveKeyWithValue(AnnotationDataLayout, "Subdirectory"))
			Expect(*spec.SecurityContext.FSGroup).To(Equal(int64(999)))

			c := &postgresv1alpha1.Cluster{}
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			Expect(c.Status.DataLayout).To(Equal(postgresv1alpha1.DataLayoutSubdirectory))
			l, err := resolvePostgresLayout(c)
			Expect(err).NotTo(HaveOccurred())
			Expect(l.PGDATA).To(Equal(templatePGDATA(sts)))
			Expect(podSecurity(nn).Status).To(Equal(metav1.ConditionTrue))
		})

		It("adds a minimal-capability root init container for "+image+" data at the volume's root", func() {
			_, nn := reconcileCluster(image, true)
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			spec := sts.Spec.Template.Spec
			Expect(templatePGDATA(sts)).To(Equal("/var/lib/postgresql/data"))
			Expect(sts.Spec.VolumeClaimTemplates[0].Annotations).To(BeEmpty())

			Expect(spec.InitContainers).To(HaveLen(1))
			ic := spec.InitContainers[0]
			Expect(ic.Name).To(Equal("volume-permissions"))
			Expect(*ic.SecurityContext.RunAsUser).To(Equal(int64(0)))
			Expect(*ic.SecurityContext.RunAsNonRoot).To(BeFalse())
			Expect(*ic.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
			Expect(ic.SecurityContext.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
			Expect(ic.SecurityContext.Capabilities.Add).To(ConsistOf(
				corev1.Capability("CHOWN"), corev1.Capability("FOWNER"), corev1.Capability("DAC_OVERRIDE")))
			Expect(ic.VolumeMounts).To(HaveLen(1))

			pg := spec.Containers[0]
			Expect(*pg.SecurityContext.RunAsNonRoot).To(BeTrue())
			Expect(*pg.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
			Expect(pg.SecurityContext.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
			Expect(pg.SecurityContext.Capabilities.Add).To(BeEmpty())
			Expect(spec.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))
			Expect(*spec.SecurityContext.FSGroup).To(Equal(int64(999)))

			cond := podSecurity(nn)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(ReasonDataAtVolumeRoot))
		})
	}

	It("keeps the subdirectory layout of a retained volume", func() {
		name := fmt.Sprintf("test-volperm-%d", time.Now().UnixNano())
		legacyVolume(name)
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "data-" + name + "-0", Namespace: ClusterNamespace}, pvc)).To(Succeed())
		pvc.Annotations = map[string]string{AnnotationDataLayout: "Subdirectory"}
		Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
		cluster := &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ClusterNamespace},
			Spec:       postgresv1alpha1.ClusterSpec{Image: pg17Image},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() {
			cluster.Finalizers = nil
			_ = k8sClient.Update(ctx, cluster)
			_ = k8sClient.Delete(ctx, cluster)
		})
		r := &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		nn := client.ObjectKeyFromObject(cluster)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(templatePGDATA(sts)).To(Equal("/var/lib/postgresql/data/pgdata"))
		expectOnlyLayoutCheck(sts.Spec.Template.Spec.InitContainers)
	})

	It("gives a new PG18 Cluster only the non-root layout check", func() {
		r, nn := reconcileCluster(DefaultPostgresImage, false)
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.InitContainers).To(HaveLen(1))
		check := sts.Spec.Template.Spec.InitContainers[0]
		Expect(check.Name).To(Equal(dataLayoutCheckContainerName))
		Expect(check.Env).To(ContainElement(corev1.EnvVar{Name: "OTHER_DIRS", Value: "/var/lib/postgresql/pgdata"}))
		Expect(check.SecurityContext.RunAsUser).To(BeNil())
		Expect(podSecurity(nn).Status).To(Equal(metav1.ConditionTrue))

		By("not adding it to an existing PG18 StatefulSet created without it")
		sts.Spec.Template.Spec.InitContainers = nil
		Expect(k8sClient.Update(ctx, sts)).To(Succeed())
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		gen := sts.Generation
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(sts.Generation).To(Equal(gen))
		Expect(sts.Spec.Template.Spec.InitContainers).To(BeEmpty())
	})

	It("never changes the layout of an existing StatefulSet", func() {
		for _, legacy := range []bool{true, false} {
			r, nn := reconcileCluster(pg16Image, legacy)
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			pgdata, gen := templatePGDATA(sts), sts.Generation

			By("losing the status, as after an upgrade from a release without status.dataLayout")
			c := &postgresv1alpha1.Cluster{}
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			c.Status.DataLayout = ""
			Expect(k8sClient.Status().Update(ctx, c)).To(Succeed())
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			Expect(templatePGDATA(sts)).To(Equal(pgdata))
			Expect(sts.Generation).To(Equal(gen))
		}
	})

	It("backfills the init container on an existing StatefulSet and then is a no-op", func() {
		r, nn := reconcileCluster(pg16Image, true)
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		sts.Spec.Template.Spec.InitContainers = nil
		Expect(k8sClient.Update(ctx, sts)).To(Succeed())

		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.InitContainers).To(HaveLen(1))
		Expect(sts.Spec.Template.Spec.InitContainers[0].Name).To(Equal("volume-permissions"))

		gen := sts.Generation
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		Expect(sts.Generation).To(Equal(gen))
	})

	It("refuses a new Cluster whose postgresMajorVersion contradicts the image", func() {
		name := fmt.Sprintf("test-volperm-%d", time.Now().UnixNano())
		cluster := &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ClusterNamespace},
			Spec:       postgresv1alpha1.ClusterSpec{Image: DefaultPostgresImage, PostgresMajorVersion: new(int32(17))},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() {
			cluster.Finalizers = nil
			_ = k8sClient.Update(ctx, cluster)
			_ = k8sClient.Delete(ctx, cluster)
		})
		r := &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).To(MatchError(ContainSubstring("Image postgres:18 is PostgreSQL 18, but the data directory would be laid out for PostgreSQL 17")))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), &appsv1.StatefulSet{})).NotTo(Succeed())
	})

	It("recreates the StatefulSet of a Cluster that ran with a contradicting postgresMajorVersion", func() {
		name := fmt.Sprintf("test-volperm-%d", time.Now().UnixNano())
		legacyVolume(name)
		cluster := &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ClusterNamespace},
			Spec:       postgresv1alpha1.ClusterSpec{Image: DefaultPostgresImage, PostgresMajorVersion: new(int32(17))},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() {
			cluster.Finalizers = nil
			_ = k8sClient.Update(ctx, cluster)
			_ = k8sClient.Delete(ctx, cluster)
		})
		r := &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
		Expect(templatePGDATA(sts)).To(Equal(legacyPGDATA))
	})

	It("gives backup and restore Jobs the layout of the StatefulSet, also before the status has it", func() {
		for _, legacy := range []bool{true, false} {
			_, nn := reconcileCluster(pg17Image, legacy)
			c := &postgresv1alpha1.Cluster{}
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			c.Status.DataLayout = ""
			l, err := clusterLayout(ctx, k8sClient, c)
			Expect(err).NotTo(HaveOccurred())
			Expect(l.PGDATA).To(Equal(templatePGDATA(sts)))
		}
		c := &postgresv1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "not-created", Namespace: ClusterNamespace},
			Spec: postgresv1alpha1.ClusterSpec{Image: pg17Image}}
		_, err := clusterLayout(ctx, k8sClient, c)
		Expect(err).To(MatchError(errLayoutPending))
		c.Spec.Image = DefaultPostgresImage
		l, err := clusterLayout(ctx, k8sClient, c)
		Expect(err).NotTo(HaveOccurred())
		Expect(l.PGDATA).To(Equal("/var/lib/postgresql/18/docker"))
	})

	It("never moves the data directory of an existing StatefulSet to another major version", func() {
		for _, legacy := range []bool{true, false} {
			r, nn := reconcileCluster(pg17Image, legacy)
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			pgdata, gen := templatePGDATA(sts), sts.Generation
			c := &postgresv1alpha1.Cluster{}
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			c.Spec.Image = DefaultPostgresImage
			Expect(k8sClient.Update(ctx, c)).To(Succeed())
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).To(MatchError(ContainSubstring("pgop does not upgrade major versions")))
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			Expect(sts.Generation).To(Equal(gen))

			By("going back to the old image")
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			c.Spec.Image = pg17Image
			Expect(k8sClient.Update(ctx, c)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			Expect(templatePGDATA(sts)).To(Equal(pgdata))
			Expect(sts.Generation).To(Equal(gen))
		}
	})

	It("refuses a PG18 Cluster on a volume with PG17 data in the subdirectory", func() {
		name := fmt.Sprintf("test-volperm-%d", time.Now().UnixNano())
		legacyVolume(name)
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "data-" + name + "-0", Namespace: ClusterNamespace}, pvc)).To(Succeed())
		pvc.Annotations = map[string]string{AnnotationDataLayout: "Subdirectory"}
		Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
		cluster := &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ClusterNamespace},
			Spec:       postgresv1alpha1.ClusterSpec{Image: DefaultPostgresImage},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() {
			cluster.Finalizers = nil
			_ = k8sClient.Update(ctx, cluster)
			_ = k8sClient.Delete(ctx, cluster)
		})
		r := &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).To(MatchError(ContainSubstring("would not find it and start an empty database")))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), &appsv1.StatefulSet{})).NotTo(Succeed())
	})

	It("keeps PGDATA at the volume's root for a new Cluster that asks for it", func() {
		name := fmt.Sprintf("test-volperm-%d", time.Now().UnixNano())
		cluster := &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ClusterNamespace,
				Annotations: map[string]string{AnnotationDataLayout: "VolumeRoot"}},
			Spec: postgresv1alpha1.ClusterSpec{Image: pg16Image},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		DeferCleanup(func() {
			cluster.Finalizers = nil
			_ = k8sClient.Update(ctx, cluster)
			_ = k8sClient.Delete(ctx, cluster)
		})
		r := &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		Expect(err).NotTo(HaveOccurred())
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
		Expect(templatePGDATA(sts)).To(Equal(legacyPGDATA))
		Expect(sts.Spec.Template.Spec.InitContainers).To(ConsistOf(HaveField("Name", volumePermissionsContainerName)))
	})

	DescribeTable("compares postgresMajorVersion of a new Cluster with the version its image tag names",
		func(image string, refused bool) {
			c := &postgresv1alpha1.Cluster{Spec: postgresv1alpha1.ClusterSpec{Image: image, PostgresMajorVersion: new(int32(17))}}
			r := &ClusterReconciler{}
			if refused {
				Expect(r.checkImageMajor(c, effectiveImage(c), "", false, true)).To(HaveOccurred())
			} else {
				Expect(r.checkImageMajor(c, effectiveImage(c), "", false, true)).To(Succeed())
			}
		},
		Entry("official", "postgres:18", true),
		Entry("official, matching", "postgres:17-trixie", false),
		Entry("docker.io library", "docker.io/library/postgres:18.1", true),
		Entry("registry with a port", "registry.local:5000/postgres:16", true),
		Entry("pgop image", "ghcr.io/ruckc/pgop-postgres:18-2.60.1", true),
		Entry("timescale", "timescale/timescaledb:2.17.2-pg17", false),
		Entry("timescale, another version", "timescale/timescaledb:2.17.2-pg18", true),
		Entry("citus", "citusdata/citus:13.0.3-pg17", false),
		Entry("pgvector", "pgvector/pgvector:pg17-trixie", false),
		Entry("pgvector, another version", "pgvector/pgvector:pg18-trixie", true),
		Entry("postgis", "postgis/postgis:16-3.4", true),
		Entry("digest only", "postgres@sha256:abc", false),
		Entry("a tag without a version", "registry.example/team/db:stable", false),
	)

	// The API server's Pod Security admission judges the generated pods.
	Context("in a namespace that enforces the restricted Pod Security Standard", func() {
		admitted := func(image string, legacy bool, podSecurity *postgresv1alpha1.PodSecuritySpec) error {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "restricted-", Labels: map[string]string{
				"pod-security.kubernetes.io/enforce":         "restricted",
				"pod-security.kubernetes.io/enforce-version": "latest",
			}}}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())
			name := "db"
			if legacy {
				Expect(k8sClient.Create(ctx, &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{Name: dbVolume, Namespace: ns.Name},
					Spec: corev1.PersistentVolumeClaimSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
						},
					},
				})).To(Succeed())
			}
			cluster := &postgresv1alpha1.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
				Spec:       postgresv1alpha1.ClusterSpec{Image: image, Replicas: 2, PodSecurity: podSecurity},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			r := &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
			Expect(err).NotTo(HaveOccurred())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
			// The pod the StatefulSet controller would create.
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: ns.Name, Labels: sts.Spec.Template.Labels},
				Spec:       *sts.Spec.Template.Spec.DeepCopy(),
			}
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: dataVolumeName, VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: dbVolume},
			}})
			return k8sClient.Create(ctx, pod, client.DryRunAll)
		}

		for _, image := range []string{pg16Image, pg17Image, DefaultPostgresImage} {
			It("admits the pods of a new "+image+" Cluster", func() {
				Expect(admitted(image, false, nil)).To(Succeed())
			})
		}
		It("admits the pods of a new Cluster with another UID", func() {
			Expect(admitted(pg17Image, false, &postgresv1alpha1.PodSecuritySpec{RunAsUser: 70, RunAsGroup: 70})).To(Succeed())
		})
		It("admits the pods of a PG18 Cluster on a retained volume", func() {
			Expect(admitted(DefaultPostgresImage, true, nil)).To(Succeed())
		})
		It("refuses the pods of a PG17 Cluster with its data at the volume's root, as the condition says", func() {
			err := admitted(pg17Image, true, nil)
			Expect(err).To(MatchError(ContainSubstring("violates PodSecurity \"restricted:latest\"")))
			Expect(err).To(MatchError(ContainSubstring("volume-permissions")))
		})
	})

	It("reports the volume fix only for layouts mounted at PGDATA", func() {
		Expect(layoutForMajor(16).NeedsVolumeFix()).To(BeTrue())
		Expect(layoutForMajor(17).NeedsVolumeFix()).To(BeTrue())
		Expect(layoutForMajor(18).NeedsVolumeFix()).To(BeFalse())
	})
})
