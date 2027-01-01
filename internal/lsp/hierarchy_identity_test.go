package lsp

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

type hierarchyNode struct {
	file         bbFile
	module, name string
	arity, line  int
}

type hierarchyEdge struct {
	node hierarchyNode
	site int // 1-based line of the call, not necessarily the caller's head
}

func (n hierarchyNode) matches(s *Server, item protocol.CallHierarchyItem, outgoing bool) bool {
	h := navigationHead{module: n.module, name: n.name, arity: n.arity, line: n.line}
	return h.matches(item, pathToURI(filepath.Join(s.projectRoot, n.file.rel)), outgoing)
}

// Expand the actual prepared item, checking both its displayed declaration and
// the identity the client sends back. A missing declaration has no line.
func (n hierarchyNode) check(t *testing.T, s *Server, cursor bbFile, marker, kind string, in, out []hierarchyEdge) {
	t.Helper()
	if !strings.Contains(marker, n.name) {
		t.Fatalf("missing %s in cursor marker %q", n.name, marker)
	}
	line, col := bbPos(t, cursor.src, marker, n.name)
	items, err := s.PrepareCallHierarchy(t.Context(), &protocol.CallHierarchyPrepareParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(bbOpen(t, s, cursor))},
			Position:     protocol.Position{Line: line, Character: col},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n.line == 0 {
		if len(items) != 0 {
			t.Errorf("%s: unexpected hierarchy %+v", marker, items)
		}
		return
	}
	if len(items) != 1 || !n.matches(s, items[0], false) || items[0].Detail != kind || items[0].Kind != protocol.SymbolKindFunction {
		t.Errorf("%s: prepared %+v, want %s %s.%s/%d at %s:%d", marker, items, kind, n.module, n.name, n.arity, n.file.rel, n.line)
		return
	}
	incoming, err := s.IncomingCalls(t.Context(), &protocol.CallHierarchyIncomingCallsParams{Item: items[0]})
	if err != nil {
		t.Fatal(err)
	}
	outgoing, err := s.OutgoingCalls(t.Context(), &protocol.CallHierarchyOutgoingCallsParams{Item: items[0]})
	if err != nil {
		t.Fatal(err)
	}
	check := func(want []hierarchyEdge, item protocol.CallHierarchyItem, sites []protocol.Range, outgoing bool) []hierarchyEdge {
		t.Helper()
		if len(sites) == 0 {
			t.Errorf("%s: missing call site for %+v", marker, item)
		}
		for _, site := range sites {
			i := slices.IndexFunc(want, func(e hierarchyEdge) bool {
				return e.site == int(site.Start.Line)+1 && e.node.matches(s, item, outgoing)
			})
			if i < 0 {
				t.Errorf("%s: unexpected edge %+v at line %d", marker, item, site.Start.Line+1)
				continue
			}
			want = slices.Delete(want, i, i+1)
		}
		return want
	}
	in, out = slices.Clone(in), slices.Clone(out)
	for _, c := range incoming {
		in = check(in, c.From, c.FromRanges, false)
	}
	for _, c := range outgoing {
		out = check(out, c.To, c.FromRanges, true)
	}
	for _, e := range in {
		t.Errorf("%s: missing incoming %s.%s/%d at %s:%d", marker, e.node.module, e.node.name, e.node.arity, e.node.file.rel, e.site)
	}
	for _, e := range out {
		t.Errorf("%s: missing outgoing %s.%s/%d at %s:%d", marker, e.node.module, e.node.name, e.node.arity, n.file.rel, e.site)
	}
}

func TestCallHierarchySourceIdentity(t *testing.T) {
	tools := bbFile{"lib/tools.ex", `defmodule SharedLib.Tools do
  @type format(value) :: value
  def format(value), do: helper(value)
  defp helper(value), do: value
  def render(value, opts \\ []), do: helper({value, opts})
  def render(), do: :empty
end
`}
	other := bbFile{"lib/other.ex", `defmodule SharedLib.Other do
  def format(value), do: value
end
`}
	caller := bbFile{"lib/caller.ex", `defmodule MyApp.Caller do
  def bad(), do: SharedLib.Tools.format()
  def capture(), do: &SharedLib.Tools.format/2
  @spec good(SharedLib.Tools.format(integer())) :: integer()
  def good(x) do
    SharedLib.Tools.format(x)
  end
  def other(x), do: SharedLib.Other.format(x)
  def short(x), do: SharedLib.Tools.render(x)
  def full(x), do: SharedLib.Tools.render(x, [])
  def empty(), do: SharedLib.Tools.render()
end
`}
	s, cleanup := bbServer(t, tools, other, caller)
	defer cleanup()
	for _, marker := range []string{"Tools.format()", "&SharedLib.Tools.format/2", "Tools.format(integer())"} {
		hierarchyNode{name: "format"}.check(t, s, caller, marker, "", nil, nil)
	}
	bad := hierarchyNode{caller, "MyApp.Caller", "bad", 0, 2}
	bad.check(t, s, caller, "def bad", "def", nil, nil)
	format := hierarchyNode{tools, "SharedLib.Tools", "format", 1, 3}
	helper := hierarchyNode{tools, "SharedLib.Tools", "helper", 1, 4}
	good := hierarchyNode{caller, "MyApp.Caller", "good", 1, 5}
	in, out := []hierarchyEdge{{good, 6}}, []hierarchyEdge{{helper, 3}}
	format.check(t, s, tools, "def format", "def", in, out)
	format.check(t, s, caller, "Tools.format(x)", "def", in, out)
	good.check(t, s, caller, "def good", "def", nil, []hierarchyEdge{{format, 6}})

	render := hierarchyNode{tools, "SharedLib.Tools", "render", 1, 5}
	in = []hierarchyEdge{
		{hierarchyNode{caller, "MyApp.Caller", "short", 1, 9}, 9},
		{hierarchyNode{caller, "MyApp.Caller", "full", 1, 10}, 10},
	}
	out = []hierarchyEdge{{helper, 5}}
	render.check(t, s, tools, "def render(value", "def", in, out)
	render.check(t, s, caller, "Tools.render(x)", "def", in, out)
	render.arity = 2
	render.check(t, s, caller, "Tools.render(x, [])", "def", in, out)
	empty := hierarchyNode{caller, "MyApp.Caller", "empty", 0, 11}
	hierarchyNode{tools, "SharedLib.Tools", "render", 0, 6}.check(t, s, caller, "Tools.render()", "def", []hierarchyEdge{{empty, 11}}, nil)
}

func TestCallHierarchyGeneratedIdentity(t *testing.T) {
	elixirc, err := exec.LookPath("elixirc")
	if err != nil || testing.Short() {
		t.Skip("requires Elixir compiler")
	}
	tools := bbFile{"lib/tools.ex", `defmodule SharedLib.Tools do
  def format(), do: :empty
  for name <- [:format, :render] do
    def unquote(name)(x), do: x
    defmacro unquote(name)(x, _opts), do: x
  end
end
`}
	caller := bbFile{"lib/caller.ex", `defmodule MyApp.Caller do
  require SharedLib.Tools
  def empty(), do: SharedLib.Tools.format()
  def one(x), do: SharedLib.Tools.format(x)
  def two(x), do: SharedLib.Tools.format(x, [])
  def macro_call(x), do: SharedLib.Tools.render(x, [])
  def single(x), do: SharedLib.Tools.render(x)
  def missing(), do: SharedLib.Tools.render()
end
`}
	s, cleanup := bbServer(t, tools, caller)
	defer cleanup()
	cmd := exec.Command(elixirc, "-o", "_build/dev/lib/my_app/ebin", tools.rel)
	cmd.Dir = s.projectRoot
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile generated overloads: %v\n%s", err, output)
	}
	for _, tc := range []struct {
		name, kind, from, marker string
		arity, line, site        int
	}{
		{"format", "def", "empty", "format()", 0, 2, 3},
		{"format", "def", "one", "format(x)", 1, 4, 4},
		{"format", "defmacro", "two", "format(x, [])", 2, 5, 5},
		{"render", "defmacro", "macro_call", "render(x, [])", 2, 5, 6},
		{"render", "def", "single", "render(x)", 1, 4, 7},
	} {
		target := hierarchyNode{tools, "SharedLib.Tools", tc.name, tc.arity, tc.line}
		from := hierarchyNode{caller, "MyApp.Caller", tc.from, 1, tc.site}
		if tc.from == "empty" {
			from.arity = 0
		}
		target.check(t, s, caller, tc.marker, tc.kind, []hierarchyEdge{{from, tc.site}}, nil)
		from.check(t, s, caller, "def "+tc.from, "def", nil, []hierarchyEdge{{target, tc.site}})
	}
	hierarchyNode{name: "render"}.check(t, s, caller, "render()", "", nil, nil)
	hierarchyNode{caller, "MyApp.Caller", "missing", 0, 8}.check(t, s, caller, "def missing", "def", nil, nil)
}

func TestCallHierarchyBareGeneratedOverload(t *testing.T) {
	elixirc, err := exec.LookPath("elixirc")
	if err != nil || testing.Short() {
		t.Skip("requires Elixir compiler")
	}
	worker := func(rel, module, binding string) bbFile {
		return bbFile{rel, `defmodule ` + module + ` do
  ` + binding + `
  for name <- [:tag] do
    @doc "Generated tag"
    def unquote(name)(x), do: x
  end
  def run(x), do: tag(x)
  def piped(x), do: x |> tag()
  def remote(x), do: __MODULE__.tag(x)
end
`}
	}
	source := worker("lib/source.ex", "MyApp.Source", "def tag(), do: :none")
	typed := worker("lib/typed.ex", "MyApp.Typed", "@type tag(a) :: a")
	imported := bbFile{"lib/consumer.ex", `defmodule MyApp.Consumer do
  import MyApp.Source, only: :functions
  def consume(x), do: tag(x)
end
defmodule MyApp.Reader do
  import MyApp.Source, only: :macros
  import MyApp.Typed, only: :functions
  def read(x), do: tag(x)
end
`}
	s, cleanup := bbServer(t, source, typed, imported)
	defer cleanup()
	cmd := exec.Command(elixirc, "-o", "_build/dev/lib/my_app/ebin", source.rel, typed.rel, imported.rel)
	cmd.Dir = s.projectRoot
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile generated functions: %v\n%s", err, output)
	}
	for _, tc := range []struct {
		file     bbFile
		module   string
		consumer hierarchyNode
		ref      string
	}{
		{source, "MyApp.Source", hierarchyNode{imported, "MyApp.Consumer", "consume", 1, 3}, "lib/consumer.ex:3"},
		{typed, "MyApp.Typed", hierarchyNode{imported, "MyApp.Reader", "read", 1, 8}, "lib/consumer.ex:8"},
	} {
		f, mod := tc.file, tc.module
		target := hierarchyNode{f, mod, "tag", 1, 5}
		in := []hierarchyEdge{
			{hierarchyNode{f, mod, "run", 1, 7}, 7},
			{hierarchyNode{f, mod, "piped", 1, 8}, 8},
			{hierarchyNode{f, mod, "remote", 1, 9}, 9},
			{tc.consumer, tc.consumer.line},
		}
		wantRefs := []string{tc.ref, f.rel + ":5", f.rel + ":7", f.rel + ":8", f.rel + ":9"}
		markers := []string{"do: tag(x)", "|> tag()", "__MODULE__.tag(x)", "def " + tc.consumer.name + "(x), do: tag(x)"}
		for i, marker := range markers {
			from := in[i].node
			doc := bbOpen(t, s, from.file)
			target.check(t, s, from.file, marker, "def", in, nil)
			from.check(t, s, from.file, "def "+from.name, "def", nil, []hierarchyEdge{{target, from.line}})
			l, c := bbPos(t, from.file.src, marker, "tag")
			if got := bbLines(definitionAt(t, s, doc, l, c), s.projectRoot); !slices.Equal(got, []string{f.rel + ":5"}) {
				t.Errorf("%s %s definition: %v", mod, marker, got)
			}
			if h := hoverAt(t, s, doc, l, c); h == nil || !strings.Contains(h.Contents.Value, "Generated tag") || strings.Contains(h.Contents.Value, "def tag()") {
				t.Errorf("%s %s hover: %v", mod, marker, h)
			}
			p := protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(doc)}, Position: protocol.Position{Line: l, Character: c}}
			refs, err := s.References(t.Context(), &protocol.ReferenceParams{TextDocumentPositionParams: p, Context: protocol.ReferenceContext{IncludeDeclaration: true}})
			got := bbLines(refs, s.projectRoot)
			slices.Sort(got)
			if err != nil || !slices.Equal(got, wantRefs) {
				t.Errorf("%s %s references: %v, %v", mod, marker, got, err)
			}
			if r := prepareRenameAt(t, s, doc, l, c); r != nil {
				t.Errorf("%s %s offered rename of generated name: %v", mod, marker, r)
			}
			if edit, err := s.RenameEdit(t.Context(), &protocol.RenameParams{TextDocumentPositionParams: p, NewName: "execute"}); edit != nil {
				t.Fatalf("%s %s renamed a generated name: %v, %v", mod, marker, edit, err)
			}
			if marker != "|> tag()" {
				items := completionAt(t, s, doc, l, c+2)
				if !slices.ContainsFunc(items, func(item protocol.CompletionItem) bool {
					data, _ := item.Data.(map[string]any)
					return item.Label == "tag/1" && data["generatedModule"] == mod
				}) {
					t.Errorf("%s %s missing generated tag/1 completion: %v", mod, marker, labelsOf(items))
				}
				p.Position.Character += uint32(len("tag("))
				sig, err := s.SignatureHelp(t.Context(), &protocol.SignatureHelpParams{TextDocumentPositionParams: p})
				if err != nil || sig == nil || int(sig.ActiveSignature) >= len(sig.Signatures) || len(sig.Signatures[sig.ActiveSignature].Parameters) != 1 {
					t.Errorf("%s %s signature: %v, %v", mod, marker, sig, err)
				}
			}
		}
	}
	hierarchyNode{source, "MyApp.Source", "tag", 0, 2}.check(t, s, source, "def tag()", "def", nil, nil)
	hierarchyNode{name: "tag"}.check(t, s, typed, "@type tag", "", nil, nil)
	// Rename covers every arity, including the qualified call of the
	// computed head. It is unsafe even from the directly written tag/0.
	doc := bbOpen(t, s, source)
	l, c := bbPos(t, source.src, "def tag()", "tag")
	if r := prepareRenameAt(t, s, doc, l, c); r != nil {
		t.Errorf("source offered rename across a generated overload: %v", r)
	}
	p := protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(doc)}, Position: protocol.Position{Line: l, Character: c}}
	if edit, err := s.RenameEdit(t.Context(), &protocol.RenameParams{TextDocumentPositionParams: p, NewName: "execute"}); edit != nil || err == nil || !strings.Contains(err.Error(), "generated") {
		t.Fatalf("unsafe source rename: %v, %v", edit, err)
	}
}

// Without debug info the module line is the destination, but the identity
// still comes from the selected export, including on a bare call.
func TestCallHierarchyGeneratedFallbackIdentity(t *testing.T) {
	worker := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
   def run(x), do: render(x, [])
 end
 `}
	s, cleanup := setupTestServer(t)
	defer cleanup()
	indexAndCompile(t, s, "MyApp.Worker", worker.rel, worker.src, beamExport{"render", 1}, beamExport{"render", 2})
	run := hierarchyNode{worker, "MyApp.Worker", "run", 1, 2}
	render := hierarchyNode{worker, "MyApp.Worker", "render", 2, 1}
	render.check(t, s, worker, "render(x, [])", "def", []hierarchyEdge{{run, 2}}, nil)
	run.check(t, s, worker, "def run", "def", nil, []hierarchyEdge{{render, 2}})
}
