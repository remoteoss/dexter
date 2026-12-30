package lsp

import (
	"context"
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
				uri := bbOpen(t, s, f)
				l, c := position(t, f.src, "def run(), do: decorate(1)", "decorate")
				defs := bbLines(definitionAt(t, s, uri, l, c), s.projectRoot)
				out, err := s.CalleesOf("MyApp.Worker", "run")
				if err != nil {
					t.Fatal(err)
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

				if len(defs) != 1 || !bbHas(defs, "lib/two.ex:2") || len(out) != 1 || out[0].Module != "SharedLib.Two" || complete != "SharedLib.Two (def)" || signature != "decorate(expected)" {
					t.Errorf("want only SharedLib.Two.decorate(expected), got definition=%v outgoing=%v completion=%q signature=%q", defs, out, complete, signature)
				}
			})
		}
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
