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
	"slices"
	"strings"
	"testing"
)

const columnsTestTable = "app.t"

func TestBuildColumnPrivilegesQuery(t *testing.T) {
	tests := []struct {
		grant   bool
		column  string
		grantee string
		privs   []string
		wgo     bool
		mode    RevokeMode
		want    string
	}{
		{true, "id", "app_ro", []string{PrivilegeSelect}, false, RevokeMode{}, `GRANT SELECT ("id") ON TABLE app.users TO "app_ro"`},
		{true, `a") ON TABLE x TO y; --`, testPublic, []string{"select", PrivilegeUpdate}, false, RevokeMode{},
			`GRANT SELECT ("a"") ON TABLE x TO y; --"), UPDATE ("a"") ON TABLE x TO y; --") ON TABLE app.users TO PUBLIC`},
		{true, "id", "a", []string{PrivilegeReferences}, true, RevokeMode{},
			`GRANT REFERENCES ("id") ON TABLE app.users TO "a" WITH GRANT OPTION`},
		{false, "Id", "a", []string{PrivilegeInsert}, false, RevokeMode{GrantOptionOnly: true, Cascade: true},
			`REVOKE GRANT OPTION FOR INSERT ("Id") ON TABLE app.users FROM "a" CASCADE`},
	}
	for _, tt := range tests {
		got, err := buildColumnPrivilegesQuery(tt.grant, "app.users", tt.column, tt.grantee, tt.privs, tt.wgo, tt.mode)
		if err != nil || got != tt.want {
			t.Errorf("got %q, %v; want %q", got, err, tt.want)
		}
	}
	for name, tc := range map[string]struct {
		table, column, grantee string
		privs                  []string
		wgo                    bool
	}{
		"table-only privilege":     {columnsTestTable, "id", "a", []string{PrivilegeDelete}, false},
		"ALL":                      {columnsTestTable, "id", "a", []string{PrivilegeAll}, false},
		"no privileges":            {columnsTestTable, "id", "a", nil, false},
		"no column":                {columnsTestTable, "", "a", []string{PrivilegeSelect}, false},
		"no table":                 {"", "id", "a", []string{PrivilegeSelect}, false},
		"none as grantee":          {columnsTestTable, "id", roleNone, []string{PrivilegeSelect}, false},
		"PUBLIC with grant option": {columnsTestTable, "id", PublicGrantee, []string{PrivilegeSelect}, true},
	} {
		if q, err := buildColumnPrivilegesQuery(true, tc.table, tc.column, tc.grantee, tc.privs, tc.wgo, RevokeMode{}); err == nil {
			t.Errorf("%s: built %q", name, q)
		}
	}
}

func TestTableColumnsQueryUsesBindParameters(t *testing.T) {
	for _, part := range []string{"ANY($1::oid[])", "ANY($2)", "a.attnum > 0", "NOT a.attisdropped"} {
		if !strings.Contains(tableColumnsQuery, part) {
			t.Errorf("%q not in %s", part, tableColumnsQuery)
		}
	}
}

func TestTableColumnHeld(t *testing.T) {
	c := TableColumn{OwnerOID: 10, ACL: []ACLItem{
		{Grantee: 20, Privilege: PrivilegeUpdate, Grantable: true}, {Grantee: 20, Privilege: PrivilegeSelect}}}
	if p, g := c.Held(20); !slices.Equal(p, []string{PrivilegeSelect, PrivilegeUpdate}) || !slices.Equal(g, []string{PrivilegeUpdate}) {
		t.Errorf("grantee: %v %v", p, g)
	}
	if p, g := (TableColumn{}).Held(0); p != nil || g != nil {
		t.Errorf("PUBLIC: %v %v", p, g)
	}
}
