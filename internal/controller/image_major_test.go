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
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

var _ = Describe("PostgreSQL major version of the image", func() {
	const ns = metav1.NamespaceDefault
	const pgvector18, pgvector19 = "pgvector/pgvector:pg18-trixie", "pgvector/pgvector:pg19-trixie"
	const pgopImage18 = "ghcr.io/ruckc/pgop-postgres:18-2.60.1"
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
		Entry("pgop image", pgopImage18, 18),
		Entry("pgvector", "pgvector/pgvector:pg19-trixie", 19),
		Entry("pgvector with its version", "pgvector/pgvector:0.8.1-pg18-bookworm", 18),
		Entry("timescale", "timescale/timescaledb:2.17.2-pg17", 17),
		Entry("timescale-ha", "timescale/timescaledb-ha:pg16", 16),
		Entry("upper case", "example/db:PG18", 18),
		Entry("other images' leading digits", "citusdata/citus:13.0.3", 0),
		Entry("custom tag", "registry.example/team/db:2024.10", 0),
		Entry("pg without digits", "registry.example/team/db:pgvector", 0),
		Entry("pg and a dash", "registry.example/team/db:pg-18", 0),
		Entry("pg and a year", "registry.example/team/db:pg2024", 0),
		Entry("pg and a build number", "registry.example/team/db:pg1-build", 0),
		Entry("a pgNN part beats the leading digits", "postgres:16-pg17", 17),
	)

	DescribeTable("checks it against the version of the data",
		func(spec string, pinned bool, pod, running string, newData bool, status metav1.ConditionStatus, reason string, refused bool) {
			c := &postgresv1alpha1.Cluster{Spec: postgresv1alpha1.ClusterSpec{Image: spec}}
			if pinned {
				c.Spec.PostgresMajorVersion = new(int32(18))
			}
			if pod == "" {
				pod = spec
			}
			err := (&ClusterReconciler{}).checkImageMajor(c, pod, running, running != "", newData)
			if refused {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			cond := meta.FindStatusCondition(c.Status.Conditions, ConditionTypeImageMatchesMajorVersion)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(reason))
			Expect(cond.Status).To(Equal(status))
		},
		Entry("matching, new", pgvector18, true, "", "", true, metav1.ConditionTrue, ReasonImageVersionMatches, false),
		Entry("matching, running", pgvector18, true, "", pgvector18, false, metav1.ConditionTrue, ReasonImageVersionMatches, false),
		Entry("another version, new", pgvector19, true, "", "", true, metav1.ConditionFalse, ReasonImageVersionMismatch, true),
		Entry("changed to another version", pgvector19, true, "", pgvector18, false,
			metav1.ConditionFalse, ReasonImageChangeRefused, true),
		Entry("changed from pgop's image to another version", pgvector19, true, "", pgopImage18, false,
			metav1.ConditionFalse, ReasonImageChangeRefused, true),
		Entry("changed from a tag without a version", pgvector19, true, "", "registry.example/db@sha256:abc", false,
			metav1.ConditionFalse, ReasonImageChangeRefused, true),
		Entry("changed without postgresMajorVersion, 16 to 17", "postgres:17", false, "", "postgres:16", false,
			metav1.ConditionFalse, ReasonImageChangeRefused, true),
		Entry("changed without postgresMajorVersion, same version", "postgres:17-trixie", false, "", "postgres:17", false,
			metav1.ConditionTrue, ReasonImageVersionMatches, false),
		Entry("physical backups run pgop's image of the data's version", "postgres:19", true, pgopImage18, pgopImage18, false,
			metav1.ConditionTrue, ReasonImageVersionMatches, false),
		Entry("physical backups swap pgop's image in", DefaultPostgresImage, true, pgopImage18, DefaultPostgresImage, false,
			metav1.ConditionTrue, ReasonImageVersionMatches, false),
		Entry("another version that already runs", pgvector19, true, "", pgvector19, false,
			metav1.ConditionFalse, ReasonImageVersionMismatch, false),
		Entry("changed to another variant of the version that runs", pgvector19, true, "", "pgvector/pgvector:pg19-bookworm", false,
			metav1.ConditionFalse, ReasonImageVersionMismatch, false),
		Entry("another version on a volume that already ran", pgvector19, true, "", "", false,
			metav1.ConditionFalse, ReasonImageVersionMismatch, false),
		Entry("a tag without a version, new", "registry.example/team/db:stable", true, "", "", true,
			metav1.ConditionUnknown, ReasonImageVersionUnknown, false),
		Entry("changed to a digest", "registry.example/team/db@sha256:abc", true, "", pgvector18, false,
			metav1.ConditionUnknown, ReasonImageVersionUnknown, false),
		Entry("changed from a digest to a tag of the same version", DefaultPostgresImage, true, "", "postgres@sha256:abc", false,
			metav1.ConditionTrue, ReasonImageVersionMatches, false),
		Entry("timescale without postgresMajorVersion, running", "timescale/timescaledb:2.17.2-pg17", false, "",
			"timescale/timescaledb:2.17.2-pg17", false, metav1.ConditionTrue, ReasonImageVersionMatches, false),
		Entry("timescale without postgresMajorVersion, upgraded", "timescale/timescaledb:2.18.0-pg17", false, "",
			"timescale/timescaledb:2.17.2-pg17", false, metav1.ConditionTrue, ReasonImageVersionMatches, false),
		Entry("timescale without postgresMajorVersion, new", "timescale/timescaledb:18.2-pg19", false, "", "", true,
			metav1.ConditionFalse, ReasonImageVersionMismatch, true),
	)

	DescribeTable("does not take the version of the data from a template that has not served",
		func(spec string, pinned bool, running string, reason string, refused bool) {
			c := &postgresv1alpha1.Cluster{Spec: postgresv1alpha1.ClusterSpec{Image: spec}}
			if pinned {
				c.Spec.PostgresMajorVersion = new(int32(18))
			}
			err := (&ClusterReconciler{}).checkImageMajor(c, spec, running, false, false)
			if refused {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(meta.FindStatusCondition(c.Status.Conditions, ConditionTypeImageMatchesMajorVersion).Reason).To(Equal(reason))
		},
		Entry("set back while pg19 crash-loops on 18 data", pgvector18, true, pgvector19, ReasonImageVersionMatches, false),
		Entry("set back while postgres:17 crash-loops on 16 data", "postgres:16", false, "postgres:17", ReasonImageVersionMatches, false),
		Entry("changed to a third version", "pgvector/pgvector:pg20-trixie", true, pgvector19, ReasonImageChangeRefused, true),
	)

	Context("on Clusters", func() {
		var r *ClusterReconciler

		BeforeEach(func() {
			r = &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		})

		newUnpinnedCluster := func(image string) *postgresv1alpha1.Cluster {
			cluster := &postgresv1alpha1.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("test-imgmajor-%d", time.Now().UnixNano()), Namespace: ns},
				Spec:       postgresv1alpha1.ClusterSpec{Image: image},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			DeferCleanup(func() {
				cluster.Finalizers = nil
				_ = k8sClient.Update(ctx, cluster)
				_ = k8sClient.Delete(ctx, cluster)
			})
			return cluster
		}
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
		// markServed records that the StatefulSet's template runs on every
		// pod and is ready (no StatefulSet controller runs in envtest).
		markServed := func(cluster *postgresv1alpha1.Cluster) {
			GinkgoHelper()
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
			sts.Status.Replicas, sts.Status.ReadyReplicas = 1, 1
			sts.Status.CurrentRevision, sts.Status.UpdateRevision = "r1", "r1"
			Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
		}
		setImage := func(cluster *postgresv1alpha1.Cluster, image string) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
			cluster.Spec.Image = image
			Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
		}

		It("does not create the StatefulSet of a new Cluster whose image is another major version", func() {
			cluster := newCluster(pgvector19)
			Expect(reconcileCluster(cluster)).To(MatchError(ContainSubstring("is PostgreSQL 19, but the data directory would be laid out for PostgreSQL 18 (spec.postgresMajorVersion is 18)")))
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
			Expect(condition(cluster).Reason).To(Equal(ReasonImageChangeRefused))

			// Set back: the Cluster carries on.
			setImage(cluster, pgvector18)
			Expect(reconcileCluster(cluster)).To(Succeed())
			Expect(condition(cluster).Reason).To(Equal(ReasonImageVersionMatches))
		})

		It("refuses postgres:16 to postgres:17 without postgresMajorVersion (the data directory stays)", func() {
			cluster := newUnpinnedCluster("postgres:16")
			Expect(reconcileCluster(cluster)).To(Succeed())
			markServed(cluster)
			setImage(cluster, "postgres:17")
			Expect(reconcileCluster(cluster)).To(MatchError(ContainSubstring("the StatefulSet runs postgres:16")))
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
			Expect(runningImage(sts)).To(Equal("postgres:16"))
			Expect(condition(cluster).Reason).To(Equal(ReasonImageChangeRefused))
		})

		It("reports a refused data directory move in the condition too", func() {
			cluster := newUnpinnedCluster("postgres:16")
			Expect(reconcileCluster(cluster)).To(Succeed())
			markServed(cluster)
			setImage(cluster, DefaultPostgresImage)
			Expect(reconcileCluster(cluster)).To(MatchError(ContainSubstring("would move it")))
			Expect(condition(cluster).Reason).To(Equal(ReasonImageChangeRefused))
		})

		It("still stops a refused Cluster for a physical Restore", func() {
			cluster := newCluster(pgvector18)
			Expect(reconcileCluster(cluster)).To(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
			cluster.Spec.Image = pgvector19
			cluster.Annotations = map[string]string{AnnotationRestoreInProgress: "restore-1"}
			Expect(k8sClient.Update(ctx, cluster)).To(Succeed())
			Expect(reconcileCluster(cluster)).To(HaveOccurred())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
			Expect(*sts.Spec.Replicas).To(BeZero())
			Expect(runningImage(sts)).To(Equal(pgvector18))
		})

		It("emits one Warning event while the condition stays the same", func() {
			recorder := events.NewFakeRecorder(10)
			r.Recorder = recorder
			cluster := newCluster("registry.example/team/db:stable")
			Expect(reconcileCluster(cluster)).To(Succeed())
			Expect(reconcileCluster(cluster)).To(Succeed())
			Expect(recorder.Events).To(HaveLen(1))
			Expect(<-recorder.Events).To(ContainSubstring(ReasonImageVersionUnknown))
		})

		It("runs a Cluster whose image tag names no version, with a warning", func() {
			cluster := newCluster("registry.example/team/db:stable")
			Expect(reconcileCluster(cluster)).To(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), &appsv1.StatefulSet{})).To(Succeed())
			cond := condition(cluster)
			Expect(cond.Status).To(Equal(metav1.ConditionUnknown))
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

			// Its pods crash-loop (the template never served): setting
			// spec.image back is applied.
			setImage(cluster, pgvector18)
			Expect(reconcileCluster(cluster)).To(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), sts)).To(Succeed())
			Expect(runningImage(sts)).To(Equal(pgvector18))
			Expect(condition(cluster).Reason).To(Equal(ReasonImageVersionMatches))
		})
	})
})
