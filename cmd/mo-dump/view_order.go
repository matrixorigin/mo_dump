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
	cteScope            cteScopeGeneration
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
	ast       *tree.CTE
	with      *tree.With
	scope     *viewCTEScope
	name      string
	// The declarations of the same WITH, by name.
	block     map[string]*viewCTE
	ordinal   int
	recursive bool
	// Current rules: the enclosing definition this declaration displaced.
	shadowed *viewCTE
	// shadowed was declared in the same frame, by an earlier WITH of the
	// same chain of parenthesized queries.
	overwrote bool
	visiting  bool
	done      bool
}

func (c *viewCTE) masked(name string) bool {
	if c == nil {
		return false
	}
	peer := c.block[name]
	return peer != nil && peer.ordinal > c.ordinal
}

// A query block has both lexical declarations and an active binding state.
// An inner WITH replaces declarations, but cannot shadow its active mask.
type viewCTEScope struct {
	parent   *viewCTEScope
	bindings map[string]*viewCTE
	active   *viewCTE
	// Every WITH of the query's chain is declared in this one frame.
	oneFrame bool
	// The CTEs whose bodies enclose this scope, innermost first.
	owners *viewCTEOwner
}

func newViewCTEScope(parent *viewCTEScope) *viewCTEScope {
	scope := &viewCTEScope{parent: parent}
	// Match NewBindContext: CTE binding children inherit the current local
	// map and state. Replacing the active state later does not erase parents.
	if parent != nil {
		scope.owners = parent.owners
		if parent.active != nil {
			scope.bindings = parent.bindings
			scope.active = parent.active
		}
	}
	return scope
}

// lookup resolves an unqualified relation name to a CTE by the old rules, or
// returns nil for a catalog relation. A name masked by a later declaration of
// the same WITH is a catalog relation. A nonrecursive CTE whose body encloses
// the lookup is not in scope there, so the lookup goes on outward (findCTE);
// the one being bound is returned for the caller to refuse.
func (s *viewCTEScope) lookup(name string) *viewCTE {
	for scope := s; scope != nil; scope = scope.parent {
		if scope.active.masked(name) {
			return nil
		}
		if binding := scope.bindings[name]; binding != nil {
			if !binding.recursive && binding != s.active && s.inBinding(binding) {
				continue
			}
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
	// current binds CTE names by the current server rules, not the old ones.
	current bool
	// When set, how each unqualified relation name was bound, and the first
	// construct whose clauses the two rules apply differently.
	bound   *viewBindings
	changed string
	// bindings, when not nil, records what each relation name binds to, in
	// walk order.
	bindings *[]viewBinding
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
				var binding *viewCTE
				if c.current {
					// A nonrecursive CTE is not in scope in its own body.
					binding = scope.find(name)
				} else {
					binding = scope.lookup(name)
					// A nested WITH may declare the name again: only the
					// declaration being bound is a reference to itself.
					if binding != nil && binding == scope.active && !binding.recursive {
						return fmt.Errorf("nonrecursive CTE %s references itself", name)
					}
				}
				c.bound.add(node, binding)
				if binding != nil {
					if binding.statement == nil {
						return fmt.Errorf("empty CTE definition: %s", name)
					}
					c.bind(viewBinding{kind: "cte", cte: binding.id})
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
	scope.owners = &viewCTEOwner{cte: binding, next: scope.owners}
	var query *tree.Select
	switch statement := binding.statement.(type) {
	case *tree.Select:
		query = statement
	case *tree.ParenSelect:
		query = statement.Select
	default:
		return fmt.Errorf("expected query in CTE %s", binding.name)
	}
	if c.current {
		if binding.recursive {
			if statements := recursiveMembers(query, binding.name, true); statements != nil {
				return c.currentRecursiveBody(query, statements, scope, binding)
			}
		}
		// The current rules bind the whole body, wrappers included.
		return c.bodyInScope(query, scope)
	}
	if binding.recursive && (recursiveMembers(query, binding.name, false) == nil) != (recursiveMembers(query, binding.name, true) == nil) {
		// The old server counts a qualified name as the recursion, and
		// looks through no parenthesized member.
		c.change("the old and the current rules split the body of recursive CTE " + binding.name + " differently")
	}
	// bindCte calls getSelectTree before binding the body: discarded CTE
	// entry wrappers contribute neither WITH nor tails. This is distinct
	// from ordinary bindSelect, which retains its parenthesis-chain tails.
	for {
		paren, ok := query.Select.(*tree.ParenSelect)
		if !ok {
			break
		}
		if hasQueryClauses(query) {
			c.change("the old rules drop the clauses around the parenthesized body of CTE " + binding.name)
		}
		query = paren.Select
	}
	if binding.recursive {
		if statements := recursiveMembers(query, binding.name, false); statements != nil {
			// bindRecursiveCte binds the anchor and each member as a query of
			// its own, without the body's WITH and clauses.
			for _, statement := range statements {
				if err := c.selectInScope(&tree.Select{Select: statement}, newViewCTEScope(scope)); err != nil {
					return err
				}
			}
			return nil
		}
	}
	return c.selectInScope(query, scope)
}

// currentRecursiveBody binds the body of a recursive CTE as the current
// bindRecursiveCte does: the WITH of every query of the body's chain is
// declared on one scope of its own, which knows the recursion only as an
// owner, so its CTEs see no mask of the recursion. The anchor and each member
// bind below it as a query of their own, with the recursion active. The
// body's other clauses hold no relation.
func (c *viewReferenceCollector) currentRecursiveBody(query *tree.Select, statements []tree.SelectStatement, scope *viewCTEScope, binding *viewCTE) error {
	scope.active = nil
	if binding.scope != nil {
		scope.active = binding.scope.active
	}
	scope.oneFrame = true
	for layer := query; ; {
		if layer.With != nil {
			scope = c.viewScopeForWith(layer, scope)
		}
		paren, ok := layer.Select.(*tree.ParenSelect)
		if !ok || paren.Select == nil {
			break
		}
		layer = paren.Select
	}
	for _, statement := range statements {
		member := newViewCTEScope(scope)
		member.active = binding
		if err := c.selectInScope(&tree.Select{Select: statement}, member); err != nil {
			return err
		}
	}
	return nil
}

// recursiveMembers returns the anchor and the recursive members that the
// server binds the body of a recursive CTE as (bindCte, checkRecursiveCTE),
// or nil when it binds the body as one query. Each level of a left-deep
// UNION whose right query reads the CTE in its first FROM item adds a
// member. The current server looks through a parenthesized right query,
// whose WITH may declare the name again, and binds a body whose own WITH
// declares the name as an ordinary CTE (bodyWithDeclaresName).
func recursiveMembers(query *tree.Select, name string, current bool) []tree.SelectStatement {
	shadowed := false
	for {
		shadowed = shadowed || (current && withDeclares(query.With, name))
		paren, ok := query.Select.(*tree.ParenSelect)
		if !ok || paren.Select == nil {
			break
		}
		query = paren.Select
	}
	if shadowed {
		return nil
	}
	var members []tree.SelectStatement
	left := query.Select
	for {
		union, ok := left.(*tree.UnionClause)
		if !ok || union.Type != tree.UNION {
			break
		}
		right, rightShadowed := union.Right, false
		for current {
			paren, ok := right.(*tree.ParenSelect)
			if !ok || paren.Select == nil {
				break
			}
			rightShadowed = rightShadowed || withDeclares(paren.Select.With, name)
			right = paren.Select.Select
		}
		clause, ok := right.(*tree.SelectClause)
		if !ok || clause.From == nil || len(clause.From.Tables) == 0 ||
			recursiveReads(clause.From.Tables[0], name, current, rightShadowed) != 1 {
			break
		}
		members = append(members, union.Right)
		left = union.Left
	}
	if members == nil {
		return nil
	}
	return append([]tree.SelectStatement{left}, members...)
}

// recursiveReads counts the reads of a recursive CTE in a FROM item
// (checkRecursiveTable). The current server counts unqualified names only.
func recursiveReads(table tree.TableExpr, name string, current, shadowed bool) int {
	switch node := table.(type) {
	case *tree.TableName:
		if string(node.ObjectName) != name || (current && (shadowed || node.SchemaName != "")) {
			return 0
		}
		return 1
	case *tree.JoinTableExpr:
		return recursiveReads(node.Left, name, current, shadowed) + recursiveReads(node.Right, name, current, shadowed)
	case *tree.ParenTableExpr:
		return recursiveReads(node.Expr, name, current, shadowed)
	case *tree.AliasedTableExpr:
		return recursiveReads(node.Expr, name, current, shadowed)
	}
	return 0
}

// withDeclares reports whether a WITH declares a CTE of that name.
func withDeclares(with *tree.With, name string) bool {
	return with != nil && slices.ContainsFunc(with.CTEs, func(cte *tree.CTE) bool { return string(cte.Name.Alias) == name })
}

func (c *viewReferenceCollector) selectReferences(query *tree.Select, parent *viewCTEScope) error {
	return c.selectInScope(query, newViewCTEScope(parent))
}

func (c *viewReferenceCollector) selectInScope(query *tree.Select, scope *viewCTEScope) error {
	layers := queryLayers(query)
	c.noteLayerClauses(layers)
	return c.layersInScope(layers, scope, false)
}

// queryLayers lists a chain of parenthesized queries, outermost first.
func queryLayers(query *tree.Select) []*tree.Select {
	layers := []*tree.Select{query}
	for {
		paren, ok := query.Select.(*tree.ParenSelect)
		if !ok {
			return layers
		}
		query = paren.Select
		layers = append(layers, query)
	}
}

// bodyInScope binds a CTE body by the current rules. bindCte offers the body
// to ordinaryPaginationWrap from its outermost layer on, where bindSelect
// starts at the first WITH (pagedLayers). A WITH below that layer, around a
// parenthesized query, then counts as a second one: it stops the descent, so
// even a single ORDER BY or LIMIT around it becomes a page, which does not
// see its CTEs. A body without such pages is bound like any other query.
func (c *viewReferenceCollector) bodyInScope(query *tree.Select, scope *viewCTEScope) error {
	layers := queryLayers(query)
	c.noteLayerClauses(layers)
	if composedFrom(layers, 0, 0, false) {
		return c.pagesInScope(layers, scope, 0)
	}
	return c.layersInScope(layers, scope, false)
}

// layersInScope binds a chain of parenthesized queries, outermost first.
// bindSelect strips the chain in one BindContext: the clauses of every layer
// see the WITH of every layer, not the scope that happened to be active
// before entering a ParenSelect child. The current rules do so too unless
// they compose the chain into pages (pagedLayers): then the clauses of a
// layer see only the WITH of that layer and of the layers around it. moved
// marks a first layer whose WITH and clauses a page around the chain has
// already bound.
func (c *viewReferenceCollector) layersInScope(layers []*tree.Select, scope *viewCTEScope, moved bool) error {
	own := layers
	if moved {
		own = layers[1:]
	}
	if !c.current || !pagedLayers(layers, moved) {
		for _, layer := range own {
			if layer.With != nil {
				// A later WITH replaces this block's local declarations; it
				// does not turn the previous local declarations into a parent.
				scope = c.viewScopeForWith(layer, scope)
			}
		}
		if err := c.walk(reflect.ValueOf(layers[len(layers)-1].Select), scope); err != nil {
			return err
		}
		return c.layerClauses(own, scope)
	}
	return c.pagesInScope(own, scope, slices.IndexFunc(own, func(layer *tree.Select) bool { return layer.With != nil }))
}

// pagesInScope binds a chain that the current rules compose into pages. first
// is the layer the composition starts at; only a CTE body may start at one
// without a WITH.
func (c *viewReferenceCollector) pagesInScope(own []*tree.Select, scope *viewCTEScope, first int) error {
	// The pages outside the first WITH see none of the chain's CTEs.
	if err := c.layerClauses(own[:first], scope); err != nil {
		return err
	}
	if own[first].With != nil {
		scope = c.viewScopeForWith(own[first], scope)
	}
	next := first + 1
	for next < len(own) && own[next].With == nil {
		next++
	}
	if err := c.layerClauses(own[first:next], scope); err != nil {
		return err
	}
	if next == len(own) {
		return c.walk(reflect.ValueOf(own[len(own)-1].Select), scope)
	}
	// The planner binds the chain from the next WITH inward as a query of
	// its own. When that layer has pages and layers inside it, its WITH and
	// its clauses move to a page around them.
	rest := own[next:]
	inner := len(rest) > 1 && (len(rest[0].OrderBy) > 0 || rest[0].Limit != nil)
	if inner {
		scope = c.viewScopeForWith(rest[0], scope)
		if err := c.layerClauses(rest[:1], scope); err != nil {
			return err
		}
	}
	return c.layersInScope(rest, scope, inner)
}

// layerClauses binds the clauses of each layer other than its WITH and its
// query: ORDER BY, LIMIT and the like.
func (c *viewReferenceCollector) layerClauses(layers []*tree.Select, scope *viewCTEScope) error {
	for _, layer := range layers {
		if err := c.children(reflect.ValueOf(layer), scope, "With", "Select"); err != nil {
			return err
		}
	}
	return nil
}

func (c *viewReferenceCollector) viewScopeForWith(query *tree.Select, scope *viewCTEScope) *viewCTEScope {
	block := make(map[string]*viewCTE, len(query.With.CTEs))
	declared := make([]*viewCTE, 0, len(query.With.CTEs))
	for i, cte := range query.With.CTEs {
		name := string(cte.Name.Alias)
		block[name] = &viewCTE{
			statement: cte.Stmt, ast: cte, with: query.With, name: name,
			block: block, ordinal: i, recursive: query.With.IsRecursive,
		}
		declared = append(declared, block[name])
	}
	// The old rules replace this block's visible declarations. The current
	// rules merge them over the enclosing ones and remember what each
	// declaration displaced.
	bindings := block
	if c.current {
		bindings = mergeViewCTEs(scope, declared)
	}
	scope.bindings = bindings
	// Match newCTEDeclarationContext: retain this block's local map
	// and active state, but detach the declaration from this block.
	declaration := &viewCTEScope{parent: scope.parent, bindings: bindings, active: scope.active, owners: scope.owners}
	for _, binding := range declared {
		binding.scope = declaration
		binding.id = len(c.pending)
		c.pending = append(c.pending, binding)
	}
	return scope
}
