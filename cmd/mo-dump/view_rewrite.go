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
	"slices"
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
		// Like the server's lexer, the token after a dot is scanned as a
		// name, even one spelled like a keyword: t.begin.
		scan := scanner.Scan
		if len(tokens) > 0 && tokens[len(tokens)-1].id == '.' {
			scan = scanner.ScanAfterDot
		}
		id, text := scan()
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

// legacyFunctionWords are the words that servers since 9dfe5c1be92e, the
// parser of mo_dump before property graphs, accepted as the name of a SQL
// function and the current parser reserves where a call is: word( ... )
// fails, though the word still parses as any other name. JSON_TABLE is
// reserved everywhere and handled on its own. The list was found by parsing
// a call, a column, a table, an alias, a CTE and a view named by each word of
// both keyword tables with both parsers; extend it when the parser moves.
var legacyFunctionWords = []string{
	"aggregate", "bf16", "bitmap_construct_agg", "bitmap_or_agg", "combinefunc", "cumpositivestreak", "cumrank",
	"dema", "ema", "error", "ewmcorr", "ewmcov", "ewmmean", "ewmstd", "ewmvar", "finalfunc", "float16", "hive",
	"ignored", "initcond", "initfunc", "kama", "max_bad_records", "mfinalfunc", "minitcond", "minvfunc",
	"mmaxdrawdown", "mrank", "msfunc", "mstype", "nested", "nextfunc", "ordinality", "path",
	"quantileexactweighted", "sfunc", "sma", "stype", "t3", "tema", "tmrank", "token_filter", "trima",
	"vecf4", "vecf8", "wilder", "wma",
}

// legacyKeywordDDL rewrites a statement of an older server for the current
// parser, which reserves words that it accepted as names: json_table, which
// the current parser reads only as JSON_TABLE( ... ), and the words of
// legacyFunctionWords where they are called. Where json_table names a
// relation or a column it is quoted: the quoted name binds the same object on
// both. Where a word calls a SQL function, no spelling parses today. There a
// placeholder takes its place, and calls maps each placeholder to the word it
// stands for.
func legacyKeywordDDL(ctx context.Context, ddl, sqlMode string, lowerCaseTableNames int64) (rewritten string, calls map[string]string, ok bool) {
	tokens, ok := scanViewTokens(ddl, sqlMode)
	if !ok {
		return ddl, nil, false
	}
	prefix := "modump_legacy_"
	for strings.Contains(strings.ToLower(ddl), prefix) {
		prefix += "_"
	}
	reserved := func(i int) bool {
		token := tokens[i]
		if token.id == mysql.ID || token.id == mysql.QUOTE_ID || token.id == mysql.STRING {
			return false
		}
		if token.id == mysql.JSON_TABLE {
			return !jsonTableCall(tokens, i)
		}
		return i+1 < len(tokens) && tokens[i+1].id == '(' && slices.Contains(legacyFunctionWords, strings.ToLower(token.text))
	}
	rewrite := func(replace func(placeholder, word string) string) (string, bool) {
		var out strings.Builder
		last, count := 0, 0
		for i, token := range tokens {
			if !reserved(i) {
				continue
			}
			word := ddl[token.start:token.end]
			if !strings.EqualFold(word, token.text) {
				return ddl, false
			}
			out.WriteString(ddl[last:token.start])
			// The suffix keeps one placeholder from being part of another.
			out.WriteString(replace(fmt.Sprintf("%s%d_", prefix, count), word))
			last = token.end
			count++
		}
		out.WriteString(ddl[last:])
		return out.String(), count > 0
	}
	// An ordinary identifier parses in every position the word may take;
	// the parsed statement then tells the calls from the names.
	probe, ok := rewrite(func(placeholder, _ string) string { return placeholder })
	if !ok {
		return ddl, nil, false
	}
	statements, err := mysql.ParseWithSQLMode(ctx, probe, lowerCaseTableNames, sqlMode)
	if err != nil {
		return ddl, nil, false
	}
	called := make(map[string]bool)
	for _, statement := range statements {
		calledFunctions(reflect.ValueOf(statement), called)
		statement.Free()
	}
	calls = make(map[string]string)
	rewritten, ok = rewrite(func(placeholder, word string) string {
		if called[placeholder] {
			calls[placeholder] = word
			return placeholder
		}
		return quoteIdentifier(word)
	})
	return rewritten, calls, ok
}

// calledFunctions collects the names of the functions a parsed node calls.
func calledFunctions(value reflect.Value, names map[string]bool) {
	if !value.IsValid() {
		return
	}
	switch value.Kind() {
	case reflect.Interface, reflect.Pointer:
		if value.IsNil() {
			return
		}
		if call, ok := interfaceOf(value).(*tree.FuncExpr); ok {
			if name, ok := call.Func.FunctionReference.(*tree.UnresolvedName); ok && name.CStrParts[0] != nil {
				names[strings.Clone(name.CStrParts[0].Origin())] = true
			}
		}
		calledFunctions(value.Elem(), names)
	case reflect.Struct:
		for _, field := range nodeFields(value) {
			calledFunctions(field, names)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			calledFunctions(value.Index(i), names)
		}
	}
}

// restoredDDL returns a statement as the dump writes it: the placeholders of
// legacyKeywordDDL become the persisted function name again.
func (analysis viewAnalysis) restoredDDL(ddl string) string {
	for placeholder, word := range analysis.legacyCalls {
		ddl = strings.ReplaceAll(ddl, placeholder, word)
	}
	return ddl
}

// jsonTableCall reports whether the json_table token at i opens a
// JSON_TABLE call. Its grammar is JSON_TABLE(expr, 'path' COLUMNS (...)), so a
// call has 'path' COLUMNS ( directly inside its parentheses. A name followed
// by a column list, as a view, CTE or derived-table alias, never does, even
// when a column is called columns.
func jsonTableCall(tokens []viewToken, i int) bool {
	if i+1 >= len(tokens) || tokens[i+1].id != '(' {
		return false
	}
	depth := 0
	for j := i + 1; j < len(tokens); j++ {
		switch tokens[j].id {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return false
			}
		case mysql.COLUMNS:
			if depth == 1 && tokens[j-1].id == mysql.STRING && j+1 < len(tokens) && tokens[j+1].id == '(' {
				return true
			}
		}
	}
	return false
}

// withoutDatabase removes each qualifier that names database: db.name
// becomes name and db.table.column becomes table.column. It counts the
// qualifiers it removed; a token that only looks like one, such as a table
// alias spelled like the database, is counted too, so the caller compares the
// count with the parsed statement. A keyword is a name after a qualifier, but
// may not be one without it, as json_table: the name left first is quoted.
func withoutDatabase(ddl, sqlMode, database string, lowerCaseTableNames int64) (string, int, bool) {
	tokens, ok := scanViewTokens(ddl, sqlMode)
	if !ok {
		return ddl, 0, false
	}
	var out strings.Builder
	last, removed := 0, 0
	dropped := make(map[int]bool)
	for i, token := range tokens {
		if token.id == mysql.STRING || i+2 >= len(tokens) || tokens[i+1].id != '.' || (i > 0 && tokens[i-1].id == '.') {
			continue
		}
		// db.table.column qualifies a column, whose database the server
		// compares otherwise than a relation's.
		same := sameDatabaseName
		if i+3 < len(tokens) && tokens[i+3].id == '.' {
			same = sameColumnDatabase
		}
		if !same(token.text, database, lowerCaseTableNames) {
			continue
		}
		out.WriteString(ddl[last:token.start])
		last = tokens[i+1].end
		dropped[i], dropped[i+1] = true, true
		// A quoted qualifier may sit between two words, as in not`src`.t:
		// keep them apart.
		if token.start > 0 && last < len(ddl) && identifierByte(ddl[token.start-1]) && identifierByte(ddl[last]) {
			out.WriteByte(' ')
		}
		if name := tokens[i+2]; !scannedAsName(ddl[name.start:name.end], sqlMode) {
			out.WriteString(ddl[last:name.start])
			out.WriteString(quoteIdentifier(ddl[name.start:name.end]))
			last = name.end
		}
		removed++
	}
	out.WriteString(ddl[last:])
	// The text around a removed qualifier meets anew: 1--src. t would
	// become the comment -- t. The result must scan to the same tokens,
	// less the qualifiers, with a name possibly quoted.
	// The server stores the statement with its ordinary block comments
	// replaced by spaces, which can join text again: 1--/* x */t.
	result := out.String()
	after, ok := scanViewTokens(result, sqlMode)
	stored, storedOK := scanViewTokens(withoutBlockComments(result, sqlMode), sqlMode)
	if !ok || !storedOK {
		return ddl, 0, false
	}
	expected := make([]viewToken, 0, len(tokens))
	for i, token := range tokens {
		if !dropped[i] {
			expected = append(expected, token)
		}
	}
	name := func(id int) int {
		if id == mysql.QUOTE_ID {
			return mysql.ID
		}
		return id
	}
	same := func(a, b viewToken) bool { return name(a.id) == name(b.id) && a.text == b.text }
	if !slices.EqualFunc(expected, after, same) || !slices.EqualFunc(expected, stored, same) {
		return ddl, 0, false
	}
	return result, removed, true
}

// withoutBlockComments returns sql as the server stores a view (cleanHint in
// MatrixOne's pkg/sql/plan/build_util.go): each ordinary block comment, but
// not an executable one or one inside it, is removed, and a space keeps the
// text on both sides apart.
func withoutBlockComments(sql, sqlMode string) string {
	if !strings.Contains(sql, "/*") {
		return sql
	}
	scanner := mysql.NewScannerWithSQLMode(dialect.MYSQL, sql, mysql.ParseSQLModeFlags(sqlMode))
	defer mysql.PutScanner(scanner)
	var cleaned strings.Builder
	var copied, previous int
	for scanner.Pos < len(sql) {
		scan := scanner.ScanWithComments
		if previous == '.' {
			scan = scanner.ScanWithCommentsAfterDot
		}
		token, comment := scan()
		if token == mysql.LEX_ERROR {
			return sql
		}
		if token != mysql.COMMENT {
			previous = token
			continue
		}
		if scanner.CommentFlag || !strings.HasPrefix(comment, "/*") || strings.HasPrefix(comment, "/*!") {
			continue
		}
		end := scanner.Pos
		start := end - len(comment)
		cleaned.WriteString(sql[copied:start])
		if start > 0 && end < len(sql) && sql[start-1] > ' ' && sql[end] > ' ' {
			cleaned.WriteByte(' ')
		}
		copied = end
	}
	if copied == 0 {
		return sql
	}
	cleaned.WriteString(sql[copied:])
	return cleaned.String()
}

// identifierByte reports whether b may continue an unquoted name.
func identifierByte(b byte) bool {
	return b == '_' || b == '$' || b >= 0x80 || '0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

// scannedAsName reports whether text, which followed a dot, is still a name
// without the dot: a keyword such as json_table is not.
func scannedAsName(text, sqlMode string) bool {
	scanner := mysql.NewScannerWithSQLMode(dialect.MYSQL, text, mysql.ParseSQLModeFlags(sqlMode))
	defer mysql.PutScanner(scanner)
	id, _ := scanner.Scan()
	return (id == mysql.ID || id == mysql.QUOTE_ID) && scanner.Pos == len(text)
}

// columnQualifiers returns the database and the table of a column given as
// database.table.column, or of database.table.*.
func columnQualifiers(name *tree.UnresolvedName) (database, table string, ok bool) {
	// The parts run backwards from the column, and a star is not a part.
	at := 1
	if name.Star {
		at = 0
	}
	if name.NumParts < at+2 {
		return "", "", false
	}
	return name.CStrParts[at+1].Origin(), name.CStrParts[at].Origin(), true
}

// databaseQualifiers counts the names in a statement that name database:
// relations, the view itself, and columns given as db.table.column or
// db.table.*.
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
				if qualifier, _, ok := columnQualifiers(node); ok && sameColumnDatabase(qualifier, database, lowerCaseTableNames) {
					return 1
				}
				return 0
			}
		}
		return databaseQualifiers(value.Elem(), database, lowerCaseTableNames)
	case reflect.Struct:
		count := 0
		for _, field := range nodeFields(value) {
			count += databaseQualifiers(field, database, lowerCaseTableNames)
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
	// The session's database holds the current table, not its history in
	// the snapshot: there the same name may hold other rows or none.
	if name, found := ownSnapshotRead(analysis.create, database, analysis); found {
		return "", fmt.Errorf("view %s.%s reads %s at a snapshot, which a selection from one database cannot move to the session's database; "+
			"dump this view with its whole database", database, view.name.name, name)
	}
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
	if !parseOneView(analysis.create, analysis, func(created *tree.CreateView) bool {
		return !strippedColumnTableShadowed(created, database, lower)
	}) {
		return "", fmt.Errorf("view %s.%s: without database %s, its names would bind other objects, as a selection from one database restores into the session's database; "+
			"dump this view with its whole database", database, view.name.name, database)
	}
	// Without its qualifier a name may bind something else: src.person read
	// the table, but person may name a CTE of the view, and src.dual names
	// a table where dual is the virtual row source. Every name must bind
	// as before, with the session's database in place of the view's own.
	// The restore server binds CTE names by the current rules, or by the
	// old ones when it predates them; the names must keep their bindings
	// under both. A view that the old rules would bind otherwise, or not at
	// all, follows a guard that fails on such a server: then only the
	// current rules count.
	rules := []bool{false, true}
	if analysis.oldRulesChange != "" {
		rules = []bool{true}
	}
	for _, current := range rules {
		before, beforeOK := relationBindings(analysis.create, database, analysis, current)
		after, afterOK := relationBindings(ddl, database, analysis, current)
		if !beforeOK || !afterOK || !slices.EqualFunc(before, after, func(a, b viewBinding) bool {
			return a.kind == b.kind && a.cte == b.cte && a.name == b.name && sameDatabaseName(a.database, b.database, lower)
		}) {
			return "", fmt.Errorf("view %s.%s: without database %s, its names would bind other objects, as a selection from one database restores into the session's database; "+
				"dump this view with its whole database", database, view.name.name, database)
		}
	}
	if !parseOneView(analysis.create, analysis, func(created *tree.CreateView) bool {
		return !expressionNamesChange(created, database, lower)
	}) {
		return "", fmt.Errorf("view %s.%s: without database %s, a column named after its expression would be renamed, as a selection from one database restores into the session's database; "+
			"give the column an alias, or dump this view with its whole database", database, view.name.name, database)
	}
	return ddl, nil
}

// relationBindings lists what each relation name of the view binds to when
// unqualified names resolve in database, by the current CTE rules or the old
// ones.
func relationBindings(ddl, database string, analysis viewAnalysis, current bool) ([]viewBinding, bool) {
	var bindings []viewBinding
	ok := parseOneView(ddl, analysis, func(created *tree.CreateView) bool {
		collector := viewReferenceCollector{defaultDatabase: database, refs: make(map[viewName]struct{}), current: current, bindings: &bindings}
		return collector.walk(reflect.ValueOf(created.AsSource), nil) == nil
	})
	return bindings, ok
}

// ownSnapshotRead returns a relation of database that the view may read at a
// snapshot: a name qualified with database, or an unqualified name other than
// DUAL that the binding walk does not bind to a CTE. Every table name of the
// definition is looked at, also those of CTEs that nothing reads and of
// clauses the walk passes over. The walk follows the current CTE rules: by
// the analysis, the old rules bind the names of the view the same, or a
// guard keeps the view from servers with the old rules.
func ownSnapshotRead(ddl, database string, analysis viewAnalysis) (name string, found bool) {
	parseOneView(ddl, analysis, func(created *tree.CreateView) bool {
		bound := &viewBindings{ctes: make(map[*tree.TableName]*tree.CTE)}
		collector := viewReferenceCollector{defaultDatabase: database, refs: make(map[viewName]struct{}), current: true, bound: bound}
		// A failed walk binds fewer names to CTEs, which refuses more.
		if collector.walk(reflect.ValueOf(created.AsSource), nil) == nil {
			_ = collector.unreadCTEs()
		}
		var visit func(value reflect.Value)
		visit = func(value reflect.Value) {
			if found || !value.IsValid() {
				return
			}
			switch value.Kind() {
			case reflect.Interface, reflect.Pointer:
				if value.IsNil() {
					return
				}
				if node, ok := interfaceOf(value).(*tree.TableName); ok && node.AtTsExpr != nil {
					// Like the server binder, unqualified DUAL is a virtual
					// row source, whatever snapshot it is given.
					virtual := bound.ctes[node] != nil || string(node.ObjectName) == "dual"
					if node.ExplicitSchema && sameDatabaseName(string(node.SchemaName), database, analysis.lowerCaseTableNames) ||
						!node.ExplicitSchema && !virtual {
						name, found = strings.Clone(string(node.ObjectName)), true
						return
					}
				}
				visit(value.Elem())
			case reflect.Struct:
				for _, field := range nodeFields(value) {
					visit(field)
				}
			case reflect.Slice, reflect.Array:
				for i := 0; i < value.Len(); i++ {
					visit(value.Index(i))
				}
			}
		}
		visit(reflect.ValueOf(created.AsSource))
		return true
	})
	return name, found
}

// expressionNamesChange reports whether a column that its readers may name
// is named after an expression that holds a database qualifier. A select item
// without an alias, other than a column or a star, is named after its
// expression as written: src.person.id + 1 would become person.id + 1. Its
// readers see the names of the columns of the view, of derived tables and of
// CTEs, which name a set operation after its first query, unless a column
// list names them; the names of other subqueries are not seen.
func expressionNamesChange(created *tree.CreateView, database string, lowerCaseTableNames int64) bool {
	const unseen = -1
	// listed returns the first position a column list leaves unnamed. The
	// server takes a list only when it names every column, except for a
	// recursive CTE.
	listed := func(columns int) int {
		if columns > 0 {
			return unseen
		}
		return 0
	}
	// Readers see the names of the columns from position from on.
	var visit func(value reflect.Value, from int) bool
	visit = func(value reflect.Value, from int) bool {
		if !value.IsValid() {
			return false
		}
		switch value.Kind() {
		case reflect.Interface, reflect.Pointer:
			if value.IsNil() {
				return false
			}
			switch node := interfaceOf(value).(type) {
			case *tree.Subquery:
				return visit(reflect.ValueOf(node.Select), unseen)
			case *tree.AliasedTableExpr:
				// A query in the FROM clause is a derived table.
				return visit(reflect.ValueOf(node.Expr), listed(len(node.As.Cols)))
			case *tree.With:
				for _, cte := range node.CTEs {
					first := listed(len(cte.Name.Cols))
					if node.IsRecursive {
						first = len(cte.Name.Cols)
					}
					if visit(reflect.ValueOf(cte.Stmt), first) {
						return true
					}
				}
				return false
			case *tree.UnionClause:
				// A set operation is named after its first query.
				return visit(reflect.ValueOf(node.Left), from) || visit(reflect.ValueOf(node.Right), unseen)
			}
			return visit(value.Elem(), from)
		case reflect.Struct:
			for _, field := range nodeFields(value) {
				if visit(field, from) {
					return true
				}
			}
		case reflect.Slice, reflect.Array:
			if items, ok := interfaceOf(value).(tree.SelectExprs); ok {
				return itemNamesChange(items, from, database, lowerCaseTableNames) ||
					slices.ContainsFunc(items, func(item tree.SelectExpr) bool { return visit(reflect.ValueOf(item.Expr), unseen) })
			}
			for i := 0; i < value.Len(); i++ {
				if visit(value.Index(i), from) {
					return true
				}
			}
		}
		return false
	}
	return visit(reflect.ValueOf(created.AsSource), listed(len(created.ColNames)))
}

// itemNamesChange reports whether a select item from position from on, or
// none when from is negative, is named after an expression that holds a
// database qualifier.
func itemNamesChange(items tree.SelectExprs, from int, database string, lowerCaseTableNames int64) bool {
	if from < 0 {
		return false
	}
	position := 0
	for _, item := range items {
		// SAMPLE returns a column for each argument, named like a select
		// item of its own.
		named := tree.Exprs{item.Expr}
		if sample, ok := item.Expr.(*tree.SampleExpr); ok {
			named, _ = sample.GetColumns()
		}
		for _, expr := range named {
			column, isColumn := expr.(*tree.UnresolvedName)
			_, isStar := expr.(tree.UnqualifiedStar)
			if isStar || isColumn && column.Star {
				// How many columns a star returns is not known here: those
				// after it may be past the end of the list.
				from = 0
			}
			if position >= from && !isColumn && (item.As == nil || item.As.Empty()) &&
				databaseQualifiers(reflect.ValueOf(expr), database, lowerCaseTableNames) > 0 {
				return true
			}
			position++
		}
	}
	return false
}

// sameDatabaseName reports whether two spellings name one catalog database
// under the view's lower_case_table_names: a relation's qualifier, a default
// database or the view's own database. Only 1 folds them; with 2 the server
// looks the database up as written, so Src and src, which a change from 0
// may leave side by side, are two databases.
func sameDatabaseName(a, b string, lowerCaseTableNames int64) bool {
	// The server's own folding: its catalog compares the folded names
	// exactly, so names that only Unicode case folding equates, such as ς
	// and σ, stay distinct.
	return a == b || (lowerCaseTableNames == 1 && tree.NewCStr(a, 1).Compare() == tree.NewCStr(b, 1).Compare())
}

// sameColumnDatabase reports whether the database qualifier of a column,
// db.table.column, may name database. The server folds a column's qualifier
// under every lower_case_table_names but 0 and matches it with the folded or
// the stored database of each relation, so with 2 SRC.t.id reads src.t too.
func sameColumnDatabase(qualifier, database string, lowerCaseTableNames int64) bool {
	return qualifier == database || (lowerCaseTableNames != 0 && tree.NewCStr(qualifier, 1).Compare() == tree.NewCStr(database, 1).Compare())
}
