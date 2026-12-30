package treesitter

import (
	"strings"

	tree_sitter "github.com/tree-sitter/go-tree-sitter"
	tree_sitter_elixir "github.com/tree-sitter/tree-sitter-elixir/bindings/go"
)

// parseElixir creates a parser, parses src, and returns the root node plus a
// cleanup function that closes both tree and parser. Used by the standalone
// (non-cached) entry points. Returns (nil, nil) on failure.
func parseElixir(src []byte) (root *tree_sitter.Node, cleanup func()) {
	p := tree_sitter.NewParser()
	if err := p.SetLanguage(tree_sitter.NewLanguage(tree_sitter_elixir.Language())); err != nil {
		p.Close()
		return nil, nil
	}
	tree := p.Parse(src, nil)
	return tree.RootNode(), func() {
		tree.Close()
		p.Close()
	}
}

// VariableOccurrence is a position where a variable name appears.
type VariableOccurrence struct {
	Line     uint // 0-based
	StartCol uint // 0-based
	EndCol   uint // 0-based, exclusive
}

// FindVariableOccurrences parses src with tree-sitter and returns all
// occurrences of the variable at the given cursor position within the
// enclosing function scope. Returns nil if the cursor is not on a variable.
func FindVariableOccurrences(src []byte, line, col uint) []VariableOccurrence {
	root, cleanup := parseElixir(src)
	if root == nil {
		return nil
	}
	defer cleanup()
	return FindVariableOccurrencesWithTree(root, src, line, col)
}

// FindVariableOccurrencesWithTree is like FindVariableOccurrences but uses a
// pre-parsed tree root, avoiding redundant parsing when a cached tree exists.
func FindVariableOccurrencesWithTree(root *tree_sitter.Node, src []byte, line, col uint) []VariableOccurrence {
	resolved := resolveVariableScope(root, src, line, col)
	if resolved == nil {
		return nil
	}

	if resolved.moduleAttribute {
		var occurrences []VariableOccurrence
		collectModuleAttributeOccurrences(resolved.scope, src, resolved.varName, &occurrences)
		return occurrences
	}

	var occurrences []VariableOccurrence

	// When the scope is a stab_clause because the body rebinds the variable
	// (not the args), only collect the new binding — the head and the
	// rebind's right side name the outer variable, which belongs to a
	// different scope.
	if resolved.scope.Kind() == "stab_clause" && (!stabClauseIsPattern(resolved.scope, src) || !stabBindsVariable(resolved.scope, src, resolved.varName)) {
		collectStabInner(resolved.scope, src, resolved.varName, &occurrences)
		return occurrences
	}

	// with/for call scope: use cursor-aware collection to correctly handle
	// multi-clause patterns where different clauses bind/reference the variable.
	if resolved.scope.Kind() == "call" && callHasDoBlock(resolved.scope) && callArgumentPatternsBindVariable(resolved.scope, src, resolved.varName) {
		collectWithOccurrences(resolved.scope, resolved.cursorNode, src, resolved.varName, &occurrences)
		return occurrences
	}

	// A def-family call (scope.Kind() == "call" here, since with/for calls are
	// handled above) is the scope root, so skip the def-boundary check on it —
	// otherwise collection would bail immediately on the very scope it chose.
	skipRoot := resolved.scope.Kind() == "stab_clause" || resolved.scope.Kind() == "call"
	collectVariableOccurrences(resolved.scope, src, resolved.varName, &occurrences, skipRoot)
	return occurrences
}

// NameExistsInScopeOf checks whether newName already exists as a variable or
// module attribute in the same scope as the variable at (line, col). Uses the
// same scope-finding rules as FindVariableOccurrencesWithTree so collision
// detection matches the rename's reach.
//
// Bare identifiers that are zero-arity function calls (not bound as variables)
// are NOT considered collisions — in Elixir, a variable simply shadows them.
func NameExistsInScopeOf(root *tree_sitter.Node, src []byte, line, col uint, newName string) bool {
	resolved := resolveVariableScope(root, src, line, col)
	if resolved == nil {
		return false
	}

	if resolved.moduleAttribute {
		return moduleAttributeExists(resolved.scope, src, newName)
	}

	// Find the first non-call identifier matching newName in the scope.
	target := findFirstNonCallIdentifier(resolved.scope, src, newName)
	if target == nil {
		return false
	}

	// Check if that identifier is actually a variable (bound in its scope)
	// rather than a bare zero-arity function call. Reuses the full variable
	// resolution logic so the same scoping rules apply.
	pos := target.StartPosition()
	return len(FindVariableOccurrencesWithTree(root, src, uint(pos.Row), uint(pos.Column))) > 0
}

// findFirstNonCallIdentifier returns the first identifier node in the subtree
// matching name that is not a function name in a call expression. Nested
// function definitions (def/defp/etc.) are independent scopes, so they are not
// descended into — a same-named binding inside one is not a collision in the
// scope rooted at node. (The root itself may be such a def call when renaming a
// function-local; that is the chosen scope and is always searched.)
func findFirstNonCallIdentifier(node *tree_sitter.Node, src []byte, name string) *tree_sitter.Node {
	parent := node.Parent()
	return findFirstNonCallIdentifierInScope(node, parent, grandparentFor(parent), src, name, true)
}

func findFirstNonCallIdentifierInScope(node, parent, grandparent *tree_sitter.Node, src []byte, name string, isRoot bool) *tree_sitter.Node {
	if node == nil {
		return nil
	}
	if !isRoot && definesNestedScope(node, src) {
		return nil
	}
	if node.Kind() == "identifier" && node.Utf8Text(src) == name && isVariableIdentIn(node, parent, grandparent, src) {
		return node
	}
	for i := uint(0); i < uint(node.ChildCount()); i++ {
		if found := findFirstNonCallIdentifierInScope(node.Child(i), node, parent, src, name, false); found != nil {
			return found
		}
	}
	return nil
}

// resolvedScope holds the result of locating a variable's scope.
type resolvedScope struct {
	cursorNode      *tree_sitter.Node
	scope           *tree_sitter.Node
	varName         string
	moduleAttribute bool // true when the identifier is a module attribute (@foo)
}

// resolveVariableScope locates the cursor node at (line, col), validates it as
// a variable or module attribute, and returns the enclosing scope. Returns nil
// if the position is not on a renameable variable.
func resolveVariableScope(root *tree_sitter.Node, src []byte, line, col uint) *resolvedScope {
	cursorNode := nodeAtPosition(root, line, col)
	if (cursorNode == nil || cursorNode.Kind() != "identifier") && col > 0 {
		// A cursor right after a variable, such as before `)`, uses it.
		if prev := nodeAtPosition(root, line, col-1); prev != nil && prev.Kind() == "identifier" && uint(prev.EndPosition().Column) == col {
			cursorNode = prev
		}
	}
	if cursorNode == nil || cursorNode.Kind() != "identifier" {
		return nil
	}

	varName := cursorNode.Utf8Text(src)

	if isDefinitionKeyword(varName) {
		return nil
	}

	// Module attribute (@foo or @foo value): scope is the enclosing defmodule.
	if isModuleAttributeIdent(cursorNode, src) {
		scope := findEnclosingModule(cursorNode, src)
		if scope == nil {
			return nil
		}
		return &resolvedScope{cursorNode: cursorNode, scope: scope, varName: varName, moduleAttribute: true}
	}

	// Check it's actually a variable — not a function name in a call or def keyword
	if isFunctionNameInCall(cursorNode, src) {
		return nil
	}

	// Find the enclosing scope: a stab_clause that binds this variable, or
	// the enclosing def/defp/defmacro/test call.
	scope := findEnclosingScope(cursorNode, src, varName)
	if scope == nil {
		return nil
	}

	// A bare identifier could be a variable or a zero-arity function call.
	// Only treat it as a variable if the name is actually defined (bound)
	// earlier in the scope — e.g. as a function parameter or via assignment.
	// This ensures bare function calls fall through to function reference lookup.
	// Exception: if the cursor is on an assignment target (LHS of =), it is
	// unambiguously a variable binding regardless of other occurrences.
	if !isAssignmentTarget(cursorNode, src) && !variableDefinedInScope(scope, src, varName, line, col) {
		return nil
	}

	return &resolvedScope{cursorNode: cursorNode, scope: scope, varName: varName}
}

// moduleAttributeExists returns true if @name appears in the subtree.
func moduleAttributeExists(node *tree_sitter.Node, src []byte, name string) bool {
	if node == nil {
		return false
	}
	if node.Kind() == "identifier" && node.Utf8Text(src) == name && isModuleAttributeIdent(node, src) {
		return true
	}
	for i := uint(0); i < uint(node.ChildCount()); i++ {
		if moduleAttributeExists(node.Child(i), src, name) {
			return true
		}
	}
	return false
}

// nodeAtPosition finds the deepest (most specific) node at the given position.
func nodeAtPosition(node *tree_sitter.Node, line, col uint) *tree_sitter.Node {
	if node == nil {
		return nil
	}
	start := node.StartPosition()
	end := node.EndPosition()

	// Check if position is within this node
	if line < uint(start.Row) || line > uint(end.Row) {
		return nil
	}
	if line == uint(start.Row) && col < uint(start.Column) {
		return nil
	}
	if line == uint(end.Row) && col >= uint(end.Column) {
		return nil
	}

	// Try to find a more specific child
	for i := uint(0); i < uint(node.ChildCount()); i++ {
		child := node.Child(i)
		if found := nodeAtPosition(child, line, col); found != nil {
			return found
		}
	}

	return node
}

// isFunctionNameInCall returns true if the identifier names a function rather
// than a variable: the function name in a call expression (e.g., `foo` in
// `foo(args)`), a function name being defined (e.g., `foo` in
// `def foo(args) do`), the name after a dot (`user.name`, `Mod.name()`), or a
// local capture (`&foo/1`).
func isFunctionNameInCall(node *tree_sitter.Node, src []byte) bool {
	parent := node.Parent()
	return isFunctionNameIn(node, parent, grandparentFor(parent), src)
}

// grandparentFor returns parent's parent when the identifier rules need it.
// Parent() walks down from the root, so the traversals pass ancestors down
// instead of asking for them.
func grandparentFor(parent *tree_sitter.Node) *tree_sitter.Node {
	if parent == nil {
		return nil
	}
	switch parent.Kind() {
	case "arguments", "binary_operator", "call":
		return parent.Parent()
	}
	return nil
}

// isFunctionNameIn is isFunctionNameInCall with the identifier's parent and
// grandparent given.
func isFunctionNameIn(node, parent, grandparent *tree_sitter.Node, src []byte) bool {
	if parent == nil {
		return false
	}

	// A bare pipe target calls a function even when a variable has
	// the same name. Parenthesized targets add single-expression blocks.
	if parent.Kind() == "block" {
		for parent != nil && parent.Kind() == "block" && parent.NamedChildCount() == 1 {
			node, parent = parent, parent.Parent()
		}
		return isPipeTarget(node, parent, src)
	}
	switch parent.Kind() {
	case "call":
		// Direct function call: identifier is the first child of a `call`
		return parent.ChildCount() > 0 && parent.Child(0).StartByte() == node.StartByte()
	case "dot":
		// `user.name` or `Mod.name()`: only the left side can be a variable.
		return parent.ChildCount() > 0 && parent.Child(0).StartByte() != node.StartByte()
	case "arguments":
		// Function definition: identifier is the first argument of a def/defp/etc call.
		// e.g., `def list_users do` → call("def", arguments(identifier("list_users")), do_block)
		// or `def list_users(x) do` → call("def", arguments(call("list_users", ...)), do_block)
		// A later argument, such as the context in `test "x", ctx do`, is a variable.
		if grandparent != nil && grandparent.Kind() == "call" && grandparent.ChildCount() > 0 {
			defName := grandparent.Child(0)
			if defName.Kind() == "identifier" && functionKeywords[defName.Utf8Text(src)] {
				first := parent.NamedChild(0)
				return first != nil && first.StartByte() == node.StartByte()
			}
		}
	case "binary_operator":
		if isPipeTarget(node, parent, src) {
			return true
		}
		// Local capture: `&foo/1` is unary_operator(&, binary_operator(foo / 1)).
		if grandparent != nil && isUnaryOp(grandparent, src, '&') && parent.ChildCount() >= 3 &&
			parent.Child(0).StartByte() == node.StartByte() && parent.Child(1).Utf8Text(src) == "/" &&
			parent.Child(2).Kind() == "integer" {
			return true
		}
	}

	return false
}

func isPipeTarget(node, parent *tree_sitter.Node, src []byte) bool {
	if parent == nil || parent.Kind() != "binary_operator" {
		return false
	}
	right := parent.ChildByFieldName("right")
	if right == nil || right.StartByte() != node.StartByte() {
		return false
	}
	op := parent.ChildByFieldName("operator")
	return op != nil && op.Utf8Text(src) == "|>"
}

// isVariableIdentIn reports whether an identifier with the variable's name is
// that variable: not a function name and not a module attribute.
func isVariableIdentIn(node, parent, grandparent *tree_sitter.Node, src []byte) bool {
	return !isFunctionNameIn(node, parent, grandparent, src) && !isModuleAttributeIdentIn(node, parent, grandparent, src)
}

var defKeywords = map[string]bool{
	"def": true, "defp": true, "defmacro": true, "defmacrop": true,
	"defguard": true, "defguardp": true, "defdelegate": true,
	"defmodule": true, "defprotocol": true, "defimpl": true,
	"defstruct": true, "defexception": true,
	"describe": true, "test": true, "setup": true,
	"import": true, "alias": true, "use": true, "require": true,
}

// functionKeywords are the def-family keywords that define function scopes.
var functionKeywords = map[string]bool{
	"def": true, "defp": true, "defmacro": true, "defmacrop": true,
	"defguard": true, "defguardp": true,
	"test": true,
}

func isDefinitionKeyword(name string) bool {
	return defKeywords[name]
}

// moduleKeywords are the keywords that open a module body — an independent
// variable scope. Variables bound directly in a module body belong only to
// that module, not to sibling modules or the surrounding script.
var moduleKeywords = map[string]bool{
	"defmodule": true, "defprotocol": true, "defimpl": true,
}

// isFunctionDefinitionCall reports whether node is a def/defp/defmacro/etc.
// call — the boundary of an independent variable scope. Variables inside a
// function definition do not leak to (and cannot reference) an enclosing
// module/script scope, so traversals rooted at an outer scope must not descend
// into these.
func isFunctionDefinitionCall(node *tree_sitter.Node, src []byte) bool {
	if node.Kind() != "call" || node.ChildCount() == 0 {
		return false
	}
	first := node.Child(0)
	return first.Kind() == "identifier" && functionKeywords[first.Utf8Text(src)]
}

// isModuleDefinitionCall reports whether node is a defmodule/defprotocol/defimpl
// call, which opens a module-body scope.
func isModuleDefinitionCall(node *tree_sitter.Node, src []byte) bool {
	if node.Kind() != "call" || node.ChildCount() == 0 {
		return false
	}
	first := node.Child(0)
	return first.Kind() == "identifier" && moduleKeywords[first.Utf8Text(src)]
}

// definesNestedScope reports whether node is a call that introduces its own
// variable scope — a function or module definition. A traversal rooted at an
// outer scope (a module body, or the whole file) must not descend into these,
// or a rename/collision check would wrongly reach into an unrelated scope.
func definesNestedScope(node *tree_sitter.Node, src []byte) bool {
	return isFunctionDefinitionCall(node, src) || isModuleDefinitionCall(node, src)
}

// isAssignmentTarget returns true if node is on the left-hand side of a `=`
// binary operator, meaning it is unambiguously a variable binding.
func isAssignmentTarget(node *tree_sitter.Node, src []byte) bool {
	parent := node.Parent()
	if parent == nil || parent.Kind() != "binary_operator" || parent.ChildCount() < 3 {
		return false
	}
	if parent.Child(1).Utf8Text(src) != "=" {
		return false
	}
	left := parent.Child(0)
	return node.StartByte() >= left.StartByte() && node.EndByte() <= left.EndByte()
}

// variableDefinedInScope returns true if varName is bound (defined) in the
// scope — either as a function parameter or via assignment/pattern match —
// at a position other than the cursor. A bare identifier that only appears
// at the cursor position is ambiguous (could be a zero-arity function call)
// and should not be treated as a variable.
func variableDefinedInScope(scope *tree_sitter.Node, src []byte, varName string, cursorLine, cursorCol uint) bool {
	parent := scope.Parent()
	return identifierExistsElsewhere(scope, parent, grandparentFor(parent), src, varName, cursorLine, cursorCol, true)
}

// identifierExistsElsewhere returns true if an identifier matching name
// exists anywhere in the subtree at a position different from (line, col).
// It skips function names in calls and definition keywords. Nested function
// definitions are independent scopes and are not descended into (isRoot guards
// the chosen scope itself, which may be such a def call) — otherwise a bare
// top-level call sharing a name with a function-local would be misread as a
// variable.
func identifierExistsElsewhere(node, parent, grandparent *tree_sitter.Node, src []byte, name string, line, col uint, isRoot bool) bool {
	if node == nil {
		return false
	}
	if !isRoot && definesNestedScope(node, src) {
		return false
	}
	if node.Kind() == "identifier" && node.Utf8Text(src) == name && isVariableIdentIn(node, parent, grandparent, src) {
		pos := node.StartPosition()
		if uint(pos.Row) != line || uint(pos.Column) != col {
			return true
		}
	}
	for i := uint(0); i < uint(node.ChildCount()); i++ {
		if identifierExistsElsewhere(node.Child(i), node, parent, src, name, line, col, false) {
			return true
		}
	}
	return false
}

// findEnclosingScope walks up from node to find the nearest scope boundary
// for varName. A stab_clause (fn/case arm) that binds varName in its
// arguments is a scope boundary. A stab_clause whose body rebinds varName
// is also a scope boundary (the cursor is on an inner binding). A call with
// do_block (with/for/etc.) whose argument patterns rebind varName is a scope
// boundary ONLY when the cursor is inside the do_block — not when it's on the
// right side of a <- clause, which is evaluated in the outer scope.
// Otherwise, the enclosing def/defp/defmacro/test call is the scope.
func findEnclosingScope(node *tree_sitter.Node, src []byte, varName string) *tree_sitter.Node {
	current := node.Parent()
	for current != nil {
		if current.Kind() == "stab_clause" {
			if stabClauseIsPattern(current, src) && stabBindsVariable(current, src, varName) {
				return current
			}
			// Body rebinds the variable (e.g. `fn ^x -> x = nil end`): the
			// stab_clause is the scope boundary for the inner binding. A
			// cursor before the rebind, or on its right side, names the
			// outer variable.
			if cursorAfterStabRebind(current, node, src, varName) {
				return current
			}
		}
		if current.Kind() == "call" && current.ChildCount() > 0 {
			firstChild := current.Child(0)
			if firstChild.Kind() == "identifier" && functionKeywords[firstChild.Utf8Text(src)] {
				return current
			}
			// A module body (defmodule/defprotocol/defimpl) is its own scope:
			// module-level bindings belong to this module, not to sibling
			// modules or the surrounding script.
			if firstChild.Kind() == "identifier" && moduleKeywords[firstChild.Utf8Text(src)] {
				return current
			}
			// with/for/etc.: scope boundary unless cursor is on clause 0's rhs (outer scope).
			if callHasDoBlock(current) && callArgumentPatternsBindVariable(current, src, varName) {
				if cursorNeedsWithScope(current, node, src, varName) {
					return current
				}
			}
		}
		// Reached the file root without an inner scope: top-level script
		// bindings (e.g. config/runtime.exs) are scoped to the whole file.
		if current.Kind() == "source" {
			return current
		}
		current = current.Parent()
	}
	return nil
}

// nodeIsInsideDoBlock returns true if child is inside the do_block of
// callNode, outside its else_block: the `else` clauses of `with` do not see
// what the head binds.
func nodeIsInsideDoBlock(callNode, child *tree_sitter.Node) bool {
	for i := uint(0); i < uint(callNode.ChildCount()); i++ {
		block := callNode.Child(i)
		if block.Kind() != "do_block" || !nodeWithin(child, block) {
			continue
		}
		for j := uint(0); j < uint(block.ChildCount()); j++ {
			if elseBlock := block.Child(j); elseBlock.Kind() == "else_block" && nodeWithin(child, elseBlock) {
				return false
			}
		}
		return true
	}
	return false
}

// collectDoBlockBody collects the occurrences in a do_block, except in its
// else_block.
func collectDoBlockBody(doBlock *tree_sitter.Node, src []byte, varName string, out *[]VariableOccurrence) {
	for i := uint(0); i < uint(doBlock.ChildCount()); i++ {
		if child := doBlock.Child(i); child.Kind() != "else_block" {
			collectVariableOccurrences(child, src, varName, out, false)
		}
	}
}

// collectElseBlocks collects the occurrences in the else_block of a call's
// do_block, which reads the variables outside the call.
func collectElseBlocks(callNode *tree_sitter.Node, src []byte, varName string, out *[]VariableOccurrence) {
	for i := uint(0); i < uint(callNode.ChildCount()); i++ {
		block := callNode.Child(i)
		if block.Kind() != "do_block" {
			continue
		}
		for j := uint(0); j < uint(block.ChildCount()); j++ {
			if child := block.Child(j); child.Kind() == "else_block" {
				collectVariableOccurrences(child, src, varName, out, false)
			}
		}
	}
}

// cursorNeedsWithScope returns true if the cursor is in a position where the
// given with/for call should act as a scope boundary: inside the do_block,
// on a lvalue of <-/=, or on the rhs of clause N>0 (which references clause
// N-1's binding, not the outer scope).
func cursorNeedsWithScope(callNode, cursor *tree_sitter.Node, src []byte, varName string) bool {
	if nodeIsInsideDoBlock(callNode, cursor) {
		return true
	}
	clauses := extractWithClauses(callNode, src)
	bound := false
	for _, clause := range clauses {
		lhs := clause.pattern
		rhs := clause.expr
		binds := lhs != nil && subtreeContainsUnpinnedIdentifier(lhs, src, varName)
		if lhs != nil && nodeWithin(cursor, lhs) {
			// Cursor on a pattern that binds the name → with is the scope. A
			// pin in the pattern binds nothing, so it names whatever was bound
			// before it, exactly like the expression side below.
			if binds || bound {
				return true
			}
			return false
		}
		// Cursor on rhs of a clause where a previous lhs bound varName → with is the scope
		if bound && rhs.StartByte() <= cursor.StartByte() && cursor.EndByte() <= rhs.EndByte() {
			return true
		}
		if binds {
			bound = true
		}
	}
	return false
}

// collectVariableOccurrences recursively collects identifier nodes matching
// varName within the given subtree, skipping function names in calls.
// skipScopeCheck should be true when node is the scope root itself (so we
// don't immediately bail out of the scope we chose).
func collectVariableOccurrences(node *tree_sitter.Node, src []byte, varName string, out *[]VariableOccurrence, skipScopeCheck bool) {
	if node == nil {
		return
	}
	parent := node.Parent()
	collectVariableOccurrencesIn(node, parent, grandparentFor(parent), src, varName, out, skipScopeCheck)
}

// collectVariableOccurrencesIn is collectVariableOccurrences with the node's
// parent and grandparent given, so that the walk never calls Parent().
func collectVariableOccurrencesIn(node, parent, grandparent *tree_sitter.Node, src []byte, varName string, out *[]VariableOccurrence, skipScopeCheck bool) {
	if node.Kind() == "identifier" {
		if node.Utf8Text(src) == varName && !isDefinitionKeyword(varName) && isVariableIdentIn(node, parent, grandparent, src) {
			*out = append(*out, VariableOccurrence{
				Line:     uint(node.StartPosition().Row),
				StartCol: uint(node.StartPosition().Column),
				EndCol:   uint(node.EndPosition().Column),
			})
		}
	}

	if !skipScopeCheck {
		// Skip nested stab_clauses that rebind this variable — either via an
		// unpinned param binding OR a body-level assignment. In both cases the
		// stab_clause introduces a new scope for this variable.
		if node.Kind() == "stab_clause" {
			if stabIsPattern(parent, grandparent, src) && stabBindsVariable(node, src, varName) {
				// Unpinned param binding — skip entire clause.
				return
			}
			if stabBodyRebindsVariable(node, src, varName) {
				// Body rebind (e.g. `fn ^x -> x = nil end`): the head, the
				// statements before the rebind, and its right side still name
				// the outer variable.
				collectStabOuter(node, src, varName, out)
				return
			}
		}

		// Call nodes with do_block (with/for/etc.) that rebind this variable in
		// their argument patterns: the do_block and pattern sides use a new
		// binding, but the expression sides (right of =/←) still reference
		// the outer variable and must be traversed.
		if node.Kind() == "call" && callHasDoBlock(node) && callArgumentPatternsBindVariable(node, src, varName) {
			collectPatternExpressionOccurrences(node, src, varName, out)
			return
		}

		// Function and module definitions introduce their own variable scope.
		// When collecting from an outer scope — e.g. the whole file for a
		// top-level script binding, or a module body — do not descend into a
		// nested definition, or a rename would wrongly touch same-named bindings
		// that live in that separate scope.
		if definesNestedScope(node, src) {
			return
		}
	}

	for i := uint(0); i < uint(node.ChildCount()); i++ {
		collectVariableOccurrencesIn(node.Child(i), node, parent, src, varName, out, false)
	}
}

// stabHead returns the pattern (the arguments) of a stab_clause and its guard,
// if it has one. A guarded head is binary_operator(arguments, when, guard).
func stabHead(stabClause *tree_sitter.Node, src []byte) (pattern, guard *tree_sitter.Node) {
	for i := uint(0); i < uint(stabClause.ChildCount()); i++ {
		child := stabClause.Child(i)
		switch child.Kind() {
		case "arguments":
			return child, nil
		case "binary_operator":
			if child.ChildCount() >= 3 && child.Child(0).Kind() == "arguments" && child.Child(1).Utf8Text(src) == "when" {
				return child.Child(0), child.Child(2)
			}
		case "body", "->":
			return nil, nil
		}
	}
	return nil, nil
}

// stabBody returns the body of a stab_clause, or nil when it is empty.
func stabBody(stabClause *tree_sitter.Node) *tree_sitter.Node {
	for i := uint(0); i < uint(stabClause.ChildCount()); i++ {
		if child := stabClause.Child(i); child.Kind() == "body" {
			return child
		}
	}
	return nil
}

// stabIsPattern reports whether the head of a stab_clause with the given
// parent and grandparent is a pattern. The clauses of `cond` and the `after`
// clause of `receive` take expressions, which bind nothing.
func stabIsPattern(parent, grandparent *tree_sitter.Node, src []byte) bool {
	if parent == nil {
		return true
	}
	switch parent.Kind() {
	case "after_block":
		return false
	case "do_block":
		if grandparent != nil && grandparent.Kind() == "call" && grandparent.ChildCount() > 0 {
			first := grandparent.Child(0)
			return first.Kind() != "identifier" || first.Utf8Text(src) != "cond"
		}
	}
	return true
}

// stabClauseIsPattern is stabIsPattern for a clause whose ancestors are not
// at hand.
func stabClauseIsPattern(stabClause *tree_sitter.Node, src []byte) bool {
	parent := stabClause.Parent()
	var grandparent *tree_sitter.Node
	if parent != nil && parent.Kind() == "do_block" {
		grandparent = parent.Parent()
	}
	return stabIsPattern(parent, grandparent, src)
}

// stabRebind finds the first statement of a stab_clause body that assigns
// varName, at index idx of body's children (-1 when there is none). assign is
// that statement when it is a plain `x = ...` match, whose right side still
// reads the outer variable; it is nil when the assignment is nested deeper.
func stabRebind(stabClause *tree_sitter.Node, src []byte, varName string) (body *tree_sitter.Node, idx int, assign *tree_sitter.Node) {
	body = stabBody(stabClause)
	if body == nil {
		return nil, -1, nil
	}
	for i := uint(0); i < uint(body.ChildCount()); i++ {
		stmt := body.Child(i)
		if !subtreeContainsAssignmentOf(stmt, src, varName) {
			continue
		}
		if stmt.Kind() == "binary_operator" && stmt.ChildCount() >= 3 && stmt.Child(1).Utf8Text(src) == "=" &&
			subtreeContainsUnpinnedIdentifier(stmt.Child(0), src, varName) {
			return body, int(i), stmt
		}
		return body, int(i), nil
	}
	return body, -1, nil
}

// stabBodyRebindsVariable returns true if the body of the stab_clause contains
// an assignment (=) whose left-hand side unpinnedly binds varName.
func stabBodyRebindsVariable(stabClause *tree_sitter.Node, src []byte, varName string) bool {
	_, idx, _ := stabRebind(stabClause, src, varName)
	return idx >= 0
}

// cursorAfterStabRebind reports whether cursor names the binding that a body
// rebind creates: on the rebind's left side or after the rebind.
func cursorAfterStabRebind(stabClause, cursor *tree_sitter.Node, src []byte, varName string) bool {
	body, idx, assign := stabRebind(stabClause, src, varName)
	if idx < 0 {
		return false
	}
	if assign != nil {
		lhs := assign.Child(0)
		return nodeWithin(cursor, lhs) || cursor.StartByte() >= assign.EndByte()
	}
	return cursor.StartByte() >= body.Child(uint(idx)).StartByte()
}

// collectStabOuter collects the occurrences of the outer variable in a
// stab_clause whose body rebinds it: the head (pins, a guard, or the
// expression of a `cond` clause), the statements before the rebind, and the
// rebind's right side.
func collectStabOuter(stabClause *tree_sitter.Node, src []byte, varName string, out *[]VariableOccurrence) {
	for i := uint(0); i < uint(stabClause.ChildCount()); i++ {
		child := stabClause.Child(i)
		if child.Kind() != "body" && child.IsNamed() {
			collectVariableOccurrences(child, src, varName, out, false)
		}
	}
	body, idx, assign := stabRebind(stabClause, src, varName)
	if idx < 0 {
		return
	}
	for i := 0; i < idx; i++ {
		collectVariableOccurrences(body.Child(uint(i)), src, varName, out, false)
	}
	if assign != nil {
		collectVariableOccurrences(assign.Child(2), src, varName, out, false)
	}
}

// collectStabInner collects the occurrences of the binding that a body
// rebind creates: the rebind's left side and everything after it.
func collectStabInner(stabClause *tree_sitter.Node, src []byte, varName string, out *[]VariableOccurrence) {
	body, idx, assign := stabRebind(stabClause, src, varName)
	if idx < 0 {
		return
	}
	from := idx
	if assign != nil {
		collectVariableOccurrences(assign.Child(0), src, varName, out, false)
		from = idx + 1
	}
	for i := from; i < int(body.ChildCount()); i++ {
		collectVariableOccurrences(body.Child(uint(i)), src, varName, out, false)
	}
}

// nodeWithin reports whether node lies inside outer.
func nodeWithin(node, outer *tree_sitter.Node) bool {
	return outer.StartByte() <= node.StartByte() && node.EndByte() <= outer.EndByte()
}

// subtreeContainsAssignmentOf returns true if the subtree has a binary "="
// whose lvalue unpinnedly binds varName.
func subtreeContainsAssignmentOf(node *tree_sitter.Node, src []byte, varName string) bool {
	if node == nil {
		return false
	}
	if node.Kind() == "binary_operator" && node.ChildCount() >= 3 {
		if node.Child(1).Utf8Text(src) == "=" {
			if subtreeContainsUnpinnedIdentifier(node.Child(0), src, varName) {
				return true
			}
		}
	}
	for i := uint(0); i < uint(node.ChildCount()); i++ {
		if subtreeContainsAssignmentOf(node.Child(i), src, varName) {
			return true
		}
	}
	return false
}

// isModuleAttributeIdent returns true if the identifier is the name part of a
// module attribute expression. Tree-sitter represents these as:
//
//	@foo       → unary_operator("@") → identifier("foo")
//	@foo value → unary_operator("@") → call → identifier("foo") …
func isModuleAttributeIdent(node *tree_sitter.Node, src []byte) bool {
	parent := node.Parent()
	return isModuleAttributeIdentIn(node, parent, grandparentFor(parent), src)
}

// isModuleAttributeIdentIn is isModuleAttributeIdent with the identifier's
// parent and grandparent given.
func isModuleAttributeIdentIn(node, parent, grandparent *tree_sitter.Node, src []byte) bool {
	if parent == nil {
		return false
	}
	if isAtUnaryOp(parent, src) {
		return true
	}
	// @attr value: identifier is the first child of a call whose parent is @
	if parent.Kind() == "call" && grandparent != nil && isAtUnaryOp(grandparent, src) {
		if parent.ChildCount() > 0 && parent.Child(0).StartByte() == node.StartByte() {
			return true
		}
	}
	return false
}

// isAtUnaryOp returns true if node is a unary_operator with the @ operator.
func isAtUnaryOp(node *tree_sitter.Node, src []byte) bool {
	return isUnaryOp(node, src, '@')
}

// isUnaryOp returns true if node is a unary_operator with the operator op.
func isUnaryOp(node *tree_sitter.Node, src []byte, op byte) bool {
	if node.Kind() != "unary_operator" {
		return false
	}
	for i := uint(0); i < uint(node.ChildCount()); i++ {
		child := node.Child(i)
		if !child.IsNamed() && child.EndByte() > child.StartByte() && src[child.StartByte()] == op {
			return true
		}
	}
	return false
}

// findEnclosingModule walks up from node to find the nearest defmodule call.
func findEnclosingModule(node *tree_sitter.Node, src []byte) *tree_sitter.Node {
	current := node.Parent()
	for current != nil {
		if current.Kind() == "call" && current.ChildCount() > 0 {
			first := current.Child(0)
			if first.Kind() == "identifier" && first.Utf8Text(src) == "defmodule" {
				return current
			}
		}
		current = current.Parent()
	}
	return nil
}

// collectModuleAttributeOccurrences collects all @attrName occurrences within
// the subtree — that is, identifier nodes named attrName that are part of a
// module attribute expression (@attrName or @attrName value).
func collectModuleAttributeOccurrences(node *tree_sitter.Node, src []byte, attrName string, out *[]VariableOccurrence) {
	if node == nil {
		return
	}
	if node.Kind() == "identifier" && node.Utf8Text(src) == attrName && isModuleAttributeIdent(node, src) {
		*out = append(*out, VariableOccurrence{
			Line:     uint(node.StartPosition().Row),
			StartCol: uint(node.StartPosition().Column),
			EndCol:   uint(node.EndPosition().Column),
		})
	}
	for i := uint(0); i < uint(node.ChildCount()); i++ {
		collectModuleAttributeOccurrences(node.Child(i), src, attrName, out)
	}
}

// FindTokenOccurrences parses src with tree-sitter and returns positions of
// all identifier or alias nodes whose text matches token. Unlike a plain
// string search, this naturally skips strings, comments, atoms, and other
// non-code contexts.
func FindTokenOccurrences(src []byte, token string) []VariableOccurrence {
	root, cleanup := parseElixir(src)
	if root == nil {
		return nil
	}
	defer cleanup()
	return FindTokenOccurrencesWithTree(root, src, token)
}

// FindTokenOccurrencesWithTree is like FindTokenOccurrences but uses a
// pre-parsed tree root.
func FindTokenOccurrencesWithTree(root *tree_sitter.Node, src []byte, token string) []VariableOccurrence {
	var occurrences []VariableOccurrence
	collectTokenOccurrences(root, src, token, &occurrences)
	return occurrences
}

func collectTokenOccurrences(node *tree_sitter.Node, src []byte, token string, out *[]VariableOccurrence) {
	if node == nil {
		return
	}

	kind := node.Kind()

	// Skip subtrees that can't contain meaningful identifier references
	if kind == "string" || kind == "comment" || kind == "sigil" || kind == "charlist" {
		return
	}

	if kind == "identifier" && node.Utf8Text(src) == token {
		*out = append(*out, VariableOccurrence{
			Line:     uint(node.StartPosition().Row),
			StartCol: uint(node.StartPosition().Column),
			EndCol:   uint(node.EndPosition().Column),
		})
	}

	// Alias nodes may contain dotted names like "MyApp.Repo". Match if the
	// full text equals token, or if a dot-separated segment matches. When a
	// segment matches, report only that segment's column range.
	if kind == "alias" {
		text := node.Utf8Text(src)
		if text == token {
			*out = append(*out, VariableOccurrence{
				Line:     uint(node.StartPosition().Row),
				StartCol: uint(node.StartPosition().Column),
				EndCol:   uint(node.EndPosition().Column),
			})
		} else {
			startCol := uint(node.StartPosition().Column)
			offset := uint(0)
			for _, segment := range strings.Split(text, ".") {
				if segment == token {
					*out = append(*out, VariableOccurrence{
						Line:     uint(node.StartPosition().Row),
						StartCol: startCol + offset,
						EndCol:   startCol + offset + uint(len(token)),
					})
				}
				offset += uint(len(segment)) + 1 // +1 for the dot
			}
		}
	}

	for i := uint(0); i < uint(node.ChildCount()); i++ {
		collectTokenOccurrences(node.Child(i), src, token, out)
	}
}

// FindVariablesInScope parses src with tree-sitter and returns all unique
// variable names visible at the given cursor position within the enclosing
// function scope. Respects clause boundaries: variables from other case/fn
// clauses are excluded. Returns nil if the cursor is not inside a function.
func FindVariablesInScope(src []byte, line, col uint) []string {
	root, cleanup := parseElixir(src)
	if root == nil {
		return nil
	}
	defer cleanup()
	return FindVariablesInScopeWithTree(root, src, line, col)
}

// FindVariablesInScopeWithTree is like FindVariablesInScope but uses a
// pre-parsed tree root.
func FindVariablesInScopeWithTree(root *tree_sitter.Node, src []byte, line, col uint) []string {
	cursorNode := nodeAtPosition(root, line, col)
	if cursorNode == nil && col > 0 {
		cursorNode = nodeAtPosition(root, line, col-1)
	}
	if cursorNode == nil {
		return nil
	}

	scope := findEnclosingFunction(cursorNode, src)
	if scope == nil {
		return nil
	}

	seen := make(map[string]bool)
	var variables []string
	collectVariableNames(scope, src, seen, &variables, line, col)
	return variables
}

// findEnclosingFunction walks up from node to find the nearest def/defp/etc scope.
func findEnclosingFunction(node *tree_sitter.Node, src []byte) *tree_sitter.Node {
	current := node.Parent()
	for current != nil {
		if current.Kind() == "call" && current.ChildCount() > 0 {
			firstChild := current.Child(0)
			if firstChild.Kind() == "identifier" && functionKeywords[firstChild.Utf8Text(src)] {
				return current
			}
		}
		current = current.Parent()
	}
	return nil
}

// collectVariableNames collects unique variable identifier names within a subtree,
// excluding function names, definition keywords, and module attributes.
// Skips stab_clauses and do..end calls that don't contain the cursor,
// since variables don't leak out of those scopes in Elixir.
func collectVariableNames(node *tree_sitter.Node, src []byte, seen map[string]bool, out *[]string, cursorLine, cursorCol uint) {
	if node == nil {
		return
	}

	if !nodeContainsPosition(node, cursorLine, cursorCol) {
		// Variables in other case/fn clauses are not in scope.
		if node.Kind() == "stab_clause" {
			return
		}
		// Variables inside any do..end block don't leak to the outer scope.
		if node.Kind() == "call" && callHasDoBlock(node) {
			return
		}
	}

	if node.Kind() == "identifier" {
		// Only collect variables that appear before the cursor position.
		pos := node.StartPosition()
		beforeCursor := uint(pos.Row) < cursorLine || (uint(pos.Row) == cursorLine && uint(pos.Column) < cursorCol)
		if beforeCursor {
			name := node.Utf8Text(src)
			if !seen[name] && !isFunctionNameInCall(node, src) && !isDefinitionKeyword(name) && !isModuleAttributeIdent(node, src) {
				seen[name] = true
				*out = append(*out, name)
			}
		}
	}

	for i := uint(0); i < uint(node.ChildCount()); i++ {
		collectVariableNames(node.Child(i), src, seen, out, cursorLine, cursorCol)
	}
}

// withClause is one clause of a with/for head: a match (`pattern <- expr` or
// `pattern = expr`), or a filter, whose pattern is nil.
type withClause struct {
	pattern *tree_sitter.Node
	expr    *tree_sitter.Node
}

// extractWithClauses returns the clauses of a with/for call's head, in source
// order. Options such as `into:` and `reduce:` are left out: they are
// evaluated before the clauses bind anything.
func extractWithClauses(callNode *tree_sitter.Node, src []byte) []withClause {
	var clauses []withClause
	for i := uint(0); i < uint(callNode.ChildCount()); i++ {
		child := callNode.Child(i)
		if child.Kind() != "arguments" {
			continue
		}
		for j := uint(0); j < uint(child.ChildCount()); j++ {
			arg := child.Child(j)
			if !arg.IsNamed() || arg.Kind() == "keywords" || arg.Kind() == "comment" {
				continue
			}
			if arg.Kind() == "binary_operator" && arg.ChildCount() >= 3 {
				op := arg.Child(1).Utf8Text(src)
				if op == "<-" || op == "=" {
					clauses = append(clauses, withClause{pattern: arg.Child(0), expr: arg.Child(2)})
					continue
				}
			}
			clauses = append(clauses, withClause{expr: arg})
		}
	}
	return clauses
}

// collectWithOccurrences handles variable collection for a with/for call scope.
// It determines the cursor's position (which clause, lhs vs rhs, or do_block)
// and collects exactly the right occurrences for the binding at the cursor.
//
// The rules for `with {:ok, x} <- rhs0, {:ok, x} <- rhs1 do body end`:
//   - Cursor on rhs0: outer scope — not handled here (findEnclosingScope won't stop here)
//   - Cursor on lhs0: collect lhs0 + rhs1 (until next rebind) + body (if no rebind)
//   - Cursor on rhs1: uses lhs0's binding — collect lhs0 + rhs1 (+ further rhs until rebind) + body
//   - Cursor on lhs1: collect lhs1 + body
//   - Cursor in body: uses last clause's binding — collect last lhs + body
func collectWithOccurrences(callNode, cursor *tree_sitter.Node, src []byte, varName string, out *[]VariableOccurrence) {
	clauses := extractWithClauses(callNode, src)

	// Find which clause and side the cursor is on
	cursorIdx := -1
	cursorOnLhs := false

	for i, clause := range clauses {
		if clause.pattern != nil && nodeWithin(cursor, clause.pattern) {
			cursorIdx = i
			cursorOnLhs = true
			break
		}
		if nodeWithin(cursor, clause.expr) {
			cursorIdx = i
			cursorOnLhs = false
			break
		}
	}

	// Find the do_block
	var doBlock *tree_sitter.Node
	for i := uint(0); i < uint(callNode.ChildCount()); i++ {
		child := callNode.Child(i)
		if child.Kind() == "do_block" {
			doBlock = child
			if nodeIsInsideDoBlock(callNode, cursor) {
				cursorIdx = len(clauses) // cursor in do_block — treat as "after all clauses"
			}
			break
		}
	}

	// Cursor on operator/comma/whitespace between clauses — not on any lhs or rhs
	if cursorIdx < 0 {
		return
	}

	// Cursor in do_block (cursorIdx == len(clauses)): uses the last clause's binding
	if cursorIdx >= len(clauses) {
		lastBindingIdx := -1
		for i, clause := range clauses {
			if clause.pattern != nil && subtreeContainsUnpinnedIdentifier(clause.pattern, src, varName) {
				lastBindingIdx = i
			}
		}
		if lastBindingIdx < 0 {
			if doBlock != nil {
				collectDoBlockBody(doBlock, src, varName, out)
			}
			return
		}
		collectFromClauseBinding(clauses, lastBindingIdx, doBlock, src, varName, out)
		return
	}

	bindingIdx := -1
	if cursorOnLhs && subtreeContainsUnpinnedIdentifier(clauses[cursorIdx].pattern, src, varName) {
		// Cursor on a pattern that binds the name: that pattern is the binding.
		bindingIdx = cursorIdx
	} else {
		// Cursor on a clause's expression side, or on a pin in its pattern.
		// Both are evaluated before that pattern binds, so the name is the one
		// an earlier clause bound — not the one appearing to its left on the
		// same line.
		for i := cursorIdx - 1; i >= 0; i-- {
			if clauses[i].pattern != nil && subtreeContainsUnpinnedIdentifier(clauses[i].pattern, src, varName) {
				bindingIdx = i
				break
			}
		}
	}
	if bindingIdx < 0 {
		// Nothing in the clause list bound it; the name belongs to an outer
		// scope, which this call is not the boundary for.
		return
	}
	collectFromClauseBinding(clauses, bindingIdx, doBlock, src, varName, out)
}

// collectFromClauseBinding collects the occurrences of the binding that
// clauses[bindingIdx]'s pattern creates: the pattern itself, then each
// following clause's expression side (or filter) and any pin in its pattern —
// both still name this binding. It stops at the first following clause whose
// pattern binds the name anew, because everything from that pattern onward,
// the do_block included, belongs to the new binding. An else_block is not
// collected: it reads the variables outside the call.
func collectFromClauseBinding(clauses []withClause, bindingIdx int, doBlock *tree_sitter.Node, src []byte, varName string, out *[]VariableOccurrence) {
	collectVariableOccurrences(clauses[bindingIdx].pattern, src, varName, out, false)
	for i := bindingIdx + 1; i < len(clauses); i++ {
		lhs := clauses[i].pattern
		// Pins come before the expression in source order; keep the output
		// ordered so edits line up with the file.
		if lhs != nil {
			collectPinnedOccurrences(lhs, src, varName, out)
		}
		collectVariableOccurrences(clauses[i].expr, src, varName, out, false)
		if lhs != nil && subtreeContainsUnpinnedIdentifier(lhs, src, varName) {
			return
		}
	}
	if doBlock != nil {
		collectDoBlockBody(doBlock, src, varName, out)
	}
}

// collectPinnedOccurrences collects identifiers matching varName that appear
// as the operand of a pin (^varName). A pin matches against a value already
// bound, so it is a reference to the existing binding rather than a new one.
func collectPinnedOccurrences(node *tree_sitter.Node, src []byte, varName string, out *[]VariableOccurrence) {
	if node == nil {
		return
	}
	if isPinOperator(node, src) {
		collectVariableOccurrences(node, src, varName, out, true)
		return
	}
	for i := uint(0); i < uint(node.ChildCount()); i++ {
		collectPinnedOccurrences(node.Child(i), src, varName, out)
	}
}

// collectPatternExpressionOccurrences traverses the expression (right) sides
// of =/← binary operators in a call's arguments, processing clauses
// sequentially. Once a clause's pattern (left side) rebinds varName,
// subsequent clauses and the do_block use the new binding — so we stop. The
// else_block of `with` does not see the head's bindings, so it names the outer
// variable too.
func collectPatternExpressionOccurrences(callNode *tree_sitter.Node, src []byte, varName string, out *[]VariableOccurrence) {
	collectPatternExpressionHead(callNode, src, varName, out)
	collectElseBlocks(callNode, src, varName, out)
}

func collectPatternExpressionHead(callNode *tree_sitter.Node, src []byte, varName string, out *[]VariableOccurrence) {
	for i := uint(0); i < uint(callNode.ChildCount()); i++ {
		child := callNode.Child(i)
		if child.Kind() != "arguments" {
			continue
		}
		for j := uint(0); j < uint(child.ChildCount()); j++ {
			arg := child.Child(j)
			if arg.Kind() == "binary_operator" && arg.ChildCount() >= 3 {
				op := arg.Child(1).Utf8Text(src)
				if op == "=" || op == "<-" {
					// A pin in the pattern and the right side are evaluated
					// before the match, so they still reference the outer
					// variable.
					collectPinnedOccurrences(arg.Child(0), src, varName, out)
					collectVariableOccurrences(arg.Child(2), src, varName, out, false)
					// If the left (pattern) side rebinds our variable,
					// all subsequent clauses use the new binding — stop.
					if subtreeContainsUnpinnedIdentifier(arg.Child(0), src, varName) {
						return
					}
					continue
				}
			}
			// Not a pattern operator (e.g. filter in for) — traverse normally
			collectVariableOccurrences(arg, src, varName, out, false)
		}
	}
}

// callArgumentPatternsBindVariable checks whether a call's argument patterns
// (left side of = or <- operators) contain an unpinned binding of varName.
func callArgumentPatternsBindVariable(node *tree_sitter.Node, src []byte, varName string) bool {
	for i := uint(0); i < uint(node.ChildCount()); i++ {
		child := node.Child(i)
		if child.Kind() != "arguments" {
			continue
		}
		for j := uint(0); j < uint(child.ChildCount()); j++ {
			arg := child.Child(j)
			if arg.Kind() == "binary_operator" && arg.ChildCount() >= 3 {
				op := arg.Child(1).Utf8Text(src)
				if op == "=" || op == "<-" {
					if subtreeContainsUnpinnedIdentifier(arg.Child(0), src, varName) {
						return true
					}
				}
			}
		}
	}
	return false
}

func callHasDoBlock(node *tree_sitter.Node) bool {
	for i := uint(0); i < uint(node.ChildCount()); i++ {
		if node.Child(i).Kind() == "do_block" {
			return true
		}
	}
	return false
}

// nodeContainsPosition returns true if the node's range includes the given position.
// Tree-sitter end positions are exclusive, consistent with nodeAtPosition.
func nodeContainsPosition(node *tree_sitter.Node, line, col uint) bool {
	start := node.StartPosition()
	end := node.EndPosition()
	if line < uint(start.Row) || line > uint(end.Row) {
		return false
	}
	if line == uint(start.Row) && col < uint(start.Column) {
		return false
	}
	if line == uint(end.Row) && col >= uint(end.Column) {
		return false
	}
	return true
}

// stabBindsVariable returns true if the stab_clause's arguments (pattern)
// contain an unpinned identifier matching varName, meaning it creates a new
// binding. Pinned variables (^varName) reference the outer scope and do NOT
// create a new binding.
//
// The caller checks stabIsPattern: the head of a `cond` clause binds nothing.
// A guard binds nothing either; only the pattern before `when` is searched.
func stabBindsVariable(stabClause *tree_sitter.Node, src []byte, varName string) bool {
	pattern, _ := stabHead(stabClause, src)
	return pattern != nil && subtreeContainsUnpinnedIdentifier(pattern, src, varName)
}

// subtreeContainsUnpinnedIdentifier returns true if any identifier node in the
// subtree has the given name AND is not pinned (^varName). Pinned variables
// reference an outer binding and do not create a new one.
func subtreeContainsUnpinnedIdentifier(node *tree_sitter.Node, src []byte, name string) bool {
	if node == nil {
		return false
	}
	// Skip pinned expressions: ^varName is a unary_operator with "^"
	if isPinOperator(node, src) {
		return false
	}
	if node.Kind() == "identifier" && node.Utf8Text(src) == name {
		return true
	}
	for i := uint(0); i < uint(node.ChildCount()); i++ {
		if subtreeContainsUnpinnedIdentifier(node.Child(i), src, name) {
			return true
		}
	}
	return false
}

// isPinOperator returns true if node is a unary_operator with the ^ operator.
func isPinOperator(node *tree_sitter.Node, src []byte) bool {
	return isUnaryOp(node, src, '^')
}
