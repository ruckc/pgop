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
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
	"github.com/ruckc/pgop/internal/postgres"
)

// Object grants (spec.schemas[].objectGrants) and default privileges
// (spec.schemas[].defaultPrivileges).
//
// pgop runs GRANT as a superuser, so it could grant on any object in the
// database whatever its owner. It deliberately does not: a Database writer
// may only reach objects that belong to the Cluster's trust domain. An
// object is granted on only when
//
//   - it is in a schema the Database manages (status.createdSchemas; never a
//     system schema),
//   - it does not belong to an extension (pg_depend deptype 'e'; those are
//     granted on through spec.extensions[].grants, with its own rules), and
//   - its owner is a role managed by a Role of the same Cluster (not a
//     superuser), or the operator itself. The database owner and the
//     schema's declared owner count only as such a role: an adopted database
//     can keep a legacy owner no Role manages, and a Database writer can
//     declare any existing role the owner of an existing schema it owns (see
//     reconcileSchemas); neither must reach that role's objects.
//
// Objects the operator owns run with superuser privileges where they act as
// their owner, so the extension-grant rules apply to them: EXECUTE only on
// SQL and PL/pgSQL functions that are not SECURITY DEFINER, table
// privileges only on plain and partitioned tables, and never TRIGGER or
// MAINTAIN (a trigger, or an index expression evaluated by maintenance, on a
// table superuser jobs write to would run code as that superuser). Anything
// else is skipped and reported (reason ObjectGrantSkipped).
//
// Objects are selected by name or with "*" (every object of the kind in the
// schema), resolved by one catalog query per kind and schema on every
// reconcile. The grant engine tracks the result per object and grantee
// (status.managedObjectGrants): an object that is no longer selected (no
// longer listed, or no longer eligible) has the privileges pgop added
// revoked, and one that was dropped is forgotten.
//
// An entry of kind column grants on some columns of the named tables instead
// of the whole table, under the same rules. It is a kind of its own, so that
// an entry whose columns got lost (a null stripped by a client, an older CRD)
// is refused instead of becoming a grant on the whole table. Each column is a target of its
// own, recorded in status.managedColumnGrants; the engine handles both
// ledgers as one.

// Limits.
const (
	// objectGrantLedgerLimit is the most entries status.managedObjectGrants
	// and status.managedColumnGrants hold together (the maxItems of each);
	// defaultPrivilegeLedgerLimit is the maxItems of
	// status.managedDefaultPrivileges.
	objectGrantLedgerLimit      ledgerLimit = 4096
	defaultPrivilegeLedgerLimit ledgerLimit = 2048
	// maxObjectsPerKind is the most objects "*" may select per kind and
	// schema.
	maxObjectsPerKind = 5000
	// maxSkippedExamples is the maxItems of
	// status.objectGrants[].skippedExamples.
	maxSkippedExamples = 5
	// selectAll is the objects entry that selects every object of a kind.
	selectAll = "*"
	// maxIdentityLength is the maxLength of status.managedObjectGrants[].object:
	// longer identities (functions with very many arguments) are skipped.
	maxIdentityLength = 1024
	// objectLedgerByteBudget bounds the estimated size of
	// status.managedObjectGrants and status.managedColumnGrants, well below etcd's object size limit
	// together with the other ledgers.
	objectLedgerByteBudget = 512 * 1024
)

// Routine languages whose functions run with the caller's privileges and
// can be granted on when a superuser owns them.
var invokerSafeLanguages = []string{"sql", "plpgsql"}

// objectKindInfo ties an object grant kind to its PostgreSQL kind and to
// what ALL expands to.
type objectKindInfo struct {
	api postgresv1alpha1.ObjectGrantKind
	pg  postgres.SchemaObjectKind
}

var objectKindInfos = []objectKindInfo{
	{postgresv1alpha1.ObjectGrantTable, postgres.SchemaTable},
	{postgresv1alpha1.ObjectGrantSequence, postgres.SchemaSequence},
	{postgresv1alpha1.ObjectGrantFunction, postgres.SchemaFunction},
	{postgresv1alpha1.ObjectGrantProcedure, postgres.SchemaProcedure},
	{postgresv1alpha1.ObjectGrantType, postgres.SchemaType},
}

// objectKindOf returns the object kind with the API or engine kind k.
func objectKindOf[K postgresv1alpha1.ObjectGrantKind | postgres.ObjectKind](k K) (objectKindInfo, bool) {
	for _, ki := range objectKindInfos {
		if string(ki.api) == string(k) || string(ki.pg) == string(k) {
			return ki, true
		}
	}
	return objectKindInfo{}, false
}

// isRoutine reports whether objects of the kind are functions or procedures.
func (ki objectKindInfo) isRoutine() bool {
	return ki.pg == postgres.SchemaFunction || ki.pg == postgres.SchemaProcedure
}

// normalizeObjectPrivileges validates privileges for objects of kind and
// returns them upper case, with ALL expanded (to every privilege of the kind
// but MAINTAIN), sorted and without duplicates.
func normalizeObjectPrivileges(kind postgres.SchemaObjectKind, privileges []string) ([]string, error) {
	allowed := postgres.SchemaObjectPrivileges[kind]
	if len(privileges) == 0 {
		return nil, fmt.Errorf("no %s privileges given", strings.ToLower(string(kind)))
	}
	var out []string
	for _, p := range privileges {
		u := strings.ToUpper(strings.Join(strings.Fields(p), " "))
		switch {
		case u == postgres.PrivilegeAll || u == allPrivilegesKeyword:
			out = append(out, subtract(allowed, []string{postgres.PrivilegeMaintain})...)
		case slices.Contains(allowed, u):
			out = append(out, u)
		default:
			return nil, fmt.Errorf("invalid %s privilege %q (allowed: %s, ALL)", strings.ToLower(string(kind)), p,
				strings.Join(allowed, ", "))
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// dropMaintain removes MAINTAIN from privs on servers older than
// PostgreSQL 17 and reports whether it did.
func dropMaintain(privs []string, serverVersion int) ([]string, bool) {
	if serverVersion >= postgres.MinMaintainPrivilegeVersion || !slices.Contains(privs, postgres.PrivilegeMaintain) {
		return privs, false
	}
	return slices.DeleteFunc(slices.Clone(privs), func(p string) bool { return p == postgres.PrivilegeMaintain }), true
}

// objectTarget is the ledger target of privileges on one schema object.
func objectTarget(kind postgres.SchemaObjectKind, schema, identity string, oid int64, grantee string) grantTarget {
	return grantTarget{Kind: postgres.ObjectKind(kind), Name: identity, Schema: schema, OID: oid,
		Grantee: postgres.CanonicalGrantee(grantee)}
}

// columnTarget is the ledger target of privileges on one column of a table.
func columnTarget(schema, identity string, oid int64, column string, number int32, grantee string) grantTarget {
	t := objectTarget(postgres.SchemaTable, schema, identity, oid, grantee)
	t.Column, t.ColumnNumber = column, number
	return t
}

// objectKey identifies the object of an object grant target (for a column,
// its table).
func objectKey(t grantTarget) string {
	if t.OID != 0 {
		return fmt.Sprintf("%s|#%d", t.Kind, t.OID)
	}
	return string(t.Kind) + "|" + t.Name
}

// columnKey identifies the column of a column grant target.
func columnKey(t grantTarget) string {
	return fmt.Sprintf("%s|%d", objectKey(t), t.ColumnNumber)
}

// parseRoutineName splits a routine entry of objects into its name and
// argument list: "f(integer, text)" is ("f", "integer, text", true), "f" is
// ("f", "", false).
func parseRoutineName(s string) (name, args string, signature bool) {
	open := strings.IndexByte(s, '(')
	if open <= 0 || !strings.HasSuffix(s, ")") {
		return s, "", false
	}
	return s[:open], s[open+1 : len(s)-1], true
}

// objectGrantClient is the subset of *postgres.Client used to reconcile
// object grants and default privileges (on a connection to the database).
type objectGrantClient interface {
	granteeClient
	RoleExists(ctx context.Context, name string) (bool, error)
	SchemaExists(ctx context.Context, name string) (bool, error)
	CurrentDatabaseOwner(ctx context.Context) (string, error)
	RoleOIDs(ctx context.Context, names []string) (map[string]int64, error)
	ListSchemaObjects(ctx context.Context, schema string, kind postgres.SchemaObjectKind,
		sel postgres.SchemaObjectSelector) ([]postgres.SchemaObject, error)
	ResolveRoutine(ctx context.Context, schema, name, args string) (int64, bool, error)
	ResolveSchemaObject(ctx context.Context, kind postgres.SchemaObjectKind, schema, identity string, oid int64) (string, bool, error)
	GrantOnSchemaObject(ctx context.Context, kind postgres.SchemaObjectKind, schema, identity string, oid int64,
		grantee string, privileges []string, withGrantOption bool) error
	RevokeOnSchemaObject(ctx context.Context, kind postgres.SchemaObjectKind, schema, identity string, oid int64,
		grantee string, privileges []string, mode postgres.RevokeMode) error
	ListTableColumns(ctx context.Context, tables []int64, names []string) (map[int64][]postgres.TableColumn, error)
	ResolveTableColumn(ctx context.Context, table int64, number int32) (string, bool, error)
	GrantOnTableColumn(ctx context.Context, schema, identity string, table int64, column string, number int32,
		grantee string, privileges []string, withGrantOption bool) error
	RevokeOnTableColumn(ctx context.Context, table int64, number int32, grantee string, privileges []string,
		mode postgres.RevokeMode) error
	HeldDefaultPrivileges(ctx context.Context, t postgres.DefaultPrivilegesTarget, grantee string) ([]string, []string, error)
	GrantDefaultPrivileges(ctx context.Context, t postgres.DefaultPrivilegesTarget, grantee string, privileges []string,
		withGrantOption bool) error
	RevokeDefaultPrivileges(ctx context.Context, t postgres.DefaultPrivilegesTarget, grantee string, privileges []string,
		mode postgres.RevokeMode) error
}

var _ objectGrantClient = (*postgres.Client)(nil)

// objectEntry is one spec.schemas[].objectGrants entry, normalized.
type objectEntry struct {
	schema, field   string
	kind            objectKindInfo
	grantee         string
	privileges      []string
	withGrantOption bool
	all             bool
	names           []string
	// columns are the columns granted on, nil for the whole object.
	columns []string
}

// objectGroup is the objects of one kind in one schema the entries select.
type objectGroup struct {
	schema  string
	kind    objectKindInfo
	all     bool
	names   []string
	sigs    map[string]int64 // routine signature -> OID (absent: not found)
	badSigs map[string]bool  // routine signatures the server could not parse
	objects []postgres.SchemaObject
	// columnTables and columnNames are the tables and columns the entries
	// with columns name; columns are those found, by table OID.
	columnTables, columnNames []string
	columns                   map[int64][]postgres.TableColumn
	// failed: the objects or columns could not be listed (or "*" selects too many);
	// the ledger entries of the group are kept as they are.
	failed bool
}

func groupKey(schema string, kind postgres.SchemaObjectKind) string {
	return schema + "|" + string(kind)
}

// objectStats counts the selected objects of one group. granted is filled
// once the grantee policy has been applied.
type objectStats struct {
	granted, skipped map[string]bool
	examples         map[string]string // identity -> why skipped
}

func (s *objectStats) skip(identity, why string) {
	s.skipped[identity] = true
	if _, ok := s.examples[identity]; !ok {
		s.examples[identity] = why
	}
}

// pickExamples returns up to maxSkippedExamples skipped objects with the
// reason, one per distinct reason first (an extension's many members must
// not hide a superuser's SECURITY DEFINER function), then the rest, each in
// object order.
func (s *objectStats) pickExamples() []string {
	ids := slices.Sorted(maps.Keys(s.examples))
	var out []string
	picked := map[string]bool{}
	reasons := map[string]bool{}
	for _, pass := range []bool{true, false} {
		for _, id := range ids {
			if len(out) == maxSkippedExamples {
				return out
			}
			why := s.examples[id]
			if picked[id] || (pass && reasons[why]) {
				continue
			}
			picked[id], reasons[why] = true, true
			out = append(out, id+" "+why)
		}
	}
	return out
}

// objectPlanner works out the desired object grants of one reconcile.
type objectPlanner struct {
	pg            objectGrantClient
	database      *postgresv1alpha1.Database
	checker       *granteeChecker
	serverVersion int

	groups  map[string]*objectGroup
	order   []string // group keys in spec order
	stats   map[string]*objectStats
	desired map[string]privilegeGrant
	objects map[string]postgres.SchemaObject // objectKey -> object
	columns map[string]postgres.TableColumn  // columnKey -> column
	fields  []string
	byField map[string][]string // field -> desired keys

	notFound, refused, unsupported, tooMany []string
	listErrs                                []error
}

// entries normalizes the object grants of the managed schemas.
func (p *objectPlanner) entries(managedSchemas map[string]bool) ([]objectEntry, error) {
	var out []objectEntry
	for _, s := range p.database.Spec.Schemas {
		if !managedSchemas[s.Name] || systemSchemaName(s.Name) || len(s.ObjectGrants) == 0 {
			continue
		}
		field := fmt.Sprintf("schemas[%s].objectGrants", s.Name)
		if slices.Contains(p.fields, field) {
			return nil, fmt.Errorf("schemas: schema %q is listed more than once", s.Name)
		}
		p.fields = append(p.fields, field)
		for i, g := range s.ObjectGrants {
			e, err := p.entry(s.Name, fmt.Sprintf("%s[%d]", field, i), g)
			if err != nil {
				return nil, err
			}
			if len(e.privileges) > 0 {
				e.field = field
				out = append(out, e)
			}
		}
	}
	return out, nil
}

func (p *objectPlanner) entry(schema, at string, g postgresv1alpha1.ObjectGrantSpec) (objectEntry, error) {
	kind := g.Kind
	if kind == postgresv1alpha1.ObjectGrantColumn {
		kind = postgresv1alpha1.ObjectGrantTable // selected, checked and counted like tables
	}
	ki, ok := objectKindOf(kind)
	if !ok {
		return objectEntry{}, fmt.Errorf("%s: unsupported kind %q", at, g.Kind)
	}
	privs, err := normalizeObjectPrivileges(ki.pg, g.Privileges)
	if err != nil {
		return objectEntry{}, fmt.Errorf("%s: %w", at, err)
	}
	if err := checkColumns(g); err != nil {
		return objectEntry{}, fmt.Errorf("%s: %w", at, err)
	}
	grantee := postgres.CanonicalGrantee(g.Role)
	if grantee == postgres.PublicGrantee && g.WithGrantOption {
		return objectEntry{}, fmt.Errorf("%s: the grant option cannot be granted to PUBLIC", at)
	}
	if len(g.Objects) == 0 {
		return objectEntry{}, fmt.Errorf("%s: no objects given", at)
	}
	e := objectEntry{schema: schema, kind: ki, grantee: grantee, withGrantOption: g.WithGrantOption, columns: g.Columns}
	for _, o := range g.Objects {
		if o == selectAll {
			if len(g.Objects) > 1 {
				return objectEntry{}, fmt.Errorf("%s: %q must be the only entry of objects", at, selectAll)
			}
			e.all = true
			continue
		}
		e.names = append(e.names, o)
	}
	var dropped bool
	if e.privileges, dropped = dropMaintain(privs, p.serverVersion); dropped {
		p.unsupported = append(p.unsupported, fmt.Sprintf("%s (%s): MAINTAIN", at, grantee))
	}
	return e, nil
}

// checkColumns checks the columns of an entry (the CRD does too; an entry
// meant for some columns must never end up as a grant on the whole table).
func checkColumns(g postgresv1alpha1.ObjectGrantSpec) error {
	switch {
	case g.Kind != postgresv1alpha1.ObjectGrantColumn && len(g.Columns) == 0:
		return nil
	case g.Kind != postgresv1alpha1.ObjectGrantColumn:
		return errors.New("columns only apply to kind column")
	case len(g.Columns) == 0:
		return errors.New("kind column needs columns (for the whole table use kind table)")
	case slices.Contains(g.Objects, selectAll):
		return fmt.Errorf("columns need named tables: %q cannot be used in objects", selectAll)
	case slices.Contains(g.Columns, selectAll) || slices.Contains(g.Columns, ""):
		return errors.New("columns are named one by one: use kind table to grant on the whole table")
	}
	for _, p := range g.Privileges {
		if !slices.Contains(postgres.ColumnPrivileges, p) {
			return fmt.Errorf("invalid column privilege %q (allowed: %s)", p, strings.Join(postgres.ColumnPrivileges, ", "))
		}
	}
	return nil
}

// group returns the group of the entry's schema and kind, creating it.
func (p *objectPlanner) group(e objectEntry) *objectGroup {
	k := groupKey(e.schema, e.kind.pg)
	g := p.groups[k]
	if g == nil {
		g = &objectGroup{schema: e.schema, kind: e.kind, sigs: map[string]int64{}, badSigs: map[string]bool{}}
		p.groups[k] = g
		p.order = append(p.order, k)
		p.stats[k] = &objectStats{granted: map[string]bool{}, skipped: map[string]bool{}, examples: map[string]string{}}
	}
	return g
}

// list resolves the routine signatures of g and lists its objects with one
// catalog query.
func (p *objectPlanner) list(ctx context.Context, g *objectGroup) {
	sel := postgres.SchemaObjectSelector{All: g.all}
	if g.all {
		sel.Limit = maxObjectsPerKind + 1
	}
	// Signatures are resolved also when "*" lists every object, so a named
	// entry of the same kind and schema still finds its routine.
	for _, n := range slices.Compact(slices.Sorted(slices.Values(g.names))) {
		name, args, sig := parseRoutineName(n)
		if !g.kind.isRoutine() || !sig {
			sel.Names = append(sel.Names, n)
			continue
		}
		oid, found, err := p.pg.ResolveRoutine(ctx, g.schema, name, args)
		if err != nil {
			// A malformed signature (older servers raise an error): reported
			// once, here, not again as a name that matches nothing.
			p.notFound = append(p.notFound, fmt.Sprintf("%s %s in schema %s: %v", g.kind.api, n, g.schema, err))
			g.badSigs[n] = true
			continue
		}
		if found {
			g.sigs[n] = oid
			sel.OIDs = append(sel.OIDs, oid)
		}
	}
	objects, err := p.pg.ListSchemaObjects(ctx, g.schema, g.kind.pg, sel)
	switch {
	case err != nil:
		g.failed = true
		p.listErrs = append(p.listErrs, err)
	case g.all && len(objects) > maxObjectsPerKind:
		g.failed = true
		p.tooMany = append(p.tooMany, fmt.Sprintf("schema %s has more than %d %ss", g.schema, maxObjectsPerKind, g.kind.api))
	default:
		g.objects = objects
		p.listColumns(ctx, g)
	}
}

// listColumns lists the columns the entries of g name, with one catalog
// query (none when no entry names columns).
func (p *objectPlanner) listColumns(ctx context.Context, g *objectGroup) {
	var tables []int64
	named := setOf(g.columnTables)
	for _, o := range g.objects {
		if named[o.Name] {
			tables = append(tables, o.OID)
		}
	}
	if len(tables) == 0 {
		return
	}
	columns, err := p.pg.ListTableColumns(ctx, tables, slices.Compact(slices.Sorted(slices.Values(g.columnNames))))
	if err != nil {
		// Unknown, not absent: nothing of the group is granted or revoked.
		g.failed = true
		p.listErrs = append(p.listErrs, err)
		return
	}
	g.columns = columns
}

// selected returns the objects of g the entry selects, and reports the
// names that match nothing.
func (p *objectPlanner) selected(e objectEntry, g *objectGroup) []postgres.SchemaObject {
	if e.all {
		return g.objects
	}
	var out []postgres.SchemaObject
	for _, n := range e.names {
		_, _, sig := parseRoutineName(n)
		if e.kind.isRoutine() && g.badSigs[n] {
			continue
		}
		before := len(out)
		for _, o := range g.objects {
			if e.kind.isRoutine() && sig {
				if oid, ok := g.sigs[n]; ok && o.OID == oid {
					out = append(out, o)
				}
			} else if o.Name == n {
				out = append(out, o)
			}
		}
		if len(out) == before {
			p.notFound = append(p.notFound, fmt.Sprintf("%s (%s): %s %q does not exist in schema %s",
				e.field, e.grantee, e.kind.api, n, e.schema))
		}
	}
	return out
}

// ownerProblem explains why pgop does not grant on o at all, or returns ""
// when it may. denied lists privileges it does not grant on o.
func (p *objectPlanner) ownerProblem(ctx context.Context, kind objectKindInfo, o postgres.SchemaObject) (
	problem string, denied []string, err error) {
	switch {
	case o.Extension != "":
		return fmt.Sprintf("belongs to the extension %s (grant on it in spec.extensions[].grants)", o.Extension), nil, nil
	case o.OwnerIsSessionUser:
		problem, denied = operatorObjectProblem(kind, o)
		return problem, denied, nil
	case o.OwnerSuperuser:
		return "is owned by the superuser " + o.Owner, nil, nil
	}
	// The database owner counts only as a managed role too: a database a
	// Cluster editor let a Database adopt can keep a legacy owner no Role
	// manages, and its objects must not be opened up by a Database writer.
	managed, err := p.checker.managesRole(ctx, o.Owner)
	if err != nil || managed {
		return "", nil, err
	}
	return fmt.Sprintf("is owned by %s, which is not a role managed by a Role of this Cluster", o.Owner), nil, nil
}

// relkindNames names the relation kinds a table entry selects.
var relkindNames = map[string]string{"v": "view", "m": "materialized view", "f": "foreign table"}

// operatorObjectProblem applies the rules for objects the operator (a
// superuser) owns.
func operatorObjectProblem(kind objectKindInfo, o postgres.SchemaObject) (string, []string) {
	switch {
	case kind.isRoutine() && o.SecurityDefiner:
		return "is a SECURITY DEFINER routine owned by the superuser " + o.Owner, nil
	case kind.isRoutine() && !slices.Contains(invokerSafeLanguages, o.Language):
		return fmt.Sprintf("is written in %s and owned by the superuser %s", o.Language, o.Owner), nil
	case kind.pg == postgres.SchemaTable && relkindNames[o.SubKind] != "":
		return fmt.Sprintf("is a %s owned by the superuser %s", relkindNames[o.SubKind], o.Owner), nil
	case kind.pg == postgres.SchemaTable:
		return "", []string{postgres.PrivilegeMaintain, postgres.PrivilegeTrigger}
	}
	return "", nil
}

// add records what entry e grants on o.
func (p *objectPlanner) add(ctx context.Context, e objectEntry, o postgres.SchemaObject) error {
	st := p.stats[groupKey(e.schema, e.kind.pg)]
	problem, denied, err := p.ownerProblem(ctx, e.kind, o)
	if err != nil {
		return err
	}
	if problem == "" && len(o.Identity) > maxIdentityLength {
		problem = fmt.Sprintf("has a name longer than %d characters, which pgop cannot record", maxIdentityLength)
	}
	privs := e.privileges
	if problem != "" {
		privs = nil // the whole object is skipped
	} else if d := intersect(privs, denied); len(d) > 0 {
		problem = fmt.Sprintf("%s: not granted on a table owned by the superuser %s", strings.Join(d, ", "), o.Owner)
		privs = subtract(privs, d)
	}
	if problem != "" {
		st.skip(o.Identity, problem)
		if !e.all {
			p.refused = append(p.refused, fmt.Sprintf("%s (%s): %s %s", e.field, e.grantee, o.Identity, problem))
		}
	}
	if len(privs) == 0 {
		return nil
	}
	p.objects[objectKey(objectTarget(e.kind.pg, e.schema, o.Identity, o.OID, e.grantee))] = o
	if len(e.columns) == 0 {
		p.want(e, objectTarget(e.kind.pg, e.schema, o.Identity, o.OID, e.grantee), privs)
		return nil
	}
	columns := p.groups[groupKey(e.schema, e.kind.pg)].columns[o.OID]
	for _, name := range e.columns {
		i := slices.IndexFunc(columns, func(c postgres.TableColumn) bool { return c.Name == name })
		if i < 0 {
			p.notFound = append(p.notFound, fmt.Sprintf("%s (%s): table %s has no column %q", e.field, e.grantee, o.Identity, name))
			continue
		}
		t := columnTarget(e.schema, o.Identity, o.OID, name, columns[i].Number, e.grantee)
		p.columns[columnKey(t)] = columns[i]
		p.want(e, t, privs)
	}
	return nil
}

// want records that entry e grants privs on t.
func (p *objectPlanner) want(e objectEntry, t grantTarget, privs []string) {
	d := desiredGrant(t, privs, e.withGrantOption)
	k := t.key()
	if prev, ok := p.desired[k]; ok {
		d = mergeGrant(prev, d)
	} else {
		p.byField[e.field] = append(p.byField[e.field], k)
	}
	p.desired[k] = d
}

// plan works out the desired grants of the managed schemas.
func (p *objectPlanner) plan(ctx context.Context, managedSchemas map[string]bool) error {
	entries, err := p.entries(managedSchemas)
	if err != nil {
		return err
	}
	for _, e := range entries {
		g := p.group(e)
		g.all = g.all || e.all
		g.names = append(g.names, e.names...)
		if len(e.columns) > 0 {
			g.columnTables = append(g.columnTables, e.names...)
			g.columnNames = append(g.columnNames, e.columns...)
		}
	}
	for _, k := range p.order {
		p.list(ctx, p.groups[k])
	}
	for _, e := range entries {
		g := p.groups[groupKey(e.schema, e.kind.pg)]
		if g.failed {
			continue
		}
		for _, o := range p.selected(e, g) {
			if err := p.add(ctx, e, o); err != nil {
				return err
			}
		}
	}
	return nil
}

// status returns status.objectGrants: the counts of the groups listed now
// (granted: objects with at least one grant to an allowed grantee). Groups
// that could not be listed are left out: their counts are unknown.
func (p *objectPlanner) status(desired []privilegeGrant) []postgresv1alpha1.ObjectGrantStatus {
	for _, d := range desired {
		if st := p.stats[groupKey(d.Target.Schema, postgres.SchemaObjectKind(d.Target.Kind))]; st != nil {
			st.granted[d.Target.Name] = true
		}
	}
	var out []postgresv1alpha1.ObjectGrantStatus
	for _, k := range p.order {
		g := p.groups[k]
		if g.failed {
			continue
		}
		st := p.stats[k]
		s := postgresv1alpha1.ObjectGrantStatus{Schema: g.schema, Kind: g.kind.api,
			Granted: int32(len(st.granted)), Skipped: int32(len(st.skipped))}
		s.SkippedExamples = st.pickExamples()
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b postgresv1alpha1.ObjectGrantStatus) int {
		return strings.Compare(a.Schema+"|"+string(a.Kind), b.Schema+"|"+string(b.Kind))
	})
	return out
}

// errs reports what the plan could not apply.
func (p *objectPlanner) errs() []error {
	errs := slices.Clone(p.listErrs)
	if len(p.refused) > 0 {
		errs = append(errs, &conditionError{reason: ReasonObjectGrantSkipped, err: fmt.Errorf(
			"objects not granted on (and privileges pgop granted on them revoked): %s", strings.Join(p.refused, "; "))})
	}
	if len(p.tooMany) > 0 {
		errs = append(errs, &conditionError{reason: ReasonTooManyObjects, err: fmt.Errorf(
			"%q selects at most %d objects per kind and schema; nothing was granted or revoked there: %s",
			selectAll, maxObjectsPerKind, strings.Join(p.tooMany, "; "))})
	}
	if len(p.notFound) > 0 {
		errs = append(errs, &conditionError{reason: ReasonObjectNotFound, err: fmt.Errorf(
			"objects not found (retried; migrations may not have created them yet): %s", strings.Join(p.notFound, "; "))})
	}
	if len(p.unsupported) > 0 {
		errs = append(errs, &conditionError{reason: ReasonUnsupportedServerVersion, err: fmt.Errorf(
			"the MAINTAIN privilege needs PostgreSQL 17 or later: %s", strings.Join(p.unsupported, "; "))})
	}
	return errs
}

// validLedgerSchema reports whether a status ledger entry's schema can be
// one pgop granted in: never empty or a system schema. Every other schema of
// the Database's own PostgreSQL database is the Database's (no other Database
// manages that database), so revoking there only takes back what pgop
// recorded. The status is written by pgop alone; this guards against a
// tampered or corrupted one.
func validLedgerSchema(schema string) bool {
	return schema != "" && !systemSchemaName(schema)
}

// objectLedger converts status.managedObjectGrants and
// status.managedColumnGrants to ledger entries, ignoring entries that cannot
// be pgop's.
func objectLedger(managed []postgresv1alpha1.ManagedObjectGrant, columns []postgresv1alpha1.ManagedColumnGrant) []privilegeGrant {
	out := make([]privilegeGrant, 0, len(managed)+len(columns))
	for _, m := range columns {
		if !validColumnLedgerEntry(m) {
			continue
		}
		out = append(out, privilegeGrant{Target: columnTarget(m.Schema, m.Object, m.OID, m.Column, m.ColumnNumber, m.Role),
			Privileges: m.Privileges, GrantOptions: m.GrantOptions})
	}
	for _, m := range managed {
		ki, ok := objectKindOf(m.Kind)
		if !ok || !validLedgerSchema(m.Schema) || m.Object == "" {
			continue
		}
		out = append(out, privilegeGrant{Target: objectTarget(ki.pg, m.Schema, m.Object, m.OID, m.Role),
			Privileges: m.Privileges, GrantOptions: m.GrantOptions})
	}
	return out
}

// validColumnLedgerEntry reports whether a status.managedColumnGrants entry
// can be one pgop recorded. Without a column number it would name the whole
// table, without an OID no table.
func validColumnLedgerEntry(m postgresv1alpha1.ManagedColumnGrant) bool {
	return validLedgerSchema(m.Schema) && m.OID != 0 && m.ColumnNumber > 0
}

// objectLedgerStatus converts ledger entries to status.managedObjectGrants
// and status.managedColumnGrants.
func objectLedgerStatus(ledger []privilegeGrant) ([]postgresv1alpha1.ManagedObjectGrant, []postgresv1alpha1.ManagedColumnGrant) {
	var out []postgresv1alpha1.ManagedObjectGrant
	var columns []postgresv1alpha1.ManagedColumnGrant
	for _, g := range ledger {
		if t := g.Target; t.ColumnNumber != 0 {
			columns = append(columns, postgresv1alpha1.ManagedColumnGrant{Schema: t.Schema, Object: t.Name, OID: t.OID,
				Column: t.Column, ColumnNumber: t.ColumnNumber, Role: t.Grantee, Privileges: g.Privileges, GrantOptions: g.GrantOptions})
			continue
		}
		ki, ok := objectKindOf(g.Target.Kind)
		if !ok {
			continue
		}
		out = append(out, postgresv1alpha1.ManagedObjectGrant{Schema: g.Target.Schema, Kind: ki.api, Object: g.Target.Name,
			OID: g.Target.OID, Role: g.Target.Grantee, Privileges: g.Privileges, GrantOptions: g.GrantOptions})
	}
	slices.SortFunc(out, func(a, b postgresv1alpha1.ManagedObjectGrant) int {
		return strings.Compare(string(a.Kind)+"|"+a.Object+"|"+a.Role, string(b.Kind)+"|"+b.Object+"|"+b.Role)
	})
	slices.SortFunc(columns, func(a, b postgresv1alpha1.ManagedColumnGrant) int {
		return cmp.Or(strings.Compare(a.Object, b.Object), cmp.Compare(a.OID, b.OID), cmp.Compare(a.ColumnNumber, b.ColumnNumber),
			strings.Compare(a.Role, b.Role))
	})
	return out, columns
}

// objectGrantOps returns the engine ops for object grants. objects and
// columns are the listed ones (their ACLs answer held); oids maps grantees to
// role OIDs.
func objectGrantOps(pg objectGrantClient, objects map[string]postgres.SchemaObject, columns map[string]postgres.TableColumn,
	oids map[string]int64) privilegeOps {
	roleIsGone := roleGone(pg)
	return privilegeOps{
		held: func(_ context.Context, t grantTarget) ([]string, []string, error) {
			oid, known := oids[t.Grantee]
			if !postgres.IsPublic(t.Grantee) && !known {
				return nil, nil, nil
			}
			// Only what is held on the column itself counts for a column, not
			// what the grantee holds on the whole table: the two are tracked
			// apart, so either can go without the other.
			if t.ColumnNumber != 0 {
				privs, grantable := columns[columnKey(t)].Held(oid)
				return privs, grantable, nil
			}
			o, ok := objects[objectKey(t)]
			if !ok {
				return nil, nil, nil
			}
			privs, grantable := o.Held(oid)
			return privs, grantable, nil
		},
		grant: func(ctx context.Context, t grantTarget, privileges []string, withGrantOption bool) error {
			// The OID the owner rules were checked on: a name that now stands
			// for another object is not granted on.
			oid := objects[objectKey(t)].OID
			var err error
			if t.ColumnNumber != 0 {
				err = pg.GrantOnTableColumn(ctx, t.Schema, t.Name, oid, t.Column, t.ColumnNumber, t.Grantee, privileges, withGrantOption)
			} else {
				err = pg.GrantOnSchemaObject(ctx, postgres.SchemaObjectKind(t.Kind), t.Schema, t.Name, oid, t.Grantee,
					privileges, withGrantOption)
			}
			if errors.Is(err, postgres.ErrObjectGone) {
				return nil // dropped meanwhile: forgotten on the next reconcile
			}
			return err
		},
		revoke: func(ctx context.Context, t grantTarget, privileges []string, mode postgres.RevokeMode) error {
			if t.ColumnNumber != 0 {
				return pg.RevokeOnTableColumn(ctx, t.OID, t.ColumnNumber, t.Grantee, privileges, mode)
			}
			return pg.RevokeOnSchemaObject(ctx, postgres.SchemaObjectKind(t.Kind), t.Schema, t.Name, t.OID, t.Grantee,
				privileges, mode)
		},
		gone: func(ctx context.Context, t grantTarget) (bool, error) {
			if gone, err := roleIsGone(ctx, t); err != nil || gone {
				return gone, err
			}
			// Looked up by OID when recorded: a renamed object is still there,
			// a dropped one is gone even if another took its name.
			_, found, err := pg.ResolveSchemaObject(ctx, postgres.SchemaObjectKind(t.Kind), t.Schema, t.Name, t.OID)
			if err != nil || !found || t.ColumnNumber == 0 {
				return !found, err
			}
			_, found, err = pg.ResolveTableColumn(ctx, t.OID, t.ColumnNumber)
			return !found, err
		},
	}
}

// granteeOIDs returns the OIDs of the role grantees of desired (PUBLIC is 0).
func granteeOIDs(ctx context.Context, pg objectGrantClient, desired []privilegeGrant) (map[string]int64, error) {
	var names []string
	for _, d := range desired {
		if !postgres.IsPublic(d.Target.Grantee) && !slices.Contains(names, d.Target.Grantee) {
			names = append(names, d.Target.Grantee)
		}
	}
	if len(names) == 0 {
		return map[string]int64{}, nil
	}
	return pg.RoleOIDs(ctx, names)
}

// reconcileObjectGrants brings the privileges on schema objects to the state
// declared by spec.schemas[].objectGrants and records what pgop added in
// database.Status.ManagedObjectGrants and ManagedColumnGrants and the counts in
// database.Status.ObjectGrants (the caller persists the status).
// managedSchemas are the schemas the Database manages (see reconcileSchemas).
func reconcileObjectGrants(ctx context.Context, pg objectGrantClient, database *postgresv1alpha1.Database,
	managedSchemas map[string]bool, serverVersion int, checker *granteeChecker, save statusSaver) error {
	p := &objectPlanner{pg: pg, database: database, checker: checker, serverVersion: serverVersion,
		groups: map[string]*objectGroup{}, stats: map[string]*objectStats{},
		desired: map[string]privilegeGrant{}, objects: map[string]postgres.SchemaObject{},
		columns: map[string]postgres.TableColumn{}, byField: map[string][]string{}}
	if err := p.plan(ctx, managedSchemas); err != nil {
		return err
	}
	kept, managed, err := p.splitLedger(ctx)
	if err != nil {
		return err
	}
	record := func(ledger []privilegeGrant) {
		m := map[string]privilegeGrant{}
		for _, g := range slices.Concat(ledger, kept) {
			m[g.key()] = g
		}
		database.Status.ManagedObjectGrants, database.Status.ManagedColumnGrants = objectLedgerStatus(sortedGrants(m))
	}

	held := &grantFilter{checker: checker}
	var desired []privilegeGrant
	for _, field := range p.fields {
		list := make([]privilegeGrant, 0, len(p.byField[field]))
		for _, k := range p.byField[field] {
			list = append(list, p.desired[k])
		}
		allowed, err := held.filter(ctx, field, list)
		if err != nil {
			return err
		}
		desired = append(desired, allowed...)
	}
	database.Status.ObjectGrants = p.status(desired)
	errs := p.errs()
	if over := overBudget(desired, managed, kept); over != nil {
		// Grant nothing new; what is tracked is still revoked when removed.
		errs = append(errs, over)
		desired = slices.DeleteFunc(desired, func(d privilegeGrant) bool {
			return !slices.ContainsFunc(managed, func(m privilegeGrant) bool { return m.key() == d.key() })
		})
	}
	if len(desired) > 0 || len(managed) > 0 {
		oids, err := granteeOIDs(ctx, pg, desired)
		if err != nil {
			return err
		}
		persist := func(ctx context.Context, ledger []privilegeGrant) error {
			record(refreshIdentities(ledger, desired))
			if save == nil {
				return nil
			}
			return save(ctx)
		}
		after, err := applyPrivilegeGrants(ctx, desired, managed, objectGrantOps(pg, p.objects, p.columns, oids),
			max(objectGrantLedgerLimit-ledgerLimit(len(kept)), 1), persist)
		record(refreshIdentities(after, desired))
		errs = append([]error{err}, errs...)
	}
	return errors.Join(append(errs, held.err())...)
}

// splitLedger splits status.managedObjectGrants and managedColumnGrants into the entries to leave
// alone (kept) and those the engine reconciles (managed). Entries of groups
// that could not be listed are kept, since their objects are unknown, unless
// the grantee policy no longer allows the grantee: what pgop granted a
// refused, missing or paused grantee is always revoked.
func (p *objectPlanner) splitLedger(ctx context.Context) (kept, managed []privilegeGrant, err error) {
	for _, g := range objectLedger(p.database.Status.ManagedObjectGrants, p.database.Status.ManagedColumnGrants) {
		gr := p.groups[groupKey(g.Target.Schema, postgres.SchemaObjectKind(g.Target.Kind))]
		if gr == nil || !gr.failed {
			managed = append(managed, g)
			continue
		}
		res, err := p.checker.check(ctx, g.Target.Grantee)
		if err != nil {
			return nil, nil, err
		}
		if res.verdict == granteeAllowed {
			kept = append(kept, g)
		} else {
			managed = append(managed, g)
		}
	}
	return kept, managed, nil
}

// refreshIdentities sets the identity of ledger entries to the current one
// of the desired grant with the same key (an object or column renamed since pgop
// recorded it keeps its entry, found by OID).
func refreshIdentities(ledger, desired []privilegeGrant) []privilegeGrant {
	names := make(map[string]grantTarget, len(desired))
	for _, d := range desired {
		names[d.key()] = d.Target
	}
	for i, g := range ledger {
		if t, ok := names[g.key()]; ok {
			ledger[i].Target.Name, ledger[i].Target.Schema, ledger[i].Target.Column = t.Name, t.Schema, t.Column
		}
	}
	return ledger
}

// ledgerEntryBytes estimates the size of one status.managedObjectGrants or
// status.managedColumnGrants entry in JSON.
func ledgerEntryBytes(g privilegeGrant) int {
	n := 96 + len(g.Target.Schema) + len(g.Target.Name) + len(g.Target.Grantee)
	if g.Target.ColumnNumber != 0 {
		n += 32 + len(g.Target.Column)
	}
	for _, p := range slices.Concat(g.Privileges, g.GrantOptions) {
		n += len(p) + 3
	}
	return n
}

// overBudget returns a TooManyGrants error when the ledger could grow past
// objectLedgerByteBudget with the declared grants (each estimated with all
// its privileges), nil otherwise.
func overBudget(desired, managed, kept []privilegeGrant) error {
	seen := map[string]bool{}
	total := 0
	for _, g := range slices.Concat(managed, kept, desired) {
		if seen[g.key()] {
			continue
		}
		seen[g.key()] = true
		total += ledgerEntryBytes(g)
	}
	if total <= objectLedgerByteBudget {
		return nil
	}
	return &conditionError{reason: ReasonTooManyGrants, err: fmt.Errorf(
		"the object grants declared and those pgop still tracks would need about %d KiB of status; pgop records at "+
			"most %d KiB. Nothing new was granted (removed grants are still revoked): grant to fewer roles or "+
			"objects, for example to one group role", total/1024, objectLedgerByteBudget/1024)}
}

// setObjectGrantsCondition sets the ObjectGrantsComplete condition from
// status.objectGrants (removed when the Database has no object grants).
func setObjectGrantsCondition(database *postgresv1alpha1.Database) {
	if len(database.Status.ObjectGrants) == 0 {
		meta.RemoveStatusCondition(&database.Status.Conditions, ConditionTypeObjectGrantsComplete)
		return
	}
	var skipped []string
	total := 0
	for _, s := range database.Status.ObjectGrants {
		if s.Skipped == 0 {
			continue
		}
		total += int(s.Skipped)
		skipped = append(skipped, fmt.Sprintf("%d %s(s) in schema %s (%s)", s.Skipped, s.Kind, s.Schema,
			strings.Join(s.SkippedExamples, "; ")))
	}
	c := metav1.Condition{Type: ConditionTypeObjectGrantsComplete, Status: metav1.ConditionTrue,
		ObservedGeneration: database.Generation, Reason: ReasonAllObjectsGranted,
		Message: "every object the object grants select is granted on"}
	if total > 0 {
		c.Status = metav1.ConditionFalse
		c.Reason = ReasonObjectGrantSkipped
		c.Message = fmt.Sprintf("%d selected objects are not granted on (their owner is not in the Cluster's trust "+
			"domain, they belong to an extension, or they act with superuser privileges): %s", total,
			strings.Join(skipped, "; "))
	}
	meta.SetStatusCondition(&database.Status.Conditions, c)
}

// defaultKindInfo ties a default privilege kind to its PostgreSQL kind.
type defaultKindInfo struct {
	api    postgresv1alpha1.DefaultPrivilegeKind
	pg     postgres.DefaultObjectKind
	object postgres.SchemaObjectKind
}

var defaultKindInfos = []defaultKindInfo{
	{postgresv1alpha1.DefaultPrivilegeTable, postgres.DefaultTables, postgres.SchemaTable},
	{postgresv1alpha1.DefaultPrivilegeSequence, postgres.DefaultSequences, postgres.SchemaSequence},
	{postgresv1alpha1.DefaultPrivilegeFunction, postgres.DefaultFunctions, postgres.SchemaFunction},
	{postgresv1alpha1.DefaultPrivilegeType, postgres.DefaultTypes, postgres.SchemaType},
}

// engine is the engine kind of the default privileges.
func (ki defaultKindInfo) engine() postgres.ObjectKind {
	return postgres.ObjectKind("DEFAULT " + string(ki.pg))
}

// defaultKindOf returns the default privilege kind with the API or engine
// kind k.
func defaultKindOf[K postgresv1alpha1.DefaultPrivilegeKind | postgres.ObjectKind](k K) (defaultKindInfo, bool) {
	for _, ki := range defaultKindInfos {
		if string(ki.api) == string(k) || string(ki.engine()) == string(k) {
			return ki, true
		}
	}
	return defaultKindInfo{}, false
}

// defaultTarget is the ledger target of default privileges.
func defaultTarget(ki defaultKindInfo, schema, forRole, grantee string) grantTarget {
	return grantTarget{Kind: ki.engine(), Name: schema, ForRole: forRole, Grantee: postgres.CanonicalGrantee(grantee)}
}

// pgTarget returns the PostgreSQL default privileges a target names.
func defaultPGTarget(t grantTarget) (postgres.DefaultPrivilegesTarget, error) {
	ki, ok := defaultKindOf(t.Kind)
	if !ok {
		return postgres.DefaultPrivilegesTarget{}, fmt.Errorf("unsupported default privilege kind %q", t.Kind)
	}
	return postgres.DefaultPrivilegesTarget{ForRole: t.ForRole, Schema: t.Name, Kind: ki.pg}, nil
}

// desiredDefaultPrivileges converts spec.schemas[].defaultPrivileges of the
// managed schemas to privilege grants, grouped by spec field.
func desiredDefaultPrivileges(database *postgresv1alpha1.Database, managedSchemas map[string]bool, serverVersion int) (
	fields []string, grants map[string][]privilegeGrant, unsupported []string, err error) {
	grants = map[string][]privilegeGrant{}
	seen := map[string]bool{}
	for _, s := range database.Spec.Schemas {
		if !managedSchemas[s.Name] || systemSchemaName(s.Name) || len(s.DefaultPrivileges) == 0 {
			continue
		}
		field := fmt.Sprintf("schemas[%s].defaultPrivileges", s.Name)
		if _, dup := grants[field]; dup {
			return nil, nil, nil, fmt.Errorf("schemas: schema %q is listed more than once", s.Name)
		}
		fields = append(fields, field)
		var list []privilegeGrant
		for _, d := range s.DefaultPrivileges {
			ki, ok := defaultKindOf(d.Kind)
			if !ok {
				return nil, nil, nil, fmt.Errorf("%s: unsupported kind %q", field, d.Kind)
			}
			privs, err := normalizeObjectPrivileges(ki.object, d.Privileges)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("%s[%s/%s]: %w", field, d.ForRole, d.Role, err)
			}
			t := defaultTarget(ki, s.Name, d.ForRole, d.Role)
			if seen[t.key()] {
				return nil, nil, nil, fmt.Errorf("%s: forRole %q, role %q and kind %s are listed more than once",
					field, d.ForRole, t.Grantee, d.Kind)
			}
			seen[t.key()] = true
			if t.Grantee == postgres.PublicGrantee && d.WithGrantOption {
				return nil, nil, nil, fmt.Errorf("%s[%s/PUBLIC]: the grant option cannot be granted to PUBLIC", field, d.ForRole)
			}
			var dropped bool
			if privs, dropped = dropMaintain(privs, serverVersion); dropped {
				unsupported = append(unsupported, fmt.Sprintf("%s[%s/%s]: MAINTAIN", field, d.ForRole, t.Grantee))
			}
			if len(privs) > 0 {
				list = append(list, desiredGrant(t, privs, d.WithGrantOption))
			}
		}
		grants[field] = list
	}
	return fields, grants, unsupported, nil
}

// forRoleFilter holds back default privileges whose forRole is not allowed.
type forRoleFilter struct {
	checker                  *granteeChecker
	refused, missing, paused []string
}

func (f *forRoleFilter) filter(ctx context.Context, field string, desired []privilegeGrant) ([]privilegeGrant, error) {
	out := make([]privilegeGrant, 0, len(desired))
	for _, g := range desired {
		res, err := f.checker.checkForRole(ctx, g.Target.ForRole)
		if err != nil {
			return nil, err
		}
		switch res.verdict {
		case granteeAllowed:
			out = append(out, g)
		case granteeMissing:
			f.missing = append(f.missing, fmt.Sprintf("%s: forRole %q does not exist yet", field, g.Target.ForRole))
		case granteePaused:
			f.paused = append(f.paused, fmt.Sprintf("%s: default privileges for %s are paused: the Role is being deleted",
				field, g.Target.ForRole))
		case granteeRefused:
			f.refused = append(f.refused, fmt.Sprintf("%s: forRole %s %s", field, g.Target.ForRole, res.problem))
		}
	}
	return out, nil
}

func (f *forRoleFilter) err() error {
	var errs []error
	if len(f.refused) > 0 {
		errs = append(errs, &conditionError{reason: ReasonDefaultPrivilegeNotAllowed, err: fmt.Errorf(
			"default privileges not applied (and removed if pgop set them): %s", strings.Join(f.refused, "; "))})
	}
	for _, m := range [][]string{f.missing, f.paused} {
		if len(m) > 0 {
			errs = append(errs, errors.New(strings.Join(m, "; ")))
		}
	}
	return errors.Join(errs...)
}

// defaultLedger converts status.managedDefaultPrivileges to ledger entries.
func defaultLedger(managed []postgresv1alpha1.ManagedDefaultPrivilege) []privilegeGrant {
	out := make([]privilegeGrant, 0, len(managed))
	for _, m := range managed {
		ki, ok := defaultKindOf(m.Kind)
		if !ok || !validLedgerSchema(m.Schema) || m.ForRole == "" {
			continue
		}
		out = append(out, privilegeGrant{Target: defaultTarget(ki, m.Schema, m.ForRole, m.Role),
			Privileges: m.Privileges, GrantOptions: m.GrantOptions})
	}
	return out
}

// defaultLedgerStatus converts ledger entries to
// status.managedDefaultPrivileges.
func defaultLedgerStatus(ledger []privilegeGrant) []postgresv1alpha1.ManagedDefaultPrivilege {
	if len(ledger) == 0 {
		return nil
	}
	out := make([]postgresv1alpha1.ManagedDefaultPrivilege, 0, len(ledger))
	for _, g := range ledger {
		ki, ok := defaultKindOf(g.Target.Kind)
		if !ok {
			continue
		}
		out = append(out, postgresv1alpha1.ManagedDefaultPrivilege{Schema: g.Target.Name, ForRole: g.Target.ForRole,
			Kind: ki.api, Role: g.Target.Grantee, Privileges: g.Privileges, GrantOptions: g.GrantOptions})
	}
	return out
}

// defaultPrivilegeOps returns the engine ops for default privileges.
func defaultPrivilegeOps(pg objectGrantClient) privilegeOps {
	roleIsGone := roleGone(pg)
	return privilegeOps{
		held: func(ctx context.Context, t grantTarget) ([]string, []string, error) {
			dt, err := defaultPGTarget(t)
			if err != nil {
				return nil, nil, err
			}
			return pg.HeldDefaultPrivileges(ctx, dt, t.Grantee)
		},
		grant: func(ctx context.Context, t grantTarget, privileges []string, withGrantOption bool) error {
			dt, err := defaultPGTarget(t)
			if err != nil {
				return err
			}
			return pg.GrantDefaultPrivileges(ctx, dt, t.Grantee, privileges, withGrantOption)
		},
		revoke: func(ctx context.Context, t grantTarget, privileges []string, mode postgres.RevokeMode) error {
			dt, err := defaultPGTarget(t)
			if err != nil {
				return err
			}
			return pg.RevokeDefaultPrivileges(ctx, dt, t.Grantee, privileges, mode)
		},
		gone: func(ctx context.Context, t grantTarget) (bool, error) {
			if exists, err := pg.SchemaExists(ctx, t.Name); err != nil || !exists {
				return !exists, err
			}
			if exists, err := pg.RoleExists(ctx, t.ForRole); err != nil || !exists {
				return !exists, err
			}
			return roleIsGone(ctx, t)
		},
	}
}

// reconcileDefaultPrivileges brings the default privileges to the state
// declared by spec.schemas[].defaultPrivileges and records what pgop added in
// database.Status.ManagedDefaultPrivileges (the caller persists the status).
func reconcileDefaultPrivileges(ctx context.Context, pg objectGrantClient, database *postgresv1alpha1.Database,
	managedSchemas map[string]bool, serverVersion int, checker *granteeChecker, save statusSaver) error {
	fields, all, unsupported, err := desiredDefaultPrivileges(database, managedSchemas, serverVersion)
	if err != nil {
		return err
	}
	managed := defaultLedger(database.Status.ManagedDefaultPrivileges)
	if len(fields) == 0 && len(managed) == 0 {
		return nil
	}
	forRoles := &forRoleFilter{checker: checker}
	held := &grantFilter{checker: checker}
	var desired []privilegeGrant
	for _, field := range fields {
		allowed, err := forRoles.filter(ctx, field, all[field])
		if err != nil {
			return err
		}
		if allowed, err = held.filter(ctx, field, allowed); err != nil {
			return err
		}
		desired = append(desired, allowed...)
	}
	persist := func(ctx context.Context, ledger []privilegeGrant) error {
		database.Status.ManagedDefaultPrivileges = defaultLedgerStatus(ledger)
		if save == nil {
			return nil
		}
		return save(ctx)
	}
	after, err := applyPrivilegeGrants(ctx, desired, managed, defaultPrivilegeOps(pg), defaultPrivilegeLedgerLimit, persist)
	database.Status.ManagedDefaultPrivileges = defaultLedgerStatus(after)
	errs := []error{err, forRoles.err(), held.err()}
	if len(unsupported) > 0 {
		errs = append(errs, &conditionError{reason: ReasonUnsupportedServerVersion, err: fmt.Errorf(
			"the MAINTAIN privilege needs PostgreSQL 17 or later: %s", strings.Join(unsupported, "; "))})
	}
	return errors.Join(errs...)
}

// hasObjectAccess reports whether the Database declares or tracks object
// grants or default privileges.
func hasObjectAccess(database *postgresv1alpha1.Database) bool {
	if len(database.Status.ManagedObjectGrants) > 0 || len(database.Status.ManagedColumnGrants) > 0 ||
		len(database.Status.ManagedDefaultPrivileges) > 0 {
		return true
	}
	return slices.ContainsFunc(database.Spec.Schemas, func(s postgresv1alpha1.SchemaSpec) bool {
		return len(s.ObjectGrants) > 0 || len(s.DefaultPrivileges) > 0
	})
}

// reconcileObjectAccess runs reconcileObjectGrants and
// reconcileDefaultPrivileges on a connection to the database and sets the
// ObjectGrantsComplete condition.
func reconcileObjectAccess(ctx context.Context, pg objectGrantClient, version func(context.Context) (int, error),
	database *postgresv1alpha1.Database, managedSchemas []string, checker *granteeChecker, save statusSaver) error {
	defer setObjectGrantsCondition(database)
	if !hasObjectAccess(database) {
		database.Status.ObjectGrants = nil
		return nil
	}
	serverVersion, err := version(ctx)
	if err != nil {
		return err
	}
	schemas := setOf(managedSchemas)
	err = errors.Join(
		reconcileObjectGrants(ctx, pg, database, schemas, serverVersion, checker, save),
		reconcileDefaultPrivileges(ctx, pg, database, schemas, serverVersion, checker, save),
	)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Failed to reconcile object grants or default privileges")
	}
	return err
}

// objectAccessNames reports whether spec.schemas[].objectGrants or
// defaultPrivileges name the PostgreSQL role pgName (as grantee or forRole).
func objectAccessNames(database *postgresv1alpha1.Database, pgName string) bool {
	return slices.ContainsFunc(database.Spec.Schemas, func(s postgresv1alpha1.SchemaSpec) bool {
		return slices.ContainsFunc(s.ObjectGrants, func(g postgresv1alpha1.ObjectGrantSpec) bool { return g.Role == pgName }) ||
			slices.ContainsFunc(s.DefaultPrivileges, func(d postgresv1alpha1.DefaultPrivilegeSpec) bool {
				return d.Role == pgName || d.ForRole == pgName
			})
	})
}
