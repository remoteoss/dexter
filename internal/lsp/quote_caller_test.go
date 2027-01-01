package lsp

import (
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

const quoteCallerTools = `defmodule Lib.Tools do
  def tag(x), do: {:tools, x}
end
defmodule Lib.Other do
  def tag(x), do: {:other, x}
end
`

const quoteCallerBase = `defmodule Lib.Base do
  def run(x), do: {:export, x}
  defmacro __using__(_) do
    quote do
      def run(x), do: Lib.Tools.tag(x)
      def both(x), do: {Lib.Tools.tag(x), unquote(Macro.escape(Lib.Tools.tag(2)))}
      def split(x) do
        {Lib.Tools.tag(x), unquote(Macro.escape(Lib.Other.tag(3)))}
      end
    end
  end
end
`

func TestNavigationUnquotedCaller(t *testing.T) {
	// Only the unquoted call is Lib.Other's, even on a line with a
	// same-named call in the generated function.
	const src = quoteCallerTools + quoteCallerBase
	renamed := checkNavigationSites(t, src, "tag", navigationSites{lines: []int{5, 14}, lastOnLines: []int{14}})
	const assertions = `defmodule MyApp.Worker do
  use Lib.Base
end
{:export, 1} = Lib.Base.run(1)
{:tools, 1} = MyApp.Worker.run(1)
{{:tools, 1}, {:tools, 2}} = MyApp.Worker.both(1)
{{:tools, 1}, {:other, 3}} = MyApp.Worker.split(1)
`
	t.Run("Elixir", func(t *testing.T) {
		checkElixir(t, src+assertions)
		checkElixir(t, renamed+assertions)
	})
}

func TestCallHierarchyQuotedCaller(t *testing.T) {
	for _, layout := range []string{"together", "separate"} {
		t.Run(layout, func(t *testing.T) {
			tools := bbFile{"lib/tools.ex", quoteCallerTools}
			base := bbFile{"lib/base.ex", quoteCallerBase}
			files := []bbFile{tools, base}
			offset := 0
			if layout == "together" {
				offset = strings.Count(tools.src, "\n")
				tools.src += base.src
				base = tools
				files = []bbFile{tools}
			}
			s, cleanup := bbServer(t, files...)
			defer cleanup()
			toolsURI := protocol.DocumentURI(bbOpen(t, s, tools))
			baseURI := protocol.DocumentURI(bbOpen(t, s, base))
			target := navigationHead{module: "Lib.Tools", name: "tag", line: 2, arity: 1}
			item := target.prepare(t, s, toolsURI, 2, len("  def "))
			in, err := s.IncomingCalls(t.Context(), &protocol.CallHierarchyIncomingCallsParams{Item: item})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]struct {
				head, site int
				quoted     string
			}{
				"run":       {5, 5, "true"},
				"both":      {6, 6, "true"},
				"__using__": {3, 6, ""},
				"split":     {7, 8, "true"},
			}
			for _, edge := range in {
				from := edge.From
				module, name, arity, _ := extractCallHierarchyArity(from.Data)
				w, ok := want[name]
				if !ok || module != "Lib.Base" || arity != 1 || from.Name != "Lib.Base."+name+"/1" || from.URI != baseURI ||
					from.Kind != protocol.SymbolKindFunction || hierarchyField(from.Data, "quoted") != w.quoted ||
					int(from.Range.Start.Line)+1 != offset+w.head || !slices.Equal(edge.FromRanges, []protocol.Range{lineRange(offset + w.site - 1)}) {
					t.Errorf("unexpected incoming edge: %+v", edge)
					continue
				}
				delete(want, name)
				out, err := s.OutgoingCalls(t.Context(), &protocol.CallHierarchyOutgoingCallsParams{Item: from})
				if err != nil || !slices.ContainsFunc(out, func(e protocol.CallHierarchyOutgoingCall) bool {
					return target.matches(e.To, toolsURI, true) && slices.Equal(e.FromRanges, edge.FromRanges)
				}) {
					t.Errorf("expanding %s: %+v, %v", from.Name, out, err)
				}
			}
			if len(want) > 0 {
				t.Errorf("missing incoming edges: %v", want)
			}
			// MCP asks for callers by name without an arity.
			var names []string
			for _, c := range s.NewCallerResolver().CallersOf(baseURI.Filename(), offset+6, "Lib.Tools", "tag", -1, false) {
				names = append(names, c.Name())
			}
			slices.Sort(names)
			if !slices.Equal(names, []string{"Lib.Base.__using__/1", "Lib.Base.both/1"}) {
				t.Errorf("name-only callers: %v", names)
			}
		})
	}
}
