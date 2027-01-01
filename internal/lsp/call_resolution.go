package lsp

import (
	"slices"

	"github.com/remoteoss/dexter/internal/beam"
	"github.com/remoteoss/dexter/internal/parser"
	"github.com/remoteoss/dexter/internal/store"
)

// callTarget is the callable as seen by the caller. A negative arity means
// unknown, never zero. Keep this small comparable key for hierarchy caches.
type callTarget struct {
	module, function string
	arity            int
}

// resolvedCall keeps the callable owner separate from the source of a quoted
// declaration. For Worker.run injected by Base, module is Worker, injector
// is Base and rows points at the quote, not at a possible Base.run export.
// The selected heads carry their own arity, visibility (Kind) and source site.
// A known module with no rows can still name a generated or unfinished call.
type resolvedCall struct {
	callTarget
	rows      []store.LookupResult
	injector  string
	generated []beam.Function // selected exports, backed by the BEAM cache
}

func (c resolvedCall) declarationModule() string {
	if c.injector != "" {
		return c.injector
	}
	return c.module
}

func (c resolvedCall) quotedRows() []store.LookupResult {
	if c.injector != "" {
		return c.rows
	}
	return nil
}

func (c resolvedCall) private() bool {
	return len(c.rows) > 0 && parser.IsPrivateFunctionKind(c.rows[0].Kind)
}

func (c resolvedCall) matchesQuote(module string, declaration store.LookupResult) bool {
	return c.injector == module && len(c.rows) > 0 && c.rows[0].FilePath == declaration.FilePath && c.rows[0].Line == declaration.Line
}

func (c resolvedCall) exact() bool {
	return hasCallable(c.rows, c.arity, nil)
}

// selectMember is the one precedence decision for a named source lookup.
// A different direct arity is a useful editor fallback but cannot hide an
// exact injected head. Navigation may use fallbacks; call edges require exact().
func (s *Server) selectMember(k callTarget, direct []store.LookupResult, opts NameLookupOptions) (resolvedCall, store.LookupResult) {
	if opts.publicOnly {
		// Hover can still show a typedoc when the name only denotes
		// a type. Strict call sites supply callable candidates only.
		direct = filterPublic(direct)
	} else {
		direct = filterLookupKind(direct, opts.Kind)
		if opts.External {
			direct = filterOutPrivate(direct)
		}
	}
	c := resolvedCall{callTarget: k, rows: direct}
	if len(direct) > 0 && (opts.Kind != NameKindCallable || c.exact()) {
		c.rows = filterArity(direct, NameLookupOptions{CallArity: k.arity, HasArity: k.arity >= 0})
		return c, store.LookupResult{}
	}
	if opts.Kind == NameKindType || k.module == "" {
		return c, store.LookupResult{}
	}
	injected, unknown := s.lookupUseDefinition(k, opts)
	if len(injected.rows) > 0 {
		return injected, unknown
	}
	return c, unknown
}

// Qualified calls (including __MODULE__.f) see exports only. Following a
// delegate or displaying a best guess is a presentation choice, not a change
// of identity for references, rename or hierarchy.
func (s *Server) resolveQualifiedCall(k callTarget) resolvedCall {
	if k.module == "" {
		return resolvedCall{callTarget: k}
	}
	direct, _ := s.store.LookupFunction(k.module, k.function)
	c, _ := s.selectMember(k, filterCallables(direct), NameLookupOptions{Kind: NameKindCallable, publicOnly: true})
	return c
}

func (tf *TokenizedFile) cursorArity(line, col int, name string) int {
	if arity, _, known := tf.arityRangeAt(line, col, name); known {
		return arity
	}
	return -1
}

func (s *Server) resolveCursorCall(path string, tf *TokenizedFile, line, col int, qualifier, name string) resolvedCall {
	if qualifier != "" {
		module := s.resolveCursorModule(tf, qualifier, path, line, col, true)
		return s.resolveQualifiedCall(callTarget{module, name, tf.cursorArity(line, col, name)})
	}
	call, _ := s.resolveBareCursor(path, tf, line, col, name)
	return call
}

func (s *Server) resolveBareCursor(path string, tf *TokenizedFile, line, col int, name string) (resolvedCall, string) {
	enclosing := extractEnclosingModuleFromTokens(tf.source, tf.tokens, line)
	offset := parser.LineColToOffset(tf.lineStarts, line, col)
	var quotes quoteSpans
	call := s.resolveBareCall(path, tf, &quotes, enclosing, nil, line, offset, name, tf.cursorArity(line, col, name))
	return call, enclosing
}

// A bare type belongs to the enclosing module. Neither function imports
// nor callable heads in __using__ quotes participate in type lookup.
func (s *Server) typeModule(path string, tf *TokenizedFile, line, col int, qualifier string) string {
	if qualifier != "" {
		return s.resolveCursorModule(tf, qualifier, path, line, col, true)
	}
	if module := extractEnclosingModuleFromTokens(tf.source, tf.tokens, line); module != "" {
		return module
	}
	if module := s.store.LookupEnclosingModule(path, line+1); module != "" {
		return module
	}
	return tf.FirstDefmodule()
}

func (s *Server) cursorTypeDefinitions(path string, tf *TokenizedFile, line, col int, qualifier, name string) []store.LookupResult {
	module := s.typeModule(path, tf, line, col, qualifier)
	if module == "" {
		return nil
	}
	if qualifier == "" {
		if tf.typeParameterAt(line, col, name) {
			return nil
		}
		if def, found := tf.findDefinitionInModule(name, module, true); found {
			return []store.LookupResult{{FilePath: path, Line: def}}
		}
	}
	rows, _ := s.store.LookupFunction(module, name)
	return filterToTypes(rows)
}

// Definition and hover prefer the open buffer when it owns the selected
// head. A quoted declaration instead lives in its injector's source.
func (c resolvedCall) bufferLine(tf *TokenizedFile, enclosing string) (int, bool) {
	if enclosing == "" {
		enclosing = tf.FirstDefmodule()
	}
	if c.module != enclosing || c.injector != "" {
		return 0, false
	}
	if c.arity >= 0 {
		return tf.FindFunctionDefinitionArity(c.function, c.module, c.arity)
	}
	return tf.findDefinitionInModule(c.function, c.module, false)
}

// Cursor queries defer import expansion until after a miss on local heads.
// A source walk can supply a scope shared by every call between bindings.
func (s *Server) resolveBareCall(path string, tf *TokenizedFile, quotes *quoteSpans, enclosing string, scope *useExpansion, line, offset int, name string, arity int) resolvedCall {
	k := callTarget{enclosing, name, arity}
	var local []store.LookupResult
	if enclosing != "" {
		if rows := quotes.local(s, tf, enclosing, offset).lookup(name, arity); len(rows) > 0 {
			return resolvedCall{callTarget: k, rows: rows, injector: enclosing}
		}
		defs, _ := s.store.LookupFunction(enclosing, name)
		local = filterCallables(defs)
		if hasCallable(local, arity, nil) {
			if arity >= 0 {
				local = slices.DeleteFunc(local, func(r store.LookupResult) bool { return r.Arity != arity })
			}
			return resolvedCall{callTarget: k, rows: local}
		}
	}
	if scope == nil {
		visible := s.visibleImports(tf, line, offset, enclosing)
		scope = &visible
	}
	match := scope.importedCall(s, k)
	if match.exact() {
		return match
	}
	if kernel := scope.lookupKernel(s, name, arity); len(kernel.rows) > 0 {
		return kernel
	}
	// A different arity or a sibling is only an editor hint. A macro
	// can have emitted the requested overload alongside a source head.
	if len(local) > 0 {
		match = resolvedCall{callTarget: k, rows: local}
	} else if mod, ok := s.store.LookupFunctionInFile(path, name, line+1); ok {
		match = resolvedCall{callTarget: callTarget{mod, name, arity}}
	}
	// With no competing source binding, callers already search the
	// enclosing module and any DSL providers together on a miss.
	if match.module == "" {
		k.module = ""
	}
	if compiled := scope.generatedCall(s, k); len(compiled.generated) > 0 {
		return compiled
	}
	return match
}

func (s *Server) generatedOverload(k callTarget) []beam.Function {
	functions, _ := s.generatedSymbol(k.module, "", k.function)
	if k.arity >= 0 {
		return generatedAtArity(functions, k.arity)
	}
	return functions
}

func importedExport(functions []beam.Function, arity int, filter parser.ImportOptions) []beam.Function {
	for i, fn := range functions {
		if (arity < 0 || fn.Arity == arity) && filter.AllowsKind(fn.Kind) && filter.Allows(fn.Name, fn.Arity) {
			return functions[i : i+1]
		}
	}
	return nil
}

func (e useExpansion) generatedCall(s *Server, k callTarget) resolvedCall {
	if k.module != "" && k.arity >= 0 {
		if exact := s.generatedOverload(k); len(exact) > 0 {
			return resolvedCall{callTarget: k, generated: exact}
		}
	}
	for _, imp := range e.imports {
		if !imp.filter.Allows(k.function, k.arity) {
			continue
		}
		functions, _ := s.generatedSymbol(imp.module, "", k.function)
		if selected := importedExport(functions, k.arity, imp.filter); len(selected) > 0 {
			k.module = imp.module
			return resolvedCall{callTarget: k, generated: selected}
		}
	}
	return resolvedCall{}
}

func hasCallable(results []store.LookupResult, arity int, opts *parser.ImportOptions) bool {
	for _, r := range results {
		if (arity < 0 || r.Arity == arity) && parser.IsFunctionKind(r.Kind) && (opts == nil || opts.AllowsKind(r.Kind)) {
			return true
		}
	}
	return false
}

func (s *Server) hasProjectDefinition(rows []store.LookupResult) bool {
	return slices.ContainsFunc(rows, func(r store.LookupResult) bool {
		return !s.isStdlibPath(r.FilePath) && !s.isDepsFile(r.FilePath)
	})
}

// A name-wide rename cannot change the consumer's direct arities without
// also rewriting references to arities supplied by a quote or generated code.
func (s *Server) renameCall(path string, tf *TokenizedFile, line, col int, qualifier, name string) (resolvedCall, bool) {
	// A qualified rename needs all heads, not a second arity-filtered
	// lookup of the same module. A bare name must first choose its owner.
	var c resolvedCall
	if qualifier == "" {
		c, _ = s.resolveBareCursor(path, tf, line, col, name)
	} else {
		c.callTarget = callTarget{s.resolveCursorModule(tf, qualifier, path, line, col, true), name, -1}
	}
	if c.module == "" || c.injector != "" || len(c.generated) > 0 {
		return c, false
	}
	direct, err := s.store.LookupFunction(c.module, name)
	if err != nil {
		return c, false
	}
	c.rows = filterCallables(direct)
	// Clients can issue rename without preparing it first. Never edit
	// the project's callers of a definition we cannot change.
	if len(c.rows) > 0 && !s.hasProjectDefinition(c.rows) {
		return resolvedCall{}, false
	}
	quoted := s.injectedCall(callTarget{c.module, name, -1}, false)
	if hasUnoverriddenQuotedCallable(c.rows, quoted.rows) {
		return c, false
	}
	functions, _ := s.generatedSymbol(c.module, "", name)
	for i, fn := range functions {
		if !hasCallable(c.rows, fn.Arity, nil) {
			c.generated = functions[i : i+1]
			return c, false
		}
	}
	return c, true
}

// Only declarations, not imports in a use chain, belong to the consumer.
func (s *Server) injectedCall(k callTarget, publicOnly bool) resolvedCall {
	c, _ := s.lookupUseDefinition(k, NameLookupOptions{Kind: NameKindCallable, publicOnly: publicOnly})
	return c
}

func (s *Server) lookupUseDefinition(k callTarget, opts NameLookupOptions) (resolvedCall, store.LookupResult) {
	path, mtime, ok := s.store.ModuleFile(k.module)
	if !ok {
		return resolvedCall{callTarget: k}, store.LookupResult{}
	}
	calls := usesOfModule(s.fileUseCalls(path, mtime), k.module)
	c, unknownLine := s.lookupUseCalls(calls, k, opts)
	if len(c.rows) == 0 && unknownLine > 0 {
		return c, store.LookupResult{FilePath: path, Line: unknownLine, Kind: "use"}
	}
	return c, store.LookupResult{}
}

func (s *Server) lookupUseCalls(calls []UseCall, k callTarget, opts NameLookupOptions) (resolvedCall, int) {
	c := resolvedCall{callTarget: k}
	var path usePath
	var unknownLine int
	for _, call := range slices.Backward(calls) {
		var expansion useExpansion
		expansion.expand(s, scopedImport{}, call.Module, call.dispatchAtom(), call.Opts, &path)
		if opts.Kind == NameKindAny && !opts.External {
			// Name-only search also describes imported helpers behind
			// generated declarations. Actual calls never take this fallback.
			applyImportFilters(expansion.imports)
			match := expansion.activeAt(0).lookup(s, k, opts.FollowDelegates)
			if match.exact() {
				c.rows, c.injector = match.rows, match.declarationModule()
				return c, 0
			}
		} else {
			for _, q := range slices.Backward(expansion.inline) {
				rows := q.lookup(k.function, k.arity)
				if opts.publicOnly {
					rows = filterPublic(rows)
				} else if opts.External {
					rows = filterOutPrivate(rows)
				}
				if len(rows) == 0 {
					continue
				}
				if len(c.rows) == 0 {
					c.injector, c.rows = q.module, rows
				} else {
					// A name-wide search can span several providers. Each
					// row keeps its own module for per-declaration operations.
					c.rows = append(c.rows, rows...)
				}
				if k.arity >= 0 {
					return c, 0
				}
			}
		}
		if unknownLine == 0 && path.unknown {
			unknownLine = call.line
		}
	}
	return c, unknownLine
}

func hasUnoverriddenQuotedCallable(direct, quoted []store.LookupResult) bool {
	for _, q := range quoted {
		if parser.IsFunctionKind(q.Kind) && !hasCallable(direct, q.Arity, nil) {
			return true
		}
	}
	return false
}
