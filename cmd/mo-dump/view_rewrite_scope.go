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
// A relation database.name becomes name, which a CTE of the view may also be
// called. Servers resolve such a name by different CTE scope rules: by the
// current ones a name masked by a later declaration of the same WITH reads
// the enclosing CTE of that name, by the old ones the catalog. The binding
// comparison below models the old rules only, so any CTE of that name
// refuses the rewrite.
//
// A column database.table.column becomes table.column, which another relation
// called table may bind: a CTE of the view, or an alias or a table of another
// database in the FROM clause of the column's query block or of a block that
// encloses it. A relation of a nested block is out of the column's scope.
func strippedNameShadowed(created *tree.CreateView, database string, lowerCaseTableNames int64) bool {
	ctes := viewCTENames(reflect.ValueOf(created.AsSource))
	// Compared without case: a name that may bind elsewhere under any
	// setting refuses the rewrite.
	named := func(names []string, name string) bool {
		return slices.ContainsFunc(names, func(other string) bool { return strings.EqualFold(other, name) })
	}
	shadowed := false
	var visit func(reflect.Value, []string)
	visit = func(value reflect.Value, scope []string) {
		if shadowed || !value.IsValid() {
			return
		}
		switch value.Kind() {
		case reflect.Interface, reflect.Pointer:
			if value.IsNil() {
				return
			}
			if value.CanInterface() {
				switch node := value.Interface().(type) {
				case *tree.UnresolvedName:
					if node.NumParts >= 3 && sameDatabaseName(node.CStrParts[2].Origin(), database, lowerCaseTableNames) {
						shadowed = named(scope, node.CStrParts[1].Origin())
					}
					return
				case *tree.TableName:
					if node.ExplicitSchema && sameDatabaseName(string(node.SchemaName), database, lowerCaseTableNames) && named(ctes, string(node.ObjectName)) {
						shadowed = true
						return
					}
				case *tree.Select:
					// The block's ORDER BY and LIMIT see its FROM clauses.
					scope = append(slices.Clip(scope), blockRelations(node.Select, database, lowerCaseTableNames)...)
				case *tree.SelectClause:
					scope = append(slices.Clip(scope), fromRelations(reflect.ValueOf(node.From), database, lowerCaseTableNames)...)
				}
			}
			visit(value.Elem(), scope)
		case reflect.Struct:
			for i := 0; i < value.NumField(); i++ {
				if value.Type().Field(i).IsExported() {
					visit(value.Field(i), scope)
				}
			}
		case reflect.Slice, reflect.Array:
			for i := 0; i < value.Len(); i++ {
				visit(value.Index(i), scope)
			}
		}
	}
	visit(reflect.ValueOf(created.AsSource), ctes)
	return shadowed
}

// viewCTENames lists the names of every CTE the view declares.
func viewCTENames(value reflect.Value) []string {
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
			if cte, ok := interfaceOf(value).(*tree.CTE); ok && cte.Name != nil {
				names = append(names, string(cte.Name.Alias))
			}
			visit(value.Elem())
		case reflect.Struct:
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

// blockRelations lists the relations the FROM clauses of a query block
// introduce, through its set operations and parentheses.
func blockRelations(statement tree.SelectStatement, database string, lowerCaseTableNames int64) []string {
	switch node := statement.(type) {
	case *tree.SelectClause:
		return fromRelations(reflect.ValueOf(node.From), database, lowerCaseTableNames)
	case *tree.UnionClause:
		return append(blockRelations(node.Left, database, lowerCaseTableNames), blockRelations(node.Right, database, lowerCaseTableNames)...)
	case *tree.ParenSelect:
		if node.Select != nil {
			return blockRelations(node.Select.Select, database, lowerCaseTableNames)
		}
	}
	return nil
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
