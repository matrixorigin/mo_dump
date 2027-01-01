// Copyright 2023 Matrix Origin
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
	"sync"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func mockExportDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	old := conn
	conn = db
	t.Cleanup(func() {
		conn = old
		_ = db.Close()
	})
	return mock
}

func TestGeneratedColumnExport(t *testing.T) {
	mock := mockExportDB(t)
	ddl := "CREATE TABLE t (id INT PRIMARY KEY, gs INT GENERATED ALWAYS AS (id*2) STORED, `order` INT, gv INT GENERATED ALWAYS AS (id+1) VIRTUAL)"
	rows := sqlmock.NewRowsWithColumnDefinition(
		sqlmock.NewColumn("id").OfType("INT", 0),
		sqlmock.NewColumn("order").OfType("INT", 0),
	).AddRow(1, 3).AddRow(2, nil)
	mock.ExpectQuery("select `id`, `order` from `db`.`t` where gs > 0").WillReturnRows(rows)
	var buf bytes.Buffer
	pool := &sync.Pool{New: func() any { return &bytes.Buffer{} }}
	require.NoError(t, genOutput("db", "t", ddl, sinkOver(&buf), pool, 32, false, &csvConfig{}, "gs > 0"))
	require.NoError(t, mock.ExpectationsWereMet())
	require.Equal(t, "INSERT INTO `t` (`id`, `order`) VALUES (1,3);\nINSERT INTO `t` (`id`, `order`) VALUES (2,NULL);", string(bytes.TrimSpace(buf.Bytes())))
}

func TestInsertColumns(t *testing.T) {
	for _, ddl := range []string{"CREATE TABLE t (id INT)", "CREATE TABLE t (id INT COMMENT 'GENERATED ALWAYS AS')"} {
		got, err := insertColumns(ddl)
		require.NoError(t, err)
		require.Equal(t, "*", got)
	}
	got, err := insertColumns("CREATE TABLE t (`MiX``ed` INT, v INT GENERATED ALWAYS AS (1) VIRTUAL)")
	require.NoError(t, err)
	require.Equal(t, "`MiX``ed`", got)
	got, err = insertColumns("CREATE TABLE t (v INT GENERATED ALWAYS AS (1) STORED)")
	require.NoError(t, err)
	require.Empty(t, got)
	_, err = insertColumns("CREATE TABLE t (v INT GENERATED ALWAYS AS (")
	require.Error(t, err)
}

func TestGeneratedOnlyExport(t *testing.T) {
	mock := mockExportDB(t)
	const ddl = "CREATE TABLE t (v INT GENERATED ALWAYS AS (1) VIRTUAL)"
	const prefix = "INSERT INTO `t` () VALUES "
	pool := &sync.Pool{New: func() any { return &bytes.Buffer{} }}
	for _, tc := range []struct {
		rows int
		want string
	}{
		{0, ""},
		{1, prefix + "();"},
		{3, prefix + "(),();\n" + prefix + "();"},
	} {
		rows := sqlmock.NewRows([]string{"1"})
		for range tc.rows {
			rows.AddRow(1)
		}
		mock.ExpectQuery("select 1 from `db`.`t` where v = 1").WillReturnRows(rows)
		var buf bytes.Buffer
		require.NoError(t, genOutput("db", "t", ddl, sinkOver(&buf), pool, len(prefix)+6, false, &csvConfig{}, "v = 1"))
		require.Equal(t, tc.want, string(bytes.TrimSpace(buf.Bytes())))
	}
	require.NoError(t, mock.ExpectationsWereMet())
}
