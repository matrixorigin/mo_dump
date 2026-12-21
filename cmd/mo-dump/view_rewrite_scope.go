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
	"reflect"
	"slices"

	"github.com/matrixorigin/matrixone/pkg/sql/parsers/tree"
)

// strippedNameShadowed reports whether a name that loses database may bind
// another object than before.
//
// A relation database.name becomes name, which a CTE in scope may also be
// called. Servers resolve such a name by different CTE scope rules: by the
// current ones a name masked by a later declaration of the same WITH reads
// the enclosing CTE of that name, by the old ones the catalog. The binding
// comparison below models the old rules only, so any CTE of that name in
// scope of the relation refuses the rewrite. Both rule sets look up CTE names
// only in enclosing WITH clauses.
//
// A column database.table.column becomes table.column, which another relation
// called table may bind: a CTE in scope, or an alias or a table of another
// database in the FROM clause of the column's query block or of a block that
// encloses it. A relation of a nested block, or of another branch of a set
// operation, is out of the column's scope.
//
// The server binds a CTE body in the scope of its declaration: the blocks
// that enclose the declaring query and the CTEs declared before it, but not
// the declaring query's FROM clause. All the CTEs of a recursive WITH are
// taken to be in scope of each of its bodies.
func strippedNameShadowed(created *tree.CreateView, database string, lowerCaseTableNames int64) bool {
	shadowed := false
	// ctes are the CTE names in scope; relations also hold the aliases and
	// tables of other databases that a column qualifier may bind.
	var visit func(value reflect.Value, ctes, relations []string)
	visitQuery := func(query *tree.Select, ctes, relations []string) {
		blockCTEs, blockRels := blockNames(query, ctes, database, lowerCaseTableNames)
		inner, innerRelations := appendNames(ctes, blockCTEs), appendNames(relations, blockCTEs, blockRels)
		// The CTEs of the layers outside this one in a parenthesized chain.
		var declared []string
		for layer := query; layer != nil && !shadowed; {
			if layer.With != nil {
				names := cteNames(layer.With.CTEs)
				for i, cte := range layer.With.CTEs {
					visible := appendNames(declared, names[:i])
					if layer.With.IsRecursive {
						visible = appendNames(declared, names)
					}
					visit(reflect.ValueOf(cte.Stmt), appendNames(ctes, visible), appendNames(relations, visible))
				}
				declared = appendNames(declared, names)
			}
			value := reflect.ValueOf(layer).Elem()
			for i := 0; i < value.NumField(); i++ {
				if field := value.Type().Field(i); field.IsExported() && field.Name != "With" && field.Name != "Select" {
					visit(value.Field(i), inner, innerRelations)
				}
			}
			paren, ok := layer.Select.(*tree.ParenSelect)
			if !ok {
				visit(reflect.ValueOf(layer.Select), inner, innerRelations)
				break
			}
			layer = paren.Select
		}
	}
	visit = func(value reflect.Value, ctes, relations []string) {
		if shadowed || !value.IsValid() {
			return
		}
		switch value.Kind() {
		case reflect.Interface, reflect.Pointer:
			if value.IsNil() {
				return
			}
			switch node := interfaceOf(value).(type) {
			case *tree.UnresolvedName:
				if qualifier, table, ok := columnQualifiers(node); ok && sameColumnDatabase(qualifier, database, lowerCaseTableNames) {
					shadowed = slices.ContainsFunc(relations, func(name string) bool { return sameIdentifier(name, table) })
				}
				return
			case *tree.TableName:
				if node.ExplicitSchema && sameDatabaseName(string(node.SchemaName), database, lowerCaseTableNames) &&
					slices.ContainsFunc(ctes, func(name string) bool { return sameIdentifier(name, string(node.ObjectName)) }) {
					shadowed = true
					return
				}
			case *tree.Select:
				visitQuery(node, ctes, relations)
				return
			case *tree.SelectClause:
				relations = appendNames(relations, fromRelations(reflect.ValueOf(node.From), ctes, database, lowerCaseTableNames))
			case *tree.UnpivotTableExpr:
				// The source of UNPIVOT is bound in a context of its own,
				// where its relations are seen by its join conditions.
				visit(reflect.ValueOf(node.Source), ctes, appendNames(relations, fromRelations(reflect.ValueOf(node.Source), ctes, database, lowerCaseTableNames)))
				return
			}
			visit(value.Elem(), ctes, relations)
		case reflect.Struct:
			for _, field := range nodeFields(value) {
				visit(field, ctes, relations)
			}
		case reflect.Slice, reflect.Array:
			for i := 0; i < value.Len(); i++ {
				visit(value.Index(i), ctes, relations)
			}
		}
	}
	visit(reflect.ValueOf(created.AsSource), nil, nil)
	return shadowed
}

// sameIdentifier reports whether a relation name may bind a qualifier. The
// server compares names folded by strings.ToLower, so names that only
// Unicode case folding equates, such as ς and σ, stay distinct. The folded
// comparison holds under every lower_case_table_names: with 0 the server
// still folds the unaliased tables of its case-insensitive system databases.
func sameIdentifier(a, b string) bool {
	return a == b || tree.NewCStr(a, 1).Compare() == tree.NewCStr(b, 1).Compare()
}

// appendNames returns names followed by more, without changing names.
func appendNames(names []string, more ...[]string) []string {
	return append(slices.Clip(names), slices.Concat(more...)...)
}

// cteNames lists the names a WITH clause declares, in order.
func cteNames(ctes []*tree.CTE) []string {
	names := make([]string, 0, len(ctes))
	for _, cte := range ctes {
		if cte.Name != nil {
			names = append(names, string(cte.Name.Alias))
		}
	}
	return names
}

// blockNames lists the CTEs a query declares and the relations its FROM
// clause introduces. The server binds a chain of parenthesized queries in
// one context, so its outer ORDER BY and LIMIT see the declarations and the
// FROM clause of every layer. The branches of a set operation are bound in
// contexts of their own, and the result's ORDER BY sees none of them.
func blockNames(query *tree.Select, ctes []string, database string, lowerCaseTableNames int64) (names, relations []string) {
	for query != nil {
		if query.With != nil {
			names = append(names, cteNames(query.With.CTEs)...)
		}
		switch node := query.Select.(type) {
		case *tree.SelectClause:
			return names, fromRelations(reflect.ValueOf(node.From), appendNames(ctes, names), database, lowerCaseTableNames)
		case *tree.ParenSelect:
			query = node.Select
		default:
			return names, nil
		}
	}
	return names, nil
}

// fromRelations lists the relation names of a FROM clause that a column
// qualifier may bind, other than the database's own tables: aliases and
// tables of other databases. An alias of the database's own table is left
// out: its binding keeps the table's database, so database.alias.column and
// alias.column both read it. Queries nested in the clause, such as derived
// tables, keep their own FROM clauses to themselves.
func fromRelations(value reflect.Value, ctes []string, database string, lowerCaseTableNames int64) []string {
	var names []string
	var visit func(reflect.Value)
	visit = func(value reflect.Value) {
		if !value.IsValid() {
			return
		}
		switch value.Kind() {
		case reflect.Interface, reflect.Pointer:
			if value.IsNil() {
				return
			}
			switch node := interfaceOf(value).(type) {
			case *tree.Select, *tree.SelectClause, *tree.ParenSelect, *tree.UnionClause, *tree.Subquery:
				return
			case *tree.TableName:
				if node.ExplicitSchema && !sameDatabaseName(string(node.SchemaName), database, lowerCaseTableNames) {
					names = append(names, string(node.ObjectName))
				}
			case *tree.AliasedTableExpr:
				if ownTable(node.Expr, ctes, database, lowerCaseTableNames) {
					return
				}
				// An alias replaces the name of what it renames: only the
				// alias may qualify a column.
				if node.As.Alias != "" {
					names = append(names, string(node.As.Alias))
					return
				}
			case *tree.AliasClause:
				names = append(names, string(node.Alias))
			case *tree.UnpivotTableExpr:
				// UNPIVOT keeps its alias outside an AliasClause, and binds
				// its source in a context of its own: only the alias is seen.
				names = append(names, string(node.Alias))
				return
			}
			visit(value.Elem())
		case reflect.Struct:
			if alias, ok := interfaceOf(value).(tree.AliasClause); ok {
				names = append(names, string(alias.Alias))
			}
			for _, field := range nodeFields(value) {
				visit(field)
			}
		case reflect.Slice, reflect.Array:
			for i := 0; i < value.Len(); i++ {
				visit(value.Index(i))
			}
		}
	}
	visit(value)
	return names
}

// ownTable reports whether a FROM item is a catalog table of database: one
// qualified with it, or an unqualified name that neither a CTE in scope nor
// DUAL takes, which binds in the view's default database, database itself.
func ownTable(expr tree.TableExpr, ctes []string, database string, lowerCaseTableNames int64) bool {
	table, ok := expr.(*tree.TableName)
	if !ok {
		return false
	}
	name := string(table.ObjectName)
	if table.ExplicitSchema {
		return sameDatabaseName(string(table.SchemaName), database, lowerCaseTableNames)
	}
	return name != "dual" && !slices.ContainsFunc(ctes, func(cte string) bool { return sameIdentifier(cte, name) })
}

// nodeFields returns the parts of a parsed node that a walk visits: its
// exported fields, or the arguments of SAMPLE, which the parser keeps in an
// unexported field. No other node of the parser hides a part.
func nodeFields(value reflect.Value) []reflect.Value {
	if sample, ok := interfaceOf(value).(tree.SampleExpr); ok {
		columns, _ := sample.GetColumns()
		return []reflect.Value{reflect.ValueOf(columns)}
	}
	fields := make([]reflect.Value, 0, value.NumField())
	for i := 0; i < value.NumField(); i++ {
		if value.Type().Field(i).IsExported() {
			fields = append(fields, value.Field(i))
		}
	}
	return fields
}

// interfaceOf returns the value as an interface, or nil when reflection may
// not expose it.
func interfaceOf(value reflect.Value) any {
	if !value.CanInterface() {
		return nil
	}
	return value.Interface()
}
