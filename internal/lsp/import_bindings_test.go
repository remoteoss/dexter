package lsp

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// Compose bindings that are also tested in isolation. Check both providers
// so that replacing a real call with an unrelated one cannot pass by count.
func TestCallHierarchyImportBindings(t *testing.T) {
	const providers = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
  def tag(x), do: x
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
`
	const worker = "defmodule MyApp.Worker do\n"
	const run = "\n{:two, 2} = MyApp.Worker.run()\n"
	const both = "\n{:one, 1} = MyApp.Worker.first()\n" + run
	const injected = providers + `defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      alias SharedLib.One, as: Tools
    end
  end
end
` + worker + `  use SharedLib.Base
`
	for _, tc := range []struct {
		label, src, checks string
		one, two           navigationSites
		calls              []int
	}{
		{"injected_alias", injected + `  import Tools
  def first(), do: decorate(1)
  import SharedLib.One, except: [decorate: 1]
  import SharedLib.Two
  def run(), do: decorate(2)
end
`, both, navigationSites{lines: []int{2, 18}, except: []int{19}}, navigationSites{lines: []int{6, 21}}, []int{21}},
		{"injected_exclusion", injected + `  import SharedLib.One
  def first(), do: decorate(1)
  import Tools, except: [decorate: 1]
  import SharedLib.Two
  def run(), do: decorate(2)
end
`, both, navigationSites{lines: []int{2, 18}, except: []int{19}}, navigationSites{lines: []int{6, 21}}, []int{21}},
		{"injected_category", injected + `  import SharedLib.One
  def first(), do: decorate(1)
  import Tools, only: :macros
  import SharedLib.Two
  def run(), do: decorate(2)
end
`, both, navigationSites{lines: []int{2, 18}}, navigationSites{lines: []int{6, 21}}, []int{21}},
		{"same_line", strings.Replace(providers, "def decorate(x), do: {:two, x}", "def decorate(x, y), do: {:two, x + y}", 1) + worker + `  import SharedLib.One, only: [decorate: 1]; import SharedLib.Two, only: [decorate: 2]
  def first(), do: decorate(1)
  def run(), do: decorate(1, 1)
end
`, both, navigationSites{lines: []int{2, 9, 10}}, navigationSites{lines: []int{6, 9, 11}, lastOnLine: 9}, []int{11}},
		{"inline_function", providers + worker + `  import SharedLib.Two
  def first(), do: (
    import SharedLib.Two, only: []
    import SharedLib.One
    decorate(1)
  )
  def run(), do: decorate(2)
end
`, both, navigationSites{lines: []int{2, 13}}, navigationSites{lines: []int{6, 15}}, []int{15}},
		{"group", providers + worker + `  import SharedLib.One
  def run() do
    (
      import SharedLib.One, except: [decorate: 1]
      import SharedLib.Two
      decorate(1)
    )
    decorate(2)
  end
end
`, run, navigationSites{lines: []int{2}, except: []int{12}}, navigationSites{lines: []int{6, 14, 16}}, []int{14, 16}},
		{"repeated_filter", providers + worker + `  import SharedLib.One, only: [tag: 1]
  import SharedLib.One, except: [tag: 1]
  import SharedLib.Two
  def run(), do: decorate(2)
end
`, run, navigationSites{lines: []int{2}}, navigationSites{lines: []int{6, 12}}, []int{12}},
		{"alias_after_key", providers + worker + `  alias SharedLib.One, as: Tools
  import Tools, only: [decorate: 1]
  alias SharedLib.Two, as: Tools
  def first(), do: decorate(1)
  def run(), do: Tools.decorate(2)
end
`, both, navigationSites{lines: []int{2, 10, 12}}, navigationSites{lines: []int{6, 13}}, []int{13}},
		{"function_alias", providers + worker + `  alias SharedLib.Two, as: Tools
  def first() do
    alias SharedLib.One, as: Tools
    Tools.decorate(1)
  end
  import Tools
  def run(), do: decorate(2)
end
`, both, navigationSites{lines: []int{2, 12}}, navigationSites{lines: []int{6, 15}}, []int{15}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			s, cleanup := bbServer(t, bbFile{"lib/worker.exs", tc.src})
			defer cleanup()
			out, err := s.CalleesOf("MyApp.Worker", "run")
			if err != nil || len(out) != 1 || out[0].Module != "SharedLib.Two" || out[0].Function != "decorate" || !slices.Equal(out[0].Calls, tc.calls) {
				t.Errorf("outgoing %+v, %v", out, err)
			}
			for mod, sites := range map[string]navigationSites{"SharedLib.One": tc.one, "SharedLib.Two": tc.two} {
				t.Run(mod, func(t *testing.T) {
					refs, err := s.ReferenceNames(mod, "decorate", NameReferenceOptions{Kind: NameKindCallable})
					var lines []int
					for _, ref := range refs {
						lines = append(lines, ref.Line)
					}
					slices.Sort(lines)
					if err != nil || !slices.Equal(lines, sites.lines[1:]) {
						t.Errorf("indexed references %v %v, want %v", lines, err, sites.lines[1:])
					}
					renamed := checkNavigationSites(t, tc.src, "decorate", sites)
					t.Run("Elixir", func(t *testing.T) { checkElixir(t, renamed+tc.checks) })
				})
			}
			t.Run("original", func(t *testing.T) {
				checkHierarchyAgainstElixir(t, tc.src, tc.checks, []string{"SharedLib.One.decorate/1"}, "MyApp.Worker.run/0")
			})
		})
	}
}

func TestCallHierarchySelfImport(t *testing.T) {
	const tools = `defmodule MyApp.Worker.Tools do
  defguard ready(x) when is_integer(x)
  def decorate(x), do: {:one,x}
end
defmodule SharedLib.Other do
  defguard ready(x) when is_atom(x)
  def decorate(x), do: {:two,x}
end
`
	const worker = `defmodule MyApp.Worker do
  import __MODULE__.Tools, only: [ready: 1, decorate: 1]
  def run(x) when ready(x), do: decorate(x)
  def check(x), do: decorate(x)
end
`
	// A sibling in the same file can hide a failed import lookup.
	f := bbFile{"lib/worker.ex", worker}
	s, cleanup := bbServer(t, bbFile{"lib/tools.ex", tools}, f)
	defer cleanup()
	doc := bbOpen(t, s, f)
	out, err := s.CalleesOf("MyApp.Worker", "run")
	if err != nil || len(out) != 2 || out[0].Module != "MyApp.Worker.Tools" || out[0].Function != "ready" || out[1].Module != "MyApp.Worker.Tools" || out[1].Function != "decorate" {
		t.Errorf("outgoing %+v %v", out, err)
	}
	for fn, lines := range map[string][]int{"ready": {2, 10, 11}, "decorate": {3, 10, 11, 12}} {
		l, c := bbPos(t, worker, "def run(x) when ready(x), do: decorate(x)", fn)
		if got := bbLines(definitionAt(t, s, doc, l, c), s.projectRoot); !slices.Equal(got, []string{fmt.Sprintf("lib/tools.ex:%d", lines[0])}) {
			t.Errorf("%s definitions: %v", fn, got)
		}
		renamed := checkNavigation(t, tools+worker, fn, lines)
		t.Run(fn, func(t *testing.T) { checkElixir(t, renamed+"\n{:one, 1} = MyApp.Worker.run(1)\n") })
	}
	t.Run("original", func(t *testing.T) {
		checkHierarchyAgainstElixir(t, tools+worker, "\n{:one, 1} = MyApp.Worker.run(1)\n", nil, "MyApp.Worker.Tools.ready/1", "MyApp.Worker.Tools.decorate/1")
	})
}

func repeatedImportCalls(t testing.TB, n int, local bool) func() {
	t.Helper()
	outer, inner := "  import SharedLib.Tools\n", ""
	if local {
		outer, inner = "", "    import SharedLib.Tools\n"
	}
	src := "defmodule MyApp.Worker do\n" + outer + "  def run(x) do\n" + inner + strings.Repeat("    decorate(x)\n", n) + "  end\nend\n"
	s, cleanup := setupTestServer(t)
	t.Cleanup(cleanup)
	indexFile(t, s.store, s.projectRoot, "lib/tools.ex", "defmodule SharedLib.Tools do\n  def decorate(x), do: x\nend\n")
	indexFile(t, s.store, s.projectRoot, "lib/worker.ex", src)
	return func() {
		out, err := s.CalleesOf("MyApp.Worker", "run")
		if err != nil || len(out) != 1 || out[0].Module != "SharedLib.Tools" || len(out[0].Calls) != n {
			t.Fatal(out, err)
		}
	}
}

// Compare equivalent work in the same process. Re-resolving every call
// used to allocate over 50 times as much with the import one line lower.
func TestCallHierarchyImportReuse(t *testing.T) {
	module := testing.AllocsPerRun(3, repeatedImportCalls(t, 250, false))
	local := testing.AllocsPerRun(3, repeatedImportCalls(t, 250, true))
	if local > 2*module {
		t.Errorf("repeated calls allocated %.0f objects with a local import, %.0f at module level", local, module)
	}
}

func BenchmarkCalleesOfImports(b *testing.B) {
	for _, n := range []int{50, 1000} {
		for _, local := range []bool{false, true} {
			b.Run(fmt.Sprintf("local=%t/calls=%d", local, n), func(b *testing.B) {
				run := repeatedImportCalls(b, n, local)
				b.ReportAllocs()
				for b.Loop() {
					run()
				}
			})
		}
	}
}
