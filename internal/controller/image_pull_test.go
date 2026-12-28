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
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

const enzarbImage = "enzarb.io/eucyb/eucyb-postgres:18.1-trixie"

// enzarbSpecSecrets in a Cluster's spec give enzarbPullSecrets on its pods.
var (
	enzarbSpecSecrets = []postgresv1alpha1.ImagePullSecret{{Name: "enzarb-registry"}}
	enzarbPullSecrets = []corev1.LocalObjectReference{{Name: "enzarb-registry"}}
)

var _ = Describe("Image pull settings", func() {
	digest := "@sha256:" + strings.Repeat("0", 64)

	DescribeTable("the API server's default pull policy",
		func(image string, want corev1.PullPolicy) {
			Expect(defaultPullPolicy(image)).To(Equal(want))
		},
		Entry("a tag", "postgres:18", corev1.PullIfNotPresent),
		Entry("no tag", "postgres", corev1.PullAlways),
		Entry("latest", "postgres:latest", corev1.PullAlways),
		Entry("latest and a digest", "postgres:latest"+digest, corev1.PullAlways),
		Entry("a digest only", "postgres"+digest, corev1.PullIfNotPresent),
		Entry("a tag and a digest", "postgres:18"+digest, corev1.PullIfNotPresent),
		Entry("a registry port, no tag", "registry.example:5000/db", corev1.PullAlways),
		Entry("a registry port and a tag", "registry.example:5000/db:18", corev1.PullIfNotPresent),
		Entry("an upper-case tag LATEST", "postgres:LATEST", corev1.PullIfNotPresent),
		Entry("an upper-case repository (cannot be parsed)", "Registry.example/Team/db", corev1.PullIfNotPresent),
		Entry("an upper-case registry host", "Registry.example/team/db", corev1.PullAlways),
		Entry("an upper-case first path component (not a host)", "Team/db", corev1.PullIfNotPresent),
	)

	It("sets the pull secrets on the pod, and the policy on the containers of the given images", func() {
		cluster := &postgresv1alpha1.Cluster{Spec: postgresv1alpha1.ClusterSpec{Image: enzarbImage,
			ImagePullPolicy: corev1.PullAlways, ImagePullSecrets: enzarbSpecSecrets}}
		spec := &corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "check", Image: enzarbImage}, {Name: "s3", Image: awsCLIImage}},
			Containers:     []corev1.Container{{Name: "pg", Image: enzarbImage}},
		}
		applyImagePull(cluster, spec, effectiveImage(cluster))
		Expect(spec.ImagePullSecrets).To(Equal(enzarbPullSecrets))
		Expect(spec.InitContainers[0].ImagePullPolicy).To(Equal(corev1.PullAlways))
		Expect(spec.InitContainers[1].ImagePullPolicy).To(BeEmpty())
		Expect(spec.Containers[0].ImagePullPolicy).To(Equal(corev1.PullAlways))
		spec.ImagePullSecrets[0].Name = "changed"
		Expect(cluster.Spec.ImagePullSecrets[0].Name).To(Equal("enzarb-registry"), "the Cluster's list is not shared")

		By("without images, on every container")
		spec = &corev1.PodSpec{Containers: []corev1.Container{{Name: "pg", Image: PgopPostgresImage(18)}}}
		applyImagePull(cluster, spec)
		Expect(spec.Containers[0].ImagePullPolicy).To(Equal(corev1.PullAlways))
	})

	It("leaves the pod spec alone when unset", func() {
		spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "pg", Image: DefaultPostgresImage}}}
		applyImagePull(&postgresv1alpha1.Cluster{}, spec, DefaultPostgresImage)
		Expect(spec).To(Equal(&corev1.PodSpec{Containers: []corev1.Container{{Name: "pg", Image: DefaultPostgresImage}}}))
	})

	DescribeTable("refuses invalid settings",
		func(ctx SpecContext, spec postgresv1alpha1.ClusterSpec, message string) {
			cluster := &postgresv1alpha1.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pull-bad-%d", time.Now().UnixNano()), Namespace: metav1.NamespaceDefault},
				Spec:       spec,
			}
			err := k8sClient.Create(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(message))
		},
		Entry("an unknown policy", postgresv1alpha1.ClusterSpec{ImagePullPolicy: "Sometimes"}, "Unsupported value"),
		Entry("a pull secret without a name",
			postgresv1alpha1.ClusterSpec{ImagePullSecrets: []postgresv1alpha1.ImagePullSecret{{}}}, "at least 1 chars long"),
		Entry("the same pull secret twice",
			postgresv1alpha1.ClusterSpec{ImagePullSecrets: append(enzarbSpecSecrets, enzarbSpecSecrets...)}, "must be unique"),
	)

	Context("on the StatefulSet", func() {
		var (
			cluster *postgresv1alpha1.Cluster
			sts     *appsv1.StatefulSet
			r       *ClusterReconciler
		)
		create := func(ctx SpecContext, spec postgresv1alpha1.ClusterSpec) {
			name := fmt.Sprintf("pull-%d", time.Now().UnixNano())
			cluster = &postgresv1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceDefault}, Spec: spec}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			sts = &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceDefault}}
			DeferCleanup(func(ctx SpecContext) {
				_ = k8sClient.Delete(ctx, sts)
				_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-credentials", Namespace: metav1.NamespaceDefault}})
				cluster.Finalizers = nil
				_ = k8sClient.Update(ctx, cluster)
				_ = k8sClient.Delete(ctx, cluster)
			})
			r = &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		}
		reconcileTwice := func(ctx SpecContext) {
			GinkgoHelper()
			for range 2 {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(Succeed())
		}
		updateCluster := func(ctx SpecContext, policy corev1.PullPolicy, secrets []postgresv1alpha1.ImagePullSecret) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
			cluster.Spec.ImagePullPolicy, cluster.Spec.ImagePullSecrets = policy, secrets
			Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		}
		// expectPolicy checks every container and init container, and that
		// there are the postgresql one and the data-layout-check one.
		expectPolicy := func(want corev1.PullPolicy) {
			GinkgoHelper()
			spec := sts.Spec.Template.Spec
			seen := map[string]bool{}
			for _, c := range append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...) {
				Expect(c.ImagePullPolicy).To(Equal(want), c.Name)
				seen[c.Name] = true
			}
			Expect(seen).To(HaveKey(AppNamePostgresql))
			Expect(seen).To(HaveKey(dataLayoutCheckContainerName))
		}

		It("applies them, and resets them when they are removed", func(ctx SpecContext) {
			create(ctx, postgresv1alpha1.ClusterSpec{Image: enzarbImage, PostgresMajorVersion: new(int32(18)),
				ImagePullPolicy: corev1.PullAlways, ImagePullSecrets: enzarbSpecSecrets})
			reconcileTwice(ctx)
			Expect(sts.Spec.Template.Spec.ImagePullSecrets).To(Equal(enzarbPullSecrets))
			Expect(sts.Annotations).To(HaveKeyWithValue(AnnotationImagePullPolicy, "Always"))
			Expect(sts.Annotations).To(HaveKey(AnnotationImagePullSecrets))
			expectPolicy(corev1.PullAlways)
			generation := sts.Generation

			By("reconciling again without a change")
			reconcileTwice(ctx)
			Expect(sts.Generation).To(Equal(generation))

			By("removing both settings")
			updateCluster(ctx, "", nil)
			reconcileTwice(ctx)
			Expect(sts.Spec.Template.Spec.ImagePullSecrets).To(BeEmpty())
			Expect(sts.Annotations).NotTo(HaveKey(AnnotationImagePullPolicy))
			Expect(sts.Annotations).NotTo(HaveKey(AnnotationImagePullSecrets))
			expectPolicy(corev1.PullIfNotPresent)
			generation = sts.Generation

			By("setting them on the existing StatefulSet")
			updateCluster(ctx, corev1.PullAlways, enzarbSpecSecrets)
			reconcileTwice(ctx)
			Expect(sts.Generation).To(Equal(generation+1), "one template change")
			Expect(sts.Spec.Template.Spec.ImagePullSecrets).To(Equal(enzarbPullSecrets))
			expectPolicy(corev1.PullAlways)
		})

		It("leaves a pull policy pgop did not set alone while the field is unset", func(ctx SpecContext) {
			create(ctx, postgresv1alpha1.ClusterSpec{Image: DefaultPostgresImage})
			reconcileTwice(ctx)
			expectPolicy(corev1.PullIfNotPresent)
			// As if set by kubectl edit or a policy engine, or defaulted for
			// an earlier "latest" image.
			for i := range sts.Spec.Template.Spec.Containers {
				sts.Spec.Template.Spec.Containers[i].ImagePullPolicy = corev1.PullAlways
			}
			Expect(k8sClient.Update(ctx, sts)).To(Succeed())
			generation := sts.Generation

			reconcileTwice(ctx)
			Expect(sts.Generation).To(Equal(generation))
			Expect(sts.Spec.Template.Spec.Containers[0].ImagePullPolicy).To(Equal(corev1.PullAlways))
		})

		It("leaves pull secrets pgop did not set alone while the field is unset", func(ctx SpecContext) {
			create(ctx, postgresv1alpha1.ClusterSpec{Image: DefaultPostgresImage})
			reconcileTwice(ctx)
			foreign := []corev1.LocalObjectReference{{Name: "added-by-someone-else"}}
			sts.Spec.Template.Spec.ImagePullSecrets = foreign
			Expect(k8sClient.Update(ctx, sts)).To(Succeed())
			generation := sts.Generation

			reconcileTwice(ctx)
			Expect(sts.Generation).To(Equal(generation))
			Expect(sts.Spec.Template.Spec.ImagePullSecrets).To(Equal(foreign))

			By("replacing them once the field is set")
			updateCluster(ctx, "", enzarbSpecSecrets)
			reconcileTwice(ctx)
			Expect(sts.Spec.Template.Spec.ImagePullSecrets).To(Equal(enzarbPullSecrets))
		})

		It("applies the policy to pgop's image and the pgBackRest sidecar while a physical Backup names the Cluster", func(ctx SpecContext) {
			create(ctx, postgresv1alpha1.ClusterSpec{Image: DefaultPostgresImage,
				ImagePullPolicy: corev1.PullAlways, ImagePullSecrets: enzarbSpecSecrets})
			backup := &postgresv1alpha1.Backup{
				ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + "-backup", Namespace: metav1.NamespaceDefault},
				Spec:       physicalBackupSpec(cluster.Name),
			}
			Expect(k8sClient.Create(ctx, backup)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, backup) })
			reconcileTwice(ctx)
			containers := sts.Spec.Template.Spec.Containers
			Expect(containers).To(HaveLen(2))
			Expect(containers[0].Image).To(Equal(PgopPostgresImage(18)))
			Expect(containers[1].Name).To(Equal(pgbackrestContainerName))
			expectPolicy(corev1.PullAlways)

			By("and to the physical backup CronJob's pgBackRest container")
			br := &BackupReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := br.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(backup)})
			Expect(err).NotTo(HaveOccurred())
			cj := &batchv1.CronJob{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: backup.Name + "-full", Namespace: metav1.NamespaceDefault}, cj)).To(Succeed())
			pod := cj.Spec.JobTemplate.Spec.Template.Spec
			Expect(pod.ImagePullSecrets).To(Equal(enzarbPullSecrets))
			Expect(pod.Containers[0].ImagePullPolicy).To(Equal(corev1.PullAlways))
		})
	})
})
