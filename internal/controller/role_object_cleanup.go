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

	"sigs.k8s.io/controller-runtime/pkg/client"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
	"github.com/ruckc/pgop/internal/postgres"
)

// Role deletion and object grants.
//
// Privileges on tables, sequences, functions and types and entries in
// pg_default_acl (as grantee, or as the role the default privileges are for)
// block DROP ROLE. While a Role is being deleted, the Databases of its
// Cluster pause the object grants and default privileges that name it, which
// revokes what their ledgers record. The Role controller does not wait for
// that: right before DROP ROLE it revokes, in each such database, exactly
// what the Databases' ledgers (status.managedObjectGrants,
// status.managedColumnGrants and status.managedDefaultPrivileges) record for
// the role. Nothing else is
// touched (pgop never runs DROP OWNED): privileges granted outside pgop, and
// objects the role owns, still block the drop, which is reported with
// reason RoleDropBlocked.

// recordedObjectAccess is what one database's ledgers record for a role.
type recordedObjectAccess struct {
	objects  []postgresv1alpha1.ManagedObjectGrant
	columns  []postgresv1alpha1.ManagedColumnGrant
	defaults []postgresv1alpha1.ManagedDefaultPrivilege
	// created lists default privileges to the role, recorded in a ledger or
	// declared in a spec: the privileges they gave the role on the objects
	// their forRole created are revoked too. The spec is consulted because
	// a Database pausing the entry of a Role being deleted (or a spec change
	// before) removes it from the ledger while those privileges remain.
	created []createdObjectsGrant
}

// createdObjectsGrant is what default privileges gave a grantee on the
// objects of one kind forRole creates in schema.
type createdObjectsGrant struct {
	schema, forRole string
	kind            defaultKindInfo
	privileges      []string
}

// recordedObjectAccessOf returns, per PostgreSQL database of cluster, the
// object grants to role and the default privileges for or to role that the
// Databases of the Cluster record or declare.
func recordedObjectAccessOf(ctx context.Context, c client.Reader, cluster *postgresv1alpha1.Cluster, role string) (
	map[string]*recordedObjectAccess, error) {
	databases := &postgresv1alpha1.DatabaseList{}
	if err := c.List(ctx, databases, client.InNamespace(cluster.Namespace)); err != nil {
		return nil, fmt.Errorf("failed to list Databases: %w", err)
	}
	return recordedObjectAccessFrom(databases.Items, cluster, role), nil
}

// recordedObjectAccessFrom is recordedObjectAccessOf on a list of Databases.
// Entries in system schemas are ignored (pgop never grants there).
func recordedObjectAccessFrom(databases []postgresv1alpha1.Database, cluster *postgresv1alpha1.Cluster, role string) map[string]*recordedObjectAccess {
	out := map[string]*recordedObjectAccess{}
	at := func(db string) *recordedObjectAccess {
		if out[db] == nil {
			out[db] = &recordedObjectAccess{}
		}
		return out[db]
	}
	for i := range databases {
		db := &databases[i]
		name := db.Status.DatabaseName
		if db.Spec.ClusterRef.Name != cluster.Name || db.Status.ClusterUID != string(cluster.UID) || name == "" {
			continue
		}
		for _, g := range db.Status.ManagedObjectGrants {
			if g.Role == role && validLedgerSchema(g.Schema) {
				at(name).objects = append(at(name).objects, g)
			}
		}
		for _, g := range db.Status.ManagedColumnGrants {
			if g.Role == role && validColumnLedgerEntry(g) {
				at(name).columns = append(at(name).columns, g)
			}
		}
		seen := map[string]bool{}
		addCreated := func(schema, forRole string, kind defaultKindInfo, privileges []string) {
			k := schema + "|" + forRole + "|" + string(kind.api)
			if !validLedgerSchema(schema) || forRole == "" || len(privileges) == 0 || seen[k] {
				return
			}
			seen[k] = true
			at(name).created = append(at(name).created, createdObjectsGrant{schema, forRole, kind, privileges})
		}
		for _, d := range db.Status.ManagedDefaultPrivileges {
			if (d.Role != role && d.ForRole != role) || !validLedgerSchema(d.Schema) {
				continue
			}
			at(name).defaults = append(at(name).defaults, d)
			if ki, ok := defaultKindOf(d.Kind); ok && d.Role == role {
				addCreated(d.Schema, d.ForRole, ki, union(d.Privileges, d.GrantOptions))
			}
		}
		for _, s := range db.Spec.Schemas {
			for _, d := range s.DefaultPrivileges {
				ki, ok := defaultKindOf(d.Kind)
				if !ok || postgres.CanonicalGrantee(d.Role) != role {
					continue
				}
				if privs, err := normalizeObjectPrivileges(ki.object, d.Privileges); err == nil {
					addCreated(s.Name, d.ForRole, ki, privs)
				}
			}
		}
	}
	return out
}

// objectAccessRevoker is the subset of *postgres.Client used to revoke
// recorded object grants and default privileges.
type objectAccessRevoker interface {
	RevokeOnSchemaObject(ctx context.Context, kind postgres.SchemaObjectKind, schema, identity string, oid int64,
		grantee string, privileges []string, mode postgres.RevokeMode) error
	RevokeOnTableColumn(ctx context.Context, table int64, number int32, grantee string, privileges []string,
		mode postgres.RevokeMode) error
	RevokeDefaultPrivileges(ctx context.Context, t postgres.DefaultPrivilegesTarget, grantee string, privileges []string,
		mode postgres.RevokeMode) error
	RoleOIDs(ctx context.Context, names []string) (map[string]int64, error)
	ListSchemaObjects(ctx context.Context, schema string, kind postgres.SchemaObjectKind,
		sel postgres.SchemaObjectSelector) ([]postgres.SchemaObject, error)
}

var _ objectAccessRevoker = (*postgres.Client)(nil)

// revokeRecordedObjectAccess revokes what rec lists from role, with CASCADE
// (the role is about to be dropped, so what it passed on goes with it, as
// with the other privileges pgop revokes before DROP ROLE). Default
// privileges for the role are revoked from their grantee; that removes the
// pg_default_acl entry once it is empty. Default privileges to the role are
// revoked, and so are the privileges default privileges gave the role on the
// objects their forRole created in the schema (what PostgreSQL copied from
// them into the objects' ACLs).
func revokeRecordedObjectAccess(ctx context.Context, pg objectAccessRevoker, role string, rec *recordedObjectAccess) error {
	var errs []error
	for _, g := range rec.columns {
		errs = append(errs, revokeRecorded(g.Privileges, g.GrantOptions, func(privs []string, mode postgres.RevokeMode) error {
			return pg.RevokeOnTableColumn(ctx, g.OID, g.ColumnNumber, g.Role, privs, mode)
		}))
	}
	for _, g := range rec.objects {
		ki, ok := objectKindOf(g.Kind)
		if !ok {
			continue
		}
		errs = append(errs, revokeRecorded(g.Privileges, g.GrantOptions, func(privs []string, mode postgres.RevokeMode) error {
			return pg.RevokeOnSchemaObject(ctx, ki.pg, g.Schema, g.Object, g.OID, g.Role, privs, mode)
		}))
	}
	for _, d := range rec.defaults {
		ki, ok := defaultKindOf(d.Kind)
		if !ok {
			continue
		}
		t := postgres.DefaultPrivilegesTarget{ForRole: d.ForRole, Schema: d.Schema, Kind: ki.pg}
		errs = append(errs, revokeRecorded(d.Privileges, d.GrantOptions, func(privs []string, mode postgres.RevokeMode) error {
			return pg.RevokeDefaultPrivileges(ctx, t, d.Role, privs, mode)
		}))
	}
	for _, c := range rec.created {
		errs = append(errs, revokeFromCreatedObjects(ctx, pg, role, c))
	}
	return errors.Join(errs...)
}

// revokeFromCreatedObjects revokes c's privileges from role on the objects
// of c's kind that c.forRole owns in c.schema (not those of an extension).
func revokeFromCreatedObjects(ctx context.Context, pg objectAccessRevoker, role string, c createdObjectsGrant) error {
	oids, err := pg.RoleOIDs(ctx, []string{role, c.forRole})
	if err != nil {
		return err
	}
	grantee, ok := oids[role]
	owner, ownerExists := oids[c.forRole]
	if !ok || !ownerExists {
		return nil
	}
	kinds := []postgres.SchemaObjectKind{c.kind.object}
	if c.kind.object == postgres.SchemaFunction {
		kinds = append(kinds, postgres.SchemaProcedure) // ON FUNCTIONS covers procedures
	}
	var errs []error
	for _, kind := range kinds {
		objects, err := pg.ListSchemaObjects(ctx, c.schema, kind, postgres.SchemaObjectSelector{All: true})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, o := range objects {
			if o.OwnerOID != owner || o.Extension != "" {
				continue
			}
			held, _ := o.Held(grantee)
			if revoke := intersect(c.privileges, held); len(revoke) > 0 {
				errs = append(errs, pg.RevokeOnSchemaObject(ctx, kind, c.schema, o.Identity, o.OID, role, revoke,
					postgres.RevokeMode{Cascade: true}))
			}
		}
	}
	return errors.Join(errs...)
}

// revokeRecorded revokes the recorded privileges, and the grant option of
// the recorded grant options whose privilege pgop did not add, with CASCADE.
func revokeRecorded(privileges, grantOptions []string, revoke func([]string, postgres.RevokeMode) error) error {
	var errs []error
	if len(privileges) > 0 {
		errs = append(errs, revoke(privileges, postgres.RevokeMode{Cascade: true}))
	}
	if only := subtract(grantOptions, privileges); len(only) > 0 {
		errs = append(errs, revoke(only, postgres.RevokeMode{GrantOptionOnly: true, Cascade: true}))
	}
	return errors.Join(errs...)
}

// revokeRecordedObjectAccessFor runs revokeRecordedObjectAccess in every
// database whose Database records object grants or default privileges for
// role. It returns the databases where that failed (they are named in the
// RoleDropBlocked condition should DROP ROLE fail).
func revokeRecordedObjectAccessFor(ctx context.Context, c client.Reader, cluster *postgresv1alpha1.Cluster, role string) (
	[]string, error) {
	recorded, err := recordedObjectAccessOf(ctx, c, cluster, role)
	if err != nil {
		return nil, err
	}
	var skipped []string
	for db, rec := range recorded {
		if err := revokeRecordedObjectAccessIn(ctx, c, cluster, db, role, rec); err != nil {
			skipped = append(skipped, db+" ("+err.Error()+")")
		}
	}
	return skipped, nil
}

func revokeRecordedObjectAccessIn(ctx context.Context, c client.Reader, cluster *postgresv1alpha1.Cluster, db, role string,
	rec *recordedObjectAccess) error {
	dbClient, err := newOperatorClient(ctx, c, cluster, db)
	if err != nil {
		return err
	}
	defer func() { _ = dbClient.Close() }()
	return revokeRecordedObjectAccess(ctx, dbClient, role, rec)
}
