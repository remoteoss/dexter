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

func importNames(imports []usingImport, bindings []optBinding) ([]string, []optBinding) {
	var names []string
	for _, imp := range imports {
		if imp.binding != nil {
			bindings = append(bindings, *imp.binding)
		} else {
			names = append(names, imp.module)
		}
	}
	return names, bindings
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

type bindingMatch struct {
	module   string
	rows     []store.LookupResult
	quoted   bool
	fallback string // an allowed head at another arity, for incomplete calls
}

// A definition injected into the consumer is local to it. Check these
// before the imported heads, in the same order completion uses.
func (e useExpansion) lookup(s *Server, name string, arity int, follow bool) bindingMatch {
	for _, q := range e.inline {
		if rows := q.lookup(name, arity); len(rows) > 0 {
			return bindingMatch{module: q.module, rows: rows, quoted: true}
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
		return bindingMatch{module: imp.module, rows: rows}
	}
	return bindingMatch{fallback: fallback}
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
	imports, _, _, _, _, _, _, _, _ := parseUsingBodyDetailed(text)
	for _, imp := range imports {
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
	multiple     bool
	s            *Server
	module, name string
	defs         []store.LookupResult
	direct       map[string]bool
	mixed        map[string]bool
	path         string
	file         *importScanFile
}

func (m *usingMatcher) matches(r store.ReferenceResult) bool {
	if m.path != r.FilePath {
		m.path, m.file = r.FilePath, nil
		if text, _, ok := m.s.readFileText(m.path); ok {
			tf := NewTokenizedFile(text)
			p := &parsedSource{src: tf.source, tokens: tf.tokens, lineStarts: tf.lineStarts, interp: tf.interp, interpSpans: tf.interpSpans}
			m.file = &importScanFile{p: p, imports: m.s.boundImports(tf, 0, nil), calls: make(map[string][]bareCallHit)}
		}
	}
	if m.file == nil {
		return false
	}
	imp, ok := m.file.importForRef(m.module, "", m.name, r.Line, r.Arity)
	return ok && imp != nil && (len(m.defs) == 0 || hasCallable(m.defs, r.Arity, &imp.filter))
}

func (m *usingMatcher) filter(injector string, refs []store.ReferenceResult) []store.ReferenceResult {
	entry := m.s.cachedUsing(injector)
	if entry == nil {
		return nil
	}
	static := !m.multiple && entry.dispatch == nil && entry.atomBody == nil && len(entry.optBindings) == 0 &&
		len(entry.transUses) == 0 && !slices.ContainsFunc(entry.imports, func(imp usingImport) bool { return imp.binding != nil })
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
		if static && !m.direct[r.FilePath] || len(m.defs) == 0 {
			ok, known := matched[r.Arity]
			if !known {
				match := m.s.lookupUsing(injector, m.name, "", nil, map[string]bool{}, r.Arity, false)
				ok = match.module == m.module && !match.quoted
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
	if insideUnquote(tf, span.Start, offset) {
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

func insideUnquote(tf *TokenizedFile, start, offset int) bool {
	w := parser.NewTokenWalker(tf.source, tf.tokens)
	w.SetPos(parser.TokenAtOffset(tf.tokens, start))
	for w.Pos() >= 0 && w.More() && w.Current().Start < offset {
		unquote := w.CurrentKind() == parser.TokIdent && (w.CurrentText() == "unquote" || w.CurrentText() == "unquote_splicing")
		w.Advance()
		if !unquote || !w.More() || w.CurrentKind() != parser.TokOpenParen {
			continue
		}
		if end := matchingBracket(tf.tokens, tf.n, w.Pos()); end >= 0 {
			if tf.tokens[end].End > offset {
				return true
			}
			w.AdvanceTo(end + 1)
		}
	}
	return false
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
	// The same file can use several injectors, or call the same name
	// repeatedly. Walk it once and check each call against the chosen quote.
	scanned := make(map[string]bool)
	injectors := closeOverUsingChain(s.loadUsingEntries(), []string{module}, map[string]bool{module: true})
	for _, injector := range injectors {
		// A function may be called before the use, when the index has
		// no bare call candidate yet. The use itself always has a row.
		refs, err := s.store.LookupReferences(injector, "")
		if err != nil {
			return nil, err
		}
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
			if !ok || !mayHoldImportSite(text, name) {
				continue
			}
			tf := NewTokenizedFile(text)
			var quotes quoteSpans
			walkBareCalls(tf.source, tf.tokens, tf.interp, tf.interpSpans, name, true, func(tok parser.Token, arity int) {
				if opts.HasArity && arity >= 0 && arity != opts.Arity {
					return
				}
				_, rows := s.resolveBareFunctionModuleWithOrigin(path, tf, tok.Line-1, tok.Start, name, nil, arity)
				if len(rows) > 0 && rows[0].FilePath == opts.quoted[0].FilePath && rows[0].Line == opts.quoted[0].Line {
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
	return out, nil
}
