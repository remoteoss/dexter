package lsp

import (
	"context"
	"slices"
	"sort"

	"github.com/remoteoss/dexter/internal/parser"
	"github.com/remoteoss/dexter/internal/store"
)

// Keep the directive intact until the consumer supplies its options. A
// dynamic import may refer to the same module as an earlier static one.
type usingImport struct {
	module   string
	binding  *optBinding
	unquoted bool
	// Expand nested uses up to this point before applying the directive.
	callsBefore, bindingsBefore int
	filter                      parser.ImportOptions
}

// Both __using__ and the helpers it quotes can inject these directives.
func (b *optBinder) readImport(imports []usingImport, pos, calls, bindings int) ([]usingImport, int) {
	tokens, source, n := b.tokens, b.source, b.n
	j := parser.DirectiveArgStart(tokens, n, pos)
	mod, end, self := unquotedSelfModule(source, tokens, j, b.self)
	var binding *optBinding
	if !self {
		if j+1 < n && tokens[j].Kind == parser.TokIdent && b.text(j) == "unquote" && tokens[j+1].Kind == parser.TokOpenParen {
			v, ok := b.unquotedBinding(j + 1)
			if !ok {
				return imports, skipToEndOfStatement(tokens, n, j)
			}
			binding = &optBinding{optKey: v.optKey, defaultMod: v.defaultMod, kind: "import", readEdits: v.readEdits}
			end = matchingBracket(tokens, n, j+1) + 1
		} else {
			mod, end = tokCollectModuleName(source, tokens, n, j)
			if mod == "" {
				return imports, j
			}
			mod = b.resolve(mod)
		}
	}
	return append(imports, usingImport{
		module: mod, binding: binding, unquoted: self || binding != nil,
		callsBefore: calls, bindingsBefore: bindings,
		filter: parser.ScanImportOptions(source, tokens, n, end),
	}), end
}

func appendHelperImports(out, helper []usingImport, calls, bindings int) []usingImport {
	for _, imp := range helper {
		imp.callsBefore += calls
		imp.bindingsBefore += bindings
		out = append(out, imp)
	}
	return out
}

// A use expands at the position of the directive, including nested uses.
// Keep each effective import in caller order until the scope is complete.
// This also handles a later except: narrowing an earlier quoted import.
type useExpansion struct {
	imports []scopedImport
	inline  []quotedDefs
	aliases map[string]string
}

func (e *useExpansion) expand(s *Server, scope scopedImport, module, which string, opts map[string]string, visited map[string]bool) {
	if !beginUsingVisit(visited, usingVisitKey(module, which, opts)) {
		return
	}
	entry := s.cachedUsing(module)
	if entry == nil {
		return
	}
	body := entry.bodyFor(which)
	if body == nil {
		return
	}
	call, binding := 0, 0
	expandTo := func(calls, bindings int) {
		for call < calls || binding < bindings {
			if binding == bindings || call < body.optBindings[binding].callsBefore {
				uc := body.transCalls[call]
				call++
				e.expand(s, scope, uc.Module, uc.dispatchAtom(), callOpts(uc, opts), visited)
				continue
			}
			b := body.optBindings[binding]
			binding++
			if bindingUnknown(b, opts) {
				visited[unknownChainKey] = true
			}
			if mod, ok := bindingModule(b, opts); ok {
				e.expand(s, scope, mod, "", bindingOpts(b, opts), visited)
			}
		}
	}
	for _, imp := range body.imports {
		expandTo(imp.callsBefore, imp.bindingsBefore)
		mod := imp.module
		if b := imp.binding; b != nil {
			if bindingUnknown(*b, opts) {
				visited[unknownChainKey] = true
			}
			mod, _ = bindingModule(*b, opts)
			if mod == "" {
				continue
			}
		}
		scope.module, scope.written, scope.filter = mod, "", imp.filter
		e.imports = append(e.imports, scope)
	}
	expandTo(len(body.transCalls), len(body.optBindings))
	if len(body.inlineDefs) > 0 {
		e.inline = append(e.inline, quotedDefs{module: module, path: entry.filePath, defs: body.inlineDefs})
	}
}

// A definition injected into the consumer is local to it. Check these
// before the imported heads, in the same order completion uses.
func (e useExpansion) lookup(s *Server, k callTarget, follow bool) resolvedCall {
	name, arity := k.function, k.arity
	for _, q := range e.inline {
		if rows := q.lookup(name, arity); len(rows) > 0 {
			if k.module == "" {
				k.module = q.module
			}
			return resolvedCall{callTarget: k, rows: rows, injector: q.module}
		}
	}
	var fallback string
	for _, imp := range e.imports {
		if !imp.filter.Allows(name, arity) {
			continue
		}
		rows := s.lookupImport(imp.module, name, imp.filter, -1, follow)
		if len(rows) == 0 {
			continue
		}
		if arity >= 0 {
			rows = slices.DeleteFunc(rows, func(r store.LookupResult) bool { return r.Arity != arity })
			if len(rows) == 0 {
				if fallback == "" {
					fallback = imp.module
				}
				continue
			}
		}
		return resolvedCall{callTarget: callTarget{imp.module, name, arity}, rows: rows}
	}
	// An allowed head of another arity is only a hint for incomplete calls.
	return resolvedCall{callTarget: callTarget{fallback, name, arity}}
}

func (e useExpansion) lookupKernel(s *Server, name string, arity int) resolvedCall {
	if hasKernelImport(e.imports) {
		return resolvedCall{}
	}
	rows := s.lookupImport("Kernel", name, parser.ImportOptions{}, arity, false)
	return resolvedCall{callTarget: callTarget{"Kernel", name, arity}, rows: rows}
}

func (s *Server) lookupImport(module, name string, filter parser.ImportOptions, arity int, follow bool) []store.LookupResult {
	if !filter.Allows(name, arity) {
		return nil
	}
	var results []store.LookupResult
	var err error
	if follow {
		results, err = s.store.LookupFollowDelegate(module, name)
	} else {
		results, err = s.store.LookupPublicFunction(module, name)
	}
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(results, func(r store.LookupResult) bool {
		return arity >= 0 && r.Arity != arity || !parser.IsFunctionKind(r.Kind) || !filter.AllowsKind(r.Kind) || !filter.Allows(name, r.Arity)
	})
}

// Only keys of an unquoted import need an extra lookup. Written
// module names and their keys are already in the index.
func (imp usingImport) keyModule() string {
	if imp.binding == nil {
		return imp.module
	}
	mod, _ := bindingModule(*imp.binding, nil)
	return mod
}

// An option-bound import has no literal module token under the cursor.
// Use the same parsed quote as consumer lookup to find its default.
func defaultKeyModule(src []byte, owner string, line int) string {
	text, ok := sourceForModule(string(src), owner)
	if !ok {
		return ""
	}
	for _, imp := range newHelperSource(text).parseUsingBodyClause(false, nil).imports {
		if imp.binding == nil {
			continue
		}
		for _, key := range imp.filter.Keys {
			if key.Line == line {
				return imp.keyModule()
			}
		}
	}
	return ""
}

// For a static injector the provider can be checked once per arity. A
// consumer with its own import of the same module, dispatch or options
// needs the actual binding at the call site.
type usingMatcher struct {
	s            *Server
	module, name string
	defs         []store.LookupResult
	direct       map[string]bool
	multi        map[string]bool
	mixed        map[string]bool
	files        map[string]*importScanFile
}

func (m *usingMatcher) matches(r store.ReferenceResult) bool {
	file, cached := m.files[r.FilePath]
	if !cached {
		if m.files == nil {
			m.files = make(map[string]*importScanFile)
		}
		if text, _, ok := m.s.readFileText(r.FilePath); ok {
			file = m.s.scanImports(newParsedSource(text))
		}
		m.files[r.FilePath] = file
	}
	if file == nil {
		return false
	}
	imp, ok := file.importForRef(m.module, "", m.name, r.Line, r.Arity)
	return ok && imp != nil && (len(m.defs) == 0 || hasCallable(m.defs, r.Arity, &imp.filter))
}

func (m *usingMatcher) filter(injector string, refs []store.ReferenceResult) []store.ReferenceResult {
	entry := m.s.cachedUsing(injector)
	if entry == nil {
		return nil
	}
	static := m.s.isStaticUsing(injector)
	matched := map[int]bool{}
	out := refs[:0]
	for _, r := range refs {
		if r.Kind != parser.RefCallUsing {
			continue
		}
		if m.direct[r.FilePath] {
			if m.mixed == nil {
				m.mixed = make(map[string]bool)
			}
			m.mixed[r.FilePath] = true
		}
		if static && !m.direct[r.FilePath] && !m.multi[r.FilePath] || len(m.defs) == 0 {
			ok, known := matched[r.Arity]
			if !known {
				match := m.s.lookupUsing(injector, m.name, "", nil, map[string]bool{}, r.Arity, false)
				ok = match.module == m.module && match.injector == "" && len(match.rows) > 0
				matched[r.Arity] = ok
			}
			if !ok {
				continue
			}
		} else if !m.matches(r) {
			continue
		}
		r.Kind = "call"
		out = append(out, r)
	}
	for _, body := range entry.bodies() {
		for _, imp := range body.imports {
			if !imp.unquoted || imp.filter.Kind != "only" || imp.keyModule() != m.module {
				continue
			}
			for _, key := range imp.filter.Keys {
				if key.Name == m.name {
					out = append(out, store.ReferenceResult{FilePath: entry.filePath, Line: key.Line, Arity: key.Arity, Kind: "import_only"})
				}
			}
		}
	}
	return out
}

// The body of quote runs in the consumer. An unquote expression still
// runs in the injector. Use the same boundaries for cursor and edit sites.
func (q *quoteSpans) local(s *Server, tf *TokenizedFile, module string, offset int) quotedDefs {
	span, ok := q.at(tf.source, tf.tokens, offset)
	if !ok {
		return quotedDefs{}
	}
	entry := s.cachedUsing(module)
	if entry == nil {
		return quotedDefs{}
	}
	if span.allowUnquote && parser.InsideUnquoteRange(tf.source, tf.tokens, tf.interpSpans, span.from, span.limit, offset) {
		return quotedDefs{}
	}
	first := sort.SearchInts(tf.lineStarts, span.Start+1)
	last := sort.SearchInts(tf.lineStarts, span.End)
	for _, body := range entry.bodies() {
		for _, defs := range body.inlineDefs {
			for _, d := range defs {
				if d.line >= first && d.line <= last {
					return quotedDefs{module: module, path: entry.filePath, defs: body.inlineDefs}
				}
			}
		}
	}
	return quotedDefs{}
}

func (s *Server) isStaticUsing(injector string) bool {
	entry := s.cachedUsing(injector)
	if entry == nil || entry.dispatch != nil || entry.atomBody != nil {
		return false
	}
	return s.isStaticUsingBody(&entry.usingBody, injector, "", true, make(map[string]bool))
}

// receivesConsumerOpts is true while the consumer's own `use` options still
// reach body (top-level or via forwardOpts). Once a transitive `use` supplies
// fixed literal options (!call.forwardOpts), consumer options cannot alter
// that subtree; only conditional branchUses remain non-static.
func (s *Server) isStaticUsingBody(body *usingBody, module, which string, receivesConsumerOpts bool, visited map[string]bool) bool {
	if body == nil {
		return false
	}
	key := usingVisitKey(module, which, nil)
	if receivesConsumerOpts {
		key += "\x00fwd"
	}
	if !beginUsingVisit(visited, key) {
		return true
	}
	if len(body.branchUses) > 0 {
		return false
	}
	if receivesConsumerOpts && (len(body.optBindings) > 0 ||
		slices.ContainsFunc(body.imports, func(imp usingImport) bool { return imp.binding != nil })) {
		return false
	}
	for _, call := range body.transCalls {
		fwd := receivesConsumerOpts && call.forwardOpts
		child := s.cachedUsing(call.Module)
		if child == nil || !s.isStaticUsingBody(child.bodyFor(call.dispatchAtom()), call.Module, call.dispatchAtom(), fwd, visited) {
			return false
		}
	}
	for _, mod := range body.transUses {
		if body.hasTransCall(mod) {
			continue
		}
		child := s.cachedUsing(mod)
		if child == nil || !s.isStaticUsingBody(child.bodyFor(""), mod, "", false, visited) {
			return false
		}
	}
	return true
}

// A declaration inside a quote is absent from the index. Match the line
// as well as the name to distinguish it from the injector's own export.
func (s *Server) quotedDeclaration(module, name, path string, line, arity int) []store.LookupResult {
	entry := s.cachedUsing(module)
	if entry == nil || entry.filePath != path {
		return nil
	}
	for _, body := range entry.bodies() {
		for _, d := range body.inlineDefs[name] {
			if d.line == line && (arity < 0 || d.arity == arity) {
				q := quotedDefs{module: module, path: path, defs: body.inlineDefs}
				rows := q.lookup(name, arity)
				if arity < 0 {
					// The item still identifies the declaration even when
					// the client omitted its arity.
					rows = slices.DeleteFunc(rows, func(r store.LookupResult) bool { return r.Line != line })
				}
				return rows
			}
		}
	}
	return nil
}

// Bare calls of an injected definition are recorded under the use that
// supplied it. Only the selected quote identifies the right declaration
// when two dispatch branches or a public export share the name.
func (s *Server) quotedReferences(ctx context.Context, module, name string, opts NameReferenceOptions) ([]NameLocation, error) {
	var out []NameLocation
	seen := make(map[nameLocationKey]struct{})
	if opts.IncludeDeclaration {
		for _, loc := range s.lookupLocations(opts.quoted, opts.ExcludeStdlib) {
			loc.IsDeclaration = true
			appendNameLocation(&out, seen, loc)
		}
	}
	var arities map[int]bool
	selectedArity := opts.quoted[0].Arity
	if opts.HasArity {
		selectedArity = opts.Arity
		allDefs := s.quotedDeclaration(module, name, opts.quoted[0].FilePath, opts.quoted[0].Line, -1)
		if len(allDefs) == 0 {
			allDefs = opts.quoted
		}
		arities, _ = declarationArities(allDefs, name, opts.Arity)
	}
	// The same file can use several injectors, or call the same name
	// repeatedly. Walk it once and check each call against the chosen quote.
	scanned := make(map[string]bool)
	var consumers []string
	var consumerDirectArities map[string]map[int]bool
	seenConsumers := make(map[string]bool)
	injectors := s.closeOverUsingChain(s.loadUsingEntries(), []string{module}, map[string]bool{module: true})
	for _, injector := range injectors {
		// A function may be called before the use, when the index has
		// no bare call candidate yet. The use itself always has a row.
		refs, err := s.store.LookupReferences(injector, "")
		if err != nil {
			return nil, err
		}
		refs = s.withInjectedAliasReferences(injector, "", refs, refs)
		if injector == module {
			refs = append(refs, store.ReferenceResult{FilePath: opts.quoted[0].FilePath, Kind: "use"})
		}
		for _, ref := range refs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			path := ref.FilePath
			if ref.Kind != "use" || scanned[path] {
				continue
			}
			scanned[path] = true
			if opts.ExcludeStdlib && s.isStdlibPath(path) {
				continue
			}
			text, _, ok := s.readFileText(path)
			if !ok {
				continue
			}
			tf := NewTokenizedFile(text)
			// Group the already-parsed uses by owning module so a file with N
			// consumer modules is tokenized once instead of N+1 times.
			var topUses []UseCall
			var byOwner map[string][]UseCall
			var owners []string
			for _, uc := range s.moduleLevelUses(tf) {
				if uc.line == 0 {
					topUses = append(topUses, uc)
					continue
				}
				if uc.owner == "" {
					continue
				}
				if byOwner == nil {
					byOwner = make(map[string][]UseCall)
				}
				if _, exists := byOwner[uc.owner]; !exists {
					owners = append(owners, uc.owner)
					if len(topUses) > 0 {
						byOwner[uc.owner] = append([]UseCall(nil), topUses...)
					}
				}
				byOwner[uc.owner] = append(byOwner[uc.owner], uc)
			}
			for _, owner := range owners {
				if seenConsumers[owner] {
					continue
				}
				seenConsumers[owner] = true
				call, _ := s.lookupUseCalls(byOwner[owner], callTarget{owner, name, selectedArity}, NameLookupOptions{Kind: NameKindCallable})
				if !call.matchesQuote(module, opts.quoted[0]) {
					continue
				}
				direct, _ := s.store.LookupFunction(owner, name)
				if !hasUnoverriddenQuotedCallable(direct, call.rows) {
					continue
				}
				for _, d := range direct {
					if parser.IsFunctionKind(d.Kind) {
						if consumerDirectArities == nil {
							consumerDirectArities = make(map[string]map[int]bool)
						}
						if consumerDirectArities[owner] == nil {
							consumerDirectArities[owner] = make(map[int]bool)
						}
						consumerDirectArities[owner][d.Arity] = true
					}
				}
				if !call.private() {
					consumers = append(consumers, owner)
				}
			}
			if !mayHoldImportSite(text, name) {
				continue
			}
			p := &parsedSource{src: tf.source, tokens: tf.tokens}
			directives := scopedImports(tf.source, tf.tokens, 0, s)
			var quotes quoteSpans
			walkBareCalls(tf.source, tf.tokens, tf.interp, tf.interpSpans, name, true, func(tok parser.Token, arity int) {
				if arities != nil && arity >= 0 && !arities[arity] || p.inTypespecAt(tok.Start) {
					return
				}
				enclosing := p.moduleAt(tok.Line)
				scope := s.visibleImportsAt(directives, byOwner[enclosing], tok.Line, tok.Start)
				call := s.resolveBareCall(path, tf, &quotes, enclosing, &scope, tok.Line-1, tok.Start, name, arity)
				if call.matchesQuote(module, opts.quoted[0]) {
					appendNameLocation(&out, seen, NameLocation{FilePath: path, Line: tok.Line, Kind: "call"})
					if opts.quotedCallers != nil && path == opts.quoted[0].FilePath {
						if caller, ok := quotes.caller(tf, module, tok); ok && !slices.Contains(opts.quotedCallers[tok.Line], caller) {
							opts.quotedCallers[tok.Line] = append(opts.quotedCallers[tok.Line], caller)
						}
					}
				}
			})
		}
	}
	if len(consumers) > 0 {
		if len(consumerDirectArities) == 0 {
			qRefs, err := s.store.LookupReferencesInModules(consumers, name)
			if err != nil {
				return nil, err
			}
			qRefs = s.filterOverriddenDirectCallRefsInModules(consumers, name, qRefs)
			if anyModRefs, _ := s.store.LookupReferencesInModules(consumers, ""); len(anyModRefs) > 0 {
				for _, cm := range consumers {
					if modRefs, _ := s.store.LookupReferences(cm, ""); len(modRefs) > 0 {
						qRefs = s.withInjectedAliasReferences(cm, name, modRefs, qRefs)
					}
				}
			}
			for _, r := range qRefs {
				if r.Kind != "call" || opts.ExcludeStdlib && s.isStdlibPath(r.FilePath) || arities != nil && r.Arity >= 0 && !arities[r.Arity] {
					continue
				}
				appendNameLocation(&out, seen, NameLocation{FilePath: r.FilePath, Line: r.Line, Kind: "call"})
			}
		} else {
			for _, cm := range consumers {
				qRefs, err := s.store.LookupReferencesInModules([]string{cm}, name)
				if err != nil {
					return nil, err
				}
				qRefs = s.filterOverriddenDirectCallRefs(cm, name, qRefs)
				if modRefs, _ := s.store.LookupReferences(cm, ""); len(modRefs) > 0 {
					qRefs = s.withInjectedAliasReferences(cm, name, modRefs, qRefs)
				}
				overridden := consumerDirectArities[cm]
				for _, r := range qRefs {
					if r.Kind != "call" || opts.ExcludeStdlib && s.isStdlibPath(r.FilePath) ||
						arities != nil && r.Arity >= 0 && !arities[r.Arity] ||
						overridden != nil && r.Arity >= 0 && overridden[r.Arity] {
						continue
					}
					appendNameLocation(&out, seen, NameLocation{FilePath: r.FilePath, Line: r.Line, Kind: "call"})
				}
			}
		}
	}
	return out, nil
}
