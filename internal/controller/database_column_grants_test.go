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
	"errors"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
	"github.com/ruckc/pgop/internal/postgres"
)

const (
	cgtTable = "users"
	cgtUsers = "sales.users"
	cgtIDSel = "sales.users.id#1 SELECT"
	cgtID    = "id"
	cgtLogin = "login"
)

var _ = Describe("Column grants", func() {
	ctx := context.Background()
	newFake := func() *fakeObjectClient {
		f := newFakeObjectClient()
		f.add(postgres.SchemaTable, cgtTable, cgtUsers, ogtDBOwner)
		f.addColumns(cgtUsers, cgtID, cgtLogin, "secret")
		return f
	}
	cg := func(columns []string, privileges ...string) postgresv1alpha1.ObjectGrantSpec {
		return postgresv1alpha1.ObjectGrantSpec{Role: grantTestRole, Kind: postgresv1alpha1.ObjectGrantColumn, Objects: []string{cgtTable},
			Columns: columns, Privileges: privileges}
	}
	newDB := func(grants ...postgresv1alpha1.ObjectGrantSpec) *postgresv1alpha1.Database {
		return &postgresv1alpha1.Database{Spec: postgresv1alpha1.DatabaseSpec{Schemas: []postgresv1alpha1.SchemaSpec{
			{Name: ogtSchema, ObjectGrants: grants}}}}
	}
	set := func(db *postgresv1alpha1.Database, grants ...postgresv1alpha1.ObjectGrantSpec) {
		db.Spec.Schemas[0].ObjectGrants = grants
	}
	reconcileSaving := func(f *fakeObjectClient, db *postgresv1alpha1.Database, deleting map[string]bool, save statusSaver) error {
		c := allowGrantees(f.fakeGrantClient, deleting, grantTestOther)
		c.managed = managedRoles{ogtManaged: ogtMarker, grantTestRole: ogtMarker, ogtDBOwner: ogtMarker}
		return reconcileObjectGrants(ctx, f, db, map[string]bool{ogtSchema: true}, pgVersion17, c, save)
	}
	reconcile := func(f *fakeObjectClient, db *postgresv1alpha1.Database) error {
		return reconcileSaving(f, db, nil, nil)
	}
	ledger := func(db *postgresv1alpha1.Database) []string {
		out := make([]string, 0, len(db.Status.ManagedColumnGrants))
		for _, g := range db.Status.ManagedColumnGrants {
			out = append(out, fmt.Sprintf("%s.%s#%d %s", g.Object, g.Column, g.ColumnNumber, strings.Join(g.Privileges, ",")))
		}
		return out
	}

	It("grants on the named columns only, tracks them per column and settles", func() {
		f, db := newFake(), newDB(cg([]string{cgtLogin, cgtID}, postgres.PrivilegeSelect))
		Expect(reconcile(f, db)).To(Succeed())
		Expect(f.calls).To(ConsistOf("grant SELECT (id) on sales.users to app wgo=false", "grant SELECT (login) on sales.users to app wgo=false"))
		Expect(ledger(db)).To(Equal([]string{cgtIDSel, "sales.users.login#2 SELECT"}))
		Expect(db.Status.ManagedObjectGrants).To(BeEmpty())
		Expect(db.Status.ObjectGrants).To(HaveLen(1))
		Expect(db.Status.ObjectGrants[0].Granted).To(BeEquivalentTo(1))

		f.calls = nil
		Expect(reconcile(f, db)).To(Succeed())
		Expect(f.calls).To(BeEmpty())

		By("revoking a column that leaves the list, then all of them with the entry")
		set(db, cg([]string{cgtID}, postgres.PrivilegeSelect))
		Expect(reconcile(f, db)).To(Succeed())
		Expect(f.calls).To(Equal([]string{"revoke SELECT (login) on 1000 from app optionOnly=false cascade=false"}))
		Expect(ledger(db)).To(Equal([]string{cgtIDSel}))
		set(db)
		Expect(reconcile(f, db)).To(Succeed())
		Expect(ledger(db)).To(BeEmpty())
		Expect(f.column(1000, 1).ACL).To(BeEmpty())
	})

	It("merges entries on the same column and tracks table and column grants apart", func() {
		f := newFake()
		whole := cg(nil, postgres.PrivilegeSelect)
		whole.Kind = postgresv1alpha1.ObjectGrantTable
		db := newDB(cg([]string{cgtID}, postgres.PrivilegeSelect), cg([]string{cgtID}, postgres.PrivilegeUpdate), whole)
		Expect(reconcile(f, db)).To(Succeed())
		Expect(ledger(db)).To(Equal([]string{"sales.users.id#1 SELECT,UPDATE"}))
		Expect(db.Status.ManagedObjectGrants).To(HaveLen(1))

		By("narrowing to the columns: they are granted before the table is revoked")
		f, db = newFake(), newDB(whole)
		Expect(reconcile(f, db)).To(Succeed())
		f.calls = nil
		set(db, cg([]string{cgtID}, postgres.PrivilegeSelect))
		Expect(reconcile(f, db)).To(Succeed())
		Expect(f.calls).To(Equal([]string{"grant SELECT (id) on sales.users to app wgo=false",
			"revoke SELECT on table sales.users from app optionOnly=false"}))
		Expect(db.Status.ManagedObjectGrants).To(BeEmpty())
	})

	It("never records or revokes a column privilege the grantee already held", func() {
		f := newFake()
		f.column(1000, 1).ACL = []postgres.ACLItem{{Grantee: 100, Privilege: postgres.PrivilegeSelect}}
		db := newDB(cg([]string{cgtID}, postgres.PrivilegeSelect, postgres.PrivilegeUpdate))
		Expect(reconcile(f, db)).To(Succeed())
		Expect(ledger(db)).To(Equal([]string{"sales.users.id#1 UPDATE"}))
		set(db)
		Expect(reconcile(f, db)).To(Succeed())
		Expect(f.column(1000, 1).ACL).To(Equal([]postgres.ACLItem{{Grantee: 100, Privilege: postgres.PrivilegeSelect}}))
	})

	It("follows a renamed column by number and revokes it there, not on its namesake", func() {
		f, db := newFake(), newDB(cg([]string{cgtID, cgtLogin}, postgres.PrivilegeSelect))
		Expect(reconcile(f, db)).To(Succeed())
		f.column(1000, 2).Name = "old_login"
		f.calls = nil
		err := reconcile(f, db)
		Expect(errorReasons(err)).To(ConsistOf(ReasonObjectNotFound))
		Expect(err.Error()).To(ContainSubstring(`table sales.users has no column "login"`))
		Expect(f.calls).To(Equal([]string{"revoke SELECT (old_login) on 1000 from app optionOnly=false cascade=false"}))

		f.addColumns(cgtUsers, cgtLogin)
		Expect(reconcile(f, db)).To(Succeed())
		Expect(ledger(db)).To(Equal([]string{cgtIDSel, "sales.users.login#4 SELECT"}))

		By("following the new name when the spec does too")
		f.column(1000, 4).Name = "username"
		f.calls = nil
		set(db, cg([]string{cgtID, "username"}, postgres.PrivilegeSelect))
		Expect(reconcile(f, db)).To(Succeed())
		Expect(f.calls).To(BeEmpty())
		Expect(ledger(db)).To(Equal([]string{cgtIDSel, "sales.users.username#4 SELECT"}))

		By("forgetting a dropped column")
		f.columns[1000] = f.columns[1000][:3]
		Expect(errorReasons(reconcile(f, db))).To(ConsistOf(ReasonObjectNotFound))
		Expect(f.calls).To(BeEmpty())
		Expect(ledger(db)).To(Equal([]string{cgtIDSel}))
	})

	It("applies the owner rules and the grantee policy to column grants", func() {
		f := newFake()
		f.add(postgres.SchemaTable, "su", "sales.su", ogtSuper)
		f.addColumns("sales.su", cgtID)
		g := cg([]string{cgtID}, postgres.PrivilegeSelect)
		g.Objects = []string{cgtTable, "su"}
		db := newDB(g)
		err := reconcile(f, db)
		Expect(errorReasons(err)).To(ConsistOf(ReasonObjectGrantSkipped))
		Expect(ledger(db)).To(Equal([]string{cgtIDSel}))

		By("pausing a Role that is being deleted")
		set(db, cg([]string{cgtID}, postgres.PrivilegeSelect))
		Expect(reconcileSaving(f, db, map[string]bool{grantTestRole: true}, nil)).NotTo(Succeed())
		Expect(ledger(db)).To(BeEmpty())
		Expect(f.column(1000, 1).ACL).To(BeEmpty())
	})

	It("neither grants nor revokes while the columns cannot be listed", func() {
		f, db := newFake(), newDB(cg([]string{cgtID, cgtLogin}, postgres.PrivilegeSelect))
		Expect(reconcile(f, db)).To(Succeed())
		f.calls, f.columnsErr = nil, errors.New("connection reset")
		Expect(reconcile(f, db)).To(MatchError(ContainSubstring("connection reset")))
		Expect(f.calls).To(BeEmpty())
		Expect(ledger(db)).To(HaveLen(2))
	})

	It("records the intended column grants before granting", func() {
		f, db := newFake(), newDB(cg([]string{cgtID}, postgres.PrivilegeSelect))
		Expect(reconcileSaving(f, db, nil, func(context.Context) error { return errors.New("conflict") })).To(MatchError(ContainSubstring("conflict")))
		Expect(f.calls).To(BeEmpty())
		Expect(reconcileSaving(f, db, nil, func(context.Context) error {
			Expect(f.calls).To(BeEmpty())
			Expect(ledger(db)).To(Equal([]string{cgtIDSel}))
			return nil
		})).To(Succeed())
	})

	It("refuses malformed entries instead of widening them to the table", func() {
		seq := cg([]string{cgtID}, postgres.PrivilegeSelect)
		seq.Kind = postgresv1alpha1.ObjectGrantSequence
		table := cg([]string{cgtID}, postgres.PrivilegeSelect)
		table.Kind = postgresv1alpha1.ObjectGrantTable
		star := cg([]string{cgtID}, postgres.PrivilegeSelect)
		star.Objects = []string{selectAll}
		for _, g := range []postgresv1alpha1.ObjectGrantSpec{seq, table, star, cg(nil, postgres.PrivilegeSelect), cg([]string{}, postgres.PrivilegeSelect),
			cg([]string{selectAll}, postgres.PrivilegeSelect), cg([]string{cgtID}, postgres.PrivilegeDelete),
			cg([]string{cgtID}, postgres.PrivilegeAll)} {
			f := newFake()
			Expect(reconcile(f, newDB(g))).NotTo(Succeed())
			Expect(f.calls).To(BeEmpty())
		}
	})

	It("tracks a Database that has only column grants left", func() {
		Expect(hasObjectAccess(&postgresv1alpha1.Database{Status: postgresv1alpha1.DatabaseStatus{
			ManagedColumnGrants: []postgresv1alpha1.ManagedColumnGrant{{}}}})).To(BeTrue())
	})
})
