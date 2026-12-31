package lsp

import (
	"bytes"
	"slices"
	"sort"

	"github.com/remoteoss/dexter/internal/parser"
)

// scopedImport is visible after its declaration up to the enclosing end.
// A nested module inherits its parent's imports, a sibling does not.
type scopedImport struct {
	module, written string
	line, end       int                  // line-only index rows
	start, limit    int                  // byte interval [start, limit), zero limit means still open
	targets         parser.PipeTargets   // pipe targets resolved in the outer scope
	use             *UseCall             // recorded in the same lexical frame as an import
	opts            parser.ImportOptions // written options and positions, for edits
	filter          parser.ImportOptions // effective selection, including earlier imports
}

func (imp *scopedImport) inScope(offset int) bool {
	return imp.start <= offset && (imp.limit == 0 || offset < imp.limit) && !imp.targets.Contains(offset)
}

// A zero limit reads the whole file. A cursor query only needs its prefix.
func scopedImports(src []byte, tokens []parser.Token, limit int, server *Server) []scopedImport {
	if !bytes.Contains(src, []byte("import")) && !bytes.Contains(src, []byte("use")) {
		return nil
	}
	var imports []scopedImport
	readBindings(src, tokens, limit-1, -1, false, &imports, server)
	return imports
}

type quotedDefs struct {
	module, path string
	defs         map[string][]inlineDef
	later        bool // injected by a module-level use after the cursor
}

func (q quotedDefs) visible(d inlineDef) bool {
	return !q.later || d.kind == "def" || d.kind == "defp" || d.kind == "defdelegate"
}

// bindings expands each use at its directive. The expansion inherits the
// same lifetime as a written import, including pipe targets and siblings.
// A negative offset asks for all the intervals, for references and rename.
func (s *Server) bindings(directives []scopedImport, offset int) useExpansion {
	var expansion useExpansion
	if offset >= 0 {
		for _, imp := range directives {
			if imp.start > offset {
				break
			}
			if !imp.inScope(offset) {
				continue
			}
			if imp.use != nil {
				uc := imp.use
				expansion.expand(s, imp, uc.Module, uc.dispatchAtom(), uc.Opts, map[string]bool{})
				continue
			}
			imp.filter = imp.opts
			expansion.imports = append(expansion.imports, imp)
		}
		applyImportFilters(expansion.imports)
		return expansion
	}
	for i, imp := range directives {
		if imp.use != nil {
			if expansion.imports == nil {
				expansion.imports = make([]scopedImport, i, len(directives))
				copy(expansion.imports, directives[:i])
			}
			uc := imp.use
			expansion.expand(s, imp, uc.Module, uc.dispatchAtom(), uc.Opts, map[string]bool{})
			continue
		}
		imp.filter = imp.opts
		if expansion.imports == nil {
			directives[i] = imp
		} else {
			expansion.imports = append(expansion.imports, imp)
		}
	}
	if expansion.imports == nil {
		expansion.imports = directives
	}
	applyImportFilters(expansion.imports)
	return expansion
}

// visibleImportsAt resolves active imports at offset from pre-parsed file
// directives and the enclosing module's top-level uses, avoiding per-call
// full-file token walks in multi-module files.
func (s *Server) visibleImportsAt(directives []scopedImport, ownerUses []UseCall, line, offset int) useExpansion {
	e := s.bindings(directives, offset)
	var later useExpansion
	for _, call := range ownerUses {
		if call.line <= line {
			continue
		}
		later.expand(s, scopedImport{}, call.Module, call.dispatchAtom(), call.Opts, map[string]bool{})
	}
	for _, q := range later.inline {
		q.later = true
		e.inline = append(e.inline, q)
	}
	return e.activeAt(offset)
}

func applyImportFilters(imports []scopedImport) {
	for i := range imports {
		imp := &imports[i]
		if imp.filter.Kind == "except" {
			if previous := lastImport(imports[:i], imp.module, imp.start); previous != nil {
				imp.filter = imp.filter.After(previous.filter)
			}
		}
	}
}

func lastImport(imports []scopedImport, module string, offset int) *scopedImport {
	for i := len(imports) - 1; i >= 0; i-- {
		if imports[i].module == module && imports[i].inScope(offset) {
			return &imports[i]
		}
	}
	return nil
}

// Avoid a second pass over the whole file for ordinary names like user.
func (tf *TokenizedFile) hasLaterUse(offset int) bool {
	for offset >= 0 && offset < len(tf.source) {
		i := bytes.Index(tf.source[offset:], []byte("use"))
		if i < 0 {
			break
		}
		offset += i
		if pos := parser.TokenAtOffset(tf.tokens, offset); pos >= 0 && tf.tokens[pos].Kind == parser.TokUse {
			return true
		}
		offset += len("use")
	}
	return false
}

func (s *Server) visibleImports(tf *TokenizedFile, line, offset int) useExpansion {
	limit := line + 1
	if tf.hasLaterUse(offset) {
		limit = 0
	}
	// Resolve each use and its options with the aliases at that directive,
	// and retain the active aliases at offset from the same binding pass.
	var directives []scopedImport
	var aliases map[string]string
	if bytes.Contains(tf.source, []byte("import")) || bytes.Contains(tf.source, []byte("use")) || bytes.Contains(tf.source, []byte("alias")) || bytes.Contains(tf.source, []byte("require")) || bytes.Contains(tf.source, []byte("defmodule")) {
		aliases = readBindings(tf.source, tf.tokens, limit-1, offset, false, &directives, s)
	}
	end := sort.Search(len(directives), func(i int) bool { return directives[i].start > offset })
	e := s.bindings(directives[:end], offset)
	e.aliases = aliases
	if limit == 0 {
		// A later module-level use supplies functions to the whole module,
		// but its imports and macros are not yet visible.
		var later useExpansion
		owners := newModuleWalker(tf.source, tf.tokens)
		module := owners.atLine(line + 1)
		bodies := bodySpansBefore(tf.source, tf.tokens, len(tf.tokens))
		for _, d := range directives[end:] {
			call := d.use
			if call == nil || module == "" || owners.atLine(call.line) != module {
				continue
			}
			for len(bodies) > 0 && bodies[0][1] <= call.token {
				bodies = bodies[1:]
			}
			if len(bodies) > 0 && call.token > bodies[0][0] {
				continue
			}
			later.expand(s, scopedImport{}, call.Module, call.dispatchAtom(), call.Opts, map[string]bool{})
		}
		for _, q := range later.inline {
			q.later = true
			e.inline = append(e.inline, q)
		}
	}
	return e.activeAt(offset)
}

// Pick the latest directive for each module before testing its filters.
// Return both lists in lookup order. Elixir rejects ambiguous imports,
// but an editor still needs a consistent choice until the conflict is fixed.
func (e useExpansion) activeAt(offset int) useExpansion {
	imports := e.imports
	seen := make(map[string]bool)
	start := len(imports)
	for _, imp := range slices.Backward(imports) {
		if !imp.inScope(offset) || seen[imp.module] {
			continue
		}
		seen[imp.module] = true
		start--
		imports[start] = imp
	}
	e.imports = imports[start:]
	slices.Reverse(e.imports)
	slices.Reverse(e.inline)
	return e
}

func hasKernelImport(imports []scopedImport) bool {
	return slices.ContainsFunc(imports, func(imp scopedImport) bool { return imp.module == "Kernel" })
}

// Keep each occurrence. Two calls of the same arity can straddle an import.
type bareCallHit struct {
	line, offset, arity int
	module              string // the module at the line (extractEnclosingModuleFromTokens)
	typespec            bool   // the line is in a typespec
}

// importScanFile is what the site collector needs from a file that imports
// a module: the options of its import lines, and its bare calls by name.
type importScanFile struct {
	p          *parsedSource
	directives []scopedImport
	imports    []scopedImport
	calls      map[string][]bareCallHit
}

func (s *Server) scanImports(p *parsedSource) *importScanFile {
	directives := scopedImports(p.src, p.tokens, 0, s)
	return &importScanFile{
		p: p, directives: directives, imports: s.bindings(directives, -1).imports,
		calls: make(map[string][]bareCallHit),
	}
}

func (f *importScanFile) callsOf(name string) []bareCallHit {
	if h, ok := f.calls[name]; ok || f.p == nil {
		return h
	}
	var hits []bareCallHit
	walkBareCalls(f.p.src, f.p.tokens, f.p.interp, f.p.interpSpans, name, true, func(tok parser.Token, arity int) {
		hits = append(hits, bareCallHit{line: tok.Line, offset: tok.Start, arity: arity, module: f.p.moduleAt(tok.Line), typespec: f.p.inTypespecAt(tok.Start)})
	})
	f.calls[name] = hits
	return hits
}

// A use alias can make two differently written imports refer to the same
// module. Index rows have only a line. If a binding changes on that line,
// check each actual call before applying a later exclusion to the row.
func (f *importScanFile) importForRef(module, written, name string, line, arity int) (*scopedImport, bool) {
	if f == nil {
		return nil, true
	}
	for i := len(f.imports) - 1; i >= 0; i-- {
		imp := &f.imports[i]
		if imp.module != module || imp.line > line || imp.end != 0 && imp.end < line {
			continue
		}
		if imp.line != line && imp.end != line && len(imp.targets) == 0 {
			return imp, (written == "" || imp.written == written) && imp.filter.Allows(name, arity)
		}
		calls := f.callsOf(name)
		start := sort.Search(len(calls), func(i int) bool { return calls[i].line >= line })
		for _, h := range calls[start:] {
			if h.line != line {
				break
			}
			if arity >= 0 && h.arity >= 0 && h.arity != arity {
				continue
			}
			at := lastImport(f.imports, module, h.offset)
			if at != nil && (written == "" || at.written == written) && at.filter.Allows(name, arity) {
				return at, true
			}
		}
		return nil, false
	}
	// A direct reference without a local import has no extra filter.
	return nil, true
}

// importFile returns the importScanFile of path. f is nil when the file
// cannot hold a site of name, or when it cannot be read (readable is false
// then).
func (c *siteCollector) importFile(path, name string) (f *importScanFile, readable bool) {
	p, readable := c.sourceWith(path, name)
	if p == nil {
		return nil, readable
	}
	if f, ok := c.files[path]; ok && f != nil {
		return f, true
	}
	f = c.s.scanImports(p)
	c.files[path] = f
	return f, true
}
