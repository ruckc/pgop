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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

var _ = Describe("PostgreSQL major version of the image", func() {
	const ns = metav1.NamespaceDefault
	const pgvector18, pgvector19 = "pgvector/pgvector:pg18-trixie", "pgvector/pgvector:pg19-trixie"
	DescribeTable("reads it from the image tag",
		func(image string, want int) {
			Expect(imageTagMajor(image)).To(Equal(want))
		},
		Entry("official", "postgres:18", 18),
		Entry("official with a variant", "postgres:17.6-trixie", 17),
		Entry("registry with a port", "registry.local:5000/postgres:16", 16),
		Entry("tag and digest", "postgres:18@sha256:abc", 18),
		Entry("digest only", "postgres@sha256:abc", 0),
		Entry("no tag", "postgres", 0),
		Entry("latest", "postgres:latest", 0),
		Entry("bitnami", "bitnami/postgresql:16.4.0-debian-12", 16),
		Entry("postgis", "postgis/postgis:17-3.5-alpine", 17),
		Entry("pgop image", "ghcr.io/ruckc/pgop-postgres:18-2.60.1", 18),
		Entry("pgvector", "pgvector/pgvector:pg19-trixie", 19),
		Entry("pgvector with its version", "pgvector/pgvector:0.8.1-pg18-bookworm", 18),
		Entry("timescale", "timescale/timescaledb:2.17.2-pg17", 17),
		Entry("timescale-ha", "timescale/timescaledb-ha:pg16", 16),
		Entry("upper case", "example/db:PG18", 18),
		Entry("other images' leading digits", "citusdata/citus:13.0.3", 0),
		Entry("custom tag", "registry.example/team/db:2024.10", 0),
		Entry("pg without digits", "registry.example/team/db:pgvector", 0),
	)

	DescribeTable("checks it against the data directory's version",
		func(image string, setMajor bool, running string, newData bool, reason string, refused bool) {
			c := &postgresv1alpha1.Cluster{Spec: postgresv1alpha1.ClusterSpec{Image: image}}
			if setMajor {
				c.Spec.PostgresMajorVersion = new(int32(18))
			}
			err := (&ClusterReconciler{}).checkImageMajor(c, running, newData)
			if refused {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			cond := meta.FindStatusCondition(c.Status.Conditions, ConditionTypeImageMatchesMajorVersion)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(reason))
			if reason == ReasonImageVersionMatches {
				Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			} else {
				Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			}
		},
		Entry("matching, new", pgvector18, true, "", true, ReasonImageVersionMatches, false),
		Entry("matching, running", pgvector18, true, pgvector18, false,
			ReasonImageVersionMatches, false),
		Entry("another version, new", pgvector19, true, "", true, ReasonImageVersionMismatch, true),
		Entry("changed to another version", pgvector19, true, pgvector18, false,
			ReasonImageVersionMismatch, true),
		Entry("changed from pgop's image to another version", pgvector19, true,
			"ghcr.io/ruckc/pgop-postgres:18-2.60.1", false, ReasonImageVersionMismatch, true),
		Entry("changed from a tag without a version", pgvector19, true, "registry.example/db@sha256:abc", false,
			ReasonImageVersionMismatch, true),
		Entry("another version that already runs", pgvector19, true, "pgvector/pgvector:pg19-bookworm", false,
			ReasonImageVersionMismatch, false),
		Entry("another version on a volume that already ran", pgvector19, true, "", false,
			ReasonImageVersionMismatch, false),
		Entry("a tag without a version, new", "registry.example/team/db:stable", true, "", true, ReasonImageVersionUnknown, false),
		Entry("a tag without a version, running", "registry.example/team/db@sha256:abc", true, "registry.example/team/db:stable", false,
			ReasonImageVersionUnknown, false),
		Entry("no postgresMajorVersion, another version in a pgNN part, new", "timescale/timescaledb:18.2-pg19", false, "", true,
			ReasonImageVersionMismatch, true),
	)

	Context("on Clusters", func() {
		var r *ClusterReconciler

		BeforeEach(func() {
			r = &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		})

		newCluster := func(image string) *postgresv1alpha1.Cluster {
			cluster := &postgresv1alpha1.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("test-imgmajor-%d", time.Now().UnixNano()), Namespace: ns},
				Spec:       postgresv1alpha1.ClusterSpec{Image: image, PostgresMajorVersion: new(int32(18))},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			DeferCleanup(func() {
				cluster.Finalizers = nil
				_ = k8sClient.Update(ctx, cluster)
				_ = k8sClient.Delete(ctx, cluster)
			})
			return cluster
		}
		reconcileCluster := func(cluster *postgresv1alpha1.Cluster) error {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
			return err
		}
		condition := func(cluster *postgresv1alpha1.Cluster) *metav1.Condition {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
			return meta.FindStatusCondition(cluster.Status.Conditions, ConditionTypeImageMatchesMajorVersion)
		}
		setImage := func(cluster *postgresv1alpha1.Cluster, image string) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
			cluster.Spec.Image = image
			Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		}

		It("does not create the StatefulSet of a new Cluster whose image is another major version", func() {
			cluster := newCluster(pgvector19)
			Expect(reconcileCluster(cluster)).To(MatchError(ContainSubstring("is PostgreSQL 19, but spec.postgresMajorVersion is 18")))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), &appsv1.StatefulSet{})).NotTo(Succeed())
			cond := condition(cluster)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(ReasonImageVersionMismatch))
			Expect(meta.IsStatusConditionFalse(cluster.Status.Conditions, ConditionTypeAvailable)).To(BeTrue())
		})

		It("leaves the StatefulSet unchanged when only the image changes to another major version", func() {
			cluster := newCluster(pgvector18)
			Expect(reconcileCluster(cluster)).To(Succeed())
			Expect(condition(cluster).Reason).To(Equal(ReasonImageVersionMatches))
			before := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), before)).To(Succeed())

			setImage(cluster, pgvector19)
			Expect(reconcileCluster(cluster)).To(MatchError(ContainSubstring("pgop does not upgrade major versions")))
			after := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), after)).To(Succeed())
			Expect(after.Generation).To(Equal(before.Generation))
			Expect(runningImage(after)).To(Equal(pgvector18))
			Expect(condition(cluster).Reason).To(Equal(ReasonImageVersionMismatch))

			// Set back: the Cluster carries on.
			setImage(cluster, pgvector18)
			Expect(reconcileCluster(cluster)).To(Succeed())
			Expect(condition(cluster).Reason).To(Equal(ReasonImageVersionMatches))
		})

		It("runs a Cluster whose image tag names no version, with a warning", func() {
			cluster := newCluster("registry.example/team/db:stable")
			Expect(reconcileCluster(cluster)).To(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), &appsv1.StatefulSet{})).To(Succeed())
			cond := condition(cluster)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(ReasonImageVersionUnknown))
			Expect(cond.Message).To(ContainSubstring("cannot read a PostgreSQL version"))
		})

		It("only reports a mismatch that already runs, without touching the StatefulSet", func() {
			cluster := newCluster(pgvector18)
			Expect(reconcileCluster(cluster)).To(Succeed())
			// The image was changed before pgop checked it.
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
			// (pgop v1.8.0 put it on the PostgreSQL and init containers).
			sts.Spec.Template.Spec.Containers[0].Image = pgvector19
			for i := range sts.Spec.Template.Spec.InitContainers {
				sts.Spec.Template.Spec.InitContainers[i].Image = pgvector19
			}
			Expect(k8sClient.Update(ctx, sts)).To(Succeed())
			setImage(cluster, pgvector19)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
			generation := sts.Generation

			Expect(reconcileCluster(cluster)).To(Succeed())
			Expect(condition(cluster).Reason).To(Equal(ReasonImageVersionMismatch))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
			Expect(sts.Generation).To(Equal(generation))
		})
	})
})
