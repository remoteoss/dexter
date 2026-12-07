package lsp

import (
	"bytes"
	"context"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/remoteoss/dexter/internal/parser"
	"github.com/remoteoss/dexter/internal/store"
)

// UnusedOptions configures UnusedFunctions.
type UnusedOptions struct {
	Context context.Context
	// Ignore holds patterns of path.Match against "Module.function": a
	// function that matches one is not reported. "MyApp.Scripts.*" ignores a
	// namespace, "*.run" a function name.
	Ignore []string
	// Path limits the report to the functions defined in this file or under
	// this directory (absolute). Empty means the whole project.
	Path string
}

// UnusedFunction is one public function that no code outside tests calls.
type UnusedFunction struct {
	Module   string `json:"module"`
	Function string `json:"function"`
	Arities  []int  `json:"arities"`
	FilePath string `json:"file"`
	Line     int    `json:"line"`
	// TestFiles are the test files that refer to it, sorted; empty when
	// nothing refers to it.
	TestFiles []string `json:"testFiles,omitempty"`
}

// UnusedReport is the result of UnusedFunctions.
type UnusedReport struct {
	// TestOnly are the functions that only tests call.
	TestOnly []UnusedFunction `json:"testOnly"`
	// Unreferenced are the functions that nothing in the index calls.
	Unreferenced []UnusedFunction `json:"unreferenced"`
	// Ignored counts the functions that an Ignore pattern hid.
	Ignored int           `json:"ignored"`
	Elapsed time.Duration `json:"elapsedNs"`
}

// fileClass sorts indexed files for the report.
type fileClass uint8

const (
	fileOther   fileClass = iota // stdlib, dependencies, other projects
	fileProject                  // project source that is not a test
	fileTest                     // a test, or a test helper under test/
)

func (s *Server) classifyFile(p string) fileClass {
	rel, err := filepath.Rel(s.projectRoot, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fileOther
	}
	segments := strings.Split(filepath.ToSlash(rel), "/")
	test := strings.HasSuffix(p, "_test.exs")
	for _, seg := range segments[:len(segments)-1] {
		switch seg {
		case "deps", "_build", "node_modules":
			return fileOther
		case "test":
			test = true
		}
	}
	if test {
		return fileTest
	}
	return fileProject
}

type unusedKey struct{ module, function string }

type unusedArity struct {
	name  string
	arity int
}

type unusedCandidate struct {
	key       unusedKey
	arities   []int
	line      int
	fileID    int64
	testFiles map[int64]struct{}
}

// UnusedFunctions finds the public functions of the project that no code
// outside tests calls. The index does not record every call: it misses bare
// calls inside the defining module, calls through a module held in a
// variable, and calls that macros generate. So a function is reported only
// when none of these checks finds a caller:
//
//   - a reference in the index from a file that is not a test;
//   - a call through a defdelegate that is called outside tests;
//   - a callback of a behaviour that the module uses or names in @behaviour,
//     through the use chain, or a callback of the project with the same name
//     and arity (an implementation that config or Mox selects);
//   - a bare call in its own file, outside its own body;
//   - a bare call of the name in a module that the file uses (code that a
//     __using__ quote injects), or a definition of the name there (an
//     override of an injected function);
//   - any callback with the same name and arity, when a module in the use
//     chain does `use unquote(mod)`;
//   - the atom :name in a file that refers to the module ({Mod, :name},
//     apply/3);
//   - three or more modules of one namespace that define the same name and
//     arity, all unused (a family that is called through a variable).
//
// The result is a starting point: it can still list a function that only
// dynamic code calls.
func (s *Server) UnusedFunctions(opts UnusedOptions) (*UnusedReport, error) {
	start := time.Now()
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}

	files, err := s.store.AllFiles(ctx)
	if err != nil {
		return nil, err
	}
	paths := make(map[int64]string, len(files))
	classes := make(map[int64]fileClass, len(files))
	for _, f := range files {
		paths[f.ID] = f.Path
		classes[f.ID] = s.classifyFile(f.Path)
	}

	defs, err := s.store.ReportDefinitions(ctx)
	if err != nil {
		return nil, err
	}

	moduleFile := make(map[string]int64)
	usingModules := make(map[string]struct{})
	implInFile := make(map[unusedKey]struct{}) // protocol module + file of a defimpl, keyed by (protocol, file path)
	callbacks := make(map[string]map[unusedArity]struct{})
	projectCallbacks := make(map[unusedArity]struct{})
	anyCallbacks := make(map[unusedArity]struct{})
	delegators := make(map[unusedKey][]unusedKey) // target → the delegates that forward to it
	for _, d := range defs {
		if d.Function == "__using__" {
			usingModules[d.Module] = struct{}{}
			continue
		}
		switch d.Kind {
		case "module":
			if _, ok := moduleFile[d.Module]; !ok {
				moduleFile[d.Module] = d.FileID
			}
		case "defimpl":
			implInFile[unusedKey{d.Module, paths[d.FileID]}] = struct{}{}
		case "callback", "macrocallback":
			set := callbacks[d.Module]
			if set == nil {
				set = make(map[unusedArity]struct{})
				callbacks[d.Module] = set
			}
			set[unusedArity{d.Function, d.Arity}] = struct{}{}
			anyCallbacks[unusedArity{d.Function, d.Arity}] = struct{}{}
			if classes[d.FileID] != fileOther {
				projectCallbacks[unusedArity{d.Function, d.Arity}] = struct{}{}
			}
		case "defdelegate":
			if d.DelegateTo == "" {
				continue
			}
			target := d.Function
			if d.DelegateAs != "" {
				target = d.DelegateAs
			}
			k := unusedKey{d.DelegateTo, target}
			delegators[k] = append(delegators[k], unusedKey{d.Module, d.Function})
		}
	}

	cands := make(map[unusedKey]*unusedCandidate)
	modules := make(map[string]struct{})
	for _, d := range defs {
		if d.Kind != "def" || classes[d.FileID] != fileProject || d.Function == "" {
			continue
		}
		if opts.Path != "" && !withinPath(paths[d.FileID], opts.Path) {
			continue
		}
		if _, ok := implInFile[unusedKey{d.Module, paths[d.FileID]}]; ok {
			continue
		}
		k := unusedKey{d.Module, d.Function}
		c := cands[k]
		if c == nil {
			c = &unusedCandidate{key: k, line: d.Line, fileID: d.FileID}
			cands[k] = c
			modules[d.Module] = struct{}{}
		}
		if !containsInt(c.arities, d.Arity) {
			c.arities = append(c.arities, d.Arity)
		}
		if d.Line < c.line && d.FileID == c.fileID {
			c.line = d.Line
		}
	}

	stmt, err := s.store.PrepareModuleRefs(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()

	// moduleFiles keeps, for each module with candidates, the project files
	// outside tests that refer to the module itself: the atom check reads
	// them.
	moduleFiles := make(map[string][]int64)
	for module := range modules {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		seen := make(map[int64]struct{})
		err := stmt.Refs(ctx, module, func(r store.ModuleRef) {
			class := classes[r.FileID]
			if r.Function == "" {
				if class == fileProject {
					if _, ok := seen[r.FileID]; !ok {
						seen[r.FileID] = struct{}{}
						moduleFiles[module] = append(moduleFiles[module], r.FileID)
					}
				}
				return
			}
			c := cands[unusedKey{module, r.Function}]
			if c == nil {
				return
			}
			if class == fileTest {
				if c.testFiles == nil {
					c.testFiles = make(map[int64]struct{})
				}
				c.testFiles[r.FileID] = struct{}{}
				return
			}
			delete(cands, c.key)
		})
		if err != nil {
			return nil, err
		}
	}

	// Delegates: the target is in use when one of its delegates is called
	// outside tests. A test that calls the delegate tests the target.
	delegateUse := make(map[string]map[string]*delegateRefs)
	for k, c := range cands {
		for _, del := range delegators[k] {
			du, err := s.delegateRefs(ctx, stmt, classes, delegateUse, del)
			if err != nil {
				return nil, err
			}
			if du.used {
				delete(cands, k)
				break
			}
			for id := range du.testFiles {
				if c.testFiles == nil {
					c.testFiles = make(map[int64]struct{})
				}
				c.testFiles[id] = struct{}{}
			}
		}
	}

	// Bare calls in the file that defines the function: the index does not
	// record them. Each file is read and tokenized at most once; a quick byte
	// search skips the files that cannot hold the name.
	scans := newScanCache()
	remaining := make([]*unusedCandidate, 0, len(cands))
	for _, c := range cands {
		remaining = append(remaining, c)
	}
	remaining, err = keepUnused(ctx, remaining, func(c *unusedCandidate) bool {
		sc := scans.get(paths[c.fileID], c.key.function)
		return sc != nil && sc.calledFromOutside(c.key.function, containsInt(c.arities, 0))
	})
	if err != nil {
		return nil, err
	}

	// Callbacks: a callback of the project with the same name and arity, or
	// of a module in the use chain of the file.
	chains, err := s.useChains(ctx, usingModules, callbacks, moduleFile)
	if err != nil {
		return nil, err
	}
	kept := remaining[:0]
	for _, c := range remaining {
		if hasArity(projectCallbacks, c.key.function, c.arities) {
			continue
		}
		callback := false
		for _, m := range chains.of(c.fileID) {
			if hasArity(callbacks[m], c.key.function, c.arities) {
				callback = true
				break
			}
		}
		if !callback {
			kept = append(kept, c)
		}
	}

	// Calls that a __using__ quote injects, and {Mod, :name} atoms.
	kept, err = keepUnused(ctx, kept, func(c *unusedCandidate) bool {
		return calledElsewhere(c, paths, chains, moduleFiles, moduleFile, scans, anyCallbacks)
	})
	if err != nil {
		return nil, err
	}

	// Families: three or more modules in one namespace with the same unused
	// name and arity are called through a variable.
	family := make(map[string]int)
	familyKey := func(c *unusedCandidate, arity int) string {
		parent := c.key.module
		if i := strings.LastIndexByte(parent, '.'); i >= 0 {
			parent = parent[:i]
		}
		return parent + "\x00" + c.key.function + "\x00" + strconv.Itoa(arity)
	}
	for _, c := range kept {
		for _, a := range c.arities {
			family[familyKey(c, a)]++
		}
	}

	report := &UnusedReport{}
	for _, c := range kept {
		inFamily := false
		for _, a := range c.arities {
			if family[familyKey(c, a)] >= 3 {
				inFamily = true
				break
			}
		}
		if inFamily {
			continue
		}
		if ignored(opts.Ignore, c.key.module+"."+c.key.function) {
			report.Ignored++
			continue
		}
		sort.Ints(c.arities)
		fn := UnusedFunction{
			Module:   c.key.module,
			Function: c.key.function,
			Arities:  c.arities,
			FilePath: paths[c.fileID],
			Line:     c.line,
		}
		for id := range c.testFiles {
			fn.TestFiles = append(fn.TestFiles, paths[id])
		}
		sort.Strings(fn.TestFiles)
		if len(fn.TestFiles) > 0 {
			report.TestOnly = append(report.TestOnly, fn)
		} else {
			report.Unreferenced = append(report.Unreferenced, fn)
		}
	}
	sortUnused(report.TestOnly)
	sortUnused(report.Unreferenced)
	report.Elapsed = time.Since(start)
	return report, nil
}

type delegateRefs struct {
	used      bool
	testFiles map[int64]struct{}
}

// delegateRefs returns how del is called. The references of a module are
// read once for all its functions: a facade module has many delegates.
func (s *Server) delegateRefs(ctx context.Context, stmt *store.ModuleRefsStmt, classes map[int64]fileClass, cache map[string]map[string]*delegateRefs, del unusedKey) (*delegateRefs, error) {
	fns, ok := cache[del.module]
	if !ok {
		fns = make(map[string]*delegateRefs)
		cache[del.module] = fns
		err := stmt.Refs(ctx, del.module, func(r store.ModuleRef) {
			if r.Function == "" {
				return
			}
			du := fns[r.Function]
			if du == nil {
				du = &delegateRefs{}
				fns[r.Function] = du
			}
			if classes[r.FileID] == fileTest {
				if du.testFiles == nil {
					du.testFiles = make(map[int64]struct{})
				}
				du.testFiles[r.FileID] = struct{}{}
				return
			}
			du.used = true
		})
		if err != nil {
			return nil, err
		}
	}
	if du := fns[del.function]; du != nil {
		return du, nil
	}
	return &delegateRefs{}, nil
}

// maxUseDepth bounds the use chain that useChains follows: a use of a module
// whose __using__ uses another, and so on.
const maxUseDepth = 4

// useChains holds, for each file, the modules that it uses or names in
// @behaviour, directly or through the __using__ of a module it uses.
type useChains struct {
	direct     map[int64][]string
	moduleFile map[string]int64
	mu         sync.Mutex
	memo       map[int64][]string
}

// useChains reads which files use the modules that matter here: those with
// callbacks and those with a __using__ macro. That is one indexed query per
// such module, not one per file.
func (s *Server) useChains(ctx context.Context, usingModules map[string]struct{}, callbacks map[string]map[unusedArity]struct{}, moduleFile map[string]int64) (*useChains, error) {
	u := &useChains{direct: make(map[int64][]string), moduleFile: moduleFile, memo: make(map[int64][]string)}
	seen := make(map[string]struct{}, len(usingModules)+len(callbacks))
	add := func(m string) error {
		if _, ok := seen[m]; ok {
			return nil
		}
		seen[m] = struct{}{}
		ids, err := s.store.ModuleUsers(ctx, m)
		for _, id := range ids {
			u.direct[id] = append(u.direct[id], m)
		}
		return err
	}
	for m := range usingModules {
		if err := add(m); err != nil {
			return nil, err
		}
	}
	for m := range callbacks {
		if err := add(m); err != nil {
			return nil, err
		}
	}
	return u, nil
}

// of returns the use chain of the file.
func (u *useChains) of(fileID int64) []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.chain(fileID, 0, map[int64]struct{}{})
}

func (u *useChains) chain(fileID int64, depth int, visiting map[int64]struct{}) []string {
	if c, ok := u.memo[fileID]; ok {
		return c
	}
	direct := u.direct[fileID]
	if depth >= maxUseDepth || len(direct) == 0 {
		return direct
	}
	if _, ok := visiting[fileID]; ok {
		return direct
	}
	visiting[fileID] = struct{}{}
	out := append([]string(nil), direct...)
	seen := make(map[string]struct{}, len(direct))
	for _, m := range direct {
		seen[m] = struct{}{}
	}
	for _, m := range direct {
		id, ok := u.moduleFile[m]
		if !ok || id == fileID {
			continue
		}
		for _, n := range u.chain(id, depth+1, visiting) {
			if _, ok := seen[n]; !ok {
				seen[n] = struct{}{}
				out = append(out, n)
			}
		}
	}
	delete(visiting, fileID)
	if depth == 0 {
		u.memo[fileID] = out
	}
	return out
}

// keepUnused runs used over the candidates in parallel and returns the ones
// for which it is false, in their order.
func keepUnused(ctx context.Context, cands []*unusedCandidate, used func(*unusedCandidate) bool) ([]*unusedCandidate, error) {
	marks := make([]bool, len(cands))
	var wg sync.WaitGroup
	next := make(chan int)
	for w := 0; w < runtime.GOMAXPROCS(0); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				marks[i] = used(cands[i])
			}
		}()
	}
	for i := range cands {
		if ctx.Err() != nil {
			break
		}
		next <- i
	}
	close(next)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	kept := cands[:0]
	for i, c := range cands {
		if !marks[i] {
			kept = append(kept, c)
		}
	}
	return kept, nil
}

// calledElsewhere reports whether a module that the file uses calls the name
// bare (code that its __using__ injects), or a file that refers to the
// module holds the atom :name ({Mod, :name}, apply/3).
func calledElsewhere(c *unusedCandidate, paths map[int64]string, chains *useChains, moduleFiles map[string][]int64, moduleFile map[string]int64, scans *scanCache, anyCallbacks map[unusedArity]struct{}) bool {
	name := c.key.function
	zeroArity := containsInt(c.arities, 0)
	maybeCallback := hasArity(anyCallbacks, name, c.arities)
	for _, m := range chains.of(c.fileID) {
		id, ok := moduleFile[m]
		if !ok {
			continue
		}
		// A module whose __using__ does `use unquote(mod)` brings behaviours
		// that the index cannot name: any callback with this name and arity
		// can be the one.
		if maybeCallback {
			if sc := scans.get(paths[id], "unquote"); sc != nil && sc.dynamicUse {
				return true
			}
		}
		if sc := scans.get(paths[id], name); sc != nil {
			if sc.calls(name, zeroArity) {
				return true
			}
			// An override of a function that the quote defines.
			if _, ok := sc.defined[name]; ok {
				return true
			}
		}
	}
	for _, id := range moduleFiles[c.key.module] {
		if id == c.fileID {
			continue
		}
		if sc := scans.get(paths[id], ":"+name); sc != nil && sc.hasAtom(name) {
			return true
		}
	}
	return false
}

// fileScan is what one tokenized file shows about the names it uses.
type fileScan struct {
	// called maps a name that is called bare (name(, |> name, &name/1,
	// __MODULE__.name) to the names of the defs whose bodies hold the calls.
	called map[string]map[string]struct{}
	// idents are all bare identifiers: a zero-arity call needs no parens.
	idents map[string]map[string]struct{}
	atoms  map[string]struct{}
	// defined are the names that a def, defdelegate, or defmacro head in the
	// file defines; in a __using__ quote, functions that a user can override.
	defined map[string]struct{}
	// dynamicUse is set when the file has `use unquote(...)`: the behaviours
	// of its users are not known.
	dynamicUse bool
}

// calledFromOutside reports whether name is called outside the bodies of its
// own clauses: a recursive call is not a use.
func (f *fileScan) calledFromOutside(name string, zeroArity bool) bool {
	if outside(f.called[name], name) {
		return true
	}
	return zeroArity && outside(f.idents[name], name)
}

func outside(holders map[string]struct{}, name string) bool {
	for h := range holders {
		if h != name {
			return true
		}
	}
	return false
}

func (f *fileScan) calls(name string, zeroArity bool) bool {
	if len(f.called[name]) > 0 {
		return true
	}
	return zeroArity && len(f.idents[name]) > 0
}

func (f *fileScan) hasAtom(name string) bool {
	_, ok := f.atoms[name]
	return ok
}

// scanCache reads each file once, and tokenizes it the first time that a
// byte search finds a needle in it. Get returns nil when the file cannot hold
// the needle, or cannot be read. A file keeps its source only until it is
// tokenized: the scan answers every later question.
type scanCache struct {
	mu      sync.Mutex
	entries map[string]*scanEntry
}

type scanEntry struct {
	mu     sync.Mutex
	loaded bool
	src    []byte
	scan   *fileScan
}

func newScanCache() *scanCache {
	return &scanCache{entries: make(map[string]*scanEntry)}
}

func (c *scanCache) get(p, needle string) *fileScan {
	c.mu.Lock()
	e, ok := c.entries[p]
	if !ok {
		e = &scanEntry{}
		c.entries[p] = e
	}
	c.mu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.loaded {
		e.loaded = true
		e.src, _ = os.ReadFile(p)
	}
	if e.scan != nil {
		return e.scan
	}
	if e.src == nil || !bytes.Contains(e.src, []byte(needle)) {
		return nil
	}
	e.scan = scanSource(e.src)
	e.src = nil
	return e.scan
}

func isDefKind(k parser.TokenKind) bool {
	switch k {
	case parser.TokDef, parser.TokDefp, parser.TokDefmacro, parser.TokDefmacrop,
		parser.TokDefguard, parser.TokDefguardp, parser.TokDefdelegate:
		return true
	}
	return false
}

func scanSource(src []byte) *fileScan {
	res := parser.TokenizeFull(src)
	toks := res.Tokens
	f := &fileScan{
		called:  make(map[string]map[string]struct{}),
		idents:  make(map[string]map[string]struct{}),
		atoms:   make(map[string]struct{}),
		defined: make(map[string]struct{}),
	}
	add := func(m map[string]map[string]struct{}, name, holder string) {
		set := m[name]
		if set == nil {
			set = make(map[string]struct{})
			m[name] = set
		}
		set[holder] = struct{}{}
	}
	// current is the name of the last def head: the body that a call is in,
	// near enough to tell a recursive call from a use.
	current := ""
	prev := -1 // index of the previous significant token
	// inDelegate is set from a defdelegate to the end of its statement: the
	// end of a line outside its brackets.
	inDelegate, delegateDepth := false, 0
	for i, t := range toks {
		switch t.Kind {
		case parser.TokEOL:
			if delegateDepth == 0 {
				inDelegate = false
			}
			continue
		case parser.TokComment:
			continue
		case parser.TokDefdelegate:
			inDelegate, delegateDepth = true, 0
		case parser.TokOpenParen, parser.TokOpenBracket:
			if inDelegate {
				delegateDepth++
			}
		case parser.TokCloseParen, parser.TokCloseBracket:
			if inDelegate && delegateDepth > 0 {
				delegateDepth--
			}
		case parser.TokAtom:
			// The as: atom of a defdelegate names the target, which the
			// delegate check follows: it is not a dynamic call.
			if inDelegate {
				break
			}
			a := src[t.Start:t.End]
			if len(a) > 1 {
				a = a[1:]
				if len(a) > 1 && a[0] == '"' && a[len(a)-1] == '"' {
					a = a[1 : len(a)-1]
				}
				f.atoms[string(a)] = struct{}{}
			}
		case parser.TokIdent:
			name := string(src[t.Start:t.End])
			pk := parser.TokEOF
			if prev >= 0 {
				pk = toks[prev].Kind
			}
			switch {
			case isDefKind(pk):
				current = name
				f.defined[name] = struct{}{}
			case pk == parser.TokUse && name == "unquote":
				f.dynamicUse = true
			case pk == parser.TokAttrSpec || pk == parser.TokAttrCallback:
			case pk == parser.TokDot:
				// A remote call. __MODULE__.name is a call of the file's own
				// module.
				if prev >= 1 {
					if q := prevSig(toks, prev-1); q >= 0 && toks[q].Kind == parser.TokModule && string(src[toks[q].Start:toks[q].End]) == "__MODULE__" {
						add(f.called, name, current)
					}
				}
			default:
				add(f.idents, name, current)
				isCall := pk == parser.TokPipe ||
					(pk == parser.TokOther && string(src[toks[prev].Start:toks[prev].End]) == "&") ||
					(i+1 < len(toks) && toks[i+1].Kind == parser.TokOpenParen && toks[i+1].Start == t.End)
				if isCall {
					add(f.called, name, current)
				}
			}
		}
		prev = i
	}
	// Code in #{} interpolations: identifiers only, which may be calls.
	for _, t := range res.Interp {
		if t.Kind == parser.TokIdent {
			name := string(src[t.Start:t.End])
			add(f.called, name, "")
			add(f.idents, name, "")
		}
	}
	return f
}

func prevSig(toks []parser.Token, i int) int {
	for i >= 0 && (toks[i].Kind == parser.TokEOL || toks[i].Kind == parser.TokComment) {
		i--
	}
	return i
}

func withinPath(p, root string) bool {
	if p == root {
		return true
	}
	root = strings.TrimSuffix(root, string(os.PathSeparator))
	return strings.HasPrefix(p, root+string(os.PathSeparator))
}

func hasArity(set map[unusedArity]struct{}, name string, arities []int) bool {
	if len(set) == 0 {
		return false
	}
	for _, a := range arities {
		if _, ok := set[unusedArity{name, a}]; ok {
			return true
		}
	}
	return false
}

func containsInt(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func ignored(patterns []string, name string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}

func sortUnused(fns []UnusedFunction) {
	sort.Slice(fns, func(i, j int) bool {
		if fns[i].FilePath != fns[j].FilePath {
			return fns[i].FilePath < fns[j].FilePath
		}
		return fns[i].Line < fns[j].Line
	})
}
