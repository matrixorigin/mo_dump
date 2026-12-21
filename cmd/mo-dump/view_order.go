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

	"github.com/matrixorigin/matrixone/pkg/sql/parsers/tree"
)

type viewSQLMode struct {
	lowerCaseTableNames int64
	ansiQuotes          bool
	noBackslashEscapes  bool
	sqlMode             string
}

// The export session supplies catalog identity rules only, never view syntax.
func getViewCatalogMode(ctx context.Context) (viewSQLMode, error) {
	var mode viewSQLMode
	err := conn.QueryRowContext(ctx, "select @@lower_case_table_names").Scan(&mode.lowerCaseTableNames)
	if err != nil {
		return mode, err
	}
	if mode.lowerCaseTableNames < 0 || mode.lowerCaseTableNames > 2 {
		return mode, fmt.Errorf("unsupported lower_case_table_names: %d", mode.lowerCaseTableNames)
	}
	return mode, nil
}

type viewCTE struct {
	// id numbers the declarations of one walk in the order they are met.
	id        int
	statement tree.Statement
	scope     *viewCTEScope
	name      string
	positions map[string]int
	ordinal   int
	recursive bool
	visiting  bool
	done      bool
}

func (c *viewCTE) masked(name string) bool {
	if c == nil {
		return false
	}
	position, exists := c.positions[name]
	return exists && position > c.ordinal
}

// A query block has both lexical declarations and an active binding state.
// An inner WITH replaces declarations, but cannot shadow its active mask.
type viewCTEScope struct {
	parent   *viewCTEScope
	bindings map[string]*viewCTE
	active   *viewCTE
}

func newViewCTEScope(parent *viewCTEScope) *viewCTEScope {
	scope := &viewCTEScope{parent: parent}
	// Match NewBindContext: CTE binding children inherit the current local
	// map and state. Replacing the active state later does not erase parents.
	if parent != nil && parent.active != nil {
		scope.bindings = parent.bindings
		scope.active = parent.active
	}
	return scope
}

func (s *viewCTEScope) lookup(name string) *viewCTE {
	for ; s != nil; s = s.parent {
		if s.active.masked(name) {
			return nil
		}
		if binding := s.bindings[name]; binding != nil {
			return binding
		}
	}
	return nil
}

type viewReferenceCollector struct {
	defaultDatabase     string
	refs                map[viewName]struct{}
	usesDefaultDatabase bool
	pending             []*viewCTE
	// bindings, when not nil, records what each relation name binds to, in
	// walk order.
	bindings *[]viewBinding
	// cteTables, when not nil, records the table names bound to a CTE.
	cteTables map[*tree.TableName]struct{}
}

// viewBinding is what one relation name of a view binds to: a catalog
// relation, a historical read of one, a graph, a CTE declaration or DUAL.
type viewBinding struct {
	kind     string
	database string
	name     string
	cte      int
}

func (c *viewReferenceCollector) bind(binding viewBinding) {
	if c.bindings != nil {
		// The parser reuses its buffers once the statement is freed.
		binding.database, binding.name = strings.Clone(binding.database), strings.Clone(binding.name)
		*c.bindings = append(*c.bindings, binding)
	}
}

// Walk the complete AST, not token spellings. Only TableName is a relation;
// ON/projection identifiers and index-hint names cannot introduce dependencies.
// Query-expression branches, ORDER BY, ODBC joins and nested expressions all
// remain visible without maintaining a second SQL grammar in this client.
func (c *viewReferenceCollector) walk(value reflect.Value, scope *viewCTEScope) error {
	if !value.IsValid() {
		return nil
	}
	if value.Kind() == reflect.Interface {
		if value.IsNil() {
			return nil
		}
		return c.walk(value.Elem(), scope)
	}
	if value.Kind() == reflect.Ptr && value.IsNil() {
		return nil
	}
	if value.CanInterface() {
		switch node := value.Interface().(type) {
		case *tree.Select:
			return c.selectReferences(node, scope)
		case *tree.SampleExpr:
			columns, _ := node.GetColumns()
			return c.walk(reflect.ValueOf(columns), scope)
		case tree.SampleExpr:
			columns, _ := node.GetColumns()
			return c.walk(reflect.ValueOf(columns), scope)
		case *tree.FuncExpr:
			// The server reads the sequence of NEXTVAL, CURRVAL and SETVAL
			// in the view's saved default database, whatever the argument
			// names: base_binder passes that database to the call.
			if name, ok := node.Func.FunctionReference.(*tree.UnresolvedName); ok && name.NumParts == 1 && name.CStrParts[0] != nil &&
				slices.Contains([]string{"nextval", "currval", "setval"}, strings.ToLower(name.CStrParts[0].Origin())) {
				c.usesDefaultDatabase = true
			}
		case *tree.GraphTable:
			// GRAPH_TABLE names its graph without a database, and the server
			// binds it in the view's default database. Graphs are dumped
			// before every view, so the edge orders nothing today, but the
			// view needs its default database at restore. Labels name graph
			// elements, not relations; the pattern's expressions may hold
			// subqueries and are walked below.
			if node.Graph != nil && !node.Graph.Empty() {
				c.usesDefaultDatabase = true
				c.refs[viewName{strings.Clone(c.defaultDatabase), strings.Clone(node.Graph.Compare())}] = struct{}{}
				c.bind(viewBinding{kind: "graph", database: c.defaultDatabase, name: node.Graph.Compare()})
			}
			return c.children(value, scope)
		case *tree.TableName:
			name := string(node.ObjectName)
			if name == "" {
				return nil
			}
			// Like the server binder, unqualified DUAL is a virtual row
			// source even when a same-named persistent relation exists.
			if !node.ExplicitSchema && name == "dual" {
				c.bind(viewBinding{kind: "dual"})
				return nil
			}
			if !node.ExplicitSchema {
				binding := scope.lookup(name)
				// A nested WITH may declare the name again: only the
				// declaration being bound is a reference to itself.
				if binding != nil && binding == scope.active && !binding.recursive {
					return fmt.Errorf("nonrecursive CTE %s references itself", name)
				}
				if binding != nil {
					if binding.statement == nil {
						return fmt.Errorf("empty CTE definition: %s", name)
					}
					c.bind(viewBinding{kind: "cte", cte: binding.id})
					if c.cteTables != nil {
						c.cteTables[node] = struct{}{}
					}
					if !binding.visiting && !binding.done {
						binding.visiting = true
						err := c.cteReferences(binding)
						binding.visiting = false
						if err != nil {
							return err
						}
						binding.done = true
					}
					return nil
				}
			}
			database := c.defaultDatabase
			if node.ExplicitSchema {
				database = string(node.SchemaName)
			} else {
				c.usesDefaultDatabase = true
			}
			if node.AtTsExpr != nil {
				// DUAL/CTE binding above ignores qualifiers. Only a catalog
				// historical relation excludes the current-object edge.
				c.bind(viewBinding{kind: "historical", database: database, name: name})
				return c.walk(reflect.ValueOf(node.AtTsExpr), scope)
			}
			if name != "" {
				// Token names were normalized by the saved parser context;
				// the default database is already bound, not a token to fold.
				c.refs[viewName{strings.Clone(database), strings.Clone(name)}] = struct{}{}
				c.bind(viewBinding{kind: "relation", database: database, name: name})
			}
			return nil
		}
	}
	return c.children(value, scope)
}

// The parser builds an acyclic syntax tree. Unexported implementation fields
// are leaves; no AST node is changed and parser pools retain their normal owner.
func (c *viewReferenceCollector) children(value reflect.Value, scope *viewCTEScope, skip ...string) error {
	switch value.Kind() {
	case reflect.Ptr:
		return c.children(value.Elem(), scope, skip...)
	case reflect.Struct:
		for i := 0; i < value.NumField(); i++ {
			field := value.Type().Field(i)
			if field.IsExported() && !slices.Contains(skip, field.Name) {
				if err := c.walk(value.Field(i), scope); err != nil {
					return err
				}
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			if err := c.walk(value.Index(i), scope); err != nil {
				return err
			}
		}
	}
	return nil
}

// unreadCTEs walks the CTEs that the completed walk of the view did not read.
func (c *viewReferenceCollector) unreadCTEs() error {
	for i := 0; i < len(c.pending); i++ {
		binding := c.pending[i]
		if binding.done {
			continue
		}
		binding.visiting = true
		err := c.cteReferences(binding)
		binding.visiting = false
		binding.done = true
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *viewReferenceCollector) cteReferences(binding *viewCTE) error {
	// bindCte replaces the active state on a child of the declaration
	// context, rather than accumulating every mask from its use site.
	scope := newViewCTEScope(binding.scope)
	scope.active = binding
	var query *tree.Select
	switch statement := binding.statement.(type) {
	case *tree.Select:
		query = statement
	case *tree.ParenSelect:
		query = statement.Select
	default:
		return fmt.Errorf("expected query in CTE %s", binding.name)
	}
	// bindCte calls getSelectTree before binding the body: discarded CTE
	// entry wrappers contribute neither WITH nor tails. This is distinct
	// from ordinary bindSelect, which retains its parenthesis-chain tails.
	for {
		paren, ok := query.Select.(*tree.ParenSelect)
		if !ok {
			break
		}
		query = paren.Select
	}
	return c.selectInScope(query, scope)
}

func (c *viewReferenceCollector) selectReferences(query *tree.Select, parent *viewCTEScope) error {
	return c.selectInScope(query, newViewCTEScope(parent))
}

func (c *viewReferenceCollector) selectInScope(query *tree.Select, scope *viewCTEScope) error {
	// bindSelect strips this entire parenthesis chain in one BindContext.
	// All tails therefore see the final block's WITH, not the scope that
	// happened to be active before entering a ParenSelect child.
	var layers []*tree.Select
	for {
		layers = append(layers, query)
		if query.With != nil {
			// A later WITH replaces this block's local declarations; it
			// does not turn the previous local declarations into a parent.
			scope = c.viewScopeForWith(query, scope)
		}
		paren, ok := query.Select.(*tree.ParenSelect)
		if !ok {
			break
		}
		query = paren.Select
	}
	if err := c.walk(reflect.ValueOf(query.Select), scope); err != nil {
		return err
	}
	for _, layer := range layers {
		if err := c.children(reflect.ValueOf(layer), scope, "With", "Select"); err != nil {
			return err
		}
	}
	return nil
}

func (c *viewReferenceCollector) viewScopeForWith(query *tree.Select, scope *viewCTEScope) *viewCTEScope {
	bindings := make(map[string]*viewCTE, len(query.With.CTEs))
	positions := make(map[string]int, len(query.With.CTEs))
	for i, cte := range query.With.CTEs {
		positions[string(cte.Name.Alias)] = i
	}
	scope.bindings = bindings
	for i, cte := range query.With.CTEs {
		// Match newCTEDeclarationContext: retain this block's local map
		// and active state, but detach the declaration from this block.
		declaration := &viewCTEScope{parent: scope.parent, bindings: bindings, active: scope.active}
		name := string(cte.Name.Alias)
		bindings[name] = &viewCTE{
			id: len(c.pending), statement: cte.Stmt, scope: declaration, name: name,
			positions: positions, ordinal: i, recursive: query.With.IsRecursive,
		}
		c.pending = append(c.pending, bindings[name])
	}
	return scope
}
