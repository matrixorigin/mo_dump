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
	"os"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/matrixorigin/mo_dump/internal/catalog"
	"github.com/stretchr/testify/require"
)

// A selection from one database restores into the session's database, and
// its views go there too: no USE, no database in the DROP or the CREATE. A
// view that reads unqualified names in another database cannot follow.
func TestShowDumpViewIntoSession(t *testing.T) {
	for _, tt := range []struct {
		name, create, defaultDatabase string
		// database holds the view; src when empty.
		database      string
		lower         int64
		want, wantErr string
		// current marks a view saved by the current CTE rules.
		current bool
	}{
		{name: "unqualified", create: "CREATE VIEW v AS SELECT id FROM person", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT id FROM person"},
		{name: "qualified", create: "CREATE VIEW src.v AS SELECT id FROM person", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT id FROM person"},
		{name: "quoted", create: "CREATE /* c */ VIEW IF NOT EXISTS `src` . `v` AS SELECT 1", defaultDatabase: "src",
			want: "CREATE /* c */ VIEW IF NOT EXISTS  `v` AS SELECT 1"},
		{name: "altered", create: "ALTER VIEW src.v AS SELECT id FROM person", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT id FROM person"},
		{name: "graph", create: "CREATE VIEW src.v AS " + graphTableQuery, defaultDatabase: "src",
			want: "CREATE VIEW v AS " + graphTableQuery},
		{name: "folded_default", create: "CREATE VIEW src.v AS SELECT id FROM person", defaultDatabase: "SRC", lower: 1,
			want: "CREATE VIEW v AS SELECT id FROM person"},
		{name: "other_default_qualified_reads", create: "CREATE VIEW src.v AS SELECT id FROM other.person", defaultDatabase: "other",
			want: "CREATE VIEW v AS SELECT id FROM other.person"},
		// Names of the view's own database move with it, wherever they are.
		{name: "self_qualified", create: "CREATE VIEW src.v AS SELECT id FROM src.person", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT id FROM person"},
		{name: "self_qualified_unqualified_view", create: "CREATE VIEW v AS SELECT id FROM `src` . `person`", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT id FROM  `person`"},
		{name: "self_qualified_everywhere", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH c AS (SELECT id FROM src.person) SELECT src.person.id, 'src.person' AS s /* src.person */ FROM src.person " +
				"JOIN other.t ON src.person.id = other.t.id WHERE src.person.id IN (SELECT id FROM c)",
			want: "CREATE VIEW v AS WITH c AS (SELECT id FROM person) SELECT person.id, 'src.person' AS s /* src.person */ FROM person " +
				"JOIN other.t ON person.id = other.t.id WHERE person.id IN (SELECT id FROM c)"},
		{name: "self_qualified_folded", create: "CREATE VIEW src.v AS SELECT id FROM SRC.person", defaultDatabase: "src", lower: 1,
			want: "CREATE VIEW v AS SELECT id FROM person"},
		// The server folds names with strings.ToLower and compares them
		// exactly: σ and ς are distinct databases, though Unicode case
		// folding equates them.
		{name: "self_qualified_unicode_folded", database: "σ", create: "CREATE VIEW `σ`.v AS SELECT id FROM `Σ`.t", defaultDatabase: "σ", lower: 1,
			want: "CREATE VIEW v AS SELECT id FROM t"},
		{name: "other_database_unicode_fold_only", database: "ς", create: "CREATE VIEW `ς`.v AS SELECT id FROM `σ`.t", defaultDatabase: "ς", lower: 1,
			want: "CREATE VIEW v AS SELECT id FROM `σ`.t"},
		{name: "self_qualified_case_sensitive", create: "CREATE VIEW src.v AS SELECT id FROM SRC.person", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT id FROM SRC.person"},
		// With 2 the server looks relations up by the database spelling as
		// written: Src and src are two databases, as after a change from 0.
		{name: "mode2_other_spelling_is_other_database", create: "CREATE VIEW src.v AS SELECT id FROM Src.t", defaultDatabase: "src", lower: 2,
			want: "CREATE VIEW v AS SELECT id FROM Src.t"},
		{name: "mode2_own_spelling", create: "CREATE VIEW src.v AS SELECT id FROM src.t JOIN Src.t AS o USING (id)", defaultDatabase: "src", lower: 2,
			want: "CREATE VIEW v AS SELECT id FROM t JOIN Src.t AS o USING (id)"},
		{name: "mode2_default_other_spelling", create: "CREATE VIEW Src.v AS SELECT id FROM t", database: "Src", defaultDatabase: "src", lower: 2,
			wantErr: "view Src.v resolves unqualified names in database src"},
		// But it folds the database of a column: SRC.t.id reads src.t and
		// moves with it, unless a table t of another database could take it.
		{name: "mode2_column_other_spelling", create: "CREATE VIEW src.v AS SELECT SRC.t.id FROM src.t", defaultDatabase: "src", lower: 2,
			want: "CREATE VIEW v AS SELECT t.id FROM t"},
		// Removing a qualifier must not join the words around it: not`src`.t
		// would become nott.
		{name: "qualifier_between_words", create: "CREATE VIEW src.v AS SELECT t.id FROM src.t CROSS JOIN src.t AS nott WHERE not`src`.t.flag",
			defaultDatabase: "src", want: "CREATE VIEW v AS SELECT t.id FROM t CROSS JOIN t AS nott WHERE not t.flag"},
		{name: "mode2_qualifier_between_words", create: "CREATE VIEW src.v AS SELECT t.id FROM src.t CROSS JOIN src.t AS nott WHERE not`SRC`.t.flag",
			defaultDatabase: "src", lower: 2, want: "CREATE VIEW v AS SELECT t.id FROM t CROSS JOIN t AS nott WHERE not t.flag"},
		// Nor turn the operators around it into a comment.
		{name: "qualifier_between_minus_signs", create: "CREATE VIEW src.v AS SELECT t.id FROM src.t WHERE 1--src. t.flag\n= 2",
			defaultDatabase: "src", wantErr: "view src.v: cannot remove database src from its names"},
		{name: "qualifier_between_slashes", create: "CREATE VIEW src.v AS SELECT t.id FROM src.t WHERE 2/src./* x */t.flag\n= 2",
			defaultDatabase: "src", wantErr: "view src.v: cannot remove database src from its names"},
		// Or let the server's removal of a block comment do so; here the
		// executable comment hides the block comment until src is gone.
		{name: "qualifier_before_stored_comment", create: "CREATE VIEW src.v AS SELECT t.id FROM src.t WHERE 1--src/*!50000 ./* x */t.flag\n= src */.t.id",
			defaultDatabase: "src", wantErr: "view src.v: cannot remove database src from its names"},
		{name: "mode2_column_other_database_table", create: "CREATE VIEW src.v AS SELECT src.t.id FROM Src.t", defaultDatabase: "src", lower: 2,
			wantErr: "view src.v: without database src, its names would bind other objects"},
		// After a dot the server scans a name, even one spelled like a
		// keyword, also across a comment.
		{name: "keyword_after_dot", create: "CREATE VIEW src.v AS SELECT t.begin, t . /* c */ end, src.t.id FROM src.t AS t", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT t.begin, t . /* c */ end, t.id FROM t AS t"},
		// An alias spelled like the database qualifies a column; removing it
		// could bind the column elsewhere.
		{name: "alias_named_like_database", create: "CREATE VIEW src.v AS SELECT src.id FROM src.person src", defaultDatabase: "src",
			wantErr: "view src.v: cannot remove database src from its names"},
		// Without the qualifier a name must still bind the same object: a
		// CTE or DUAL spelled like the table would take its place.
		{name: "cte_named_like_table", create: "CREATE VIEW src.v AS WITH person AS (SELECT 42 AS id) SELECT id FROM src.person", defaultDatabase: "src",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		{name: "cte_in_subquery_named_like_table", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT p.id FROM src.person p JOIN (WITH person AS (SELECT 1 AS id) SELECT id FROM src.person) x ON p.id = x.id",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		{name: "dual_table", create: "CREATE VIEW src.v AS SELECT 1 FROM src.`dual`", defaultDatabase: "src",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		// A column given as src.person.id becomes person.id, which another
		// relation called person could bind.
		{name: "column_table_of_other_database", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT src.person.id FROM src.person JOIN other.person ON src.person.id = other.person.id",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		{name: "column_table_alias", create: "CREATE VIEW src.v AS SELECT src.person.id FROM src.person, other.t AS person", defaultDatabase: "src",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		{name: "column_table_cte", create: "CREATE VIEW src.v AS WITH person AS (SELECT 1 AS id) SELECT src.person.id FROM src.person p, person", defaultDatabase: "src",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		// UNPIVOT carries its alias outside AliasClause; the alias binds
		// src.p.id no more, p.id it does.
		{name: "column_table_unpivot_alias", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT src.p.id FROM src.p WHERE EXISTS (SELECT 1 FROM src.q " +
				"UNPIVOT (id FOR k IN (x)) AS p WHERE src.p.id = 1)",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		// The source of UNPIVOT binds its own names before the alias.
		{name: "column_table_in_unpivot_source", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT id FROM src.p WHERE EXISTS (SELECT 1 FROM (other.p JOIN src.q ON src.p.id = q.x) " +
				"UNPIVOT (amount FOR k IN (x)) AS u)",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		{name: "column_table_unpivot_source", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT src.p.id FROM src.p WHERE EXISTS (SELECT 1 FROM other.p UNPIVOT (id FOR k IN (x)) AS u)",
			want:   "CREATE VIEW v AS SELECT p.id FROM p WHERE EXISTS (SELECT 1 FROM other.p UNPIVOT (id FOR k IN (x)) AS u)"},
		// An alias hides the name of the table it renames.
		{name: "column_table_of_other_database_aliased", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT src.person.id FROM src.person JOIN other.person AS o ON o.id = src.person.id",
			want:   "CREATE VIEW v AS SELECT person.id FROM person JOIN other.person AS o ON o.id = person.id"},
		// The arguments of SAMPLE are names like any other.
		{name: "sample_column", create: "CREATE VIEW v AS SELECT SAMPLE(src.person.id, 1 ROWS) FROM person", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT SAMPLE(person.id, 1 ROWS) FROM person"},
		{name: "sample_column_qualified_view", create: "CREATE VIEW src.v AS SELECT SAMPLE(src.person.id, src.person.name, 1 ROWS) FROM person", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT SAMPLE(person.id, person.name, 1 ROWS) FROM person"},
		{name: "sample_column_alias_of_correlated_block", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT 1 FROM src.person WHERE EXISTS (SELECT SAMPLE(src.person.id, 1 ROWS) FROM other.t AS person)",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		// Each argument names its column like a select item: a column by its
		// name, an expression by its text.
		{name: "sample_expression", create: "CREATE VIEW v AS SELECT SAMPLE(person.id, src.person.id + 1, 1 ROWS) FROM person", defaultDatabase: "src",
			wantErr: "view src.v: without database src, a column named after its expression would be renamed"},
		{name: "sample_expression_alias", create: "CREATE VIEW v AS SELECT SAMPLE(src.person.id + 1, 1 ROWS) AS k FROM person", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT SAMPLE(person.id + 1, 1 ROWS) AS k FROM person"},
		// The current CTE scope rules read the outer x where the old ones,
		// with x masked by the later inner declaration, read the table.
		{name: "cte_masked_named_like_table", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH x AS (SELECT 42 AS id) SELECT w.id FROM " +
				"(WITH y AS (SELECT id FROM src.x), x AS (SELECT 2 AS id) SELECT id FROM y) AS w",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		// The later sibling masks x in a's body, and no enclosing x exists:
		// both rules read the table there, though a WITH around it
		// declares x.
		{name: "cte_masked_without_enclosing_definition", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH a AS (SELECT id FROM src.x), x AS (SELECT 2 AS id) SELECT id FROM a",
			want:   "CREATE VIEW v AS WITH a AS (SELECT id FROM x), x AS (SELECT 2 AS id) SELECT id FROM a"},
		// A relation in scope of the column: its own block, the ORDER BY of
		// that block, or a block that encloses it.
		{name: "column_table_order_by", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT other.person.id FROM src.person JOIN other.person USING (id) ORDER BY src.person.id",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		{name: "column_table_alias_of_correlated_block", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT 1 FROM src.person WHERE EXISTS (SELECT src.person.id FROM other.t AS person)",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		// A relation of a nested block cannot bind a column of the block
		// that encloses it.
		{name: "column_table_alias_in_subquery", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT src.person.id FROM src.person WHERE EXISTS (SELECT 1 FROM src.address AS person)",
			want:   "CREATE VIEW v AS SELECT person.id FROM person WHERE EXISTS (SELECT 1 FROM address AS person)"},
		{name: "column_table_after_alias_in_subquery", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT 1 FROM src.person WHERE EXISTS (SELECT 1 FROM src.address AS person) AND src.person.id > 0",
			want:   "CREATE VIEW v AS SELECT 1 FROM person WHERE EXISTS (SELECT 1 FROM address AS person) AND person.id > 0"},
		{name: "column_table_in_union_of_blocks", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS (SELECT src.person.id FROM src.person) UNION ALL (SELECT a.id FROM src.address AS a) ORDER BY id",
			want:   "CREATE VIEW v AS (SELECT person.id FROM person) UNION ALL (SELECT a.id FROM address AS a) ORDER BY id"},
		{name: "column_table_alias_in_derived_table", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT src.person.id FROM src.person JOIN (SELECT id FROM other.t AS person) AS d ON src.person.id = d.id",
			want:   "CREATE VIEW v AS SELECT person.id FROM person JOIN (SELECT id FROM other.t AS person) AS d ON person.id = d.id"},
		// A CTE in a nested block is out of scope of the outer names.
		{name: "cte_in_subquery_named_like_column_table", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT src.person.id FROM src.person WHERE EXISTS (WITH person AS (SELECT 1 AS id) SELECT id FROM person)",
			want:   "CREATE VIEW v AS SELECT person.id FROM person WHERE EXISTS (WITH person AS (SELECT 1 AS id) SELECT id FROM person)"},
		{name: "cte_in_derived_table_named_like_relation", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT d.id FROM src.x, (WITH x AS (SELECT 1 AS id) SELECT id FROM x) AS d",
			want:   "CREATE VIEW v AS SELECT d.id FROM x, (WITH x AS (SELECT 1 AS id) SELECT id FROM x) AS d"},
		// A correlated column in the CTE's block would bind the CTE.
		{name: "cte_in_scope_of_correlated_column", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT 1 FROM src.person WHERE EXISTS (WITH person AS (SELECT 1 AS id) SELECT 1 FROM person AS p WHERE p.id = src.person.id)",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		// The branches of a set operation are bound apart.
		{name: "column_table_alias_in_other_union_branch", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT src.person.id FROM src.person UNION ALL SELECT person.id FROM other.t AS person",
			want:   "CREATE VIEW v AS SELECT person.id FROM person UNION ALL SELECT person.id FROM other.t AS person"},
		{name: "column_table_alias_in_same_union_branch", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT 1 UNION ALL SELECT src.person.id FROM src.person, other.t AS person",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		// A CTE body is bound in the scope of its declaration, without the
		// FROM clause of the declaring query.
		{name: "cte_body_out_of_scope_of_declaring_from", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH a AS (SELECT src.x.id FROM src.x) SELECT a.id FROM a, other.t AS x",
			want:   "CREATE VIEW v AS WITH a AS (SELECT x.id FROM x) SELECT a.id FROM a, other.t AS x"},
		{name: "cte_body_out_of_scope_of_later_sibling", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH a AS (SELECT src.x.id FROM src.x), x AS (SELECT 1 AS id) SELECT a.id FROM a",
			want:   "CREATE VIEW v AS WITH a AS (SELECT x.id FROM x), x AS (SELECT 1 AS id) SELECT a.id FROM a"},
		{name: "parenthesized_cte_body_out_of_scope_of_declaring_from", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS (WITH a AS (SELECT src.x.id FROM src.x) SELECT a.id FROM a, other.t AS x)",
			want:   "CREATE VIEW v AS (WITH a AS (SELECT x.id FROM x) SELECT a.id FROM a, other.t AS x)"},
		{name: "cte_body_in_scope_of_earlier_sibling", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT 1 FROM src.x WHERE EXISTS (WITH x AS (SELECT 1 AS id), a AS (SELECT src.x.id AS id FROM x) SELECT 1 FROM a)",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		// A recursive WITH is taken to put all of its CTEs in scope.
		{name: "recursive_cte_body_in_scope_of_later_sibling", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT 1 FROM src.x WHERE EXISTS (WITH RECURSIVE a AS (SELECT src.x.id AS id FROM x), x AS (SELECT 1 AS id) SELECT 1 FROM a)",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		{name: "cte_body_in_scope_of_enclosing_from", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT 1 FROM other.t AS x WHERE EXISTS (WITH a AS (SELECT src.x.id FROM src.y) SELECT 1 FROM a)",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		// An alias of a table of the database keeps the database in its
		// binding: src.person.id and person.id both read it.
		{name: "column_table_own_alias", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT src.person.id FROM src.person AS person",
			want:   "CREATE VIEW v AS SELECT person.id FROM person AS person"},
		{name: "column_table_alias_of_other_own_table", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT src.person.id FROM x AS person",
			want:   "CREATE VIEW v AS SELECT person.id FROM x AS person"},
		{name: "column_table_alias_of_cte", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS WITH x AS (SELECT 1 AS id) SELECT src.person.id FROM src.person, x AS person",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		// Aliases compare as the server folds them.
		{name: "column_table_alias_unicode_fold_only", defaultDatabase: "src", lower: 1,
			create: "CREATE VIEW src.v AS SELECT src.`ς`.id FROM src.`ς`, other.t AS `σ`",
			want:   "CREATE VIEW v AS SELECT `ς`.id FROM `ς`, other.t AS `σ`"},
		{name: "column_table_alias_folded", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT src.person.id FROM src.person, other.t AS PERSON",
			wantErr: "view src.v: without database src, its names would bind other objects"},
		// A keyword is a name after the qualifier only.
		{name: "keyword_table", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT src.json_table.id FROM src.json_table",
			want:   "CREATE VIEW v AS SELECT `json_table`.id FROM `json_table`"},
		// A column without an alias is named after its expression: one that
		// the view's readers see refuses the rewrite.
		{name: "expression_column_name", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT src.person.id + 1, src.person.Id FROM src.person",
			wantErr: "view src.v: without database src, a column named after its expression would be renamed"},
		{name: "expression_column_name_of_union", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT (SELECT max(id) FROM src.x) UNION ALL SELECT 1 FROM src.person UNION ALL SELECT 2",
			wantErr: "view src.v: without database src, a column named after its expression would be renamed"},
		{name: "expression_column_name_of_later_union_query", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS (SELECT 1 AS n FROM src.person) UNION ALL (SELECT (SELECT max(id) FROM src.x))",
			want:   "CREATE VIEW v AS (SELECT 1 AS n FROM person) UNION ALL (SELECT (SELECT max(id) FROM x))"},
		{name: "expression_column_name_in_derived_table", defaultDatabase: "src",
			create:  "CREATE VIEW src.v (n) AS SELECT * FROM (SELECT (SELECT max(id) FROM src.x)) AS d",
			wantErr: "view src.v: without database src, a column named after its expression would be renamed"},
		{name: "expression_column_name_in_cte", defaultDatabase: "src",
			create:  "CREATE VIEW src.v (n) AS WITH c AS (SELECT src.x.id + 1 FROM src.x) SELECT * FROM c",
			wantErr: "view src.v: without database src, a column named after its expression would be renamed"},
		{name: "expression_column_name_listed", defaultDatabase: "src",
			create: "CREATE VIEW src.v (n, m) AS SELECT src.person.id + 1, (SELECT max(id) FROM src.x) FROM src.person",
			want:   "CREATE VIEW v (n, m) AS SELECT person.id + 1, (SELECT max(id) FROM x) FROM person"},
		{name: "expression_column_name_aliased", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT src.person.id + 1 AS n, src.person.id FROM src.person",
			want:   "CREATE VIEW v AS SELECT person.id + 1 AS n, person.id FROM person"},
		{name: "expression_column_name_in_subquery", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT id FROM src.person WHERE id IN (SELECT src.x.id - 69 FROM src.x)",
			want:   "CREATE VIEW v AS SELECT id FROM person WHERE id IN (SELECT x.id - 69 FROM x)"},
		// A column list names all the columns in place of their expressions.
		{name: "expression_column_name_cte_listed", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH c(n) AS (SELECT src.person.id + 1 FROM src.person UNION ALL SELECT 1) SELECT n FROM c",
			want:   "CREATE VIEW v AS WITH c(n) AS (SELECT person.id + 1 FROM person UNION ALL SELECT 1) SELECT n FROM c"},
		{name: "expression_column_name_derived_listed", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT n FROM (SELECT src.person.id + 1 FROM src.person) AS d(n)",
			want:   "CREATE VIEW v AS SELECT n FROM (SELECT person.id + 1 FROM person) AS d(n)"},
		// The list of a recursive CTE may name only its first columns: the
		// others keep their expressions as names.
		{name: "expression_column_name_recursive_partly_listed", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH RECURSIVE c(n) AS (SELECT 1, src.person.id + 1 FROM src.person UNION ALL SELECT n + 1, 1 FROM c WHERE n < 1) " +
				"SELECT c.`src.person.id + 1` AS v FROM c",
			wantErr: "a column named after its expression would be renamed"},
		{name: "expression_column_name_recursive_star", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH RECURSIVE c(a, b) AS (SELECT other.t.*, src.person.id + 1 FROM other.t, src.person UNION ALL SELECT a, b, 1 FROM c WHERE a < 1) " +
				"SELECT a FROM c",
			wantErr: "a column named after its expression would be renamed"},
		{name: "expression_column_name_recursive_listed", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH RECURSIVE c(n, m) AS (SELECT 1, src.person.id + 1 FROM src.person UNION ALL SELECT n + 1, 1 FROM c WHERE n < 1) SELECT m FROM c",
			want:   "CREATE VIEW v AS WITH RECURSIVE c(n, m) AS (SELECT 1, person.id + 1 FROM person UNION ALL SELECT n + 1, 1 FROM c WHERE n < 1) SELECT m FROM c"},
		{name: "expression_column_name_recursive_listed_part", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH RECURSIVE c(n) AS (SELECT src.person.id + 1, 1 AS m FROM src.person UNION ALL SELECT n + 1, 1 FROM c WHERE n < 1) SELECT n FROM c",
			want:   "CREATE VIEW v AS WITH RECURSIVE c(n) AS (SELECT person.id + 1, 1 AS m FROM person UNION ALL SELECT n + 1, 1 FROM c WHERE n < 1) SELECT n FROM c"},
		// database.table.* names the database as well.
		{name: "star_qualified", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT src.person.* FROM src.person",
			want:   "CREATE VIEW v AS SELECT person.* FROM person"},
		{name: "star_qualified_unused_cte", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH unused AS (SELECT src.person.* FROM src.person) SELECT 1 AS n",
			want:   "CREATE VIEW v AS WITH unused AS (SELECT person.* FROM person) SELECT 1 AS n"},
		{name: "star_of_table", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT person.*, o.* FROM src.person, other.src AS o",
			want:   "CREATE VIEW v AS SELECT person.*, o.* FROM person, other.src AS o"},
		{name: "star_qualified_shadowed", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT src.person.* FROM src.person, other.t AS person",
			wantErr: "its names would bind other objects"},
		// The session's database holds the current table, not the history
		// that a snapshot of the view's own database holds.
		{name: "historical_qualified", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT id FROM src.person {snapshot='history'}",
			wantErr: "view src.v reads person at a snapshot"},
		{name: "historical_unqualified", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT id FROM person {snapshot='history'}",
			wantErr: "view src.v reads person at a snapshot"},
		{name: "historical_folded", defaultDatabase: "src", lower: 1,
			create:  "CREATE VIEW src.v AS SELECT x.id FROM src.x, SRC.person {snapshot='history'}",
			wantErr: "view src.v reads person at a snapshot"},
		{name: "historical_other_database", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT x.id FROM other.person {snapshot='history'}, src.x",
			want:   "CREATE VIEW v AS SELECT x.id FROM other.person {snapshot='history'}, x"},
		// The old rules discard the WITH of a parenthesized CTE body, which
		// the current ones bind: its names count as well. Only a server with
		// the current rules saves such a view.
		{name: "historical_wrapped_cte", defaultDatabase: "src", current: true,
			create:  "CREATE VIEW src.v AS WITH c AS (WITH q AS (SELECT x FROM src.t {snapshot='history'}) (SELECT x FROM q)) SELECT x FROM c",
			wantErr: "view src.v reads t at a snapshot"},
		{name: "historical_wrapped_cte_unqualified", defaultDatabase: "src", current: true,
			create:  "CREATE VIEW v AS WITH c AS (WITH q AS (SELECT x FROM t {snapshot='history'}) (SELECT x FROM q)) SELECT x FROM c",
			wantErr: "view src.v reads t at a snapshot"},
		{name: "historical_wrapped_cte_other_database", defaultDatabase: "src", current: true,
			create: "CREATE VIEW src.v AS WITH c AS (WITH q AS (SELECT x FROM other.t {snapshot='history'}) (SELECT x FROM q)) SELECT x FROM c",
			want:   "CREATE VIEW v AS WITH c AS (WITH q AS (SELECT x FROM other.t {snapshot='history'}) (SELECT x FROM q)) SELECT x FROM c"},
		// Both rule sets bind src.t in the body of t to the table, so the
		// view has no guard; without its database, the old rules take t for
		// the CTE itself and fail.
		{name: "cte_body_reads_table_of_its_name", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS WITH t AS (SELECT x FROM src.t) SELECT x FROM t",
			wantErr: "its names would bind other objects"},
		{name: "cte_body_reads_table_of_its_name_current", defaultDatabase: "src", current: true,
			create:  "CREATE VIEW src.v AS WITH t AS (SELECT x FROM src.t) SELECT x FROM t",
			wantErr: "its names would bind other objects"},
		{name: "historical_in_sample", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT SAMPLE((SELECT MAX(id) FROM src.person {snapshot='history'}), 1 ROWS) AS m FROM x",
			wantErr: "view src.v reads person at a snapshot"},
		// The current rules bind an outer page of a WITH query outside its
		// CTEs: nation and t name tables there, and the view's own database
		// holds only the current t.
		{name: "page_reads_default_database", database: "owned", defaultDatabase: "tpch", current: true,
			create:  "CREATE VIEW owned.v AS (WITH nation AS (SELECT 7 AS n) SELECT 1 AS x UNION ALL SELECT 2 AS x LIMIT 2) ORDER BY x * (SELECT MAX(n) FROM nation) LIMIT 1",
			wantErr: "view owned.v resolves unqualified names in database tpch"},
		// One page reads the table too when its subquery names the CTE.
		{name: "single_page_reads_default_database", database: "owned", defaultDatabase: "tpch", current: true,
			create:  "CREATE VIEW owned.v AS (WITH nation AS (SELECT 7 AS n) SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT MAX(n) FROM nation) LIMIT 1",
			wantErr: "view owned.v resolves unqualified names in database tpch"},
		// The ORDER BY of the WITH's own layer reads the CTE.
		{name: "own_layer_reads_cte", database: "owned", defaultDatabase: "tpch", current: true,
			create: "CREATE VIEW owned.v AS WITH nation AS (SELECT 7 AS n) (SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT MAX(n) FROM nation) LIMIT 1",
			want:   "CREATE VIEW v AS WITH nation AS (SELECT 7 AS n) (SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT MAX(n) FROM nation) LIMIT 1"},
		{name: "historical_page", defaultDatabase: "src", current: true,
			create:  "CREATE VIEW src.v AS (WITH t AS (SELECT 7 AS x) SELECT 1 AS x UNION ALL SELECT 2 AS x LIMIT 2) ORDER BY x * (SELECT MAX(x) FROM t {snapshot='history'}) LIMIT 1",
			wantErr: "view src.v reads t at a snapshot"},
		{name: "historical_single_page", defaultDatabase: "src", current: true,
			create:  "CREATE VIEW src.v AS (WITH t AS (SELECT 7 AS x) SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT MAX(x) FROM t {snapshot='history'}) LIMIT 1",
			wantErr: "view src.v reads t at a snapshot"},
		{name: "historical_own_layer", defaultDatabase: "src", current: true,
			create: "CREATE VIEW src.v AS WITH t AS (SELECT 7 AS x) (SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT MAX(x) FROM t {snapshot='history'}) LIMIT 1",
			want:   "CREATE VIEW v AS WITH t AS (SELECT 7 AS x) (SELECT 1 AS x UNION ALL SELECT 2 AS x) ORDER BY x * (SELECT MAX(x) FROM t {snapshot='history'}) LIMIT 1"},
		{name: "historical_cte_name", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH person AS (SELECT 1 AS id) SELECT id FROM person {snapshot='history'}",
			want:   "CREATE VIEW v AS WITH person AS (SELECT 1 AS id) SELECT id FROM person {snapshot='history'}"},
		// Unqualified DUAL is a virtual row source without a history, and
		// src.dual a table.
		{name: "historical_dual", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS SELECT 1 AS n FROM dual {snapshot='history'}",
			want:   "CREATE VIEW v AS SELECT 1 AS n FROM dual {snapshot='history'}"},
		{name: "historical_table_dual", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS SELECT 1 AS n FROM src.dual {snapshot='history'}",
			wantErr: "view src.v reads dual at a snapshot"},
		// A CTE read only by another CTE that nothing reads is still a CTE.
		{name: "historical_cte_name_unused", defaultDatabase: "src",
			create: "CREATE VIEW src.v AS WITH a AS (SELECT 1 AS x), b AS (SELECT x FROM a {snapshot='history'}) SELECT 1 AS n",
			want:   "CREATE VIEW v AS WITH a AS (SELECT 1 AS x), b AS (SELECT x FROM a {snapshot='history'}) SELECT 1 AS n"},
		{name: "historical_unused_cte_table", defaultDatabase: "src",
			create:  "CREATE VIEW src.v AS WITH b AS (SELECT id FROM person {snapshot='history'}) SELECT 1 AS n",
			wantErr: "view src.v reads person at a snapshot"},
		{name: "cte_named_otherwise", create: "CREATE VIEW src.v AS WITH c AS (SELECT 42 AS id) SELECT c.id FROM src.person, c", defaultDatabase: "src",
			want: "CREATE VIEW v AS WITH c AS (SELECT 42 AS id) SELECT c.id FROM person, c"},
		{name: "other_default", create: "CREATE VIEW src.v AS SELECT id FROM person", defaultDatabase: "other",
			wantErr: "view src.v resolves unqualified names in database other"},
		{name: "case_sensitive_default", create: "CREATE VIEW src.v AS SELECT id FROM person", defaultDatabase: "SRC",
			wantErr: "view src.v resolves unqualified names in database SRC"},
		// The server reads a sequence of a stored view in its saved default
		// database, whatever the call's argument.
		{name: "sequence_other_default", create: "CREATE VIEW src.v AS SELECT nextval('s') AS n", defaultDatabase: "other",
			wantErr: "view src.v resolves unqualified names in database other"},
		{name: "sequence_spelling_other_default", create: "CREATE VIEW src.v AS SELECT 1 AS n FROM other.t1 WHERE SetVal('s', 5) > 0 OR CURRVAL('s') > 0",
			defaultDatabase: "other", wantErr: "view src.v resolves unqualified names in database other"},
		{name: "sequence_own_default", create: "CREATE VIEW src.v AS SELECT nextval('s') AS n", defaultDatabase: "src",
			want: "CREATE VIEW v AS SELECT nextval('s') AS n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lower := tt.lower
			database := tt.database
			if database == "" {
				database = "src"
			}
			view := dumpView{
				name: viewName{database, "v"}, create: tt.create, intoSession: true,
				definition: &viewDefinition{Stmt: tt.create, DefaultDatabase: tt.defaultDatabase, LowerCaseTableNames: &lower},
			}
			if tt.current {
				marker := currentCTEScopeProtocol
				view.definition.CTEScopeProtocol = &marker
			}
			var buf bytes.Buffer
			err := showDumpView(sinkOver(&buf), view, viewSQLMode{lowerCaseTableNames: 1})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			got := buf.String()
			require.NotContains(t, got, "USE ")
			require.Contains(t, got, "DROP VIEW IF EXISTS `v`;\n"+tt.want+";")
		})
	}
}

// The reviewed restore: -db src -tbl person,g,v imported into another
// database creates the table, the graph and the view over the graph there.
func TestDumpSelectedGraphTableViewIntoSession(t *testing.T) {
	const (
		table = "CREATE TABLE `person` (\n  `id` int NOT NULL,\n  PRIMARY KEY (`id`)\n)"
		graph = "CREATE PROPERTY GRAPH `g` VERTEX TABLES (`person` KEY (`id`))"
		view  = "CREATE VIEW src.v AS " + graphTableQuery
	)
	mock, output := mockDumpOutput(t)
	mock.ExpectQuery("select datname, dat_type from mo_catalog.mo_database where datname = ?" + dbScopePredicate).WithArgs("src").
		WillReturnRows(sqlmock.NewRows([]string{"datname", "dat_type"}).AddRow("src", ""))
	mock.ExpectQuery("select relname,relkind from mo_catalog.mo_tables where reldatabase = ?"+tablesScopePredicate+hiddenHelpersFor(false)+
		" and relname in (?,?,?)").WithArgs("src", "src", "person", "g", "v").
		WillReturnRows(sqlmock.NewRows([]string{"relname", "relkind"}).
			AddRow("v", catalog.SystemViewRel).AddRow("g", catalog.SystemGraphRel).AddRow("person", catalog.SystemOrdinaryRel))
	mock.ExpectQuery("select relname,viewdef from mo_catalog.mo_tables where reldatabase = ? and relkind = 'v' and account_id = current_account_id() and relname in (?)").WithArgs("src", "v").
		WillReturnRows(sqlmock.NewRows([]string{"relname", "viewdef"}).AddRow("v", viewDefinitionJSON(t, "src", view, "")))
	mock.ExpectQuery("select @@lower_case_table_names").WillReturnRows(sqlmock.NewRows([]string{"lower_case_table_names"}).AddRow(1))
	mock.ExpectQuery("show create property graph `src`.`g`").
		WillReturnRows(sqlmock.NewRows([]string{"Property Graph", "Create Property Graph"}).AddRow("g", graph))
	mock.ExpectQuery("show create table `src`.`person`").
		WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow("person", table))
	mock.ExpectQuery("show property graphs from `src`").
		WillReturnRows(sqlmock.NewRows([]string{"Property_graphs_in_src", "Status"}).AddRow("g", "VALID"))
	mock.ExpectQuery("select * from `src`.`person`").
		WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("id").OfType("INT", int64(0))).AddRow(int64(1)))

	opt := Options{dbs: []string{"src"}, tables: Tables{{Name: "person"}, {Name: "g"}, {Name: "v"}}, netBufferLength: defaultNetBufferLength}
	require.NoError(t, runDumpDataOverStdout(t, &opt, context.Background()))
	require.NoError(t, mock.ExpectationsWereMet())

	data, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	got := string(data)
	require.NotContains(t, got, "USE ")
	require.NotContains(t, got, "`src`.`v`")
	at := 0
	for _, want := range []string{
		table + ";",
		"INSERT INTO `person` VALUES (1);",
		"DROP PROPERTY GRAPH IF EXISTS `g`;",
		graph + ";",
		"DROP VIEW IF EXISTS `v`;",
		"CREATE VIEW v AS " + graphTableQuery + ";",
	} {
		i := strings.Index(got[at:], want)
		require.GreaterOrEqual(t, i, 0, "%q missing or out of order in:\n%s", want, got)
		at += i + len(want)
	}
}

// Servers before JSON_TABLE support accepted json_table as an unquoted name
// and persisted views as written. The current parser reserves the word, so
// the dump quotes it where it is a name and keeps JSON_TABLE( ... ) calls.
func TestViewLegacyJSONTableIdentifier(t *testing.T) {
	for _, tt := range []struct {
		name, create, want string
		refs               []viewName
	}{
		{name: "relation", create: "CREATE VIEW v AS SELECT id FROM json_table",
			want: "CREATE VIEW v AS SELECT id FROM `json_table`", refs: []viewName{{"db", "json_table"}}},
		{name: "column_and_case", create: "CREATE VIEW v AS SELECT Json_Table FROM t",
			want: "CREATE VIEW v AS SELECT `Json_Table` FROM t", refs: []viewName{{"db", "t"}}},
		{name: "with_call", create: "CREATE VIEW v AS SELECT j.x FROM json_table AS s, JSON_TABLE(s.doc, '$[*]' COLUMNS (x INT PATH '$')) AS j",
			want: "CREATE VIEW v AS SELECT j.x FROM `json_table` AS s, JSON_TABLE(s.doc, '$[*]' COLUMNS (x INT PATH '$')) AS j",
			refs: []viewName{{"db", "json_table"}}},
		// The view's own name is followed by its column list, not a call.
		{name: "view_name_column_list", create: "CREATE VIEW json_table (id) AS SELECT 1",
			want: "CREATE VIEW `json_table` (id) AS SELECT 1"},
		// After a qualifier the word is a name to the current parser too.
		{name: "qualified_view_name_column_list", create: "CREATE VIEW db.json_table (id) AS SELECT 1",
			want: "CREATE VIEW db.json_table (id) AS SELECT 1"},
		{name: "view_name_if_not_exists", create: "CREATE VIEW IF NOT EXISTS json_table (id) AS SELECT 1",
			want: "CREATE VIEW IF NOT EXISTS `json_table` (id) AS SELECT 1"},
		{name: "cte_name_column_list", create: "CREATE VIEW v AS WITH json_table (a) AS (SELECT 1) SELECT a FROM json_table",
			want: "CREATE VIEW v AS WITH `json_table` (a) AS (SELECT 1) SELECT a FROM `json_table`"},
		{name: "derived_alias_column_list", create: "CREATE VIEW v AS SELECT a FROM (SELECT 1) AS json_table (a)",
			want: "CREATE VIEW v AS SELECT a FROM (SELECT 1) AS `json_table` (a)"},
		// A column called columns is a name in a column list too: a call
		// has a path string before COLUMNS and its column list after.
		{name: "view_name_column_named_columns", create: "CREATE VIEW json_table (columns) AS SELECT 1",
			want: "CREATE VIEW `json_table` (columns) AS SELECT 1"},
		{name: "cte_name_columns_named_columns", create: "CREATE VIEW v AS WITH json_table (a, columns) AS (SELECT 1, 2) SELECT columns FROM json_table",
			want: "CREATE VIEW v AS WITH `json_table` (a, columns) AS (SELECT 1, 2) SELECT columns FROM `json_table`"},
		{name: "view_name_and_call", create: "CREATE VIEW json_table (x) AS SELECT j.x FROM JSON_TABLE('[1]', '$[*]' COLUMNS (x INT PATH '$')) AS j",
			want: "CREATE VIEW `json_table` (x) AS SELECT j.x FROM JSON_TABLE('[1]', '$[*]' COLUMNS (x INT PATH '$')) AS j"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			analysis, err := analyzeDumpView(context.Background(),
				dumpView{name: viewName{"db", "v"}, create: tt.create}, viewSQLMode{lowerCaseTableNames: 1})
			require.NoError(t, err)
			require.Equal(t, tt.want, analysis.create)
			require.Len(t, analysis.references, len(tt.refs))
			for _, ref := range tt.refs {
				require.Contains(t, analysis.references, ref)
			}
		})
	}
	// Other syntax errors are reported as before.
	_, err := analyzeDumpView(context.Background(),
		dumpView{name: viewName{"db", "v"}, create: "CREATE VIEW v AS SELECT FROM json_table"}, viewSQLMode{lowerCaseTableNames: 1})
	require.Error(t, err)
}

// Servers before JSON_TABLE support also accepted a SQL function of that name.
// No spelling of a call to it parses today, quoted or not, so the dump keeps
// it as persisted: only such a server can restore the view.
func TestViewLegacyJSONTableFunction(t *testing.T) {
	for _, tt := range []struct {
		name, create, want string
		refs               []viewName
	}{
		{name: "call", create: "CREATE VIEW v AS SELECT json_table(id) AS x FROM t", refs: []viewName{{"src", "t"}}},
		{name: "spelling_and_space", create: "CREATE VIEW v AS SELECT Json_Table (id), JSON_TABLE(1) FROM t", refs: []viewName{{"src", "t"}}},
		{name: "after_comma_and_alias", create: "CREATE VIEW v AS SELECT id, json_table(id) json_table FROM t WHERE json_table(id, 'a') > 0",
			want: "CREATE VIEW v AS SELECT id, json_table(id) `json_table` FROM t WHERE json_table(id, 'a') > 0", refs: []viewName{{"src", "t"}}},
		{name: "beside_names", create: "CREATE VIEW v AS WITH json_table (a) AS (SELECT json_table(id) FROM t) SELECT a FROM json_table",
			want: "CREATE VIEW v AS WITH `json_table` (a) AS (SELECT json_table(id) FROM t) SELECT a FROM `json_table`", refs: []viewName{{"src", "t"}}},
		{name: "beside_table_function", create: "CREATE VIEW v AS SELECT json_table(j.x) FROM JSON_TABLE('[1]', '$[*]' COLUMNS (x INT PATH '$')) AS j"},
		{name: "nested", create: "CREATE VIEW v AS SELECT json_table(json_table(id)) FROM t ORDER BY (SELECT json_table(1))", refs: []viewName{{"src", "t"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want := tt.want
			if want == "" {
				want = tt.create
			}
			for _, intoSession := range []bool{false, true} {
				view := dumpView{name: viewName{"src", "v"}, create: tt.create, intoSession: intoSession}
				analysis, err := analyzeDumpView(context.Background(), view, viewSQLMode{lowerCaseTableNames: 1})
				require.NoError(t, err)
				require.Len(t, analysis.references, len(tt.refs))
				for _, ref := range tt.refs {
					require.Contains(t, analysis.references, ref)
				}
				var buf bytes.Buffer
				require.NoError(t, showDumpView(sinkOver(&buf), view, viewSQLMode{lowerCaseTableNames: 1}))
				require.Contains(t, buf.String(), "\n"+want+";")
			}
		})
	}
	// The call moves into the session's database with the names around it.
	view := dumpView{name: viewName{"src", "v"}, create: "CREATE VIEW src.v AS SELECT json_table(src.t.id) AS x FROM src.t", intoSession: true}
	var buf bytes.Buffer
	require.NoError(t, showDumpView(sinkOver(&buf), view, viewSQLMode{lowerCaseTableNames: 1}))
	require.Contains(t, buf.String(), "\nCREATE VIEW v AS SELECT json_table(t.id) AS x FROM t;")
}

// The current parser also reserves other words that servers before it
// accepted as names of SQL functions. A call keeps its persisted spelling,
// and the same word as a name, which parses today, stays as it is.
func TestViewLegacyKeywordFunction(t *testing.T) {
	for _, word := range legacyFunctionWords {
		create := "CREATE VIEW v AS SELECT " + word + "(id) AS x, " + strings.ToUpper(word) + " () AS y FROM t"
		view := dumpView{name: viewName{"src", "v"}, create: create}
		analysis, err := analyzeDumpView(context.Background(), view, viewSQLMode{lowerCaseTableNames: 1})
		require.NoError(t, err, word)
		require.Equal(t, map[viewName]struct{}{{"src", "t"}: {}}, analysis.references, word)
		var buf bytes.Buffer
		require.NoError(t, showDumpView(sinkOver(&buf), view, viewSQLMode{lowerCaseTableNames: 1}), word)
		require.Contains(t, buf.String(), "\n"+create+";", word)
	}
	view := dumpView{name: viewName{"src", "v"}, intoSession: true,
		create: "CREATE VIEW src.v AS SELECT path(src.t.path) AS x, t.nested FROM src.t WHERE error(1) = 0"}
	var buf bytes.Buffer
	require.NoError(t, showDumpView(sinkOver(&buf), view, viewSQLMode{lowerCaseTableNames: 1}))
	require.Contains(t, buf.String(), "\nCREATE VIEW v AS SELECT path(t.path) AS x, t.nested FROM t WHERE error(1) = 0;")
}
