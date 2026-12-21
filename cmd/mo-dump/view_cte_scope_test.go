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
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/matrixorigin/matrixone/pkg/sql/parsers/dialect/mysql"
	"github.com/matrixorigin/matrixone/pkg/sql/parsers/tree"
	"github.com/matrixorigin/mo_dump/internal/catalog"
	"github.com/stretchr/testify/require"
)

// The expected relations are the dependencies MatrixOne recorded for each
// view in database d, where z_source, s, t, q, p, a, b, target, x, y, z and
// c are tables: `current` from a server with the current CTE rules (main
// 56b26e5467 of 2026-12-20, every view stamped cte_scope_protocol 1), `old`
// from a server before them (3164bef512, no marker). An old view that the current rules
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
		{name: "reviewer_wrapper", query: "WITH c AS (WITH q AS (SELECT x FROM z_source) (SELECT x FROM q)) SELECT c.x FROM c",
			current: []string{"z_source"}, oldErr: "-"},
		{name: "paren_with_merge", query: "WITH a AS (SELECT x FROM s) (WITH b AS (SELECT x FROM t) SELECT a.x FROM a, b)",
			current: []string{"s", "t"}, oldErr: "-"},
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
		// The current rules move a sort outside the limit of the innermost
		// query into it, and sort before they limit, as the old ones do.
		{name: "paren_with_paging", query: "(WITH a AS (SELECT x FROM s) SELECT x FROM a LIMIT 2) ORDER BY x",
			current: []string{"s"}, old: []string{"s"}},
		{name: "paren_with_paging_constants", query: "(WITH a AS (SELECT 1 AS x UNION ALL SELECT 2 AS x) SELECT x FROM a LIMIT 1) ORDER BY x"},
		{name: "own_with_paging", query: "WITH a AS (SELECT x FROM s) (SELECT x FROM a LIMIT 1) ORDER BY x",
			current: []string{"s"}, old: []string{"s"}},
		{name: "own_with_paging_deep", query: "WITH a AS (SELECT x FROM s) ((SELECT x FROM a LIMIT 1)) ORDER BY x",
			current: []string{"s"}, old: []string{"s"}},
		{name: "paren_with_paging_empty_layer", query: "((WITH a AS (SELECT x FROM s) SELECT x FROM a LIMIT 2)) ORDER BY x",
			current: []string{"s"}, old: []string{"s"}},
		// Same relations, different rows: here the current rules limit first.
		// A sort that the two rules may apply in different scopes.
		{name: "paren_with_paging_subquery", query: "(WITH a AS (SELECT x FROM s) SELECT x FROM a LIMIT 2) ORDER BY (SELECT max(x) FROM a)",
			current: []string{"s", "a"}, oldErr: "the old rules merge the ORDER BY and LIMIT clauses of a parenthesized WITH query into one"},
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
		// A parenthesized WITH declares into the enclosing block: the inner
		// body still reads the outer CTE it displaced, not a table x.
		{name: "paren_same_name", query: "WITH x AS (SELECT n FROM z_source) (WITH x AS (SELECT n FROM x) SELECT n FROM x)",
			current: []string{"z_source"}, oldErr: "-"},
		{name: "paren_same_name_sibling", query: "WITH x AS (SELECT n FROM z_source) (WITH y AS (SELECT n FROM x), x AS (SELECT n + 10 AS n FROM x) SELECT n FROM y)",
			current: []string{"z_source"}, oldErr: "-"},
		{name: "double_paren_same_name", query: "WITH x AS (SELECT n FROM z_source) ((WITH x AS (SELECT n + 100 AS n FROM x) SELECT n FROM x))",
			current: []string{"z_source"}, oldErr: "-"},
		{name: "union_body", query: "WITH c AS ((SELECT x FROM s) UNION (SELECT x FROM t)) SELECT * FROM c",
			current: []string{"s", "t"}, old: []string{"s", "t"}},
		{name: "displaced_chain", query: "WITH z AS (SELECT 1 AS x) SELECT * FROM (WITH z AS (SELECT 2 AS x) SELECT * FROM (WITH a AS (SELECT x FROM z), z AS (SELECT 3 AS x) SELECT * FROM a) i) o",
			oldErr: "z reads a table or view by the old rules and a CTE by the current ones"},
		{name: "masked_in_derived", query: "WITH s AS (SELECT 9 AS x) SELECT * FROM (WITH a AS (SELECT * FROM (SELECT x FROM s) d), s AS (SELECT 1 AS x) SELECT * FROM a) w",
			oldErr: "s reads a table or view by the old rules and a CTE by the current ones"},
		{name: "unused_cte", query: "WITH c AS (SELECT x FROM s) SELECT 1 AS x"},
		// A sort whose subquery names a CTE of the query reads the table,
		// since MatrixOne 81e4b33bb2, also on a single page.
		{name: "outer_order_reads_table", query: "(WITH a AS (SELECT x FROM s) SELECT x FROM a) ORDER BY (SELECT max(x) FROM a)",
			current: []string{"s", "a"}, oldErr: "a reads a CTE by the old rules and a table or view by the current ones"},
		{name: "outer_order_nested_subquery", query: "(WITH t AS (SELECT 7 AS x) SELECT x FROM t) ORDER BY (SELECT max(x) FROM s WHERE x IN (SELECT x FROM t))",
			current: []string{"s", "t"}, oldErr: "t reads a CTE by the old rules and a table or view by the current ones"},
		{name: "outer_order_shielded", query: "(WITH t AS (SELECT 7 AS x) SELECT x FROM t) ORDER BY (WITH t AS (SELECT 3 AS x) SELECT max(x) FROM t)",
			oldErr: "-"},
		{name: "outer_order_outer_cte", query: "WITH t AS (SELECT 5 AS x) SELECT * FROM ((WITH t AS (SELECT 7 AS x) SELECT x FROM t) ORDER BY (SELECT max(x) FROM t)) w",
			oldErr: "t reads another declaration of that CTE by the current rules"},
		// The ORDER BY of the WITH's own layer sees its CTEs, and the next
		// WITH inward keeps its own.
		{name: "own_order_reads_cte", query: "WITH t AS (SELECT 7 AS x) (SELECT x FROM t) ORDER BY (SELECT max(x) FROM t)",
			old: []string{}},
		{name: "own_order_inner_with", query: "WITH t AS (SELECT 7 AS x) (WITH u AS (SELECT 1 AS x) SELECT x FROM u) ORDER BY (SELECT max(x) FROM u)",
			current: []string{"u"}, oldErr: "u reads a CTE by the old rules and a table or view by the current ones"},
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
		// The body of a CTE is composed from its outermost layer on: a WITH
		// around a parenthesized query makes even one ORDER BY outside it a
		// page, which reads the table t. The old server did not accept these
		// queries.
		{name: "body_page_union", query: "WITH c AS ((WITH t AS (SELECT 7 AS x) (SELECT 1 AS x UNION ALL SELECT 2 AS x)) ORDER BY x * (SELECT max(x) FROM t)) SELECT x FROM c",
			current: []string{"t"}, oldErr: "-"},
		{name: "body_page_union_deeper", query: "WITH c AS (((WITH t AS (SELECT 7 AS x) (SELECT 1 AS x UNION ALL SELECT 2 AS x))) ORDER BY x * (SELECT max(x) FROM t)) SELECT x FROM c",
			current: []string{"t"}, oldErr: "-"},
		{name: "body_page_limit_between", query: "WITH c AS (((WITH t AS (SELECT 7 AS x) (SELECT 1 AS x UNION ALL SELECT 2 AS x)) LIMIT 5) ORDER BY x * (SELECT max(x) FROM t)) SELECT x FROM c",
			current: []string{"t"}, oldErr: "-"},
		{name: "body_page_recursive_word", query: "WITH RECURSIVE c AS ((WITH t AS (SELECT 7 AS x) (SELECT 1 AS x UNION ALL SELECT 2 AS x)) ORDER BY x * (SELECT max(x) FROM t)) SELECT x FROM c",
			current: []string{"t"}, oldErr: "-"},
		{name: "body_page_second_with", query: "WITH c AS (WITH k AS (SELECT 1 AS z) (WITH t AS (SELECT 7 AS x) (SELECT 1 AS x UNION ALL SELECT 2 AS x)) ORDER BY x * (SELECT max(x) FROM t)) SELECT x FROM c",
			current: []string{"t"}, oldErr: "-"},
		{name: "body_page_moves_own_with", query: "WITH c AS ((WITH t AS (SELECT 7 AS x) (SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT max(x) FROM t))) SELECT x FROM c",
			oldErr: "-"},
		{name: "body_without_page", query: "WITH c AS ((WITH t AS (SELECT 7 AS x) (SELECT x FROM t))) SELECT x FROM c", oldErr: "-"},
		{name: "body_innermost_with", query: "WITH c AS ((WITH t AS (SELECT 7 AS x) SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT max(x) FROM t)) SELECT x FROM c",
			current: []string{"t"}, oldErr: "the old rules drop the clauses around the parenthesized body of CTE c"},
		// A single ORDER BY whose subquery names a CTE of the query is a page
		// of its own, outside parentheses around the WITH too.
		{name: "outer_order_paren_reads_table", query: "(WITH t AS (SELECT 7 AS x) (SELECT x FROM t)) ORDER BY (SELECT max(x) FROM t)",
			current: []string{"t"}, oldErr: "-"},
		{name: "paren_with_paging_empty_layer_apart", query: "((WITH a AS (SELECT x FROM s) (SELECT x FROM a LIMIT 2))) ORDER BY x",
			current: []string{"s"}, oldErr: "-"},
		{name: "body_order_reads_table", query: "WITH c AS ((WITH t AS (SELECT 7 AS x) SELECT x FROM t) ORDER BY (SELECT max(x) FROM t)) SELECT x FROM c",
			current: []string{"t"}, oldErr: "the old rules drop the clauses around the parenthesized body of CTE c"},
		{name: "body_own_order_reads_cte", query: "WITH c AS (WITH t AS (SELECT 7 AS x) (SELECT x FROM t) ORDER BY (SELECT max(x) FROM t)) SELECT x FROM c",
			oldErr: "the old rules drop the clauses around the parenthesized body of CTE c"},
		{name: "query_page_union", query: "(WITH t AS (SELECT 7 AS x) (SELECT 1 AS x UNION ALL SELECT 2 AS x)) ORDER BY x * (SELECT max(x) FROM t)",
			current: []string{"t"}, oldErr: "-"},
		// A WITH inside the first one stops the descent: its layer and the
		// layers inside it are bound apart, the layer's own pages around
		// them, so its ORDER BY sees t but not u.
		{name: "page_inner_with_moves", query: "WITH a AS (SELECT 1 AS z) ((WITH t AS (SELECT 1 AS k) (WITH u AS (SELECT 7 AS x) SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT max(x) FROM u))) LIMIT 1",
			current: []string{"u"}, oldErr: "u reads a CTE by the old rules and a table or view by the current ones"},
		{name: "page_inner_with_stops", query: "WITH a AS (SELECT 1 AS z) ((WITH t AS (SELECT 1 AS k) (WITH u AS (SELECT 7 AS x) SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT max(x) FROM u)))",
			current: []string{"u"}, oldErr: "-"},
		// Inside that moved layer, a single ORDER BY around a WITH query is a
		// page of its own too, since its subquery names the inner CTE.
		{name: "page_moved_layer_inner_block", query: "WITH a AS (SELECT 1 AS z) (WITH t AS (SELECT 1 AS k) ((WITH u AS (SELECT 7 AS x) SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT max(x) FROM u)) ORDER BY x) LIMIT 1",
			current: []string{"u"}, oldErr: "-"},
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
		// An ancestor's mask bounds a lookup from a body declared inside it:
		// the inner b reads the table, not the outer CTE its declaration
		// displaced. The old rules refuse the self-reference, as in
		// self_reference.
		{name: "mask_ancestor", query: "WITH b AS (SELECT 1 AS x) SELECT x FROM (WITH a AS (WITH b AS (SELECT x FROM b), z AS (SELECT x FROM b) SELECT x FROM z), b AS (SELECT 2 AS x) SELECT x FROM a) q",
			current: []string{"b"}, oldErr: "nonrecursive CTE b references itself"},
		{name: "mask_ancestor_one", query: "WITH b AS (SELECT 1 AS x) SELECT x FROM (WITH a AS (WITH b AS (SELECT x FROM b) SELECT x FROM b), b AS (SELECT 2 AS x) SELECT x FROM a) q",
			oldErr: "b reads a table or view by the old rules and a CTE by the current ones"},
		// A parenthesized WITH replaces a CTE of the same frame: from its
		// body the name reads the replaced definition (t), not the one
		// further out (s). The old server binds it differently.
		{name: "paren_replaced_in_frame", query: "WITH b AS (SELECT x FROM s) SELECT x FROM (WITH b AS (SELECT x FROM t) (WITH b AS (WITH a AS (SELECT x FROM b) SELECT x FROM a) SELECT x FROM b) LIMIT 1) q",
			current: []string{"t"}, oldErr: "b reads another declaration of that CTE by the current rules"},
		// A WITH in a derived table of a CTE body replaces nothing of its own
		// frame: from the body of the inner b, a's mask ends the lookup
		// before the inherited b (t) or the outer one (s).
		{name: "inherited_frame", query: "WITH b AS (SELECT x FROM s) SELECT * FROM (WITH a AS (WITH b AS (SELECT x FROM t) SELECT * FROM (WITH b AS (SELECT x FROM b), c AS (SELECT x FROM b) SELECT x FROM c) d), b AS (SELECT x FROM q) SELECT x FROM a) w",
			current: []string{"b"}, oldErr: "nonrecursive CTE b references itself"},
		// The replaced definition is reached only past the mask of its
		// declaration frame: a's later b ends the lookup first.
		{name: "paren_replaced_masked", query: "WITH q AS (SELECT x FROM b) SELECT x FROM (WITH a AS (WITH q AS (SELECT x FROM q), b AS (SELECT x FROM q) (WITH b AS (SELECT x FROM b), z AS (SELECT x FROM b) SELECT x FROM z) LIMIT 1), b AS (SELECT 2 AS x), q AS (SELECT 3 AS x) SELECT x FROM a) d",
			current: []string{"b"}, oldErr: "nonrecursive CTE b references itself"},
		// A recursive body declares every WITH of its chain in one frame:
		// the inner b reads the outermost b, not the one it replaced.
		{name: "recursive_body_replaced", query: "WITH b AS (SELECT x FROM q), q AS (SELECT 1 AS x) SELECT x FROM (WITH RECURSIVE r(x) AS (WITH b AS (SELECT x FROM q) (WITH b AS (SELECT x FROM b) SELECT x FROM b UNION ALL SELECT x+1 FROM r WHERE x<3) LIMIT 3), q AS (SELECT 2 AS x) SELECT x FROM r) d",
			current: []string{"q"}, oldErr: "the old rules drop the clauses around the parenthesized body of CTE r"},
		// The rank option keeps the inner query whole: the sort's subquery
		// reads the q of the enclosing body, whose body reads the table.
		{name: "page_rank_subquery", query: "WITH q AS (SELECT 1 AS x) SELECT x FROM (WITH a AS (WITH q AS (SELECT x FROM q), c AS ((WITH q AS (SELECT 2 AS x) SELECT x FROM q LIMIT 1 BY RANK WITH OPTION 'nprobe=3') ORDER BY (SELECT MAX(x) FROM q)) SELECT x FROM c), q AS (SELECT 3 AS x) SELECT x FROM a) d",
			current: []string{"q"}, oldErr: "the old rules drop the clauses around the parenthesized body of CTE c"},
		// The old server binds the anchor and members of a recursive CTE
		// without the body's own WITH; the current one declares it on a
		// scope that knows the recursion only as an owner.
		{name: "recursive_body_with", query: "WITH RECURSIVE r(x) AS (WITH a AS (WITH c AS (SELECT x FROM a) SELECT x + 1 AS x FROM c) SELECT x FROM a UNION ALL SELECT x + 1 FROM r WHERE x < 3) SELECT x FROM r",
			current: []string{"a"}, oldErr: "a reads a table or view by the old rules and a CTE by the current ones"},
		{name: "recursive_body_scope", query: "WITH b AS (SELECT x FROM s) SELECT x FROM (WITH RECURSIVE r(x) AS (WITH b AS (SELECT x FROM b), c AS (SELECT x FROM b) SELECT x FROM c UNION ALL SELECT x + 1 FROM r WHERE x < 3), b AS (SELECT x FROM q) SELECT x FROM r) d",
			current: []string{"s"}, oldErr: "c reads a table or view by the old rules and a CTE by the current ones"},
		// The anchor binds with the recursion active: its later sibling b
		// masks the name, and the body's own b is declared inside it.
		{name: "recursive_anchor_mask", query: "WITH RECURSIVE r(x) AS (WITH b AS (SELECT x FROM t) SELECT x FROM b UNION ALL SELECT x + 1 FROM r WHERE x < 3), b AS (SELECT x FROM q) SELECT x FROM r",
			current: []string{"b"}, old: []string{"b"}},
		// Both servers bind the anchor as the query of a SELECT of its own:
		// its TIME WINDOW is an inner one, which only the current rules
		// apply (current 1 row counted, old 2).
		{name: "recursive_anchor_window", query: "WITH RECURSIVE r(n) AS ((((WITH a AS (SELECT ts FROM t) SELECT COUNT(*) AS n FROM a) LIMIT 1) INTERVAL(ts,1,MINUTE) ORDER BY n) UNION ALL SELECT n FROM r WHERE n < 0) SELECT n FROM r",
			current: []string{"t"}, oldErr: "the old rules ignore the TIME WINDOW of a parenthesized query"},
		// The old server takes a qualified d.r for the recursion (and then
		// rejects the ORDER BY); the current one binds an ordinary UNION.
		{name: "recursive_qualified_order", query: "WITH a AS (WITH RECURSIVE b AS (SELECT 1 AS x), r(x) AS (WITH z AS (SELECT 0 AS x) SELECT x FROM b UNION ALL SELECT x FROM d.r ORDER BY x) SELECT x FROM r), b AS (SELECT 2 AS x) SELECT x FROM a",
			current: []string{"r"}, oldErr: "the old and the current rules split the body of recursive CTE r differently"},
		// Neither server binds the window of a recursive body.
		{name: "recursive_body_window", query: "WITH a AS (WITH RECURSIVE r(x) AS (WITH b AS (SELECT 1 AS x) SELECT 1 AS x UNION ALL SELECT x+1 FROM r WHERE x<3 INTERVAL(x,1,MINUTE) FILL(VALUE,(SELECT x FROM b))) SELECT x FROM r), b AS (SELECT 2 AS x) SELECT x FROM a"},
		// The old server takes the qualified d.r for the recursion, the
		// current one binds an ordinary UNION (old: the view fails).
		{name: "recursive_qualified", query: "WITH a AS (WITH RECURSIVE b AS (SELECT x FROM s), r(x) AS (WITH z AS (SELECT 0 AS x) SELECT x FROM b UNION ALL SELECT q.x FROM d.r q) SELECT x FROM r), b AS (SELECT 2 AS x) SELECT x FROM a",
			current: []string{"s", "r"}, oldErr: "the old and the current rules split the body of recursive CTE r differently"},
		{name: "recursive_body_no_member", query: "WITH RECURSIVE r AS (WITH a AS (SELECT x FROM s) SELECT x FROM a UNION ALL SELECT x FROM t) SELECT x FROM r",
			current: []string{"s", "t"}, old: []string{"s", "t"}},
		// The old rules skip every nonrecursive CTE still being bound, an
		// ancestor too: a reads the table by both rules.
		{name: "legacy_ancestor", query: "WITH a AS (WITH b AS (SELECT x FROM a) SELECT x FROM b) SELECT x FROM a",
			current: []string{"a"}, old: []string{"a"}},
		{name: "legacy_ancestor_deep", query: "WITH a AS (WITH b AS (WITH c AS (SELECT x FROM a) SELECT x FROM c) SELECT x FROM b) SELECT x FROM a",
			current: []string{"a"}, old: []string{"a"}},
		// A rank option or a lock on the limited query keeps the current
		// rules from moving the outer sort into it: they limit first.
		{name: "page_rank_option", query: "(WITH a AS (SELECT 2 AS x UNION ALL SELECT 1 AS x) SELECT x FROM a LIMIT 1 BY RANK WITH OPTION 'nprobe=3') ORDER BY x",
			oldErr: "the old rules merge the ORDER BY and LIMIT clauses of a parenthesized WITH query into one"},
		// On a wrapper they keep the whole chain on the ordinary binder,
		// which sorts and then limits, as the old rules do.
		{name: "page_wrapper_time_window", query: "(WITH a AS (SELECT ts FROM t) SELECT count(*) AS n FROM a LIMIT 1 BY RANK WITH OPTION 'nprobe=3') INTERVAL(ts, 1, MINUTE) ORDER BY n",
			current: []string{"t"}, old: []string{"t"}},
		{name: "page_wrapper_rank_option", query: "((WITH a AS (SELECT 2 AS x UNION ALL SELECT 1 AS x) SELECT x FROM a) LIMIT 1 BY RANK WITH OPTION 'nprobe=3') ORDER BY x"},
		{name: "page_lock", query: "(WITH a AS (SELECT x FROM s) SELECT x FROM a LIMIT 1 FOR UPDATE) ORDER BY x",
			current: []string{"s"}, oldErr: "the old rules merge the ORDER BY and LIMIT clauses of a parenthesized WITH query into one"},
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
// displaced CTE, so a view z_source that reads the consumer is no cycle; and
// a parenthesized CTE body keeps its WITH, so the consumer follows the view
// z_source it reads; and a parenthesized WITH of the same name reads the
// outer CTE.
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

	consumer = view("a_consumer", "WITH c AS (WITH q AS (SELECT x FROM z_source) (SELECT x FROM q)) SELECT c.x FROM c")
	source = view("z_source", "SELECT 1 AS x")
	ordered, err = orderDumpViews(context.Background(), []dumpView{consumer, source}, mode)
	require.NoError(t, err)
	require.Equal(t, []viewName{{"d", "z_source"}, {"d", "a_consumer"}}, []viewName{ordered[0].name, ordered[1].name})

	// A parenthesized WITH of the same name reads the outer CTE, so a view
	// x that reads the consumer is no cycle.
	source = view("z_source", "SELECT 1 AS n")
	consumer = view("a_consumer", "WITH x AS (SELECT n FROM z_source) (WITH x AS (SELECT n FROM x) SELECT n FROM x)")
	reader := view("x", "SELECT n FROM a_consumer")
	ordered, err = orderDumpViews(context.Background(), []dumpView{source, consumer, reader}, mode)
	require.NoError(t, err)
	require.Equal(t, []viewName{{"d", "z_source"}, {"d", "a_consumer"}, {"d", "x"}},
		[]viewName{ordered[0].name, ordered[1].name, ordered[2].name})
}

// A dump with a current view that the old rules bind differently needs the
// guard, which fails on a server with the old rules; a view both rules bind
// the same does not.
func TestCurrentRulesGuard(t *testing.T) {
	marker := currentCTEScopeProtocol
	view := func(name, query string) dumpView {
		definition := viewDefinition{Stmt: "CREATE VIEW d." + name + " AS " + query, DefaultDatabase: "d", CTEScopeProtocol: &marker}
		return dumpView{name: viewName{"d", name}, create: definition.Stmt, definition: &definition}
	}
	same := view("same", "WITH a AS (SELECT x FROM s), b AS (SELECT x FROM a) SELECT * FROM b")
	for _, tt := range []struct {
		name    string
		views   []dumpView
		guarded bool
	}{
		{name: "no_views"},
		{name: "displaced", views: []dumpView{view("v", displacedQuery)}, guarded: true},
		{name: "one_of_several", views: []dumpView{same, view("v", displacedQuery), view("w", displacedQuery)}, guarded: true},
		{name: "same_bindings", views: []dumpView{same}},
		{name: "order_then_limit", views: []dumpView{view("v", "(WITH a AS (SELECT 2 AS x UNION ALL SELECT 1 AS x) SELECT x FROM a ORDER BY x DESC) LIMIT 1")}},
		{name: "limit_then_order", views: []dumpView{view("v", "(WITH a AS (SELECT 2 AS x UNION ALL SELECT 1 AS x) SELECT x FROM a LIMIT 1) ORDER BY x DESC")}},
		{name: "limit_then_order_around", views: []dumpView{view("v", "((WITH a AS (SELECT 2 AS x UNION ALL SELECT 1 AS x) SELECT x FROM a LIMIT 1)) ORDER BY x DESC")}},
		{name: "two_orders", views: []dumpView{view("v", "(WITH a AS (SELECT 2 AS x UNION ALL SELECT 1 AS x) SELECT x FROM a ORDER BY x LIMIT 1) ORDER BY x DESC")}, guarded: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			require.NoError(t, showCurrentRulesGuard(context.Background(), sinkOver(&buf), tt.views, viewSQLMode{lowerCaseTableNames: 1}))
			if tt.guarded {
				require.Equal(t, currentRulesGuard+"\n", buf.String())
			} else {
				require.Empty(t, buf.String())
			}
		})
	}
	// The operator has to learn that only a stop at the error protects the
	// target (a client such as mysql --force sends the rest all the same).
	require.Contains(t, currentRulesGuard, "must stop at the first error")
	require.Contains(t, currentRulesGuard, "--force")
}

// The displaced definition of z_source is in scope by the current rules only.
const displacedQuery = "WITH z_source AS (SELECT 1 AS x) SELECT * FROM (WITH a AS (SELECT x FROM z_source), z_source AS (SELECT 2 AS x) SELECT x FROM a) w"

// The script drops databases and tables long before it recreates a view. The
// guard therefore has to be its first statement, also when the view that
// needs it is in the last of several databases.
func TestCurrentRulesGuardComesFirst(t *testing.T) {
	marker := currentCTEScopeProtocol
	for _, tt := range []struct {
		name, query string
		guarded     bool
	}{
		{name: "guarded", query: displacedQuery, guarded: true},
		{name: "not_guarded", query: "SELECT 1 AS x"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, mock := exportTestDB(t)
			mock.MatchExpectationsInOrder(false)
			definition, err := json.Marshal(map[string]any{"Stmt": "CREATE VIEW v AS " + tt.query, "DefaultDatabase": "d2", "cte_scope_protocol": marker})
			require.NoError(t, err)
			for _, db := range []string{"d1", "d2"} {
				kind, name := catalog.SystemOrdinaryRel, "t"
				if db == "d2" {
					kind, name = catalog.SystemViewRel, "v"
				}
				mock.ExpectQuery("select datname, dat_type from mo_catalog.mo_database where datname = ?" + dbScopePredicate).WithArgs(db).
					WillReturnRows(sqlmock.NewRows([]string{"datname", "dat_type"}).AddRow(db, ""))
				mock.ExpectQuery("show create database `" + db + "`").
					WillReturnRows(sqlmock.NewRows([]string{"Database", "Create Database"}).AddRow(db, "CREATE DATABASE "+db))
				mock.ExpectQuery("select relname,relkind from mo_catalog.mo_tables where reldatabase = ?"+tablesScopePredicate+hiddenHelpersFor(false)).WithArgs(db, db).
					WillReturnRows(sqlmock.NewRows([]string{"relname", "relkind"}).AddRow(name, kind))
			}
			mock.ExpectQuery("show create table `d1`.`t`").
				WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow("t", "CREATE TABLE t (id bigint)"))
			mock.ExpectQuery("select relname,viewdef from mo_catalog.mo_tables where reldatabase = ? and relkind = 'v' and account_id = current_account_id() and relname in (?)").WithArgs("d2", "v").
				WillReturnRows(sqlmock.NewRows([]string{"relname", "viewdef"}).AddRow("v", string(definition)))
			mock.ExpectQuery("select @@lower_case_table_names").
				WillReturnRows(sqlmock.NewRows([]string{"lower_case_table_names"}).AddRow(1))

			var buf bytes.Buffer
			opt := Options{dbs: []string{"d1", "d2"}, emptyTables: true, noData: true, netBufferLength: 16384, csvConf: csvConfig{fieldDelimiter: ','}}
			require.NoError(t, opt.dumpData(context.Background(), sinkOver(&buf)))
			require.NoError(t, mock.ExpectationsWereMet())
			got := buf.String()
			if tt.guarded {
				require.True(t, strings.HasPrefix(got, currentRulesGuard), got)
				require.Equal(t, 1, strings.Count(got, "modump_requires_current_cte_scope_rules AS (SELECT 1 AS x)"), got)
			} else {
				require.NotContains(t, got, "modump_requires_current_cte_scope_rules")
			}
			require.Contains(t, got, "DROP DATABASE IF EXISTS `d1`;")
			require.Contains(t, got, "DROP VIEW IF EXISTS `d2`.`v`;")
		})
	}
}

// A view that cannot be exported fails the dump before it writes anything.
func TestUnexportableViewWritesNothing(t *testing.T) {
	for _, tt := range []struct {
		name, query, defaultDatabase, wantErr string
		selected                              bool
	}{
		// Saved without the marker: the old rules bind it differently.
		{name: "rules", query: displacedQuery, defaultDatabase: "d", wantErr: "recreating it at restore would change its results"},
		{name: "session", query: "SELECT x FROM t", defaultDatabase: "other", selected: true, wantErr: "view d.v resolves unqualified names in database other"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, mock := exportTestDB(t)
			mock.MatchExpectationsInOrder(false)
			mock.ExpectQuery("select datname, dat_type from mo_catalog.mo_database where datname = ?" + dbScopePredicate).WithArgs("d").
				WillReturnRows(sqlmock.NewRows([]string{"datname", "dat_type"}).AddRow("d", ""))
			opt := Options{dbs: []string{"d"}, emptyTables: !tt.selected, netBufferLength: 16384, csvConf: csvConfig{fieldDelimiter: ','}}
			tables := "select relname,relkind from mo_catalog.mo_tables where reldatabase = ?" + tablesScopePredicate + hiddenHelpersFor(false)
			args := []driver.Value{"d", "d"}
			if tt.selected {
				opt.tables = Tables{{Name: "t"}, {Name: "v"}}
				tables += " and relname in (?,?)"
				args = append(args, "t", "v")
			} else {
				mock.ExpectQuery("show create database `d`").
					WillReturnRows(sqlmock.NewRows([]string{"Database", "Create Database"}).AddRow("d", "CREATE DATABASE d"))
			}
			mock.ExpectQuery(tables).WithArgs(args...).
				WillReturnRows(sqlmock.NewRows([]string{"relname", "relkind"}).AddRow("t", catalog.SystemOrdinaryRel).AddRow("v", catalog.SystemViewRel))
			mock.ExpectQuery("select relname,viewdef from mo_catalog.mo_tables where reldatabase = ? and relkind = 'v' and account_id = current_account_id() and relname in (?)").WithArgs("d", "v").
				WillReturnRows(sqlmock.NewRows([]string{"relname", "viewdef"}).AddRow("v", viewDefinitionJSON(t, tt.defaultDatabase, "CREATE VIEW v AS "+tt.query, "")))
			mock.ExpectQuery("select @@lower_case_table_names").
				WillReturnRows(sqlmock.NewRows([]string{"lower_case_table_names"}).AddRow(1))
			var buf bytes.Buffer
			require.ErrorContains(t, opt.dumpData(context.Background(), sinkOver(&buf)), tt.wantErr)
			require.Empty(t, buf.String())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// A guarded view is recreated only by a server with the current rules, so a
// selection from one database compares its bindings by those rules alone:
// the old ones need not bind it. Its own name and the names of its query
// lose the database as for any view, and the output is the same whether
// the view was named with its database or not.
func TestCurrentRulesGuardIntoSession(t *testing.T) {
	marker := currentCTEScopeProtocol
	for _, tt := range []struct {
		name, query, want string
	}{
		// The old rules take the inner t for the CTE itself, an error.
		{name: "self_reference", query: "WITH t AS (SELECT x FROM t) SELECT x FROM t",
			want: "WITH t AS (SELECT x FROM t) SELECT x FROM t"},
		{name: "self_reference_qualified_read", query: "WITH t AS (SELECT x FROM t) SELECT t.x FROM t, d.y",
			want: "WITH t AS (SELECT x FROM t) SELECT t.x FROM t, y"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			creates := []string{"CREATE VIEW d.v AS ", "CREATE VIEW v AS "}
			outputs := make([]string, 0, len(creates))
			for _, create := range creates {
				definition := viewDefinition{Stmt: create + tt.query, DefaultDatabase: "d", CTEScopeProtocol: &marker}
				view := dumpView{name: viewName{"d", "v"}, create: definition.Stmt, definition: &definition, intoSession: true}
				var buf bytes.Buffer
				require.NoError(t, showDumpView(sinkOver(&buf), view, viewSQLMode{lowerCaseTableNames: 1}), create)
				require.Contains(t, buf.String(), "DROP VIEW IF EXISTS `v`;\nCREATE VIEW v AS "+tt.want+";\n")
				outputs = append(outputs, buf.String())
				buf.Reset()
				require.NoError(t, showCurrentRulesGuard(context.Background(), sinkOver(&buf), []dumpView{view}, viewSQLMode{lowerCaseTableNames: 1}))
				require.Equal(t, currentRulesGuard+"\n", buf.String())
			}
			require.Equal(t, outputs[0], outputs[1])
		})
	}
	// By the current rules the outer t of a snapshot read is the CTE, which
	// ignores the snapshot; the old rules, which do not count, fail.
	definition := viewDefinition{Stmt: "CREATE VIEW d.v AS WITH t AS (SELECT x FROM t) SELECT x FROM t {snapshot='s'}", DefaultDatabase: "d", CTEScopeProtocol: &marker}
	view := dumpView{name: viewName{"d", "v"}, create: definition.Stmt, definition: &definition, intoSession: true}
	var buf bytes.Buffer
	require.NoError(t, showDumpView(sinkOver(&buf), view, viewSQLMode{lowerCaseTableNames: 1}))
	require.Contains(t, buf.String(), "DROP VIEW IF EXISTS `v`;\nCREATE VIEW v AS WITH t AS (SELECT x FROM t) SELECT x FROM t {snapshot='s'};")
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

// The reviewed CTE body into the session's database: its ORDER BY reads the
// table t of the default database, so the view cannot follow when that is
// another one, nor when the read is historical. Where the ORDER BY is on the
// layer of the WITH, it reads its CTE, and the view follows.
func TestCTEBodyPagesIntoSession(t *testing.T) {
	const chain = "(WITH t AS (SELECT 7 AS n) (SELECT 1 AS x UNION ALL SELECT 2 AS x)) ORDER BY x * (SELECT MAX(n) FROM t%s)"
	const ownLayer = "WITH t AS (SELECT 7 AS n) (SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT MAX(n) FROM t%s)"
	marker := currentCTEScopeProtocol
	for _, tt := range []struct {
		name, query, snapshot, defaultDatabase, wantErr string
	}{
		{name: "other_default", query: "WITH c AS (" + chain + ") SELECT x FROM c", defaultDatabase: "tpch",
			wantErr: "view owned.v resolves unqualified names in database tpch"},
		{name: "historical", query: "WITH c AS (" + chain + ") SELECT x FROM c", snapshot: " {snapshot='history'}", defaultDatabase: "owned",
			wantErr: "view owned.v reads t at a snapshot"},
		{name: "own_layer_other_default", query: "WITH c AS (" + ownLayer + ") SELECT x FROM c", defaultDatabase: "tpch"},
		{name: "own_layer_historical", query: "WITH c AS (" + ownLayer + ") SELECT x FROM c", snapshot: " {snapshot='history'}", defaultDatabase: "owned"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			query := fmt.Sprintf(tt.query, tt.snapshot)
			definition := viewDefinition{Stmt: "CREATE VIEW owned.v AS " + query, DefaultDatabase: tt.defaultDatabase, CTEScopeProtocol: &marker}
			view := dumpView{name: viewName{"owned", "v"}, create: definition.Stmt, definition: &definition, intoSession: true}
			mode := viewSQLMode{lowerCaseTableNames: 1}
			err := checkSessionViews(context.Background(), []dumpView{view}, mode)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			var buf bytes.Buffer
			require.NoError(t, showDumpView(sinkOver(&buf), view, mode))
			require.Contains(t, buf.String(), "CREATE VIEW v AS "+query+";")
		})
	}
}
