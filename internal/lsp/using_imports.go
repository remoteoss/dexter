package lsp

import (
	"bytes"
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
}

// Ordered expansions can revisit a provider after another directive changes
// its bindings. Only an active ancestor is a cycle. Count completed visits
// too, so an acyclic graph with exponential fan-out is still bounded.
type usePath struct {
	active  map[string]bool
	visits  int
	unknown bool
}

func (p *usePath) enter(key string) bool {
	if p.visits >= maxUseChainVisits || p.active[key] {
		return false
	}
	if p.active == nil {
		p.active = make(map[string]bool)
	}
	p.active[key] = true
	p.visits++
	return true
}

func (e *useExpansion) expand(s *Server, scope scopedImport, module, which string, opts map[string]string, path *usePath) {
	key := usingVisitKey(module, which, opts)
	if !path.enter(key) {
		return
	}
	defer delete(path.active, key)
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
				e.expand(s, scope, uc.Module, uc.dispatchAtom(), callOpts(uc, opts), path)
				continue
			}
			b := body.optBindings[binding]
			binding++
			if bindingUnknown(b, opts) {
				path.unknown = true
			}
			if mod, ok := bindingModule(b, opts); ok {
				e.expand(s, scope, mod, "", bindingOpts(b, opts), path)
			}
		}
	}
	for _, imp := range body.imports {
		expandTo(imp.callsBefore, imp.bindingsBefore)
		mod := imp.module
		if b := imp.binding; b != nil {
			if bindingUnknown(*b, opts) {
				path.unknown = true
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
	fallback := resolvedCall{callTarget: callTarget{"", name, arity}}
	for _, imp := range e.imports {
		if !imp.filter.Allows(name, arity) {
			continue
		}
		rows := s.lookupImport(imp.module, name, imp.filter, -1, follow)
		if len(rows) == 0 {
			continue
		}
		if arity >= 0 {
			if !hasCallable(rows, arity, nil) {
				// Keep the already-filtered public heads for editor hints,
				// never for references or call edges.
				if fallback.module == "" {
					fallback.module, fallback.rows = imp.module, rows
				}
				continue
			}
			rows = slices.DeleteFunc(rows, func(r store.LookupResult) bool { return r.Arity != arity })
		}
		return resolvedCall{callTarget: callTarget{imp.module, name, arity}, rows: rows}
	}
	return fallback
}

// A module can export a quoted function at one arity and a direct one
// at another. Check those exports before accepting a different arity or
// an unrelated sibling in the same file.
func (e useExpansion) importedCall(s *Server, k callTarget) resolvedCall {
	match := e.lookup(s, k, false)
	if match.exact() {
		return match
	}
	for _, imp := range e.imports {
		if !imp.filter.Allows(k.function, k.arity) {
			continue
		}
		injected := s.injectedCall(callTarget{imp.module, k.function, k.arity}, true)
		if hasCallable(injected.rows, k.arity, &imp.filter) {
			return injected
		}
	}
	return match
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

// A required option has no receiver until the consumers agree on one.
// Retain the binding without making it a lexical import in the macro.
type dynamicImportKey struct {
	owner   string
	binding *optBinding
}

func defaultKeyModule(src []byte, owner string, first parser.ImportKey) (string, *dynamicImportKey) {
	text, ok := sourceForModule(string(src), owner)
	if !ok {
		return "", nil
	}
	hs := newHelperSource(text)
	for _, imp := range hs.parseUsingBodyClause(false, nil).imports {
		if imp.binding == nil || len(imp.filter.Keys) == 0 {
			continue
		}
		// The module slice preserves line numbers but not byte offsets.
		key := imp.filter.Keys[0]
		if key.Line != first.Line || key.Offset-bytes.LastIndexByte(hs.source[:key.Offset], '\n') != first.Offset-bytes.LastIndexByte(src[:first.Offset], '\n') {
			continue
		}
		if mod := imp.keyModule(); mod != "" {
			return mod, nil
		}
		return "", &dynamicImportKey{owner, imp.binding}
	}
	return "", nil
}

func (s *Server) requiredKeyModule(owner string, binding *optBinding) string {
	users, err := s.store.LookupReferences(owner, "")
	if err != nil {
		return ""
	}
	users = s.withInjectedAliasReferences(owner, "", users, users)
	mod, _ := newSiteCollector(s).importKeyProvider(owner, "", binding, users)
	return mod
}

func (s *Server) expressionAtCursor(tf *TokenizedFile, line, col int) CursorContext {
	ctx := tf.ExpressionAtCursor(line, col)
	if key := ctx.dynamicKey; key != nil {
		ctx.ModuleRef = s.requiredKeyModule(key.owner, key.binding)
		if ctx.ModuleRef == "" {
			return CursorContext{}
		}
	}
	return ctx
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
				match := m.s.lookupUsing(injector, m.name, "", nil, r.Arity, false)
				ok = match.module == m.module && match.injector == "" && match.exact()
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
			if !imp.unquoted || imp.filter.Kind != "only" {
				continue
			}
			provider := imp.keyModule()
			for _, key := range imp.filter.Keys {
				if key.Name != m.name {
					continue
				}
				if provider == "" && imp.binding != nil {
					provider = m.s.requiredKeyModule(injector, imp.binding)
				}
				if provider != m.module {
					break
				}
				out = append(out, store.ReferenceResult{FilePath: entry.filePath, Line: key.Line, Arity: key.Arity, Kind: "import_only"})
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

// Keep the batched index query for both qualified calls and import
// candidates. Alias expansion is specific to one module; do not apply one
// consumer's import filters to the other consumers' rows.
func (s *Server) quoteConsumerRefs(modules []string, name string, viaUse bool, files map[string]*importScanFile) ([]store.ReferenceResult, error) {
	refs, err := s.store.LookupReferencesInModules(modules, name)
	if err != nil {
		return nil, err
	}
	if !viaUse {
		refs = s.filterOverriddenDirectCallRefsInModules(modules, name, refs)
	}
	if len(s.optionInjectorGraph().aliasProviders) == 0 {
		return refs, nil
	}
	if sites, _ := s.store.LookupReferencesInModules(modules, ""); len(sites) > 0 {
		for _, mod := range modules {
			if sites, _ := s.store.LookupReferences(mod, ""); len(sites) > 0 {
				aliased, bindings := s.withInjectedAliasBindings(mod, name, sites, nil)
				refs = append(refs, aliased...)
				for path, file := range bindings {
					files[path] = file
				}
			}
		}
	}
	return refs, nil
}

// Calls are visited in source order. Reuse their resolution until an
// import/use enters or leaves scope, including the temporary restoration
// of the outer scope at a pipe target.
func nextImportChange(directives []scopedImport, offset, end int) int {
	for _, d := range directives {
		if d.start > offset {
			return min(end, d.start)
		}
		if d.limit > offset {
			end = min(end, d.limit)
		}
		for _, target := range d.targets {
			if target.Start > offset {
				end = min(end, target.Start)
			} else if target.End > offset {
				end = min(end, target.End)
			}
		}
	}
	return end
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
	if opts.HasArity {
		allDefs := s.quotedDeclaration(module, name, opts.quoted[0].FilePath, opts.quoted[0].Line, -1)
		if len(allDefs) == 0 {
			allDefs = opts.quoted
		}
		arities = declarationArities(allDefs, name, opts.Arity)
	} else {
		arities = make(map[int]bool)
		for _, d := range opts.quoted {
			if d.Line == opts.quoted[0].Line {
				arities[d.Arity] = true
			}
		}
	}

	// A consumer can override just one of the defaulted heads. Keep the
	// public heads that select this declaration, not just the cursor arity.
	var consumers []string
	exports := make(map[string]map[int]bool)
	scanned := make(map[string]bool)
	aliasFiles := make(map[string]*importScanFile)
	type importKey struct {
		path, module string
		line, arity  int
	}
	var keys []importKey
	scan := func(path string, discover bool) {
		if scanned[path] || opts.ExcludeStdlib && s.isStdlibPath(path) {
			return
		}
		scanned[path] = true
		hasSites := true
		var tf *TokenizedFile
		var directives []scopedImport
		if file := aliasFiles[path]; file != nil {
			p := file.p
			tf = NewTokenizedFileFromCache(p.tokens, p.src, p.lineStarts, p.interp)
			tf.interpSpans = p.interpSpans
			directives = file.directives
		} else {
			text, _, ok := s.readFileText(path)
			if !ok {
				return
			}
			hasSites = !discover || mayHoldImportSite(text, name)
			tf = NewTokenizedFile(text)
			directives = scopedImports(tf.source, tf.tokens, 0, s)
		}
		var byOwner map[string][]UseCall
		for _, uc := range moduleLevelUsesFrom(tf, directives) {
			if uc.owner == "" {
				continue
			}
			if byOwner == nil {
				byOwner = make(map[string][]UseCall)
			}
			byOwner[uc.owner] = append(byOwner[uc.owner], uc)
		}
		if discover {
			for owner, uses := range byOwner {
				if _, seen := exports[owner]; seen {
					continue
				}
				for a := range arities {
					call, _ := s.lookupUseCalls(uses, callTarget{owner, name, a}, NameLookupOptions{Kind: NameKindCallable})
					if !call.matchesQuote(module, opts.quoted[0]) || call.private() {
						continue
					}
					if exports[owner] == nil {
						consumers = append(consumers, owner)
						exports[owner] = make(map[int]bool)
					}
					exports[owner][a] = true
				}
			}
		}
		if !hasSites {
			return
		}
		p := &parsedSource{src: tf.source, tokens: tf.tokens}
		for _, imp := range directives {
			if imp.opts.Kind == "only" {
				for _, key := range imp.opts.Keys {
					if key.Name == name && arities[key.Arity] {
						keys = append(keys, importKey{path, imp.module, key.Line, key.Arity})
					}
				}
			}
		}
		var quotes quoteSpans
		var owner string
		var scope useExpansion
		var until int
		matches := make(map[int]bool)
		walkBareCalls(tf.source, tf.tokens, tf.interp, tf.interpSpans, name, true, func(tok parser.Token, arity int) {
			if arity >= 0 && !arities[arity] || p.inTypespecAt(tok.Start) {
				return
			}
			if enclosing := p.moduleAt(tok.Line); enclosing != owner || tok.Start >= until {
				owner = enclosing
				scope = s.visibleImportsAt(tf, directives, byOwner[owner], owner, tok.Start)
				until = nextImportChange(directives, tok.Start, len(tf.source))
				clear(matches)
			}
			// An unquote on the same line can have a different owner.
			_, quoted := quotes.at(tf.source, tf.tokens, tok.Start)
			match, known := matches[arity]
			if quoted || !known {
				call := s.resolveBareCall(path, tf, &quotes, owner, &scope, tok.Line-1, tok.Start, name, arity)
				match = call.matchesQuote(module, opts.quoted[0])
				if !quoted {
					matches[arity] = match
				}
			}
			if !match {
				return
			}
			appendNameLocation(&out, seen, NameLocation{FilePath: path, Line: tok.Line, Kind: "call"})
			if opts.quotedCallers != nil && path == opts.quoted[0].FilePath {
				if caller, ok := quotes.caller(tf, module, tok); ok && !slices.Contains(opts.quotedCallers[tok.Line], caller) {
					opts.quotedCallers[tok.Line] = append(opts.quotedCallers[tok.Line], caller)
				}
			}
		})
	}

	entries := s.loadUsingEntries()
	injectors := s.closeOverUsingChain(entries, []string{module}, map[string]bool{module: true})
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
			if ref.Kind == "use" {
				scan(ref.FilePath, true)
			}
		}
	}
	if len(consumers) == 0 {
		return out, nil
	}
	direct, err := s.store.ModuleArities(name, consumers)
	if err != nil {
		return nil, err
	}
	// A batched reference row has no receiver. Group consumers exposing
	// the whole family together and batch partial overrides by arity.
	groups := make(map[int][]string)
	targets := make(map[string]bool)
	for _, owner := range consumers {
		for a := range direct[owner] {
			delete(exports[owner], a)
		}
		if len(exports[owner]) == 0 {
			continue
		}
		targets[owner] = true
		if len(exports[owner]) == len(arities) {
			groups[-1] = append(groups[-1], owner)
		} else {
			for a := range exports[owner] {
				groups[a] = append(groups[a], owner)
			}
		}
	}
	for a, modules := range groups {
		refs, err := s.quoteConsumerRefs(modules, name, false, aliasFiles)
		if err != nil {
			return nil, err
		}
		for _, r := range refs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if r.Arity >= 0 && (!arities[r.Arity] || a >= 0 && r.Arity != a) || opts.ExcludeStdlib && s.isStdlibPath(r.FilePath) {
				continue
			}
			if r.Kind == "call" {
				appendNameLocation(&out, seen, NameLocation{FilePath: r.FilePath, Line: r.Line, Kind: "call"})
			} else if _, bare := parser.ImportFilterForRef(r.Kind); bare || r.Kind == "import_only" {
				scan(r.FilePath, false)
			}
		}
	}
	if len(targets) > 0 {
		importers := s.usingImporters(entries, targets)
		refs, err := s.quoteConsumerRefs(importers, name, true, aliasFiles)
		if err != nil {
			return nil, err
		}
		for _, r := range refs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if r.Kind == parser.RefCallUsing && (r.Arity < 0 || arities[r.Arity]) {
				scan(r.FilePath, false)
			}
		}
	}
	// Add keys last: a call on the same line still creates an edge.
	for _, k := range keys {
		if exports[k.module][k.arity] {
			appendNameLocation(&out, seen, NameLocation{FilePath: k.path, Line: k.line, Kind: "import_only"})
		}
	}
	return out, nil
}
