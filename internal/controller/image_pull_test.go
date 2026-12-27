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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

const enzarbImage = "enzarb.io/eucyb/eucyb-postgres:18.1-trixie"

var enzarbPullSecrets = []corev1.LocalObjectReference{{Name: "enzarb-registry"}}

var _ = Describe("Image pull settings", func() {
	DescribeTable("the API server's default pull policy",
		func(image string, want corev1.PullPolicy) {
			Expect(defaultPullPolicy(image)).To(Equal(want))
		},
		Entry("a tag", "postgres:18", corev1.PullIfNotPresent),
		Entry("no tag", "postgres", corev1.PullAlways),
		Entry("latest", "postgres:latest", corev1.PullAlways),
		Entry("latest and a digest", "postgres:latest@sha256:abc", corev1.PullAlways),
		Entry("a digest only", "postgres@sha256:abc", corev1.PullIfNotPresent),
		Entry("a tag and a digest", "postgres:18@sha256:abc", corev1.PullIfNotPresent),
		Entry("a registry port, no tag", "registry.example:5000/db", corev1.PullAlways),
		Entry("a registry port and a tag", "registry.example:5000/db:18", corev1.PullIfNotPresent),
	)

	It("sets the pull secrets on the pod, and the policy only on the containers of the Cluster's image", func() {
		cluster := &postgresv1alpha1.Cluster{Spec: postgresv1alpha1.ClusterSpec{Image: enzarbImage,
			ImagePullPolicy: corev1.PullAlways, ImagePullSecrets: enzarbPullSecrets}}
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
	})

	It("leaves the pod spec alone when unset", func() {
		spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "pg", Image: DefaultPostgresImage}}}
		applyImagePull(&postgresv1alpha1.Cluster{}, spec, DefaultPostgresImage)
		Expect(spec).To(Equal(&corev1.PodSpec{Containers: []corev1.Container{{Name: "pg", Image: DefaultPostgresImage}}}))
	})

	It("refuses a pull policy Kubernetes does not know", func(ctx SpecContext) {
		cluster := &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pull-bad-%d", time.Now().UnixNano()), Namespace: metav1.NamespaceDefault},
			Spec:       postgresv1alpha1.ClusterSpec{ImagePullPolicy: "Sometimes"},
		}
		Expect(k8sClient.Create(ctx, cluster)).NotTo(Succeed())
	})

	It("applies them to the StatefulSet, and resets them when they are removed", func(ctx SpecContext) {
		name := fmt.Sprintf("pull-%d", time.Now().UnixNano())
		cluster := &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceDefault},
			Spec: postgresv1alpha1.ClusterSpec{Image: enzarbImage, PostgresMajorVersion: new(int32(18)),
				ImagePullPolicy: corev1.PullAlways, ImagePullSecrets: enzarbPullSecrets},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceDefault}}
		DeferCleanup(func(ctx SpecContext) {
			_ = k8sClient.Delete(ctx, sts)
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-credentials", Namespace: metav1.NamespaceDefault}})
			cluster.Finalizers = nil
			_ = k8sClient.Update(ctx, cluster)
			_ = k8sClient.Delete(ctx, cluster)
		})
		r := &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		reconcileTwice := func() {
			GinkgoHelper()
			for range 2 {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(Succeed())
		}
		// expectPolicy checks every container and init container of the
		// Cluster's image, and that there is at least the postgresql one and
		// the data-layout-check init container.
		expectPolicy := func(want corev1.PullPolicy) {
			GinkgoHelper()
			spec := sts.Spec.Template.Spec
			seen := map[string]bool{}
			for _, c := range append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...) {
				if c.Image == enzarbImage {
					Expect(c.ImagePullPolicy).To(Equal(want), c.Name)
					seen[c.Name] = true
				}
			}
			Expect(seen).To(HaveKey(AppNamePostgresql))
			Expect(seen).To(HaveKey(dataLayoutCheckContainerName))
		}

		reconcileTwice()
		Expect(sts.Spec.Template.Spec.ImagePullSecrets).To(Equal(enzarbPullSecrets))
		expectPolicy(corev1.PullAlways)
		generation := sts.Generation

		By("reconciling again without a change")
		reconcileTwice()
		Expect(sts.Generation).To(Equal(generation))

		By("removing both settings")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		cluster.Spec.ImagePullPolicy, cluster.Spec.ImagePullSecrets = "", nil
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		reconcileTwice()
		Expect(sts.Spec.Template.Spec.ImagePullSecrets).To(BeEmpty())
		expectPolicy(corev1.PullIfNotPresent)
		generation = sts.Generation

		By("setting them on the existing StatefulSet")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		cluster.Spec.ImagePullPolicy, cluster.Spec.ImagePullSecrets = corev1.PullAlways, enzarbPullSecrets
		Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		reconcileTwice()
		Expect(sts.Generation).To(Equal(generation+1), "one template change")
		Expect(sts.Spec.Template.Spec.ImagePullSecrets).To(Equal(enzarbPullSecrets))
		expectPolicy(corev1.PullAlways)
	})
})
