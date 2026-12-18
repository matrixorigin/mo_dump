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
	"bytes"
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/matrixorigin/matrixone/pkg/sql/parsers/dialect/mysql"
	"github.com/matrixorigin/matrixone/pkg/sql/parsers/tree"

	"github.com/stretchr/testify/require"
)

// The expected relations are the dependencies MatrixOne recorded for each
// view in database d, where z_source, s, t, q, p, a, b, target, x, y, z and
// c are tables: `current` from a server with the current CTE rules (main
// 948840543b, every view stamped cte_scope_protocol 1), `old` from a server
// before them (3164bef512, no marker). An old view that the current rules
// bind differently must be refused, since CREATE VIEW at restore applies the
// current rules. oldErr "-" marks syntax the old server did not accept.
// Restoring a current view on a server with the old rules is the same
// change in the other direction: the dump guards exactly the current views
// whose old copies it refuses.
func TestViewCTEScopeMatchesServer(t *testing.T) {
	for _, tt := range []struct {
		name, query  string
		current, old []string
		oldErr       string
	}{
		{name: "reviewer_displaced", query: "WITH z_source AS (SELECT 1 AS x) SELECT * FROM (WITH a AS (SELECT x FROM z_source), z_source AS (SELECT 2 AS x) SELECT x FROM a) w",
			oldErr: "z_source reads a table or view by the old rules and a CTE by the current ones"},
		{name: "masked_no_outer", query: "WITH a AS (SELECT x FROM p), p AS (SELECT 1 AS x) SELECT * FROM a",
			current: []string{"p"}, old: []string{"p"}},
		{name: "nested_forward_shadow", query: "WITH p AS (SELECT 42 AS x) SELECT * FROM (WITH y AS (SELECT * FROM p), p AS (SELECT 7 AS x) SELECT * FROM y) q",
			oldErr: "p reads a table or view by the old rules and a CTE by the current ones"},
		{name: "recursive", query: "WITH RECURSIVE r AS (SELECT 1 AS x UNION ALL SELECT x+1 FROM r WHERE x < 3) SELECT * FROM r"},
		{name: "recursive_forward", query: "WITH RECURSIVE a AS (SELECT x FROM b), b AS (SELECT 1 AS x) SELECT * FROM a",
			current: []string{"b"}, old: []string{"b"}},
		{name: "masked_in_scalar", query: "WITH s AS (SELECT 1 AS x) SELECT * FROM (WITH a AS (SELECT (SELECT max(x) FROM s) AS x), s AS (SELECT 2 AS x) SELECT * FROM a) w",
			oldErr: "s reads a table or view by the old rules and a CTE by the current ones"},
		{name: "masked_in_inner_body", query: "WITH a AS (WITH b AS (SELECT x FROM q), q AS (SELECT 1 AS x) SELECT * FROM b) SELECT * FROM a",
			current: []string{"q"}, old: []string{"q"}},
		{name: "displaced_earlier_sibling", query: "WITH q AS (SELECT 5 AS x), a AS (WITH b AS (SELECT x FROM q), q AS (SELECT 1 AS x) SELECT * FROM b) SELECT * FROM a",
			oldErr: "q reads a table or view by the old rules and a CTE by the current ones"},
		{name: "displaced_later_sibling", query: "WITH a AS (WITH b AS (SELECT x FROM q), q AS (SELECT 1 AS x) SELECT * FROM b), q AS (SELECT 5 AS x) SELECT * FROM a",
			current: []string{"q"}, old: []string{"q"}},
		{name: "wrapper_order_subquery", query: "WITH c AS ((SELECT x FROM s) ORDER BY (SELECT max(x) FROM target)) SELECT * FROM c",
			current: []string{"s", "target"}, oldErr: "the old rules drop the clauses around the parenthesized body of CTE c"},
		// Same relations, different rows: LIMIT then ORDER BY, or one block.
		{name: "paren_with_paging", query: "(WITH a AS (SELECT x FROM s) SELECT x FROM a LIMIT 2) ORDER BY x",
			current: []string{"s"}, oldErr: "the old rules merge the ORDER BY and LIMIT clauses of a parenthesized WITH query into one"},
		{name: "paren_with_two_orders", query: "(WITH a AS (SELECT x FROM s) SELECT x FROM a ORDER BY x LIMIT 2) ORDER BY x DESC",
			current: []string{"s"}, oldErr: "the old rules merge the ORDER BY and LIMIT clauses of a parenthesized WITH query into one"},
		{name: "paren_with_two_limits", query: "(WITH a AS (SELECT x FROM s) SELECT x FROM a ORDER BY x LIMIT 5) LIMIT 2",
			current: []string{"s"}, oldErr: "the old rules merge the ORDER BY and LIMIT clauses of a parenthesized WITH query into one"},
		// A sort inside the limit: one block sorts and then limits too.
		{name: "paren_with_order_then_limit", query: "(WITH a AS (SELECT x FROM s) SELECT x FROM a ORDER BY x DESC) LIMIT 1",
			current: []string{"s"}, old: []string{"s"}},
		{name: "paren_with_order_and_limit", query: "((WITH a AS (SELECT x FROM s) SELECT x FROM a ORDER BY x DESC LIMIT 1))",
			current: []string{"s"}, old: []string{"s"}},
		{name: "paren_with_order_deep_then_limit", query: "((WITH a AS (SELECT x FROM s) SELECT x FROM a ORDER BY x DESC)) LIMIT 1 OFFSET 1",
			current: []string{"s"}, old: []string{"s"}},
		// The old analysis refuses a CTE named in its own body; it never
		// guesses, and the current rules match the server.
		{name: "self_reference", query: "WITH t AS (SELECT x FROM t) SELECT * FROM t",
			current: []string{"t"}, oldErr: "nonrecursive CTE t references itself"},
		{name: "inner_same_name", query: "WITH s AS (SELECT 1 AS x) SELECT * FROM (WITH s AS (SELECT x FROM s) SELECT * FROM s) w",
			oldErr: "nonrecursive CTE s references itself"},
		{name: "union_body", query: "WITH c AS ((SELECT x FROM s) UNION (SELECT x FROM t)) SELECT * FROM c",
			current: []string{"s", "t"}, old: []string{"s", "t"}},
		{name: "displaced_chain", query: "WITH z AS (SELECT 1 AS x) SELECT * FROM (WITH z AS (SELECT 2 AS x) SELECT * FROM (WITH a AS (SELECT x FROM z), z AS (SELECT 3 AS x) SELECT * FROM a) i) o",
			oldErr: "z reads a table or view by the old rules and a CTE by the current ones"},
		{name: "masked_in_derived", query: "WITH s AS (SELECT 9 AS x) SELECT * FROM (WITH a AS (SELECT * FROM (SELECT x FROM s) d), s AS (SELECT 1 AS x) SELECT * FROM a) w",
			oldErr: "s reads a table or view by the old rules and a CTE by the current ones"},
		{name: "unused_cte", query: "WITH c AS (SELECT x FROM s) SELECT 1 AS x"},
		{name: "outer_order_reads_cte", query: "(WITH a AS (SELECT x FROM s) SELECT x FROM a) ORDER BY (SELECT max(x) FROM a)",
			current: []string{"s"}, old: []string{"s"}},
		// When the current rules compose a WITH query into pages, the clauses
		// of each layer see only the WITH of that layer and the layers around
		// it: t in the outer ORDER BY reads the table, not the inner CTE. The
		// old rules bind every layer in one block, where it reads the CTE.
		{name: "page_outer_order_reads_table", query: "(WITH t AS (SELECT 7 AS x) SELECT 1 AS x UNION ALL SELECT 2 AS x LIMIT 2) ORDER BY x * (SELECT max(x) FROM t) LIMIT 1",
			current: []string{"t"}, oldErr: "the old rules merge the ORDER BY and LIMIT clauses of a parenthesized WITH query into one"},
		{name: "page_inner_order", query: "(WITH t AS (SELECT 7 AS x) SELECT 1 AS x UNION ALL SELECT 2 AS x ORDER BY x) ORDER BY x * (SELECT max(x) FROM t) LIMIT 1",
			current: []string{"t"}, oldErr: "the old rules merge the ORDER BY and LIMIT clauses of a parenthesized WITH query into one"},
		{name: "page_middle_layer", query: "((WITH t AS (SELECT 7 AS x) SELECT 1 AS x UNION ALL SELECT 2 AS x LIMIT 2) ORDER BY x * (SELECT max(x) FROM t)) LIMIT 1",
			current: []string{"t"}, oldErr: "the old rules merge the ORDER BY and LIMIT clauses of a parenthesized WITH query into one"},
		{name: "page_own_with", query: "WITH t AS (SELECT 7 AS x) (SELECT 1 AS x UNION ALL SELECT 2 AS x LIMIT 2) ORDER BY x * (SELECT max(x) FROM t) LIMIT 1",
			oldErr: "the old rules merge the ORDER BY and LIMIT clauses of a parenthesized WITH query into one"},
		{name: "page_in_cte_body", query: "WITH c AS ((WITH t AS (SELECT 7 AS x) SELECT 1 AS x UNION ALL SELECT 2 AS x LIMIT 2) ORDER BY x * (SELECT max(x) FROM t) LIMIT 1) SELECT x FROM c",
			current: []string{"t"}, oldErr: "the old rules drop the clauses around the parenthesized body of CTE c"},
		// A WITH inside the first one stops the descent: its layer and the
		// layers inside it are bound apart, the layer's own pages around
		// them, so its ORDER BY sees t but not u.
		{name: "page_inner_with_moves", query: "WITH a AS (SELECT 1 AS z) ((WITH t AS (SELECT 1 AS k) (WITH u AS (SELECT 7 AS x) SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT max(x) FROM u))) LIMIT 1",
			current: []string{"u"}, oldErr: "u reads a CTE by the old rules and a table or view by the current ones"},
		// The pages of that moved layer are not counted again: inside it, one
		// ORDER BY over a WITH query without pages binds as one block.
		{name: "page_moved_layer_inner_block", query: "WITH a AS (SELECT 1 AS z) (WITH t AS (SELECT 1 AS k) ((WITH u AS (SELECT 7 AS x) SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT max(x) FROM u)) ORDER BY x) LIMIT 1",
			oldErr: "-"},
		{name: "sibling_earlier", query: "WITH a AS (SELECT x FROM s), b AS (SELECT x FROM a) SELECT * FROM b",
			current: []string{"s"}, old: []string{"s"}},
		{name: "inner_with_reads_outer", query: "WITH a AS (SELECT x FROM s) SELECT * FROM (WITH b AS (SELECT x FROM a) SELECT * FROM b) w",
			current: []string{"s"}, old: []string{"s"}},
		{name: "body_with_shadows_outer", query: "WITH q AS (SELECT x FROM s), c AS (WITH q AS (SELECT x FROM t) SELECT x FROM q) SELECT * FROM c",
			current: []string{"t"}, old: []string{"t"}},
		{name: "masked_two_levels", query: "WITH s AS (SELECT 1 AS x) SELECT * FROM (WITH a AS (WITH b AS (SELECT x FROM s) SELECT * FROM b), s AS (SELECT 2 AS x) SELECT * FROM a) w",
			current: []string{"s"}, old: []string{"s"}},
		// The masked name skips a same-name CTE declared inside the body.
		{name: "inner_decl_masked", query: "WITH a AS (WITH s AS (SELECT 1 AS x) SELECT x FROM s), s AS (SELECT 2 AS x) SELECT * FROM a",
			current: []string{"s"}, old: []string{"s"}},
		{name: "inner_decl_masked_outer", query: "WITH s AS (SELECT 3 AS x) SELECT * FROM (WITH a AS (WITH s AS (SELECT 1 AS x) SELECT x FROM s), s AS (SELECT 2 AS x) SELECT * FROM a) w",
			oldErr: "s reads a table or view by the old rules and a CTE by the current ones"},
		// The displaced definition is the CTE being bound: not in scope.
		{name: "outer_in_binding", query: "WITH s AS (SELECT * FROM (WITH a AS (SELECT x FROM s), s AS (SELECT 1 AS x) SELECT * FROM a) w) SELECT * FROM s",
			current: []string{"s"}, old: []string{"s"}},
		{name: "masked_subquery_frame", query: "WITH s AS (SELECT 3 AS x) SELECT * FROM (WITH a AS (SELECT * FROM t WHERE x IN (SELECT x FROM s)), s AS (SELECT 2 AS x) SELECT * FROM a) w",
			current: []string{"t"}, oldErr: "s reads a table or view by the old rules and a CTE by the current ones"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			marker := currentCTEScopeProtocol
			refs, oldRules, err := cteScopeReferences(tt.query, &marker)
			require.NoError(t, err)
			require.ElementsMatch(t, tt.current, refs, "current rules")
			if tt.oldErr == "-" {
				return
			}
			if tt.oldErr == "" {
				require.Empty(t, oldRules, "a server with the old rules binds the view the same")
			} else {
				require.Contains(t, oldRules, tt.oldErr, "a server with the old rules binds the view differently")
			}
			refs, _, err = cteScopeReferences(tt.query, nil)
			if tt.oldErr != "" {
				require.ErrorContains(t, err, tt.oldErr)
				return
			}
			require.NoError(t, err)
			require.ElementsMatch(t, tt.old, refs, "old rules")
		})
	}
}

func cteScopeReferences(query string, marker *int64) ([]string, string, error) {
	definition := viewDefinition{Stmt: "CREATE VIEW v AS " + query, DefaultDatabase: "d", CTEScopeProtocol: marker}
	analysis, err := analyzeDumpView(context.Background(), dumpView{name: viewName{"d", "v"}, create: definition.Stmt, definition: &definition}, viewSQLMode{lowerCaseTableNames: 1})
	if err != nil {
		return nil, "", err
	}
	var refs []string
	for ref := range analysis.references {
		refs = append(refs, ref.name)
	}
	return refs, analysis.oldRulesChange, nil
}

// The reviewed dumps: with the current rules a masked name reads the
// displaced CTE, so a view z_source that reads the consumer is no cycle.
func TestOrderViewsByCurrentCTEScope(t *testing.T) {
	marker := currentCTEScopeProtocol
	view := func(name, query string) dumpView {
		definition := viewDefinition{Stmt: "CREATE VIEW " + name + " AS " + query, DefaultDatabase: "d", CTEScopeProtocol: &marker}
		return dumpView{name: viewName{"d", name}, create: definition.Stmt, definition: &definition}
	}
	mode := viewSQLMode{lowerCaseTableNames: 1}

	consumer := view("consumer", "WITH z_source AS (SELECT 1 AS x) SELECT * FROM (WITH a AS (SELECT x FROM z_source), z_source AS (SELECT 2 AS x) SELECT x FROM a) w")
	source := view("z_source", "SELECT x FROM consumer")
	ordered, err := orderDumpViews(context.Background(), []dumpView{source, consumer}, mode)
	require.NoError(t, err)
	require.Equal(t, []viewName{{"d", "consumer"}, {"d", "z_source"}}, []viewName{ordered[0].name, ordered[1].name})

}

// A current view that the old rules bind differently is preceded by the
// guard, which fails on a server with the old rules before the view is
// recreated; a view both rules bind the same has none.
func TestCurrentRulesGuard(t *testing.T) {
	const displaced = "WITH z_source AS (SELECT 1 AS x) SELECT * FROM (WITH a AS (SELECT x FROM z_source), z_source AS (SELECT 2 AS x) SELECT x FROM a) w"
	marker := currentCTEScopeProtocol
	for _, tt := range []struct {
		name, query string
		guarded     bool
	}{
		{name: "displaced", query: displaced, guarded: true},
		{name: "same_bindings", query: "WITH a AS (SELECT x FROM s), b AS (SELECT x FROM a) SELECT * FROM b"},
		{name: "order_then_limit", query: "(WITH a AS (SELECT 2 AS x UNION ALL SELECT 1 AS x) SELECT x FROM a ORDER BY x DESC) LIMIT 1"},
		{name: "limit_then_order", query: "(WITH a AS (SELECT 2 AS x UNION ALL SELECT 1 AS x) SELECT x FROM a LIMIT 1) ORDER BY x DESC", guarded: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			definition := viewDefinition{Stmt: "CREATE VIEW d.v AS " + tt.query, DefaultDatabase: "d", CTEScopeProtocol: &marker}
			view := dumpView{name: viewName{"d", "v"}, create: definition.Stmt, definition: &definition}
			var buf bytes.Buffer
			require.NoError(t, showDumpView(sinkOver(&buf), view, viewSQLMode{lowerCaseTableNames: 1}))
			got := buf.String()
			guard, drop := strings.Index(got, currentRulesGuard), strings.Index(got, "DROP VIEW")
			if !tt.guarded {
				require.Equal(t, -1, guard, got)
				return
			}
			require.Equal(t, 1, strings.Count(got, currentRulesGuard), got)
			require.Less(t, guard, drop, got)
			// The guard binds in the view's database, so the old server
			// reports the missing table, not a missing database.
			require.Less(t, strings.Index(got, "USE `d`;"), guard, got)
		})
	}
}

// A marker this client does not know names rules it cannot follow.
func TestViewCTEScopeProtocolValues(t *testing.T) {
	for _, tt := range []struct {
		marker *int64
		want   cteScopeGeneration
	}{{nil, cteScopeUnmarked}, {new(int64), 0}, {ptr(currentCTEScopeProtocol), cteScopeCurrent}, {ptr(2), 0}} {
		mode, err := viewDefinition{CTEScopeProtocol: tt.marker}.parserMode(viewSQLMode{})
		if tt.want == 0 {
			require.ErrorContains(t, err, "unsupported persisted cte_scope_protocol")
			continue
		}
		require.NoError(t, err)
		require.Equal(t, tt.want, mode.cteScope)
	}
}

func ptr(v int64) *int64 { return &v }

// The guard must not depend on the restore database's contents. By the old
// rules its masked name falls through to the catalog, but only as a read at
// timestamp 1, which fails whatever exists now; a table named like the
// sentinel cannot satisfy it. By the current rules it reads only CTEs.
func TestCurrentRulesGuardReadsNoCurrentRelation(t *testing.T) {
	sql := currentRulesGuard[strings.Index(currentRulesGuard, "WITH "):]
	statements, err := mysql.Parse(context.Background(), sql, 1)
	require.NoError(t, err)
	defer func() {
		for _, statement := range statements {
			statement.Free()
		}
	}()
	require.Len(t, statements, 1)
	query, ok := statements[0].(*tree.Select)
	require.True(t, ok)
	for _, current := range []bool{false, true} {
		bound := &viewBindings{ctes: make(map[*tree.TableName]*tree.CTE)}
		collector := viewReferenceCollector{defaultDatabase: "restored", refs: make(map[viewName]struct{}), current: current, bound: bound}
		require.NoError(t, collector.walk(reflect.ValueOf(query), nil))
		require.Empty(t, collector.refs, "current rules %v: the guard reads a relation now", current)
		require.NotEmpty(t, bound.names)
		historical := 0
		for _, name := range bound.names {
			if bound.ctes[name] == nil && name.AtTsExpr != nil {
				historical++
			}
		}
		if current {
			require.Zero(t, historical, "the current rules read the outer CTE")
		} else {
			require.Equal(t, 1, historical, "the old rules fall through to the catalog at timestamp 1")
		}
	}
}
