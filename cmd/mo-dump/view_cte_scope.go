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

	"github.com/matrixorigin/matrixone/pkg/sql/parsers/tree"
)

// MatrixOne binds CTE names in a view by one of two sets of rules. A view
// saved with cte_scope_protocol uses the current rules; a view saved before
// the marker existed keeps the old rules, but CREATE VIEW at restore always
// applies the current ones.
type cteScopeGeneration int

const (
	// The zero value, for a view without a persisted definition: analyzed
	// by the old rules only.
	_ cteScopeGeneration = iota
	// A persisted definition without the marker.
	cteScopeUnmarked
	// A persisted definition with the current marker.
	cteScopeCurrent
)

// The cte_scope_protocol value of the current rules.
const currentCTEScopeProtocol int64 = 1

// viewCTEOwner is one CTE whose body encloses a scope (cteOwnerNode).
type viewCTEOwner struct {
	cte  *viewCTE
	next *viewCTEOwner
}

// pending reports whether cte is a later declaration of the WITH of a CTE
// whose body is being bound: such a name is not in scope yet.
func (o *viewCTEOwner) pending(name string, cte *viewCTE) bool {
	for ; o != nil; o = o.next {
		if o.cte.block[name] == cte && cte.ordinal > o.cte.ordinal {
			return true
		}
	}
	return false
}

// mergeViewCTEs returns the declarations visible after a WITH by the current
// rules (preprocessCte): the enclosing ones stay visible, the new ones
// shadow them, and each new one remembers the definition it displaced.
func mergeViewCTEs(scope *viewCTEScope, declared []*viewCTE) map[string]*viewCTE {
	merged := make(map[string]*viewCTE, len(scope.bindings)+len(declared))
	for name, binding := range scope.bindings {
		merged[name] = binding
	}
	for _, binding := range declared {
		if outer := scope.bindings[binding.name]; outer != nil && outer.with != binding.with {
			// bindSelect gives each parenthesized query a frame of its own;
			// bindRecursiveCte declares every WITH of the body in one.
			binding.shadowed, binding.overwrote = outer, !scope.oneFrame
		} else {
			for parent := scope.parent; parent != nil; parent = parent.parent {
				if outer := parent.bindings[binding.name]; outer != nil && outer.with != binding.with {
					binding.shadowed = outer
					break
				}
			}
		}
		merged[binding.name] = binding
	}
	return merged
}

// find resolves an unqualified relation name to a CTE by the current rules
// (BindContext.findCTE), or returns nil for a catalog relation. A name that a
// later declaration of the same WITH masks resolves to the definition that
// declaration displaced, instead of falling through to the catalog.
func (s *viewCTEScope) find(name string) *viewCTE {
	if s == nil {
		return nil
	}
	if s.active.masked(name) {
		current := s.active
		for frame := s; frame != nil; frame = frame.parent {
			if frame != s && frame.active.masked(name) && frame.active != current {
				// Another CTE's pending declaration bounds the lookup.
				if binding := frame.bindings[name]; binding != nil && binding != current && binding.with == current.with {
					if outer := s.displaced(name, binding); outer != nil {
						return outer
					}
				}
				return nil
			}
			if binding := frame.bindings[name]; binding != nil {
				if binding != current && binding.with == current.with {
					if outer := s.displaced(name, binding); outer != nil {
						return outer
					}
				} else if !binding.declaredInside(current) && s.visible(name, binding) {
					return binding
				}
			}
		}
		return nil
	}
	// A nonrecursive CTE is not in scope in its own body: the lookup goes on
	// outward, and a mask on the way ends it at the catalog.
	if binding := s.bindings[name]; binding != nil && (binding.recursive || !s.inBinding(binding)) {
		if s.owners.pending(name, binding) {
			return s.displaced(name, binding)
		}
		return binding
	}
	for parent := s.parent; parent != nil; parent = parent.parent {
		if parent.active.masked(name) {
			if binding := parent.bindings[name]; binding != nil && s.owners.pending(name, binding) {
				return s.displaced(name, binding)
			}
			return nil
		}
		if binding := parent.bindings[name]; binding != nil {
			if binding.recursive || !s.inBinding(binding) {
				if s.owners.pending(name, binding) {
					return s.displaced(name, binding)
				}
				return binding
			}
			if outer := s.overwritten(name, binding); outer != nil {
				return outer
			}
		}
	}
	return nil
}

// overwritten returns the definition that a CTE being bound replaced in its
// declaration frame, if it is in scope. A chain of parenthesized queries
// declares every WITH into one frame here, while the server gives each its
// own: the walk outward reaches the replaced definition right after the
// declaration frame, once its mask has been checked. A definition displaced
// in an outer frame is not taken: the walk itself reaches it, unless a mask
// ends the walk first.
func (s *viewCTEScope) overwritten(name string, binding *viewCTE) *viewCTE {
	for binding.overwrote {
		binding = binding.shadowed
		if s.visible(name, binding) {
			return binding
		}
	}
	return nil
}

// displaced follows the definitions a pending declaration displaced and
// returns the first one in scope here (displacedVisibleCandidate).
func (s *viewCTEScope) displaced(name string, binding *viewCTE) *viewCTE {
	for binding != nil {
		outer := binding.shadowed
		if outer == nil || outer == binding {
			return nil
		}
		if s.visible(name, outer) {
			return outer
		}
		binding = outer
	}
	return nil
}

// visible reports whether a displaced definition may serve the lookup: it is
// not being bound (unless recursive) and is not itself still pending.
func (s *viewCTEScope) visible(name string, binding *viewCTE) bool {
	return (binding.recursive || !s.inBinding(binding)) && !s.owners.pending(name, binding)
}

// inBinding reports whether the CTE's own body encloses this scope.
func (s *viewCTEScope) inBinding(binding *viewCTE) bool {
	for scope := s; scope != nil; scope = scope.parent {
		if scope.active == binding {
			return true
		}
	}
	return false
}

// declaredInside reports whether the CTE was declared inside owner's body.
func (c *viewCTE) declaredInside(owner *viewCTE) bool {
	if c.scope == nil {
		return false
	}
	for node := c.scope.owners; node != nil; node = node.next {
		if node.cte == owner {
			return true
		}
	}
	return false
}

// viewBindings records, in walk order, how each unqualified relation name
// was bound: to a CTE declaration, or to nil for a catalog relation.
type viewBindings struct {
	names []*tree.TableName
	ctes  map[*tree.TableName]*tree.CTE
}

func (b *viewBindings) add(name *tree.TableName, binding *viewCTE) {
	if b == nil {
		return
	}
	if _, seen := b.ctes[name]; !seen {
		b.names = append(b.names, name)
	}
	if binding == nil {
		b.ctes[name] = nil
	} else {
		b.ctes[name] = binding.ast
	}
}

func hasQueryClauses(query *tree.Select) bool {
	return query.With != nil || len(query.OrderBy) > 0 || query.Limit != nil || query.TimeWindow != nil || query.RankOption != nil
}

// noteLayerClauses records a parenthesized query whose clauses the two rules
// apply differently. The old rules flatten the ORDER BY and LIMIT of every
// layer into one query block, which sorts and then limits, reject a second
// ORDER BY or LIMIT, and ignore an inner TIME WINDOW; the current rules may
// apply each layer of a WITH query in turn and use the inner TIME WINDOW.
// One sort in the layer of the limit or inside it gives the same rows either
// way, and so does a sort outside it that the current rules move there.
func (c *viewReferenceCollector) noteLayerClauses(layers []*tree.Select) {
	hasWith, orders, limits, orderAt, limitAt := false, 0, 0, 0, 0
	for i, layer := range layers {
		hasWith = hasWith || layer.With != nil
		if len(layer.OrderBy) > 0 {
			orders, orderAt = orders+1, i
		}
		if layer.Limit != nil {
			limits, limitAt = limits+1, i
		}
		if i > 0 && layer.TimeWindow != nil {
			c.change("the old rules ignore the TIME WINDOW of a parenthesized query")
		}
	}
	// layers run from the outermost inward: a sort outside the limit
	// would sort the limited rows.
	if hasWith && (orders > 1 || limits > 1 || (orders == 1 && limits == 1 && orderAt < limitAt && !sortJoinsLimit(layers, orderAt, limitAt))) {
		c.change("the old rules merge the ORDER BY and LIMIT clauses of a parenthesized WITH query into one")
	}
}

// sortJoinsLimit reports whether the current rules apply a sort that stands
// outside the limit of the innermost query in that query, before its limit,
// as the old rules do (ownLimitCompose in ordinaryPaginationWrap). They put a
// page between the two when another WITH comes in between, and when the sort
// stands outside an empty layer around the first WITH that is not on the
// innermost query, and when the innermost query carries a clause the
// composition would drop (adoptAuthoredPageClauses): a rank option, a window,
// a lock or an export. The same clause on a wrapper, up to the second WITH,
// keeps the whole chain on the ordinary binder, which sorts and then limits
// (bindSelect, ordinaryPaginationWrap). A sort with a subquery also keeps its
// own page when the subquery names one of the query's CTEs; every such sort is
// taken to do so.
func sortJoinsLimit(layers []*tree.Select, orderAt, limitAt int) bool {
	last := len(layers) - 1
	first := slices.IndexFunc(layers, func(layer *tree.Select) bool { return layer.With != nil })
	for i, layer := range layers[:last] {
		if keepsOwnClauses(layer) {
			return true
		}
		if i > first && layer.With != nil {
			break
		}
	}
	if limitAt != last || (orderAt < first-1 && first != last) || keepsOwnClauses(layers[last]) {
		return false
	}
	for i := first + 1; i < last; i++ {
		if layers[i].With != nil {
			return false
		}
	}
	return !holdsSubquery(reflect.ValueOf(layers[orderAt].OrderBy))
}

// keepsOwnClauses reports whether a query has a clause that the current rules
// never move into or out of a page.
func keepsOwnClauses(layer *tree.Select) bool {
	return layer.RankOption != nil || layer.TimeWindow != nil || layer.SelectLockInfo != nil ||
		layer.Ep != nil || layer.IntoVars != nil || layer.DeprecatedInto || layer.IsPerform
}

// holdsSubquery reports whether a parsed node has a subquery in it.
func holdsSubquery(value reflect.Value) bool {
	switch value.Kind() {
	case reflect.Interface, reflect.Pointer:
		if value.IsNil() {
			return false
		}
		if value.CanInterface() {
			if _, ok := value.Interface().(*tree.Subquery); ok {
				return true
			}
		}
		return holdsSubquery(value.Elem())
	case reflect.Struct:
		for i := 0; i < value.NumField(); i++ {
			if value.Type().Field(i).IsExported() && holdsSubquery(value.Field(i)) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			if holdsSubquery(value.Index(i)) {
				return true
			}
		}
	}
	return false
}

// pagedLayers reports whether the current rules compose a chain of
// parenthesized queries into pages, as bindSelect and ordinaryPaginationWrap
// do. bindSelect looks through the wrappers around the first WITH that hold
// nothing but ORDER BY and LIMIT. From that WITH inward each layer up to the
// next WITH or the innermost query is a page, and so is each wrapper. The
// chain is composed when two of them sort or limit, when the next WITH stops
// the descent and one does, or when one does and so does the innermost query.
// moved marks a first layer whose WITH and clauses are bound outside the
// chain.
func pagedLayers(layers []*tree.Select, moved bool) bool {
	last := len(layers) - 1
	first := -1
	for i, layer := range layers {
		if layer.With != nil && (!moved || i > 0) {
			first = i
			break
		}
		if i == last || layer.TimeWindow != nil || layer.RankOption != nil || layer.RewriteOption != nil ||
			layer.SelectLockInfo != nil || layer.Ep != nil || layer.IntoVars != nil || layer.DeprecatedInto || layer.IsPerform {
			return false
		}
	}
	pages, sorted := 0, false
	for i, layer := range layers[:first] {
		if !moved || i > 0 {
			pages, sorted = countPage(layer, pages, sorted)
		}
	}
	return composedFrom(layers, first, pages, sorted)
}

func pagedLayer(layer *tree.Select) bool { return len(layer.OrderBy) > 0 || layer.Limit != nil }

// countPage counts a layer with an ORDER BY or a LIMIT, and notes whether
// such an ORDER BY has a subquery.
func countPage(layer *tree.Select, pages int, sorted bool) (int, bool) {
	if !pagedLayer(layer) {
		return pages, sorted
	}
	return pages + 1, sorted || holdsSubquery(reflect.ValueOf(layer.OrderBy))
}

// composedFrom reports whether ordinaryPaginationWrap composes the layers
// from first inward, with pages more around them, sorted when one of those
// has an ORDER BY with a subquery.
func composedFrom(layers []*tree.Select, first, pages int, sorted bool) bool {
	last := len(layers) - 1
	for i := first; i < last; i++ {
		layer := layers[i]
		if layer.TimeWindow != nil || layer.RankOption != nil || layer.SelectLockInfo != nil || layer.Ep != nil || layer.IntoVars != nil {
			return false
		}
		pages, sorted = countPage(layer, pages, sorted)
		if layer.With != nil && i > first {
			return pages > 0
		}
	}
	// A single page around a query without clauses of its own binds as one
	// block, unless its ORDER BY has a subquery: since MatrixOne 81e4b33bb2
	// a subquery that names one of the chain's CTEs keeps the page, and
	// reads what the name means outside the chain. Taking every such page
	// as kept binds the names alike.
	return pages > 1 || (pages == 1 && (pagedLayer(layers[last]) || sorted))
}

func (c *viewReferenceCollector) change(reason string) {
	if c.changed == "" {
		c.changed = reason
	}
}

// checkCTEReplay rejects a view saved before the current CTE rules when
// recreating it would bind it differently: CREATE VIEW at restore applies
// the current rules, and no SQL statement keeps the old ones. old is the
// completed walk by the old rules, with its bindings recorded.
func checkCTEReplay(database string, query *tree.Select, old *viewReferenceCollector) error {
	current := viewReferenceCollector{
		defaultDatabase: database, refs: make(map[viewName]struct{}), current: true,
		bound: &viewBindings{ctes: make(map[*tree.TableName]*tree.CTE)},
	}
	if err := current.walk(reflect.ValueOf(query), nil); err != nil {
		return replayError(err.Error())
	}
	if change := cteBindingChange(old, &current); change != "" {
		return replayError(change)
	}
	return nil
}

// oldRulesChange describes how a server with the old CTE rules would bind a
// view saved by the current ones differently, or returns "" when it binds
// the view the same. current is the completed walk by the current rules,
// with its bindings recorded.
func oldRulesChange(database string, query *tree.Select, current *viewReferenceCollector) string {
	old := viewReferenceCollector{
		defaultDatabase: database, refs: make(map[viewName]struct{}),
		bound: &viewBindings{ctes: make(map[*tree.TableName]*tree.CTE)},
	}
	if err := old.walk(reflect.ValueOf(query), nil); err != nil {
		return err.Error()
	}
	return cteBindingChange(&old, current)
}

// cteBindingChange compares a walk by the old rules with one by the current
// rules and describes the first difference, or returns "".
func cteBindingChange(old, current *viewReferenceCollector) string {
	if old.changed != "" {
		return old.changed
	}
	for _, names := range [][]*tree.TableName{old.bound.names, current.bound.names} {
		for _, name := range names {
			was, wasBound := old.bound.ctes[name]
			now, nowBound := current.bound.ctes[name]
			if wasBound == nowBound && was == now {
				continue
			}
			if was != nil && now != nil {
				return fmt.Sprintf("%s reads another declaration of that CTE by the current rules", string(name.ObjectName))
			}
			return fmt.Sprintf("%s reads %s by the old rules and %s by the current ones",
				string(name.ObjectName), describeBinding(was, wasBound), describeBinding(now, nowBound))
		}
	}
	return ""
}

// currentRulesGuard fails while it is bound by a server with the old CTE
// rules. A script with a view that those rules would bind differently starts
// with it, before it drops anything. It is an ordinary statement: only a
// client that stops at the first error is kept from the rest. Under the old rules the later sibling CTE masks the outer
// one, so the name falls through to the catalog. It is read as of timestamp
// 1, when neither the restore database nor any table of a user existed, so
// the read fails even where a table of that name exists now. The current
// rules read the outer CTE, which ignores the timestamp; the statement then
// returns no rows.
const currentRulesGuard = "-- This dump holds views that bind their CTEs by MatrixOne's current scope rules. A server with the old rules would bind them differently.\n" +
	"-- On such a server the next statement fails, before anything is dropped: restore this dump on a server with the current rules.\n" +
	"-- The import must stop at the first error. A client that goes on after errors, such as mysql --force, replaces the objects in spite of it.\n" +
	"WITH modump_requires_current_cte_scope_rules AS (SELECT 1 AS x) SELECT x FROM (WITH a AS (SELECT x FROM modump_requires_current_cte_scope_rules {MO_TS = 1}), " +
	"modump_requires_current_cte_scope_rules AS (SELECT 2 AS x) SELECT x FROM a) w WHERE x = 0;\n"

// showCurrentRulesGuard writes the guard when a view of the dump needs it.
func showCurrentRulesGuard(ctx context.Context, out *dumpSink, views []dumpView, mode viewSQLMode) error {
	for _, view := range views {
		analysis, err := analyzeDumpView(ctx, view, mode)
		if err != nil {
			return err
		}
		if analysis.oldRulesChange != "" {
			out.printf("%s\n", currentRulesGuard)
			return nil
		}
	}
	return nil
}

func describeBinding(cte *tree.CTE, bound bool) string {
	switch {
	case !bound:
		return "nothing (its CTE is unused)"
	case cte == nil:
		return "a table or view"
	default:
		return "a CTE"
	}
}

func replayError(reason string) error {
	return fmt.Errorf("the view was saved before MatrixOne's current CTE scope rules, and recreating it at restore would change its results (%s); "+
		"recreate it with CREATE OR REPLACE VIEW, which applies the current rules, and dump again", reason)
}
