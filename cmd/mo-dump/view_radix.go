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
	"reflect"

	"github.com/matrixorigin/matrixone/pkg/defines"
	"github.com/matrixorigin/matrixone/pkg/sql/parsers/tree"
)

// radixDecimalCast returns a DECIMAL cast in a parsed statement that may
// bind a HEX or BIT literal, or nil. MatrixOne binds
// CAST(X'41' AS DECIMAL(6,4)) by the literal's magnitude (65.0000) only in a
// definition stamped radix_magnitude; an unstamped stored view keeps the
// released coefficient (0.0065). Every CREATE VIEW the server runs is
// stamped, so replaying an unstamped view with such a cast changes its value.
//
// The server's binder (base_binder.go, CastExpr) applies the rule to a
// CAST/CONVERT/:: to DECIMAL whose operand, inside any parentheses, is a HEX
// or BIT literal, also after the planner replaces a name with the literal it
// stands for: an ORDER BY or HAVING alias (matched with case folding), a
// one-column SAMPLE, or a projection the planner names itself
// (__mo_rollup_window_col_N). Rather than model each of these, a view counts
// when it has both a HEX/BIT literal and a DECIMAL cast anywhere. Even values
// both generations agree on are refused: grouping can rebind the operand
// (GROUP BY X'31' reads 1, not 49, on 3164bef512).
func radixDecimalCast(statement any) *tree.CastExpr {
	var direct, anyCast *tree.CastExpr
	literal := false
	walkSyntax(reflect.ValueOf(statement), func(node any) bool {
		switch node := node.(type) {
		case *tree.NumVal:
			literal = literal || node.ValType == tree.P_hexnum || node.ValType == tree.P_bit
		case *tree.CastExpr:
			target, ok := node.Type.(*tree.T)
			if !ok || defines.MysqlType(target.InternalType.Oid) != defines.MYSQL_TYPE_DECIMAL {
				return false
			}
			if anyCast == nil {
				anyCast = node
			}
			if radixLiteral(node.Expr) {
				direct = node
				return true
			}
		}
		return false
	})
	if direct != nil {
		return direct
	}
	if literal {
		return anyCast
	}
	return nil
}

// walkSyntax visits every exported AST node held by pointer or interface
// until visit returns true. The parser keeps SAMPLE's columns unexported; the
// binder reads them through GetColumns.
func walkSyntax(value reflect.Value, visit func(any) bool) bool {
	switch value.Kind() {
	case reflect.Interface, reflect.Pointer:
		if value.IsNil() {
			return false
		}
		if visit(value.Interface()) {
			return true
		}
		return walkSyntax(value.Elem(), visit)
	case reflect.Struct:
		if sample, ok := value.Interface().(tree.SampleExpr); ok {
			columns, _ := sample.GetColumns()
			return walkSyntax(reflect.ValueOf(columns), visit)
		}
		for i := 0; i < value.NumField(); i++ {
			if value.Type().Field(i).IsExported() && walkSyntax(value.Field(i), visit) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			if walkSyntax(value.Index(i), visit) {
				return true
			}
		}
	}
	return false
}

func unwrapParens(expr tree.Expr) tree.Expr {
	for {
		paren, ok := expr.(*tree.ParenExpr)
		if !ok {
			return expr
		}
		expr = paren.Expr
	}
}

func radixLiteral(expr tree.Expr) bool {
	literal, ok := unwrapParens(expr).(*tree.NumVal)
	return ok && (literal.ValType == tree.P_hexnum || literal.ValType == tree.P_bit)
}
