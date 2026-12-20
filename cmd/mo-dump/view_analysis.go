// Copyright 2026 Matrix Origin
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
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

type viewAnalysis struct {
	references          map[viewName]struct{}
	advisory            map[viewName]struct{}
	usesDefaultDatabase bool
	create              string
	// The parser environment of create.
	sqlMode string
	// How a server with the old CTE scope rules would bind a view saved by
	// the current ones differently; empty when it binds the view the same.
	oldRulesChange      string
	lowerCaseTableNames int64
	// The placeholders in create for calls of a function that the current
	// parser cannot read, each with the word it stands for (restoredDDL).
	legacyCalls map[string]string
}

func analyzeView(ctx context.Context, database, ddl string, mode viewSQLMode) (viewAnalysis, error) {
	sqlMode := mode.sqlMode
	if mode.ansiQuotes {
		sqlMode += ",ANSI_QUOTES"
	}
	if mode.noBackslashEscapes {
		sqlMode += ",NO_BACKSLASH_ESCAPES"
	}
	var legacyCalls map[string]string
	statements, err := mysql.ParseWithSQLMode(ctx, ddl, mode.lowerCaseTableNames, sqlMode)
	if err != nil {
		rewritten, calls, changed := legacyJSONTableDDL(ctx, ddl, sqlMode, mode.lowerCaseTableNames)
		if !changed {
			return viewAnalysis{}, err
		}
		var retryErr error
		if statements, retryErr = mysql.ParseWithSQLMode(ctx, rewritten, mode.lowerCaseTableNames, sqlMode); retryErr != nil {
			return viewAnalysis{}, err
		}
		ddl, legacyCalls = rewritten, calls
	}
	defer func() {
		for _, statement := range statements {
			statement.Free()
		}
	}()
	if len(statements) != 1 {
		return viewAnalysis{}, fmt.Errorf("expected one CREATE VIEW statement")
	}
	var query *tree.Select
	switch view := statements[0].(type) {
	case *tree.CreateView:
		query = view.AsSource
	case *tree.AlterView:
		query = view.AsSource
		// A persisted ALTER source needs CREATE on an empty target. Replace only
		// the validated statement verb, never reformat literals, names or the query.
		scanner := mysql.NewScanner(dialect.MYSQL, ddl)
		token, _ := scanner.Scan()
		start, end := scanner.PrePos, scanner.Pos
		mysql.PutScanner(scanner)
		if token != mysql.ALTER {
			return viewAnalysis{}, fmt.Errorf("expected ALTER VIEW verb")
		}
		raw := ddl[start:end]
		leading := len(raw) - len(strings.TrimLeft(raw, " \t\r\n"))
		ddl = ddl[:start+leading] + "CREATE" + ddl[end:]
	default:
		return viewAnalysis{}, fmt.Errorf("expected CREATE VIEW or ALTER VIEW")
	}
	collector := viewReferenceCollector{defaultDatabase: database, refs: make(map[viewName]struct{}), current: mode.cteScope == cteScopeCurrent}
	collector.bound = &viewBindings{ctes: make(map[*tree.TableName]*tree.CTE)}
	if err := collector.walk(reflect.ValueOf(query), nil); err != nil {
		return viewAnalysis{}, err
	}
	var oldRules string
	if mode.cteScope == cteScopeUnmarked {
		if err := checkCTEReplay(database, query, &collector); err != nil {
			return viewAnalysis{}, err
		}
	} else {
		oldRules = oldRulesChange(database, query, &collector)
	}
	collector.bound = nil
	analysis := viewAnalysis{
		references: collector.refs, usesDefaultDatabase: collector.usesDefaultDatabase, create: ddl,
		sqlMode: sqlMode, lowerCaseTableNames: mode.lowerCaseTableNames, oldRulesChange: oldRules, legacyCalls: legacyCalls,
	}
	// Required expansion finishes first. Optional prerequisites can improve
	// portability to older eager binders, but never invalidate a lazy view.
	collector.refs = make(map[viewName]struct{})
	if err := collector.unreadCTEs(); err != nil {
		collector.refs = nil
	}
	analysis.advisory = collector.refs
	return analysis, nil
}
