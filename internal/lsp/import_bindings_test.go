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
		{"injected_mid_line", injected + `  import Tools
  def first() do
    a = decorate(1); import SharedLib.One, only: []; import SharedLib.Two; _ = decorate(2)
    a
  end
  def run(), do: SharedLib.Two.decorate(2)
end
`, both, navigationSites{lines: []int{2, 19}}, navigationSites{lines: []int{6, 19, 22}, lastOnLines: []int{19}}, []int{22}},
		{"injected_mid_line_exclusion", injected + `  import SharedLib.One
  def first() do
    a = decorate(1); import Tools, only: []; import SharedLib.Two; _ = decorate(2)
    a
  end
  def run(), do: SharedLib.Two.decorate(2)
end
`, both, navigationSites{lines: []int{2, 19}}, navigationSites{lines: []int{6, 19, 22}, lastOnLines: []int{19}}, []int{22}},
		{"nested_branch", providers + worker + `  import SharedLib.Two
  def first() do
    if true, do: (
      import SharedLib.Two, only: []
      import SharedLib.One
      callbacks = [fn -> import SharedLib.One, only: []; import SharedLib.Two; decorate(2) end]
      {callbacks, decorate(1)}
    )
    decorate(2)
    SharedLib.One.decorate(1)
  end
  def run(), do: decorate(2)
end
`, both, navigationSites{lines: []int{2, 15, 18}}, navigationSites{lines: []int{6, 14, 17, 20}}, []int{20}},
		{"alias_before_end", providers + worker + `  alias SharedLib.Two, as: Tools
  def first() do
    alias SharedLib.One, as: Tools
    Tools.decorate(1) end; def run(), do: Tools.decorate(2)
end
`, both, navigationSites{lines: []int{2, 12}}, navigationSites{lines: []int{6, 12}, lastOnLines: []int{12}}, []int{12}},
		{"conditional_on_head", providers + worker + `  import SharedLib.Two
  def first(), do: if(true, do: (
    import SharedLib.Two, only: []
    import SharedLib.One
    decorate(1)
  ))
  def run(), do: decorate(2)
end
`, both, navigationSites{lines: []int{2, 13}}, navigationSites{lines: []int{6, 15}}, []int{15}},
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
`, both, navigationSites{lines: []int{2, 9, 10}}, navigationSites{lines: []int{6, 9, 11}, lastOnLines: []int{9}}, []int{11}},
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

// A single line can hold two different bindings or belong to two callers.
// Check exact edits from both providers, including the calls on either side
// of the import change. The edited source must still compile and run.
func TestCallHierarchyStatementBoundaries(t *testing.T) {
	const src = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule MyApp.Worker do
  import SharedLib.One
  def conditional(x) do
    a = if x, do: (
      import SharedLib.One, only: []
      import SharedLib.Two
      decorate(1)
    )
    {a, decorate(2)}
  end
  def switch() do
    a = decorate(1); import SharedLib.One, only: []; import SharedLib.Two; {a, decorate(2)}
  end
  def continued(),
    do: SharedLib.One.decorate(1); def next(), do: SharedLib.Two.decorate(2)
  def tail() do
    SharedLib.One.decorate(1) end; def after_tail(), do: SharedLib.Two.decorate(2)
  def compare(), do: (
    import SharedLib.One, only: []
    import SharedLib.Two
    decorate(1)
  ) == decorate(1)
  def check(x) do
    if x, do: (
      import SharedLib.One, only: []
      import SharedLib.Two
      decorate(1)
    ) == decorate(1), else: decorate(2)
  end
  def pipe(), do: (
    import SharedLib.One, only: []
    import SharedLib.Two
    decorate(1)
  ) |> decorate()
end
`
	const checks = `
{{:two, 1}, {:one, 2}} = MyApp.Worker.conditional(true)
{{:one, 1}, {:two, 2}} = MyApp.Worker.switch()
{:one, 1} = MyApp.Worker.continued()
{:two, 2} = MyApp.Worker.next()
{:one, 1} = MyApp.Worker.tail()
{:two, 2} = MyApp.Worker.after_tail()
true = MyApp.Worker.compare()
true = MyApp.Worker.check(true)
{:one, 2} = MyApp.Worker.check(false)
{:one, {:two, 1}} = MyApp.Worker.pipe()
`
	for mod, sites := range map[string]navigationSites{
		"SharedLib.One": {lines: []int{2, 15, 18, 21, 23, 34, 40}, lastOnLines: []int{34}},
		"SharedLib.Two": {lines: []int{5, 13, 18, 21, 23, 27, 28, 33, 34, 39}, lastOnLines: []int{18, 21, 23}},
	} {
		t.Run(mod, func(t *testing.T) {
			renamed := checkNavigationSites(t, src, "decorate", sites)
			t.Run("Elixir", func(t *testing.T) { checkElixir(t, renamed+checks) })
		})
	}
	t.Run("original", func(t *testing.T) {
		checkHierarchyAgainstElixir(t, src, checks, nil, "SharedLib.One.decorate/1", "SharedLib.Two.decorate/1")
	})
}

// A pipe target is resolved before its arguments. The grouped left
// operand can change the bindings used by later arguments.
func TestCallHierarchyPipelineBindings(t *testing.T) {
	const src = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
  def pair(x, y), do: {:one, x, y}
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
  def pair(x, y), do: {:two, x, y}
end
defmodule MyApp.Worker do
  import SharedLib.One
  alias SharedLib.One, as: Tools
  def nested(), do: (
    import SharedLib.One, only: []
    import SharedLib.Two
    decorate(1)
  ) |> pair(decorate(2))
    |> pair(decorate(3))
  def compare(), do: (
    import SharedLib.One, only: []
    import SharedLib.Two
    decorate(1)
  ) == 1 |> decorate()
  def qualified(), do: (
    alias SharedLib.Two, as: Tools
    Tools.decorate(1)
  ) |> Tools.pair(Tools.decorate(2))
  def direct(), do: SharedLib.Two.pair(1, 2)
  def join(), do: (
    import SharedLib.One, only: []
    import SharedLib.Two
    "hello"
  ) <> "!" |> decorate()
  def wrapped(), do: (
    import SharedLib.One, only: []
    import SharedLib.Two
    alias SharedLib.Two, as: Tools
    decorate(1)
  ) |> (decorate())
    |> ((decorate))
    |> ((Tools.pair(Tools.decorate(2))))
    |> (&decorate/1).()
    |> (&Tools.pair/2).(Tools.decorate(3))
    |> (&pair(&1, decorate(4))).()
  def receiver(), do: (
    import SharedLib.One, only: []
    import SharedLib.Two
    decorate(1)
  ) |> ((wrap(decorate(2)))).()
    |> (fn x -> decorate(x) end).()
  defp wrap(y), do: fn x -> {x, y} end
  def interpolated(), do: (
    import SharedLib.One, only: []
    import SharedLib.Two
    alias SharedLib.Two, as: Tools
    decorate(1)
  ) |> (fn x ->
    alias SharedLib.Two, as: Local
    {"#{inspect(decorate(x))}",
     "#{inspect(Tools.decorate(x))}",
     Local.decorate(x)}
  end).()
end
`
	const checks = `
{:one, {:one, {:two, 1}, {:two, 2}}, {:two, 3}} = MyApp.Worker.nested()
true = MyApp.Worker.compare()
{:one, {:two, 1}, {:two, 2}} = MyApp.Worker.qualified()
{:two, 1, 2} = MyApp.Worker.direct()
{:one, "hello!"} = MyApp.Worker.join()
first = {:one, {:one, {:two, 1}}}
second = {:one, {:one, first, {:two, 2}}}
{:one, {:one, ^second, {:two, 3}}, {:one, 4}} = MyApp.Worker.wrapped()
{:one, {{:two, 1}, {:one, 2}}} = MyApp.Worker.receiver()
text = inspect({:one, {:two, 1}})
{^text, ^text, {:two, {:two, 1}}} = MyApp.Worker.interpolated()
`
	for _, tc := range []struct {
		name  string
		lines []int
	}{
		{"decorate", []int{2, 32, 38, 39, 41, 43, 48, 49, 58, 59}},
		{"decorate", []int{6, 15, 16, 17, 21, 22, 25, 26, 37, 40, 42, 47, 55, 60}},
		{"pair", []int{3, 16, 17, 26, 40, 42, 43}},
		{"pair", []int{7, 27}},
		{"wrap", []int{50, 48}},
	} {
		t.Run(fmt.Sprintf("%s_%d", tc.name, tc.lines[0]), func(t *testing.T) {
			renamed := checkNavigation(t, src, tc.name, tc.lines)
			t.Run("Elixir", func(t *testing.T) { checkElixir(t, renamed+checks) })
		})
	}
	t.Run("original", func(t *testing.T) {
		checkHierarchyAgainstElixir(t, src, checks, nil, "SharedLib.One.decorate/1", "SharedLib.Two.decorate/1", "SharedLib.One.pair/2", "SharedLib.Two.pair/2")
	})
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
	// Four times as many occurrences of one target should grow the
	// result slices without allocating a new name for every occurrence.
	longer := testing.AllocsPerRun(3, repeatedImportCalls(t, 1000, true))
	if longer > 2*local {
		t.Errorf("repeated calls allocated %.0f objects for 1000 calls, %.0f for 250", longer, local)
	}
}

func TestGroupedCaseClausesRestoreBindings(t *testing.T) {
	const src = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule MyApp.Worker do
  import SharedLib.One
  def run(x), do:
    case(x, do: (
      :a ->
        import SharedLib.One, only: []
        import SharedLib.Two
        decorate(1)
      :b ->
        decorate(2)
    ))
end
`
	const checks = "\n{:two, 1} = MyApp.Worker.run(:a)\n{:one, 2} = MyApp.Worker.run(:b)\n"
	one := checkNavigation(t, src, "decorate", []int{2, 16})
	two := checkNavigation(t, src, "decorate", []int{5, 14})
	t.Run("Elixir", func(t *testing.T) {
		checkElixir(t, src+checks)
		checkElixir(t, one+checks)
		checkElixir(t, two+checks)
	})
	t.Run("hierarchy", func(t *testing.T) {
		checkHierarchyAgainstElixir(t, src, checks, nil, "SharedLib.One.decorate/1", "SharedLib.Two.decorate/1")
	})
}

func TestCallHierarchyDistinctImportReuse(t *testing.T) {
	const n = 50
	var tools, preamble, body strings.Builder
	tools.WriteString("defmodule SharedLib.Tools do\n")
	for i := range n {
		fmt.Fprintf(&tools, "  def decorate_%d(x), do: x\n", i)
		fmt.Fprintf(&preamble, "  alias SharedLib.Mod%d\n", i)
		fmt.Fprintf(&body, "    decorate_%d(x)\n", i)
	}
	tools.WriteString("end\n")
	const base = "defmodule SharedLib.Base do\n  defmacro __using__(_) do\n    quote do\n      import SharedLib.Tools\n    end\n  end\nend\n"

	runFor := func(workerSrc string) float64 {
		s, cleanup := setupTestServer(t)
		defer cleanup()
		indexFile(t, s.store, s.projectRoot, "lib/tools.ex", tools.String())
		indexFile(t, s.store, s.projectRoot, "lib/base.ex", base)
		indexFile(t, s.store, s.projectRoot, "lib/worker.ex", workerSrc)
		return testing.AllocsPerRun(3, func() {
			out, err := s.CalleesOf("MyApp.Worker", "run")
			if err != nil || len(out) != n {
				t.Fatal(len(out), err)
			}
		})
	}

	minimal := runFor("defmodule MyApp.Worker do\n  import SharedLib.Tools\n  def run(x) do\n" + body.String() + "  end\nend\n")
	heavy := runFor("defmodule MyApp.Worker do\n  use SharedLib.Base\n" + preamble.String() + "  def run(x) do\n" + body.String() + "  end\nend\n\ndefmodule MyApp.Later do\n  use SharedLib.Base\nend\n")
	// Reusing visibleImports across the clause keeps preamble aliases, use
	// expansion, and trailing uses O(1) per scope instead of O(calls).
	if heavy > minimal+250 {
		t.Errorf("50 distinct calls in heavy scope allocated %.0f objects vs %.0f in minimal scope", heavy, minimal)
	}
}

func TestParenthesizedDirectivesInGroupedCaseRestoreBindings(t *testing.T) {
	const src = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule MyApp.Worker do
  import(SharedLib.One)
  def run(x), do:
    case(x, do: (
      :a ->
        import(SharedLib.One, only: [])
        import(SharedLib.Two)
        decorate(1)
      :b ->
        decorate(2)
    ))
end
`
	const checks = "\n{:two, 1} = MyApp.Worker.run(:a)\n{:one, 2} = MyApp.Worker.run(:b)\n"
	one := checkNavigation(t, src, "decorate", []int{2, 16})
	two := checkNavigation(t, src, "decorate", []int{5, 14})
	checkElixir(t, src+checks)
	checkElixir(t, one+checks)
	checkElixir(t, two+checks)
	checkHierarchyAgainstElixir(t, src, checks, nil, "SharedLib.One.decorate/1", "SharedLib.Two.decorate/1")
}

func TestUseOptsStopAtStatementAndBracketBoundaries(t *testing.T) {
	const src = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule SharedLib.OptBase do
  defmacro __using__(opts) do
    mod = Keyword.get(opts, :mod, SharedLib.One)
    quote do
      import unquote(mod)
    end
  end
end
defmodule MyApp.Worker do
  def noop(_), do: :ok
  use(SharedLib.OptBase, extra: is_list(mod: SharedLib.Two)); is_list(mod: SharedLib.Two)
  def run(), do: decorate(1)
  def other(), do: SharedLib.Two.decorate(2)
end
`
	const checks = "\n{:one, 1} = MyApp.Worker.run()\n{:two, 2} = MyApp.Worker.other()\n"
	one := checkNavigation(t, src, "decorate", []int{2, 18})
	two := checkNavigation(t, src, "decorate", []int{5, 19})
	checkElixir(t, src+checks)
	checkElixir(t, one+checks)
	checkElixir(t, two+checks)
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
