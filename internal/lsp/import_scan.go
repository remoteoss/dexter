package lsp

import (
	"slices"

	"github.com/remoteoss/dexter/internal/parser"
)

// scopedImport is visible after its declaration up to the enclosing end.
// A nested module inherits its parent's imports, a sibling does not.
type scopedImport struct {
	module    string
	line, end int
	pos       int
	opts      parser.ImportOptions
}

func (imp scopedImport) inScope(line int) bool {
	return imp.line <= line && (imp.end == 0 || line <= imp.end)
}

// Read the same import scopes for cursor resolution and rename. Stop at
// the cursor for a single lookup. A zero limit reads the entire file.
func scopedImports(src []byte, tokens []parser.Token, limit int) []scopedImport {
	var imports []scopedImport
	type frame struct{ index, depth int }
	var active []frame
	w := parser.NewTokenWalker(src, tokens)
	for w.More() && (limit == 0 || w.Current().Line <= limit) {
		switch w.CurrentKind() {
		case parser.TokImport:
			line, pos := w.Current().Line, w.Pos()
			w.Advance()
			w.SkipToNextSig()
			if mod := w.CollectModuleName(); mod != "" {
				opts := parser.ScanImportOptions(src, tokens, w.N, w.Pos())
				active = append(active, frame{len(imports), w.BlockDepth() + w.Depth()})
				imports = append(imports, scopedImport{module: mod, line: line, pos: pos, opts: opts})
			}
			continue
		}
		if len(active) > 0 && active[len(active)-1].depth == w.BlockDepth()+w.Depth() && parser.StartsSiblingBranch(src, tokens, w.Pos()) {
			for len(active) > 0 && active[len(active)-1].depth == w.BlockDepth()+w.Depth() {
				imports[active[len(active)-1].index].end = w.Current().Line - 1
				active = active[:len(active)-1]
			}
		}
		w.Advance()
		// Both an end and the closing parenthesis of an inline module
		// (do: (...)) restore the enclosing imports.
		for len(active) > 0 && active[len(active)-1].depth > w.BlockDepth()+w.Depth() {
			imports[active[len(active)-1].index].end = tokens[w.Pos()-1].Line
			active = active[:len(active)-1]
		}
	}
	return imports
}

func (s *Server) importsFor(tf *TokenizedFile, name string, arity, line int, aliases map[string]string) []scopedImport {
	imports := scopedImports(tf.source, tf.tokens, line+1)
	// The last import of each module in scope supplies the filter, even
	// when only: [] clears all names. Keep lookup order across modules.
	seen := make(map[string]bool)
	start := len(imports)
	for _, imp := range slices.Backward(imports) {
		if !imp.inScope(line + 1) {
			continue
		}
		mod := resolveModule(imp.module, aliases)
		if mod != imp.module {
			// An import binds its receiver at the import, even if a later
			// alias changes the same short name before the call.
			atImport := extractAliasesFromTokens(tf.source, tf.tokens[:imp.pos], imp.line-1)
			mod = resolveModule(imp.module, atImport)
			if mod == imp.module {
				// A use can supply an alias without a written alias token.
				uses := tf.usesVisibleAt(atImport, imp.line)
				uses = slices.DeleteFunc(uses, func(use UseCall) bool { return use.token >= imp.pos })
				s.mergeAliasesFromUseCalls(uses, atImport)
				mod = resolveModule(imp.module, atImport)
			}
		}
		if !seen[mod] && imp.opts.Allows(name, arity) {
			imp.module = mod
			start--
			imports[start] = imp
		}
		seen[mod] = true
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

func (f *importScanFile) importAt(line int) scopedImport {
	for _, imp := range f.imports {
		if imp.line == line {
			return imp
		}
	}
	return scopedImport{line: line}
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
	f = &importScanFile{p: p, imports: scopedImports(p.src, p.tokens, 0), calls: make(map[string][]bareCallHit)}
	c.files[path] = f
	return f, true
}
