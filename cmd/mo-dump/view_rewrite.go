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
	"strings"

	"github.com/matrixorigin/matrixone/pkg/sql/parsers/dialect"
	"github.com/matrixorigin/matrixone/pkg/sql/parsers/dialect/mysql"
	"github.com/matrixorigin/matrixone/pkg/sql/parsers/tree"
)

// viewToken is one token of a persisted view statement, located in the
// statement text by the server's own scanner.
type viewToken struct {
	id         int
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
		id, _ := scanner.Scan()
		if id == 0 {
			return tokens, true
		}
		if id == mysql.LEX_ERROR || scanner.MysqlSpecialComment != nil {
			return nil, false
		}
		start := scanner.PrePos + len(ddl[scanner.PrePos:scanner.Pos]) - len(strings.TrimLeft(ddl[scanner.PrePos:scanner.Pos], " \t\r\n"))
		tokens = append(tokens, viewToken{id: id, start: start, end: scanner.Pos})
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

// withoutViewDatabase removes the database qualifier from the view name of a
// CREATE VIEW statement: CREATE ... VIEW [IF NOT EXISTS] db.name. The caller
// parses the result to confirm it names the same view without a database.
func withoutViewDatabase(ddl string, sqlMode string) (string, bool) {
	tokens, ok := scanViewTokens(ddl, sqlMode)
	if !ok {
		return ddl, false
	}
	i := 0
	for i < len(tokens) && tokens[i].id != mysql.VIEW {
		i++
	}
	i++
	for i < len(tokens) && (tokens[i].id == mysql.IF || tokens[i].id == mysql.NOT || tokens[i].id == mysql.EXISTS) {
		i++
	}
	if i+1 >= len(tokens) || tokens[i+1].id != '.' {
		return ddl, false
	}
	return ddl[:tokens[i].start] + ddl[tokens[i+1].end:], true
}

// sessionViewDDL returns the statement that creates the view in the restore
// session's database, where a single-database selection puts its tables and
// graphs: the view's own database name is removed. A view whose unqualified
// names bind in another database cannot follow, since the restore could only
// reach that database by its name.
func sessionViewDDL(view dumpView, analysis viewAnalysis) (string, error) {
	if analysis.usesDefaultDatabase && !sameDatabaseName(view.defaultDatabase(), view.name.database, analysis.lowerCaseTableNames) {
		return "", fmt.Errorf("view %s.%s resolves unqualified names in database %s: a selection from one database restores into the session's database, "+
			"so dump this view with a selection from both databases or with its whole database", view.name.database, view.name.name, view.defaultDatabase())
	}
	if !analysis.qualifiedName {
		return analysis.create, nil
	}
	ddl, ok := withoutViewDatabase(analysis.create, analysis.sqlMode)
	if ok {
		statements, err := mysql.ParseWithSQLMode(context.Background(), ddl, analysis.lowerCaseTableNames, analysis.sqlMode)
		ok = err == nil && len(statements) == 1
		if ok {
			created, isView := statements[0].(*tree.CreateView)
			ok = isView && created.Name != nil && !created.Name.ExplicitSchema
		}
		for _, statement := range statements {
			statement.Free()
		}
	}
	if !ok {
		return "", fmt.Errorf("view %s.%s: cannot remove the database from its name", view.name.database, view.name.name)
	}
	return ddl, nil
}

// sameDatabaseName compares a persisted default database with the catalog
// name under the view's lower_case_table_names, which may fold its spelling.
func sameDatabaseName(a, b string, lowerCaseTableNames int64) bool {
	return a == b || (lowerCaseTableNames != 0 && strings.EqualFold(a, b))
}
