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
	"context"
	"os"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/matrixorigin/mo_dump/internal/catalog"
	"github.com/stretchr/testify/require"
)

const graphTableQuery = "SELECT id FROM GRAPH_TABLE(g MATCH (p IS person) COLUMNS (p.id AS id))"

// GRAPH_TABLE names its graph without a database; the server binds it in the
// view's default database. Element labels are not relations, and a subquery
// inside the pattern still orders the view after the views it reads.
func TestViewReferencesGraphTable(t *testing.T) {
	for _, tt := range []struct {
		name, query string
		refs        []viewName
	}{
		{"graph", graphTableQuery, []viewName{{"db", "g"}}},
		{"graph_case", "SELECT id FROM GRAPH_TABLE(G MATCH (p IS Person) COLUMNS (p.id AS id))", []viewName{{"db", "g"}}},
		{"pattern_subquery", "SELECT id FROM GRAPH_TABLE(g MATCH (p IS person) WHERE p.id IN (SELECT id FROM other.w) COLUMNS (p.id AS id))",
			[]viewName{{"db", "g"}, {"other", "w"}}},
		{"columns_subquery", "SELECT id FROM GRAPH_TABLE(g MATCH (p IS person)-[k IS knows]->(q IS person) COLUMNS ((SELECT max(id) FROM w) AS id))",
			[]viewName{{"db", "g"}, {"db", "w"}}},
		{"joined", "SELECT * FROM other.t JOIN GRAPH_TABLE(g MATCH (p IS person) COLUMNS (p.id AS id)) AS x ON true",
			[]viewName{{"db", "g"}, {"other", "t"}}},
		// Patterns of later MatrixOne versions: edges without a label, the
		// short form of an edge, several paths, quantifiers, and a path
		// variable read by PATH_LENGTH. Labels, variables and quantifiers
		// name no relation.
		{"unlabeled_edge", "SELECT * FROM GRAPH_TABLE(g MATCH (a IS person)-[e]->(b) COLUMNS (b.id AS id))", []viewName{{"db", "g"}}},
		{"abbreviated_edge", "SELECT * FROM GRAPH_TABLE(g MATCH (a IS person)->(b)<-(c) COLUMNS (c.id AS id))", []viewName{{"db", "g"}}},
		{"several_paths", "SELECT * FROM GRAPH_TABLE(g MATCH (a IS person)->(m), (m)<-(b IS person WHERE b.id IN (SELECT id FROM other.w)) COLUMNS (m.id AS id))",
			[]viewName{{"db", "g"}, {"other", "w"}}},
		{"bounded_quantifier", "SELECT * FROM GRAPH_TABLE(g MATCH (a IS person)-[e IS knows WHERE e.since > (SELECT min(y) FROM w)]->{1,3}(b IS person) COLUMNS (b.id AS id))",
			[]viewName{{"db", "g"}, {"db", "w"}}},
		{"path_length", "SELECT * FROM GRAPH_TABLE(g MATCH p = (a IS person)-[IS knows]->{1,3}(b IS person) COLUMNS (b.id AS id, PATH_LENGTH(p) AS n))",
			[]viewName{{"db", "g"}}},
		{"any_shortest", "SELECT * FROM GRAPH_TABLE(g MATCH p = ANY SHORTEST (a IS person WHERE a.id IN (SELECT id FROM other.w))-[IS knows]->+(b IS person) COLUMNS (b.id AS id, PATH_LENGTH(p) AS n))",
			[]viewName{{"db", "g"}, {"other", "w"}}},
		{"any_shortest_unbounded", "SELECT * FROM GRAPH_TABLE(g MATCH ANY SHORTEST (a)-*(b) COLUMNS (a.id AS id, b.id AS peer))", []viewName{{"db", "g"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			analysis, err := analyzeDumpView(context.Background(),
				dumpView{name: viewName{"db", "result"}, create: "CREATE VIEW result AS " + tt.query}, viewSQLMode{lowerCaseTableNames: 1})
			require.NoError(t, err)
			require.True(t, analysis.usesDefaultDatabase)
			require.Len(t, analysis.references, len(tt.refs))
			for _, ref := range tt.refs {
				require.Contains(t, analysis.references, ref)
			}
		})
	}
}

// A nested WITH may declare the name of the CTE whose body holds it; the
// inner name is that declaration, not a reference to the outer CTE.
func TestViewNestedSameNamedCTE(t *testing.T) {
	analyze := func(query string) (viewAnalysis, error) {
		return analyzeDumpView(context.Background(),
			dumpView{name: viewName{"db", "result"}, create: "CREATE VIEW result AS " + query}, viewSQLMode{lowerCaseTableNames: 1})
	}
	analysis, err := analyze("WITH c AS (WITH c AS (SELECT 1 AS x) SELECT x FROM c) SELECT c.x FROM c " +
		"JOIN GRAPH_TABLE(g MATCH (p IS person) COLUMNS (p.id AS id)) AS gt ON true")
	require.NoError(t, err)
	require.Equal(t, map[viewName]struct{}{{"db", "g"}: {}}, analysis.references)
	_, err = analyze("WITH c AS (SELECT x FROM (SELECT x FROM c) AS d) SELECT x FROM c")
	require.ErrorContains(t, err, "nonrecursive CTE c references itself")
}

// Without a default database the graph cannot be bound at restore, the same
// as an unqualified table.
func TestGraphTableViewNeedsDefaultDatabase(t *testing.T) {
	view := dumpView{
		name:       viewName{"db", "v"},
		create:     "CREATE VIEW db.v AS SELECT id FROM GRAPH_TABLE(g MATCH (p IS person) COLUMNS (p.id AS id))",
		definition: &viewDefinition{},
	}
	_, err := analyzeDumpView(context.Background(), view, viewSQLMode{lowerCaseTableNames: 1})
	require.ErrorContains(t, err, "analyze view db.v: empty default database")
}

// A whole-database dump with a table, a graph over it and a view over the
// graph: the catalog lists them in reverse, and the script must create the
// table, then the graph, then the view in the graph's database.
func TestDumpGraphTableView(t *testing.T) {
	const (
		table = "CREATE TABLE `person` (\n  `id` int NOT NULL,\n  PRIMARY KEY (`id`)\n)"
		graph = "CREATE PROPERTY GRAPH `g` VERTEX TABLES (`person` KEY (`id`))"
		view  = "CREATE VIEW v AS " + graphTableQuery
	)
	mock, output := mockDumpOutput(t)
	mock.ExpectQuery("select datname, dat_type from mo_catalog.mo_database where datname = ?" + dbScopePredicate).WithArgs("d").
		WillReturnRows(sqlmock.NewRows([]string{"datname", "dat_type"}).AddRow("d", ""))
	mock.ExpectQuery("show create database `d`").
		WillReturnRows(sqlmock.NewRows([]string{"Database", "Create Database"}).AddRow("d", "CREATE DATABASE `d`"))
	mock.ExpectQuery("select relname,relkind from mo_catalog.mo_tables where reldatabase = ?"+tablesScopePredicate+hiddenHelpersFor(false)).WithArgs("d", "d").
		WillReturnRows(sqlmock.NewRows([]string{"relname", "relkind"}).
			AddRow("v", catalog.SystemViewRel).AddRow("g", catalog.SystemGraphRel).AddRow("person", catalog.SystemOrdinaryRel))
	mock.ExpectQuery("select relname,viewdef from mo_catalog.mo_tables where reldatabase = ? and relkind = 'v' and account_id = current_account_id() and relname in (?)").WithArgs("d", "v").
		WillReturnRows(sqlmock.NewRows([]string{"relname", "viewdef"}).AddRow("v", viewDefinitionJSON(t, "d", view, "")))
	mock.ExpectQuery("select @@lower_case_table_names").WillReturnRows(sqlmock.NewRows([]string{"lower_case_table_names"}).AddRow(1))
	mock.ExpectQuery("show create property graph `d`.`g`").
		WillReturnRows(sqlmock.NewRows([]string{"Property Graph", "Create Property Graph"}).AddRow("g", graph))
	mock.ExpectQuery("show create table `d`.`person`").
		WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow("person", table))
	mock.ExpectQuery("show property graphs from `d`").
		WillReturnRows(sqlmock.NewRows([]string{"Property_graphs_in_d", "Status"}).AddRow("g", "VALID"))
	mock.ExpectQuery("select * from `d`.`person`").
		WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("INT", int64(0))).AddRow(int64(1)))

	opt := Options{dbs: []string{"d"}, emptyTables: true, netBufferLength: defaultNetBufferLength}
	require.NoError(t, runDumpDataOverStdout(t, &opt, context.Background()))
	require.NoError(t, mock.ExpectationsWereMet())

	data, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	got := string(data)
	at := 0
	for _, want := range []string{
		"USE `d`;",
		table + ";",
		"INSERT INTO `person` VALUES (1);",
		"DROP PROPERTY GRAPH IF EXISTS `g`;",
		graph + ";",
		"USE `d`;",
		"DROP VIEW IF EXISTS `d`.`v`;",
		view + ";",
		"SET foreign_key_checks = 1;",
	} {
		i := strings.Index(got[at:], want)
		require.GreaterOrEqual(t, i, 0, "%q missing or out of order in:\n%s", want, got)
		at += i + len(want)
	}
}
