// Copyright 2023 Matrix Origin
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
	"strings"

	"github.com/matrixorigin/matrixone/pkg/sql/parsers/dialect/mysql"
	"github.com/matrixorigin/matrixone/pkg/sql/parsers/tree"
)

// insertColumns returns the shared SELECT and INSERT list, or "" for
// ordinary tables. SHOW CREATE emits GENERATED ALWAYS for both storage modes.
func insertColumns(create string) (string, error) {
	if !strings.Contains(create, "GENERATED ALWAYS") {
		return "", nil
	}
	stmt, err := mysql.ParseOne(context.Background(), create, 0)
	if err != nil {
		return "", fmt.Errorf("parse SHOW CREATE TABLE: %w", err)
	}
	defer stmt.Free()
	table, ok := stmt.(*tree.CreateTable)
	if !ok {
		return "", fmt.Errorf("expected CREATE TABLE, got %T", stmt)
	}
	var names []string
	generated := false
columns:
	for _, def := range table.Defs {
		col, ok := def.(*tree.ColumnTableDef)
		if !ok {
			continue
		}
		for _, attr := range col.Attributes {
			if _, ok := attr.(*tree.AttributeGeneratedAlways); ok {
				generated = true
				continue columns
			}
		}
		names = append(names, quoteIdentifier(col.Name.ColNameOrigin()))
	}
	if !generated {
		return "", nil
	}
	if len(names) == 0 {
		return "", fmt.Errorf("table has no writable columns")
	}
	return strings.Join(names, ", "), nil
}
