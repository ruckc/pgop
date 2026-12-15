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

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lib/pq"
)

// Privileges on single columns of a table (GRANT SELECT (id) ON ...).
//
// They are stored apart from the table's own ACL (pg_attribute.attacl, not
// pg_class.relacl) and add to it. PostgreSQL couples the two in one
// direction: REVOKE SELECT ON t also takes the SELECT the same grantor gave
// the grantee on single columns of t, with CASCADE along with what the
// grantee passed on from it. pgop tracks the two separately, so its
// table-level REVOKE puts the column privileges back in the same transaction
// (see revokeOnTable).

// TableColumn is a column of a table.
type TableColumn struct {
	// Number is pg_attribute.attnum. It stays the same when the column is
	// renamed and is not used again once the column is dropped.
	Number int32
	Name   string
	// OwnerOID is the OID of the table's owner.
	OwnerOID int64
	// ACL lists the privileges the table's owner granted on the column
	// itself (privileges on the whole table are not included).
	ACL []ACLItem
}

// Held returns the privileges the role with OID grantee (0 for PUBLIC) holds
// on the column itself, and those it may grant, both sorted.
func (tc TableColumn) Held(grantee int64) (privileges, grantable []string) {
	return heldIn(tc.ACL, tc.OwnerOID, grantee)
}

// tableColumnsQuery lists the columns named in $2 of the tables whose OID is
// in $1 (no system columns, no dropped ones).
var tableColumnsQuery = `SELECT a.attrelid::int8, a.attnum::int4, a.attname::text, c.relowner::int8,
  ` + aclColumns("a.attacl", "c", "c.relowner") + `
FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
WHERE a.attrelid = ANY($1::oid[]) AND a.attname = ANY($2) AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY 1, 2`

// ListTableColumns returns, per table OID, the columns of tables that are
// named in names, with their ACL, in one catalog query.
func (c *Client) ListTableColumns(ctx context.Context, tables []int64, names []string) (map[int64][]TableColumn, error) {
	out := map[int64][]TableColumn{}
	if len(tables) == 0 || len(names) == 0 {
		return out, nil
	}
	rows, err := c.db.QueryContext(ctx, tableColumnsQuery, pq.Array(tables), pq.Array(names))
	if err != nil {
		return nil, fmt.Errorf("failed to list table columns: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var table int64
		var tc TableColumn
		var acl aclArrays
		if err := rows.Scan(&table, &tc.Number, &tc.Name, &tc.OwnerOID,
			pq.Array(&acl.grantees), pq.Array(&acl.privileges), pq.Array(&acl.grantable)); err != nil {
			return nil, fmt.Errorf("failed to scan table column: %w", err)
		}
		if tc.ACL, err = acl.items(); err != nil {
			return nil, fmt.Errorf("column %q of table %d: %w", tc.Name, table, err)
		}
		out[table] = append(out[table], tc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to list table columns: %w", err)
	}
	return out, nil
}

// ResolveTableColumn returns the current name of column number of the table
// with OID table; found is false once the column or the table was dropped.
func (c *Client) ResolveTableColumn(ctx context.Context, table int64, number int32) (name string, found bool, err error) {
	err = c.db.QueryRowContext(ctx, `SELECT a.attname::text FROM pg_catalog.pg_attribute a
WHERE a.attrelid = $1::int8::oid AND a.attnum = $2::int4 AND a.attnum > 0 AND NOT a.attisdropped`, table, number).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("failed to resolve column %d of table %d: %w", number, table, err)
	}
	return name, true, nil
}

// buildColumnPrivilegesQuery builds GRANT (or REVOKE) of privileges on one
// column of the table named by canonical, the server's own rendering of it
// (see ResolveSchemaObject). column is quoted here. Privileges are checked
// against ColumnPrivileges and the grant option cannot be granted to PUBLIC.
func buildColumnPrivilegesQuery(grant bool, canonical, column, grantee string, privileges []string, withGrantOption bool,
	mode RevokeMode) (string, error) {
	privs, err := checkPrivileges("column", privileges, ColumnPrivileges)
	if err != nil {
		return "", err
	}
	if canonical == "" || column == "" {
		return "", errors.New("empty table or column name")
	}
	who, err := renderGrantee(grantee)
	if err != nil {
		return "", err
	}
	privs = onColumns(privs, column)
	object := string(SchemaTable) + " " + canonical
	if !grant {
		return buildRevokeQuery(privs, object, who, mode), nil
	}
	if withGrantOption && who == PublicGrantee {
		return "", errors.New("the grant option cannot be granted to PUBLIC")
	}
	return buildGrantQuery(privs, object, who, withGrantOption), nil
}

// GrantOnTableColumn grants privileges on one column of the table identity
// (in schema, with OID table) to grantee. ErrObjectGone is returned when the
// name no longer stands for that table, or the column no longer has the
// number and name pgop saw when it listed it.
func (c *Client) GrantOnTableColumn(ctx context.Context, schema, identity string, table int64, column string, number int32,
	grantee string, privileges []string, withGrantOption bool) error {
	canonical, resolved, found, err := c.resolveSchemaObject(ctx, SchemaTable, schema, identity, 0)
	if err != nil {
		return err
	}
	if !found || resolved != table {
		return fmt.Errorf("table %s: %w", identity, ErrObjectGone)
	}
	name, found, err := c.ResolveTableColumn(ctx, table, number)
	if err != nil {
		return err
	}
	if !found || name != column {
		return fmt.Errorf("column %q of table %s: %w", column, identity, ErrObjectGone)
	}
	query, err := buildColumnPrivilegesQuery(true, canonical, column, grantee, privileges, withGrantOption, RevokeMode{})
	if err != nil {
		return err
	}
	if _, err := c.db.ExecContext(ctx, query); err != nil {
		return fmt.Errorf("failed to grant privileges on column %q of table %s to %q: %w", column, canonical, grantee, err)
	}
	return nil
}

// RevokeOnTableColumn revokes privileges (or their grant option) on column
// number of the table with OID table from grantee, whatever the two are
// called now. A column that no longer exists holds nothing to revoke.
func (c *Client) RevokeOnTableColumn(ctx context.Context, table int64, number int32, grantee string, privileges []string,
	mode RevokeMode) error {
	if table == 0 {
		return errors.New("no table OID given")
	}
	canonical, found, err := c.ResolveSchemaObject(ctx, SchemaTable, "", "", table)
	if err != nil || !found {
		return err
	}
	column, found, err := c.ResolveTableColumn(ctx, table, number)
	if err != nil || !found {
		return err
	}
	query, err := buildColumnPrivilegesQuery(false, canonical, column, grantee, privileges, false, mode)
	if err != nil {
		return err
	}
	if _, err := c.db.ExecContext(ctx, query); err != nil {
		return fmt.Errorf("failed to revoke privileges on column %q of table %s from %q: %w", column, canonical, grantee, err)
	}
	return nil
}

// onColumns renders privs on columns, as GRANT and REVOKE take them.
func onColumns(privs []string, columns ...string) []string {
	quoted := make([]string, len(columns))
	for i, c := range columns {
		quoted[i] = quoteIdent(c)
	}
	out := make([]string, len(privs))
	for i, p := range privs {
		out[i] = p + " (" + strings.Join(quoted, ", ") + ")"
	}
	return out
}

// catalogRole is a role read from the catalog. Its name is never compared
// with the keywords PUBLIC and NONE: "PUBLIC" is a legal role name.
type catalogRole struct {
	oid  int64 // 0 for PUBLIC
	name string
}

func (r catalogRole) render() string {
	if r.oid == 0 {
		return PublicGrantee
	}
	return quoteIdent(r.name)
}

// columnGrant is a privilege on one column, as recorded in its ACL.
type columnGrant struct {
	number            int32
	column, privilege string
	grantable         bool
	grantor, grantee  catalogRole
	// depth is 0 when the table's owner granted it, otherwise the number of
	// times it was passed on.
	depth int
}

// columnItems lists the ACL items for the privileges $2 on the columns of
// the table with OID $1.
const columnItems = `SELECT a.attnum, a.attname, c.relowner, x.grantor, x.grantee, x.privilege_type, x.is_grantable
  FROM pg_catalog.pg_class c JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid
  CROSS JOIN LATERAL pg_catalog.aclexplode(a.attacl) x
  WHERE c.oid = $1::int8::oid AND NOT a.attisdropped AND x.privilege_type = ANY($2)`

// heldOnColumns lists those of privileges that grantee holds on single
// columns of the table with OID table from the table's owner, followed by
// what was passed on from them with their grant option, directly or not,
// grantors before their grantees.
func heldOnColumns(ctx context.Context, tx *sql.Tx, table int64, grantee string, privileges []string) ([]columnGrant, error) {
	role := grantee
	if IsPublic(grantee) {
		role = ""
	}
	// PostgreSQL refuses circular grant options; the depth limit only keeps
	// the recursion finite whatever the catalog says.
	return queryColumnGrants(ctx, tx, `WITH RECURSIVE item AS (`+columnItems+`), tree AS (
  SELECT i.*, 0 AS depth FROM item i WHERE i.grantor = i.relowner
    AND i.grantee = CASE WHEN $3 = '' THEN 0::oid ELSE (SELECT r.oid FROM pg_catalog.pg_roles r WHERE r.rolname = $3) END
  UNION
  SELECT i.*, t.depth + 1 FROM item i JOIN tree t ON i.attnum = t.attnum AND i.privilege_type = t.privilege_type
    AND i.grantor = t.grantee AND t.is_grantable AND t.grantee <> 0 AND t.depth < 100
)`, `tree`, table, pq.Array(privileges), role)
}

// queryColumnGrants reads the columnItems (and depth) in the relation from,
// defined by the WITH clause with.
func queryColumnGrants(ctx context.Context, tx *sql.Tx, with, from string, args ...any) ([]columnGrant, error) {
	rows, err := tx.QueryContext(ctx, with+` SELECT t.attnum::int4, t.attname::text, t.privilege_type::text, t.is_grantable,
  t.grantor::int8, pg_catalog.pg_get_userbyid(t.grantor)::text, t.grantee::int8, pg_catalog.pg_get_userbyid(t.grantee)::text, t.depth
FROM `+from+` t ORDER BY t.depth, t.grantor, t.grantee, t.privilege_type, t.is_grantable, t.attnum`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []columnGrant
	for rows.Next() {
		var g columnGrant
		if err := rows.Scan(&g.number, &g.column, &g.privilege, &g.grantable, &g.grantor.oid, &g.grantor.name,
			&g.grantee.oid, &g.grantee.name, &g.depth); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// lostOnColumns returns those of held the columns of the table no longer
// have.
func lostOnColumns(ctx context.Context, tx *sql.Tx, table int64, held []columnGrant, privileges []string) ([]columnGrant, error) {
	if len(held) == 0 {
		return nil, nil
	}
	left, err := queryColumnGrants(ctx, tx, `WITH item AS (SELECT i.*, 0 AS depth FROM (`+columnItems+`) i)`, `item`,
		table, pq.Array(privileges))
	if err != nil {
		return nil, err
	}
	have := make(map[columnGrant]bool, len(left))
	for _, g := range left {
		have[g] = true
	}
	var lost []columnGrant
	for _, g := range held {
		k := g
		k.depth = 0
		if !have[k] {
			lost = append(lost, g)
		}
	}
	return lost, nil
}

// columnGrantBatch is the grants one GRANT statement restores: the same
// privilege from the same grantor to the same grantee, on several columns.
type columnGrantBatch struct {
	columnGrant
	columns []string
}

// batchColumnGrants groups consecutive grants that differ only in the column.
func batchColumnGrants(grants []columnGrant) []columnGrantBatch {
	var out []columnGrantBatch
	for _, g := range grants {
		column := g.column
		g.column, g.number = "", 0
		if n := len(out); n > 0 && out[n-1].columnGrant == g {
			out[n-1].columns = append(out[n-1].columns, column)
			continue
		}
		out = append(out, columnGrantBatch{columnGrant: g, columns: []string{column}})
	}
	return out
}

// passedOnTable reports whether grantee passed one of privileges on the
// whole table on to others.
func passedOnTable(ctx context.Context, tx *sql.Tx, table int64, grantee string, privileges []string) (bool, error) {
	var passed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_class c
CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) x JOIN pg_catalog.pg_roles r ON r.oid = x.grantor
WHERE c.oid = $1::int8::oid AND r.rolname = $2 AND x.grantor <> c.relowner AND x.privilege_type = ANY($3))`,
		table, grantee, pq.Array(privileges)).Scan(&passed)
	return passed, err
}

// revokeOnTable revokes table-level privileges on the table canonical (with
// OID table) from grantee. PostgreSQL revokes the same privileges on every
// column along with them; those the grantee held there, and what it passed on
// from them, are granted back in the same transaction, so nobody sees them
// missing. pgop revokes a column privilege only when its own ledger entry
// says so, and never one it did not grant.
//
// Without mode.Cascade the REVOKE fails when the grantee passed the privilege
// on the whole table on. What it passed on for single columns does not hold
// the revoke up: that would let the grantee keep the whole table by passing
// on one column. For the same reason the REVOKE stands, and the error is
// returned, when something that was passed on cannot be granted back.
func (c *Client) revokeOnTable(ctx context.Context, canonical string, table int64, grantee string, privileges []string,
	mode RevokeMode) error {
	fail := func(err error) error {
		return fmt.Errorf("failed to revoke privileges on table %s from %q: %w", canonical, grantee, err)
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback() }()
	held, err := heldOnColumns(ctx, tx, table, grantee, privileges)
	if err != nil {
		return fail(err)
	}
	if !mode.Cascade {
		passed, err := passedOnTable(ctx, tx, table, grantee, privileges)
		if err != nil {
			return fail(err)
		}
		mode.Cascade = !passed
	}
	query, err := buildSchemaObjectPrivilegesQuery(false, SchemaTable, canonical, grantee, privileges, false, mode)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, query); err != nil {
		return fail(err)
	}
	// Only what is gone: PostgreSQL does not cascade through a grantor that
	// is a superuser by now, and granting as one would add a grant by the
	// table's owner.
	lost, err := lostOnColumns(ctx, tx, table, held, privileges)
	if err != nil {
		return fail(err)
	}
	var notRestored []error
	for _, b := range batchColumnGrants(lost) {
		privs := onColumns([]string{b.privilege}, b.columns...)
		restore := buildGrantQuery(privs, string(SchemaTable)+" "+canonical, b.grantee.render(), b.grantable)
		if b.depth == 0 {
			if _, err := tx.ExecContext(ctx, restore); err != nil {
				return fail(fmt.Errorf("keeping %s: %w", privs[0], err))
			}
			continue
		}
		if err := execAll(ctx, tx, "SAVEPOINT pgop_restore"); err != nil {
			return fail(err)
		}
		if err := grantAs(ctx, tx, b.grantor, table, restore); err != nil {
			notRestored = append(notRestored, fmt.Errorf("%s from %q to %s: %w", privs[0], b.grantor.name, b.grantee.render(), err))
			if err := execAll(ctx, tx, "ROLLBACK TO SAVEPOINT pgop_restore"); err != nil {
				return fail(err)
			}
		}
		if err := execAll(ctx, tx, "RELEASE SAVEPOINT pgop_restore"); err != nil {
			return fail(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	if len(notRestored) > 0 {
		return fmt.Errorf("revoked privileges on table %s from %q, but what was passed on from its column privileges "+
			"could not be kept: %w", canonical, grantee, errors.Join(notRestored...))
	}
	return nil
}

func execAll(ctx context.Context, tx *sql.Tx, statements ...string) error {
	for _, s := range statements {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

// grantAs runs grant, a GRANT on the table with OID table, as grantor, so
// that it stays the grantor and the privilege still goes when its own does.
func grantAs(ctx context.Context, tx *sql.Tx, grantor catalogRole, table int64, grant string) error {
	// Naming the table takes USAGE on its schema, which the grantor may have
	// lost since: lend it for the statement.
	var schema string
	var usage bool
	if err := tx.QueryRowContext(ctx, `SELECT n.nspname::text, pg_catalog.has_schema_privilege($2::int8::oid, n.oid, 'USAGE')
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE c.oid = $1::int8::oid`,
		table, grantor.oid).Scan(&schema, &usage); err != nil {
		return err
	}
	statements := []string{"SET LOCAL ROLE " + grantor.render(), grant, "SET LOCAL ROLE NONE"}
	if !usage {
		object := "SCHEMA " + quoteIdent(schema)
		statements = append([]string{buildGrantQuery([]string{PrivilegeUsage}, object, grantor.render(), false)}, statements...)
		statements = append(statements, buildRevokeQuery([]string{PrivilegeUsage}, object, grantor.render(), RevokeMode{}))
	}
	return execAll(ctx, tx, statements...)
}
