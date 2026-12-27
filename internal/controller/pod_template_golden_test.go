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
	"encoding/json"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

// The pod templates pgop builds for typical Clusters, recorded in
// testdata/podtemplates. A change to a pod template restarts every Cluster it
// applies to when pgop is installed: when a change is intended, regenerate
// them with PGOP_UPDATE_GOLDEN=1 and say in docs/upgrading.md which Clusters
// restart. The physical-backup case names pgop's Postgres+pgBackRest image,
// whose tag carries the pgBackRest version: a pgBackRest update fails it on
// purpose, as it restarts those Clusters.
var _ = Describe("Pod templates of existing Clusters", Ordered, func() {
	const dir = "testdata/podtemplates"
	const namespace, cUTF8, pg18Trixie = metav1.NamespaceDefault, "C.UTF-8", "postgres:18-trixie"

	type goldenCase struct {
		name string
		spec postgresv1alpha1.ClusterSpec
		// volume: the data volume exists already (a Cluster whose
		// StatefulSet is recreated, or that ran before a check existed).
		volume bool
		// backup: a physical Backup names the Cluster (pgop's
		// Postgres+pgBackRest image and the sidecar).
		backup bool
	}
	builtin := &postgresv1alpha1.InitdbSpec{LocaleProvider: postgresv1alpha1.LocaleProviderBuiltin, Locale: cUTF8}
	cases := []goldenCase{
		{name: "default-image", spec: postgresv1alpha1.ClusterSpec{}},
		{name: "official-18", spec: postgresv1alpha1.ClusterSpec{Image: pg18Trixie, PostgresMajorVersion: new(int32(18))}},
		{name: "official-16", spec: postgresv1alpha1.ClusterSpec{Image: "postgres:16"}},
		{name: "official-16-volume-root", spec: postgresv1alpha1.ClusterSpec{Image: "postgres:16"}, volume: true},
		{name: "replicas", spec: postgresv1alpha1.ClusterSpec{Image: DefaultPostgresImage, Replicas: 2}},
		{name: "pgvector-18", spec: postgresv1alpha1.ClusterSpec{Image: "pgvector/pgvector:pg18-trixie",
			PostgresMajorVersion: new(int32(18)), Initdb: builtin}},
		{name: "digest", spec: postgresv1alpha1.ClusterSpec{
			Image:                "postgres@sha256:0000000000000000000000000000000000000000000000000000000000000000",
			PostgresMajorVersion: new(int32(18))}},
		{name: "custom-tag", spec: postgresv1alpha1.ClusterSpec{Image: "registry.example/team/db:stable",
			PostgresMajorVersion: new(int32(17))}},
		{name: "timescale-without-major", spec: postgresv1alpha1.ClusterSpec{Image: "timescale/timescaledb:2.17.2-pg17"},
			volume: true},
		{name: "pgvector-19-on-18", spec: postgresv1alpha1.ClusterSpec{Image: "pgvector/pgvector:pg19-trixie",
			PostgresMajorVersion: new(int32(18))}, volume: true},
		{name: "physical-backup", spec: postgresv1alpha1.ClusterSpec{Image: pg18Trixie}, backup: true},
		{name: "pod-security-and-parameters", spec: postgresv1alpha1.ClusterSpec{Image: "postgres:17",
			PodSecurity: &postgresv1alpha1.PodSecuritySpec{RunAsUser: 70, RunAsGroup: 70},
			Parameters:  map[string]string{"work_mem": "8MB", "max_connections": "200"}}},
		// Added after v1.9.2 with the fields it uses: pins their output.
		{name: "image-pull", spec: postgresv1alpha1.ClusterSpec{Image: enzarbImage, PostgresMajorVersion: new(int32(18)),
			ImagePullPolicy: corev1.PullAlways, ImagePullSecrets: enzarbPullSecrets}},
	}

	for _, tc := range cases {
		It("is unchanged for "+tc.name, func(ctx SpecContext) {
			name := "golden-" + tc.name
			if tc.volume {
				pvc := &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{Name: "data-" + name + "-0", Namespace: namespace},
					Spec: corev1.PersistentVolumeClaimSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
						},
					},
				}
				Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
				DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, pvc) })
			}
			cluster := &postgresv1alpha1.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Spec:       tc.spec,
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
			DeferCleanup(func(ctx SpecContext) {
				_ = k8sClient.Delete(ctx, sts)
				_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-credentials", Namespace: namespace}})
				cluster.Finalizers = nil
				_ = k8sClient.Update(ctx, cluster)
				_ = k8sClient.Delete(ctx, cluster)
			})

			if tc.backup {
				backup := &postgresv1alpha1.Backup{
					ObjectMeta: metav1.ObjectMeta{Name: name + "-backup", Namespace: namespace},
					Spec:       physicalBackupSpec(name),
				}
				Expect(k8sClient.Create(ctx, backup)).To(Succeed())
				DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, backup) })
			}
			r := &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			for range 2 {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(Succeed())
			Expect(sts.Generation).To(Equal(int64(1)), "a second reconcile changed the StatefulSet")
			got, err := json.MarshalIndent(sts.Spec.Template, "", "  ")
			Expect(err).NotTo(HaveOccurred())
			got = append(got, '\n')

			path := filepath.Join(dir, tc.name+".json")
			if os.Getenv("PGOP_UPDATE_GOLDEN") != "" {
				Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
				Expect(os.WriteFile(path, got, 0o644)).To(Succeed())
				return
			}
			want, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(got)).To(Equal(string(want)),
				"the pod template changed: installing pgop would restart such Clusters (see the comment above)")
		})
	}
})
