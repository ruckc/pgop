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
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"testing"

	_ "github.com/lib/pq"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
	"github.com/ruckc/pgop/internal/postgres"
)

// TestMemberSchemaGrantsIntegration checks, with the fixture extension
// pgop_mem of testdata/extensions (untrusted, installed in pg_catalog, its
// script creates the schema pgop_mem_s, as pg_cron's creates cron; installed
// as for TestExtensionFixturesIntegration), that extensions[].grants[].schema
// lands on the schema the script created, USAGE only.
//
// It runs only when PGOP_TEST_PGHOST is set and the fixture is available.
func TestMemberSchemaGrantsIntegration(t *testing.T) {
	host := os.Getenv("PGOP_TEST_PGHOST")
	if host == "" {
		t.Skip("PGOP_TEST_PGHOST not set")
	}
	port, err := strconv.Atoi(os.Getenv("PGOP_TEST_PGPORT"))
	if err != nil {
		t.Fatalf("PGOP_TEST_PGPORT: %v", err)
	}
	user, password := os.Getenv("PGOP_TEST_PGUSER"), os.Getenv("PGOP_TEST_PGPASSWORD")
	ctx := context.Background()
	const db, owner, app = "pgop_mem_test", "mem_owner", "mem_app"
	open := func(database string) *sql.DB {
		conn, err := sql.Open("postgres", fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=disable",
			host, port, user, password, database))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	admin := open("postgres")
	var fixtures int
	if err := admin.QueryRowContext(ctx, `SELECT count(*) FROM pg_available_extensions WHERE name = 'pgop_mem'`).
		Scan(&fixtures); err != nil {
		t.Fatal(err)
	}
	if fixtures != 1 {
		t.Skip("the fixture extensions of testdata/extensions are not installed on the server")
	}
	cleanup := func() {
		_, _ = admin.ExecContext(ctx, `DROP DATABASE IF EXISTS `+db+` WITH (FORCE)`)
		_, _ = admin.ExecContext(ctx, `DROP ROLE IF EXISTS `+app)
		_, _ = admin.ExecContext(ctx, `DROP ROLE IF EXISTS `+owner)
	}
	cleanup()
	t.Cleanup(cleanup)
	setup := &extIT{t: t, ctx: ctx, conn: admin}
	setup.exec(`CREATE ROLE ` + owner)
	setup.exec(`CREATE ROLE ` + app)
	setup.exec(`CREATE DATABASE ` + db + ` OWNER ` + owner)
	pg, err := postgres.NewClient(postgres.ConnectionConfig{Host: host, Port: int32(port), User: user, Password: password, Database: db})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pg.Close() }()
	version, err := pg.ServerVersionNum(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy := &postgresv1alpha1.RolePolicySpec{AllowedExistingRoles: []string{app, owner},
		AllowedExtensions: []string{"pgop_mem"}}
	it := &extIT{t: t, ctx: ctx, conn: open(db), pg: pg, version: version, database: &postgresv1alpha1.Database{},
		policy: policy, checker: &granteeChecker{pg: pg, policy: policy}}
	has := func(object, privilege string) bool {
		t.Helper()
		return it.query(`SELECT has_schema_privilege('`+app+`', '`+object+`', '`+privilege+`')::text`) == strconv.FormatBool(true)
	}

	t.Log("USAGE lands on the schema the script created, not on pg_catalog")
	it.database.Spec.Extensions = []postgresv1alpha1.ExtensionSpec{{Name: "pgop_mem",
		Grants: []postgresv1alpha1.ExtensionGrantSpec{{Role: app, Schema: []string{postgres.PrivilegeUsage}}}}}
	it.mustReconcile()
	if !has("pgop_mem_s", postgres.PrivilegeUsage) || has("pg_catalog", postgres.PrivilegeCreate) {
		t.Fatal("USAGE not on pgop_mem_s, or CREATE on pg_catalog")
	}
	if got := it.database.Status.ManagedExtensionGrants; len(got) != 1 || got[0].Schema != "pgop_mem_s" {
		t.Fatalf("ledger %+v", got)
	}
	if it.query(`SELECT has_table_privilege('`+app+`', 'pgop_mem_s.job', 'SELECT')::text`) != strconv.FormatBool(true) {
		t.Error("USAGE did not expose what the script granted PUBLIC")
	}

	t.Log("CREATE on it is refused")
	it.database.Spec.Extensions[0].Grants[0].Schema = []string{postgres.PrivilegeUsage, postgres.PrivilegeCreate}
	it.wantReason(ReasonExtensionGrantNotAllowed, "CREATE on pgop_mem_s")
	if has("pgop_mem_s", postgres.PrivilegeCreate) {
		t.Fatal("CREATE granted on pgop_mem_s")
	}

	t.Log("removing the grant revokes USAGE")
	it.database.Spec.Extensions[0].Grants = nil
	it.mustReconcile()
	if has("pgop_mem_s", postgres.PrivilegeUsage) {
		t.Fatal("USAGE still granted")
	}
}
