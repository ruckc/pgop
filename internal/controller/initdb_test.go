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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

var _ = Describe("initdbArgs", func() {
	spec := func(p postgresv1alpha1.LocaleProvider, locale, encoding string) *postgresv1alpha1.InitdbSpec {
		return &postgresv1alpha1.InitdbSpec{LocaleProvider: p, Locale: locale, Encoding: encoding}
	}

	DescribeTable("builds the initdb arguments",
		func(s *postgresv1alpha1.InitdbSpec, major int, expected string) {
			Expect(initdbArgs(s, major)).To(Equal(expected))
		},
		Entry("unset", nil, 18, ""),
		Entry("builtin C.UTF-8", spec(postgresv1alpha1.LocaleProviderBuiltin, "C.UTF-8", ""), 17,
			"--locale-provider=builtin --locale=C.UTF-8 --builtin-locale=C.UTF-8 --encoding=UTF8"),
		Entry("builtin C defaults to UTF8", spec(postgresv1alpha1.LocaleProviderBuiltin, "C", ""), 18,
			"--locale-provider=builtin --locale=C --builtin-locale=C --encoding=UTF8"),
		Entry("builtin C.UTF-8 with UNICODE", spec(postgresv1alpha1.LocaleProviderBuiltin, "C.UTF-8", "UNICODE"), 18,
			"--locale-provider=builtin --locale=C.UTF-8 --builtin-locale=C.UTF-8 --encoding=UNICODE"),
		Entry("builtin C with encoding", spec(postgresv1alpha1.LocaleProviderBuiltin, "C", "SQL_ASCII"), 18,
			"--locale-provider=builtin --locale=C --builtin-locale=C --encoding=SQL_ASCII"),
		Entry("builtin C.UTF-8 with UTF-8 spelled with a dash", spec(postgresv1alpha1.LocaleProviderBuiltin, "C.UTF-8", "utf-8"), 18,
			"--locale-provider=builtin --locale=C.UTF-8 --builtin-locale=C.UTF-8 --encoding=utf-8"),
		Entry("builtin PG_UNICODE_FAST on 18", spec(postgresv1alpha1.LocaleProviderBuiltin, "PG_UNICODE_FAST", "UTF8"), 18,
			"--locale-provider=builtin --locale=C.UTF-8 --builtin-locale=PG_UNICODE_FAST --encoding=UTF8"),
		Entry("icu", spec(postgresv1alpha1.LocaleProviderICU, "und-u-ks-level2", ""), 16,
			"--locale-provider=icu --icu-locale=und-u-ks-level2"),
		Entry("libc with locale", spec(postgresv1alpha1.LocaleProviderLibc, "en_US.UTF-8", ""), 15,
			"--locale-provider=libc --locale=en_US.UTF-8"),
		Entry("libc without locale", spec(postgresv1alpha1.LocaleProviderLibc, "", ""), 18,
			"--locale-provider=libc"),
	)

	DescribeTable("rejects unsupported combinations",
		func(s *postgresv1alpha1.InitdbSpec, major int, substr string) {
			_, err := initdbArgs(s, major)
			Expect(err).To(MatchError(ContainSubstring(substr)))
		},
		Entry("any provider before 15", spec(postgresv1alpha1.LocaleProviderLibc, "", ""), 14, "PostgreSQL 15 or later"),
		Entry("builtin before 17", spec(postgresv1alpha1.LocaleProviderBuiltin, "C.UTF-8", ""), 16, "PostgreSQL 17 or later"),
		Entry("PG_UNICODE_FAST before 18", spec(postgresv1alpha1.LocaleProviderBuiltin, "PG_UNICODE_FAST", ""), 17, "PostgreSQL 18 or later"),
		Entry("unknown builtin locale", spec(postgresv1alpha1.LocaleProviderBuiltin, "en_US.UTF-8", ""), 18, "supports the locales"),
		Entry("icu without locale", spec(postgresv1alpha1.LocaleProviderICU, "", ""), 18, "required for the icu provider"),
		Entry("shell syntax in locale", spec(postgresv1alpha1.LocaleProviderLibc, "en;id", ""), 18, "contains characters"),
		Entry("shell syntax in encoding", spec(postgresv1alpha1.LocaleProviderLibc, "", "$(id)"), 18, "contains characters"),
		Entry("locale characters in encoding", spec(postgresv1alpha1.LocaleProviderLibc, "", "UTF.8"), 18, "encoding"),
		Entry("builtin C.UTF-8 with LATIN1", spec(postgresv1alpha1.LocaleProviderBuiltin, "C.UTF-8", "LATIN1"), 18, "requires the UTF8 encoding"),
		Entry("PG_UNICODE_FAST with SQL_ASCII", spec(postgresv1alpha1.LocaleProviderBuiltin, "PG_UNICODE_FAST", "SQL_ASCII"), 18, "requires the UTF8 encoding"),
	)
})

var _ = Describe("Cluster initdb", func() {
	const ns = "default"

	var (
		ctx    context.Context
		suffix string
	)

	BeforeEach(func() {
		ctx = context.Background()
		suffix = fmt.Sprintf("%d", time.Now().UnixNano())
	})

	newCluster := func(name, image string, initdb *postgresv1alpha1.InitdbSpec) *postgresv1alpha1.Cluster {
		return &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: postgresv1alpha1.ClusterSpec{
				Image:    image,
				Replicas: 1,
				Port:     5432,
				Initdb:   initdb,
			},
		}
	}
	create := func(c *postgresv1alpha1.Cluster) error {
		err := k8sClient.Create(ctx, c)
		if err == nil {
			DeferCleanup(func() {
				c.SetFinalizers(nil)
				_ = k8sClient.Update(ctx, c)
				_ = k8sClient.Delete(ctx, c)
			})
		}
		return err
	}
	expectInvalid := func(err error, substr string) {
		ExpectWithOffset(1, apierrors.IsInvalid(err)).To(BeTrue(), "expected Invalid, got %v", err)
		ExpectWithOffset(1, err.Error()).To(ContainSubstring(substr))
	}
	builtin := &postgresv1alpha1.InitdbSpec{LocaleProvider: postgresv1alpha1.LocaleProviderBuiltin, Locale: "C.UTF-8"}

	Context("CRD validation", func() {
		It("accepts builtin C.UTF-8", func() {
			Expect(create(newCluster("ok-"+suffix, "postgres:18", builtin))).To(Succeed())
		})

		DescribeTable("rejects invalid specs",
			func(s postgresv1alpha1.InitdbSpec, substr string) {
				expectInvalid(create(newCluster("bad-"+suffix, "postgres:18", &s)), substr)
			},
			Entry("unknown provider", postgresv1alpha1.InitdbSpec{LocaleProvider: "glibc"}, "localeProvider"),
			Entry("builtin without locale", postgresv1alpha1.InitdbSpec{LocaleProvider: postgresv1alpha1.LocaleProviderBuiltin}, "locale is required"),
			Entry("icu without locale", postgresv1alpha1.InitdbSpec{LocaleProvider: postgresv1alpha1.LocaleProviderICU}, "locale is required"),
			Entry("builtin with a libc locale", postgresv1alpha1.InitdbSpec{LocaleProvider: postgresv1alpha1.LocaleProviderBuiltin, Locale: "en_US.UTF-8"},
				"builtin provider supports"),
			Entry("builtin C.UTF-8 with LATIN1", postgresv1alpha1.InitdbSpec{LocaleProvider: postgresv1alpha1.LocaleProviderBuiltin, Locale: "C.UTF-8", Encoding: "LATIN1"},
				"require the UTF8 encoding"),
			Entry("shell syntax in locale", postgresv1alpha1.InitdbSpec{LocaleProvider: postgresv1alpha1.LocaleProviderLibc, Locale: "en_US;id"}, "locale"),
			Entry("spaces in encoding", postgresv1alpha1.InitdbSpec{LocaleProvider: postgresv1alpha1.LocaleProviderLibc, Encoding: "UTF8 --x"}, "encoding"),
		)

		It("cannot be changed, added or removed after creation", func() {
			c := newCluster("imm-"+suffix, "postgres:18", builtin.DeepCopy())
			Expect(create(c)).To(Succeed())

			c.Spec.Initdb.Locale = "C"
			expectInvalid(k8sClient.Update(ctx, c), "initdb is immutable")

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: c.Name, Namespace: ns}, c)).To(Succeed())
			c.Spec.Initdb = nil
			expectInvalid(k8sClient.Update(ctx, c), "only be set when the Cluster is created")

			plain := newCluster("add-"+suffix, "postgres:18", nil)
			Expect(create(plain)).To(Succeed())
			plain.Spec.Initdb = builtin.DeepCopy()
			expectInvalid(k8sClient.Update(ctx, plain), "only be set when the Cluster is created")
		})
	})

	Context("StatefulSet", func() {
		reconcileCluster := func(c *postgresv1alpha1.Cluster) error {
			r := &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: c.Name, Namespace: ns}})
			return err
		}
		postgresEnv := func(c *postgresv1alpha1.Cluster) []corev1.EnvVar {
			sts := &appsv1.StatefulSet{}
			ExpectWithOffset(1, k8sClient.Get(ctx, types.NamespacedName{Name: c.Name, Namespace: ns}, sts)).To(Succeed())
			return sts.Spec.Template.Spec.Containers[0].Env
		}
		initdbVar := func(env []corev1.EnvVar) (string, bool) {
			for _, e := range env {
				if e.Name == envPostgresInitdbArgs {
					return e.Value, true
				}
			}
			return "", false
		}

		It("passes spec.initdb to the image as POSTGRES_INITDB_ARGS", func() {
			c := newCluster("env-"+suffix, "postgres:18", builtin.DeepCopy())
			Expect(create(c)).To(Succeed())
			Expect(reconcileCluster(c)).To(Succeed())
			v, ok := initdbVar(postgresEnv(c))
			Expect(ok).To(BeTrue())
			Expect(v).To(Equal("--locale-provider=builtin --locale=C.UTF-8 --builtin-locale=C.UTF-8 --encoding=UTF8"))
		})

		It("leaves the pod template of Clusters without spec.initdb unchanged", func() {
			c := newCluster("noenv-"+suffix, "postgres:18", nil)
			Expect(create(c)).To(Succeed())
			Expect(reconcileCluster(c)).To(Succeed())
			_, ok := initdbVar(postgresEnv(c))
			Expect(ok).To(BeFalse())
		})

		It("refuses the builtin provider on PostgreSQL 16 without creating a StatefulSet", func() {
			c := newCluster("pg16-"+suffix, "postgres:16", builtin.DeepCopy())
			Expect(create(c)).To(Succeed())
			Expect(reconcileCluster(c)).To(MatchError(ContainSubstring("PostgreSQL 17 or later")))
			err := k8sClient.Get(ctx, types.NamespacedName{Name: c.Name, Namespace: ns}, &appsv1.StatefulSet{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})
	})
})
