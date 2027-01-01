package lsp

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

type quoteConsumerSite struct {
	module, function, owner string
	arity                   int
}

// An importer's calls must not disappear when it moves out of the file
// containing the use. Only the declaration lives in the injector; the
// imported function belongs to the facade.
func TestImportBindingQuoteConsumers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		files  []bbFile
		calls  []quoteConsumerSite
		keys   []string
		checks string
	}{
		{"imports", []bbFile{
			{"lib/macro.ex", `defmodule SharedLib.Macro do
  defmacro __using__(_) do
    quote do
      def magic(x), do: {:quoted, x}
    end
  end
end
`},
			{"lib/facade.ex", `defmodule SharedLib.Facade do
  use SharedLib.Macro
end
`},
			{"lib/other.ex", `defmodule SharedLib.Other do
  def magic(x), do: {:other, x}
  def magic(x, y), do: {x, y}
end
`},
			{"lib/caller.ex", `defmodule MyApp.Caller do
  import SharedLib.Facade
  def run(x), do: magic(x)
end
`},
			{"lib/local.ex", `defmodule MyApp.Local do
  alias SharedLib.Facade, as: Tools
  import Tools, only: [magic: 1]
  def pipe(x), do: x |> magic()
  def other(x) do
    import SharedLib.Facade, except: [magic: 1]
    import SharedLib.Other
    magic(x)
  end
  def again(x), do: magic(x)
  def pair(x) do
    import SharedLib.Other, only: [magic: 2]
    magic(x, x)
  end
end
`},
			{"lib/filter.ex", `defmodule MyApp.Filter do
  import SharedLib.Facade, only: :macros
  import SharedLib.Other
  def skipped(x), do: magic(x)
end
`},
			{"lib/names.ex", `defmodule SharedLib.Names do
  defmacro __using__(_) do
    quote do
      alias SharedLib.Facade, as: Provider
    end
  end
end
`},
			{"lib/aliased.ex", `defmodule MyApp.Aliased do
  use SharedLib.Names
  import Provider, only: [magic: 1]
  alias SharedLib.Other, as: Provider
  def named(x), do: magic(x)
  def other(x), do: Provider.magic(x)
end
`},
			{"lib/importer.ex", `defmodule SharedLib.Importer do
  defmacro __using__(_) do
    quote do
      import SharedLib.Facade, only: [magic: 1]
    end
  end
end
`},
			{"lib/indirect.ex", `defmodule MyApp.Indirect do
  use SharedLib.Importer
  def indirect(x), do: magic(x)
end
`},
		}, []quoteConsumerSite{
			{"MyApp.Caller", "run", "SharedLib.Facade", 1},
			{"MyApp.Local", "pipe", "SharedLib.Facade", 1},
			{"MyApp.Local", "again", "SharedLib.Facade", 1},
			{"MyApp.Indirect", "indirect", "SharedLib.Facade", 1},
			{"MyApp.Aliased", "named", "SharedLib.Facade", 1},
		}, []string{"import Tools, only:", "import Provider, only:", "import SharedLib.Facade, only: ["}, `
{:quoted, 1} = MyApp.Caller.run(1)
{:quoted, 2} = MyApp.Local.pipe(2)
{:other, 3} = MyApp.Local.other(3)
{:quoted, 4} = MyApp.Local.again(4)
{:other, 5} = MyApp.Filter.skipped(5)
{:quoted, 6} = MyApp.Indirect.indirect(6)
{:quoted, 7} = MyApp.Aliased.named(7)
{:other, 8} = MyApp.Aliased.other(8)
{9, 9} = MyApp.Local.pair(9)
`},
		{"defaults_and_overrides", []bbFile{
			{"lib/macro.ex", `defmodule SharedLib.Macro do
  defmacro __using__(_) do
    quote do
      def magic(x, tag \\ :quoted), do: {tag, x}
      defoverridable magic: 2
    end
  end
end
`},
			{"lib/facade.ex", `defmodule SharedLib.Facade do
  use SharedLib.Macro
end
`},
			{"lib/mixed.ex", `defmodule SharedLib.Mixed do
  use SharedLib.Macro
  def magic(x, _tag), do: {:direct, x}
end
`},
			{"lib/caller.ex", `defmodule MyApp.Caller do
  import SharedLib.Facade
  def run(x), do: magic(x)
  def full(x), do: magic(x, :full)
end
`},
			{"lib/override.ex", `defmodule MyApp.Override do
  import SharedLib.Mixed, only: [magic: 2]
  import SharedLib.Mixed, only: [magic: 1, magic: 2]
  def direct(x), do: magic(x, :x)
  def qualified(x), do: SharedLib.Mixed.magic(x, :x)
  def kept(x), do: magic(x)
end
`},
		}, []quoteConsumerSite{
			{"MyApp.Caller", "run", "SharedLib.Facade", 1},
			{"MyApp.Caller", "full", "SharedLib.Facade", 2},
			{"MyApp.Override", "kept", "SharedLib.Mixed", 1},
		}, []string{"import SharedLib.Mixed, only: [magic: 1,"}, `
{:quoted, 1} = MyApp.Caller.run(1)
{:full, 2} = MyApp.Caller.full(2)
{:direct, 3} = MyApp.Override.direct(3)
{:direct, 4} = MyApp.Override.qualified(4)
{:direct, 5} = MyApp.Override.kept(5)
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var src strings.Builder
			for _, f := range tc.files {
				src.WriteString(f.src)
			}
			t.Run("Elixir", func(t *testing.T) { checkElixir(t, src.String()+tc.checks) })
			t.Run("split", func(t *testing.T) {
				checkQuoteConsumers(t, tc.files, tc.calls, tc.keys)
			})
			t.Run("together", func(t *testing.T) {
				checkQuoteConsumers(t, []bbFile{{"lib/all.ex", src.String()}}, tc.calls, tc.keys)
			})
		})
	}
}

func checkQuoteConsumers(t *testing.T, files []bbFile, calls []quoteConsumerSite, keys []string) {
	s, cleanup := bbServer(t, files...)
	defer cleanup()
	docs := make(map[string]protocol.DocumentURI)
	positionOf := func(marker string) protocol.TextDocumentPositionParams {
		t.Helper()
		for _, f := range files {
			if start := strings.Index(f.src, marker); start >= 0 {
				line, _, _ := strings.Cut(f.src[start:], "\n")
				l, c := bbPos(t, f.src, line, "magic")
				if docs[f.rel] == "" {
					docs[f.rel] = protocol.DocumentURI(bbOpen(t, s, f))
				}
				return protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: docs[f.rel]},
					Position:     protocol.Position{Line: l, Character: c},
				}
			}
		}
		t.Fatalf("missing %q", marker)
		return protocol.TextDocumentPositionParams{}
	}
	loc := func(uri protocol.DocumentURI, line uint32) string {
		return fmt.Sprintf("%s:%d", uri, line+1)
	}
	decl := positionOf("def magic(x")
	wantDef := loc(decl.TextDocument.URI, decl.Position.Line)
	target := func(item protocol.CallHierarchyItem, arity int) bool {
		return loc(item.URI, item.Range.Start.Line) == wantDef && hierarchyField(item.Data, "quoted") == "true" &&
			hierarchyField(item.Data, "module") == "SharedLib.Macro" && hierarchyField(item.Data, "function") == "magic" &&
			hierarchyField(item.Data, "arity") == strconv.Itoa(arity)
	}
	var refs, incoming []string
	cursors := []protocol.TextDocumentPositionParams{decl}
	for _, call := range calls {
		pos := positionOf("def " + call.function + "(")
		cursors = append(cursors, pos)
		doc, line := pos.TextDocument.URI, int(pos.Position.Line)+1
		ref := loc(doc, pos.Position.Line)
		refs = append(refs, ref)
		caller := navigationHead{module: call.module, name: call.function, line: line, arity: 1}
		incoming = append(incoming, caller.identity()+" "+ref+" -> "+ref)
		item := caller.prepare(t, s, doc, line, len("  def "))
		out, err := s.OutgoingCalls(t.Context(), &protocol.CallHierarchyOutgoingCallsParams{Item: item})
		if err != nil || len(out) != 1 || out[0].To.Name != call.owner+".magic" || !target(out[0].To, call.arity) ||
			len(out[0].FromRanges) != 1 || out[0].FromRanges[0].Start.Line != pos.Position.Line {
			t.Errorf("%s outgoing = %+v, %v; want %s.magic/%d at %s from %s", caller.identity(), out, err, call.owner, call.arity, wantDef, ref)
		}
	}
	for _, marker := range keys {
		pos := positionOf(marker)
		refs = append(refs, loc(pos.TextDocument.URI, pos.Position.Line))
	}
	slices.Sort(refs)
	slices.Sort(incoming)
	for i, pos := range cursors {
		doc, l, c := string(pos.TextDocument.URI), pos.Position.Line, pos.Position.Character
		if defs := definitionAt(t, s, doc, l, c); len(defs) != 1 || loc(defs[0].URI, defs[0].Range.Start.Line) != wantDef {
			t.Errorf("%s:%d definition = %v, want %s", doc, l+1, defs, wantDef)
		}
		var got []string
		for _, r := range referencesAt(t, s, doc, l, c) {
			got = append(got, loc(r.URI, r.Range.Start.Line))
		}
		slices.Sort(got)
		if !slices.Equal(got, refs) {
			t.Errorf("%s:%d refs = %v, want %v", doc, l+1, got, refs)
		}
		if prepareRenameAt(t, s, doc, l, c) != nil {
			t.Errorf("%s:%d offered rename", doc, l+1)
		}
		if edit, _ := s.RenameEdit(t.Context(), &protocol.RenameParams{TextDocumentPositionParams: pos, NewName: "renamed"}); edit != nil {
			t.Fatalf("%s:%d returned unsafe edits: %v", doc, l+1, edit)
		}
		items, err := s.PrepareCallHierarchy(t.Context(), &protocol.CallHierarchyPrepareParams{TextDocumentPositionParams: pos})
		arity := 1
		if i > 0 {
			arity = calls[i-1].arity
		}
		if err != nil || len(items) != 1 || items[0].Name != fmt.Sprintf("SharedLib.Macro.magic/%d", arity) || !target(items[0], arity) {
			t.Errorf("%s:%d prepared = %v, %v", doc, l+1, items, err)
			continue
		}
		in, err := s.IncomingCalls(t.Context(), &protocol.CallHierarchyIncomingCallsParams{Item: items[0]})
		var callers []string
		for _, edge := range in {
			for _, r := range edge.FromRanges {
				callers = append(callers, edge.From.Name+" "+loc(edge.From.URI, edge.From.Range.Start.Line)+" -> "+loc(edge.From.URI, r.Start.Line))
			}
		}
		slices.Sort(callers)
		if err != nil || !slices.Equal(callers, incoming) {
			t.Errorf("%s:%d incoming = %v, %v; want %v", doc, l+1, callers, err, incoming)
		}
	}
}
