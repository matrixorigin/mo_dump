// Copyright 2026 Matrix Origin
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/matrixorigin/mo_dump/internal/catalog"
	"github.com/stretchr/testify/require"
)

// A selection from one database restores into the session's database, and
// its views go there too: no USE, no database in the DROP or the CREATE. A
// view that reads unqualified names in another database cannot follow.
func TestShowDumpViewIntoSession(t *testing.T) {
	for _, tt := range []struct {
		name, create, defaultDatabase string
		lower                         int64
		want, wantErr                 string
	}{
		{name: "unqualified", create: "CREATE VIEW v AS SELECT id FROM person", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT id FROM person"},
		{name: "qualified", create: "CREATE VIEW src.v AS SELECT id FROM person", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT id FROM person"},
		{name: "quoted", create: "CREATE /* c */ VIEW IF NOT EXISTS `src` . `v` AS SELECT 1", defaultDatabase: "src",
			want: "CREATE /* c */ VIEW IF NOT EXISTS  `v` AS SELECT 1"},
		{name: "altered", create: "ALTER VIEW src.v AS SELECT id FROM person", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT id FROM person"},
		{name: "graph", create: "CREATE VIEW src.v AS " + graphTableQuery, defaultDatabase: "src",
			want: "CREATE VIEW v AS " + graphTableQuery},
		{name: "folded_default", create: "CREATE VIEW src.v AS SELECT id FROM person", defaultDatabase: "SRC", lower: 1,
			want: "CREATE VIEW v AS SELECT id FROM person"},
		{name: "other_default_qualified_reads", create: "CREATE VIEW src.v AS SELECT id FROM other.person", defaultDatabase: "other",
			want: "CREATE VIEW v AS SELECT id FROM other.person"},
		// Names of the view's own database move with it, wherever they are.
		{name: "self_qualified", create: "CREATE VIEW src.v AS SELECT id FROM src.person", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT id FROM person"},
		{name: "self_qualified_unqualified_view", create: "CREATE VIEW v AS SELECT id FROM `src` . `person`", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT id FROM  `person`"},
		{name: "self_qualified_everywhere", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH c AS (SELECT id FROM src.person) SELECT src.person.id, 'src.person' AS s /* src.person */ FROM src.person " +
				"JOIN other.t ON src.person.id = other.t.id WHERE src.person.id IN (SELECT id FROM c)",
			want: "CREATE VIEW v AS WITH c AS (SELECT id FROM person) SELECT person.id, 'src.person' AS s /* src.person */ FROM person " +
				"JOIN other.t ON person.id = other.t.id WHERE person.id IN (SELECT id FROM c)"},
		{name: "self_qualified_folded", create: "CREATE VIEW src.v AS SELECT id FROM SRC.person", defaultDatabase: "src", lower: 1,
			want: "CREATE VIEW v AS SELECT id FROM person"},
		{name: "self_qualified_case_sensitive", create: "CREATE VIEW src.v AS SELECT id FROM SRC.person", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT id FROM SRC.person"},
		// An alias spelled like the database qualifies a column; removing it
		// could bind the column elsewhere.
		{name: "alias_named_like_database", create: "CREATE VIEW src.v AS SELECT src.id FROM src.person src", defaultDatabase: "src",
			wantErr: "view src.v: cannot remove database src from its names"},
		{name: "other_default", create: "CREATE VIEW src.v AS SELECT id FROM person", defaultDatabase: "other",
			wantErr: "view src.v resolves unqualified names in database other"},
		{name: "case_sensitive_default", create: "CREATE VIEW src.v AS SELECT id FROM person", defaultDatabase: "SRC",
			wantErr: "view src.v resolves unqualified names in database SRC"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lower := tt.lower
			view := dumpView{
				name: viewName{"src", "v"}, create: tt.create, intoSession: true,
				definition: &viewDefinition{Stmt: tt.create, DefaultDatabase: tt.defaultDatabase, LowerCaseTableNames: &lower},
			}
			var buf bytes.Buffer
			err := showDumpView(sinkOver(&buf), view, viewSQLMode{lowerCaseTableNames: 1})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			got := buf.String()
			require.NotContains(t, got, "USE ")
			require.Contains(t, got, "DROP VIEW IF EXISTS `v`;\n"+tt.want+";")
		})
	}
}

// The reviewed restore: -db src -tbl person,g,v imported into another
// database creates the table, the graph and the view over the graph there.
func TestDumpSelectedGraphTableViewIntoSession(t *testing.T) {
	const (
		table = "CREATE TABLE `person` (\n  `id` int NOT NULL,\n  PRIMARY KEY (`id`)\n)"
		graph = "CREATE PROPERTY GRAPH `g` VERTEX TABLES (`person` KEY (`id`))"
		view  = "CREATE VIEW src.v AS " + graphTableQuery
	)
	mock, output := mockDumpOutput(t)
	mock.ExpectQuery("select datname, dat_type from mo_catalog.mo_database where datname = ?" + dbScopePredicate).WithArgs("src").
		WillReturnRows(sqlmock.NewRows([]string{"datname", "dat_type"}).AddRow("src", ""))
	mock.ExpectQuery("select relname,relkind from mo_catalog.mo_tables where reldatabase = ?"+tablesScopePredicate+hiddenHelpersFor(false)+
		" and relname in (?,?,?)").WithArgs("src", "src", "person", "g", "v").
		WillReturnRows(sqlmock.NewRows([]string{"relname", "relkind"}).
			AddRow("v", catalog.SystemViewRel).AddRow("g", catalog.SystemGraphRel).AddRow("person", catalog.SystemOrdinaryRel))
	mock.ExpectQuery("select relname,viewdef from mo_catalog.mo_tables where reldatabase = ? and relkind = 'v' and account_id = current_account_id() and relname in (?)").WithArgs("src", "v").
		WillReturnRows(sqlmock.NewRows([]string{"relname", "viewdef"}).AddRow("v", viewDefinitionJSON(t, "src", view, "")))
	mock.ExpectQuery("show create property graph `src`.`g`").
		WillReturnRows(sqlmock.NewRows([]string{"Property Graph", "Create Property Graph"}).AddRow("g", graph))
	mock.ExpectQuery("show create table `src`.`person`").
		WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow("person", table))
	mock.ExpectQuery("show property graphs from `src`").
		WillReturnRows(sqlmock.NewRows([]string{"Property_graphs_in_src", "Status"}).AddRow("g", "VALID"))
	mock.ExpectQuery("select * from `src`.`person`").
		WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("INT", int64(0))).AddRow(int64(1)))
	mock.ExpectQuery("select @@lower_case_table_names").WillReturnRows(sqlmock.NewRows([]string{"lower_case_table_names"}).AddRow(1))

	opt := Options{dbs: []string{"src"}, tables: Tables{{Name: "person"}, {Name: "g"}, {Name: "v"}}, netBufferLength: defaultNetBufferLength}
	require.NoError(t, runDumpDataOverStdout(t, &opt, context.Background()))
	require.NoError(t, mock.ExpectationsWereMet())

	data, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	got := string(data)
	require.NotContains(t, got, "USE ")
	require.NotContains(t, got, "`src`.`v`")
	at := 0
	for _, want := range []string{
		table + ";",
		"INSERT INTO `person` VALUES (1);",
		"DROP PROPERTY GRAPH IF EXISTS `g`;",
		graph + ";",
		"DROP VIEW IF EXISTS `v`;",
		"CREATE VIEW v AS " + graphTableQuery + ";",
	} {
		i := strings.Index(got[at:], want)
		require.GreaterOrEqual(t, i, 0, "%q missing or out of order in:\n%s", want, got)
		at += i + len(want)
	}
}

// Servers before JSON_TABLE support accepted json_table as an unquoted name
// and persisted views as written. The current parser reserves the word, so
// the dump quotes it where it is a name and keeps JSON_TABLE( ... ) calls.
func TestViewLegacyJSONTableIdentifier(t *testing.T) {
	for _, tt := range []struct {
		name, create, want string
		refs               []viewName
	}{
		{name: "relation", create: "CREATE VIEW v AS SELECT id FROM json_table",
			want: "CREATE VIEW v AS SELECT id FROM `json_table`", refs: []viewName{{"db", "json_table"}}},
		{name: "column_and_case", create: "CREATE VIEW v AS SELECT Json_Table FROM t",
			want: "CREATE VIEW v AS SELECT `Json_Table` FROM t", refs: []viewName{{"db", "t"}}},
		{name: "with_call", create: "CREATE VIEW v AS SELECT j.x FROM json_table AS s, JSON_TABLE(s.doc, '$[*]' COLUMNS (x INT PATH '$')) AS j",
			want: "CREATE VIEW v AS SELECT j.x FROM `json_table` AS s, JSON_TABLE(s.doc, '$[*]' COLUMNS (x INT PATH '$')) AS j",
			refs: []viewName{{"db", "json_table"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			analysis, err := analyzeDumpView(context.Background(),
				dumpView{name: viewName{"db", "v"}, create: tt.create}, viewSQLMode{lowerCaseTableNames: 1})
			require.NoError(t, err)
			require.Equal(t, tt.want, analysis.create)
			require.Len(t, analysis.references, len(tt.refs))
			for _, ref := range tt.refs {
				require.Contains(t, analysis.references, ref)
			}
		})
	}
	// Other syntax errors are reported as before.
	_, err := analyzeDumpView(context.Background(),
		dumpView{name: viewName{"db", "v"}, create: "CREATE VIEW v AS SELECT FROM json_table"}, viewSQLMode{lowerCaseTableNames: 1})
	require.Error(t, err)
}
