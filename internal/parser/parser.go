package parser

import (
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
)

// IsElixirKeyword returns true if the name is an Elixir language keyword
// (control flow or definition keyword) rather than a user-defined macro.
func IsElixirKeyword(name string) bool {
	return elixirKeyword[name]
}

// elixirKeyword is the set of Elixir language constructs that take do blocks
// but are NOT user-defined macros — excluded from bare macro call tracking.
var elixirKeyword = map[string]bool{
	// Control flow
	"if": true, "unless": true, "cond": true, "case": true,
	"try": true, "receive": true, "for": true, "with": true,
	"fn": true, "do": true, "end": true, "else": true,
	"after": true, "catch": true, "rescue": true,
	"quote": true, "unquote": true, "when": true,
	"and": true, "or": true, "not": true, "in": true,
	// Definition keywords — def lines end with " do" but are definitions, not calls
	"def": true, "defp": true, "defmacro": true, "defmacrop": true,
	"defguard": true, "defguardp": true, "defdelegate": true,
	"defmodule": true, "defprotocol": true, "defimpl": true,
	"defstruct": true, "defexception": true,
}

type Definition struct {
	Module     string
	Function   string
	Arity      int
	Line       int
	FilePath   string
	Kind       string
	DelegateTo string
	DelegateAs string // for defdelegate with as: — the function name in the target module
	Params     string // comma-separated parameter names for this arity
}

type Reference struct {
	Module   string // fully-resolved module name
	Function string // function name (empty for module-only refs like alias/import/use)
	// Arity is the arity of a call (a pipe gives one more argument, a
	// capture its /N, an only: key its N), or -1 when it cannot be read.
	// The store keeps -1 for a ref without a function.
	Arity    int
	Line     int
	FilePath string
	Kind     string // calls, import candidates (ImportFilterForRef), aliases, uses and other references
}

// FileParser reuses token storage across files parsed by one worker. Its zero
// value is ready to use. Calls on the same FileParser must not overlap.
// Parsed definitions and references remain valid after the next call.
type FileParser struct {
	tokens []Token
}

// Bound idle storage to 2 MiB per worker on 64-bit systems. A generated file
// can grow beyond this without raising the limit for subsequent files.
const maxRetainedTokens = 64 * 1024

func ParseFile(path string) ([]Definition, []Reference, error) {
	var p FileParser
	return p.ParseFile(path)
}

func (p *FileParser) ParseFile(path string) ([]Definition, []Reference, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	return p.parseBytes(path, data)
}

// ParseText parses Elixir source text and returns definitions and references.
// The path is used to populate FilePath fields but the text is not read from disk.
//
// A panic in the parser becomes an error for this one file, so that a parser
// bug on unusual source cannot stop the process that indexes the workspace.
func ParseText(path, text string) ([]Definition, []Reference, error) {
	var p FileParser
	return p.parseBytes(path, []byte(text))
}

func (p *FileParser) parseBytes(path string, source []byte) (defs []Definition, refs []Reference, err error) {
	defer func() {
		if value := recover(); value != nil {
			log.Printf("Error: parser panic on %s: %v\n%s", path, value, debug.Stack())
			defs, refs, err = nil, nil, fmt.Errorf("internal parser error: %v", value)
		}
	}()
	result := p.Tokenize(source)
	return parseTextFromTokens(path, source, result.Tokens, result.Interp, result.InterpSpans)
}

// Tokenize is TokenizeFull with scratch storage. The returned tokens are
// borrowed until the next call to Tokenize or ParseFile on p.
func (p *FileParser) Tokenize(source []byte) TokenResult {
	result := tokenizeFull(source, p.tokens)
	if cap(result.Tokens) <= maxRetainedTokens {
		p.tokens = result.Tokens[:0]
	}
	return result
}

// ScanFuncName reads a function/type name ([a-z_][a-z0-9_?!]*) from the start of s.
func ScanFuncName(s string) string {
	if len(s) == 0 {
		return ""
	}
	c := s[0]
	if (c < 'a' || c > 'z') && c != '_' {
		return ""
	}
	i := 1
	for i < len(s) {
		c = s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '?' || c == '!' {
			i++
		} else {
			break
		}
	}
	return s[:i]
}

// JoinParams returns a comma-separated string of the first `arity` parameter
// names extracted from a function definition. Returns "" when names is nil or
// shorter than arity.
func JoinParams(names []string, arity int) string {
	if names == nil || arity > len(names) {
		return ""
	}
	return strings.Join(names[:arity], ",")
}

func resolveModule(s, currentModule string) string {
	if currentModule != "" {
		return strings.ReplaceAll(s, "__MODULE__", currentModule)
	}
	return s
}

// NestedModuleName returns the module that `defmodule raw` (or defprotocol)
// defines inside the module current, as Elixir names it, and the alias the
// definition adds in current (empty when it adds none). Elixir always nests:
// `defmodule Deep.Inner` inside Outer is Outer.Deep.Inner, and it aliases
// Deep to Outer.Deep; `defmodule MyApp.Fake` inside MyApp.FooTest is
// MyApp.FooTest.MyApp.Fake. An alias in scope does not change that. Only
// `__MODULE__.Sub` (Outer.Sub) and `Elixir.Name` (Name) are not nested.
func NestedModuleName(raw, current string) (name, aliasShort, aliasFull string) {
	if rest, ok := strings.CutPrefix(raw, "Elixir."); ok {
		return rest, "", ""
	}
	if current == "" {
		return raw, "", ""
	}
	if raw == "__MODULE__" {
		return current, "", ""
	}
	if rest, ok := strings.CutPrefix(raw, "__MODULE__."); ok {
		return current + "." + rest, "", ""
	}
	first, _, _ := strings.Cut(raw, ".")
	return current + "." + raw, first, current + "." + first
}

// ExpandAliasPrefix rewrites the leading segment of a module reference using
// the aliases in scope: after `alias SharedLib.Accounts`, the reference
// `Accounts.Users` becomes `SharedLib.Accounts.Users`. It leaves __MODULE__
// alone — see resolveModule for that.
func ExpandAliasPrefix(modRef string, aliases map[string]string) string {
	if rest, ok := strings.CutPrefix(modRef, "Elixir."); ok && len(rest) > 0 && rest[0] >= 'A' && rest[0] <= 'Z' {
		return rest
	}
	if len(aliases) == 0 {
		return modRef
	}
	if full, ok := aliases[modRef]; ok {
		return full
	}
	if dot := strings.IndexByte(modRef, '.'); dot > 0 {
		if full, ok := aliases[modRef[:dot]]; ok {
			return full + modRef[dot:]
		}
	}
	return modRef
}

// ResolveModuleRef resolves a module reference through aliases and __MODULE__.
// Returns "" if the reference contains unresolvable __MODULE__.
func ResolveModuleRef(modRef string, aliases map[string]string, currentModule string) string {
	resolved := resolveModule(ExpandAliasPrefix(modRef, aliases), currentModule)
	if strings.Contains(resolved, "__MODULE__") {
		return ""
	}
	return resolved
}

func copyMap(m map[string]string) map[string]string {
	cp := make(map[string]string, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

// IsFunctionKind reports whether a definition kind is a function or macro
// (with an arity), not a module or a type.
func IsFunctionKind(kind string) bool {
	switch kind {
	case "def", "defmacro", "defguard", "defdelegate":
		return true
	}
	return IsPrivateFunctionKind(kind)
}

// IsPrivateFunctionKind identifies callables visible only to their defining module.
func IsPrivateFunctionKind(kind string) bool {
	return kind == "defp" || kind == "defmacrop" || kind == "defguardp"
}

func IsElixirFile(path string) bool {
	extension := filepath.Ext(path)
	return extension == ".ex" || extension == ".exs"
}

// WalkElixirFiles walks root, skipping _build/.git/node_modules directories and
// linked git worktrees nested below root, and calls fn for each .ex/.exs file
// found. A nested worktree is a directory with a linked-worktree .git file, or
// one that git still records as a worktree of root's repository (see
// NestedWorktreeTops).
//
// A root that is itself a symlink to a directory is followed; symlinks below it
// are not. This has to match CollectElixirFilesParallel exactly, because the
// two describe the same set of files to different phases of the same index: the
// cold build enumerates with Collect, and the incremental sweep prunes every
// stored path this walk does not yield. Opening the root follows a symlink, and
// the entries below it report a symlinked directory as a non-directory, as in
// the collector. Paths keep the caller's prefix, which the editor's URIs depend
// on, instead of the resolved one filepath.EvalSymlinks would give.
//
// It returns the error when root cannot be read, because a walk that saw
// nothing for that reason is not an empty project: the sweep would prune every
// stored file. A directory below root that cannot be read is skipped.
func WalkElixirFiles(root string, fn func(path string, d fs.DirEntry) error) error {
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		if !IsElixirFile(root) {
			return nil
		}
		return fn(root, fs.FileInfoToDirEntry(info))
	}

	recorded := NestedWorktreeSet(root)
	var walk func(dir string, isRoot bool) error
	walk = func(dir string, isRoot bool) error {
		if _, ok := recorded[dir]; ok && !isRoot {
			return nil
		}
		entries, err := ReadDirUnsorted(dir)
		if err != nil {
			if isRoot {
				return err
			}
			return nil
		}
		// A worktree that git is still moving has an empty .git file; it is
		// skipped like a settled one, as the watchers treat it.
		if !isRoot && GitFileFromEntries(dir, entries).Nested() {
			return nil
		}
		for _, e := range entries {
			name := e.Name()
			path := filepath.Join(dir, name)
			if e.IsDir() {
				if skipDir(name) {
					continue
				}
				if err := walk(path, false); err != nil {
					return err
				}
				continue
			}
			if IsElixirFile(name) {
				if err := fn(path, e); err != nil {
					return err
				}
			} else if name[0] == '.' {
				RemoveStaleRenameTemp(path)
			}
		}
		return nil
	}
	return walk(root, true)
}

// SkipDir reports whether the walk skips a directory with this name. A
// watcher that reports the files of a new directory uses it too, so that it
// reports what a full walk would index; which directories a watcher watches
// is another question, with its own rules.
func SkipDir(name string) bool { return skipDir(name) }

// skipDir reports whether a directory name is excluded from indexing.
func skipDir(name string) bool {
	return name == "_build" || name == ".git" || name == "node_modules"
}

// openGitFile opens a .git file for reading. Tests replace it to count the
// reads and to serve the states git leaves while it writes the file.
var openGitFile = func(path string) (io.ReadCloser, error) { return os.Open(path) }

// GitFileState is what a directory's .git entry says about the directory.
type GitFileState int

const (
	// NoGitFile: the directory has no .git file. A .git directory, as in a
	// repository's own root or an old-style submodule, also counts as none.
	NoGitFile GitFileState = iota
	// PlainGitFile: a .git file that names a git directory that is not a
	// linked worktree's, such as a submodule's. The directory is indexed.
	PlainGitFile
	// WorktreeGitFile: the top of a linked git worktree. Such a checkout nested
	// inside the project (e.g. Claude Code's .claude/worktrees/) is a full copy
	// of the repository, and indexing it would duplicate every definition.
	WorktreeGitFile
	// UnsettledGitFile: a .git file that names no git directory yet. Newer
	// git (2.48 and later) renames a worktree on `git worktree move` and then
	// writes its .git file again in place, so for a moment the file is empty.
	// Such a directory is treated as a worktree and checked again later.
	UnsettledGitFile
)

// Nested reports whether a walk must leave the directory out: a worktree,
// or what may be one that git has not finished writing.
func (s GitFileState) Nested() bool {
	return s == WorktreeGitFile || s == UnsettledGitFile
}

// GitFile classifies dir by its .git entry. The file is read once and every
// check uses that read: two reads can see two states while git writes the
// file (empty, then complete), and then answer neither "worktree" nor
// "unsettled" for a worktree.
func GitFile(dir string) GitFileState {
	path := filepath.Join(dir, ".git")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return NoGitFile
	}
	return gitFileState(path)
}

// GitFileFromEntries is GitFile for a directory whose entries are already
// read: a directory without a .git file costs no syscall, and one with a .git
// file pays one read.
func GitFileFromEntries(dir string, entries []fs.DirEntry) GitFileState {
	for _, e := range entries {
		if e.Name() == ".git" {
			// The same rule as GitFile: only a regular file is read. A .git
			// directory, a symlink or another kind of entry counts as none.
			if !e.Type().IsRegular() {
				return NoGitFile
			}
			return gitFileState(filepath.Join(dir, ".git"))
		}
	}
	return NoGitFile
}

func gitFileState(path string) GitFileState {
	gitdir, ok := gitdirFromFile(path)
	if !ok {
		// A file that cannot be read, or that names no git directory, is
		// what git leaves while it writes the file.
		return UnsettledGitFile
	}
	if linkedWorktreeGitdir(path, gitdir) {
		return WorktreeGitFile
	}
	return PlainGitFile
}

// HasLinkedWorktreeGitFile reports whether dir, whose entries are given, is the
// top of a linked git worktree. Scanning the entries already read costs no
// syscall; only a directory that has a .git file pays one read.
func HasLinkedWorktreeGitFile(dir string, entries []fs.DirEntry) bool {
	return GitFileFromEntries(dir, entries) == WorktreeGitFile
}

// isLinkedWorktreeGitFile reports whether the .git file at path belongs to a
// linked worktree. Submodules also have a .git file, and they stay indexed like
// any other directory. Only a directory that has a .git file pays for this check.
func isLinkedWorktreeGitFile(path string) bool {
	gitdir, ok := gitdirFromFile(path)
	return ok && linkedWorktreeGitdir(path, gitdir)
}

// linkedWorktreeGitdir reports whether gitdir, read from the .git file at path,
// is a linked worktree's admin directory.
func linkedWorktreeGitdir(path, gitdir string) bool {
	// Git gives each linked worktree an admin directory with a commondir file,
	// and a submodule's has none. This also covers worktrees of bare
	// repositories. After git prunes the admin directory, only its place under
	// <common dir>/worktrees/ is left to go by.
	if _, err := os.Stat(filepath.Join(gitdir, "commondir")); err == nil {
		return true
	}
	// git worktree add writes the admin directory's gitdir file, then the .git
	// file, then commondir, so a watcher can read the .git file before commondir
	// exists. The gitdir file naming this .git file back identifies the worktree
	// then; a submodule's git directory has no gitdir file.
	if b, err := os.ReadFile(filepath.Join(gitdir, "gitdir")); err == nil {
		back, backErr := os.Stat(resolveFrom(gitdir, strings.TrimSpace(string(b))))
		self, selfErr := os.Stat(path)
		if backErr == nil && selfErr == nil && os.SameFile(back, self) {
			return true
		}
	}
	if _, err := os.Stat(gitdir); err == nil {
		return false
	}
	// A submodule checked out at worktrees/<name> has its git directory at
	// .git/modules/worktrees/<name>, which is not a worktree admin directory.
	parent := filepath.Dir(gitdir)
	return filepath.Base(parent) == "worktrees" && filepath.Base(filepath.Dir(parent)) != "modules"
}

// gitdirFromFile returns the git directory that the .git file at path names,
// resolved against the file's directory. It reports false when path is not such
// a file, which includes a .git directory.
func gitdirFromFile(path string) (string, bool) {
	f, err := openGitFile(path)
	if err != nil {
		return "", false
	}
	var buf [4096]byte
	n, _ := f.Read(buf[:])
	_ = f.Close()
	line, _, _ := strings.Cut(string(buf[:n]), "\n")
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	gitdir = strings.TrimSpace(gitdir)
	if !ok || gitdir == "" {
		return "", false
	}
	return resolveFrom(filepath.Dir(path), gitdir), true
}

// resolveFrom resolves path, as a git record writes it, against dir.
func resolveFrom(dir, path string) string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	return filepath.Clean(path)
}

// GitDir returns the git directory of the checkout at dir: dir/.git when that
// is a directory, or the directory a .git file names in a linked worktree or a
// submodule.
func GitDir(dir string) (string, bool) {
	path := filepath.Join(dir, ".git")
	info, err := os.Stat(path)
	if err != nil {
		return "", false
	}
	if info.IsDir() {
		return path, true
	}
	return gitdirFromFile(path)
}

// IsLinkedWorktree reports whether dir is the top of a linked git worktree.
func IsLinkedWorktree(dir string) bool {
	return isLinkedWorktreeGitFile(filepath.Join(dir, ".git"))
}

// InLinkedWorktree reports whether path lies inside a linked git worktree nested
// below root, which the walkers skip. Single-file updates from watchers and
// editors check it so they do not index what a full walk leaves out. root
// itself may be a linked worktree; only directories strictly below it count.
func InLinkedWorktree(root, path string) bool {
	rel, err := filepath.Rel(root, filepath.Dir(path))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	dir := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		dir = filepath.Join(dir, part)
		if isLinkedWorktreeGitFile(filepath.Join(dir, ".git")) {
			return true
		}
	}
	return false
}

// NestedWorktreeTops lists the linked worktrees of root's repository that are
// checked out strictly below root. It reads git's own records: each admin
// directory in <common dir>/worktrees/ has a gitdir file that names the
// worktree's .git file. Paths come back in the spelling of root; aliases are
// other spellings of root that git may have recorded instead, and the
// symlink-resolved one is always tried.
//
// A worktree stays listed while git records it, even after its .git file is
// gone: git worktree remove, like rm -r, can delete the .git file first and the
// rest of the checkout after it, and a walk in between must not index what is
// left. git worktree prune drops the record of a checkout without a .git file.
//
// A root without a .git entry costs one stat, so walks of subtrees and of
// directories outside a repository pay almost nothing.
func NestedWorktreeTops(root string, aliases ...string) []string {
	worktrees, ok := WorktreeRecordsDir(root)
	if !ok {
		return nil
	}
	common := filepath.Dir(worktrees)
	admins, err := ReadDirUnsorted(worktrees)
	if err != nil || len(admins) == 0 {
		return nil
	}
	spellings := append([]string{root}, aliases...)
	if resolved, err := filepath.EvalSymlinks(root); err == nil && resolved != root {
		spellings = append(spellings, resolved)
	}
	var tops []string
	for _, admin := range admins {
		adminDir := filepath.Join(common, "worktrees", admin.Name())
		b, err := os.ReadFile(filepath.Join(adminDir, "gitdir"))
		if err != nil {
			continue
		}
		top := filepath.Dir(resolveFrom(adminDir, strings.TrimSpace(string(b))))
		for _, spelling := range spellings {
			rel, err := filepath.Rel(spelling, top)
			if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				tops = append(tops, filepath.Join(root, rel))
				break
			}
		}
	}
	return tops
}

// WorktreeRecordsDir returns <common git dir>/worktrees of root's repository,
// where git records its linked worktrees, and false when root has no .git
// entry. The directory need not exist. Its mtime changes when git adds or
// drops a record, so a cache of NestedWorktreeTops can test it with one stat.
func WorktreeRecordsDir(root string) (string, bool) {
	gitDir, ok := GitDir(root)
	if !ok {
		return "", false
	}
	common := gitDir
	if b, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		common = resolveFrom(gitDir, strings.TrimSpace(string(b)))
	}
	return filepath.Join(common, "worktrees"), true
}

// NestedWorktreeSet is NestedWorktreeTops as a set, nil when
// there are none, so that the common case is a lookup in a nil map.
func NestedWorktreeSet(root string) map[string]struct{} {
	tops := NestedWorktreeTops(root)
	if len(tops) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(tops))
	for _, top := range tops {
		set[top] = struct{}{}
	}
	return set
}

// ReadDirUnsorted lists a directory without sorting the entries. os.ReadDir and
// filepath.WalkDir both sort every directory they read; the indexer keys rows by
// path and does not care about order, so the sort is pure cost.
func ReadDirUnsorted(dir string) ([]fs.DirEntry, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	return entries, err
}

// CollectElixirFilesParallel returns the paths of every .ex/.exs file below root,
// skipping the same directories and nested worktrees as WalkElixirFiles. It fans the traversal out
// across all cores: on a large monorepo the single-threaded walk is a real share
// of a cold index, and each directory read is an independent syscall.
//
// The returned order is unspecified. Callers key rows by path, so traversal
// order does not affect any query result.
func CollectElixirFilesParallel(root string) []string {
	// A root that is a file is yielded alone, as WalkElixirFiles does.
	if info, err := os.Stat(root); err == nil && !info.IsDir() {
		if IsElixirFile(root) {
			return []string{root}
		}
		return nil
	}
	recorded := NestedWorktreeSet(root)
	workers := runtime.NumCPU()
	sem := make(chan struct{}, workers)

	var (
		mu    sync.Mutex
		files []string
		wg    sync.WaitGroup
	)

	var walk func(dir string)
	walk = func(dir string) {
		defer wg.Done()

		if _, ok := recorded[dir]; ok && dir != root {
			return
		}
		entries, err := ReadDirUnsorted(dir)
		if err != nil {
			return
		}
		if dir != root && GitFileFromEntries(dir, entries).Nested() {
			return
		}

		var local []string
		for _, e := range entries {
			name := e.Name()
			path := filepath.Join(dir, name)

			// IsDir() is false for a symlink to a directory, so symlinked trees
			// are not descended into, as in WalkElixirFiles.
			if e.IsDir() {
				if skipDir(name) {
					continue
				}
				wg.Add(1)
				select {
				case sem <- struct{}{}:
					go func(d string) {
						defer func() { <-sem }()
						walk(d)
					}(path)
				default:
					// Pool is saturated; recurse inline rather than queue
					// unbounded goroutines.
					walk(path)
				}
				continue
			}
			if IsElixirFile(path) {
				local = append(local, path)
			} else if name[0] == '.' {
				RemoveStaleRenameTemp(path)
			}
		}

		if len(local) > 0 {
			mu.Lock()
			files = append(files, local...)
			mu.Unlock()
		}
	}

	wg.Add(1)
	walk(root)
	wg.Wait()
	return files
}
