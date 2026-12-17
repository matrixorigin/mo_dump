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
	"strings"

	"github.com/matrixorigin/matrixone/pkg/sql/parsers/tree"
)

// strippedNameShadowed reports whether a name that loses database may bind
// another object than before.
//
// A relation database.name becomes name, which a CTE in scope may also be
// called. Servers resolve such a name by different CTE scope rules: by the
// current ones a name masked by a later declaration of the same WITH reads
// the enclosing CTE of that name, by the old ones the catalog. The binding
// comparison below models the old rules only, so any CTE of that name that a
// WITH enclosing the relation declares refuses the rewrite. Both rule sets
// look up CTE names only in enclosing WITH clauses.
//
// A column database.table.column becomes table.column, which another relation
// called table may bind: a CTE in scope, or an alias or a table of another
// database in the FROM clause of the column's query block or of a block that
// encloses it. A relation of a nested block, or of another branch of a set
// operation, is out of the column's scope.
func strippedNameShadowed(created *tree.CreateView, database string, lowerCaseTableNames int64) bool {
	// Compared without case: a name that may bind elsewhere under any
	// setting refuses the rewrite.
	named := func(names []string, name string) bool {
		return slices.ContainsFunc(names, func(other string) bool { return strings.EqualFold(other, name) })
	}
	shadowed := false
	// ctes are the CTE names in scope; relations also hold the aliases and
	// tables of other databases that a column qualifier may bind.
	var visit func(value reflect.Value, ctes, relations []string)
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
				if node.NumParts >= 3 && sameDatabaseName(node.CStrParts[2].Origin(), database, lowerCaseTableNames) {
					shadowed = named(relations, node.CStrParts[1].Origin())
				}
				return
			case *tree.TableName:
				if node.ExplicitSchema && sameDatabaseName(string(node.SchemaName), database, lowerCaseTableNames) && named(ctes, string(node.ObjectName)) {
					shadowed = true
					return
				}
			case *tree.Select:
				blockCTEs, blockRels := blockNames(node, database, lowerCaseTableNames)
				ctes = append(slices.Clip(ctes), blockCTEs...)
				relations = append(append(slices.Clip(relations), blockCTEs...), blockRels...)
			case *tree.SelectClause:
				relations = append(slices.Clip(relations), fromRelations(reflect.ValueOf(node.From), database, lowerCaseTableNames)...)
			}
			visit(value.Elem(), ctes, relations)
		case reflect.Struct:
			for i := 0; i < value.NumField(); i++ {
				if value.Type().Field(i).IsExported() {
					visit(value.Field(i), ctes, relations)
				}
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

// blockNames lists the CTEs a query declares and the relations its FROM
// clause introduces. The server binds a chain of parenthesized queries in
// one context, so its outer ORDER BY and LIMIT see the declarations and the
// FROM clause of every layer. The branches of a set operation are bound in
// contexts of their own, and the result's ORDER BY sees none of them.
func blockNames(query *tree.Select, database string, lowerCaseTableNames int64) (ctes, relations []string) {
	for query != nil {
		if query.With != nil {
			for _, cte := range query.With.CTEs {
				if cte.Name != nil {
					ctes = append(ctes, string(cte.Name.Alias))
				}
			}
		}
		switch node := query.Select.(type) {
		case *tree.SelectClause:
			return ctes, fromRelations(reflect.ValueOf(node.From), database, lowerCaseTableNames)
		case *tree.ParenSelect:
			query = node.Select
		default:
			return ctes, nil
		}
	}
	return ctes, nil
}

// fromRelations lists the relation names of a FROM clause that a column
// qualifier may bind, other than the database's own tables: aliases and
// tables of other databases. Queries nested in the clause, such as derived
// tables, keep their own FROM clauses to themselves.
func fromRelations(value reflect.Value, database string, lowerCaseTableNames int64) []string {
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
			case *tree.AliasClause:
				names = append(names, string(node.Alias))
			}
			visit(value.Elem())
		case reflect.Struct:
			if alias, ok := interfaceOf(value).(tree.AliasClause); ok {
				names = append(names, string(alias.Alias))
			}
			for i := 0; i < value.NumField(); i++ {
				if value.Type().Field(i).IsExported() {
					visit(value.Field(i))
				}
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

// interfaceOf returns the value as an interface, or nil when reflection may
// not expose it.
func interfaceOf(value reflect.Value) any {
	if !value.CanInterface() {
		return nil
	}
	return value.Interface()
}
