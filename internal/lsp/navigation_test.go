package lsp

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

// checkNavigation starts at every occurrence, including the declaration.
// Lines are 1-based, with the declaration first and one occurrence of
// name per listed line (ASCII fixtures only). The expected sites come
// from the fixture, never from Dexter's references or rename collector.
func checkNavigation(t *testing.T, src, name string, lines []int) string {
	t.Helper()
	return checkNavigationSites(t, src, name, navigationSites{lines: lines})
}

type navigationSites struct {
	lines       []int // declaration followed by references
	except      []int // except: keys are edited but are not references
	renameAlso  []int // other arities of this name, renamed together
	lastOnLines []int // the second of two occurrences on each of these lines
}

func checkNavigationSites(t *testing.T, src, name string, sites navigationSites) string {
	t.Helper()
	lines := append(slices.Clone(sites.lines), sites.except...)
	s, cleanup := setupTestServer(t)
	defer cleanup()
	const rel = "lib/worker.ex"
	path := filepath.Join(s.projectRoot, rel)
	indexFile(t, s.store, s.projectRoot, rel, src)
	doc := pathToURI(path)
	s.docs.Set(string(doc), src)
	text := strings.Split(src, "\n")
	want := slices.Clone(text)
	cols := make(map[int]int)
	edits := append(lines, sites.renameAlso...)
	for _, line := range edits {
		if line < 1 || line > len(text) {
			t.Fatalf("line %d out of range", line)
		}
		col := strings.Index(text[line-1], name)
		if slices.Contains(sites.lastOnLines, line) {
			col = strings.LastIndex(text[line-1], name)
		}
		if col < 0 {
			t.Fatalf("missing %s at line %d", name, line)
		}
		cols[line] = col
		want[line-1] = text[line-1][:col] + "execute" + text[line-1][col+len(name):]
	}

	heads := navigationHeads(text, cols, name)
	target := heads[lines[0]]
	if target.name != name || target.col != cols[lines[0]] {
		t.Fatalf("expected a declaration of %s on line %d, got %+v", name, lines[0], target)
	}
	signature := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(text[target.line-1]), " do"), ",")
	expected := strings.Join(want, "\n")
	var renamed string
	for _, line := range lines {
		l, c := uint32(line-1), uint32(cols[line])
		defs := definitionAt(t, s, string(doc), l, c)
		if len(defs) != 1 || defs[0].URI != doc || int(defs[0].Range.Start.Line)+1 != lines[0] {
			t.Fatalf("cursor line %d: definitions %v, want line %d", line, defs, lines[0])
		}
		hover := hoverAt(t, s, string(doc), l, c)
		if hover == nil || !strings.HasPrefix(hover.Contents.Value, "```elixir\n"+signature+"\n") {
			t.Errorf("cursor line %d: hover %v, want declaration %q", line, hover, signature)
		}
		item := target.prepare(t, s, doc, line, cols[line])
		if line == target.line {
			// All occurrences must prepare the same identity, so expand it
			// just once, before rename temporarily changes the index.
			target.checkHierarchy(t, s, item, sites.lines[1:], heads)
		} else if strings.HasPrefix(text[line-1][cols[line]+len(name):], "(") && target.arity > 0 {
			target.checkArguments(t, s, doc, l, c, heads[line].module, text[line-1], path)
		}
		var got []int
		for _, ref := range referencesAt(t, s, string(doc), l, c) {
			if ref.URI != doc {
				t.Fatalf("cursor line %d: unexpected reference %v", line, ref)
			}
			got = append(got, int(ref.Range.Start.Line)+1)
		}
		slices.Sort(got)
		if !slices.Equal(got, sites.lines[1:]) {
			t.Fatalf("cursor line %d: references %v, want %v", line, got, sites.lines[1:])
		}
		r := prepareRenameAt(t, s, string(doc), l, c)
		if r == nil || r.Start != (protocol.Position{Line: l, Character: c}) || r.End != (protocol.Position{Line: l, Character: c + uint32(len(name))}) {
			t.Fatalf("cursor line %d: unexpected rename range %v", line, r)
		}
		edit := renameAt(t, s, string(doc), l, c, "execute")
		if edit == nil || len(edit.Changes) != 1 || len(edit.Changes[doc]) != len(edits) || len(edit.DocumentChanges) != 0 {
			t.Fatalf("cursor line %d: expected %d edits in %s", line, len(edits), doc)
		}
		renamed = bufferAfterEdits(t, edit, path, src)
		if renamed != expected {
			t.Fatalf("cursor line %d: wrong rename:\n%s", line, renamed)
		}
		// Rename indexes the proposed edits even when the editor never
		// applies them. Restore the original before the next cursor.
		if edit.indexed != nil {
			<-edit.indexed
		}
		if err := s.reindexForRename([]string{path}); err != nil {
			t.Fatal(err)
		}
	}
	return renamed
}

// Fixture convention: top-level modules, two-space def heads with simple
// parameter lists, and semicolon-separated siblings. Indented defs in a
// quote do not own compile-time unquotes; those belong to the outer macro.
// Don't ask Dexter to tell us what should be a caller or its arity.
type navigationHead struct {
	module, name, params, kind string
	line, col, arity           int
}

var navigationDef = regexp.MustCompile(`(?:^  |; +|\()(def(?:guard|macro)?p?) +(\w+[?!]?)\(([^)]*)\)`)

func navigationHeads(text []string, cols map[int]int, name string) map[int]navigationHead {
	heads := make(map[int]navigationHead, len(cols))
	var module, caller navigationHead
	for i, row := range text {
		line := i + 1
		if rest, ok := strings.CutPrefix(row, "defmodule "); ok {
			mod, _, _ := strings.Cut(rest, " ")
			module = navigationHead{module: mod, line: line}
			caller = module
		}
		if strings.HasPrefix(row, "  @") || strings.HasPrefix(row, "  defstruct ") {
			caller = module
		}
		col, selected := cols[line]
		owner := caller
		for _, m := range navigationDef.FindAllStringSubmatchIndex(row, -1) {
			caller = navigationHead{
				module: module.module, kind: row[m[2]:m[3]], name: row[m[4]:m[5]],
				params: row[m[6]:m[7]], line: line, col: m[4],
			}
			if nested, ok := strings.CutPrefix(row, "  defmodule "); ok {
				short, _, _ := strings.Cut(nested, ",")
				caller.module += "." + short
			}
			if caller.params != "" {
				caller.arity = 1 + strings.Count(caller.params, ",")
			}
			if caller.col <= col {
				owner = caller
			}
		}
		// Keyword and tuple import keys name a function, but aren't calls.
		if selected && !strings.HasPrefix(row[col+len(name):], ":") && !strings.HasSuffix(row[:col], "{:") {
			heads[line] = owner
		}
	}
	return heads
}

func (h navigationHead) identity() string {
	if h.name == "" {
		return h.module
	}
	return fmt.Sprintf("%s.%s/%d", h.module, h.name, h.arity)
}

func (h navigationHead) matches(item protocol.CallHierarchyItem, doc protocol.DocumentURI, outgoing bool) bool {
	name := h.identity()
	if outgoing {
		name = h.module + "." + h.name // arity is in Data, not the outgoing label
	}
	return item.Name == name && item.URI == doc && int(item.Range.Start.Line)+1 == h.line &&
		hierarchyField(item.Data, "module") == h.module && hierarchyField(item.Data, "function") == h.name &&
		hierarchyField(item.Data, "arity") == strconv.Itoa(h.arity) && hierarchyField(item.Data, "quoted") == ""
}

func (h navigationHead) prepare(t *testing.T, s *Server, doc protocol.DocumentURI, line, col int) protocol.CallHierarchyItem {
	t.Helper()
	items, err := s.PrepareCallHierarchy(t.Context(), &protocol.CallHierarchyPrepareParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: doc},
			Position:     protocol.Position{Line: uint32(line - 1), Character: uint32(col + len(h.name)/2)},
		},
	})
	// A declaration with defaults prepares the first exported arity;
	// an incoming caller names the full clause that contains the call.
	if line == h.line {
		h.arity -= strings.Count(h.params, `\\`)
	}
	if err != nil || len(items) != 1 || !h.matches(items[0], doc, false) {
		t.Fatalf("cursor line %d: prepared hierarchy %v, %v, want %s at line %d", line, items, err, h.identity(), h.line)
	}
	return items[0]
}

func (target navigationHead) checkHierarchy(t *testing.T, s *Server, item protocol.CallHierarchyItem, refs []int, heads map[int]navigationHead) {
	t.Helper()
	doc := item.URI
	// Incoming groups by clause, outgoing by callable across clauses.
	incoming := make(map[int]navigationHead)
	outgoing := make(map[string][]int)
	for _, line := range refs {
		caller, call := heads[line]
		if !call {
			continue
		}
		incoming[line] = caller
		if caller.name != "" { // a module body cannot be expanded
			name := caller.identity()
			outgoing[name] = append(outgoing[name], line)
		}
	}
	in, err := s.IncomingCalls(t.Context(), &protocol.CallHierarchyIncomingCallsParams{Item: item})
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range in {
		if len(call.FromRanges) == 0 {
			t.Errorf("%s incoming from %s without a call site", item.Name, call.From.Name)
		}
		for _, r := range call.FromRanges {
			line := int(r.Start.Line) + 1
			h, ok := incoming[line]
			if !ok || !h.matches(call.From, doc, false) {
				t.Errorf("%s incoming line %d: got %+v, want %s at line %d", item.Name, line, call.From, h.identity(), h.line)
			}
			delete(incoming, line)
		}
	}
	if len(incoming) != 0 {
		t.Errorf("%s missing incoming calls: %+v", item.Name, incoming)
	}
	for _, line := range refs {
		h := heads[line]
		name := h.identity()
		want := outgoing[name]
		if len(want) == 0 || line != want[0] {
			continue
		}
		caller := h.prepare(t, s, doc, h.line, h.col)
		out, err := s.OutgoingCalls(t.Context(), &protocol.CallHierarchyOutgoingCallsParams{Item: caller})
		if err != nil {
			t.Fatal(err)
		}
		var got []int
		for _, call := range out {
			if !target.matches(call.To, doc, true) {
				continue // unrelated callees, including other arities
			}
			for _, r := range call.FromRanges {
				got = append(got, int(r.Start.Line)+1)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s outgoing to %s: lines %v, want %v (all: %+v)", name, item.Name, got, want, out)
		}
	}
}

func (h navigationHead) checkArguments(t *testing.T, s *Server, doc protocol.DocumentURI, l, c uint32, module, line, providerPath string) {
	t.Helper()
	args := strings.Split(h.params, ",")
	for i := range args {
		args[i] = strings.TrimSpace(args[i])
	}
	want := h.name + "(" + strings.Join(args, ", ") + ")"
	sig, err := s.SignatureHelp(t.Context(), &protocol.SignatureHelpParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: doc},
			Position:     protocol.Position{Line: l, Character: c + uint32(len(h.name)+1)},
		},
	})
	if err != nil || sig == nil || int(sig.ActiveSignature) >= len(sig.Signatures) ||
		sig.Signatures[sig.ActiveSignature].Label != want || len(sig.Signatures[sig.ActiveSignature].Parameters) != h.arity {
		t.Errorf("cursor line %d: signature %v, %v, want %q", l+1, sig, err, want)
	}
	label := h.name + "/" + strconv.Itoa(h.arity)
	var matches []protocol.CompletionItem
	for _, item := range completionAt(t, s, string(doc), l, c+uint32(max(1, len(h.name)-1))) {
		if item.Label == label {
			matches = append(matches, item)
		}
	}
	if len(matches) != 1 {
		t.Errorf("cursor line %d: completions for %s = %v, want one from %s", l+1, label, matches, h.module)
		return
	}
	item := matches[0]
	if data, ok := item.Data.(map[string]any); ok {
		if data["filePath"] != providerPath || data["line"] != h.line {
			t.Errorf("cursor line %d: completion %+v, want %s at %s:%d", l+1, item, h.identity(), providerPath, h.line)
		}
	} else if module != h.module || item.Detail != h.kind {
		t.Errorf("cursor line %d: completion %+v, want %s", l+1, item, h.identity())
	}
	// The label alone cannot distinguish providers. Local buffer items
	// have no location metadata, so also check the actual argument names.
	// In these valid fixtures a unary call with empty parentheses
	// receives its argument from a pipe, possibly on an earlier line.
	if h.arity == 1 && strings.HasPrefix(line[int(c)+len(h.name):], "()") {
		if item.InsertText != h.name+"()" {
			t.Errorf("cursor line %d: %s received piped argument twice: %q", l+1, label, item.InsertText)
		}
	} else if !strings.Contains(line[:c], "|>") {
		for i, arg := range args {
			args[i] = fmt.Sprintf("${%d:%s}", i+1, arg)
		}
		snippet := h.name + "(" + strings.Join(args, ", ") + ")$0"
		if item.InsertTextFormat != protocol.InsertTextFormatSnippet || item.InsertText != snippet {
			t.Errorf("cursor line %d: %s completion %q, want %q", l+1, label, item.InsertText, snippet)
		}
	}
}

func TestNavigationOverloads(t *testing.T) {
	const src = `defmodule SharedLib.Tools do
  def format(value), do: value
  def format(item, tag), do: {tag, item}
end
defmodule MyApp.Worker do
  def run(value), do: SharedLib.Tools.format(value)
  def run(value, tag) do
    import SharedLib.Tools, only: [format: 1]
    item = format(value)
    SharedLib.Tools.format(item, tag)
  end
end
`
	one, two := []int{2, 6, 8, 9}, []int{3, 10}
	checkNavigationSites(t, src, "format", navigationSites{lines: one, renameAlso: two})
	checkNavigationSites(t, src, "format", navigationSites{lines: two, renameAlso: one})
}

func TestNavigationWrappedReceiver(t *testing.T) {
	const src = `defmodule Worker do
  def run(x), do: {:other, x}
end

defmodule MyApp.Worker do
  def run(x), do: {:target, x}
end

defmodule MyApp.Caller do
  def call(x), do: MyApp.
    Worker.
    run(x)
  def other(x), do: Worker.run(x)
end
`
	checkNavigation(t, src, "run", []int{6, 12})
	checkNavigation(t, src, "run", []int{2, 13})
}

func TestNavigationDynamicReceiver(t *testing.T) {
	// Even in an incomplete buffer, a variable prefix must not turn
	// its suffix into a reference to the top-level Worker module.
	const src = `defmodule Worker do
  def run(x), do: x
end
defmodule MyApp.Caller do
  def call(mod, x), do: mod.Worker.
    run(x)
  def direct(x), do: Worker.run(x)
end
`
	checkNavigation(t, src, "run", []int{2, 7})
	tf := NewTokenizedFile(src)
	if ctx := tf.ExpressionAtCursor(5, 4); !ctx.Empty() {
		t.Errorf("dynamic call resolved to %+v", ctx)
	}
	if ctx := tf.CompletionContextAtCursor(5, 6); !ctx.Empty() {
		t.Errorf("dynamic completion resolved to %+v", ctx)
	}
	if expr, _, ok := tf.CallContextAtCursor(5, 8); ok {
		t.Errorf("dynamic signature resolved to %q", expr)
	}
}

func TestNavigationSelfUnderAlias(t *testing.T) {
	const src = `defmodule Other.Worker do
  def run(other), do: {:other, other}
end
defmodule MyApp.Worker do
  alias Other, as: MyApp
  def run(value), do: {:self, value}
  def local(x), do: __MODULE__.run(x)
  def remote(x), do: MyApp.Worker.run(x)
end
`
	local := checkNavigation(t, src, "run", []int{6, 7})
	remote := checkNavigation(t, src, "run", []int{2, 8})
	const checks = "{:self, 1} = MyApp.Worker.local(1)\n{:other, 2} = MyApp.Worker.remote(2)\n"
	for _, code := range []string{src, local, remote} {
		checkElixir(t, code+checks)
	}
}

func TestNavigationSplitPipeCompletion(t *testing.T) {
	const src = `defmodule Worker do
  def run(other), do: other
end
defmodule MyApp.Worker do
  def run(value), do: value
end
defmodule MyApp.Client do
  def call(x), do: x |> MyApp. # receiver
    Worker.
    run()
end
`
	s, cleanup := setupTestServer(t)
	defer cleanup()
	const rel = "lib/worker.ex"
	indexFile(t, s.store, s.projectRoot, rel, src)
	doc := pathToURI(filepath.Join(s.projectRoot, rel))
	s.docs.Set(string(doc), src)
	for _, pos := range []protocol.Position{{Line: 8, Character: 11}, {Line: 9, Character: 6}} {
		items := completionAt(t, s, string(doc), pos.Line, pos.Character)
		var matches []protocol.CompletionItem
		for _, item := range items {
			if item.Label == "run/1" {
				matches = append(matches, item)
			}
		}
		var data map[string]any
		if len(matches) == 1 {
			data, _ = matches[0].Data.(map[string]any)
		}
		if data["line"] != 5 || matches[0].InsertText != "run()" {
			t.Errorf("pipe completion at %+v: want MyApp.Worker.run() without the piped argument, got %+v", pos, matches)
		}
	}
}

func TestNavigationVariations(t *testing.T) {
	const head = `defmodule Worker do
  def run(x), do: {:other, x}
end

defmodule MyApp.Worker do
  def run(x)
      when is_integer(x) and
             x > 0 do
    {:target, x}
  end
end

defmodule MyApp.Caller do
  alias MyApp, as: Team
  alias MyApp.Worker, as: Provider
  def other(x), do: Worker.run(x)
`
	var src, assertions strings.Builder
	src.WriteString(head)
	lines := []int{6}
	line := strings.Count(head, "\n")
	separators := []string{".", ".\n    ", "\n    .", ". # next\n    ", " . "}
	for _, prefix := range []string{"MyApp", "Team", "Provider"} {
		joins := separators
		if prefix == "Provider" {
			joins = []string{""}
		}
		for _, join := range joins {
			mod := prefix
			if join != "" {
				mod += join + "Worker"
			}
			for _, dot := range separators {
				for _, form := range []string{"%s(x)", "x |> %s()", "(&%s/1).(x)"} {
					n := len(lines)
					call := fmt.Sprintf(form, mod+dot+"run")
					fmt.Fprintf(&src, "  def check_%d(x), do: %s\n", n, call)
					line += 1 + strings.Count(call, "\n")
					lines = append(lines, line)
					fmt.Fprintf(&assertions, "{:target, 1} = MyApp.Caller.check_%d(1)\n", n)
				}
			}
		}
	}
	src.WriteString("end\n")
	assertions.WriteString("{:other, 1} = MyApp.Caller.other(1)\n")
	renamed := checkNavigation(t, src.String(), "run", lines)
	t.Logf("checked %d call shapes", len(lines)-1)
	t.Run("Elixir", func(t *testing.T) {
		checkElixir(t, src.String()+assertions.String())
		checkElixir(t, renamed+assertions.String())
	})
}

func checkElixir(t *testing.T, code string) {
	t.Helper()
	elixir, err := exec.LookPath("elixir")
	if err != nil || testing.Short() {
		t.Skip("compiler check requires elixir and a non-short test run")
	}
	cmd := exec.Command(elixir, "-e", "Code.eval_string(IO.read(:stdio, :eof))")
	cmd.Stdin = strings.NewReader(code)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Elixir: %v\n%s", err, out)
	}
}
