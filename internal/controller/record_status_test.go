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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

var _ = Describe("Recording a created PostgreSQL object", func() {
	const pgName, uid = "rec_app", "uid-rec"
	It("saves only the name and Cluster UID, keeps unsaved status and allows the later status write", func(ctx SpecContext) {
		db := &postgresv1alpha1.Database{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("rec-%d", time.Now().UnixNano()), Namespace: metav1.NamespaceDefault},
			Spec:       postgresv1alpha1.DatabaseSpec{ClusterRef: postgresv1alpha1.ClusterReference{Name: "c"}},
		}
		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, db) })
		rv := db.ResourceVersion
		// Status this reconcile has not saved yet.
		meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: ConditionTypeAvailable,
			Status: metav1.ConditionFalse, Reason: "Pending", Message: "x"})
		db.Status.DatabaseName, db.Status.ClusterUID = pgName, uid

		Expect(recordCreated(ctx, k8sClient.Status(), db, "databaseName", pgName, uid)).To(Succeed())

		Expect(db.ResourceVersion).NotTo(Equal(rv))
		Expect(db.Status.Conditions).To(HaveLen(1), "unsaved status is kept")
		got := &postgresv1alpha1.Database{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(db), got)).To(Succeed())
		Expect(got.Status.DatabaseName).To(Equal(pgName))
		Expect(got.Status.ClusterUID).To(Equal(uid))
		Expect(got.Status.Conditions).To(BeEmpty())
		// The status write at the end of the reconcile does not conflict.
		Expect(k8sClient.Status().Update(ctx, db)).To(Succeed())
	})
})
