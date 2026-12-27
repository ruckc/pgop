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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

var _ = Describe("Recording a created PostgreSQL object", func() {
	const pgName, uid = "rec_app", "uid-rec"
	newDB := func(ctx SpecContext) *postgresv1alpha1.Database {
		db := &postgresv1alpha1.Database{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("rec-%d", time.Now().UnixNano()), Namespace: metav1.NamespaceDefault},
			Spec:       postgresv1alpha1.DatabaseSpec{ClusterRef: postgresv1alpha1.ClusterReference{Name: "c"}},
		}
		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, db) })
		return db
	}
	rec := statusRecord{nameField: "databaseName", name: pgName, clusterUID: uid}
	// unsaved adds status this reconcile has not saved yet.
	unsaved := func(db *postgresv1alpha1.Database) {
		meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: ConditionTypeAvailable,
			Status: metav1.ConditionFalse, Reason: "Pending", Message: "x"})
		db.Status.DatabaseName, db.Status.ClusterUID = pgName, uid
	}
	// otherWriter saves a newer status, leaving db stale.
	otherWriter := func(ctx SpecContext, db *postgresv1alpha1.Database) {
		other := db.DeepCopy()
		other.Status.Ready = true
		Expect(k8sClient.Status().Update(ctx, other)).To(Succeed())
	}

	It("saves only the record on a current copy, keeps unsaved status and allows the later status write", func(ctx SpecContext) {
		db := newDB(ctx)
		rv := db.ResourceVersion
		unsaved(db)

		Expect(recordCreated(ctx, k8sClient.Status(), k8sClient, db, rec)).To(Succeed())

		Expect(db.ResourceVersion).NotTo(Equal(rv))
		Expect(db.Status.Conditions).To(HaveLen(1), "unsaved status is kept")
		got := &postgresv1alpha1.Database{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(db), got)).To(Succeed())
		Expect(got.Status.DatabaseName).To(Equal(pgName))
		Expect(got.Status.ClusterUID).To(Equal(uid))
		Expect(got.Status.Conditions).To(BeEmpty())
		// The server holds db's status plus the record: the status write at
		// the end of the reconcile can go ahead.
		Expect(k8sClient.Status().Update(ctx, db)).To(Succeed())
	})

	It("records on a fresh copy when the copy is stale, and leaves the later status write to conflict", func(ctx SpecContext) {
		db := newDB(ctx)
		otherWriter(ctx, db)
		rv := db.ResourceVersion
		unsaved(db)

		Expect(recordCreated(ctx, k8sClient.Status(), k8sClient, db, rec)).To(Succeed())

		Expect(db.ResourceVersion).To(Equal(rv), "a stale copy keeps its resourceVersion")
		got := &postgresv1alpha1.Database{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(db), got)).To(Succeed())
		Expect(got.Status.DatabaseName).To(Equal(pgName))
		Expect(got.Status.ClusterUID).To(Equal(uid))
		Expect(got.Status.Ready).To(BeTrue(), "the newer status is kept")
		err := k8sClient.Status().Update(ctx, db)
		Expect(apierrors.IsConflict(err)).To(BeTrue(), "the stale status must not overwrite the newer one: %v", err)
	})

	It("does not patch a fresh copy that already holds the record", func(ctx SpecContext) {
		db := newDB(ctx)
		cur := db.DeepCopy()
		cur.Status.DatabaseName, cur.Status.ClusterUID = pgName, uid
		Expect(k8sClient.Status().Update(ctx, cur)).To(Succeed())

		Expect(recordCreated(ctx, k8sClient.Status(), k8sClient, db, rec)).To(Succeed())

		got := &postgresv1alpha1.Database{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(db), got)).To(Succeed())
		Expect(got.ResourceVersion).To(Equal(cur.ResourceVersion))
	})

	It("returns the conflict on a stale copy without a reader", func(ctx SpecContext) {
		db := newDB(ctx)
		otherWriter(ctx, db)
		err := recordCreated(ctx, k8sClient.Status(), nil, db, rec)
		Expect(apierrors.IsConflict(err)).To(BeTrue(), "%v", err)
	})

	It("clears the ledgers that went with the old record", func(ctx SpecContext) {
		role := &postgresv1alpha1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("rec-%d", time.Now().UnixNano()), Namespace: metav1.NamespaceDefault},
			Spec:       postgresv1alpha1.RoleSpec{ClusterRef: postgresv1alpha1.ClusterReference{Name: "c"}},
		}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, role) })
		role.Status.RoleName, role.Status.ClusterUID = pgName, "uid-of-a-deleted-cluster"
		role.Status.ManagedSettings = []string{testWorkMem}
		role.Status.ManagedDatabaseSettings = []postgresv1alpha1.ManagedRoleDatabaseSettings{{Database: "rec_db", Settings: []string{testWorkMem}}}
		Expect(k8sClient.Status().Update(ctx, role)).To(Succeed())

		Expect(recordCreated(ctx, k8sClient.Status(), k8sClient, role, statusRecord{nameField: "roleName", name: pgName,
			clusterUID: uid, clear: []string{"managedSettings", "managedDatabaseSettings"}})).To(Succeed())

		got := &postgresv1alpha1.Role{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(role), got)).To(Succeed())
		Expect(got.Status.ClusterUID).To(Equal(uid))
		Expect(got.Status.ManagedSettings).To(BeEmpty())
		Expect(got.Status.ManagedDatabaseSettings).To(BeEmpty())
	})
})
