// Copyright 2023 Matrix Origin
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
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
	"database/sql"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/matrixorigin/mo_dump/internal/catalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseDatabases(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		raw     string
		want    []string
		wantErr string
	}{
		{name: "empty option", raw: "", wantErr: "database must be specified"},
		{name: "only commas", raw: ",,", wantErr: "contains no valid database name"},
		{name: "single comma", raw: ",", wantErr: "contains no valid database name"},
		{name: "commas and spaces", raw: " , , ", wantErr: "contains no valid database name"},
		{name: "single database", raw: "db1", want: []string{"db1"}},
		{name: "multiple databases", raw: "db1,db2", want: []string{"db1", "db2"}},
		{name: "mixed list with empty and blank items", raw: "db1, , , db2", want: []string{"db1", "db2"}},
		{name: "valid name with trailing comma", raw: "testdb,, ", want: []string{"testdb"}},
		{name: "all", raw: "all", want: []string{"all"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseDatabases(ctx, tt.raw)
			if len(tt.wantErr) > 0 {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestMoDumpDbOptionValidation verifies process level behavior of the -db
// validation added for https://github.com/matrixorigin/matrixone/issues/30573:
// invalid database lists exit with code 1, print a controlled `modump error`
// on stderr, keep stdout empty and never panic.
func TestMoDumpDbOptionValidation(t *testing.T) {
	if os.Getenv("MO_DUMP_TEST_HELPER") == "1" {
		runHelperMain(t)
		return
	}

	tests := []struct {
		name       string
		args       []string
		wantErr    string
		notWantErr []string
	}{
		{name: "only commas", args: []string{"-db", ",,"}, wantErr: "contains no valid database name"},
		{name: "single comma", args: []string{"-db", ","}, wantErr: "contains no valid database name"},
		{name: "commas and spaces", args: []string{"-db", " , , "}, wantErr: "contains no valid database name"},
		{name: "empty option", args: []string{"-db", ""}, wantErr: "database must be specified"},
		{
			name:    "backslash csv delimiter",
			args:    []string{"-db", "testdb", "-csv", "-csv-field-delimiter", "\\", "-P", "0"},
			wantErr: "csv field delimiter cannot be backslash",
		},
		{
			// A list with at least one valid name must pass argument validation.
			// The host check runs after -db parsing and before any connection,
			// so -h ':' deterministically proves the -db list was accepted.
			name:       "valid name with trailing comma",
			args:       []string{"-db", "testdb,, ", "-h", ":"},
			wantErr:    "host can not have character ':'",
			notWantErr: []string{"contains no valid database name", "database must be specified"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, stderr, exitCode := runHelperProcess(t, tt.args...)
			require.Equal(t, 1, exitCode)
			require.Empty(t, stdout)
			require.Contains(t, stderr, "modump error")
			require.Contains(t, stderr, tt.wantErr)
			for _, s := range tt.notWantErr {
				require.NotContains(t, stderr, s)
			}
			require.NotContains(t, stderr, "panic")
		})
	}
}

// runHelperMain re-executes the real main() inside the test binary with the
// arguments carried by MO_DUMP_TEST_ARGS. It only runs in the helper process.
func runHelperMain(t *testing.T) {
	t.Helper()
	args := strings.Split(os.Getenv("MO_DUMP_TEST_ARGS"), "\x1f")
	os.Args = append([]string{"mo-dump"}, args...)
	// The testing framework has already parsed the go test flags; swap in a
	// fresh flag set so that main() parses the mo-dump arguments instead.
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	main()
}

// runHelperProcess runs TestMoDumpDbOptionValidation in a helper process that
// invokes the real main(), and returns its stdout, stderr and exit code.
func runHelperProcess(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMoDumpDbOptionValidation$")
	cmd.Env = append(os.Environ(),
		"MO_DUMP_TEST_HELPER=1",
		"MO_DUMP_TEST_ARGS="+strings.Join(args, "\x1f"),
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		require.True(t, ok, "helper process failed to run: %v", err)
		exitCode = exitErr.ExitCode()
	}
	return stdout.String(), stderr.String(), exitCode
}

func exportTestDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	oldConn := conn
	conn = db
	t.Cleanup(func() { conn = oldConn })
	return db, mock
}

// exportTestSink returns a sink over a fresh temp file. Closing the file
// turns stream writes into write-error injections.
// exportTestStdout swaps real stdout for a fresh temp file and returns it;
// mo/main-era tests read the captured script from it after acting on the
// swapped stdout, which still works in this branch because runDumpDataOverStdout
// and sinkOver(os.Stdout) write to whatever os.Stdout points at.
func exportTestStdout(t *testing.T) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdout")
	require.NoError(t, err)
	oldStdout := os.Stdout
	os.Stdout = f
	t.Cleanup(func() { os.Stdout = oldStdout; _ = f.Close() })
	return f
}

func exportTestSink(t *testing.T) (*dumpSink, *os.File) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdout")
	require.NoError(t, err)
	sink := sinkOver(f)
	t.Cleanup(func() { _ = f.Close() })
	return sink, f
}

func exportTestRows(n int, rowErr error, errorRow int) *sqlmock.Rows {
	rows := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("INT", int64(0)))
	for i := 0; i < n; i++ {
		rows.AddRow(i + 1)
	}
	if rowErr != nil {
		rows.RowError(errorRow, rowErr)
	}
	return rows
}

func TestShowInsertRows(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rows       int
		bufferSize int
		err        error
		errorRow   int
		want       string
	}{
		{name: "empty", bufferSize: 1024, want: "\n\n\n"},
		{name: "single", rows: 1, bufferSize: 1024, want: "INSERT INTO `t` VALUES (1);\n\n\n\n"},
		{name: "one_chunk", rows: 3, bufferSize: 1024, want: "INSERT INTO `t` VALUES (1),(2),(3);\n\n\n\n"},
		{name: "multiple_chunks", rows: 3, bufferSize: 29, want: "INSERT INTO `t` VALUES (1);\nINSERT INTO `t` VALUES (2);\nINSERT INTO `t` VALUES (3);\n\n\n\n"},
		{name: "cancel_before_first_row", rows: 1, bufferSize: 1024, err: context.Canceled},
		{name: "cancel_with_buffered_row", rows: 2, bufferSize: 1024, err: context.Canceled, errorRow: 1},
		{name: "cancel_after_chunk", rows: 3, bufferSize: 29, err: context.Canceled, errorRow: 2, want: "INSERT INTO `t` VALUES (1);\n"},
		{name: "read_error", rows: 2, bufferSize: 1024, err: io.ErrUnexpectedEOF, errorRow: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := exportTestDB(t)
			mock.ExpectQuery("select id").WillReturnRows(exportTestRows(tc.rows, tc.err, tc.errorRow)).RowsWillBeClosed()
			rows, err := db.Query("select id")
			require.NoError(t, err)
			defer rows.Close()
			out, expectFile := exportTestSink(t)
			var buffers []*bytes.Buffer
			pool := &sync.Pool{New: func() any {
				buf := &bytes.Buffer{}
				buffers = append(buffers, buf)
				return buf
			}}
			var id sql.RawBytes
			err = showInsert(rows, []any{&id}, []*Column{{Name: "id", Type: "INT"}}, quoteIdentifier("t"), pool, tc.bufferSize, out)
			require.ErrorIs(t, err, tc.err)
			for _, buf := range buffers {
				require.Zero(t, buf.Len(), "pooled buffers must be reset on every return path")
			}
			data, err := os.ReadFile(expectFile.Name())
			require.NoError(t, err)
			require.Equal(t, tc.want, string(data))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestShowInsertScanError(t *testing.T) {
	db, mock := exportTestDB(t)
	mock.ExpectQuery("select id").WillReturnRows(exportTestRows(1, nil, 0)).RowsWillBeClosed()
	rows, err := db.Query("select id")
	require.NoError(t, err)
	defer rows.Close()
	var buffers []*bytes.Buffer
	pool := &sync.Pool{New: func() any {
		buf := &bytes.Buffer{}
		buffers = append(buffers, buf)
		return buf
	}}
	err = showInsert(rows, nil, nil, quoteIdentifier("t"), pool, 1024, sinkOver(&bytes.Buffer{}))
	require.ErrorContains(t, err, "expected 1 destination arguments")
	for _, buf := range buffers {
		require.Zero(t, buf.Len())
	}
	require.NoError(t, rows.Close())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestToCsvRows(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rows     int
		err      error
		errorRow int
		want     string
	}{
		{name: "empty"},
		{name: "success", rows: 2, want: "1\n2\n"},
		{name: "cancel_before_first_row", rows: 1, err: context.Canceled},
		// Buffered rows are flushed only after a successful EOF.
		{name: "cancel_after_row", rows: 2, err: context.Canceled, errorRow: 1},
		{name: "read_error", rows: 2, err: io.ErrUnexpectedEOF, errorRow: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := exportTestDB(t)
			mock.ExpectQuery("select id").WillReturnRows(exportTestRows(tc.rows, tc.err, tc.errorRow)).RowsWillBeClosed()
			rows, err := db.Query("select id")
			require.NoError(t, err)
			defer rows.Close()
			var out bytes.Buffer
			var id sql.RawBytes
			err = toCsv(rows, &out, []any{&id}, []*Column{{Name: "id", Type: "INT"}}, &csvConfig{fieldDelimiter: ','})
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.want, out.String())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

type csvFlushErrorWriter struct {
	writes int
}

func (w *csvFlushErrorWriter) Write([]byte) (int, error) {
	w.writes++
	return 0, io.ErrClosedPipe
}

func TestToCsvFlushError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rowErr error
		want   error
		writes int
	}{
		{name: "flush_error_at_eof", want: io.ErrClosedPipe, writes: 1},
		{name: "row_error_does_not_flush", rowErr: context.Canceled, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := exportTestDB(t)
			mock.ExpectQuery("select id").WillReturnRows(exportTestRows(2, tc.rowErr, 1)).RowsWillBeClosed()
			rows, err := db.Query("select id")
			require.NoError(t, err)
			defer rows.Close()
			out := &csvFlushErrorWriter{}
			var id sql.RawBytes
			err = toCsv(rows, out, []any{&id}, []*Column{{Name: "id", Type: "INT"}}, &csvConfig{fieldDelimiter: ','})
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, tc.writes, out.writes)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestGenOutputClosesRows(t *testing.T) {
	for _, mode := range []string{"sql_cancel", "sql_write_error", "csv_row_error"} {
		t.Run(mode, func(t *testing.T) {
			_, mock := exportTestDB(t)
			out, expectFile := exportTestSink(t)
			rows := exportTestRows(3, nil, 0)
			conf := csvConfig{fieldDelimiter: ','}
			database := "db"
			switch mode {
			case "sql_cancel":
				rows.RowError(2, context.Canceled)
			case "sql_write_error":
				require.NoError(t, expectFile.Close())
			case "csv_row_error":
				chdirToTemp(t)
				conf.enable = true
				rows.RowError(1, io.ErrUnexpectedEOF)
			}
			mock.ExpectQuery("select * from `" + database + "`.`t`").WillReturnRows(rows).RowsWillBeClosed()
			mock.ExpectClose()
			pool := &sync.Pool{New: func() any { return &bytes.Buffer{} }}
			err := genOutput(database, "t", "", out, pool, 29, true, &conf, "")
			switch mode {
			case "sql_cancel":
				require.ErrorIs(t, err, context.Canceled)
			case "sql_write_error":
				require.ErrorIs(t, err, os.ErrClosed)
			case "csv_row_error":
				// A failed table removes its staged csv data file.
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				for name := range readDirSnapshot(t) {
					require.NotContains(t, name, ".mo-dump-", "staged csv must be cleaned")
				}
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestDumpExitStatus(t *testing.T) {
	if mode := os.Getenv("MO_DUMP_TEST_EXIT_STATUS"); mode != "" {
		if strings.HasPrefix(mode, "confirm_") {
			runPermanentConfirmationCLI(t, mode)
			return
		}
		if mode == "all_system_dbs" {
			_, mock := exportTestDB(t)
			mock.ExpectQuery("show databases").
				WillReturnRows(sqlmock.NewRows([]string{"Database"}).
					AddRow("information_schema").
					AddRow("mo_catalog").
					AddRow("mysql").
					AddRow("system").
					AddRow("system_metrics"))
			flag.CommandLine = flag.NewFlagSet("mo-dump", flag.ExitOnError)
			os.Args = []string{"mo-dump", "-db", "all"}
			main()
			require.NoError(t, mock.ExpectationsWereMet())
			return
		}
		_, mock := exportTestDB(t)
		mock.ExpectQuery("select datname, dat_type from mo_catalog.mo_database where datname = ?" + dbScopePredicate).WithArgs("db").
			WillReturnRows(sqlmock.NewRows([]string{"datname", "dat_type"}).AddRow("db", ""))
		kind := "r"
		if mode == "empty_default" || mode == "view" {
			kind = "v"
		}
		mock.ExpectQuery("select relname,relkind from mo_catalog.mo_tables where reldatabase = ?"+
			tablesScopePredicate+hiddenHelpersFor(false)+" and relname in (?)").WithArgs("db", "db", "t").
			WillReturnRows(sqlmock.NewRows([]string{"relname", "relkind"}).AddRow("t", kind))
		if mode == "empty_default" || mode == "view" {
			// Exercise view output and incomplete persisted metadata through
			// the real CLI's exit and success-marker contract.
			definition := `{"Stmt":"CREATE VIEW t AS SELECT * FROM missing"}`
			if mode == "view" {
				definition = viewDefinitionJSON(t, "db", "CREATE VIEW t AS SELECT 1", "")
			}
			mock.ExpectQuery("select relname,viewdef from mo_catalog.mo_tables where reldatabase = ? and relkind = 'v' and account_id = current_account_id() and relname in (?)").WithArgs("db", "t").
				WillReturnRows(sqlmock.NewRows([]string{"relname", "viewdef"}).AddRow("t", definition)).RowsWillBeClosed()
			mock.ExpectQuery("select @@lower_case_table_names").WillReturnRows(sqlmock.NewRows([]string{"lower_case_table_names"}).AddRow(1))
		} else {
			mock.ExpectQuery("show create table `db`.`t`").
				WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow("t", "CREATE TABLE t (payload TEXT)"))
			payload := strings.Repeat("x", minNetBufferLength/2)
			rows := sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("payload").OfType("TEXT", "")).
				AddRow(payload).AddRow(payload).AddRow(payload)
			if mode == "cancel" {
				rows.RowError(2, context.Canceled)
			}
			mock.ExpectQuery("select * from `db`.`t`").WillReturnRows(rows).RowsWillBeClosed()
		}
		mock.ExpectClose()
		flag.CommandLine = flag.NewFlagSet("mo-dump", flag.ExitOnError)
		os.Args = []string{"mo-dump", "-db", "db", "-tbl", "t", "-net-buffer-length", "16384"}
		main()
		require.NoError(t, mock.ExpectationsWereMet())
		return
	}

	for _, mode := range []string{"success", "cancel", "empty_default", "all_system_dbs", "view",
		"confirm_success", "confirm_missing", "confirm_all", "confirm_multiple", "confirm_tbl", "confirm_empty"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDumpExitStatus$")
			cmd.Env = append(os.Environ(), "MO_DUMP_TEST_EXIT_STATUS="+mode)
			if strings.HasPrefix(mode, "confirm_") {
				cmd.Dir = t.TempDir()
				require.NoError(t, os.WriteFile(cmd.Dir+"/existing.csv", []byte("keep"), 0600))
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			require.NoError(t, ctx.Err(), "child process did not terminate")
			if strings.HasPrefix(mode, "confirm_") {
				if mode == "confirm_success" {
					require.NoError(t, err, stderr.String())
					require.Empty(t, stderr.String())
					require.Contains(t, stdout.String(), "CREATE TABLE `plain`")
					require.Contains(t, stdout.String(), "__mo_tmp_0123456789abcdef0123456789abcdef_user")
					require.Contains(t, stdout.String(), "a,b``c")
					require.Equal(t, 3, strings.Count(stdout.String(), "INSERT INTO"))
					require.Contains(t, stdout.String(), "MODUMP SUCCESS")
				} else {
					var exitErr *exec.ExitError
					require.ErrorAs(t, err, &exitErr)
					require.Equal(t, 1, exitErr.ExitCode())
					require.Empty(t, stdout.String(), "invalid confirmation must publish nothing")
					if mode == "confirm_missing" {
						require.Contains(t, stderr.String(), "confirmed permanent table")
					} else {
						require.Contains(t, stderr.String(), "-confirm-permanent-table")
					}
				}
				files, readErr := os.ReadDir(cmd.Dir)
				require.NoError(t, readErr)
				require.Len(t, files, 1, "no staged or published files may be left behind")
				data, readErr := os.ReadFile(cmd.Dir + "/existing.csv")
				require.NoError(t, readErr)
				require.Equal(t, "keep", string(data))
				return
			}
			if mode == "empty_default" {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				require.Equal(t, 1, exitErr.ExitCode())
				require.Contains(t, stderr.String(), "modump error: analyze view db.t: empty default database")
				// The dump is staged until it completes, so the failed view
				// analysis leaves stdout completely unpublished.
				require.Empty(t, stdout.String(), "a failed dump must publish nothing")
				return
			}
			if mode == "view" {
				require.NoError(t, err, stderr.String())
				require.Empty(t, stderr.String())
				text := stdout.String()
				require.Contains(t, text, "CREATE VIEW t AS SELECT 1;")
				require.Contains(t, text, "MODUMP SUCCESS")
				saves := regexp.MustCompile(`(?im)^SET\s+(@\w+)\s*=\s*@@SESSION\.sql_mode;`).FindAllStringSubmatch(text, -1)
				restores := regexp.MustCompile(`(?im)^SET\s+SESSION\s+sql_mode\s*=\s*(@\w+);`).FindAllStringSubmatch(text, -1)
				require.Len(t, saves, 2, "script and view must each save their mode")
				require.Len(t, restores, 2, "view and script must each restore their mode")
				require.NotEqual(t, strings.ToLower(saves[0][1]), strings.ToLower(saves[1][1]),
					"SQL user-variable names are case-insensitive; the view must not overwrite the script's saved mode")
				require.Equal(t, strings.ToLower(saves[1][1]), strings.ToLower(restores[0][1]))
				require.Equal(t, strings.ToLower(saves[0][1]), strings.ToLower(restores[1][1]))
				return
			}
			if mode == "cancel" {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				require.Equal(t, 1, exitErr.ExitCode())
				// The dump is staged until it completes: a canceled dump must
				// leave stdout completely empty instead of a partial script.
				require.Empty(t, stdout.String())
				require.Contains(t, stderr.String(), "modump error: context canceled")
			} else if mode == "all_system_dbs" {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				require.Equal(t, 1, exitErr.ExitCode())
				require.Empty(t, stdout.String())
				require.Contains(t, stderr.String(), "modump error")
				require.Contains(t, stderr.String(), "only system databases")
			} else {
				require.NoError(t, err, stderr.String())
				require.Empty(t, stderr.String())
				require.Contains(t, stdout.String(), "INSERT INTO `t` VALUES", "successful dump publishes its script")
				require.Contains(t, stdout.String(), "MODUMP SUCCESS")
				require.Contains(t, stdout.String(), "SET foreign_key_checks = 1;")
			}
		})
	}
}

func TestConvertValue(t *testing.T) {
	kase := []struct {
		val string
		typ string
	}{
		{"1", "int"},
		{"1", "tinyint"},
		{"1", "smallint"},
		{"1", "bigint"},
		{"1", "unsigned bigint"},
		{"1", "unsigned int"},
		{"1", "unsigned tinyint"},
		{"1", "unsigned smallint"},
		{"1.1", "float"},
		{"1.1", "double"},
		{"1.1", "decimal"},
		{"asa", "varchar"},
		{"asa", "char"},
		{"asa", "text"},
		{"asa", "blob"},
		{"asa", "uuid"},
		{"asa", "json"},
		{"2021-01-01", "date"},
		{"2021-01-01 00:00:00", "datetime"},
		{"2021-01-01 00:00:00", "timestamp"},
		{"[1,2,3]", "vecf32"},
		{"[4,5,6]", "vecf64"},
	}
	for _, v := range kase {
		s := convertValue(makeValue(v.val), v.typ)
		switch v.typ {
		case "int", "tinyint", "smallint", "bigint", "unsigned bigint", "unsigned int", "unsigned tinyint", "unsigned smallint", "float", "double", "vecf32", "vecf64":
			require.Equal(t, v.val, s)
		default:

			require.Equal(t, fmt.Sprintf("'%v'", v.val), s)
		}
	}
}

// TestConvertValueFloatSpecials pins the #30596 restore contract: FLOAT/DOUBLE
// NaN/±Inf serialize to the bit_cast(unhex(..)) expression that rebuilds the
// same IEEE word under the default strict MySQL-compatible session (textual
// specials are rejected there with 1265 since matrixorigin/matrixone#31191),
// while unknown non-numeric wire text, special spellings in string columns, -0
// and float32-overflow wire text keep their documented forms (#30598 regressions).
func TestConvertValueFloatSpecials(t *testing.T) {
	kase := []struct {
		name string
		val  string
		typ  string
		want string
	}{
		{"float_nan", "NaN", "float", "bit_cast(unhex('0000c07f') as float)"},
		{"float_pos_inf", "+Inf", "float", "bit_cast(unhex('0000807f') as float)"},
		{"float_neg_inf", "-Inf", "float", "bit_cast(unhex('000080ff') as float)"},
		{"double_nan", "NaN", "double", "bit_cast(unhex('000000000000f87f') as double)"},
		{"double_pos_inf", "+Inf", "double", "bit_cast(unhex('000000000000f07f') as double)"},
		{"double_neg_inf", "-Inf", "double", "bit_cast(unhex('000000000000f0ff') as double)"},
		{"float_unknown_text", "Infinity", "float", "'Infinity'"},
		{"double_lower_nan", "nan", "double", "'nan'"},
		{"varchar_nan_stays_string", "NaN", "varchar", "'NaN'"},
		{"float_neg_zero", "-0", "float", "cast('-0' as float)"},
		{"double_neg_zero", "-0", "double", "cast('-0' as double)"},
		{"float_max32_overflow", "3.4028235e+38", "float", "cast('3.4028235e+38' as float)"},
		{"double_finite_passthrough", "1.7976931348623157e+308", "double", "1.7976931348623157e+308"},
		{"float_finite_passthrough", "1.25", "float", "1.25"},
	}
	for _, tc := range kase {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, convertValue(makeValue(tc.val), tc.typ))
		})
	}

	t.Run("null_stays_null", func(t *testing.T) {
		require.Equal(t, "NULL", convertValue(makeNullValue(), "double"))
	})
}

func TestConvertValueBit(t *testing.T) {
	for _, tc := range []struct {
		name string
		val  sql.RawBytes
		want string
	}{
		{"null", nil, "NULL"},
		{"empty", sql.RawBytes{}, "''"},
		{"zero", sql.RawBytes{0}, "0x00"},
		{"one", sql.RawBytes{1}, "0x01"},
		{"quote", sql.RawBytes{0x27}, "0x27"},
		{"backslash", sql.RawBytes{0x5c}, "0x5C"},
		{"ordinary", sql.RawBytes{0x41}, "0x41"},
		{"high_byte", sql.RawBytes{0xff}, "0xFF"},
		{"leading_zero", sql.RawBytes{0, 1}, "0x0001"},
		{"special_bytes", sql.RawBytes{0x27, 0x5c}, "0x275C"},
		{"max_width", sql.RawBytes{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, "0xFFFFFFFFFFFFFFFF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, typ := range []string{"bit", "BIT"} {
				require.Equal(t, tc.want, convertValue(&tc.val, typ))
			}
		})
	}

	t.Run("all_bytes", func(t *testing.T) {
		for i := 0; i < 256; i++ {
			raw := sql.RawBytes{byte(i)}
			literal := convertValue(&raw, "BIT")
			require.True(t, strings.HasPrefix(literal, "0x"), "byte %d: %q", i, literal)
			decoded, err := hex.DecodeString(literal[2:])
			require.NoError(t, err, "byte %d", i)
			require.Equal(t, []byte(raw), decoded, "byte %d", i)
		}
	})
}

func TestShowInsertBit(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
		require.NoError(t, mock.ExpectationsWereMet())
	})
	mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"id", "b"}).
		AddRow(1, []byte{0x27}).
		AddRow(2, []byte{0x5c}).
		AddRow(3, []byte{0}).
		AddRow(4, nil).
		AddRow(5, []byte{0, 1}).
		AddRow(6, []byte{0x41}))
	mock.ExpectClose()
	rows, err := db.Query("SELECT id, b FROM t")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rows.Close()) })

	sink, sinkFile := exportTestSink(t)

	var id, bit sql.RawBytes
	pool := &sync.Pool{New: func() any { return new(bytes.Buffer) }}
	err = showInsert(rows, []any{&id, &bit}, []*Column{{Name: "id", Type: "INT"}, {Name: "b", Type: "BIT"}}, quoteIdentifier("t"), pool, defaultNetBufferLength, sink)
	require.NoError(t, err)
	require.NoError(t, rows.Err())
	got, err := os.ReadFile(sinkFile.Name())
	require.NoError(t, err)
	require.Equal(t, "INSERT INTO `t` VALUES (1,0x27),(2,0x5C),(3,0x00),(4,NULL),(5,0x0001),(6,0x41);\n\n\n\n", string(got))
}

func makeValue(val string) interface{} {
	tmp := sql.RawBytes(val)
	return &tmp
}

func makeNullValue() interface{} {
	var tmp sql.RawBytes
	return &tmp
}

func TestConvertValue2(t *testing.T) {
	v := makeValue("\\10\\11\\12")
	v2, f := convertValue2(v, "string")
	assert.Equal(t, *(v.(*sql.RawBytes)), v2)
	assert.Equal(t, f, defaultFmt)
}

func TestShowCreateTable(t *testing.T) {
	kases := []struct {
		sql          string
		withNextLine bool
		res          string
	}{
		{
			sql:          "create table t1 (a int, b int)",
			withNextLine: false,
			res:          "create table t1 (a int, b int);\n",
		},
		{
			sql:          "create table t1 (a int, b int)",
			withNextLine: true,
			res:          "create table t1 (a int, b int);\n\n\n",
		},
		{
			sql:          "create table t1 (a int, b int);",
			withNextLine: false,
			res:          "create table t1 (a int, b int);\n",
		},
		{
			sql:          "create table t1 (a int, b int);",
			withNextLine: true,
			res:          "create table t1 (a int, b int);\n\n\n",
		},
	}
	for _, v := range kases {
		var buf bytes.Buffer
		showCreateTable(sinkOver(&buf), v.sql, v.withNextLine)
		require.Equal(t, v.res, buf.String())
	}
}

// TestDumpDataExternalTableCommentInjection guards the restore contract: an
// external-table section must not emit any /* ... */ marker comment. Table names
// are legal identifiers that may contain */ (e.g. `a*/b`), which would terminate
// the comment early and inject bare SQL into the restore script, aborting restore
// just like the original executable-comment marker (issue 30559).
func TestDumpDataExternalTableCommentInjection(t *testing.T) {
	dbName := "e2e_db"
	tblName := "a*/b"

	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		t.Fatalf("Failed to create mock database: %v", err)
	}
	defer db.Close()

	oldConn, oldStdout := conn, os.Stdout
	conn = db
	defer func() { conn = oldConn }()

	mock.ExpectQuery("select datname, dat_type from mo_catalog.mo_database where datname = ?" + dbScopePredicate).WithArgs(dbName).
		WillReturnRows(sqlmock.NewRows([]string{"datname", "dat_type"}).AddRow(dbName, "user"))
	mock.ExpectQuery("select relname,relkind from mo_catalog.mo_tables where reldatabase = ?"+tablesScopePredicate+hiddenHelpersFor(false)+" and relname in (?)").WithArgs(dbName, dbName, tblName).
		WillReturnRows(sqlmock.NewRows([]string{"relname", "relkind"}).AddRow(tblName, catalog.SystemExternalRel))
	createSQL := "CREATE EXTERNAL TABLE `a*/b` (id INT) INFILE{'filepath'='/tmp/rows.csv'}"
	mock.ExpectQuery("show create table `" + dbName + "`.`" + tblName + "`").
		WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow(tblName, createSQL))

	opt := &Options{dbs: []string{dbName}, tables: Tables{{tblName, ""}}}

	r, w, _ := os.Pipe()
	os.Stdout = w
	err = runDumpDataOverStdout(t, opt, context.Background())

	e := w.Close()
	require.Nil(t, e)
	var out bytes.Buffer
	_, e = out.ReadFrom(r)
	require.Nil(t, e)
	os.Stdout = oldStdout

	require.NoError(t, err)
	// A regular mysql client executes /*! ... */ comment content during restore,
	// and plain /* ... */ comments are terminated early by legal table names
	// containing */, so the external-table section must carry no comment at all.
	require.False(t, strings.Contains(out.String(), "/*"),
		"external table section must not emit comments, table %q can terminate block comments early", tblName)
	require.Equal(t, "SET foreign_key_checks = 0;\n\nSET @MODUMP_SCRIPT_SAVED_SQL_MODE=@@SESSION.sql_mode;\nSET SESSION sql_mode=(SELECT TRIM(BOTH ',' FROM REPLACE(CONCAT(',',@@session.sql_mode,','),',NO_BACKSLASH_ESCAPES,',',')));\n\n\nDROP TABLE IF EXISTS `a*/b`;\n"+createSQL+";\n\n\nSET foreign_key_checks = 1;\n", out.String())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestViewOrder(t *testing.T) {
	start := 1
	createTable := []string{
		"create table t1(a int);",
		"create view t4 as select * from t2, t3;",
		"create view t2 as select * from t1;",
		"create view t3 as select * from t2;",
		"create view t6 as select * from t4, t5;",
		"create view t5 as select * from t4;",
	}
	tables := []Table{
		{Name: "t1"},
		{Name: "t4"},
		{Name: "t2"},
		{Name: "t3"},
		{Name: "t6"},
		{Name: "t5"},
	}
	createTarget := []string{
		"create table t1(a int);",
		"create view t2 as select * from t1;",
		"create view t3 as select * from t2;",
		"create view t4 as select * from t2, t3;",
		"create view t5 as select * from t4;",
		"create view t6 as select * from t4, t5;",
	}
	tableTarget := []Table{
		{Name: "t1"},
		{Name: "t2"},
		{Name: "t3"},
		{Name: "t4"},
		{Name: "t5"},
		{Name: "t6"},
	}
	views := make([]dumpView, 0, len(tables)-start)
	for i := start; i < len(tables); i++ {
		views = append(views, dumpView{name: viewName{"db", tables[i].Name}, create: createTable[i]})
	}
	ordered, err := orderDumpViews(context.Background(), views, viewSQLMode{lowerCaseTableNames: 1})
	require.NoError(t, err)
	require.Len(t, ordered, len(tables)-start)
	for i, view := range ordered {
		require.Equal(t, createTarget[i+start], view.create)
		require.Equal(t, tableTarget[i+start].Name, view.name.name)
	}
}

func Test_toCsvFields(t *testing.T) {
	text := func(s string) []any { return []any{makeValue(s)} }
	textNull := func() []any { return []any{makeNullValue()} }
	varcharCol := []*Column{{Name: "col1", Type: "varchar"}}

	kases := []struct {
		name         string
		args         []any
		cols         []*Column
		enableEscape bool
		wantLine     string
		wantNull     bool
	}{
		// legacy: every backslash is escaped exactly once
		{"backslashes", text("\\10\\36\\86\\"), varcharCol, false, "\\\\10\\\\36\\\\86\\\\", false},
		// SQL NULL must not collide with the NULL marker \N
		{"sql null", textNull(), varcharCol, false, "", true},
		// a literal text \N is escaped so LOAD DATA reads it back as text
		{"text marker N", text("\\N"), varcharCol, false, "\\\\N", false},
		// a text \N must survive -enable-escape as well
		{"text marker N escape", text("\\N"), varcharCol, true, "\\\\N", false},
		{"text backslashes N", text("\\\\N"), varcharCol, false, "\\\\\\\\N", false},
		{"text null word", text("NULL"), varcharCol, false, "NULL", false},
		// -enable-escape escapes ',' for string columns exactly once
		{"comma escape", text("a,b"), varcharCol, true, "a\\,b", false},
		{"comma no escape", text("a,b"), varcharCol, false, "a,b", false},
	}
	for _, kase := range kases {
		t.Run(kase.name, func(t *testing.T) {
			line := make([]string, len(kase.args))
			nulls := make([]bool, len(kase.args))
			toCsvFields(kase.args, kase.cols, line, nulls, kase.enableEscape)
			assert.Equal(t, kase.wantLine, line[0])
			assert.Equal(t, kase.wantNull, nulls[0])
		})
	}
}

func Test_toCsvLine(t *testing.T) {
	text := func(s string) []any { return []any{makeValue(s)} }
	varcharCol := []*Column{{Name: "col1", Type: "varchar"}}

	kases := []struct {
		name         string
		args         []any
		cols         []*Column
		enableEscape bool
		delim        rune
		want         string
	}{
		// legacy content, no quoting needed
		{"backslashes", text("\\10\\36\\86\\"), varcharCol, false, '\t', "\\\\10\\\\36\\\\86\\\\\n"},
		// SQL NULL is written as the unquoted \N marker
		{"sql null", []any{makeNullValue()}, varcharCol, false, ',', "\\N\n"},
		// text \N
		{"text marker N", text("\\N"), varcharCol, false, ',', "\\\\N\n"},
		// a literal text NULL must be quoted, or LOAD DATA reads it as SQL NULL
		{"text null word", text("NULL"), varcharCol, false, ',', "\"NULL\"\n"},
		{"text null word lower", text("null"), varcharCol, false, ',', "\"null\"\n"},
		// framing quotes
		{"comma quoted", text("a,b"), varcharCol, false, ',', "\"a,b\"\n"},
		{"double quote", text("a\"b"), varcharCol, false, ',', "\"a\"\"b\"\n"},
		{"line feed", text("a\nb"), varcharCol, false, ',', "\"a\nb\"\n"},
		{"empty string", text(""), varcharCol, false, ',', "\"\"\n"},
		// -enable-escape: ',' escaped once, tab delimiter, no quotes
		{"comma escaped no quote", text("a,b"), varcharCol, true, '\t', "a\\,b\n"},
		// alternate field delimiter from -csv-field-delimiter
		{"pipe delimiter", text("a|b"), varcharCol, false, '|', "\"a|b\"\n"},
		{"text null with pipe delimiter", text("NULL"), varcharCol, false, '|', "\"NULL\"\n"},
		// binary (non-UTF-8) values must survive byte-identical
		{"binary", []any{makeValue("\xff\xfe")}, []*Column{{Name: "col1", Type: "blob"}}, false, ',', "\xff\xfe\n"},
		{"binary with quote", []any{makeValue("\xff\"\xfe")}, []*Column{{Name: "col1", Type: "blob"}}, false, ',', "\"\xff\"\"\xfe\"\n"},
		// whitespace-leading values must be quoted: unquoted whitespace-only
		// records are dropped by older loaders
		{"leading space", text(" a"), varcharCol, false, ',', "\" a\"\n"},
		{"space only", text(" "), varcharCol, false, ',', "\" \"\n"},
		{"tabs only", text("\t\t"), varcharCol, false, ',', "\"\t\t\"\n"},
		{"nbsp only", text("  "), varcharCol, false, ',', "\"  \"\n"},
	}
	for _, kase := range kases {
		t.Run(kase.name, func(t *testing.T) {
			line := make([]string, len(kase.args))
			nulls := make([]bool, len(kase.args))
			bb := bytes.Buffer{}
			err := toCsvLine(&bb, kase.delim, kase.args, kase.cols, line, nulls, kase.enableEscape)
			assert.NoError(t, err)
			assert.Equal(t, kase.want, bb.String())
		})
	}
}

// Empty fields retain their record framing independently of column position,
// delimiter, escape mode, type, and the previous row's NULL state.
func Test_toCsvLine_emptyFields(t *testing.T) {
	for _, delim := range []rune{',', '|', '界'} {
		for _, escape := range []bool{false, true} {
			for _, typ := range []string{"varchar", "varbinary"} {
				t.Run(fmt.Sprintf("%c/escape=%t/%s", delim, escape, typ), func(t *testing.T) {
					cols := []*Column{{Name: "v", Type: typ}}
					line, nulls := make([]string, 1), make([]bool, 1)
					var out bytes.Buffer
					for _, value := range []any{makeValue("ordinary"), makeNullValue(), makeValue(""), makeValue(""), makeNullValue()} {
						require.NoError(t, toCsvLine(&out, delim, []any{value}, cols, line, nulls, escape))
					}
					require.Equal(t, "ordinary\n\\N\n\"\"\n\"\"\n\\N\n", out.String())
					for _, tc := range []struct {
						name   string
						values []any
						want   []string
					}{
						{"both_empty", []any{makeValue(""), makeValue("")}, []string{"\"\"", "\"\""}},
						{"empty_null", []any{makeValue(""), makeNullValue()}, []string{"\"\"", "\\N"}},
						{"null_empty", []any{makeNullValue(), makeValue("")}, []string{"\\N", "\"\""}},
						{"positions", []any{makeValue(""), makeValue("x"), makeValue(""), makeValue("y"), makeValue("")}, []string{"\"\"", "x", "\"\"", "y", "\"\""}},
					} {
						t.Run(tc.name, func(t *testing.T) {
							columns := make([]*Column, len(tc.values))
							for i := range columns {
								columns[i] = &Column{Type: typ}
							}
							var output bytes.Buffer
							require.NoError(t, toCsvLine(&output, delim, tc.values, columns, make([]string, len(columns)), make([]bool, len(columns)), escape))
							require.Equal(t, strings.Join(tc.want, string(delim))+"\n", output.String())
						})
					}
					broken := &csvFlushErrorWriter{}
					require.ErrorIs(t, toCsvLine(broken, delim, []any{makeValue("")}, cols, line, nulls, escape), io.ErrClosedPipe)
					require.Equal(t, 1, broken.writes)
				})
			}
		}
	}
}

func TestToCsvEmptyRows(t *testing.T) {
	db, mock := exportTestDB(t)
	mock.ExpectQuery("select v").WillReturnRows(sqlmock.NewRows([]string{"v"}).
		AddRow("ordinary").AddRow(nil).AddRow("").AddRow("").AddRow(nil)).RowsWillBeClosed()
	rows, err := db.Query("select v")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rows.Close()) })
	var output bytes.Buffer
	var value sql.RawBytes
	require.NoError(t, toCsv(rows, &output, []any{&value}, []*Column{{Name: "v", Type: "VARCHAR"}}, &csvConfig{fieldDelimiter: ','}))
	require.Equal(t, "ordinary\n\\N\n\"\"\n\"\"\n\\N\n", output.String())
	require.NoError(t, mock.ExpectationsWereMet())
}

// Every whitespace-only record is quoted so older loaders do not skip it.
func Test_toCsvLine_whitespaceOnlyRows(t *testing.T) {
	cols := []*Column{{Name: "col1", Type: "varchar"}}
	bb := bytes.Buffer{}
	line := make([]string, 1)
	nulls := make([]bool, 1)
	rows := []string{" ", "\t", " ", "  \t "}
	for _, row := range rows {
		err := toCsvLine(&bb, ',', []any{makeValue(row)}, cols, line, nulls, false)
		assert.NoError(t, err)
	}
	got := bb.String()
	assert.Equal(t, len(rows), strings.Count(got, "\n"))
	assert.Equal(t, "\" \"\n\"\t\"\n\" \"\n\"  \t \"\n", got)
}

// matrixone#30638: a single row larger than net-buffer-length must be
// emitted exactly once: the carried-over oversized row must not duplicate
// the INSERT header in the output statement.
func Test_showInsertOversizedRow(t *testing.T) {
	payload := strings.Repeat("x", 2048)
	db, mock, err := sqlmock.New()
	require.Nil(t, err)
	defer db.Close()
	mock.ExpectQuery(".*").WillReturnRows(
		sqlmock.NewRows([]string{"id", "payload"}).AddRow("1", payload))
	r, err := db.Query("select id, payload from t")
	require.Nil(t, err)

	args := []any{new(sql.RawBytes), new(sql.RawBytes)}
	cols := []*Column{{Name: "id", Type: "int"}, {Name: "payload", Type: "varchar"}}
	bufPool := &sync.Pool{New: func() any { return &bytes.Buffer{} }}

	var bb bytes.Buffer
	err = showInsert(r, args, cols, quoteIdentifier("t"), bufPool, 1024, sinkOver(&bb))
	out := bb.String()

	require.Nil(t, err)
	require.Equal(t, 1, strings.Count(out, "INSERT INTO `t` VALUES "), out)
	require.Contains(t, out, payload)
}

func Test_checkFieldDelimiter(t *testing.T) {
	for _, tt := range []struct {
		name, value string
		want        rune
		wantErr     string
	}{
		{name: "empty", wantErr: "invalid utf8 character"},
		{name: "multiple ascii", value: "fdaf", wantErr: "multiple utf8 characters"},
		{name: "replacement rune", value: string(utf8.RuneError), wantErr: "invalid utf8 character"},
		{name: "invalid utf8", value: string([]byte{0xff}), wantErr: "invalid utf8 character"},
		{name: "space", value: " ", want: ' '},
		{name: "comma", value: ",", want: ','},
		{name: "single quote", value: "'", want: '\''},
		{name: "double quote", value: "\"", wantErr: "invalid utf8 character"},
		{name: "line feed", value: "\n", wantErr: "invalid utf8 character"},
		{name: "carriage return", value: "\r", wantErr: "invalid utf8 character"},
		{name: "nul", value: "\x00", wantErr: "invalid utf8 character"},
		{name: "backslash", value: "\\", wantErr: "csv field delimiter cannot be backslash"},
		{name: "multiple multibyte", value: "中文", wantErr: "multiple utf8 characters"},
		{name: "multibyte", value: "中", want: '中'},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := checkFieldDelimiter(context.Background(), tt.value)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Zero(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestGetDatabases(t *testing.T) {
	// create mock database
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("Failed to create mock database: %v", err)
	}
	defer db.Close()

	ctx := context.Background()

	rows := sqlmock.NewRows([]string{"Database"}).
		AddRow("db1").
		AddRow("db2").
		AddRow("db3")

	mock.ExpectQuery("show databases").WillReturnRows(rows)

	conn = db
	databases, err := getDatabases(ctx)

	// check the results
	assert.NoError(t, err)
	expected := []string{"db1", "db2", "db3"}
	if len(databases) != len(expected) {
		t.Errorf("Unexpected number of databases. Expected: %d, Got: %d", len(expected), len(databases))
	}

	for i, db := range databases {
		if db != expected[i] {
			t.Errorf("Unexpected database name at index %d. Expected: %s, Got: %s", i, expected[i], db)
		}
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("Unfulfilled expectations: %s", err)
	}
}

func TestGetCreateDB(t *testing.T) {
	// create mock database
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("Failed to create mock database: %v", err)
	}
	defer db.Close()

	rows := sqlmock.NewRows([]string{"Database", "Create"}).
		AddRow("db1", "CREATE DATABASE db1").
		AddRow("db2", "CREATE DATABASE db2").
		AddRow("db3", "CREATE DATABASE db3")

	mock.ExpectQuery("show create database").WillReturnRows(rows)
	conn = db

	// check the results
	createDB, err := getCreateDB("db1")
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}

	expectedCreateDB := "CREATE DATABASE db1"
	if createDB != expectedCreateDB {
		t.Errorf("Unexpected create database statement. Expected: %s, Got: %s", expectedCreateDB, createDB)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("Unfulfilled expectations: %s", err)
	}
}

func TestGetCreateTable(t *testing.T) {
	// create mock database
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("Failed to create mock database: %v", err)
	}
	defer db.Close()

	rows := sqlmock.NewRows([]string{"Table", "Create"}).
		AddRow("table1", "CREATE TABLE table1 (id INT, name VARCHAR(255))").
		AddRow("table2", "CREATE TABLE table2 (id INT, age INT)")

	mock.ExpectQuery("show create table").WillReturnRows(rows)
	conn = db

	// check the results
	createTable, err := getCreateTable("db1", "table1")
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}

	expectedCreateTable := "CREATE TABLE table1 (id INT, name VARCHAR(255))"
	if createTable != expectedCreateTable {
		t.Errorf("Unexpected create table statement. Expected: %s, Got: %s", expectedCreateTable, createTable)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("Unfulfilled expectations: %s", err)
	}
}

func TestGetDumpView(t *testing.T) {
	mock, _ := mockDumpOutput(t)
	create := "CREATE VIEW table1_view as SELECT * FROM table1"
	mock.ExpectQuery("select relname,viewdef from mo_catalog.mo_tables where reldatabase = ? and relkind = 'v' and account_id = current_account_id() and relname in (?)").WithArgs("db1", "table1_view").WillReturnRows(sqlmock.NewRows([]string{"relname", "viewdef"}).AddRow("table1_view", viewDefinitionJSON(t, "db1", create, "")))
	view, err := getDumpView(context.Background(), "db1", "table1_view", false)
	require.NoError(t, err)
	require.Equal(t, viewName{"db1", "table1_view"}, view.name)
	require.Equal(t, create, view.create)
	require.NotNil(t, view.definition)
	require.NotNil(t, view.definition.SQLMode)
	require.Empty(t, *view.definition.SQLMode)
	require.NoError(t, mock.ExpectationsWereMet())
}

// runDumpDataOverStdout executes dumpData on a buffered sink and mirrors the
// produced script to real stdout whether or not the dump succeeded. The CLI
// itself stages the script and only publishes complete dumps; this helper
// keeps the merged view tests' "capture stdout" fixtures meaningful by
// reproducing the old streaming observation points for assertions, including
// the partial prefix a failed dump produced before its error.
func runDumpDataOverStdout(t *testing.T, opt *Options, ctx context.Context) error {
	t.Helper()
	var buf bytes.Buffer
	sink := sinkOver(&buf)
	err := opt.dumpData(ctx, sink)
	if err == nil {
		err = sink.Err()
	}
	_, werr := os.Stdout.WriteString(buf.String())
	if err == nil {
		err = werr
	}
	return err
}

// epipeWriter fails every write with EPIPE without any process-level
// signal machinery: SIGPIPE disposition belongs to the real CLI, tests
// only need the error path itself.
type epipeWriter struct{}

func (epipeWriter) Write([]byte) (int, error) { return 0, syscall.EPIPE }

// limitingNoteWriter takes the first note write and fails the second
// (EOF): used to pin that the failing closing note still surfaces while
// the already delivered prefix stays visible (matrixorigin/matrixone#30577).
type limitingNoteWriter struct {
	buf        bytes.Buffer
	failSecond bool
}

func (w *limitingNoteWriter) Write(p []byte) (int, error) {
	if w.failSecond {
		return 0, io.EOF
	}
	w.failSecond = true
	return w.buf.Write(p)
}

// TestWriteSuccessFootnotes covers both note shapes and all failure stages.
// The success marker is always the last byte a reader sees: a failing csv
// note must not leave a complete MODUMP SUCCESS behind (a consumer would
// restore a script whose data files were revoked), and a failing marker
// write must surface instead of a silent exit 0.
func TestWriteSuccessFootnotes(t *testing.T) {
	cost := 3 * time.Second
	restore := "SET SESSION sql_mode=@MODUMP_SCRIPT_SAVED_SQL_MODE;\n\n\n"
	csvNote := "/* !!!MUST KEEP FILE IN CURRENT DIRECTORY, OR YOU SHOULD CHANGE THE PATH IN LOAD DATA STMT!!! */ \n"

	t.Run("marker only", func(t *testing.T) {
		var out bytes.Buffer
		require.NoError(t, writeSuccessFootnotes(&out, cost, false))
		require.Equal(t, restore+"/* MODUMP SUCCESS, COST 3s */\n", out.String())
	})

	t.Run("csv note precedes the marker", func(t *testing.T) {
		var out bytes.Buffer
		require.NoError(t, writeSuccessFootnotes(&out, cost, true))
		require.Equal(t, restore+csvNote+"/* MODUMP SUCCESS, COST 3s */\n", out.String())
	})

	t.Run("mode restore failure is reported", func(t *testing.T) {
		// A writer that fails without touching process signal state: the
		// footnote write only has to surface the error, SIGPIPE handling
		// is the main package's concern, not this unit's.
		err := writeSuccessFootnotes(epipeWriter{}, cost, false)
		require.ErrorIs(t, err, syscall.EPIPE)
	})

	t.Run("csv note failure leaves no marker", func(t *testing.T) {
		// The mode restore succeeds; the following CSV reminder fails.
		w := &limitingNoteWriter{}
		err := writeSuccessFootnotes(w, cost, true)
		require.ErrorIs(t, err, io.EOF)
		require.Equal(t, restore, w.buf.String())
		require.NotContains(t, w.buf.String(), "MODUMP SUCCESS")
	})

	for _, csv := range []bool{false, true} {
		t.Run(fmt.Sprintf("marker failure csv=%v", csv), func(t *testing.T) {
			// Let every preceding write succeed and fail only the marker.
			prefix := restore
			if csv {
				prefix += csvNote
			}
			w := &markerFailureWriter{remaining: len(prefix)}
			require.ErrorIs(t, writeSuccessFootnotes(w, cost, csv), syscall.EPIPE)
			require.Equal(t, prefix, w.buf.String())
		})
	}
}

type markerFailureWriter struct {
	buf       bytes.Buffer
	remaining int
}

func (w *markerFailureWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return 0, syscall.EPIPE
	}
	w.remaining -= len(p)
	return w.buf.Write(p)
}
