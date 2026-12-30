package lsp

import (
	"context"
	"fmt"
	"path/filepath"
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
