package lsp

import (
	"cmp"
	"iter"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/remoteoss/dexter/internal/beam"
	"github.com/remoteoss/dexter/internal/parser"
	"github.com/remoteoss/dexter/internal/store"
)

// Caller is the code that holds a reference: a function, or, for a reference
// outside every def (a `test "..." do` block, a `schema "x" do` block, the
// module body), that block or the module.
type Caller struct {
	Module   string
	Function string // empty when the reference is outside every def
	Arity    int
	Line     int    // line of the def, or of the block, or of the module
	Block    string // `test "name"` for a reference in a macro call block; empty otherwise
}

// Name renders the caller as Module.function/arity, Module test "name", or the
// module alone.
func (c Caller) Name() string {
	switch {
	case c.Function != "":
		return c.Module + "." + c.Function + "/" + strconv.Itoa(c.Arity)
	case c.Block != "":
		if c.Module == "" {
			return c.Block
		}
		return c.Module + " " + c.Block
	default:
		return c.Module
	}
}

// CallerResolver finds the caller of reference lines. It reads and tokenizes
// each file at most once, so one resolver serves one request.
type CallerResolver struct {
	s      *Server
	files  map[string]*fileCallers
	quoted []store.LookupResult // selected injected declaration, not the injector's own export
	shared *sharedCallTarget
}

type lineSpan struct {
	start, end int // 1-based, inclusive
	label      string
}

type fileCallers struct {
	defs       []lineSpan             // def bodies, outermost
	blocks     []lineSpan             // macro call blocks outside defs, outermost first
	shared     map[int][]sharedClause // calls in declarations sharing a line
	sharedFile *TokenizedFile         // only retained for those rare files, to resolve bare calls at query time
}

// NewCallerResolver returns a resolver for one request.
func (s *Server) NewCallerResolver() *CallerResolver {
	return &CallerResolver{s: s, files: make(map[string]*fileCallers)}
}

// CallerAt returns the caller of a reference at line (1-based) in filePath.
func (r *CallerResolver) CallerAt(filePath string, line int) Caller {
	return r.callerAt(r.file(filePath), filePath, line)
}

// CallersOf distinguishes callers when multiple declarations share one
// reference line. The index stores one reference per name and line.
func (r *CallerResolver) CallersOf(filePath string, line int, module, name string, arity int, known bool) []Caller {
	fc := r.file(filePath)
	if fc != nil && len(fc.shared[line]) > 0 {
		tf := fc.sharedFile
		enclosing := extractEnclosingModuleFromTokens(tf.source, tf.tokens, line-1)
		if !known {
			arity = -1
		}
		target := r.sharedTarget(callTarget{module, name, arity})
		var callers []Caller
		// A defdelegate is itself a caller, even when a neighboring
		// declaration calls the same target on the same line.
		for _, d := range target.delegates {
			if d.Line == line && d.FilePath == filePath {
				callers = append(callers, Caller{Module: d.Module, Function: d.Function, Arity: d.Arity, Line: line})
			}
		}
		var quotes quoteSpans
		for _, clause := range fc.shared[line] {
			for _, call := range clause.calls {
				same := call.function == name && (!known || call.arity < 0 || target.family[call.arity])
				if !same && !target.hasDelegate("", call.callTarget) {
					continue
				}
				// Resolve the written name, even for an imported facade
				// whose `as:` option renames the forwarded function.
				var origin bindingMatch
				if call.written != "" {
					aliases := r.s.aliasesAt(tf, line-1, call.offset-tf.lineStarts[line-1])
					origin.module = parser.ResolveModuleRef(call.written, aliases, enclosing)
				} else {
					origin.module, origin.rows, origin.quoted = r.s.resolveBareFunctionInScope(filePath, tf, &quotes, enclosing, nil, line-1, call.offset, call.function, call.arity)
					if origin.module == "" {
						origin.module = enclosing
					}
				}
				if r.sharedCallMatchesTarget(origin, call, same) {
					caller := clause.caller
					caller.Module = enclosing
					if !slices.Contains(callers, caller) {
						callers = append(callers, caller)
					}
					break
				}
			}
		}
		if len(callers) > 0 {
			return callers
		}
	}
	return []Caller{r.callerAt(fc, filePath, line)}
}

type sharedCallTarget struct {
	callTarget
	family    map[int]bool
	delegates []delegateHead
}

// Share the same arity and forwarding rules as the reference search. Look
// up the target once, not every unrelated name on every shared line.
func (r *CallerResolver) sharedTarget(k callTarget) *sharedCallTarget {
	if r.shared != nil && r.shared.callTarget == k {
		return r.shared
	}
	t := &sharedCallTarget{callTarget: k}
	if k.arity >= 0 {
		if len(r.quoted) > 0 {
			q := r.quoted[0]
			defs := r.s.quotedDeclaration(k.module, k.function, q.FilePath, q.Line, -1)
			t.family, _ = declarationArities(defs, k.function, k.arity)
		} else {
			t.family, _ = r.s.aritySet(k.module, k.function, k.arity)
		}
	}
	if r.s.followDelegates && len(r.quoted) == 0 {
		entries, _ := r.s.store.LookupDelegatesTo(k.module, k.function)
		t.delegates = slices.DeleteFunc(delegateHeads(entries), func(d delegateHead) bool {
			return t.family != nil && !t.family[d.Arity]
		})
	}
	r.shared = t
	return t
}

// Before resolving a bare call, an empty module checks just the name and arity.
func (t *sharedCallTarget) hasDelegate(module string, call callTarget) bool {
	for _, d := range t.delegates {
		if d.Function == call.function && (call.arity < 0 || d.arities[call.arity]) && (module == "" || d.Module == module) {
			return true
		}
	}
	return false
}

func (r *CallerResolver) sharedCallMatchesTarget(origin bindingMatch, call clauseCall, same bool) bool {
	if origin.module == "" {
		return false
	}
	if len(r.quoted) > 0 {
		// A consumer's injected function and the injector's own export
		// can have the same name and arity. Match the selected quote.
		if !origin.quoted {
			if call.written == "" {
				return false
			}
			direct, _ := r.s.store.LookupFunction(origin.module, call.function)
			if hasDirectCallable(direct, call.arity, call.arity >= 0) {
				return false
			}
			origin.module, origin.rows = r.s.lookupQuotedThroughUseOf(origin.module, call.function, call.arity)
		}
		q := r.quoted[0]
		return origin.module == r.shared.module && len(origin.rows) > 0 && origin.rows[0].FilePath == q.FilePath && origin.rows[0].Line == q.Line
	}
	return !origin.quoted && (same && origin.module == r.shared.module || r.shared.hasDelegate(origin.module, call.callTarget))
}

func (r *CallerResolver) callerAt(fc *fileCallers, filePath string, line int) Caller {
	if fc != nil {
		for _, d := range fc.defs {
			if line >= d.start && line <= d.end {
				if mod, fn, arity, defLine, ok := r.s.store.LookupEnclosingFunction(filePath, line); ok && defLine >= d.start {
					return Caller{Module: mod, Function: fn, Arity: arity, Line: defLine}
				}
				break
			}
		}
		var block *lineSpan
		for i := range fc.blocks {
			b := &fc.blocks[i]
			if line >= b.start && line <= b.end && (block == nil || b.start >= block.start) {
				block = b
			}
		}
		if block != nil {
			return Caller{Module: r.s.store.LookupEnclosingModule(filePath, line), Line: block.start, Block: block.label}
		}
	} else if mod, fn, arity, defLine, ok := r.s.store.LookupEnclosingFunction(filePath, line); ok {
		// The file could not be read: the nearest def is the best guess.
		return Caller{Module: mod, Function: fn, Arity: arity, Line: defLine}
	}
	mod := r.s.store.LookupEnclosingModule(filePath, line)
	modLine := line
	if results, err := r.s.store.LookupModule(mod); err == nil {
		for _, m := range results {
			if m.FilePath == filePath && m.Line <= line {
				modLine = m.Line
			}
		}
	}
	return Caller{Module: mod, Line: modLine}
}

func (r *CallerResolver) file(filePath string) *fileCallers {
	if fc, ok := r.files[filePath]; ok {
		return fc
	}
	// The index lines are the lines on disk, so the spans come from the disk
	// too, not from an editor buffer with unsaved changes.
	fc := callerSpans.get(filePath)
	r.files[filePath] = fc
	return fc
}

// callerSpanCache keeps the spans of recently read files, checked by size and
// mtime, so that a repeated call hierarchy or references request does not
// tokenize the same files again.
type callerSpanCache struct {
	mu      sync.Mutex
	entries map[string]callerSpanEntry
}

type callerSpanEntry struct {
	size  int64
	mtime int64
	spans *fileCallers
}

const maxCallerSpanFiles = 2048

var callerSpans = &callerSpanCache{entries: make(map[string]callerSpanEntry)}

func (c *callerSpanCache) get(filePath string) *fileCallers {
	info, err := os.Stat(filePath)
	if err != nil {
		return nil
	}
	size, mtime := info.Size(), info.ModTime().UnixNano()
	c.mu.Lock()
	if e, ok := c.entries[filePath]; ok && e.size == size && e.mtime == mtime {
		c.mu.Unlock()
		return e.spans
	}
	c.mu.Unlock()
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil
	}
	spans := scanCallerSpans(data)
	c.mu.Lock()
	if len(c.entries) >= maxCallerSpanFiles {
		c.entries = make(map[string]callerSpanEntry)
	}
	c.entries[filePath] = callerSpanEntry{size: size, mtime: mtime, spans: spans}
	c.mu.Unlock()
	return spans
}

// blockFlowKeywords open do-blocks that are control flow, not a named block.
var blockFlowKeywords = map[string]bool{
	"if": true, "unless": true, "case": true, "cond": true, "with": true, "for": true,
	"try": true, "receive": true, "quote": true,
}

type callTarget struct {
	module, function string
	arity            int
}

type clauseCall struct {
	callTarget
	offset  int
	written string // resolve injected aliases per workspace, never in the shared file cache
}

type sharedClause struct {
	caller   Caller
	minArity int
	calls    []clauseCall
}

func (c *sharedClause) contains(target callTarget) bool {
	return slices.ContainsFunc(c.calls, func(call clauseCall) bool { return call.callTarget == target })
}

func clauseCaller(tf *TokenizedFile, start int) (caller Caller, minArity int) {
	source, tokens := tf.source, tf.tokens
	name, idx, ok := parser.StaticDeclarationName(source, tokens, len(tokens), start)
	if !ok {
		return Caller{}, 0
	}
	arity, defaults, _, _ := parser.CollectDeclarationParams(source, tokens, len(tokens), idx+1)
	return Caller{Function: name, Arity: arity, Line: tokens[start].Line}, arity - defaults
}

// Read only the calls on the shared line within this declaration. The
// declaration may have started earlier. Keep that line for navigation.
func clauseCalls(tf *TokenizedFile, start, end, line int) sharedClause {
	source, tokens := tf.source, tf.tokens
	caller, minArity := clauseCaller(tf, start)
	if caller.Function == "" {
		return sharedClause{}
	}
	var calls []clauseCall
	walkBareCalls(source, tokens[start:end], tf.interp, tf.interpSpans, "", true, func(tok parser.Token, a int) {
		if tok.Line == line {
			calls = append(calls, clauseCall{callTarget{"", parser.TokenText(source, tok), a}, tok.Start, ""})
		}
	})
	var quotes quoteSpans
	walkQualifiedCalls(tf, start, end, line, func(tok parser.Token, q string, a int) {
		if strings.HasPrefix(q, "__MODULE__") && quotes.inCallerQuote(source, tokens, tf.interpSpans, tok.Start) {
			return
		}
		aliases := tf.aliasesAt(line-1, tok.Start-tf.lineStarts[line-1])
		mod := resolveModule(q, aliases)
		if strings.HasPrefix(q, "__MODULE__") {
			mod = parser.ResolveModuleRef(q, aliases, extractEnclosingModuleFromTokens(source, tokens, line-1))
		}
		calls = append(calls, clauseCall{callTarget{mod, parser.TokenText(source, tok), a}, tok.Start, q})
	})
	return sharedClause{caller: caller, minArity: minArity, calls: calls}
}

// A zero line visits the whole clause. Interpolations have their own tokens
// and argument boundaries, just as they do for bare calls.
func walkQualifiedCalls(tf *TokenizedFile, start, end, line int, visit func(parser.Token, string, int)) {
	from, limit := tf.tokens[start].Start, tf.tokens[end-1].End
	if line > 0 {
		from = max(from, tf.lineStarts[line-1])
		if line < len(tf.lineStarts) {
			limit = min(limit, tf.lineStarts[line])
		}
	}
	interp := parser.InterpArities{Source: tf.source, Spans: tf.interpSpans}
	for k, stream := range [][]parser.Token{tf.tokens[start:end], tf.interp} {
		w := parser.NewTokenWalker(tf.source, stream)
		w.SetPos(sort.Search(len(stream), func(i int) bool { return stream[i].Start >= from }))
		for w.More() && w.Current().Start < limit {
			if w.CurrentKind() == parser.TokIdent && parser.FollowsDotAt(tf.source, stream, w.Pos()) {
				if q, _ := splitCallQualifier(tf.source, stream, w.Pos()); q != "" && !parser.IsElixirKeyword(w.CurrentText()) {
					var arity int
					if k == 1 {
						arity = interp.Arity(w.Current())
					} else {
						arity = parser.CallArity(tf.source, stream, w.Pos())
					}
					visit(w.Current(), q, arity)
				}
			}
			w.Advance()
		}
	}
}

// scanCallerSpans finds the def bodies, and the macro call blocks outside them
// (`test "x" do`, `describe "x" do`, `setup do`, `schema "x" do`).
func scanCallerSpans(source []byte) *fileCallers {
	tf := newTokenizedFileBytes(source)
	tokens := tf.tokens
	n := len(tokens)
	fc := &fileCallers{}
	prevStart, prevEnd := -1, -1
	lastLine := func(j int) int {
		if j <= 0 {
			return 1
		}
		if j > n {
			j = n
		}
		return tokens[j-1].EndLine(source)
	}
	for i := 0; i < n; i++ {
		tok := tokens[i]
		switch tok.Kind {
		case parser.TokDef, parser.TokDefp, parser.TokDefmacro, parser.TokDefmacrop, parser.TokDefguard, parser.TokDefguardp, parser.TokDefdelegate:
			headEnd := parser.ScanFunctionHeadEnd(source, tokens, i+1)
			_, end := parser.ScanDeclarationBody(source, tokens, headEnd)
			if prevStart >= 0 && lastLine(prevEnd) == tok.Line {
				if fc.shared == nil {
					fc.shared = make(map[int][]sharedClause)
					fc.sharedFile = tf
				}
				if fc.shared[tok.Line] == nil {
					fc.shared[tok.Line] = append(fc.shared[tok.Line], clauseCalls(tf, prevStart, prevEnd, tok.Line))
				}
				fc.shared[tok.Line] = append(fc.shared[tok.Line], clauseCalls(tf, i, end, tok.Line))
			}
			prevStart, prevEnd = i, end
			fc.defs = append(fc.defs, lineSpan{start: tok.Line, end: lastLine(end)})
			if end > i {
				i = end - 1
			}
		case parser.TokIdent:
			prev := i - 1
			for prev >= 0 && tokens[prev].Kind == parser.TokComment {
				prev--
			}
			if prev >= 0 && tokens[prev].Kind != parser.TokEOL {
				continue
			}
			name := parser.TokenText(source, tok)
			if blockFlowKeywords[name] {
				continue
			}
			_, next, hasDo := parser.ScanForwardToMacroCallBlockDo(tokens, n, i+1)
			if !hasDo {
				continue
			}
			label := name
			if a := parser.NextSigToken(tokens, n, i+1); a < n {
				if tokens[a].Kind == parser.TokOpenParen {
					a = parser.NextSigToken(tokens, n, a+1)
				}
				if a < n && tokens[a].Kind == parser.TokString {
					label += " " + strings.TrimSpace(parser.TokenText(source, tokens[a]))
				}
			}
			fc.blocks = append(fc.blocks, lineSpan{start: tok.Line, end: lastLine(parser.ScanBlockEnd(tokens, next-1)), label: label})
			// Blocks nest (describe > test): keep walking inside this one.
		}
	}
	return fc
}

// Callee is a function that a function calls.
type Callee struct {
	Module   string
	Function string
	FilePath string // where the callee is defined, as definition finds it
	Line     int
	Arity    int // -1 when unknown
	Kind     string
	Calls    []int  // lines of the calls, in order
	quotedBy string // injector owning the quoted declaration, if any
}

// CalleesOf lists what module.function calls, in the order of the first call.
// It reads defaults, guards and bodies for indexed qualified calls and
// unqualified calls, which resolve as go-to-definition resolves them (the
// module's own functions, imports, use chains). Each callee is located with
// LookupName, so injected and generated functions count. A callee that does
// not resolve, or that is in the stdlib, is left out.
func (s *Server) CalleesOf(module, function string) ([]Callee, error) {
	return s.calleesOf(module, function, -1)
}

func (s *Server) calleesOf(module, function string, arity int) ([]Callee, error) {
	defs, err := s.store.LookupFunction(module, function)
	if err != nil {
		return nil, err
	}
	defs = filterLookupKind(defs, NameKindCallable)
	if !hasDirectCallable(defs, arity, arity >= 0) {
		// A function that a `use` injects: its def in the quote.
		_, qRows := s.lookupQuotedThroughUseOf(module, function, arity)
		qRows = filterLookupKind(qRows, NameKindCallable)
		if arity >= 0 {
			defs = qRows
		} else {
			defs = append(defs, qRows...)
		}
	}
	return s.calleesFrom(module, function, arity, defs)
}

func (s *Server) calleesFrom(module, function string, arity int, defs []store.LookupResult) ([]Callee, error) {
	if len(defs) == 0 {
		return nil, nil
	}
	var order []callTarget
	var exports map[callTarget][]beam.Function
	var resolvedRows map[callTarget]bindingMatch
	lines := make(map[callTarget][]int)
	add := func(k callTarget, line int) {
		prev := lines[k]
		if len(prev) == 0 {
			order = append(order, k)
		} else if prev[len(prev)-1] == line {
			return
		}
		lines[k] = append(prev, line)
	}

	type fileInfo struct {
		tf     *TokenizedFile
		parsed *parsedSource
		hasUse bool
		quotes quoteSpans
	}
	files := make(map[string]*fileInfo)
	var family map[int]bool
	if arity >= 0 && len(defs) > 1 {
		family, _ = declarationArities(defs, function, arity)
	}
	accepts := func(a int) bool { return arity < 0 || a == arity || family[a] }
	seenClause := make(map[string]bool)
	for _, d := range defs {
		if !accepts(d.Arity) {
			continue
		}
		clauseKey := d.FilePath + "\x00" + strconv.Itoa(d.Line)
		if seenClause[clauseKey] || d.Kind == "defdelegate" {
			continue
		}
		seenClause[clauseKey] = true
		fi, ok := files[d.FilePath]
		if !ok {
			// Disk text: the index lines, which the calls are matched
			// against, are the lines on disk.
			data, readErr := os.ReadFile(d.FilePath)
			if readErr == nil {
				tf := newTokenizedFileBytes(data)
				fi = &fileInfo{tf: tf, parsed: &parsedSource{src: tf.source, tokens: tf.tokens}, hasUse: tf.hasLaterUse(0)}
			}
			files[d.FilePath] = fi
		}
		if fi == nil {
			continue
		}
		tf := fi.tf
		for clause := range clausesAt(tf, d.Line) {
			if clause.shared != nil {
				caller := clause.shared.caller
				if caller.Function != function || !accepts(caller.Arity) {
					continue
				}
			}
			last := tf.tokens[clause.end-1]
			endLine := last.EndLine(tf.source)
			type clauseScope struct {
				enclosing string
				expansion useExpansion
			}
			var cachedScopes map[int]clauseScope
			scopeAt := func(tok parser.Token) clauseScope {
				idx := sort.SearchInts(clause.changes, tok.Start+1)
				if sc, ok := cachedScopes[idx]; ok {
					return sc
				}
				if cachedScopes == nil {
					cachedScopes = make(map[int]clauseScope, 2)
				}
				sc := clauseScope{
					enclosing: fi.parsed.moduleAt(tok.Line),
					expansion: s.visibleImports(tf, tok.Line-1, tok.Start),
				}
				cachedScopes[idx] = sc
				return sc
			}
			if fi.hasUse {
				// The index cannot expand a use. Read the written receiver
				// instead of expanding an already canonical index row twice.
				walkQualifiedCalls(tf, clause.start, clause.end, 0, func(tok parser.Token, q string, a int) {
					if fi.parsed.inTypespecAt(tok.Start) {
						return
					}
					if strings.HasPrefix(q, "__MODULE__") && fi.quotes.inCallerQuote(tf.source, tf.tokens, tf.interpSpans, tok.Start) {
						return
					}
					sc := scopeAt(tok)
					mod := parser.ResolveModuleRef(q, sc.expansion.aliases, sc.enclosing)
					if mod != "" {
						add(callTarget{mod, parser.TokenText(tf.source, tok), a}, tok.Line)
					}
				})
			} else if refs, err := s.store.LookupRefsInRange(d.FilePath, d.Line, endLine); err == nil {
				for _, r := range refs {
					target := callTarget{r.Module, r.Function, r.Arity}
					if r.Line == d.Line && clause.shared != nil && !clause.shared.contains(target) ||
						r.Line == endLine && clause.tail != nil && !clause.tail.contains(target) {
						continue
					}
					add(target, r.Line)
				}
			}
			// Calls, including interpolations, arrive in source order. Reuse
			// bindings and lookups until a directive or scope exit changes them.
			resolved := make(map[callTarget]string)
			changes := clause.changes
			var lastCall callTarget
			var curScope clauseScope
			hasScope := false
			walkBareCalls(tf.source, tf.tokens[clause.start:clause.end], tf.interp, tf.interpSpans, "", true, func(tok parser.Token, a int) {
				if fi.parsed.inTypespecAt(tok.Start) {
					return
				}
				for len(changes) > 0 && changes[0] <= tok.Start {
					clear(resolved)
					lastCall = callTarget{}
					hasScope = false
					changes = changes[1:]
				}
				// Compare bytes before allocating a name or hashing the same key again.
				if lastCall.arity == a && lastCall.function == string(tf.source[tok.Start:tok.End]) {
					if lastCall.module != "" {
						add(lastCall, tok.Line)
					}
					return
				}
				name := parser.TokenText(tf.source, tok)
				if parser.IsElixirKeyword(name) {
					return
				}
				call := callTarget{"", name, a}
				mod, ok := resolved[call]
				if !ok {
					if !hasScope {
						curScope = scopeAt(tok)
						hasScope = true
					}
					var rows []store.LookupResult
					var isQuoted bool
					mod, rows, isQuoted = s.resolveBareFunctionInScope(d.FilePath, tf, &fi.quotes, curScope.enclosing, &curScope.expansion, tok.Line-1, tok.Start, name, a)
					if len(rows) > 0 {
						if resolvedRows == nil {
							resolvedRows = make(map[callTarget]bindingMatch)
						}
						origin := bindingMatch{rows: rows}
						if isQuoted {
							// Keep the consumer's function separate from the injector's export.
							origin.module, mod = mod, module
						}
						resolvedRows[callTarget{mod, name, a}] = origin
					}
					// A macro can generate local helpers with computed names.
					// Use the consumer BEAM only after source resolution fails.
					if mod == "" {
						generated, _ := s.generatedSymbol(module, "", name)
						for _, fn := range generated {
							if a < 0 || fn.Arity == a {
								mod = module
								if exports == nil {
									exports = make(map[callTarget][]beam.Function)
								}
								exports[callTarget{mod, name, a}] = generated
								break
							}
						}
					}
					resolved[call] = mod
				}
				lastCall = callTarget{mod, name, a}
				if mod != "" {
					add(lastCall, tok.Line)
				}
			})
		}
	}

	var out []Callee
	for _, k := range order {
		opts := NameLookupOptions{ExcludeStdlib: true, Kind: NameKindCallable, CallArity: k.arity, HasArity: k.arity >= 0}
		var locs []NameLocation
		origin := resolvedRows[k]
		if len(origin.rows) > 0 {
			locs = s.lookupLocations(origin.rows, opts.ExcludeStdlib)
		} else if fns := exports[k]; len(fns) > 0 {
			results, err := s.generatedNameResults(k.module, fns, opts)
			if err != nil {
				continue
			}
			locs = s.lookupLocations(results, opts.ExcludeStdlib)
		} else {
			locs, origin.module = s.resolveQualifiedCallee(k, opts)
		}
		if len(locs) == 0 {
			continue
		}
		// LookupName keeps a best guess for incomplete editor input. A
		// conservative index row for another import is not a call edge.
		if k.arity >= 0 && parser.IsFunctionKind(locs[0].Kind) && locs[0].Arity != k.arity {
			continue
		}
		// Indexed and local calls arrive in separate passes. Merge them
		// in source order without searching every earlier call per hit.
		calls := lines[k]
		slices.Sort(calls)
		out = append(out, Callee{
			Module: k.module, Function: k.function, Arity: k.arity,
			FilePath: locs[0].FilePath, Line: locs[0].Line, Kind: locs[0].Kind,
			Calls: slices.Compact(calls), quotedBy: origin.module,
		})
	}
	slices.SortStableFunc(out, func(a, b Callee) int { return cmp.Compare(a.Calls[0], b.Calls[0]) })
	return out, nil
}

// resolveQualifiedCallee resolves Mod.fun for outgoing hierarchy without
// treating imports inside Mod's __using__ chain as exports of Mod.
func (s *Server) resolveQualifiedCallee(k callTarget, opts NameLookupOptions) (locs []NameLocation, quotedBy string) {
	var results []store.LookupResult
	var err error
	if opts.FollowDelegates {
		results, err = s.store.LookupFollowDelegate(k.module, k.function)
	} else {
		results, err = s.store.LookupFunction(k.module, k.function)
	}
	if err != nil {
		return nil, ""
	}
	// A different direct arity is not a match: it must not hide an
	// injected function with the requested arity.
	if hasDirectCallable(results, opts.CallArity, opts.HasArity) {
		results = filterArity(filterLookupKind(results, opts.Kind), opts)
		return s.lookupLocations(results, opts.ExcludeStdlib), ""
	}
	if injMod, qRows := s.lookupQuotedThroughUseOf(k.module, k.function, k.arity); len(qRows) > 0 {
		qRows = filterLookupKind(qRows, opts.Kind)
		if len(qRows) > 0 {
			return s.lookupLocations(qRows, opts.ExcludeStdlib), injMod
		}
	}
	if generated, found := s.generatedSymbol(k.module, "", k.function); found && len(generated) > 0 {
		genResults, genErr := s.generatedNameResults(k.module, generated, opts)
		if genErr == nil && len(genResults) > 0 {
			return s.lookupLocations(genResults, opts.ExcludeStdlib), ""
		}
	}
	return nil, ""
}

type clauseSpan struct {
	start, end int
	shared     *sharedClause // first line also contains another statement
	tail       *sharedClause // last line of a multiline clause does too
	changes    []int         // byte positions of local binding changes
}

// clausesAt returns every declaration starting on the indexed line,
// including multiple clauses of the same function separated by semicolons.
func clausesAt(tf *TokenizedFile, line int) iter.Seq[clauseSpan] {
	return func(yield func(clauseSpan) bool) {
		tokens := tf.tokens
		w := parser.NewTokenWalker(tf.source, tokens)
		w.SetPos(sort.Search(len(tokens), func(i int) bool { return tokens[i].Line >= line }))
		for w.More() && w.Current().Line == line {
			if !w.IsFunctionDefiningToken() {
				w.Advance()
				continue
			}
			start := w.Pos()
			head := parser.ScanFunctionHeadEnd(tf.source, tokens, start+1)
			_, end := parser.ScanDeclarationBody(tf.source, tokens, head)
			span := clauseSpan{start: start, end: end}
			nestedBinding := false
			for w.More() && w.Pos() < end {
				switch {
				case w.IsModuleDefiningToken():
					span.changes = append(span.changes, w.Current().Start)
					if _, _, _, _, inlineEnd, hasDo := tokParseModuleDefAlias(tf.source, tokens, w.Pos()+1, ""); !hasDo && inlineEnd > 0 && inlineEnd < end {
						nestedBinding = true
						span.changes = append(span.changes, tokens[inlineEnd-1].End)
					}
				case w.CurrentKind() == parser.TokImport || w.CurrentKind() == parser.TokUse ||
					w.CurrentKind() == parser.TokAlias || w.CurrentKind() == parser.TokRequire:
					nestedBinding = nestedBinding || w.Depth() > 0
					span.changes = append(span.changes, w.Current().Start)
				case len(span.changes) > 0 && (w.CurrentKind() == parser.TokEnd || parser.StartsSiblingBranch(tf.source, tokens, w.Pos())):
					span.changes = append(span.changes, w.Current().Start)
				}
				w.Advance()
			}
			// Only clauses with a nested directive need the extra walk.
			// Invalidate cached targets where the binding reader restores
			// the outer imports, including between calls on the same line.
			if nestedBinding {
				groups := parser.NewTokenWalker(tf.source, tokens[:end])
				groups.SetPos(start)
				for ; groups.More(); groups.Advance() {
					if groups.CurrentKind() == parser.TokOpenParen {
						limit, targets := parser.ScanInlineBindings(tf.source, groups.Tokens, groups.Pos())
						for _, target := range targets {
							span.changes = append(span.changes, target.Start, target.End)
						}
						if limit > 0 && limit < end {
							span.changes = append(span.changes, tokens[limit-1].End)
						}
					}
				}
				slices.Sort(span.changes)
			}
			// Check both edges. A multiline body can share its last line
			// with the start of the next declaration.
			semicolon := w.CurrentKind() == parser.TokOther && w.CurrentText() == ";"
			if start > 0 && tokens[start-1].Line == line || semicolon && w.Current().Line == line {
				c := clauseCalls(tf, start, end, line)
				span.shared = &c
			}
			if semicolon && w.Current().Line != line {
				c := clauseCalls(tf, start, end, w.Current().Line)
				span.tail = &c
			}
			if !yield(span) {
				return
			}
		}
	}
}

// The store sees the enclosing macro. A call inside a quoted def belongs
// to that def, which isn't indexed. We have its exact token while checking
// the quote, including when an unquote shares the line.
func (q *quoteSpans) caller(tf *TokenizedFile, module string, tok parser.Token) (Caller, bool) {
	span, ok := q.at(tf.source, tf.tokens, tok.Start)
	if !ok {
		return Caller{}, false
	}
	w := parser.NewTokenWalker(tf.source, tf.tokens)
	w.SetPos(parser.TokenAtOffset(tf.tokens, span.Start))
	for w.Pos() >= 0 && w.More() && w.Current().Start < tok.Start {
		if !w.IsFunctionDefiningToken() {
			w.Advance()
			continue
		}
		i := w.Pos()
		head := parser.ScanFunctionHeadEnd(tf.source, tf.tokens, i+1)
		_, end := parser.ScanDeclarationBody(tf.source, tf.tokens, head)
		if end > i && tf.tokens[end-1].End > tok.Start {
			c, _ := clauseCaller(tf, i)
			c.Module = module
			return c, c.Function != ""
		}
		w.AdvanceTo(max(end, i+1))
	}
	return Caller{}, false
}
