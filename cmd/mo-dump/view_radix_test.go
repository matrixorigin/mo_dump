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
	"encoding/json"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

// The catalog bytes release v4.2.8-hotfix-20261119 wrote for this view, as
// MatrixOne keeps them in pkg/sql/plan/view_radix_legacy_artifact_test.go.
// That release reads the view as 0.0065; a server that stamps
// radix_magnitude binds the same CREATE VIEW to the magnitude 65, which is out
// of DECIMAL(4,4)'s range (and DECIMAL(6,4) reads 65.0000).
const releasedRadixViewDef = `{"Stmt":"create view glm36legacy.v as select cast(x'41' as decimal(4,4)) as vcol","DefaultDatabase":"mysql","sql_mode":"ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION,NO_ZERO_DATE,NO_ZERO_IN_DATE,ONLY_FULL_GROUP_BY,STRICT_TRANS_TABLES","security_type":"DEFINER"}`

func readMockedView(t *testing.T, database, name, encoded string) dumpView {
	t.Helper()
	mock, _ := mockDumpOutput(t)
	mock.ExpectQuery("select relname,viewdef from mo_catalog.mo_tables where reldatabase = ? and relkind = 'v' and account_id = current_account_id() and relname in (?)").
		WithArgs(database, name).
		WillReturnRows(sqlmock.NewRows([]string{"relname", "viewdef"}).AddRow(name, encoded)).RowsWillBeClosed()
	view, err := getDumpView(context.Background(), database, name, false)
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
	return view
}

func TestReleasedRadixViewIsRefused(t *testing.T) {
	view := readMockedView(t, "glm36legacy", "v", releasedRadixViewDef)
	require.False(t, view.definition.RadixMagnitude)
	_, err := orderDumpViews(context.Background(), []dumpView{view}, viewSQLMode{lowerCaseTableNames: 1})
	require.ErrorContains(t, err, "view glm36legacy.v has no radix_magnitude marker and may cast a HEX/BIT literal to DECIMAL (cast(0x41 as decimal(4, 4))): it keeps the released value")

	// The same view authored by a current server carries the marker and
	// replays as it is.
	var stamped map[string]any
	require.NoError(t, json.Unmarshal([]byte(releasedRadixViewDef), &stamped))
	stamped["radix_magnitude"] = true
	encoded, err := json.Marshal(stamped)
	require.NoError(t, err)
	view = readMockedView(t, "glm36legacy", "v", string(encoded))
	require.True(t, view.definition.RadixMagnitude)
	ordered, err := orderDumpViews(context.Background(), []dumpView{view}, viewSQLMode{lowerCaseTableNames: 1})
	require.NoError(t, err)
	require.Len(t, ordered, 1)
}

func TestRadixDecimalCasts(t *testing.T) {
	for _, tt := range []struct {
		query string
		cast  string
	}{
		{"SELECT CAST(X'41' AS DECIMAL(6,4)) AS c", "cast(0x41 as decimal(6, 4))"},
		{"SELECT CAST(b'1000001' AS DECIMAL(10,2)) AS c", "cast(0b1000001 as decimal(10, 2))"},
		{"SELECT CAST(0b1 AS NUMERIC(3,1)) AS c", "cast(0b1 as numeric(3, 1))"},
		{"SELECT CAST(((X'41')) AS DECIMAL(6,4)) AS c", "cast(((0x41)) as decimal(6, 4))"},
		{"SELECT CONVERT(X'41', DECIMAL(6,4)) AS c", "cast(0x41 as decimal(6, 4))"},
		{"SELECT X'41'::DECIMAL(6,4) AS c", "cast(0x41 as decimal(6, 4))"},
		{"SELECT id FROM t WHERE id > CAST(X'41' AS DECIMAL(6,4))", "cast(0x41 as decimal(6, 4))"},
		{"SELECT id FROM t WHERE id IN (SELECT CAST(X'41' AS DECIMAL(6,4)))", "cast(0x41 as decimal(6, 4))"},
		{"WITH c AS (SELECT CAST(X'41' AS DECIMAL(6,4)) AS x) SELECT x FROM c", "cast(0x41 as decimal(6, 4))"},
		{"SELECT 1 AS x UNION ALL SELECT CAST(X'41' AS DECIMAL(6,4))", "cast(0x41 as decimal(6, 4))"},
		{"SELECT id FROM t ORDER BY CAST(X'41' AS DECIMAL(6,4))", "cast(0x41 as decimal(6, 4))"},
		{"SELECT CAST(CAST(X'41' AS DECIMAL(6,4)) AS CHAR) AS c", "cast(0x41 as decimal(6, 4))"},
		{"SELECT SAMPLE(CAST(X'41' AS DECIMAL(6,4)), 100 PERCENT) AS c FROM t", "cast(0x41 as decimal(6, 4))"},
		// ORDER BY expands a select alias inside its own expressions.
		{"SELECT id, X'41' AS h FROM t ORDER BY IF(CAST(h AS DECIMAL(6,4)) > 1, id, -id) LIMIT 1", "cast(h as decimal(6, 4))"},
		{"SELECT id, (b'1000001') AS H FROM t ORDER BY CAST((h) AS DECIMAL(6,4))", "cast((h) as decimal(6, 4))"},
		// A HEX/BIT literal anywhere with a DECIMAL cast anywhere counts.
		{"SELECT CAST(id AS DECIMAL(6,4)) AS a, CAST(X'41' AS DECIMAL(6,4)) AS b FROM t", "cast(0x41 as decimal(6, 4))"},
		{"SELECT CAST(X'41' + 0 AS DECIMAL(6,4)) AS c", "cast(0x41 + 0 as decimal(6, 4))"},
		{"SELECT id, X'41' AS h FROM t ORDER BY CAST(t.h AS DECIMAL(6,4))", "cast(t.h as decimal(6, 4))"},
		{"SELECT CAST(h AS DECIMAL(6,4)) AS c FROM (SELECT X'41' AS h) AS d", "cast(h as decimal(6, 4))"},
		// Values both generations agree on are refused too: grouping can
		// rebind the operand (GROUP BY X'31' reads 1 on 3164bef512, 49 now).
		{"SELECT CAST(X'31' AS DECIMAL(2,0)) AS c, COUNT(*) AS n FROM t GROUP BY X'31'", "cast(0x31 as decimal(2))"},
		{"SELECT CAST(0x41 AS DECIMAL) AS c", "cast(0x41 as decimal(10))"},
		{"SELECT CAST(X'00' AS DECIMAL(4,4)) AS c", "cast(0x00 as decimal(4, 4))"},
		{"SELECT id, SAMPLE(X'31', 100 PERCENT) AS h FROM t GROUP BY id ORDER BY IF(CAST(h AS DECIMAL(6,2)) > 10, id, -id) LIMIT 1", "cast(h as decimal(6, 2))"},
		// The planner names projections itself for WITH ROLLUP and windows.
		{"SELECT X'41' AS h, COUNT(*) AS n, ROW_NUMBER() OVER () AS rn FROM t GROUP BY IF(CAST(__mo_rollup_window_col_0 AS DECIMAL(6,4)) > 1, id, 0) WITH ROLLUP", "cast(__mo_rollup_window_col_0 as decimal(6, 4))"},
		// HAVING matches aliases with strings.EqualFold.
		{"SELECT id, X'41' AS `İ` FROM t ORDER BY IF(CAST(i AS DECIMAL(6,4)) > 1, id, -id) LIMIT 1", "cast(i as decimal(6, 4))"},
		{"SELECT X'41' AS `σ`, COUNT(*) AS n FROM t HAVING CAST(`ς` AS DECIMAL(6,4)) > 1", "cast(ς as decimal(6, 4))"},
		{"SELECT X'41' AS Kelvin, COUNT(*) AS n FROM t HAVING CAST(\u212aelvin AS DECIMAL(6,4)) > 1", "cast(\u212aelvin as decimal(6, 4))"},
		// The released binding skips the precision check.
		{"SELECT CAST(X'41' AS DECIMAL(1,0)) AS c", "cast(0x41 as decimal(1))"},
		{"SELECT CAST(X'41' AS DECIMAL(50,4)) AS c", "cast(0x41 as decimal(50, 4))"},
		{"SELECT CAST(0xffffffffffffffffffffffffffffffff AS DECIMAL(50,0)) AS c", "cast(0xffffffffffffffffffffffffffffffff as decimal(50))"},
		{"SELECT CAST(X'' AS DECIMAL(6,4)) AS c", "cast(0x as decimal(6, 4))"},
		{"SELECT CAST(b'' AS DECIMAL(6,0)) AS c", "cast(0b as decimal(6))"},
		// Other casts and operands keep their binding on every server.
		{"SELECT CAST(X'41' AS SIGNED) AS c", ""},
		{"SELECT CAST(X'41' AS CHAR) AS c", ""},
		{"SELECT CAST('65' AS DECIMAL(6,4)) AS c", ""},
		{"SELECT CAST(65 AS DECIMAL(6,4)) AS c", ""},
		{"SELECT CAST(id AS DECIMAL(6,4)) AS c FROM t", ""},
		{"SELECT X'41' AS c", ""},
		{"SELECT X'41' AS h, CAST(id AS SIGNED) AS c FROM t", ""},
		{"SELECT CAST(id AS DECIMAL(6,4)) AS c, 'A' AS h FROM t", ""},
		{"SELECT id, 'A' AS h FROM t ORDER BY CAST(h AS DECIMAL(6,4))", ""},
		{"SELECT id, 'A' AS h FROM t ORDER BY CAST(__mo_x AS DECIMAL(6,4))", ""},
		{"SELECT id, SAMPLE(id, 'A', 100 PERCENT) AS h FROM t ORDER BY CAST(h AS DECIMAL(6,4))", ""},
	} {
		t.Run(tt.query, func(t *testing.T) {
			analysis, err := analyzeView(context.Background(), "db", "CREATE VIEW v AS "+tt.query, viewSQLMode{lowerCaseTableNames: 1})
			require.NoError(t, err)
			require.Equal(t, tt.cast, analysis.radixCast)

			encoded, err := json.Marshal(map[string]any{"Stmt": "CREATE VIEW v AS " + tt.query, "DefaultDatabase": "db"})
			require.NoError(t, err)
			view := readMockedView(t, "db", "v", string(encoded))
			_, err = orderDumpViews(context.Background(), []dumpView{view}, viewSQLMode{lowerCaseTableNames: 1})
			if tt.cast == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "no radix_magnitude marker")
				require.True(t, strings.Contains(err.Error(), tt.cast))
			}
		})
	}
}
