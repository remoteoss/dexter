package lsp

import (
	"fmt"
	"slices"
	"strings"

	"github.com/remoteoss/dexter/internal/parser"
	"github.com/remoteoss/dexter/internal/store"
)

// The kinds of a function site. A rename edits every site; references list
// the sites that are not declarations (see siteIsDeclaration), and the
// declarations only when the request includes them.
const (
	siteDefinition     = "definition"     // the def, defp, defmacro, or defdelegate line of the function
	siteSpec           = "spec"           // a @spec or @callback line of the function
	siteDefoverridable = "defoverridable" // a key in defoverridable
	siteCallback       = "callback"       // a @callback or @optional_callbacks entry of a behaviour
	siteImportOnly     = "import"         // a key in the only: list of an import
	siteImportExcept   = "except"         // a key in the except: list of an import
	siteCall           = "call"           // a call or a capture
	siteTypespec       = "typespec"       // the name in a typespec
	siteDelegate       = "defdelegate"    // a defdelegate that forwards to the function (`as:`)
)

// siteIsDeclaration reports whether a site of this kind declares the
// function and does not use it. An except: key is neither: the compiler does
// not link it to the function, so it is not a reference.
func siteIsDeclaration(kind string) bool {
	switch kind {
	case siteDefinition, siteSpec, siteDefoverridable, siteCallback, siteImportExcept:
		return true
	}
	return false
}

type siteKey struct {
	filePath string
	line     int
}

// siteCollector collects the sites of a function: the lines that a rename
// edits and that references list. One collector serves one request; each
// file is read and tokenized at most once.
type siteCollector struct {
	s       *Server
	sites   []renameSite
	seen    map[siteKey]int
	parsed  map[string]*parsedSource // nil: the file cannot be read
	skipped map[string]bool          // read, and cannot hold a site (sourceWith)
	files   map[string]*importScanFile
}

func newSiteCollector(s *Server) *siteCollector {
	return &siteCollector{s: s, seen: make(map[siteKey]int), parsed: make(map[string]*parsedSource),
		skipped: make(map[string]bool), files: make(map[string]*importScanFile)}
}

// isLibraryFile reports whether path is in the stdlib or in deps.
func (c *siteCollector) isLibraryFile(path string) bool {
	return c.s.isStdlibPath(path) || c.s.isDepsFile(path)
}

// add adds a site. A line can be a site for more than one reason; the flags
// are joined, and a use wins over a declaration for the kind.
func (c *siteCollector) add(site renameSite) {
	if c.isLibraryFile(site.filePath) {
		return
	}
	k := siteKey{site.filePath, site.line}
	if i, ok := c.seen[k]; ok {
		have := &c.sites[i]
		have.includeKeyword = have.includeKeyword || site.includeKeyword
		have.importCols = append(have.importCols, site.importCols...)
		have.fromIndex = have.fromIndex || site.fromIndex
		have.bareOK = have.bareOK || site.bareOK
		have.dynamicOK = have.dynamicOK || site.dynamicOK
		if have.localArities == nil {
			// The scan of the line knows the module's own arities; an index
			// row of the line does not.
			have.localArities = site.localArities
		}
		if have.ownArities == nil {
			have.ownArities = site.ownArities
		}
		if have.delegateAs == "" {
			have.delegateAs = site.delegateAs
		}
		if siteIsDeclaration(have.kind) && !siteIsDeclaration(site.kind) {
			have.kind = site.kind
		}
		return
	}
	c.seen[k] = len(c.sites)
	c.sites = append(c.sites, site)
}

func newParsedSource(text string) *parsedSource {
	src := []byte(text)
	res := parser.TokenizeFull(src)
	return &parsedSource{
		text: text, src: src, tokens: res.Tokens, lineStarts: res.LineStarts,
		interp: res.Interp, interpSpans: res.InterpSpans,
	}
}

// source returns the text and tokens of path, or nil when it cannot be read.
func (c *siteCollector) source(path string) *parsedSource {
	if p, ok := c.parsed[path]; ok {
		return p
	}
	var p *parsedSource
	if text, _, ok := c.s.readFileText(path); ok {
		p = newParsedSource(text)
	}
	c.parsed[path] = p
	return p
}

// sourceWith returns the source of path when its text can hold a site of
// name in a file that imports the module (mayHoldImportSite), and nil
// otherwise, without tokenizing a file that cannot. readable is false when
// the file cannot be read.
func (c *siteCollector) sourceWith(path, name string) (p *parsedSource, readable bool) {
	if p, ok := c.parsed[path]; ok {
		if p == nil {
			return nil, false
		}
		if !mayHoldImportSite(p.text, name) {
			return nil, true
		}
		return p, true
	}
	if c.skipped[path] {
		return nil, true
	}
	text, _, ok := c.s.readFileText(path)
	if !ok {
		c.parsed[path] = nil
		return nil, false
	}
	if !mayHoldImportSite(text, name) {
		return nil, true
	}
	return c.source(path), true
}

// prefetch reads the files in parallel and tokenizes the ones that can hold
// a site of name (see sourceWith), so that the scan of many importing files
// does not read and tokenize them one at a time.
func (c *siteCollector) prefetch(paths []string, name string) {
	var todo []string
	for _, p := range paths {
		if _, done := c.parsed[p]; !done && !c.skipped[p] {
			todo = append(todo, p)
		}
	}
	if len(todo) < 2 {
		return
	}
	results := make([]*parsedSource, len(todo))
	readable := make([]bool, len(todo))
	failed := parallel(len(todo), func(i int) error {
		text, _, ok := c.s.readFileText(todo[i])
		if !ok {
			return nil
		}
		if !mayHoldImportSite(text, name) {
			readable[i] = true
			return nil
		}
		results[i] = newParsedSource(text)
		readable[i] = true
		return nil
	})
	for i, err := range failed {
		if err != nil {
			// A file whose read or tokens panicked counts as unread: the
			// rename reports it instead of leaving its sites out.
			readable[i], results[i] = false, nil
		}
	}
	for i, path := range todo {
		switch {
		case !readable[i]:
			c.parsed[path] = nil
		case results[i] == nil:
			c.skipped[path] = true
		default:
			c.parsed[path] = results[i]
		}
	}
}

// mayHoldImportSite only rejects impossible names. Deciding whether the
// occurrence is a call, capture or import key belongs to the token walker.
func mayHoldImportSite(text, name string) bool {
	for from := 0; from < len(text); {
		j := strings.Index(text[from:], name)
		if j < 0 {
			return false
		}
		start := from + j
		end := start + len(name)
		from = start + 1
		if start > 0 && (isIdentByte(text[start-1]) || text[start-1] == '.' && (start < 2 || text[start-2] != '.')) {
			continue
		}
		if end < len(text) && (isIdentByte(text[end]) || text[end] == '?' || text[end] == '!') {
			continue
		}
		return true
	}
	return false
}

func isIdentByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// kindAt is siteCall, or siteTypespec when the line of p is in a typespec.
func kindAt(p *parsedSource, line int) string {
	if p != nil && p.inTypespec(line) {
		return siteTypespec
	}
	return siteCall
}

// collect adds the sites of module.functionName: its definitions, the
// references the index has, the calls through a module whose __using__
// imports the module, the __MODULE__ calls, @spec, @callback, and
// defoverridable lines, the bare calls in the module, and the import keys and
// bare calls in the files that import it. injectors, when not nil, are the
// modules whose __using__ imports the module; nil looks them up.
func (c *siteCollector) collect(module, functionName string, injectors []string) error {
	s := c.s
	defResults, err := s.store.LookupFunction(module, functionName)
	if err != nil {
		return fmt.Errorf("cannot rename %s.%s: the index query failed (%v). Rename again", module, functionName, err)
	}
	defFilePaths := make(map[string]bool)
	ownArities := make(map[int]bool)
	for _, r := range defResults {
		switch r.Kind {
		case "type", "typep", "opaque":
			// A type of the same name (`@type run`) is not the function.
			continue
		}
		defFilePaths[r.FilePath] = true
		ownArities[r.Arity] = true
		site := renameSite{module: module, filePath: r.FilePath, line: r.Line, fromIndex: true, bareOK: true, kind: siteDefinition}
		if r.Kind == "defdelegate" && r.DelegateTo != "" && r.DelegateAs == "" {
			// The facade itself: without as:, it forwards to its own name.
			site.delegateAs = functionName
		}
		c.add(site)
	}
	// An unqualified call on a line of a file that imports the module is the
	// module's function, except in a module that defines a function of the
	// same name itself (the importing module, or another module of the
	// file). The module at the line comes from the file's tokens, with
	// do/end matching; the modules that define the name come from one
	// query (see the import scan below).
	// inModule reports whether a line of a definition file is inside the
	// module itself. A nested or a sibling module does not see the module's
	// functions unqualified, whatever it defines. A file that cannot be
	// tokenized keeps the line.
	inModule := func(path string, line int) bool {
		if !defFilePaths[path] {
			return false
		}
		p := c.source(path)
		if p == nil {
			return true
		}
		enclosing := p.moduleAt(line)
		return enclosing == "" || enclosing == module
	}

	// Files that import the module: an unqualified call there can be the
	// imported function. A failed query leaves the set empty, which only
	// keeps unqualified calls on lines with another call of the same name.
	importRefs, _ := s.store.LookupReferences(module, "")
	// An import can name the alias that a use injected into the consumer.
	// Keep the original import line so it goes through the same scope scan.
	for _, r := range s.withInjectedAliasReferences(module, "", importRefs, nil) {
		if r.Kind == "import" {
			importRefs = append(importRefs, r)
		}
	}
	importFiles := make(map[string]int) // any indexed import line, for unreadable files
	for _, r := range importRefs {
		if r.Kind == "import" {
			importFiles[r.FilePath] = r.Line
		}
	}

	// An unrestricted import can produce an index row for every possible
	// provider. Only the scoped scan below can authorize a bare imported
	// call for editing. A qualified call can still use the indexed line.
	refResults, err := s.store.LookupReferences(module, functionName)
	if err != nil {
		return fmt.Errorf("cannot rename %s.%s: the index query failed (%v). Rename again", module, functionName, err)
	}
	refResults = s.filterOverriddenDirectCallRefs(module, functionName, refResults)
	for _, r := range s.withInjectedAliasReferences(module, functionName, importRefs, refResults) {
		if _, imported := parser.ImportFilterForRef(r.Kind); imported || r.Kind == parser.RefCallUsing || r.Kind == "alias" || r.Kind == "use" {
			continue
		}
		c.add(renameSite{module: module, filePath: r.FilePath, line: r.Line, fromIndex: true,
			bareOK: inModule(r.FilePath, r.Line), kind: r.Kind})
	}

	// A use row identifies candidate consumers. Validate individual
	// calls before editing, including when two providers share one line.
	if injectors == nil {
		injectors = s.findModulesWhoseUsingImports(module)
	}

	var requiredUsers map[string][]store.ReferenceResult
	for _, mod := range injectors {
		users, err := s.store.LookupReferences(mod, "")
		if err != nil {
			return fmt.Errorf("cannot check imports through %s: %w", mod, err)
		}
		users = s.withInjectedAliasReferences(mod, "", users, users)
		for _, r := range users {
			if r.Kind == "use" {
				importFiles[r.FilePath] = r.Line
			}
		}
		entry := s.cachedUsing(mod)
		if entry == nil {
			continue
		}
		for _, body := range entry.bodies() {
			for _, imp := range body.imports {
				if !imp.unquoted || !slices.ContainsFunc(imp.filter.Keys, func(k parser.ImportKey) bool { return k.Name == functionName }) {
					continue
				}
				provider := imp.keyModule()
				if imp.binding != nil {
					if provider == "" {
						if requiredUsers == nil {
							requiredUsers = make(map[string][]store.ReferenceResult)
						}
						requiredUsers[mod] = users
						importFiles[entry.filePath] = imp.filter.Keys[0].Line
						continue
					}
					if _, shared := c.importKeyProvider(mod, module, imp.binding, users); shared {
						return c.sharedKeyRefusal(module, functionName, mod)
					}
				}
				if provider == module {
					importFiles[entry.filePath] = imp.filter.Keys[0].Line
				}
			}
		}
	}

	// Scan definition files for @spec/@callback lines and bare intra-module calls
	// (none of these are indexed in the store). A definition file that cannot
	// be read is caught by planTextEdits, because its definitions are sites.
	specPrefix := "@spec " + functionName
	callbackPrefix := "@callback " + functionName
	for filePath := range defFilePaths {
		p := c.source(filePath)
		if p == nil {
			continue
		}
		// __MODULE__.function calls, which the index does not list; only in
		// code (also in #{}), never in a string or a comment. siteColumns
		// resolves __MODULE__.
		for _, line := range selfCallLines(p, functionName) {
			c.add(renameSite{module: module, filePath: filePath, line: line, kind: siteCall})
		}
		// `defoverridable name: 2` keeps the name of the function.
		for _, line := range keywordListLines(p, "defoverridable", functionName) {
			c.add(renameSite{module: module, filePath: filePath, line: line, includeKeyword: true, kind: siteDefoverridable})
		}
		// @spec and @callback lines
		for i, line := range strings.Split(p.text, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, specPrefix) {
				rest := trimmed[len(specPrefix):]
				if len(rest) == 0 || rest[0] == '(' || rest[0] == ' ' || rest[0] == '\t' {
					c.add(renameSite{module: module, filePath: filePath, line: i + 1, bareOK: inModule(filePath, i+1), kind: siteSpec})
				}
			}
			if strings.HasPrefix(trimmed, callbackPrefix) {
				rest := trimmed[len(callbackPrefix):]
				if len(rest) == 0 || rest[0] == '(' || rest[0] == ' ' || rest[0] == '\t' {
					c.add(renameSite{module: module, filePath: filePath, line: i + 1, bareOK: inModule(filePath, i+1), kind: siteSpec})
				}
			}
		}
		// Bare calls and captures: functionName(...), |> functionName,
		// &functionName/1. Only the ones of the module: a nested module in
		// the same file can have its own function of the same name.
		for _, lineNum := range findBareCallLines(p.src, p.tokens, p.interp, p.interpSpans, functionName) {
			if inModule(filePath, lineNum) {
				c.add(renameSite{module: module, filePath: filePath, line: lineNum, bareOK: true, kind: kindAt(p, lineNum), ownArities: ownArities})
			}
		}
	}

	// Scan the files that import the module: `import Module, only:
	// [functionName: N]` lines, and the unqualified calls and captures,
	// which the index does not list. An import whose only: list leaves the
	// function out, or whose except: list names it, does not bring it in. A
	// file whose text does not spell the name holds neither, and is not
	// tokenized. Files in the stdlib and in deps are not scanned: a rename
	// cannot edit them, and references list only their indexed sites.
	for path := range importFiles {
		if c.isLibraryFile(path) {
			delete(importFiles, path)
		}
	}
	scanPaths := make([]string, 0, len(importFiles))
	for path := range importFiles {
		scanPaths = append(scanPaths, path)
	}
	c.prefetch(scanPaths, functionName)
	importScan := make(map[string]*importScanFile)
	type allowedImport struct {
		scope   scopedImport
		arities map[int]bool
		enabled bool
	}
	allowed := make(map[string][]allowedImport)
	// Index results identify the files to read. Walk their actual directives
	// once in source order: an injected alias and the full name can refer to
	// the same provider, and several imports can occupy the same line.
	for path, line := range importFiles {
		f, readable := c.importFile(path, functionName)
		if !readable {
			c.add(renameSite{module: module, filePath: path, line: line, includeKeyword: true, fromIndex: true, kind: "import"})
		}
		if f == nil {
			continue
		}
		for _, imp := range f.directives {
			if key := imp.dynamicKey; key != nil {
				users, ok := requiredUsers[key.owner]
				if !ok || !slices.ContainsFunc(imp.opts.Keys, func(k parser.ImportKey) bool { return k.Name == functionName }) {
					continue
				}
				provider, shared := c.importKeyProvider(key.owner, module, key.binding, users)
				if shared {
					return c.sharedKeyRefusal(module, functionName, key.owner)
				}
				if provider != module {
					continue
				}
			} else if imp.module != module {
				continue
			}
			kind := siteImportOnly
			if imp.opts.Kind == "except" {
				kind = siteImportExcept
			}
			for _, key := range imp.opts.Keys {
				if key.Name == functionName {
					col := key.Offset - f.p.lineStarts[key.Line-1]
					c.add(renameSite{module: module, filePath: path, line: key.Line, importCols: []int{col}, kind: kind})
				}
			}
		}
		for _, imp := range f.imports {
			if imp.module != module {
				continue
			}
			opts := imp.filter
			var arities map[int]bool
			for _, def := range defResults {
				a := def.Arity
				if ownArities[a] && parser.IsFunctionKind(def.Kind) && opts.AllowsKind(def.Kind) && opts.Allows(functionName, a) {
					if len(ownArities) == 1 {
						arities = ownArities
						break
					}
					if arities == nil {
						arities = make(map[int]bool)
					}
					arities[a] = true
				}
			}
			enabled := arities != nil || len(ownArities) == 0 && opts.Allows(functionName, -1)
			if enabled {
				importScan[path] = f
			}
			// Keep exclusions too. A later import can clear an earlier one.
			allowed[path] = append(allowed[path], allowedImport{imp, arities, enabled})
		}
	}
	type bareHit struct {
		path string
		col  int
		bareCallHit
	}
	var hits []bareHit
	enclosingSet := map[string]bool{}
	for filePath, f := range importScan {
		for _, h := range f.callsOf(functionName) {
			visible := false
			var arities map[int]bool
			// The innermost, most recent binding wins.
			for _, imp := range slices.Backward(allowed[filePath]) {
				if imp.scope.inScope(h.offset) {
					visible, arities = imp.enabled, imp.arities
					break
				}
			}
			if !visible || arities != nil && h.arity >= 0 && !arities[h.arity] {
				continue
			}
			hits = append(hits, bareHit{filePath, h.offset - f.p.lineStarts[h.line-1], h})
			if h.module != "" && h.module != module {
				enclosingSet[h.module] = true
			}
		}
	}
	// A module that defines a function of the name itself calls its own
	// function with those arities: on its lines, only the calls of another
	// arity are the imported function (renameSite.localArities).
	var local map[string]map[int]bool
	if len(enclosingSet) > 0 {
		mods := make([]string, 0, len(enclosingSet))
		for m := range enclosingSet {
			mods = append(mods, m)
		}
		// A failed query keeps every call, as an unreadable file does.
		local, _ = s.store.ModuleArities(functionName, mods)
	}
	for _, h := range hits {
		kind := siteCall
		if h.typespec {
			kind = siteTypespec
		}
		// Never authorize the entire line just because one call is imported.
		site := renameSite{module: module, filePath: h.path, line: h.line, importCols: []int{h.col}, kind: kind}
		if h.module != module {
			site.localArities = local[h.module]
		}
		c.add(site)
	}
	return nil
}

func (c *siteCollector) sharedKeyRefusal(module, name, injector string) error {
	return c.s.renameRefusal(fmt.Sprintf("Dexter: cannot rename %s.%s because a shared import in %s names the same function on multiple modules.", module, name, injector))
}

// A literal key is shared by the default and all consumers. Return its
// unique provider, or flag an unsafe rename if the target is among them.
func (c *siteCollector) importKeyProvider(injector, target string, binding *optBinding, users []store.ReferenceResult) (string, bool) {
	provider, _ := bindingModule(*binding, nil)
	matched := provider == target
	ambiguous := false
	var last string
	for _, user := range users {
		if user.Kind != "use" || last == user.FilePath {
			continue
		}
		last = user.FilePath
		p := c.source(last)
		if p == nil {
			ambiguous = true
			continue
		}
		for _, d := range scopedImports(p.src, p.tokens, 0, c.s) {
			if d.use == nil || d.use.Module != injector {
				continue
			}
			mod, ok := bindingModule(*binding, d.use.Opts)
			if !ok || provider != "" && mod != provider {
				ambiguous = true
			}
			if provider == "" {
				provider = mod
			}
			matched = matched || mod == target
			if ambiguous && matched {
				return "", true
			}
		}
	}
	if ambiguous {
		return "", matched
	}
	return provider, false
}
