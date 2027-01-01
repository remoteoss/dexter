package lsp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/remoteoss/dexter/internal/notify"
	"github.com/remoteoss/dexter/internal/parser"
)

// indexStaleness collects the files that show that the index does not
// describe the files as they are now. A rename plans from the index: a site
// in a file that changed since it was indexed can be on another line now, and
// a file the index does not have yet (the new path of a move) has sites the
// rename cannot see. Either way the plan would be wrong, so the rename brings
// those files into the index and plans again (see retryWithFreshIndex).
type indexStaleness struct {
	missing []string             // listed by the index, but gone or unreadable
	moved   []string             // a buffer line the index lists lacks the token
	disk    map[string]diskStamp // read from disk: compared with the stored mtime
}

func (st *indexStaleness) read(path string, r renameRead) {
	if !r.fromDisk {
		return
	}
	if st.disk == nil {
		st.disk = make(map[string]diskStamp)
	}
	st.disk[path] = r.stamp
}

// indexBehindError is a plan that the index could not support: the files
// that changed on disk since they were indexed, or are gone (disk), and the
// requesting editor's buffers whose lines do not match the index (buffers).
type indexBehindError struct {
	disk    []string
	buffers []string
}

func (e *indexBehindError) Error() string {
	return fmt.Sprintf("the index is behind %d files", len(e.disk)+len(e.buffers))
}

func (e *indexBehindError) paths() []string {
	return append(append([]string(nil), e.disk...), e.buffers...)
}

// checkIndexCurrent returns an *indexBehindError when a file the rename reads
// is not as the index has it. One query reads the stored mtimes of every
// file; when every file is current, that query is the whole cost.
func (s *Server) checkIndexCurrent(st *indexStaleness) error {
	stale := append([]string(nil), st.missing...)
	if len(st.disk) > 0 {
		paths := make([]string, 0, len(st.disk))
		for p := range st.disk {
			paths = append(paths, p)
		}
		stored, err := s.store.FileMtimes(paths)
		if err != nil {
			return fmt.Errorf("cannot rename: the index query failed (%v). Rename again", err)
		}
		for _, p := range paths {
			if m, ok := stored[p]; !ok || m != st.disk[p].mtime {
				stale = append(stale, p)
			}
		}
	}
	if len(stale) == 0 && len(st.moved) == 0 {
		return nil
	}
	return &indexBehindError{disk: stale, buffers: append([]string(nil), st.moved...)}
}

// renameStaleLimit is how many files that are behind in the index a rename
// brings into the index itself. More than that is a large change that the
// watcher is still indexing (a branch switch); the rename then asks the user
// to wait for it. Tests lower it.
var renameStaleLimit = 200

// retryWithFreshIndex runs plan, and when the index is behind the files it
// reads, indexes exactly those files again and runs plan one more time. A
// user who saves a file and renames at once, before the watcher indexed the
// save, gets the rename instead of a refusal. Only a state that a reindex
// cannot fix is refused: a buffer of the requesting editor with unsaved
// lines that do not match the index, or a change too large to index here.
//
// First it waits once for the watcher (flushEvents): a file written a moment
// ago (an agent that writes a call and renames at once) is not in the index
// yet, and nothing in the plan reads it, so without the wait the rename would
// miss its call sites and the project would not compile. The wait is the
// platform's event latency (20–50 ms) when nothing is queued.
// The caller holds renameSerial.
func (s *Server) retryWithFreshIndex(ctx context.Context, plan func() (*WorkspaceEdit, error)) (*WorkspaceEdit, error) {
	if err := s.flushForRename(ctx); err != nil {
		return nil, err
	}
	edit, err := plan()
	var behind *indexBehindError
	if !errors.As(err, &behind) {
		return edit, err
	}
	paths := behind.paths()
	if len(paths) > renameStaleLimit {
		return nil, s.renameRefusal(fmt.Sprintf(
			"Dexter: cannot rename: %d files changed since Dexter indexed them, probably in a large change such as a branch switch. Wait until Dexter has indexed them, then rename again.",
			len(paths)))
	}
	unexplained, err := s.goneFiles(behind.disk)
	if err != nil {
		return nil, err
	}
	if ierr := s.reindexForRename(paths); ierr != nil {
		return nil, ierr
	}
	if len(unexplained) > 0 {
		// The watcher had nothing about these files: they can be deleted,
		// or moved by a program whose events are still on the way. The
		// rename stops once; the index no longer has them, so the next
		// try plans from the updated index.
		return nil, s.renameRefusal(fmt.Sprintf(
			"Dexter: cannot rename: %s %s gone, and the file watcher has not reported it. If it was moved, wait a few seconds, then rename again.",
			s.summarize(unexplained), isAre(len(unexplained))))
	}
	edit, err = plan()
	if !errors.As(err, &behind) {
		return edit, err
	}
	if len(behind.buffers) > 0 {
		return nil, s.renameRefusal(fmt.Sprintf(
			"Dexter: cannot rename: %s changed in this editor since it was saved, and the index has the saved lines. Save it, then rename again.",
			s.summarize(behind.buffers)))
	}
	return nil, s.renameRefusal(fmt.Sprintf(
		"Dexter: cannot rename: the index is behind the files (%s changed since Dexter indexed it, or is gone). Make sure that Dexter can read it, then rename again.",
		s.summarize(behind.disk)))
}

// renameFlushWait bounds the wait for the watcher in flushForRename.
var renameFlushWait = 2 * time.Second

// flushForRename waits until the index has every file change that the
// watcher has seen, up to renameFlushWait. Without a watcher (an embedded
// server, a test) there is nothing to wait for.
func (s *Server) flushForRename(ctx context.Context) error {
	if s.index.flushEvents == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, renameFlushWait)
	defer cancel()
	if err := s.index.flushEvents(ctx); err != nil {
		return s.renameRefusal("Dexter: cannot rename: Dexter is still indexing a change. Wait a few seconds, then rename again.")
	}
	return nil
}

// goneFiles returns the files the rename plans from that are gone, and that
// no earlier reply asked an editor to move, but that the index still has
// after the flush of retryWithFreshIndex: a move by another program (git mv,
// a file manager) whose events the watcher has not reported. Removing the
// old path and planning on would miss the call sites at the new path.
func (s *Server) goneFiles(paths []string) ([]string, error) {
	if s.index.flushEvents == nil {
		// No watcher: the rename removes a gone file from the index and
		// goes on.
		return nil, nil
	}
	var unexplained []string
	for _, p := range paths {
		if _, recorded := s.index.clientMoves[p]; recorded {
			continue
		}
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if has, err := s.store.HasPath(p); err != nil || has {
			unexplained = append(unexplained, p)
		}
	}
	return unexplained, nil
}

// isAre is the verb for n subjects.
func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// renameRefusal queues msg for the requesting editor and returns it as the
// error of the rename. Each refusal reads "Dexter: cannot rename <what>:
// <reason>. <next step>." The error has no "Dexter: " prefix, because an
// error reply (also the MCP rename tool's) needs none.
func (s *Server) renameRefusal(msg string) error {
	s.renameNotify(notify.Error, msg)
	return errors.New(strings.TrimPrefix(msg, "Dexter: "))
}

// summarize lists paths relative to the project, the first one and how many
// more.
func (s *Server) summarize(paths []string) string {
	shown := make([]string, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		if !seen[p] {
			seen[p] = true
			shown = append(shown, s.displayPath(p))
		}
	}
	sort.Strings(shown)
	return notify.Summarize(shown)
}

// reindexForRename brings paths into the index at once, as the watcher does
// for one file: a file on disk is indexed again, and a file that is gone is
// removed. A file that the requesting editor moved (a rename operation in an
// earlier reply) also has its new path indexed. It waits for the workspace
// index lock up to renameIndexWait: a long pass holds it.
func (s *Server) reindexForRename(paths []string) error {
	deadline := time.Now().Add(renameIndexWait)
	for !s.index.reindexing.TryLock() {
		if time.Now().After(deadline) {
			return s.renameRefusal("Dexter: cannot rename: Dexter is still indexing a change. Wait a few seconds, then rename again.")
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer s.index.reindexing.Unlock()
	s.index.writes.RLock()
	defer s.index.writes.RUnlock()
	if s.index.unavailable {
		return s.renameRefusal("Dexter: cannot rename: the index cannot be used. Run `dexter log` for details.")
	}
	var gone []string
	reindex := func(p string) {
		if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
			gone = append(gone, p)
			return
		}
		// A failure is recorded and reported by indexOneFileLocked; the
		// plan that follows sees the file as still behind.
		_ = s.indexOneFileLocked(p)
	}
	for _, p := range paths {
		reindex(p)
		if to, ok := s.index.takeClientMove(p); ok {
			reindex(to)
		}
	}
	if len(gone) > 0 {
		if err := s.store.RemoveFilesContext(s.index.work, gone); err != nil {
			return fmt.Errorf("cannot rename: the index could not be updated (%v). Rename again", err)
		}
		for _, p := range gone {
			s.index.failures.removed(p)
		}
	}
	s.index.reportFileFailures(s.projectRoot)
	return nil
}

// siteFile is one file of a function rename, with what siteColumns needs to
// resolve a qualified call on one of its lines.
type siteFile struct {
	path    string
	lines   []string
	modules []string // the modules of the renamed function (a callback family can have several)
	name    string   // the renamed function
	tf      *TokenizedFile
	// code holds the byte offsets of the identifier tokens with the
	// renamed name, in code and in #{} interpolations; see codeColumns.
	code map[int]bool
	// call holds the offsets, of those, where the identifier is a call, a
	// capture, or a definition's name, not a variable; see isCallToken.
	call       map[int]bool
	lineStarts []int
	// arities, when set, are the only arities to rename (a callback
	// family); tokenIndex maps the offset of a name token to its index in
	// the main token stream, for arityOK.
	arities     *arityFilter
	tokenIndex  map[int]int
	interpArity map[int]int // call arity by byte offset inside #{}
	// typeName holds the offsets of the name tokens in a typespec that are
	// types: all but the name in a @spec or @callback head.
	typeName map[int]bool
	quotes   quoteSpans
}

// ensureTokens tokenizes the file once, on the first line that needs it.
func (sf *siteFile) ensureTokens() {
	name := sf.name
	if sf.tf != nil {
		return
	}
	src := []byte(strings.Join(sf.lines, "\n"))
	res := parser.TokenizeFull(src)
	sf.tf = NewTokenizedFileFromCache(res.Tokens, src, res.LineStarts, res.Interp)
	sf.tf.interpSpans = res.InterpSpans
	sf.lineStarts = res.LineStarts
	sf.code = make(map[int]bool)
	sf.call = make(map[int]bool)
	sf.tokenIndex = make(map[int]int)
	sf.typeName = make(map[int]bool)
	toks, n := res.Tokens, len(res.Tokens)
	for i := 0; i < n; i++ {
		kind := toks[i].Kind
		if kind != parser.TokAttrType && kind != parser.TokAttrSpec && kind != parser.TokAttrCallback {
			continue
		}
		end := parser.ScanTypespecEnd(src, toks, n, i)
		for j := i + 1; j < end && j < n; j++ {
			t := toks[j]
			head := j == i+1 && kind != parser.TokAttrType
			if !head && t.Kind == parser.TokIdent && t.End-t.Start == len(name) && string(src[t.Start:t.End]) == name {
				sf.typeName[t.Start] = true
			}
		}
		if end > i {
			i = end - 1
		}
	}
	interp := parser.InterpArities{Source: src, Spans: res.InterpSpans}
	for k, toks := range [][]parser.Token{res.Tokens, res.Interp} {
		for i, t := range toks {
			if k == 0 && t.Kind == parser.TokAtom && t.End-t.Start == len(name)+1 && string(src[t.Start+1:t.End]) == name {
				sf.tokenIndex[t.Start+1] = i
			}
			if t.Kind == parser.TokIdent && t.End-t.Start == len(name) && string(src[t.Start:t.End]) == name {
				sf.code[t.Start] = true
				if k == 0 {
					sf.tokenIndex[t.Start] = i
					if _, call := parser.BareCall(src, toks, i, false); !sf.typeName[t.Start] && (call || parser.IsHeadName(toks, i)) {
						sf.call[t.Start] = true
					}
				} else if a := interp.Arity(t); a >= 0 {
					if sf.interpArity == nil {
						sf.interpArity = make(map[int]int)
					}
					sf.interpArity[t.Start] = a
					sf.call[t.Start] = true
				}
			}
		}
	}
}

// codeColumns keeps the columns of cols on line (1-based) where the token is
// code: not in a string, a heredoc, a sigil, a charlist, or a comment. Code in
// a #{} interpolation counts.
func (sf *siteFile) codeColumns(line int, cols []int) []int {
	sf.ensureTokens()
	if line-1 >= len(sf.lineStarts) {
		return nil
	}
	base := sf.lineStarts[line-1]
	out := cols[:0:0]
	for _, c := range cols {
		if sf.code[base+c] {
			out = append(out, c)
		}
	}
	return out
}

// siteColumns returns the columns on lineText where token is the renamed
// function: module.token, with module resolved through the aliases in scope.
// A line can also call a function of the same name in another module
// (`{MyApp.Alpha.foo(1), MyApp.Facade.foo(2)}`); those calls stay.
//
//   - A qualified call (`Mod.foo`, `&Mod.foo/1`, `|> Mod.foo()`) changes when
//     Mod resolves to the module.
//   - An unqualified one (`foo(`, `&foo/1`, `|> foo`, a def head) changes when
//     the site allows it (renameSite.bareOK): the line is in the module, or
//     the file imports it.
//   - `x.foo` with a variable or an expression before the dot is a field,
//     and stays.
//
// The common case costs nothing more than before: on a line that the index
// lists, a single occurrence is the one the index resolved.
func (s *Server) siteColumns(sf *siteFile, site renameSite, lineText, token string) []int {
	cols := s.siteColumnsAnyArity(sf, site, lineText, token)
	if len(site.importCols) > 0 {
		// Exact keys and calls, checked again against the current buffer.
		for _, col := range site.importCols {
			if col >= 0 && col <= len(lineText) && strings.HasPrefix(lineText[col:], token) && isTokenBoundary(lineText, col, len(token)) {
				cols = append(cols, col)
			}
		}
		slices.Sort(cols)
		cols = slices.Compact(cols)
	}
	// A line can hold both an export and a definition injected by
	// its macro. A qualified call may also share it with a quoted call.
	if site.bareOK && len(cols) > 0 && site.module != "" {
		sf.ensureTokens()
		cols = slices.DeleteFunc(cols, func(col int) bool {
			offset := sf.lineStarts[site.line-1] + col
			if _, qualified := sf.qualifierBefore(site.line, lineText, col); qualified {
				return false
			}
			arity, _, _ := sf.arityAt(offset)
			return len(sf.quotes.local(s, sf.tf, site.module, offset).lookup(token, arity)) > 0
		})
	}
	if len(cols) > 0 && (site.kind == siteSpec || site.kind == siteTypespec || site.kind == "typespec") {
		// A type of the function's name is not the function: in a
		// typespec, only the name of a @spec or @callback head is.
		sf.ensureTokens()
		kept := cols[:0:0]
		for _, c := range cols {
			if !sf.typeName[sf.lineStarts[site.line-1]+c] {
				kept = append(kept, c)
			}
		}
		cols = kept
	}
	if site.localArities != nil && len(cols) > 0 {
		sf.ensureTokens()
		kept := cols[:0:0]
		for _, c := range cols {
			if q, qualified := sf.qualifierBefore(site.line, lineText, c); qualified && q != "" {
				kept = append(kept, c)
				continue
			}
			if lo, hi, known := sf.arityAt(sf.lineStarts[site.line-1] + c); known && !anyArityIn(site.localArities, lo, hi) {
				kept = append(kept, c)
			}
		}
		cols = kept
	}
	if site.ownArities != nil && len(cols) > 0 {
		sf.ensureTokens()
		kept := cols[:0:0]
		for _, c := range cols {
			if _, qualified := sf.qualifierBefore(site.line, lineText, c); qualified || sf.arityOK(sf.lineStarts[site.line-1]+c, site.ownArities) {
				kept = append(kept, c)
			}
		}
		cols = kept
	}
	if sf.arities == nil || len(cols) == 0 {
		return cols
	}
	sf.ensureTokens()
	out := cols[:0:0]
	for _, c := range cols {
		// The arities of the member that the occurrence names: the module
		// of its qualifier, or, unqualified, the member whose collection
		// added the line (its own module, or the module the file imports).
		module := site.module
		if q, qualified := sf.qualifierBefore(site.line, lineText, c); qualified && q != "" {
			module = s.qualifierModule(sf, site.line, c, q)
		}
		if sf.arityOK(sf.lineStarts[site.line-1]+c, sf.arities.forModule(module)) {
			out = append(out, c)
		}
	}
	return out
}

func (sf *siteFile) arityAt(offset int) (lo, hi int, known bool) {
	if i, ok := sf.tokenIndex[offset]; ok {
		return tokenArity(sf.tf.source, sf.tf.tokens, i)
	}
	a, ok := sf.interpArity[offset]
	return a, a, ok
}

// Keep unreadable calls. A declaration with defaults covers a range.
func (sf *siteFile) arityOK(offset int, arities map[int]bool) bool {
	lo, hi, known := sf.arityAt(offset)
	return !known || anyArityIn(arities, lo, hi)
}

// tokenArity reads the arity at the name token toks[i]; see arityOK. lo and
// hi differ for a head with default arguments.
func tokenArity(src []byte, toks []parser.Token, i int) (lo, hi int, known bool) {
	if toks[i].Kind == parser.TokAtom {
		a := parser.TupleKeyArity(src, toks, i)
		return a, a, a >= 0
	}
	next := func(j int) int {
		for j < len(toks) && (toks[j].Kind == parser.TokEOL || toks[j].Kind == parser.TokComment) {
			j++
		}
		return j
	}
	headKind, head := parser.HeadKeywordToken(toks, i)
	if headKind == parser.TokAttrType {
		head = false
	}
	// A capture (`&f/2`, `&Mod.f/2`, `&(Mod.f/2)`) is read with the calls,
	// by parser.CallArity.
	j := i + 1
	if j < len(toks) && toks[j].Kind == parser.TokColon {
		// A keyword key: `f: 2` in only:, except:, @optional_callbacks,
		// defoverridable.
		k := next(j + 1)
		if k < len(toks) && toks[k].Kind == parser.TokNumber {
			if n, err := strconv.Atoi(parser.TokenText(src, toks[k])); err == nil {
				return n, n, true
			}
		}
		return 0, 0, false
	}
	if !head {
		// Counted as the parser counts it for the index (parser.CallArity),
		// so references and the index agree on which calls are which.
		if n := parser.CallArity(src, toks, i); n >= 0 {
			return n, n, true
		}
		return 0, 0, false
	}
	if headKind == parser.TokAttrSpec || headKind == parser.TokAttrCallback {
		n, defaults, _, _ := parser.CollectParams(src, toks, len(toks), j)
		return n - defaults, n, true
	}
	n, defaults, _, _ := parser.CollectDeclarationParams(src, toks, len(toks), j)
	return n - defaults, n, true
}

// siteColumnsAnyArity is siteColumns without the arity check.
func (s *Server) siteColumnsAnyArity(sf *siteFile, site renameSite, lineText, token string) []int {
	if site.includeKeyword {
		return findAllTokenColumns(lineText, token)
	}
	cols := findFunctionTokenColumns(lineText, token)
	if len(cols) == 0 {
		return cols
	}
	if site.fromIndex && len(cols) == 1 && len(site.importCols) == 0 {
		// The occurrence that the index resolved; it is checked without
		// tokenizing the file, because the index can attribute a call to
		// the wrong module (a call in a module that `use`s another, or a
		// call through a variable). A qualifier that is a member module, or
		// a short form of one, is accepted at once.
		q, qualified := sf.qualifierBefore(site.line, lineText, cols[0])
		switch {
		case !qualified:
			if site.bareOK {
				return cols
			}
			return nil
		case q == "":
			if site.dynamicOK {
				return cols
			}
			return nil
		}
		for _, m := range sf.modules {
			if m == q || strings.HasSuffix(m, "."+q) {
				return cols
			}
		}
		if s.qualifierIs(sf, site.line, cols[0], q) {
			return cols
		}
		return nil
	}
	cols = sf.codeColumns(site.line, cols)
	out := make([]int, 0, len(cols))
	for _, col := range cols {
		q, qualified := sf.qualifierBefore(site.line, lineText, col)
		switch {
		case !qualified:
			// A variable can have the function's name; only a call, a
			// capture, or a definition's name is the function.
			if site.bareOK && sf.call[sf.lineStarts[site.line-1]+col] {
				out = append(out, col)
			}
		case q != "" && s.qualifierIs(sf, site.line, col, q):
			out = append(out, col)
		case q == "" && site.dynamicOK:
			out = append(out, col)
		}
	}
	return out
}

// qualifierBefore returns the module expression before the token at col
// (`MyApp.Alpha` in `MyApp.Alpha.foo`). qualified is false when no dot comes
// before the token. q is "" when what comes before the dot is not a module:
// a variable, a call result, or an Erlang module.
func (sf *siteFile) qualifierBefore(lineNum int, line string, col int) (q string, qualified bool) {
	// Resolve a complete same-line qualifier without tokenizing the file.
	// A leading dot or a receiver at the start of the line can continue
	// a path from a previous line, including MyApp. followed by Worker.run.
	prefix := strings.TrimRight(line[:col], " \t")
	if strings.HasSuffix(prefix, "..") {
		return "", false
	}
	if strings.HasSuffix(prefix, ".") {
		end := len(prefix) - 1
		q, qualified = qualifierEndingAt(line, end)
		// With spaces around a dot we may have read just the suffix.
		if q != "" {
			prefix = strings.TrimRight(line[:end-len(q)], " \t")
		}
	}
	if !strings.HasSuffix(prefix, ".") || strings.HasSuffix(prefix, "..") {
		if prefix != "" || lineNum <= 1 {
			return q, qualified
		}
		prev := strings.TrimSpace(sf.lines[lineNum-2])
		if prev != "" && !strings.HasSuffix(prev, ".") && !strings.Contains(prev, "#") {
			return q, qualified
		}
	}
	sf.ensureTokens()
	if i, ok := sf.tokenIndex[sf.lineStarts[lineNum-1]+col]; ok {
		return splitCallQualifier(sf.tf.source, sf.tf.tokens, i)
	}
	return q, qualified
}

func qualifierEndingAt(line string, end int) (q string, qualified bool) {
	j := end
	for j > 0 {
		c := line[j-1]
		if c == '_' || c == '.' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			j--
			continue
		}
		break
	}
	q = line[j:end]
	if j > 0 && line[j-1] == ':' {
		return "", true // :erlang_mod.foo
	}
	if q == "" || strings.HasSuffix(q, ".") {
		return "", true
	}
	if strings.HasPrefix(q, "__MODULE__") || (q[0] >= 'A' && q[0] <= 'Z') {
		return q, true
	}
	return "", true
}

// qualifierModule returns the member module that the module expression q on
// line (1-based) names, or "". Always resolve lexical aliases before checking
// sf.modules so `alias Other, as: Tools` is never mistaken for `Elixir.Tools`.
func (s *Server) qualifierModule(sf *siteFile, line, col int, q string) string {
	sf.ensureTokens()
	var resolved string
	if rest, ok := strings.CutPrefix(q, "__MODULE__"); ok {
		// Another call on this line may have added the site. Check the
		// exact occurrence before binding __MODULE__ to the provider.
		if sf.quotes.inCallerQuote(sf.tf.source, sf.tf.tokens, sf.tf.interpSpans, sf.lineStarts[line-1]+col) {
			return ""
		}
		enclosing := extractEnclosingModuleFromTokens(sf.tf.source, sf.tf.tokens, line-1)
		if enclosing == "" {
			return ""
		}
		resolved = enclosing + rest
	} else {
		resolved = resolveModule(q, s.aliasesAt(sf.tf, line-1, col))
	}
	if slices.Contains(sf.modules, resolved) {
		return resolved
	}
	return ""
}

// qualifierIs reports whether the module expression q on line (1-based) of
// the file names one of sf.modules.
func (s *Server) qualifierIs(sf *siteFile, line, col int, q string) bool {
	return s.qualifierModule(sf, line, col, q) != ""
}

// parsedSource is a file's text and tokens, read once for a rename plan.
type parsedSource struct {
	text        string
	src         []byte
	tokens      []parser.Token
	interp      []parser.Token
	interpSpans []parser.Span
	lineStarts  []int

	modules       []string      // the module at each line; see moduleAt
	typespec      []bool        // the lines in a typespec; see inTypespec
	typespecSpans []parser.Span // exact byte intervals of typespecs; see inTypespecAt
}

// moduleAt is extractEnclosingModuleFromTokens for the 1-based line, from one
// pass over the tokens for all the lines of the file.
func (p *parsedSource) moduleAt(line int) string {
	if p.modules == nil {
		p.modules = moduleLines(p.src, p.tokens)
	}
	if line < 0 || line >= len(p.modules) {
		if len(p.modules) == 0 {
			return ""
		}
		return p.modules[len(p.modules)-1]
	}
	return p.modules[line]
}

func (p *parsedSource) buildTypespecs() {
	if p.typespec != nil {
		return
	}
	n := len(p.tokens)
	last := 1
	if n > 0 {
		last = p.tokens[n-1].Line
	}
	p.typespec = make([]bool, last+2)
	for i := 0; i < n; i++ {
		switch p.tokens[i].Kind {
		case parser.TokAttrType, parser.TokAttrSpec, parser.TokAttrCallback:
			end := parser.ScanTypespecEnd(p.src, p.tokens, n, i)
			endByte := len(p.src)
			endLine := last + 1
			if end < n {
				endByte = p.tokens[end].Start
				endLine = p.tokens[end].Line
			}
			p.typespecSpans = append(p.typespecSpans, parser.Span{Start: p.tokens[i].Start, End: endByte})
			for l := p.tokens[i].Line; l <= endLine && l < len(p.typespec); l++ {
				p.typespec[l] = true
			}
			if end > i {
				i = end - 1
			}
		}
	}
}

// inTypespec is TokenizedFile.InTypespec for the 1-based line, from one pass
// over the tokens for all the lines of the file.
func (p *parsedSource) inTypespec(line int) bool {
	p.buildTypespecs()
	return line >= 0 && line < len(p.typespec) && p.typespec[line]
}

// inTypespecAt reports whether byte offset lies inside a typespec attribute,
// preserving calls after `;` on `@spec run() :: atom(); def run(), do: f()`.
func (p *parsedSource) inTypespecAt(offset int) bool {
	p.buildTypespecs()
	spans := p.typespecSpans
	i := sort.Search(len(spans), func(i int) bool { return spans[i].End > offset })
	return i < len(spans) && spans[i].Start <= offset
}

// moduleLines returns, for each 1-based line, the module that
// extractEnclosingModuleFromTokens gives for it.
func moduleLines(source []byte, tokens []parser.Token) []string {
	n := len(tokens)
	last := 1
	if n > 0 {
		last = tokens[n-1].Line
	}
	out := make([]string, last+2)
	w := newModuleWalker(source, tokens)
	for line := 1; line < len(out); line++ {
		out[line] = w.atLine(line)
	}
	return out
}

// selfCallLines returns the lines (1-based) with a `__MODULE__.name` call in
// code, in #{} interpolations too.
func selfCallLines(p *parsedSource, name string) []int {
	var lines []int
	var quotes quoteSpans
	for _, toks := range [][]parser.Token{p.tokens, p.interp} {
		for i := 0; i+2 < len(toks); i++ {
			if (toks[i].Kind == parser.TokModule || toks[i].Kind == parser.TokIdent) && parser.TokenText(p.src, toks[i]) == "__MODULE__" &&
				toks[i+1].Kind == parser.TokDot && toks[i+2].Kind == parser.TokIdent &&
				parser.OnlyTriviaBetween(p.src, toks[i].End, toks[i+1].Start) &&
				parser.OnlyTriviaBetween(p.src, toks[i+1].End, toks[i+2].Start) &&
				parser.TokenText(p.src, toks[i+2]) == name {
				if !quotes.inCallerQuote(p.src, p.tokens, p.interpSpans, toks[i+2].Start) {
					lines = append(lines, toks[i+2].Line)
				}
			}
		}
	}
	return lines
}

type quoteSpan struct {
	parser.Span
	from, limit  int
	allowUnquote bool
}

// quoteSpans holds disjoint source byte ranges, built on the first self
// call. Literals include all their interpolations, even on a closing line
// shared with code outside the quote.
type quoteSpans []quoteSpan

func (q *quoteSpans) inCallerQuote(src []byte, tokens []parser.Token, interpSpans []parser.Span, offset int) bool {
	span, ok := q.at(src, tokens, offset)
	if !ok {
		return false
	}
	return !span.allowUnquote || !parser.InsideUnquoteRange(src, tokens, interpSpans, span.from, span.limit, offset)
}

func (q *quoteSpans) at(src []byte, tokens []parser.Token, offset int) (quoteSpan, bool) {
	if *q == nil {
		*q = quoteSpans{}
		if !bytes.Contains(src, []byte("quote")) {
			return quoteSpan{}, false
		}
		w := parser.NewTokenWalker(src, tokens)
		for w.More() {
			i := w.Pos()
			w.Advance()
			if tokens[i].Kind != parser.TokIdent || parser.TokenText(src, tokens[i]) != "quote" || parser.FollowsDot(tokens, i) {
				continue
			}
			start, end, allow := parser.ScanQuoteBodyWithOptions(src, tokens, i+1)
			if start < end {
				*q = append(*q, quoteSpan{
					Span:         parser.Span{Start: tokens[start].Start, End: tokens[end-1].End},
					from:         start,
					limit:        end,
					allowUnquote: allow && bytes.Contains(src[tokens[start].Start:tokens[end-1].End], []byte("unquote")),
				})
				w.AdvanceTo(end)
			}
		}
	}
	spans := *q
	i := sort.Search(len(spans), func(i int) bool { return spans[i].End > offset })
	if i == len(spans) || spans[i].Start > offset {
		return quoteSpan{}, false
	}
	return spans[i], true
}

// hasImplBefore reports whether the attributes right above line (1-based)
// hold an @impl. Blank lines, comments, other attributes, and the text of a
// heredoc (a @doc) between them are passed over.
func hasImplBefore(text string, line int) bool {
	lines := strings.Split(text, "\n")
	for i := line - 2; i >= 0 && i < len(lines); i-- {
		t := strings.TrimSpace(lines[i])
		switch {
		case t == "" || strings.HasPrefix(t, "#"):
		case strings.HasPrefix(t, "@impl"):
			return true
		case t == `"""` || t == `'''`:
			// The end of a heredoc: go up to the line that opens it.
			for i--; i >= 0 && !strings.Contains(lines[i], t); i-- {
			}
			if i >= 0 && strings.Contains(lines[i], "@impl") {
				return true
			}
		case strings.HasPrefix(t, "@"):
		default:
			return false
		}
	}
	return false
}

// anyArityIn reports whether arities has an arity from lo to hi.
func anyArityIn(arities map[int]bool, lo, hi int) bool {
	for a := range arities {
		if a >= lo && a <= hi {
			return true
		}
	}
	return false
}
