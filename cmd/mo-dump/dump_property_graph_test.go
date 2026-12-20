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
	"slices"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/matrixorigin/mo_dump/internal/catalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A property graph is a relation of relkind 'g' with no data. The dump must
// export its declaration instead of failing on the unknown kind, and replay it
// after the tables it declares even when the catalog lists the graph first:
// creating a graph checks its tables. A graph the server reports INVALID is
// exported the same way, with a warning, since its restore needs tables the
// dump does not carry.
func TestDumpDataPropertyGraph(t *testing.T) {
	const (
		declaration = "CREATE PROPERTY GRAPH `g` VERTEX TABLES (`t` KEY (`id`))"
		comment     = "-- This property graph was INVALID when dumped"
	)
	for _, status := range []string{"VALID", "INVALID"} {
		t.Run(status, func(t *testing.T) {
			_, mock := exportTestDB(t)
			out := exportTestStdout(t)
			var warned strings.Builder
			saved := warnings
			warnings = &warned
			t.Cleanup(func() { warnings = saved })

			opt := Options{
				dbs:             []string{"d"},
				tables:          Tables{{Name: "g"}, {Name: "t"}},
				netBufferLength: 1024 * 1024,
			}
			mock.ExpectQuery("select datname, dat_type from mo_catalog.mo_database where datname = ?" + dbScopePredicate).WithArgs("d").
				WillReturnRows(sqlmock.NewRows([]string{"datname", "dat_type"}).AddRow("d", ""))
			mock.ExpectQuery("select relname,relkind from mo_catalog.mo_tables where reldatabase = ?"+
				tablesScopePredicate+hiddenHelpersFor(false)+" and relname in (?,?)").WithArgs("d", "d", "g", "t").
				WillReturnRows(sqlmock.NewRows([]string{"relname", "relkind"}).AddRow("g", "g").AddRow("t", "r"))
			mock.ExpectQuery("show create property graph `d`.`g`").
				WillReturnRows(sqlmock.NewRows([]string{"Property Graph", "Create Property Graph"}).AddRow("g", declaration))
			mock.ExpectQuery("show create table `d`.`t`").
				WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).
					AddRow("t", "CREATE TABLE `t` (\n  `id` int NOT NULL,\n  PRIMARY KEY (`id`)\n)"))
			mock.ExpectQuery("show property graphs from `d`").
				WillReturnRows(sqlmock.NewRows([]string{"Property_graphs_in_d", "Status"}).AddRow("g", status))
			mock.ExpectQuery("select * from `d`.`t`").
				WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
					sqlmock.NewColumn("id").OfType("INT", int64(0))).AddRow(int64(1)))

			require.NoError(t, runDumpDataOverStdout(t, &opt, context.Background()))
			require.NoError(t, mock.ExpectationsWereMet())

			data, err := os.ReadFile(out.Name())
			require.NoError(t, err)
			got := string(data)
			ordered := []string{
				"DROP TABLE IF EXISTS `t`;",
				"CREATE TABLE `t`",
				"INSERT INTO `t` VALUES (1);",
				"DROP PROPERTY GRAPH IF EXISTS `g`;",
				declaration + ";",
				"SET foreign_key_checks = 1;",
			}
			if status == "INVALID" {
				ordered = slices.Insert(ordered, 4, comment)
			}
			at := 0
			for _, want := range ordered {
				i := strings.Index(got[at:], want)
				require.GreaterOrEqual(t, i, 0, "%q missing or out of order in:\n%s", want, got)
				at += i + len(want)
			}
			assert.NotContains(t, got, "select * from `d`.`g`", "a graph has no data to export")
			if status == "VALID" {
				assert.NotContains(t, got, comment)
				assert.Empty(t, warned.String())
			} else {
				assert.Equal(t, "modump warning: property graph `d`.`g` is INVALID: its declaration no longer fits its tables, "+
					"so restoring the dump fails at this graph unless the target has the tables and columns it declares\n", warned.String())
			}
		})
	}
}

// The graph partition goes last and keeps the catalog order among graphs;
// sequences still lead.
func TestReorderDumpObjectsPutsGraphsLast(t *testing.T) {
	create := []string{"C:g1", "C:t1", "C:sq1", "C:g2", "C:v1"}
	state := []string{"", "", "U:sq1", "", ""}
	tables := Tables{
		{Name: "g1", Kind: catalog.SystemGraphRel},
		{Name: "t1", Kind: catalog.SystemOrdinaryRel},
		{Name: "sq1", Kind: catalog.SystemSequenceRel},
		{Name: "g2", Kind: catalog.SystemGraphRel},
		{Name: "v1", Kind: catalog.SystemViewRel},
	}
	reorderDumpObjects(create, tables, state)
	require.Equal(t, []string{"C:sq1", "C:t1", "C:v1", "C:g1", "C:g2"}, create)
	require.Equal(t, []string{"U:sq1", "", "", "", ""}, state)
	require.Equal(t, Tables{
		{Name: "sq1", Kind: catalog.SystemSequenceRel},
		{Name: "t1", Kind: catalog.SystemOrdinaryRel},
		{Name: "v1", Kind: catalog.SystemViewRel},
		{Name: "g1", Kind: catalog.SystemGraphRel},
		{Name: "g2", Kind: catalog.SystemGraphRel},
	}, tables)
}

// Output without the statement head would give a dump that reports success
// and cannot be restored.
func TestGetCreatePropertyGraphRequiresHead(t *testing.T) {
	for _, tc := range []struct {
		name, output, wantErr string
	}{
		{name: "declaration", output: "CREATE PROPERTY GRAPH `g` VERTEX TABLES (`t`)"},
		{name: "fragment", output: "VERTEX TABLES (`t`)", wantErr: "missing CREATE PROPERTY GRAPH head"},
		{name: "empty", output: "", wantErr: "missing CREATE PROPERTY GRAPH head"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, mock := exportTestDB(t)
			mock.ExpectQuery("show create property graph `d`.`g`").WillReturnRows(
				sqlmock.NewRows([]string{"Property Graph", "Create Property Graph"}).AddRow("g", tc.output))
			got, err := getCreatePropertyGraph("d", "g")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Empty(t, got)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.output, got)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// Selected objects carry no database name. With several databases, each
// database's objects must run in that database: otherwise the second graph
// `g` drops the first one and is created in its place. A single-database
// selection keeps restoring into the session's database, also when the
// database is named twice.
func TestDumpDataSelectedObjectsUseTheirDatabase(t *testing.T) {
	declaration := func(db string) string {
		return "CREATE PROPERTY GRAPH `g` VERTEX TABLES (`" + db + "_t` KEY (`id`))"
	}
	for _, requested := range [][]string{{"a", "b"}, {"a"}, {"a", "a"}} {
		t.Run(strings.Join(requested, ","), func(t *testing.T) {
			_, mock := exportTestDB(t)
			out := exportTestStdout(t)
			opt := Options{dbs: requested, tables: Tables{{Name: "g"}}, netBufferLength: 1024 * 1024}
			var dbs []string
			for _, db := range requested {
				mock.ExpectQuery("select datname, dat_type from mo_catalog.mo_database where datname = ?" + dbScopePredicate).WithArgs(db).
					WillReturnRows(sqlmock.NewRows([]string{"datname", "dat_type"}).AddRow(db, ""))
				if !slices.Contains(dbs, db) {
					dbs = append(dbs, db)
				}
			}
			for _, db := range dbs {
				mock.ExpectQuery("select relname,relkind from mo_catalog.mo_tables where reldatabase = ?"+
					tablesScopePredicate+hiddenHelpersFor(false)+" and relname in (?)").WithArgs(db, db, "g").
					WillReturnRows(sqlmock.NewRows([]string{"relname", "relkind"}).AddRow("g", "g"))
			}
			for _, db := range dbs {
				mock.ExpectQuery("show create property graph `" + db + "`.`g`").
					WillReturnRows(sqlmock.NewRows([]string{"Property Graph", "Create Property Graph"}).AddRow("g", declaration(db)))
				mock.ExpectQuery("show property graphs from `" + db + "`").
					WillReturnRows(sqlmock.NewRows([]string{"Property_graphs_in_" + db, "Status"}).AddRow("g", "VALID"))
			}

			require.NoError(t, runDumpDataOverStdout(t, &opt, context.Background()))
			require.NoError(t, mock.ExpectationsWereMet())

			data, err := os.ReadFile(out.Name())
			require.NoError(t, err)
			got := string(data)
			if len(dbs) == 1 {
				assert.NotContains(t, got, "USE ", "a single-database selection restores into the session's database")
				assert.Equal(t, 1, strings.Count(got, "DROP PROPERTY GRAPH IF EXISTS `g`;\n"+declaration("a")+";"))
				return
			}
			at := 0
			for _, db := range dbs {
				for _, want := range []string{"USE `" + db + "`;", "DROP PROPERTY GRAPH IF EXISTS `g`;", declaration(db) + ";"} {
					i := strings.Index(got[at:], want)
					require.GreaterOrEqual(t, i, 0, "%q missing or out of order in:\n%s", want, got)
					at += i + len(want)
				}
			}
			assert.NotContains(t, got, "DROP DATABASE", "a selection never replaces a whole database")
		})
	}
}
