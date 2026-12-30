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
	line, end       int                // line-only index rows
	start, limit    int                // byte interval [start, limit), zero limit means still open
	targets         parser.PipeTargets // pipe targets resolved in the outer scope
	pos             int
	use             *UseCall             // recorded in the same lexical frame as an import
	opts            parser.ImportOptions // written options and positions, for edits
	filter          parser.ImportOptions // effective selection, including earlier imports
}

func (imp *scopedImport) inScope(offset int) bool {
	return imp.start <= offset && (imp.limit == 0 || offset < imp.limit) && !imp.targets.Contains(offset)
}

// A zero limit reads the whole file. A cursor query only needs its prefix.
func scopedImports(src []byte, tokens []parser.Token, limit int) []scopedImport {
	// Most files have no imports. Skip the binding walk in that case.
	if !bytes.Contains(src, []byte("import")) && !bytes.Contains(src, []byte("use")) {
		return nil
	}
	var imports []scopedImport
	readBindings(src, tokens, limit-1, -1, false, &imports)
	return imports
}

type quotedDefs struct {
	module, path string
	defs         map[string][]inlineDef
}

func (s *Server) boundImports(tf *TokenizedFile, limit int, aliases map[string]string) []scopedImport {
	imports, _ := s.bindings(tf, limit, -1, aliases)
	return imports
}

// bindings expands each use at its directive. The expansion inherits the
// same lifetime as a written import, including pipe targets and siblings.
// A negative offset asks for all the intervals, for references and rename.
func (s *Server) bindings(tf *TokenizedFile, limit, offset int, aliases map[string]string) ([]scopedImport, []quotedDefs) {
	directives := scopedImports(tf.source, tf.tokens, limit)
	var expansion useExpansion
	for i, imp := range directives {
		if imp.use != nil {
			if expansion.imports == nil {
				expansion.imports = make([]scopedImport, i, len(directives))
				copy(expansion.imports, directives[:i])
			}
			if offset >= 0 && !imp.inScope(offset) {
				continue
			}
			uc := imp.use
			expansion.expand(s, imp, uc.Module, uc.dispatchAtom(), uc.Opts, map[string]bool{})
			continue
		}
		if imp.module == imp.written && (aliases == nil || resolveModule(imp.written, aliases) != imp.written) && expansion.imports != nil {
			// Only an earlier, visible use can supply an alias for this name.
			var uses []UseCall
			for _, d := range directives[:i] {
				if d.use != nil && d.inScope(imp.start) {
					uses = append(uses, *d.use)
				}
			}
			if len(uses) > 0 {
				atImport := extractAliasesFromTokens(tf.source, tf.tokens[:imp.pos], imp.line-1)
				s.mergeAliasesFromUseCalls(uses, atImport)
				imp.module = resolveModule(imp.written, atImport)
			}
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
	return expansion.imports, expansion.inline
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

func (s *Server) visibleImports(tf *TokenizedFile, line, offset int, aliases map[string]string) ([]scopedImport, []quotedDefs) {
	imports, inline := s.bindings(tf, line+1, offset, aliases)
	return activeImports(imports, offset), inline
}

func activeImports(imports []scopedImport, offset int) []scopedImport {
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
	return imports[start:]
}

func (s *Server) importsFor(tf *TokenizedFile, name string, arity, line, offset int, aliases map[string]string) []scopedImport {
	imports, _ := s.visibleImports(tf, line, offset, aliases)
	return slices.DeleteFunc(imports, func(imp scopedImport) bool { return !imp.filter.Allows(name, arity) })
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
	p       *parsedSource
	imports []scopedImport
	calls   map[string][]bareCallHit
}

func (f *importScanFile) callsOf(name string) []bareCallHit {
	if h, ok := f.calls[name]; ok || f.p == nil {
		return h
	}
	var hits []bareCallHit
	walkBareCalls(f.p.src, f.p.tokens, f.p.interp, f.p.interpSpans, name, true, func(tok parser.Token, arity int) {
		hits = append(hits, bareCallHit{line: tok.Line, offset: tok.Start, arity: arity, module: f.p.moduleAt(tok.Line), typespec: f.p.inTypespec(tok.Line)})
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
	tf := NewTokenizedFileFromCache(p.tokens, p.src, p.lineStarts, p.interp)
	f = &importScanFile{p: p, imports: c.s.boundImports(tf, 0, nil), calls: make(map[string][]bareCallHit)}
	c.files[path] = f
	return f, true
}
