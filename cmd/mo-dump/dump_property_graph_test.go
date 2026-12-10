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

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/matrixorigin/mo_dump/internal/catalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A property graph is a relation of relkind 'g' with no data. The dump must
// export its declaration instead of failing on the unknown kind, and replay it
// after the tables it declares even when the catalog lists the graph first:
// creating a graph checks its tables.
func TestDumpDataPropertyGraph(t *testing.T) {
	_, mock := exportTestDB(t)
	out := exportTestStdout(t)

	opt := Options{
		dbs:             []string{"d"},
		tables:          Tables{{Name: "g"}, {Name: "t"}},
		netBufferLength: 1024 * 1024,
	}
	declaration := "CREATE PROPERTY GRAPH `g` VERTEX TABLES (`t` KEY (`id`))"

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
	at := 0
	for _, want := range ordered {
		i := strings.Index(got[at:], want)
		require.GreaterOrEqual(t, i, 0, "%q missing or out of order in:\n%s", want, got)
		at += i + len(want)
	}
	assert.NotContains(t, got, "select * from `d`.`g`", "a graph has no data to export")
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
