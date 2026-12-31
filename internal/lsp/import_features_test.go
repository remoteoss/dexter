package lsp

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

// An excluded provider must never claim a name, regardless of whether
// the directive is written locally or injected before or after its peer.
func TestImportBindingFeatures(t *testing.T) {
	for _, tc := range []struct{ name, kind, opts string }{
		{"macros", "def", "only: :macros"},
		{"functions", "defmacro", "only: :functions"},
		{"except", "defmacro", "except: [decorate: 1]"},
		{"only", "defmacro", "only: [tag: 1]"},
	} {
		for _, mode := range []string{"direct", "reverse-direct", "use", "reverse-use"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				pa := bbFile{"lib/one.ex", "defmodule SharedLib.One do\n  " + tc.kind + " decorate(excluded), do: excluded\n  def tag(x), do: x\nend\n"}
				pb := bbFile{"lib/two.ex", "defmodule SharedLib.Two do\n  def decorate(expected), do: {:ok,expected}\nend\n"}
				a, b := "import SharedLib.One, "+tc.opts, "import SharedLib.Two"
				if strings.HasPrefix(mode, "reverse-") {
					a, b = b, a
				}
				pc := bbFile{"lib/base.ex", "defmodule SharedLib.Base do\n  defmacro __using__(_) do\n    quote do\n      " + a + "\n      " + b + "\n    end\n  end\nend\n"}
				bindings := "use SharedLib.Base"
				if strings.HasSuffix(mode, "direct") {
					bindings = a + "\n  " + b
				}
				f := bbFile{"lib/test.ex", "defmodule MyApp.Worker do\n  " + bindings + "\n  def run(), do: decorate(1)\nend\n"}
				s, close := bbServer(t, pa, pb, pc, f)
				defer close()
				checkImportedFeatures(t, s, f, "SharedLib.Two", "lib/two.ex:2", "SharedLib.Two (def)")
			})
		}
	}
}

func checkImportedFeatures(t *testing.T, s *Server, f bbFile, provider, location, detail string) {
	t.Helper()
	uri := bbOpen(t, s, f)
	l, c := position(t, f.src, "def run(), do: decorate(1)", "decorate")
	defs := bbLines(definitionAt(t, s, uri, l, c), s.projectRoot)
	if hover := hoverAt(t, s, uri, l, c); hover == nil || !strings.Contains(hover.Contents.Value, "decorate(expected)") {
		t.Errorf("want hover for decorate(expected), got %v", hover)
	}
	refs := bbLines(referencesAt(t, s, uri, l, c), s.projectRoot)
	if want := fmt.Sprintf("%s:%d", f.rel, l+1); !bbHas(refs, want) {
		t.Errorf("references %v missing %s", refs, want)
	}
	out, err := s.CalleesOf("MyApp.Worker", "run")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 1 {
		path, _ := filepath.Rel(s.projectRoot, out[0].FilePath)
		if got := fmt.Sprintf("%s:%d", path, out[0].Line); got != location {
			t.Errorf("outgoing location = %s, want %s", got, location)
		}
	}
	var complete, signature string
	s.docs.Set(uri, strings.Replace(f.src, "decorate(1)", "decor", 1))
	for _, item := range completionAt(t, s, uri, l, c+5) {
		if strings.HasPrefix(item.Label, "decorate") {
			complete += item.Detail
		}
	}
	s.docs.Set(uri, f.src)
	sig, err := s.SignatureHelp(context.Background(), &protocol.SignatureHelpParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: l, Character: c + uint32(len("decorate("))},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sig != nil && len(sig.Signatures) > 0 {
		signature = sig.Signatures[0].Label
	}

	if len(defs) != 1 || !bbHas(defs, location) || len(out) != 1 || out[0].Module != provider || complete != detail || signature != "decorate(expected)" {
		t.Errorf("want only %s.decorate(expected), got definition=%v outgoing=%v completion=%q signature=%q", provider, defs, out, complete, signature)
	}
}

// The injector's excluded export and the consumer's injected definition
// have the same name and arity but live on different lines.
func TestImportBindingQuotedLocation(t *testing.T) {
	base := bbFile{"lib/base.ex", `defmodule SharedLib.Base do
  def decorate(excluded), do: {:other, excluded}
  defmacro __using__(_) do
    quote do
      import unquote(__MODULE__), only: []
      def decorate(expected), do: expected
    end
  end
end
`}
	worker := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
  use SharedLib.Base
  def run(), do: decorate(1)
  def both(), do: {decorate(1), SharedLib.Base.decorate(2)}
  def other(), do: SharedLib.Base.decorate(3)
end
`}
	s, cleanup := bbServer(t, base, worker)
	defer cleanup()
	checkImportedFeatures(t, s, worker, "MyApp.Worker", "lib/base.ex:6", "def")
	if out, err := s.CalleesOf("MyApp.Worker", "both"); err != nil || len(out) != 2 || out[0].Line == out[1].Line {
		t.Errorf("distinct local and qualified calls: %+v, %v", out, err)
	}
	if refs := bbLines(referencesAt(t, s, bbOpen(t, s, base), 1, 6), s.projectRoot); len(refs) != 2 || !bbHas(refs, "lib/worker.ex:4") || !bbHas(refs, "lib/worker.ex:5") {
		t.Errorf("export references = %v", refs)
	}
	for _, cursor := range []struct {
		file bbFile
		text string
	}{{base, "def decorate(expected)"}, {worker, "def run(), do: decorate(1)"}, {worker, "def both(), do: {decorate(1)"}} {
		uri := bbOpen(t, s, cursor.file)
		l, c := position(t, cursor.file.src, cursor.text, "decorate")
		if got := bbLines(definitionAt(t, s, uri, l, c), s.projectRoot); len(got) != 1 || got[0] != "lib/base.ex:6" {
			t.Errorf("quoted definition = %v", got)
		}
		refs := bbLines(referencesAt(t, s, uri, l, c), s.projectRoot)
		if len(refs) != 2 || !bbHas(refs, "lib/worker.ex:3") || !bbHas(refs, "lib/worker.ex:4") {
			t.Errorf("quoted references = %v", refs)
		}
		pos := protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: l, Character: c},
		}
		items, err := s.PrepareCallHierarchy(context.Background(), &protocol.CallHierarchyPrepareParams{TextDocumentPositionParams: pos})
		if err != nil || len(items) != 1 || items[0].Range.Start.Line != 5 {
			t.Errorf("quoted hierarchy = %v, %v", items, err)
		} else if calls, err := s.IncomingCalls(context.Background(), &protocol.CallHierarchyIncomingCallsParams{Item: items[0]}); err != nil || len(calls) != 2 || calls[0].From.Name == "MyApp.Worker.other/0" || calls[1].From.Name == "MyApp.Worker.other/0" {
			t.Errorf("quoted callers = %v, %v", calls, err)
		}
		if r := prepareRenameAt(t, s, uri, l, c); r != nil {
			t.Errorf("unsafe rename offered at %v", r)
		}
		if edit, _ := s.RenameEdit(context.Background(), &protocol.RenameParams{TextDocumentPositionParams: pos, NewName: "execute"}); edit != nil {
			t.Errorf("quoted rename edited the exported function: %v", edit)
		}
	}
	checkElixir(t, base.src+worker.src+"1 = MyApp.Worker.run()\n{1, {:other, 2}} = MyApp.Worker.both()\n")
}

// Elixir rejects unresolved import conflicts. During editing use the same
// fallback order everywhere, including when one declaration is quoted.
func TestImportBindingPrecedence(t *testing.T) {
	one := bbFile{"lib/one.ex", "defmodule SharedLib.One do\n def decorate(earlier), do: earlier\nend\n"}
	two := bbFile{"lib/two.ex", "defmodule SharedLib.Two do\n def decorate(expected), do: expected\nend\n"}
	for _, tc := range []struct{ label, quote, extra, provider, path, detail string }{
		{"nested", "import SharedLib.One\n      import SharedLib.Two", "", "SharedLib.Two", "lib/two.ex:2", "SharedLib.Two (def)"},
		{"later", "import SharedLib.One", "  import SharedLib.Two\n", "SharedLib.Two", "lib/two.ex:2", "SharedLib.Two (def)"},
		{"inline", "import SharedLib.One\n      def decorate(expected), do: expected", "", "MyApp.Worker", "lib/base.ex:5", "def"},
		{"filtered", "import SharedLib.One, only: []\n      def decorate(expected), do: expected", "", "MyApp.Worker", "lib/base.ex:5", "def"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			base := bbFile{"lib/base.ex", "defmodule SharedLib.Base do\n  defmacro __using__(_) do\n    quote do\n      " + tc.quote + "\n    end\n  end\nend\n"}
			worker := bbFile{"lib/worker.ex", "defmodule MyApp.Worker do\n  use SharedLib.Base\n" + tc.extra + "  def run(), do: decorate(1)\nend\n"}
			s, cleanup := bbServer(t, one, two, base, worker)
			defer cleanup()
			checkImportedFeatures(t, s, worker, tc.provider, tc.path, tc.detail)
			if tc.label == "filtered" {
				checkElixir(t, one.src+base.src+worker.src+"1 = MyApp.Worker.run()\n")
			}
		})
	}
}

func TestCallHierarchyUsingImportFilters(t *testing.T) {
	const src = `defmodule SharedLib.One do
  defmacro decorate(x), do: x
  def tag(x), do: x
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      import SharedLib.Two
      import SharedLib.One, except: [decorate: 1]
    end
  end
end
defmodule MyApp.Worker do
  use SharedLib.Base
  def run(), do: decorate(1)
end
`
	const checks = "\n{:two, 1} = MyApp.Worker.run()\n"
	t.Run("excluded", func(t *testing.T) {
		renamed := checkNavigationSites(t, src, "decorate", navigationSites{lines: []int{2}, except: []int{12}})
		checkElixir(t, renamed+checks)
	})
	t.Run("selected", func(t *testing.T) {
		renamed := checkNavigation(t, src, "decorate", []int{6, 18})
		checkElixir(t, renamed+checks)
	})
	t.Run("calls", func(t *testing.T) {
		checkHierarchyAgainstElixir(t, src, checks, []string{"SharedLib.One.decorate/1"}, "SharedLib.Two.decorate/1")
	})
}

func TestImportBindingConsumers(t *testing.T) {
	const src = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule SharedLib.Base do
  defmacro __using__(opts) do
    mod = Keyword.get(opts, :mod, SharedLib.One)
    quote do
      import unquote(mod), only: :functions
    end
  end
end
defmodule MyApp.First do
  use SharedLib.Base
  def run(), do: decorate(1)
end
defmodule MyApp.Second do
  use SharedLib.Base, mod: SharedLib.Two
  def run(), do: decorate(2)
end
`
	const checks = "\n{:one, 1} = MyApp.First.run()\n{:two, 2} = MyApp.Second.run()\n"
	for name, lines := range map[string][]int{"default": {2, 17}, "option": {5, 21}} {
		t.Run(name, func(t *testing.T) {
			renamed := checkNavigation(t, src, "decorate", lines)
			checkElixir(t, renamed+checks)
		})
	}
}

func TestImportBindingSelfFilter(t *testing.T) {
	const src = `defmodule SharedLib.Base do
  defmacro decorate(x), do: x
  def tag(x), do: x
  defmacro __using__(_) do
    quote do
      import unquote(__MODULE__), only: :functions
      import SharedLib.Two
    end
  end
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule MyApp.Worker do
  use SharedLib.Base
  def run(), do: decorate(1)
  def explicit(), do: SharedLib.Base.decorate(2)
end
`
	const checks = "\n{:two, 1} = MyApp.Worker.run()\n2 = MyApp.Worker.explicit()\n"
	for name, lines := range map[string][]int{"filtered": {2, 17}, "selected": {12, 16}} {
		t.Run(name, func(t *testing.T) {
			renamed := checkNavigation(t, src, "decorate", lines)
			checkElixir(t, renamed+checks)
		})
	}
}

const injectedProviders = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule SharedLib.BaseOne do
  defmacro __using__(_) do
    quote do
      import SharedLib.One, only: :functions
    end
  end
end
defmodule SharedLib.BaseTwo do
  defmacro __using__(_) do
    quote do
      import SharedLib.Two, only: :functions
    end
  end
end
`

func TestImportBindingScopes(t *testing.T) {
	for label, tc := range map[string]struct {
		body     string
		one, two []int
	}{
		"narrow_injected": {`defmodule MyApp.Worker do
  use SharedLib.BaseOne
  import SharedLib.One, only: []
  import SharedLib.Two
  def run(), do: decorate(1)
end
`, []int{2}, []int{5, 25}},
		"nested": {`defmodule SharedLib.Reset do
  defmacro __using__(_) do
    quote do
      use SharedLib.BaseOne
      import SharedLib.One, only: []
      import SharedLib.Two
    end
  end
end
defmodule MyApp.Worker do
  use SharedLib.Reset
  def run(), do: decorate(2)
end
`, []int{2}, []int{5, 32}},
		"nested_option": {`defmodule SharedLib.Reset do
  defmacro __using__(_) do
    quote do
      import SharedLib.One, only: []
      import SharedLib.Two
    end
  end
end
defmodule SharedLib.Outer do
  defmacro __using__(opts) do
    base = Keyword.get(opts, :base, SharedLib.BaseOne)
    quote do
      use unquote(base)
      use SharedLib.Reset
    end
  end
end
defmodule MyApp.Worker do
  use SharedLib.Outer
  def run(), do: decorate(2)
end
`, []int{2}, []int{5, 40}},
		"narrow_direct": {`defmodule SharedLib.Clear do
  defmacro __using__(_) do
    quote do
      import SharedLib.One, only: []
      import SharedLib.Two
    end
  end
end
defmodule MyApp.Worker do
  import SharedLib.One
  use SharedLib.Clear
  def run(), do: decorate(1)
end
`, []int{2}, []int{5, 32}},
		"same_provider": {`defmodule SharedLib.BaseThree do
  defmacro __using__(_) do
    quote do
      import SharedLib.One, only: :functions
    end
  end
end
defmodule MyApp.First do
  use SharedLib.BaseOne
  def first(), do: decorate(1)
end
defmodule MyApp.Second do
  use SharedLib.BaseThree
  def second(), do: decorate(2)
end
`, []int{2, 30, 34}, []int{5}},
		"prefix": {`defmodule MyApp.Worker do
  use SharedLib.BaseOne
  def first(), do: decorate(1)
end
defmodule MyApp.Worker.Other do
  use SharedLib.BaseTwo
  def second(), do: decorate(2)
end
`, []int{2, 23}, []int{5, 27}},
		"re_alias": {`defmodule MyApp.Worker do
  alias SharedLib.BaseOne, as: Base
  use Base
  alias SharedLib.BaseTwo, as: Base
  def first(), do: decorate(1)
end
`, []int{2, 25}, []int{5}},
		"dynamic_only": {`defmodule SharedLib.Dynamic do
  defmacro __using__(opts) do
    mod = Keyword.get(opts, :mod, SharedLib.One)
    quote do
      import unquote(mod), only: [decorate: 1]
    end
  end
end
defmodule MyApp.Worker do
  use SharedLib.Dynamic
  def first(), do: decorate(1)
end
`, []int{2, 25, 31}, []int{5}},
		"only_key": {`defmodule SharedLib.Static do
  defmacro __using__(_) do
    quote do
      import SharedLib.One, only: [decorate: 1]
    end
  end
end
defmodule MyApp.Worker do
  use SharedLib.Static
  def first(), do: decorate(1)
end
`, []int{2, 24, 30}, []int{5}},
	} {
		t.Run(label, func(t *testing.T) {
			src := injectedProviders + tc.body
			for _, lines := range [][]int{tc.one, tc.two} {
				renamed := checkNavigation(t, src, "decorate", lines)
				t.Run("Elixir", func(t *testing.T) { checkElixir(t, renamed) })
			}
		})
	}
}

func TestImportBindingSelfKeys(t *testing.T) {
	for _, kind := range []string{"only", "except"} {
		src := `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
  defmacro __using__(_) do
    quote do
      import unquote(__MODULE__), only: [decorate: 1]
    end
  end
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule MyApp.Worker do
  use SharedLib.One
  def run(), do: decorate(1)
end
`
		one := navigationSites{lines: []int{2, 5, 14}}
		if kind == "except" {
			src = strings.Replace(src, "only: [decorate: 1]", "except: [decorate: 1]\n      import SharedLib.Two", 1)
			one = navigationSites{lines: []int{2}, except: []int{5}}
		}
		t.Run(kind, func(t *testing.T) {
			renamed := checkNavigationSites(t, src, "decorate", one)
			t.Run("Elixir", func(t *testing.T) { checkElixir(t, src); checkElixir(t, renamed) })
		})
	}
}

func TestImportBindingSiblingCompletion(t *testing.T) {
	f := bbFile{"lib/worker.ex", `defmodule SharedLib.Helpers do
  defmacro decorate(excluded), do: excluded
end
defmodule MyApp.Worker do
  import SharedLib.Helpers, only: :functions
  def run(), do: decor
end
`}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	uri := bbOpen(t, s, f)
	for _, item := range completionAt(t, s, uri, 5, 22) {
		if strings.HasPrefix(item.Label, "decorate") {
			t.Errorf("offered excluded macro %v", item.Detail)
		}
	}
}

// One literal keyword serves both providers. Changing it for only one
// would make the other consumer fail to compile.
func TestImportBindingSharedKeyRename(t *testing.T) {
	const src = injectedProviders + `defmodule SharedLib.Options do
  defmacro __using__(opts) do
    mod = Keyword.get(opts, :mod, SharedLib.One)
    quote do
      import unquote(mod), only: [decorate: 1]
    end
  end
end
defmodule MyApp.A do
  use SharedLib.Options
  def run(), do: decorate(1)
end
defmodule MyApp.B do
  use SharedLib.Options, mod: SharedLib.Two
  def run(), do: decorate(2)
end
`
	f := bbFile{"lib/worker.ex", src}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	for _, module := range []string{"SharedLib.One", "SharedLib.Two"} {
		if err := newSiteCollector(s).collect(module, "decorate", nil); err == nil || !strings.Contains(err.Error(), "shared import") {
			t.Errorf("%s: expected a shared import conflict, got %v", module, err)
		}
	}
	checkElixir(t, src)
}

func TestImportBindingParenthesized(t *testing.T) {
	const src = injectedProviders + `defmodule MyApp.Worker do
  import(SharedLib.One, only: [decorate: 1])
  def run(), do: decorate(1)
end
defmodule MyApp.Other do
  use(SharedLib.BaseTwo)
  def run(), do: decorate(2)
end
`
	for _, lines := range [][]int{{2, 22, 23}, {5, 27}} {
		renamed := checkNavigation(t, src, "decorate", lines)
		t.Run("Elixir", func(t *testing.T) { checkElixir(t, renamed) })
	}
}

func TestImportBindingMultipleUses(t *testing.T) {
	const providers = injectedProviders + `defmodule SharedLib.Reset do
  defmacro __using__(_) do
    quote do
      import SharedLib.One, only: []
      import SharedLib.Two
    end
  end
end
`
	const worker = `defmodule MyApp.Worker do
  use SharedLib.BaseOne
  use SharedLib.Reset
  def run(), do: decorate(2)
end
`
	s, cleanup := bbServer(t, bbFile{"lib/provider.ex", providers}, bbFile{"lib/worker.ex", worker})
	defer cleanup()
	t.Run("Elixir", func(t *testing.T) { checkElixir(t, providers+worker+"\n{:two,2}=MyApp.Worker.run()\n") })
	for module, want := range map[string]int{"SharedLib.One": 0, "SharedLib.Two": 1} {
		got, err := s.ReferenceNames(module, "decorate", NameReferenceOptions{Kind: NameKindCallable})
		if err != nil || len(got) != want || want == 1 && got[0].Line != 4 {
			t.Errorf("%s refs=%+v err=%v", module, got, err)
		}
	}
}

func TestImportBindingQuotedCalls(t *testing.T) {
	const src = `defmodule SharedLib.Base do
  def decorate(excluded), do: {:other, excluded}
  defmacro __using__(_) do
    quote do
      import unquote(__MODULE__), only: []
      def(decorate(expected), do: expected)
      def extra(), do: {decorate(2), unquote(decorate(3))}
    end
  end
end
defmodule MyApp.Worker do
  def run(), do: decorate(1)
  use SharedLib.Base
  def other(), do: SharedLib.Base.decorate(3)
end
`
	const checks = "1 = MyApp.Worker.run()\n{2, {:other, 3}} = MyApp.Worker.extra()\n{:other, 3} = MyApp.Worker.other()\n"
	f := bbFile{"lib/worker.ex", src}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	uri := bbOpen(t, s, f)
	ctx := context.Background()
	outgoing, err := s.OutgoingCalls(ctx, &protocol.CallHierarchyOutgoingCallsParams{
		Item: protocol.CallHierarchyItem{Data: map[string]string{"module": "MyApp.Worker", "function": "run", "arity": "0"}},
	})
	if err != nil || len(outgoing) != 1 || outgoing[0].To.Range.Start.Line != 5 {
		t.Fatalf("outgoing run = %v, %v", outgoing, err)
	}
	incoming, err := s.IncomingCalls(ctx, &protocol.CallHierarchyIncomingCallsParams{Item: outgoing[0].To})
	if err != nil || len(incoming) != 2 {
		t.Errorf("incoming decorate = %v, %v", incoming, err)
	}
	for _, call := range incoming {
		if call.From.Name != "MyApp.Worker.run/0" && call.From.Name != "SharedLib.Base.extra/0" {
			t.Errorf("wrong caller for injected function: %s", call.From.Name)
		}
	}
	for _, marker := range []string{"decorate(expected)", "decorate(2)", "decorate(1)"} {
		l, c := position(t, src, marker, "decorate")
		defs := bbLines(definitionAt(t, s, uri, l, c), s.projectRoot)
		refs := bbLines(referencesAt(t, s, uri, l, c), s.projectRoot)
		if len(defs) != 1 || defs[0] != "lib/worker.ex:6" || len(refs) != 2 || !bbHas(refs, "lib/worker.ex:7") || !bbHas(refs, "lib/worker.ex:12") {
			t.Errorf("%s: definitions %v, references %v", marker, defs, refs)
		}
		if marker == "decorate(2)" {
			sig, err := s.SignatureHelp(context.Background(), &protocol.SignatureHelpParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
					Position:     protocol.Position{Line: l, Character: c + uint32(len("decorate("))},
				},
			})
			if err != nil || sig == nil || len(sig.Signatures) == 0 || sig.Signatures[0].Label != "decorate(expected)" {
				t.Errorf("quoted signature = %v, %v", sig, err)
			}
		}
		if prepareRenameAt(t, s, uri, l, c) != nil {
			t.Errorf("%s offered an unsafe rename", marker)
		}
	}
	renamed := checkNavigationSites(t, src, "decorate", navigationSites{lines: []int{2, 7, 14}, lastOnLines: []int{7}})
	checkElixir(t, src+checks)
	checkElixir(t, renamed+checks)
}

// A client can return a hierarchy item without arity. The source line
// still distinguishes the quoted definition from the injector's export.
func TestImportBindingHierarchyArity(t *testing.T) {
	const src = `defmodule SharedLib.Tools do
  def echo(value), do: value
end
defmodule SharedLib.Base do
  def decorate(value), do: {:export, value}
  defmacro __using__(_) do
    quote do
      import unquote(__MODULE__), only: []
      def decorate(), do: :zero
      def decorate(value), do: SharedLib.Tools.echo(value)
    end
  end
end
defmodule MyApp.Worker do
  use SharedLib.Base
  def run(), do: decorate(1)
  def empty(), do: decorate()
  def other(), do: SharedLib.Base.decorate(1)
end
`
	f := bbFile{"lib/worker.ex", src}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	uri := bbOpen(t, s, f)
	ctx := context.Background()
	for _, tc := range []struct {
		line          int
		arity, caller string
		out           int
	}{
		{10, "", "MyApp.Worker.run/0", 1},
		{10, "1", "MyApp.Worker.run/0", 1},
		{9, "0", "MyApp.Worker.empty/0", 0},
		{9, "", "MyApp.Worker.empty/0", 0},
		{10, "0", "", 0}, // stale item must never fall back to the export
	} {
		data := map[string]any{"module": "SharedLib.Base", "function": "decorate", "quoted": "true"}
		if tc.arity != "" {
			data["arity"] = tc.arity
		}
		item := protocol.CallHierarchyItem{URI: protocol.DocumentURI(uri), Range: lineRange(tc.line - 1), Data: data}
		in, err := s.IncomingCalls(ctx, &protocol.CallHierarchyIncomingCallsParams{Item: item})
		if err != nil || tc.caller == "" && len(in) != 0 || tc.caller != "" && (len(in) != 1 || in[0].From.Name != tc.caller) {
			t.Errorf("line %d arity %q: want caller %q, got %v, %v", tc.line, tc.arity, tc.caller, in, err)
		}
		out, err := s.OutgoingCalls(ctx, &protocol.CallHierarchyOutgoingCallsParams{Item: item})
		if err != nil || len(out) != tc.out || len(out) == 1 && out[0].To.Name != "SharedLib.Tools.echo" {
			t.Errorf("line %d arity %q: outgoing %v, %v", tc.line, tc.arity, out, err)
		}
	}
	checkElixir(t, src+"1 = MyApp.Worker.run()\n:zero = MyApp.Worker.empty()\n{:export, 1} = MyApp.Worker.other()\n")
}

func TestImportBindingCaseTemplate(t *testing.T) {
	const factory = `defmodule SharedLib.Factory do
  def build_item(name), do: {:item, name}
end
defmodule SharedLib.Other do
  def build_item(name), do: {:other, name}
end
`
	const connCase = `defmodule MyAppWeb.ConnCase do
  use ExUnit.CaseTemplate
  using do
    quote do
      import SharedLib.Factory
    end
  end
end
`
	const testSrc = `defmodule MyAppWeb.ItemControllerTest do
  use MyAppWeb.ConnCase
  def sample(), do: build_item("a")
  def other(), do: SharedLib.Other.build_item("b")
end
`
	combined := factory + connCase + testSrc
	const checks = "\n{:item, \"a\"} = MyAppWeb.ItemControllerTest.sample()\n{:other, \"b\"} = MyAppWeb.ItemControllerTest.other()\n"
	renamedFactory := checkNavigation(t, combined, "build_item", []int{2, 17})
	renamedOther := checkNavigation(t, combined, "build_item", []int{5, 18})
	checkElixir(t, "ExUnit.start()\n"+combined+checks)
	checkElixir(t, "ExUnit.start()\n"+renamedFactory+checks)
	checkElixir(t, "ExUnit.start()\n"+renamedOther+checks)

	// Also verify cross-file rename starting from the test consumer file.
	f1 := bbFile{"test/support/factory.ex", factory}
	f2 := bbFile{"test/support/conn_case.ex", connCase}
	f3 := bbFile{"test/item_controller_test.exs", testSrc}
	s, cleanup := bbServer(t, f1, f2, f3)
	defer cleanup()
	bbOpen(t, s, f1)
	doc3 := bbOpen(t, s, f3)
	l, c := position(t, testSrc, `build_item("a")`, "build_item")
	if refs := bbLines(referencesAt(t, s, doc3, l, c), s.projectRoot); !slices.Equal(refs, []string{"test/item_controller_test.exs:3"}) {
		t.Fatalf("cross-file CaseTemplate references = %v", refs)
	}
	edit := renameAt(t, s, doc3, l, c, "create_item")
	if edit == nil {
		t.Fatal("nil rename edit")
	}
	gotFactory := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, f1.rel), factory)
	gotTest := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, f3.rel), testSrc)
	if gotFactory != strings.Replace(factory, "build_item", "create_item", 1) {
		t.Errorf("unexpected factory edits:\n%s", gotFactory)
	}
	if gotTest != strings.Replace(testSrc, "build_item", "create_item", 1) {
		t.Errorf("unexpected test edits:\n%s", gotTest)
	}
}

func TestImportBindingInjectedAliases(t *testing.T) {
	t.Run("chained_use_and_opts", func(t *testing.T) {
		const src = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule SharedLib.SubBase do
  defmacro __using__(_) do
    quote do
      import SharedLib.One
    end
  end
end
defmodule SharedLib.OptBase do
  defmacro __using__(opts) do
    mod = Keyword.get(opts, :mod)
    quote do
      import unquote(mod)
    end
  end
end
defmodule SharedLib.Root do
  defmacro __using__(_) do
    quote do
      alias SharedLib.SubBase
      alias SharedLib.One, as: Tools
    end
  end
end
defmodule MyApp.First do
  use SharedLib.Root
  use SubBase
  def run(), do: decorate(1)
end
defmodule MyApp.Second do
  use SharedLib.Root
  use SharedLib.OptBase, mod: Tools
  def run(), do: decorate(2)
  def other(), do: SharedLib.Two.decorate(3)
end
`
		const checks = "\n{:one, 1} = MyApp.First.run()\n{:one, 2} = MyApp.Second.run()\n{:two, 3} = MyApp.Second.other()\n"
		s, cleanup := bbServer(t, bbFile{"lib/worker.ex", src})
		defer cleanup()
		for _, mod := range []string{"MyApp.First", "MyApp.Second"} {
			if out, err := s.CalleesOf(mod, "run"); err != nil || len(out) != 1 || out[0].Module != "SharedLib.One" {
				t.Errorf("%s.run outgoing = %+v, %v", mod, out, err)
			}
		}
		one := checkNavigation(t, src, "decorate", []int{2, 33, 38})
		two := checkNavigation(t, src, "decorate", []int{5, 39})
		t.Run("aliased_option_provider", func(t *testing.T) {
			both := strings.Replace(src, "alias SharedLib.SubBase", "alias SharedLib.SubBase\n      alias SharedLib.OptBase", 1)
			both = strings.Replace(both, "use SharedLib.OptBase,", "use OptBase,", 1)
			renamed := checkNavigation(t, both, "decorate", []int{2, 34, 39})
			checkElixir(t, both+checks)
			checkElixir(t, renamed+checks)
		})
		checkElixir(t, src+checks)
		checkElixir(t, one+checks)
		checkElixir(t, two+checks)
	})

	t.Run("use_alias_precedence", func(t *testing.T) {
		const src = `defmodule SharedLib.One do
  def decorate(first), do: {:one, first}
end
defmodule SharedLib.Two do
  def decorate(second), do: {:two, second}
end
defmodule SharedLib.BaseOne do
  defmacro __using__(_) do
    quote do
      alias SharedLib.One, as: Tools
    end
  end
end
defmodule SharedLib.BaseTwo do
  defmacro __using__(_) do
    quote do
      alias SharedLib.Two, as: Tools
    end
  end
end
defmodule MyApp.Worker do
  use SharedLib.BaseOne
  use SharedLib.BaseTwo
  import Tools, only: [decorate: 1]
  def first(), do: decorate(1)
  def remote(), do: Tools.decorate(3); def other(), do: SharedLib.One.decorate(4)
  alias SharedLib.One, as: Tools
  def second(), do: Tools.decorate(2)
end
`
		const checks = "\n{:two, 1} = MyApp.Worker.first()\n{:one, 2} = MyApp.Worker.second()\n{:two, 3} = MyApp.Worker.remote()\n{:one, 4} = MyApp.Worker.other()\n"
		f := bbFile{"lib/worker.ex", src}
		s, cleanup := bbServer(t, f)
		defer cleanup()
		uri := bbOpen(t, s, f)
		for marker, param := range map[string]string{"Tools.decorate(3)": "second", "Tools.decorate(2)": "first"} {
			l, c := position(t, src, marker, "decorate")
			var snippets []string
			for _, item := range completionAt(t, s, uri, l, c+5) {
				if item.Label == "decorate/1" {
					snippets = append(snippets, item.InsertText)
				}
			}
			if !slices.Equal(snippets, []string{"decorate(${1:" + param + "})$0"}) {
				t.Errorf("%s completions = %v, want parameter %s", marker, snippets, param)
			}
		}
		t.Run("hierarchy", func(t *testing.T) {
			checkHierarchyAgainstElixir(t, src, checks, nil, "SharedLib.One.decorate/1", "SharedLib.Two.decorate/1")
		})
		two := checkNavigation(t, src, "decorate", []int{5, 24, 25, 26})
		one := checkNavigationSites(t, src, "decorate", navigationSites{lines: []int{2, 26, 28}, lastOnLines: []int{26}})
		checkElixir(t, two+checks)
		checkElixir(t, one+checks)
	})
}

func TestImportBindingQuotedThroughInjectedAlias(t *testing.T) {
	base := bbFile{"lib/base.ex", `defmodule SharedLib.Base do
  def decorate(x), do: {:export, x}
  defmacro __using__(_) do
    quote do
      def decorate(x), do: {:local, x}
    end
  end
end
defmodule SharedLib.Root do
  defmacro __using__(_) do
    quote do
      alias SharedLib.Base
    end
  end
end
defmodule SharedLib.Other do
  def decorate(x), do: {:other, x}
end
`}
	worker := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
  use SharedLib.Root
  def early(), do: decorate(1)
  use Base
  def late(), do: decorate(2)
  def export(), do: SharedLib.Base.decorate(3)
  alias SharedLib.Other, as: Base
  def other(), do: Base.decorate(4)
end
`}
	s, cleanup := bbServer(t, base, worker)
	defer cleanup()
	doc := bbOpen(t, s, worker)
	for _, tc := range []struct {
		fn, call string
		line     int
		refs     []string
	}{
		{"early", "decorate(1)", 5, []string{"lib/worker.ex:3", "lib/worker.ex:5"}},
		{"late", "decorate(2)", 5, []string{"lib/worker.ex:3", "lib/worker.ex:5"}},
		{"export", "decorate(3)", 2, []string{"lib/worker.ex:6"}},
		{"other", "decorate(4)", 17, []string{"lib/worker.ex:8"}},
	} {
		l, c := position(t, worker.src, tc.call, "decorate")
		if defs := bbLines(definitionAt(t, s, doc, l, c+2), s.projectRoot); !slices.Equal(defs, []string{fmt.Sprintf("lib/base.ex:%d", tc.line)}) {
			t.Errorf("%s definition = %v, want line %d", tc.fn, defs, tc.line)
		}
		if got := bbLines(referencesAt(t, s, doc, l, c), s.projectRoot); !slices.Equal(got, tc.refs) {
			t.Errorf("%s refs = %v, want %v", tc.fn, got, tc.refs)
		}
		out, err := s.CalleesOf("MyApp.Worker", tc.fn)
		if err != nil || len(out) != 1 || out[0].Line != tc.line {
			t.Errorf("%s outgoing = %v, %v, want line %d", tc.fn, out, err, tc.line)
		}
		if tc.line == 5 && prepareRenameAt(t, s, doc, l, c) != nil {
			t.Errorf("%s offered an unsafe rename of a quoted function", tc.fn)
		}
	}
	checkElixir(t, base.src+worker.src+`{:local, 1} = MyApp.Worker.early()
{:local, 2} = MyApp.Worker.late()
{:export, 3} = MyApp.Worker.export()
{:other, 4} = MyApp.Worker.other()
`)
}

func TestImportBindingQuotedStringInterpUnquote(t *testing.T) {
	const src = `defmodule SharedLib.Base do
  def decorate(x), do: "v#{x}"
  defmacro __using__(_) do
    quote do
      import unquote(__MODULE__), only: []
      def decorate(x), do: {:local, x}
      def info(), do: {"#{unquote(decorate(3))}", decorate(2)}
    end
  end
end
defmodule MyApp.Worker do
  use SharedLib.Base
  def other(), do: SharedLib.Base.decorate(4)
end
`
	const checks = "\n{\"v3\", {:local, 2}} = MyApp.Worker.info()\n\"v4\" = MyApp.Worker.other()\n"
	renamed := checkNavigationSites(t, src, "decorate", navigationSites{lines: []int{2, 7, 13}})
	checkElixir(t, src+checks)
	checkElixir(t, renamed+checks)
}

func TestImportBindingInjectedAliasExclusionRefs(t *testing.T) {
	const base = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      alias SharedLib.One, as: Tools
      import SharedLib.One
    end
  end
end
`
	const worker = `defmodule MyApp.Worker do
  use SharedLib.Base
  import Tools, only: []
  import SharedLib.Two
  def run(), do: decorate(1)
end
`
	checkElixir(t, base+worker+"{:two, 1} = MyApp.Worker.run()\n")
	fb := bbFile{"lib/base.ex", base}
	fw := bbFile{"lib/worker.ex", worker}
	s, cleanup := bbServer(t, fb, fw)
	defer cleanup()
	docBase := bbOpen(t, s, fb)
	l, c := position(t, base, "def decorate(x), do: {:one, x}", "decorate")
	if refs := bbLines(referencesAt(t, s, docBase, l, c), s.projectRoot); len(refs) != 0 {
		t.Fatalf("SharedLib.One.decorate references = %v, want none", refs)
	}
	in, err := s.IncomingCalls(context.Background(), &protocol.CallHierarchyIncomingCallsParams{
		Item: protocol.CallHierarchyItem{Data: map[string]string{"module": "SharedLib.One", "function": "decorate", "arity": "1"}},
	})
	if err != nil || len(in) != 0 {
		t.Fatalf("SharedLib.One.decorate incoming = %v, %v, want none", in, err)
	}
}

func TestImportBindingQuotedDefaultsAndTypespecs(t *testing.T) {
	const base = `defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      def decorate(x, tag \\ :ok), do: {tag, x}
      def status(), do: :ok
    end
  end
end
`
	const worker = `defmodule MyApp.Worker do
  use SharedLib.Base
  @type status() :: :ok | :error
  @spec check(status()) :: status()
  def check(_), do: status()
  def one(), do: decorate(1)
  def two(), do: decorate(2, :custom)
end
`
	checkElixir(t, base+worker+":ok = MyApp.Worker.check(:ok)\n{:ok, 1} = MyApp.Worker.one()\n{:custom, 2} = MyApp.Worker.two()\n")
	fb := bbFile{"lib/base.ex", base}
	fw := bbFile{"lib/worker.ex", worker}
	s, cleanup := bbServer(t, fb, fw)
	defer cleanup()
	docB := bbOpen(t, s, fb)
	docW := bbOpen(t, s, fw)

	for _, cursor := range []struct {
		doc  string
		src  string
		text string
	}{
		{docB, base, "def decorate"},
		{docW, worker, "decorate(1)"},
		{docW, worker, "decorate(2, :custom)"},
	} {
		l, c := position(t, cursor.src, cursor.text, "decorate")
		got := bbLines(referencesAt(t, s, cursor.doc, l, c), s.projectRoot)
		if !slices.Equal(got, []string{"lib/worker.ex:6", "lib/worker.ex:7"}) {
			t.Errorf("from %q: quoted default refs = %v, want [lib/worker.ex:6 lib/worker.ex:7]", cursor.text, got)
		}
	}

	ls, cs := position(t, base, "def status", "status")
	if got := bbLines(referencesAt(t, s, docB, ls, cs), s.projectRoot); !slices.Equal(got, []string{"lib/worker.ex:5"}) {
		t.Errorf("quoted status refs = %v, want only [lib/worker.ex:5]", got)
	}
}

func TestImportBindingQuoteAliasOrderAndTransitiveExpansion(t *testing.T) {
	t.Run("later_transitive_use_overrides_earlier_quote_alias", func(t *testing.T) {
		fOne := bbFile{"lib/one.ex", "defmodule SharedLib.One do\n  def decorate(x), do: {:one, x}\nend\n"}
		fTwo := bbFile{"lib/two.ex", "defmodule SharedLib.Two do\n  def decorate(x), do: {:two, x}\nend\n"}
		fInner := bbFile{"lib/inner.ex", "defmodule SharedLib.Inner do\n  defmacro __using__(_) do\n    quote do\n      alias(SharedLib.Two, as: Tools)\n    end\n  end\nend\n"}
		fOuter := bbFile{"lib/outer.ex", "defmodule SharedLib.Outer do\n  defmacro __using__(_) do\n    quote do\n      alias SharedLib.One, as: Tools\n      use SharedLib.Inner\n    end\n  end\nend\n"}
		fWorker := bbFile{"lib/worker.ex", "defmodule MyApp.Worker do\n  use SharedLib.Outer\n  def run(), do: Tools.decorate(1)\nend\n"}
		checkElixir(t, fOne.src+fTwo.src+fInner.src+fOuter.src+fWorker.src+"{:two, 1} = MyApp.Worker.run()\n")
		s, cleanup := bbServer(t, fOne, fTwo, fInner, fOuter, fWorker)
		defer cleanup()
		doc := bbOpen(t, s, fWorker)
		l, c := position(t, fWorker.src, "Tools.decorate(1)", "decorate")
		if got := bbLines(definitionAt(t, s, doc, l, c), s.projectRoot); !slices.Equal(got, []string{"lib/two.ex:2"}) {
			t.Errorf("definition = %v, want [lib/two.ex:2]", got)
		}
		if out, err := s.CalleesOf("MyApp.Worker", "run"); err != nil || len(out) != 1 || out[0].Module != "SharedLib.Two" {
			t.Errorf("outgoing = %+v, %v, want SharedLib.Two", out, err)
		}
	})

	t.Run("outer_quote_alias_after_transitive_use_overrides_inner_alias", func(t *testing.T) {
		fOne := bbFile{"lib/one.ex", "defmodule SharedLib.One do\n  def decorate(x), do: {:one, x}\nend\n"}
		fTwo := bbFile{"lib/two.ex", "defmodule SharedLib.Two do\n  def decorate(x), do: {:two, x}\nend\n"}
		fInner := bbFile{"lib/inner.ex", "defmodule SharedLib.Inner do\n  defmacro __using__(_) do\n    quote do\n      alias SharedLib.One, as: Tools\n    end\n  end\nend\n"}
		fOuter := bbFile{"lib/outer.ex", "defmodule SharedLib.Outer do\n  defmacro __using__(_) do\n    quote do\n      use SharedLib.Inner\n      alias(SharedLib.Two, as: Tools)\n    end\n  end\nend\n"}
		fWorker := bbFile{"lib/worker.ex", "defmodule MyApp.Worker do\n  use SharedLib.Outer\n  import Tools\n  def run(), do: decorate(1)\nend\n"}
		checkElixir(t, fOne.src+fTwo.src+fInner.src+fOuter.src+fWorker.src+"{:two, 1} = MyApp.Worker.run()\n")
		s, cleanup := bbServer(t, fOne, fTwo, fInner, fOuter, fWorker)
		defer cleanup()
		doc := bbOpen(t, s, fWorker)
		l, c := position(t, fWorker.src, "decorate(1)", "decorate")
		if got := bbLines(definitionAt(t, s, doc, l, c), s.projectRoot); !slices.Equal(got, []string{"lib/two.ex:2"}) {
			t.Errorf("definition = %v, want [lib/two.ex:2]", got)
		}
	})
}

func TestImportBindingUsingAboveExportSkipsQuoteDefs(t *testing.T) {
	const src = `defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      import unquote(__MODULE__), only: []
      def decorate(quoted_param), do: {:local, quoted_param}
      def quoted_only(x), do: x
      def info(), do: {"#{unquote(decorate(3))}", decorate(2)}
    end
  end
  def decorate(export_param), do: "v#{export_param}"
  def caller(), do: decorate(1)
end
defmodule MyApp.Worker do
  use SharedLib.Base
  def other(), do: SharedLib.Base.decorate(4)
end
`
	const checks = "\n{\"v3\", {:local, 2}} = MyApp.Worker.info()\n\"v1\" = SharedLib.Base.caller()\n\"v4\" = MyApp.Worker.other()\n"
	f := bbFile{"lib/base.ex", src}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	doc := bbOpen(t, s, f)
	for _, marker := range []string{"def caller(), do: decorate(1)", "unquote(decorate(3))"} {
		l, c := position(t, src, marker, "decorate")
		if got := bbLines(definitionAt(t, s, doc, l, c), s.projectRoot); !slices.Equal(got, []string{"lib/base.ex:10"}) {
			t.Errorf("%s definition = %v, want [lib/base.ex:10]", marker, got)
		}
		sig, err := s.SignatureHelp(context.Background(), &protocol.SignatureHelpParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(doc)},
				Position:     protocol.Position{Line: l, Character: c + uint32(len("decorate("))},
			},
		})
		if err != nil || sig == nil || len(sig.Signatures) == 0 || sig.Signatures[0].Label != "decorate(export_param)" {
			t.Errorf("%s signature = %+v, %v, want decorate(export_param)", marker, sig, err)
		}
	}
	lc, cc := position(t, src, "def caller(), do: decorate(1)", "decorate")
	for _, item := range completionAt(t, s, doc, lc, cc+3) {
		if item.Label == "quoted_only" || item.Label == "quoted_only/1" {
			t.Errorf("leaked quote-only completion into defining module: %+v", item)
		}
		if (item.Label == "decorate" || item.Label == "decorate/1") && strings.Contains(item.InsertText, "quoted_param") {
			t.Errorf("leaked quote parameter into defining module completion: %+v", item)
		}
	}
	renamed := checkNavigation(t, src, "decorate", []int{10, 7, 11, 15})
	checkElixir(t, src+checks)
	checkElixir(t, renamed+checks)
}

func TestImportBindingUnquoteSelfModuleCallInQuote(t *testing.T) {
	const clean = `defmodule SharedLib.Other do
  def helper(x), do: {:other, x}
end
defmodule SharedLib.Base do
  def helper(x), do: "h#{x}"
  defmacro __using__(_) do
    quote do
      def val1(), do: unquote(__MODULE__.helper(1))
      def val2(), do: "#{unquote(__MODULE__.helper(2))}"
    end
  end
end
defmodule MyApp.Worker do
  use SharedLib.Base
  def other(), do: SharedLib.Other.helper(3)
end
`
	const checks = "\n\"h1\" = MyApp.Worker.val1()\n\"h2\" = MyApp.Worker.val2()\n{:other, 3} = MyApp.Worker.other()\n"
	renamedBase := checkNavigation(t, clean, "helper", []int{5, 8, 9})
	renamedOther := checkNavigation(t, clean, "helper", []int{2, 15})
	checkElixir(t, clean+checks)
	checkElixir(t, renamedBase+checks)
	checkElixir(t, renamedOther+checks)
}

func TestImportBindingQualifiedExports(t *testing.T) {
	base := bbFile{"lib/base.ex", `defmodule SharedLib.Tools do
  @doc "Only imported, not exported"
  def hidden(x), do: x
end
defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      import SharedLib.Tools
      def work(), do: :empty
      def work(injected), do: injected
    end
  end
end
`}
	worker := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
  use SharedLib.Base
  def work(left, right), do: {left, right}
  def local(), do: {work(1), hidden(2)}
end
`}
	caller := bbFile{"lib/caller.ex", `defmodule MyApp.Caller do
  def bad(), do: MyApp.Worker.hidden(1)
  def good(), do: MyApp.Worker.work(1)
end
`}
	s, cleanup := bbServer(t, base, worker, caller)
	defer cleanup()
	doc := bbOpen(t, s, caller)
	ctx := context.Background()
	for _, tc := range []struct{ marker, name, location string }{
		{"MyApp.Worker.hidden(1)", "hidden", "lib/worker.ex:1"},
		{"MyApp.Worker.work(1)", "work", "lib/base.ex:10"},
	} {
		l, c := position(t, caller.src, tc.marker, tc.name)
		if got := bbLines(definitionAt(t, s, doc, l, c), s.projectRoot); !slices.Equal(got, []string{tc.location}) {
			t.Errorf("%s definition = %v, want %s", tc.marker, got, tc.location)
		}
		pos := protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(doc)},
			Position:     protocol.Position{Line: l, Character: c},
		}
		hover := hoverAt(t, s, doc, l, c)
		if tc.name == "hidden" {
			if hover != nil && strings.Contains(hover.Contents.Value, "Only imported") {
				t.Errorf("import leaked into qualified hover: %v", hover)
			}
			if got, err := s.PrepareCallHierarchy(ctx, &protocol.CallHierarchyPrepareParams{TextDocumentPositionParams: pos}); err != nil || len(got) != 0 {
				t.Errorf("import leaked into qualified hierarchy: %v, %v", got, err)
			}
		} else {
			if hover == nil || !strings.Contains(hover.Contents.Value, "work(injected)") {
				t.Errorf("wrong hover: %v", hover)
			}
			pos.Position.Character += uint32(len("work("))
			sig, err := s.SignatureHelp(ctx, &protocol.SignatureHelpParams{TextDocumentPositionParams: pos})
			if err != nil || sig == nil || len(sig.Signatures) == 0 || sig.Signatures[0].Label != "work(injected)" {
				t.Errorf("wrong signature: %v, %v", sig, err)
			}
		}
	}
	for _, tc := range []struct {
		f      bbFile
		marker string
	}{{base, "work(injected)"}, {worker, "work(1)"}, {caller, "work(1)"}} {
		f := tc.f
		doc := bbOpen(t, s, f)
		l, c := position(t, f.src, tc.marker, "work")
		refs := bbLines(referencesAt(t, s, doc, l, c), s.projectRoot)
		slices.Sort(refs)
		if !slices.Equal(refs, []string{"lib/caller.ex:3", "lib/worker.ex:4"}) {
			t.Errorf("%s work/1 refs = %v", f.rel, refs)
		}
	}
}

func TestImportBindingShadowedSplitCalls(t *testing.T) {
	const src = `defmodule SharedLib.Tools do
  def work(x), do: {:first, x}
end
defmodule SharedLib.Two do
  def work(x), do: {:second, x}
end
defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      alias SharedLib.Two, as: Tools
    end
  end
end
defmodule MyApp.Worker do
  alias SharedLib.Tools
  def before_use(), do: Tools.work(1)
  use SharedLib.Base
  def after_use(), do: Tools.work(2)
  def split(), do: Tools.
    work(3)
end
`
	const assertions = "{:first, 1} = MyApp.Worker.before_use()\n{:second, 2} = MyApp.Worker.after_use()\n{:second, 3} = MyApp.Worker.split()\n"
	for _, sites := range [][]int{{2, 16}, {5, 18, 20}} {
		t.Run(fmt.Sprint(sites[0]), func(t *testing.T) { checkElixir(t, checkNavigation(t, src, "work", sites)+assertions) })
	}
	checkHierarchyAgainstElixir(t, src, assertions, nil, "SharedLib.Tools.work/1", "SharedLib.Two.work/1")
}

func TestImportBindingQualifiedQuotedCallsUnified(t *testing.T) {
	fBase := bbFile{"lib/base.ex", `defmodule SharedLib.SubBase do
  defmacro __using__(_) do
    quote do
      def decorate(x), do: {:local, x}
    end
  end
end
defmodule SharedLib.Root do
  defmacro __using__(_) do
    quote do
      alias SharedLib.SubBase
    end
  end
end
`}
	fWorker := bbFile{"lib/worker.ex", `defmodule MyApp.First do
  use SharedLib.Root
  use SubBase
  def local_call(), do: decorate(1)
  def self_call(), do: __MODULE__.decorate(2)
end
`}
	fCaller := bbFile{"lib/caller.ex", `defmodule MyApp.Caller do
  def ext_call(), do: MyApp.First.decorate(3)
  def future(), do: MyApp.First.not_yet_defined(4)
end
`}
	checkElixir(t, fBase.src+fWorker.src+fCaller.src+`{:local, 1} = MyApp.First.local_call()
{:local, 2} = MyApp.First.self_call()
{:local, 3} = MyApp.Caller.ext_call()
`)
	s, cleanup := bbServer(t, fBase, fWorker, fCaller)
	defer cleanup()
	docB := bbOpen(t, s, fBase)
	docW := bbOpen(t, s, fWorker)
	docC := bbOpen(t, s, fCaller)

	if members := s.ModuleMembers("MyApp.First"); len(members) != 1 || members[0].Name != "decorate" {
		t.Errorf("ModuleMembers(MyApp.First) = %+v, want [decorate/1]", members)
	}
	if out, err := s.CalleesOf("MyApp.Caller", "ext_call"); err != nil || len(out) != 1 || out[0].Line != 4 {
		t.Errorf("CalleesOf(MyApp.Caller.ext_call) = %+v, %v, want lib/base.ex:4", out, err)
	}

	wantRefs := []string{"lib/caller.ex:2", "lib/worker.ex:4", "lib/worker.ex:5"}
	for _, cursor := range []struct {
		doc, src, marker string
	}{
		{docB, fBase.src, "def decorate(x)"},
		{docW, fWorker.src, "decorate(1)"},
		{docW, fWorker.src, "__MODULE__.decorate(2)"},
		{docC, fCaller.src, "MyApp.First.decorate(3)"},
	} {
		l, c := position(t, cursor.src, cursor.marker, "decorate")
		if defs := bbLines(definitionAt(t, s, cursor.doc, l, c), s.projectRoot); !slices.Equal(defs, []string{"lib/base.ex:4"}) {
			t.Errorf("%s: definition = %v, want [lib/base.ex:4]", cursor.marker, defs)
		}
		gotRefs := bbLines(referencesAt(t, s, cursor.doc, l, c), s.projectRoot)
		slices.Sort(gotRefs)
		if !slices.Equal(gotRefs, wantRefs) {
			t.Errorf("%s: references = %v, want %v", cursor.marker, gotRefs, wantRefs)
		}
		pos := protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(cursor.doc)},
			Position:     protocol.Position{Line: l, Character: c},
		}
		items, err := s.PrepareCallHierarchy(context.Background(), &protocol.CallHierarchyPrepareParams{TextDocumentPositionParams: pos})
		if err != nil || len(items) != 1 {
			t.Fatalf("%s: PrepareCallHierarchy = %+v, %v", cursor.marker, items, err)
		}
		in, err := s.IncomingCalls(context.Background(), &protocol.CallHierarchyIncomingCallsParams{Item: items[0]})
		if err != nil || len(in) != 3 {
			t.Errorf("%s: IncomingCalls = %+v, %v, want 3 callers", cursor.marker, in, err)
		}
		if r := prepareRenameAt(t, s, cursor.doc, l, c); r != nil {
			t.Errorf("%s: offered unsafe rename %+v on quote-injected def", cursor.marker, r)
		}
		if edit, _ := s.RenameEdit(context.Background(), &protocol.RenameParams{TextDocumentPositionParams: pos, NewName: "renamed"}); edit != nil {
			t.Errorf("%s: RenameEdit succeeded on quote-injected def: %+v", cursor.marker, edit)
		}
	}

	// Not-yet-defined qualified functions must still allow TDD PrepareRename.
	lf, cf := position(t, fCaller.src, "not_yet_defined(4)", "not_yet_defined")
	if r := prepareRenameAt(t, s, docC, lf, cf); r == nil {
		t.Error("expected PrepareRename to remain allowed on not-yet-defined qualified call")
	}
}

func TestImportBindingDynamicUseWrapperAndStaticMatcher(t *testing.T) {
	t.Run("dynamic_use_unquote_wrapper", func(t *testing.T) {
		fTarget := bbFile{"lib/target.ex", "defmodule SharedLib.Target do\n  def decorate(x), do: {:target, x}\nend\n"}
		fProv := bbFile{"lib/provider.ex", `defmodule SharedLib.Provider do
  defmacro __using__(_) do
    quote do
      import SharedLib.Target
      def quoted_fn(x), do: {:quoted, x}
    end
  end
end
defmodule SharedLib.UseWrapper do
  defmacro __using__(opts) do
    p = Keyword.get(opts, :provider)
    quote do
      use unquote(p)
    end
  end
end
`}
		fWorker := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
  use SharedLib.UseWrapper, provider: SharedLib.Provider
  def run_imp(), do: decorate(1)
  def run_quo(), do: quoted_fn(2)
end
`}
		s, cleanup := bbServer(t, fTarget, fProv, fWorker)
		defer cleanup()
		docT := bbOpen(t, s, fTarget)
		docW := bbOpen(t, s, fWorker)

		lt, ct := position(t, fTarget.src, "def decorate(x)", "decorate")
		if got := bbLines(referencesAt(t, s, docT, lt, ct), s.projectRoot); !slices.Equal(got, []string{"lib/worker.ex:3"}) {
			t.Errorf("imported refs through use unquote(p) = %v, want [lib/worker.ex:3]", got)
		}
		lq, cq := position(t, fWorker.src, "quoted_fn(2)", "quoted_fn")
		if got := bbLines(referencesAt(t, s, docW, lq, cq), s.projectRoot); !slices.Equal(got, []string{"lib/worker.ex:4"}) {
			t.Errorf("quoted refs through use unquote(p) = %v, want [lib/worker.ex:4]", got)
		}
		edit := renameAt(t, s, docT, lt, ct, "format")
		gotT := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, fTarget.rel), fTarget.src)
		gotW := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, fWorker.rel), fWorker.src)
		checkElixir(t, gotT+fProv.src+gotW+"{:target, 1} = MyApp.Worker.run_imp()\n{:quoted, 2} = MyApp.Worker.run_quo()\n")
	})

	t.Run("bystander_and_static_transitive_case_template_allocations", func(t *testing.T) {
		s, cleanup := setupTestServer(t)
		defer cleanup()
		indexFile(t, s.store, s.projectRoot, "lib/repo.ex", `defmodule MyApp.Repo do
  defmacro __using__(_) do
    quote do
      alias MyApp.Repo
    end
  end
  def all(q), do: q
  def insert(c), do: c
end
`)
		indexFile(t, s.store, s.projectRoot, "lib/opt_imp.ex", `defmodule MyApp.OptImp do
  defmacro __using__(opts) do
    m = Keyword.get(opts, :mod)
    quote do
      import unquote(m)
    end
  end
end
defmodule MyApp.OptConsumer do
  use MyApp.OptImp, mod: Enum
end
`)
		indexFile(t, s.store, s.projectRoot, "lib/conn_test.ex", `defmodule SharedLib.ConnHelpers do
  def json_resp(conn, code), do: {conn, code}
end
defmodule MyAppWeb.Routes do
  def verified_routes(), do: quote(do: :ok)
  defmacro __using__(which) when is_atom(which), do: apply(__MODULE__, which, [])
end
defmodule MyAppWeb.ConnCase do
  use ExUnit.CaseTemplate
  using do
    quote do
      use MyAppWeb.Routes, :verified_routes
      import SharedLib.ConnHelpers
    end
  end
end
`)
		indexFile(t, s.store, s.projectRoot, "lib/accounts.ex", "defmodule MyApp.Accounts do\n  use MyApp.Repo\n  def list(), do: Repo.all(:users)\nend\n")
		for i := range 200 {
			indexFile(t, s.store, s.projectRoot, fmt.Sprintf("test/bystander_%03d_test.exs", i), fmt.Sprintf(`defmodule MyApp.Bystander%03dTest do
  use MyApp.Repo
  use MyAppWeb.ConnCase, async: true
  def save(x), do: Repo.insert(x)
  def check(c), do: json_resp(c, 200)
  def pad(), do: %q
end
`, i, strings.Repeat("x", 4096)))
		}
		opts := NameReferenceOptions{FollowDelegates: true, ExcludeStdlib: true}
		_, _ = s.ReferenceNames("MyApp.Repo", "all", opts)
		_, _ = s.ReferenceNames("SharedLib.ConnHelpers", "json_resp", opts)

		var b1, a1 runtime.MemStats
		runtime.ReadMemStats(&b1)
		repoLocs, err := s.ReferenceNames("MyApp.Repo", "all", opts)
		runtime.ReadMemStats(&a1)
		if err != nil || len(repoLocs) != 1 {
			t.Fatalf("Repo.all = %v, %v", len(repoLocs), err)
		}
		if alloc := a1.TotalAlloc - b1.TotalAlloc; alloc > 2<<20 {
			t.Errorf("Repo.all allocated %d bytes with 200 bystanders + open import injector (want < 2MB)", alloc)
		}

		var b2, a2 runtime.MemStats
		runtime.ReadMemStats(&b2)
		connLocs, err := s.ReferenceNames("SharedLib.ConnHelpers", "json_resp", opts)
		runtime.ReadMemStats(&a2)
		if err != nil || len(connLocs) != 200 {
			t.Fatalf("ConnHelpers.json_resp = %d, %v", len(connLocs), err)
		}
		if alloc := a2.TotalAlloc - b2.TotalAlloc; alloc > 2<<20 {
			t.Errorf("static transitive CaseTemplate allocated %d bytes across 200 consumers (want < 2MB)", alloc)
		}
	})
}

func TestCleanupUnifications(t *testing.T) {
	ctx := context.Background()

	t.Run("injectedAliasRefs_resolves_aliased_use_option", func(t *testing.T) {
		s, cleanup := setupTestServer(t)
		defer cleanup()
		indexFile(t, s.store, s.projectRoot, "lib/target.ex", "defmodule SharedLib.Target do\n  def run(x), do: x\nend\n")
		indexFile(t, s.store, s.projectRoot, "lib/sub.ex", `defmodule SharedLib.SubInjector do
  defmacro __using__(_) do
    quote do
      alias SharedLib.Target, as: Tools
    end
  end
end
`)
		indexFile(t, s.store, s.projectRoot, "lib/root.ex", `defmodule SharedLib.Root do
  defmacro __using__(opts) do
    sub = Keyword.get(opts, :sub)
    quote do
      use unquote(sub)
    end
  end
end
`)
		workerPath := filepath.Join(s.projectRoot, "lib/worker.ex")
		indexFile(t, s.store, s.projectRoot, "lib/worker.ex", `defmodule MyApp.Worker do
  alias SharedLib.SubInjector
  use SharedLib.Root, sub: SubInjector
  def exec(x), do: Tools.run(x)
end
`)
		locs, err := s.ReferenceNames("SharedLib.Target", "run", NameReferenceOptions{FollowDelegates: true, ExcludeStdlib: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(locs) != 1 || locs[0].FilePath != workerPath || locs[0].Line != 4 {
			t.Fatalf("ReferenceNames(SharedLib.Target.run) = %+v, want [%s:4]", locs, workerPath)
		}
	})

	t.Run("Declaration_follows_dynamic_use_option_without_sibling_leak", func(t *testing.T) {
		s, cleanup := setupTestServer(t)
		defer cleanup()
		proPath := filepath.Join(s.projectRoot, "lib/pro.ex")
		indexFile(t, s.store, s.projectRoot, "lib/pro.ex", "defmodule SharedLib.ProWorker do\n  @callback process(term()) :: :ok\nend\n")
		indexFile(t, s.store, s.projectRoot, "lib/other.ex", "defmodule SharedLib.OtherWorker do\n  @callback process(term()) :: :ok\nend\n")
		indexFile(t, s.store, s.projectRoot, "lib/base.ex", `defmodule SharedLib.Base do
  defmacro __using__(opts) do
    worker = Keyword.get(opts, :worker)
    quote do
      use unquote(worker)
    end
  end
end
`)
		const jobsSrc = `defmodule MyApp.Sibling do
  use SharedLib.Base, worker: SharedLib.OtherWorker
end

defmodule MyApp.Job do
  alias SharedLib.ProWorker
  use SharedLib.Base, worker: ProWorker
  @impl true
  def process(arg), do: arg
end
`
		indexFile(t, s.store, s.projectRoot, "lib/jobs.ex", jobsSrc)
		jobsURI := pathToURI(filepath.Join(s.projectRoot, "lib/jobs.ex"))
		s.docs.Set(string(jobsURI), jobsSrc)

		jl, jc := position(t, jobsSrc, "def process(arg)", "process")
		decls, err := s.Declaration(ctx, &protocol.DeclarationParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: jobsURI},
				Position:     protocol.Position{Line: jl, Character: jc},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(decls) != 1 || uriToPath(decls[0].URI) != proPath || decls[0].Range.Start.Line != 1 {
			t.Fatalf("Declaration = %+v, want only %s:2", decls, proPath)
		}
	})

	t.Run("Definition_and_Hover_do_not_leak_sibling_module_use", func(t *testing.T) {
		s, cleanup := setupTestServer(t)
		defer cleanup()
		indexFile(t, s.store, s.projectRoot, "lib/sibling_use.ex", `defmodule SharedLib.SiblingUse do
  defmacro __using__(_) do
    quote do
      @doc "sibling doc"
      def ghost(x), do: x
    end
  end
end
`)
		const multiSrc = `defmodule MyApp.First do
  use SharedLib.SiblingUse
end

defmodule MyApp.Second do
  import SharedLib.Missing, only: [ghost: 1]
  def run(x), do: ghost(x)
end
`
		indexFile(t, s.store, s.projectRoot, "lib/multi.ex", multiSrc)
		multiURI := pathToURI(filepath.Join(s.projectRoot, "lib/multi.ex"))
		s.docs.Set(string(multiURI), multiSrc)
		ml, mc := position(t, multiSrc, "def run(x), do: ghost(x)", "ghost")
		pos := protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: multiURI},
			Position:     protocol.Position{Line: ml, Character: mc},
		}
		if defs, err := s.Definition(ctx, &protocol.DefinitionParams{TextDocumentPositionParams: pos}); err != nil || len(defs) != 0 {
			t.Errorf("Definition leaked sibling module use: %+v (err=%v)", defs, err)
		}
		if hov, err := s.Hover(ctx, &protocol.HoverParams{TextDocumentPositionParams: pos}); err != nil || hov != nil {
			t.Errorf("Hover leaked sibling module use: %+v (err=%v)", hov, err)
		}
	})

	t.Run("Completion_self_module_dot_and_quote_struct_key", func(t *testing.T) {
		s, cleanup := setupTestServer(t)
		defer cleanup()
		const src = `defmodule SharedLib.MacroMod do
  defstruct [:secret]
  def local_helper(x), do: x
  defmodule Sub do
    def sub_fn(), do: :ok
  end
  def build(), do: __MODULE__.
  defmacro __using__(_) do
    quote do
      def caller_struct(), do: %__MODULE__{secret: 1}
      def host_struct(), do: unquote(%__MODULE__{secret: 2})
    end
  end
end
`
		macroPath := filepath.Join(s.projectRoot, "lib/macro_mod.ex")
		indexFile(t, s.store, s.projectRoot, "lib/macro_mod.ex", src)
		macroURI := pathToURI(macroPath)
		s.docs.Set(string(macroURI), src)

		comp, err := s.Completion(ctx, &protocol.CompletionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: macroURI},
				Position:     protocol.Position{Line: 6, Character: uint32(len("  def build(), do: __MODULE__."))},
			},
		})
		if err != nil || comp == nil {
			t.Fatalf("Completion(__MODULE__.) = %+v, %v", comp, err)
		}
		var labels []string
		for _, item := range comp.Items {
			labels = append(labels, item.Label)
		}
		if !slices.Contains(labels, "local_helper/1") || !slices.Contains(labels, "Sub") {
			t.Errorf("Completion(__MODULE__.) labels = %v, want local_helper/1 and Sub", labels)
		}

		cl, cc := position(t, src, "caller_struct(), do: %__MODULE__{secret: 1}", "secret")
		callerDefs, err := s.Definition(ctx, &protocol.DefinitionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: macroURI},
				Position:     protocol.Position{Line: cl, Character: cc},
			},
		})
		if err != nil || len(callerDefs) != 0 {
			t.Errorf("Definition(quote %%__MODULE__{secret}) = %+v, want empty", callerDefs)
		}

		hl, hc := position(t, src, "host_struct(), do: unquote(%__MODULE__{secret: 2})", "secret")
		hostDefs, err := s.Definition(ctx, &protocol.DefinitionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: macroURI},
				Position:     protocol.Position{Line: hl, Character: hc},
			},
		})
		if err != nil || len(hostDefs) != 1 || uriToPath(hostDefs[0].URI) != macroPath || hostDefs[0].Range.Start.Line != 1 {
			t.Errorf("Definition(unquote %%__MODULE__{secret}) = %+v, want %s:2", hostDefs, macroPath)
		}
	})
}

func TestImportBindingSplicedQuoteInsideUnquoteAndInlineHelper(t *testing.T) {
	ctx := context.Background()
	s, cleanup := setupTestServer(t)
	defer cleanup()

	const providers = `defmodule SharedLib.Extra do
  def extra_fn(x), do: {:extra, x}
end
defmodule SharedLib.Tools do
  def tool_fn(x), do: {:tool, x}
end
defmodule SharedLib.InlineHelperMod do
  def inline_fn(x), do: {:inline, x}
end
defmodule SharedLib.SecondHelperMod do
  def second_fn(x), do: {:second, x}
end
defmodule SharedLib.Base do
  defmacro __using__(opts) do
    quote do
      unquote(
        if Keyword.get(opts, :extra, true) do
          quote do
            import SharedLib.Extra
            alias SharedLib.Tools
          end
        end
      )
      {unquote(inline_helper()), unquote(second_helper())}
    end
  end

  defp inline_helper(), do: quote(do: import(SharedLib.InlineHelperMod))
  defp second_helper(), do: quote(do: import(SharedLib.SecondHelperMod))
end
`
	const worker = `defmodule MyApp.Worker do
  use SharedLib.Base, extra: true
  def run(x), do: {extra_fn(x), Tools.tool_fn(x), inline_fn(x), second_fn(x)}
end
`
	provPath := filepath.Join(s.projectRoot, "lib/providers.ex")
	workPath := filepath.Join(s.projectRoot, "lib/worker.ex")
	indexFile(t, s.store, s.projectRoot, "lib/providers.ex", providers)
	indexFile(t, s.store, s.projectRoot, "lib/worker.ex", worker)
	workURI := pathToURI(workPath)
	s.docs.Set(string(workURI), worker)

	for _, tc := range []struct {
		call     string
		wantLine uint32
	}{
		{"extra_fn", 1},
		{"tool_fn", 4},
		{"inline_fn", 7},
		{"second_fn", 10},
	} {
		l, c := position(t, worker, "def run(x), do: {extra_fn(x), Tools.tool_fn(x), inline_fn(x), second_fn(x)}", tc.call)
		defs, err := s.Definition(ctx, &protocol.DefinitionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: workURI},
				Position:     protocol.Position{Line: l, Character: c},
			},
		})
		if err != nil || len(defs) != 1 || uriToPath(defs[0].URI) != provPath || defs[0].Range.Start.Line != tc.wantLine {
			t.Errorf("Definition(%s) = %+v, %v; want %s:%d", tc.call, defs, err, provPath, tc.wantLine+1)
		}
	}

	callees, err := s.CalleesOf("MyApp.Worker", "run")
	if err != nil || len(callees) != 4 {
		t.Fatalf("CalleesOf(MyApp.Worker.run) = %+v, %v; want 4 callees", callees, err)
	}

	t.Run("Elixir", func(t *testing.T) {
		checkElixir(t, providers+"\n"+worker+`
{:extra, 1} = elem(MyApp.Worker.run(1), 0)
{:tool, 1} = elem(MyApp.Worker.run(1), 1)
{:inline, 1} = elem(MyApp.Worker.run(1), 2)
{:second, 1} = elem(MyApp.Worker.run(1), 3)
`)
	})
}

func TestSignatureHelpQualifiedInjectedIncompleteArity(t *testing.T) {
	ctx := context.Background()
	s, cleanup := setupTestServer(t)
	defer cleanup()

	const base = `defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      def work(first, second), do: {first, second}
    end
  end
end
defmodule MyApp.Worker do
  @type work :: atom()
  use SharedLib.Base
end
`
	indexFile(t, s.store, s.projectRoot, "lib/base.ex", base)

	callerURI := pathToURI(filepath.Join(s.projectRoot, "lib/caller.ex"))
	for _, tc := range []struct {
		name      string
		code      string
		cursorCol int
		wantParam uint32
	}{
		{
			name:      "empty_parens",
			code:      "defmodule MyApp.Caller do\n  def run(), do: MyApp.Worker.work()\nend\n",
			cursorCol: len("  def run(), do: MyApp.Worker.work("),
			wantParam: 0,
		},
		{
			name:      "first_arg_before_comma",
			code:      "defmodule MyApp.Caller do\n  def run(a), do: MyApp.Worker.work(a)\nend\n",
			cursorCol: len("  def run(a), do: MyApp.Worker.work(a"),
			wantParam: 0,
		},
		{
			name:      "second_arg_after_comma",
			code:      "defmodule MyApp.Caller do\n  def run(a), do: MyApp.Worker.work(a, )\nend\n",
			cursorCol: len("  def run(a), do: MyApp.Worker.work(a, "),
			wantParam: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.docs.Set(string(callerURI), tc.code)
			sig, err := s.SignatureHelp(ctx, &protocol.SignatureHelpParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: callerURI},
					Position:     protocol.Position{Line: 1, Character: uint32(tc.cursorCol)},
				},
			})
			if err != nil || sig == nil || len(sig.Signatures) == 0 {
				t.Fatalf("SignatureHelp(%s) = %+v, %v; want work(first, second)", tc.name, sig, err)
			}
			if sig.Signatures[0].Label != "work(first, second)" || sig.ActiveParameter != tc.wantParam {
				t.Errorf("SignatureHelp(%s) = label %q active %d, want work(first, second) active %d",
					tc.name, sig.Signatures[0].Label, sig.ActiveParameter, tc.wantParam)
			}
		})
	}
}

func TestImportBindingQuotedPrivateRemoteVisibility(t *testing.T) {
	ctx := context.Background()
	s, cleanup := setupTestServer(t)
	defer cleanup()

	const src = `defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      defp secret(x), do: {:secret, x}
    end
  end
end
defmodule MyApp.Worker do
  use SharedLib.Base
  def ok(x), do: secret(x)
end
defmodule MyApp.Caller do
  def bad(x), do: MyApp.Worker.secret(x)
end
`
	filePath := filepath.Join(s.projectRoot, "lib/private_quote.ex")
	indexFile(t, s.store, s.projectRoot, "lib/private_quote.ex", src)
	docURI := pathToURI(filePath)
	s.docs.Set(string(docURI), src)

	// Bare call inside MyApp.Worker resolves to defp secret/1.
	okLine, okCol := position(t, src, "def ok(x), do: secret(x)", "secret")
	defs, err := s.Definition(ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: docURI},
			Position:     protocol.Position{Line: okLine, Character: okCol},
		},
	})
	if err != nil || len(defs) != 1 || defs[0].Range.Start.Line != 3 {
		t.Fatalf("Definition(bare secret) = %+v, %v; want line 4", defs, err)
	}
	okCallees, err := s.CalleesOf("MyApp.Worker", "ok")
	if err != nil || len(okCallees) != 1 || okCallees[0].Function != "secret" {
		t.Fatalf("CalleesOf(MyApp.Worker.ok) = %+v, %v; want [secret]", okCallees, err)
	}

	// Remote qualified call MyApp.Worker.secret(x) is invalid in Elixir and must not
	// produce call-hierarchy edges, hover/signature help for defp, or references.
	badCallees, err := s.CalleesOf("MyApp.Caller", "bad")
	if err != nil || len(badCallees) != 0 {
		t.Errorf("CalleesOf(MyApp.Caller.bad) = %+v, %v; want empty", badCallees, err)
	}

	badLine, badCol := position(t, src, "def bad(x), do: MyApp.Worker.secret(x)", "secret")
	items, err := s.PrepareCallHierarchy(ctx, &protocol.CallHierarchyPrepareParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: docURI},
			Position:     protocol.Position{Line: badLine, Character: badCol},
		},
	})
	if err != nil || len(items) != 0 {
		t.Errorf("PrepareCallHierarchy(MyApp.Worker.secret) = %+v, %v; want empty", items, err)
	}

	sig, err := s.SignatureHelp(ctx, &protocol.SignatureHelpParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: docURI},
			Position:     protocol.Position{Line: badLine, Character: badCol + uint32(len("secret("))},
		},
	})
	if err != nil || sig != nil {
		t.Errorf("SignatureHelp(MyApp.Worker.secret(x)) = %+v, %v; want nil", sig, err)
	}

	// References from defp secret in quote must include bare ok(x) on line 10, not MyApp.Caller.bad on line 13.
	defLine, defCol := position(t, src, "defp secret(x)", "secret")
	refs, err := s.References(ctx, &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: docURI},
			Position:     protocol.Position{Line: defLine, Character: defCol},
		},
		Context: protocol.ReferenceContext{IncludeDeclaration: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	var refLines []int
	for _, r := range refs {
		refLines = append(refLines, int(r.Range.Start.Line)+1)
	}
	slices.Sort(refLines)
	if !slices.Equal(refLines, []int{4, 10}) {
		t.Errorf("References(defp secret) lines = %v, want [4 10]", refLines)
	}
}

func TestReferenceNamesMultipleQuotedProviders(t *testing.T) {
	const providers = `defmodule SharedLib.First do
  defmacro __using__(_) do
    quote do
      def work(), do: :empty
      def work(x), do: {:first, x}
    end
  end
end
defmodule SharedLib.Second do
  defmacro __using__(_) do
    quote do
      def work(x, y), do: {:second, x, y}
    end
  end
end
`
	const consumers = `defmodule MyApp.Worker do
  use SharedLib.First
  use SharedLib.Second
  def zero(), do: work()
  def one(), do: work(1)
  def two(), do: work(1, 2)
end
defmodule MyApp.Caller do
  def zero(), do: MyApp.Worker.work()
  def one(), do: MyApp.Worker.work(1)
  def two(), do: MyApp.Worker.work(1, 2)
end
`
	// This file only uses the first provider. A scan rooted at the last
	// provider cannot discover its calls, even when both providers share a file.
	const other = `defmodule MyApp.Other do
  use SharedLib.First
  def run(), do: work(1)
end
`
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%t", mixed), func(t *testing.T) {
			src := consumers
			shift := 0
			if mixed {
				src = strings.Replace(src, "def zero(), do: work()", "def work(a, b, c), do: {a, b, c}\n  def three(), do: work(1, 2, 3)\n  def zero(), do: work()", 1)
				shift = 2
			}
			s, cleanup := bbServer(t, bbFile{"lib/providers.ex", providers}, bbFile{"lib/consumers.ex", src}, bbFile{"lib/other.ex", other})
			defer cleanup()
			for _, arity := range []int{-1, 0, 1, 2} {
				refs, err := s.ReferenceNames("MyApp.Worker", "work", NameReferenceOptions{Kind: NameKindCallable, IncludeDeclaration: true, HasArity: arity >= 0, Arity: arity})
				if err != nil {
					t.Fatal(err)
				}
				var want []string
				for a, head := range []int{4, 5, 12} {
					if arity < 0 || arity == a {
						want = append(want, fmt.Sprintf("lib/providers.ex:%d", head), fmt.Sprintf("lib/consumers.ex:%d", 4+a+shift), fmt.Sprintf("lib/consumers.ex:%d", 9+a+shift))
						if a == 1 {
							want = append(want, "lib/other.ex:3")
						}
					}
				}
				if arity < 0 && mixed {
					want = append(want, "lib/consumers.ex:4", "lib/consumers.ex:5")
				}
				got := nameLines(refs, s.projectRoot)
				slices.Sort(got)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Errorf("work arity %d: got %v, want %v", arity, got, want)
				}
			}
			checkElixir(t, providers+src+other+":empty = MyApp.Worker.zero()\n{:first, 1} = MyApp.Caller.one()\n{:second, 1, 2} = MyApp.Caller.two()\n{:first, 1} = MyApp.Other.run()\n")
		})
	}
}

func TestReferenceNamesDirectInjectedAndMixedArities(t *testing.T) {
	s, cleanup := setupTestServer(t)
	defer cleanup()

	const src = `defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      def work(x), do: {:injected, x}
    end
  end
end
defmodule MyApp.OnlyInjected do
  use SharedLib.Base
  def local(x), do: work(x)
end
defmodule MyApp.MixedArity do
  use SharedLib.Base
  def work(x, y), do: {x, y}
  def local(x), do: {work(x), work(x, 1)}
end
defmodule MyApp.Caller do
  def call_all(x), do: {MyApp.OnlyInjected.work(x), MyApp.MixedArity.work(x), MyApp.MixedArity.work(x, 2)}
end
`
	indexFile(t, s.store, s.projectRoot, "lib/mixed.ex", src)

	onlyLocs, err := s.ReferenceNames("MyApp.OnlyInjected", "work", NameReferenceOptions{
		Kind:               NameKindCallable,
		IncludeDeclaration: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var onlyLines []int
	for _, loc := range onlyLocs {
		onlyLines = append(onlyLines, loc.Line)
	}
	slices.Sort(onlyLines)
	if !slices.Contains(onlyLines, 4) || !slices.Contains(onlyLines, 10) || !slices.Contains(onlyLines, 15) || !slices.Contains(onlyLines, 18) {
		t.Errorf("ReferenceNames(MyApp.OnlyInjected, work) lines = %v, want 4, 10, 15, 18 included", onlyLines)
	}

	mixedArity1, err := s.ReferenceNames("MyApp.MixedArity", "work", NameReferenceOptions{
		Kind:               NameKindCallable,
		IncludeDeclaration: true,
		Arity:              1,
		HasArity:           true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var arity1Lines []int
	for _, loc := range mixedArity1 {
		arity1Lines = append(arity1Lines, loc.Line)
	}
	slices.Sort(arity1Lines)
	if !slices.Contains(arity1Lines, 4) || !slices.Contains(arity1Lines, 15) || !slices.Contains(arity1Lines, 18) || slices.Contains(arity1Lines, 14) {
		t.Errorf("ReferenceNames(MyApp.MixedArity, work/1) lines = %v, want 4, 15, 18 (not 14)", arity1Lines)
	}

	mixedAll, err := s.ReferenceNames("MyApp.MixedArity", "work", NameReferenceOptions{
		Kind:               NameKindCallable,
		IncludeDeclaration: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var allLines []int
	for _, loc := range mixedAll {
		allLines = append(allLines, loc.Line)
	}
	slices.Sort(allLines)
	for _, wantLine := range []int{4, 14, 15, 18} {
		if !slices.Contains(allLines, wantLine) {
			t.Errorf("ReferenceNames(MyApp.MixedArity, work all arities) lines = %v, missing %d", allLines, wantLine)
		}
	}
}
