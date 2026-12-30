package lsp

import (
	"bytes"
	"slices"

	"github.com/remoteoss/dexter/internal/parser"
)

// scopedImport is visible after its declaration up to the enclosing end.
// A nested module inherits its parent's imports, a sibling does not.
type scopedImport struct {
	module, written string
	line, end       int
	pos             int
	opts            parser.ImportOptions // written options and positions, for edits
	filter          parser.ImportOptions // effective selection, including earlier imports
}

func (imp scopedImport) inScope(line int) bool {
	return imp.line <= line && (imp.end == 0 || line <= imp.end)
}

// A zero limit reads the whole file. A cursor query only needs its prefix.
func scopedImports(src []byte, tokens []parser.Token, limit int) []scopedImport {
	// Most files have no imports. Skip the binding walk in that case.
	if !bytes.Contains(src, []byte("import")) {
		return nil
	}
	var imports []scopedImport
	readBindings(src, tokens, limit-1, false, &imports)
	return imports
}

func (s *Server) boundImports(tf *TokenizedFile, limit int, aliases map[string]string) []scopedImport {
	imports := scopedImports(tf.source, tf.tokens, limit)
	for i := range imports {
		imp := &imports[i]
		if imp.module == imp.written && (aliases == nil || resolveModule(imp.written, aliases) != imp.written) {
			// Only a use before this token can supply a missing alias.
			uses := tf.usesVisibleAt(nil, imp.line)
			uses = slices.DeleteFunc(uses, func(use UseCall) bool { return use.token >= imp.pos })
			if len(uses) > 0 {
				atImport := extractAliasesFromTokens(tf.source, tf.tokens[:imp.pos], imp.line-1)
				for j := range uses {
					uses[j].Module = resolveModule(uses[j].Module, atImport)
				}
				s.mergeAliasesFromUseCalls(uses, atImport)
				imp.module = resolveModule(imp.written, atImport)
			}
		}
		imp.filter = imp.opts
		if imp.opts.Kind == "except" {
			if previous := lastImport(imports[:i], imp.module, imp.line); previous != nil {
				imp.filter = imp.opts.After(previous.filter)
			}
		}
	}
	return imports
}

func lastImport(imports []scopedImport, module string, line int) *scopedImport {
	for i := len(imports) - 1; i >= 0; i-- {
		if imports[i].module == module && imports[i].inScope(line) {
			return &imports[i]
		}
	}
	return nil
}

func (s *Server) importsFor(tf *TokenizedFile, name string, arity, line int, aliases map[string]string) []scopedImport {
	imports := s.boundImports(tf, line+1, aliases)
	seen := make(map[string]bool)
	start := len(imports)
	for _, imp := range slices.Backward(imports) {
		if !imp.inScope(line+1) || seen[imp.module] {
			continue
		}
		seen[imp.module] = true
		if imp.filter.Allows(name, arity) {
			start--
			imports[start] = imp
		}
	}
	return imports[start:]
}

// bareCallHit is one line with an unqualified call or capture of a name.
type bareCallHit struct {
	line     int
	module   string // the module at the line (extractEnclosingModuleFromTokens)
	typespec bool   // the line is in a typespec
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
	for _, line := range findBareCallLines(f.p.src, f.p.tokens, f.p.interp, f.p.interpSpans, name) {
		hits = append(hits, bareCallHit{line: line, module: f.p.moduleAt(line), typespec: f.p.inTypespec(line)})
	}
	f.calls[name] = hits
	return hits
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
