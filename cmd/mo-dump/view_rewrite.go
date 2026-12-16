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
	"fmt"
	"reflect"
	"strings"

	"github.com/matrixorigin/matrixone/pkg/sql/parsers/dialect"
	"github.com/matrixorigin/matrixone/pkg/sql/parsers/dialect/mysql"
	"github.com/matrixorigin/matrixone/pkg/sql/parsers/tree"
)

// viewToken is one token of a persisted view statement, located in the
// statement text by the server's own scanner.
type viewToken struct {
	id         int
	text       string
	start, end int
}

// scanViewTokens returns the statement's tokens, or false when a token cannot
// be located in the text: an executable comment is scanned from its own
// buffer, and a lexical error ends the scan. Callers then keep the text.
func scanViewTokens(ddl string, sqlMode string) ([]viewToken, bool) {
	scanner := mysql.NewScannerWithSQLMode(dialect.MYSQL, ddl, mysql.ParseSQLModeFlags(sqlMode))
	defer mysql.PutScanner(scanner)
	var tokens []viewToken
	for {
		id, text := scanner.Scan()
		if id == 0 {
			return tokens, true
		}
		if id == mysql.LEX_ERROR || scanner.MysqlSpecialComment != nil {
			return nil, false
		}
		start := scanner.PrePos + len(ddl[scanner.PrePos:scanner.Pos]) - len(strings.TrimLeft(ddl[scanner.PrePos:scanner.Pos], " \t\r\n"))
		tokens = append(tokens, viewToken{id: id, text: text, start: start, end: scanner.Pos})
	}
}

// quoteJSONTableIdentifiers quotes json_table where it names a relation or a
// column. Servers before JSON_TABLE support accepted it unquoted, and persisted
// such views as written; the current parser reserves the word and reads it
// only as JSON_TABLE( ... ). The quoted name binds the same object on both.
func quoteJSONTableIdentifiers(ddl string, sqlMode string) (string, bool) {
	tokens, ok := scanViewTokens(ddl, sqlMode)
	if !ok {
		return ddl, false
	}
	var out strings.Builder
	last := 0
	for i, token := range tokens {
		if token.id != mysql.JSON_TABLE || (i+1 < len(tokens) && tokens[i+1].id == '(') {
			continue
		}
		word := ddl[token.start:token.end]
		if !strings.EqualFold(word, "json_table") {
			return ddl, false
		}
		out.WriteString(ddl[last:token.start])
		out.WriteString(quoteIdentifier(word))
		last = token.end
	}
	if last == 0 {
		return ddl, false
	}
	out.WriteString(ddl[last:])
	return out.String(), true
}

// withoutDatabase removes each qualifier that names database: db.name
// becomes name and db.table.column becomes table.column. It counts the
// qualifiers it removed; a token that only looks like one, such as a table
// alias spelled like the database, is counted too, so the caller compares the
// count with the parsed statement.
func withoutDatabase(ddl, sqlMode, database string, lowerCaseTableNames int64) (string, int, bool) {
	tokens, ok := scanViewTokens(ddl, sqlMode)
	if !ok {
		return ddl, 0, false
	}
	var out strings.Builder
	last, removed := 0, 0
	for i, token := range tokens {
		if token.id == mysql.STRING || i+1 == len(tokens) || tokens[i+1].id != '.' || (i > 0 && tokens[i-1].id == '.') ||
			!sameDatabaseName(token.text, database, lowerCaseTableNames) {
			continue
		}
		out.WriteString(ddl[last:token.start])
		last = tokens[i+1].end
		removed++
	}
	out.WriteString(ddl[last:])
	return out.String(), removed, true
}

// databaseQualifiers counts the names in a statement that name database:
// relations, the view itself, and columns given as db.table.column.
func databaseQualifiers(value reflect.Value, database string, lowerCaseTableNames int64) int {
	if !value.IsValid() {
		return 0
	}
	switch value.Kind() {
	case reflect.Interface, reflect.Pointer:
		if value.IsNil() {
			return 0
		}
		if value.CanInterface() {
			switch node := value.Interface().(type) {
			case *tree.TableName:
				if node.ExplicitSchema && sameDatabaseName(string(node.SchemaName), database, lowerCaseTableNames) {
					return 1 + databaseQualifiers(reflect.ValueOf(node.AtTsExpr), database, lowerCaseTableNames)
				}
			case *tree.UnresolvedName:
				if node.NumParts >= 3 && sameDatabaseName(node.CStrParts[2].Origin(), database, lowerCaseTableNames) {
					return 1
				}
				return 0
			}
		}
		return databaseQualifiers(value.Elem(), database, lowerCaseTableNames)
	case reflect.Struct:
		count := 0
		for i := 0; i < value.NumField(); i++ {
			if value.Type().Field(i).IsExported() {
				count += databaseQualifiers(value.Field(i), database, lowerCaseTableNames)
			}
		}
		return count
	case reflect.Slice, reflect.Array:
		count := 0
		for i := 0; i < value.Len(); i++ {
			count += databaseQualifiers(value.Index(i), database, lowerCaseTableNames)
		}
		return count
	}
	return 0
}

// parseOneView parses a CREATE VIEW statement and passes it to check.
func parseOneView(ddl string, analysis viewAnalysis, check func(*tree.CreateView) bool) bool {
	statements, err := mysql.ParseWithSQLMode(context.Background(), ddl, analysis.lowerCaseTableNames, analysis.sqlMode)
	defer func() {
		for _, statement := range statements {
			statement.Free()
		}
	}()
	if err != nil || len(statements) != 1 {
		return false
	}
	created, isView := statements[0].(*tree.CreateView)
	return isView && check(created)
}

// sessionViewDDL returns the statement that creates the view in the restore
// session's database, where a single-database selection puts its tables and
// graphs. Every name of the view's own database moves with it: unqualified
// names already bind in the session's database, and the database qualifier is
// removed from the others, so the view reads the restored objects and not the
// source database. A view whose unqualified names bind in another database
// cannot follow, since the restore could only reach that database by its name.
func sessionViewDDL(view dumpView, analysis viewAnalysis) (string, error) {
	if analysis.usesDefaultDatabase && !sameDatabaseName(view.defaultDatabase(), view.name.database, analysis.lowerCaseTableNames) {
		return "", fmt.Errorf("view %s.%s resolves unqualified names in database %s: a selection from one database restores into the session's database, "+
			"so dump this view with a selection from both databases or with its whole database", view.name.database, view.name.name, view.defaultDatabase())
	}
	database, lower := view.name.database, analysis.lowerCaseTableNames
	want := 0
	if !parseOneView(analysis.create, analysis, func(created *tree.CreateView) bool {
		want = databaseQualifiers(reflect.ValueOf(created), database, lower)
		return true
	}) {
		return "", fmt.Errorf("view %s.%s: cannot parse its definition", database, view.name.name)
	}
	if want == 0 {
		return analysis.create, nil
	}
	ddl, removed, ok := withoutDatabase(analysis.create, analysis.sqlMode, database, lower)
	// The removed qualifiers must be exactly the parsed ones, and the
	// result must name neither the database nor a database for the view.
	ok = ok && removed == want && parseOneView(ddl, analysis, func(created *tree.CreateView) bool {
		return created.Name != nil && !created.Name.ExplicitSchema && databaseQualifiers(reflect.ValueOf(created), database, lower) == 0
	})
	if !ok {
		return "", fmt.Errorf("view %s.%s: cannot remove database %s from its names, as a selection from one database restores into the session's database; "+
			"dump this view with its whole database", database, view.name.name, database)
	}
	return ddl, nil
}

// sameDatabaseName compares a persisted default database with the catalog
// name under the view's lower_case_table_names, which may fold its spelling.
func sameDatabaseName(a, b string, lowerCaseTableNames int64) bool {
	return a == b || (lowerCaseTableNames != 0 && strings.EqualFold(a, b))
}
