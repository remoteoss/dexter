package lsp

import (
	"context"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
)

func TestCallHierarchyGuardArities(t *testing.T) {
	const src = `defmodule SharedLib.Guards do
  defguard valid(x, y) when x == y
end

defmodule MyApp.Worker do
  import SharedLib.Guards, only: [valid: 2]
  defguardp valid(x) when is_integer(x)
  def both(x)
      when valid(x)
      when valid(x, :ok), do: x
  def local(x) when valid(x), do: x
  def other(x) when valid(x, :ok), do: x
  def unparen(x) when valid x do
    x
  end
  def nested(x) do
    case x do
      y when valid(y) -> y
    end
  end
  def local_text(x), do: "#{valid(x)}"
  def imported_text(x), do: "#{valid(x, :ok)}"
end
`
	s, cleanup := setupTestServer(t)
	defer cleanup()
	indexFile(t, s.store, s.projectRoot, "lib/worker.ex", src)
	const local, imported = "MyApp.Worker", "SharedLib.Guards"
	want := map[string]map[string][]int{
		"both": {local: {9}, imported: {10}}, "local": {local: {11}}, "other": {imported: {12}},
		"unparen": {local: {13}}, "nested": {local: {18}},
		"local_text": {local: {21}}, "imported_text": {imported: {22}},
	}
	for fn, targets := range want {
		out, err := s.CalleesOf(local, fn)
		if err != nil {
			t.Fatal(err)
		}
		if fn == "both" && len(out) == 2 && out[0].Module != local {
			t.Errorf("stacked guards out of source order: %+v", out)
		}
		got := map[string][]int{}
		for _, c := range out {
			if c.Function != "valid" {
				t.Errorf("unexpected callee %+v", c)
			}
			got[c.Module] = c.Calls
		}
		if !maps.EqualFunc(got, targets, slices.Equal[[]int]) {
			t.Errorf("%s outgoing %v, want %v", fn, got, targets)
		}
	}
	for _, mod := range []string{local, imported} {
		in, err := s.IncomingCalls(context.Background(), &protocol.CallHierarchyIncomingCallsParams{Item: protocol.CallHierarchyItem{Data: map[string]string{"module": mod, "function": "valid"}}})
		if err != nil {
			t.Fatal(err)
		}
		got, expected := map[string][]int{}, map[string][]int{}
		for _, call := range in {
			for _, r := range call.FromRanges {
				got[call.From.Name] = append(got[call.From.Name], int(r.Start.Line)+1)
			}
		}
		for fn, targets := range want {
			if lines := targets[mod]; lines != nil {
				expected[local+"."+fn+"/1"] = lines
			}
		}
		if !maps.EqualFunc(got, expected, slices.Equal[[]int]) {
			t.Errorf("%s incoming %v, want %v", mod, got, expected)
		}
	}
	renamedLocal := checkNavigation(t, src, "valid", []int{7, 9, 11, 13, 18, 21})
	renamedImport := checkNavigation(t, src, "valid", []int{2, 6, 10, 12, 22})
	t.Run("Elixir", func(t *testing.T) {
		const assertions = `
1 = MyApp.Worker.both(1)
:ok = MyApp.Worker.both(:ok)
2 = MyApp.Worker.unparen(2)
3 = MyApp.Worker.nested(3)
"true" = MyApp.Worker.local_text(1)
"true" = MyApp.Worker.imported_text(:ok)
`
		for _, code := range []string{src, renamedLocal, renamedImport} {
			checkElixir(t, code+assertions)
		}
	})
}

func TestCallHierarchyClauseSelection(t *testing.T) {
	const src = `defmodule MyApp.Worker do
  defguardp valid(x) when is_integer(x)
  defp format(x), do: x
  def first(x), do: valid(x); def second(x), do: format(x)
  def run(x) when valid(x), do: x
  def run(x, y), do: format(x + y)
  def left(x), do: valid(x); def right(x), do: valid(x)
end
`
	s, cleanup := setupTestServer(t)
	defer cleanup()
	indexFile(t, s.store, s.projectRoot, "lib/worker.ex", src)
	const mod = "MyApp.Worker"
	item := func(name, arity string) protocol.CallHierarchyItem {
		return protocol.CallHierarchyItem{Data: map[string]string{"module": mod, "function": name, "arity": arity}}
	}
	ctx := context.Background()
	for _, tc := range []struct {
		name, arity, target string
		line                int
	}{
		{"first", "1", "valid", 4}, {"second", "1", "format", 4},
		{"run", "1", "valid", 5}, {"run", "2", "format", 6},
		{"left", "1", "valid", 7}, {"right", "1", "valid", 7},
	} {
		out, err := s.OutgoingCalls(ctx, &protocol.CallHierarchyOutgoingCallsParams{Item: item(tc.name, tc.arity)})
		if err != nil || len(out) != 1 || out[0].To.Name != mod+"."+tc.target || len(out[0].FromRanges) != 1 || int(out[0].FromRanges[0].Start.Line)+1 != tc.line {
			t.Errorf("%s/%s outgoing = %+v, %v", tc.name, tc.arity, out, err)
		}
		in, err := s.IncomingCalls(ctx, &protocol.CallHierarchyIncomingCallsParams{Item: item(tc.target, "1")})
		got := map[string]int{}
		for _, c := range in {
			for _, r := range c.FromRanges {
				got[c.From.Name] = int(r.Start.Line) + 1
			}
		}
		if err != nil || got[mod+"."+tc.name+"/"+tc.arity] != tc.line {
			t.Errorf("%s incoming = %v, %v", tc.target, got, err)
		}
	}
}

// Compare resolved call sites independently in each direction. Comparing
// the two directions alone would miss an omission in the shared scanner.
func TestCallHierarchyMatchesElixir(t *testing.T) {
	const prefix = `defmodule SharedLib.Tools do
  defguard valid(x, y) when x == y
  def format(x), do: {:external, x}
  def decorate(x), do: {:ok, x}
end

defmodule MyApp.Worker do
  import SharedLib.Tools, only: [valid: 2, decorate: 1]
  alias SharedLib.Tools
  defguardp valid(x) when is_integer(x)
  defguard positive(x) when valid(x) and x > 0
  defp format(x), do: {:local, x}
  defp format(x, tag), do: {tag, x}

  def branch(x) do
    case x do
      :skip ->
        import SharedLib.Tools, only: []
        :skipped
      n when valid(n, :ok) ->
        decorate(n)
    end
  end
  def guarded(x)
      when positive(x)
      when valid(x, :ok), do: format(x)
  def mapped(xs), do: Enum.map(xs, &format/1)
  def wrapped(), do: &(
    format/1
  )
  def pipe(x), do: x |> ((format))
  def continued(x), do: x |>
    decorate
  def across(), do: &(
    decorate/1
  )
  def alt(x), do: "#{format(x, :alt)}"
  def both(x), do: {format(x), format(x, :b)}
  def one(x), do: format(x); def two(x), do: Tools.format(x)
  def bare(x), do: decorate(x); def remote(x), do: Tools.decorate(x)
  def str(x), do: "#{format(x)}"; def num(x), do: valid(x)
  def span(x), do: "#{Tools.format(x)}"; def also(x), do: positive(x)
  def multi(0), do: format(0); def multi(x), do: positive(x)
  def piece(x) do
    case x do
      n when valid(n) -> format(n)
      _ -> Tools.format(x)
    end
  end
  def default(x \\ format(2)), do: format(x)
  def guard_pair(x) when valid(x) or valid(x, :ok), do: x
  def no_call(format), do: {format, format - 1, "#{format}"}
  def public(x), do: x
  def self_call(x), do: __MODULE__.public(x); def other(x), do: valid(x)
  def single(x), do: x |> format(); def double(x), do: x |> format(:tag)
  def grouped(x) do
    with {:ok, v} <- format(x),
         true <- valid(v),
         do: Tools.format(v)
  end
  def nested(x), do: fn y when valid(y) -> format(x, y) end
  def body(x), do: (case x do n when positive(n) -> format(n) end)
  def combine(tag, fun, value, opts), do: {tag, fun, value, opts}
  def with_block(format) do
    combine :ok, fn -> :foo end, format do
      :done
    end
  end
  defmacro wrap(do: body), do: body
  def invoke(x) do
    wrap do
      format(x)
    end
  end
`
	// Cross syntax with placement. A change that fixes the expression
	// in a block must work in a default and an interpolation too.
	var fixture strings.Builder
	fixture.WriteString(prefix)
	for i, expr := range []string{
		"format(1)", "format(1, :b)", "1 |> format", "1 |> format(:b)",
		"&(format/1)", "&format/2", "Tools.format(1)", "&Tools.format/1",
		"__MODULE__.public(1)", "valid(1)", "valid(1, 2)", "format -1",
		"1 |> (valid(:ok))", "1 |> ((Tools.format))", "&(Tools.format/1)", "valid 1, 2",
		"1 |> decorate", "1 |> ((decorate))", "decorate -1", "&(decorate/1)", "&decorate/1",
		"&decorate/\n    1",
	} {
		fmt.Fprintf(&fixture, "  def block%d() do\n    %s\n  end\n", i, expr)
		fmt.Fprintf(&fixture, "  def default%d(x \\\\ (%s)), do: x\n", i, expr)
		fmt.Fprintf(&fixture, "  def string%d(), do: \"#{%s}\"\n", i, expr)
		fmt.Fprintf(&fixture, "  def inline%d(), do: %s\n", i, expr)
	}
	fixture.WriteString("end\n")
	checkHierarchyAgainstElixir(t, fixture.String(), "", []string{"MyApp.Worker.no_call/1"},
		"MyApp.Worker.valid/1", "SharedLib.Tools.valid/2", "MyApp.Worker.wrapped/0")
}

// A fixture can put its providers in a separate index file so a same-file
// fallback cannot hide a missing import. Elixir sees a single compilation.
const hierarchyWorkerFile = "# --- lib/worker.ex ---\n"

// Ask the compiler independently of Dexter. Include unused names to detect
// spurious incoming calls even when the trace has no edge to that target.
func checkHierarchyAgainstElixir(t *testing.T, src, checks string, unused []string, required ...string) {
	t.Helper()
	elixir, err := exec.LookPath("elixir")
	if err != nil || testing.Short() {
		t.Skip("requires Elixir compiler tracing")
	}
	cmd := exec.Command(elixir, "testdata/call_hierarchy_trace.exs")
	// Top-level runtime checks have no enclosing function. Compile them
	// with the fixture but only index the declarations being compared.
	cmd.Stdin = strings.NewReader(src + checks)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	trace, err := cmd.Output()
	if err != nil {
		t.Fatalf("compiler trace: %v: %s", err, stderr.String())
	}
	type edge struct {
		from, to string
		line     int
	}
	want := map[edge]bool{}
	names := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(trace)), "\n") {
		var e edge
		if _, err := fmt.Sscan(line, &e.from, &e.to, &e.line); err != nil {
			t.Fatalf("malformed compiler event %q: %v", line, err)
		}
		want[e] = true
		names[e.from], names[e.to] = true, true
	}
	for _, name := range required {
		if !names[name] {
			t.Fatalf("compiler trace omitted %s", name)
		}
	}
	for _, name := range unused {
		names[name] = true
	}
	s, cleanup := setupTestServer(t)
	defer cleanup()
	if providers, workers, split := strings.Cut(src, hierarchyWorkerFile); split {
		indexFile(t, s.store, s.projectRoot, "lib/providers.ex", providers)
		// Preserve the compiler's line numbers for the worker calls.
		src = strings.Repeat("\n", strings.Count(providers, "\n")+1) + workers
	}
	indexFile(t, s.store, s.projectRoot, "lib/worker.ex", src)
	ctx := context.Background()
	outgoing, incoming := map[edge]bool{}, map[edge]bool{}
	for name := range names {
		qualified, arity, _ := strings.Cut(name, "/")
		dot := strings.LastIndexByte(qualified, '.')
		item := protocol.CallHierarchyItem{Data: map[string]string{"module": qualified[:dot], "function": qualified[dot+1:], "arity": arity}}
		out, err := s.OutgoingCalls(ctx, &protocol.CallHierarchyOutgoingCallsParams{Item: item})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range out {
			_, _, n, known := extractCallHierarchyArity(c.To.Data)
			if !known {
				n = -1
			}
			for _, r := range c.FromRanges {
				outgoing[edge{name, fmt.Sprintf("%s/%d", c.To.Name, n), int(r.Start.Line) + 1}] = true
			}
		}
		in, err := s.IncomingCalls(ctx, &protocol.CallHierarchyIncomingCallsParams{Item: item})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range in {
			for _, r := range c.FromRanges {
				incoming[edge{c.From.Name, name, int(r.Start.Line) + 1}] = true
			}
		}
	}
	for direction, got := range map[string]map[edge]bool{"outgoing": outgoing, "incoming": incoming} {
		for e := range want {
			if !got[e] {
				t.Errorf("%s missing %+v", direction, e)
			}
		}
		for e := range got {
			if !want[e] {
				t.Errorf("%s unexpected %+v", direction, e)
			}
		}
	}
	t.Logf("checked %d distinct call sites", len(want))
}

// A macro-generated helper can be available only in the consumer BEAM.
// Source still supplies the caller and its exact call lines.
func TestCallHierarchyGeneratedLocal(t *testing.T) {
	s, cleanup := setupTestServer(t)
	defer cleanup()
	const module = "MyApp.Worker"
	indexFile(t, s.store, s.projectRoot, "lib/worker.ex", `defmodule MyApp.Worker do
  for field <- [:label] do
    def unquote(:"read_#{field}")(item), do: Map.fetch(item, unquote(field))
  end
  def run(x) do
    read_label(x)
  end
end
`)
	writeBeamAt(t, filepath.Join(s.projectRoot, "_build", "dev", "lib", "my_app", "ebin"), module, time.Now(), beamExport{"read_label", 1})
	locs, err := s.LookupName(module, "read_label", NameLookupOptions{Kind: NameKindCallable})
	if err != nil || len(locs) == 0 {
		t.Fatalf("generated definition: %v %v", locs, err)
	}
	out, err := s.CalleesOf(module, "run")
	if err != nil || len(out) != 1 || out[0].Module != module || out[0].Function != "read_label" || !slices.Equal(out[0].Calls, []int{6}) {
		t.Errorf("outgoing: %+v %v", out, err)
	}
	in, err := s.IncomingCalls(context.Background(), &protocol.CallHierarchyIncomingCallsParams{Item: protocol.CallHierarchyItem{Data: map[string]string{"module": module, "function": "read_label", "arity": "1"}}})
	if err != nil || len(in) != 1 || in[0].From.Name != module+".run/1" || len(in[0].FromRanges) != 1 || in[0].FromRanges[0].Start.Line != 5 {
		t.Errorf("incoming: %+v %v", in, err)
	}
}

func TestCallHierarchySplitImports(t *testing.T) {
	const src = `defmodule SharedLib.One do
  defguard valid(x) when is_integer(x)
end
defmodule SharedLib.Two do
  defguard valid(x, y) when x == y
end
defmodule MyApp.Worker do
  import SharedLib.One, only: [valid: 1]
  import SharedLib.Two, only: [valid: 2]
  def one(x)
      when valid(x), do: x
  def two(x)
      when valid(x, :ok), do: x
  def first(x), do: "#{valid(x)}"
  def second(x), do: "#{valid(x, :ok)}"
end
`
	t.Run("only", func(t *testing.T) { checkSplitImports(t, src, true) })
	t.Run("all", func(t *testing.T) {
		checkSplitImports(t, strings.NewReplacer(", only: [valid: 1]", "", ", only: [valid: 2]", "").Replace(src), false)
	})
}

func checkSplitImports(t *testing.T, src string, only bool) {
	s, cleanup := setupTestServer(t)
	defer cleanup()
	indexFile(t, s.store, s.projectRoot, "lib/worker.ex", src)
	for _, tc := range []struct {
		mod   string
		calls []string
		sites []int
	}{
		{"SharedLib.One", []string{"one", "first"}, []int{2, 8, 11, 14}},
		{"SharedLib.Two", []string{"two", "second"}, []int{5, 9, 13, 15}},
	} {
		t.Run(tc.mod, func(t *testing.T) {
			for i, fn := range tc.calls {
				out, err := s.CalleesOf("MyApp.Worker", fn)
				if err != nil || len(out) != 1 || out[0].Module != tc.mod || !slices.Equal(out[0].Calls, []int{tc.sites[i+2]}) {
					t.Errorf("%s outgoing: %+v %v", fn, out, err)
				}
			}
			in, err := s.IncomingCalls(context.Background(), &protocol.CallHierarchyIncomingCallsParams{Item: protocol.CallHierarchyItem{Data: map[string]string{"module": tc.mod, "function": "valid"}}})
			got := map[string]int{}
			for _, c := range in {
				for _, r := range c.FromRanges {
					got[c.From.Name] = int(r.Start.Line) + 1
				}
			}
			if err != nil || len(got) != 2 || got["MyApp.Worker."+tc.calls[0]+"/1"] != tc.sites[2] || got["MyApp.Worker."+tc.calls[1]+"/1"] != tc.sites[3] {
				t.Errorf("incoming %v %v", got, err)
			}
			sites := tc.sites
			if !only {
				sites = []int{sites[0], sites[2], sites[3]}
			}
			renamed := checkNavigation(t, src, "valid", sites)
			t.Run("Elixir", func(t *testing.T) {
				const assertions = `
1 = MyApp.Worker.one(1)
:ok = MyApp.Worker.two(:ok)
"true" = MyApp.Worker.first(1)
"true" = MyApp.Worker.second(:ok)
`
				checkElixir(t, src+assertions)
				checkElixir(t, renamed+assertions)
			})
		})
	}
}

func TestCallHierarchyImportedPipes(t *testing.T) {
	const src = `defmodule SharedLib.Tools do
  def decorate(x), do: {:ok, x}
end
defmodule MyApp.Other do
  def decorate(x), do: {:other, x}
end
defmodule MyApp.Worker do
  import SharedLib.Tools, only: [decorate: 1]
  def pipe(x), do: x |> ((decorate))
  def next(x), do: x |>
    decorate
  def signed() do
    decorate -1
  end
  def callback(), do: &(
    decorate/1
  )
  def other(x), do: MyApp.Other.decorate(x)
end
`
	renamed := checkNavigation(t, src, "decorate", []int{2, 8, 9, 11, 13, 16})
	t.Run("Elixir", func(t *testing.T) {
		const assertions = `
{:ok, 1} = MyApp.Worker.pipe(1)
{:ok, 2} = MyApp.Worker.next(2)
{:ok, -1} = MyApp.Worker.signed()
{:ok, 3} = MyApp.Worker.callback().(3)
{:other, 4} = MyApp.Worker.other(4)
`
		checkElixir(t, src+assertions)
		checkElixir(t, renamed+assertions)
	})
}

func TestCallHierarchyImportScopes(t *testing.T) {
	const src = `defmodule SharedLib.Numbers do
  defguard allowed(x) when is_integer(x)
end
defmodule SharedLib.Atoms do
  defguard allowed(x) when is_atom(x)
end
defmodule MyApp.First do
  import SharedLib.Numbers, only: [allowed: 1]
  def run(x)
      when allowed(x), do: x
end
defmodule MyApp.Second do
  import SharedLib.Atoms, only: [allowed: 1]
  def run(x)
      when allowed(x), do: x
end
`
	s, cleanup := setupTestServer(t)
	defer cleanup()
	indexFile(t, s.store, s.projectRoot, "lib/worker.ex", src)
	for _, tc := range []struct {
		consumer, provider string
		sites              []int
	}{
		{"MyApp.First", "SharedLib.Numbers", []int{2, 8, 10}},
		{"MyApp.Second", "SharedLib.Atoms", []int{5, 13, 15}},
	} {
		t.Run(tc.consumer, func(t *testing.T) {
			out, err := s.CalleesOf(tc.consumer, "run")
			if err != nil || len(out) != 1 || out[0].Module != tc.provider || !slices.Equal(out[0].Calls, []int{tc.sites[2]}) {
				t.Errorf("outgoing %+v, %v", out, err)
			}
			renamed := checkNavigation(t, src, "allowed", tc.sites)
			t.Run("Elixir", func(t *testing.T) {
				const checks = `
1 = MyApp.First.run(1)
:ok = MyApp.Second.run(:ok)
`
				checkElixir(t, src+checks)
				checkElixir(t, renamed+checks)
			})
		})
	}
}

func TestCallHierarchyReplacedImport(t *testing.T) {
	const src = `defmodule SharedLib.Numbers do
  defguard allowed(x) when is_integer(x)
end
defmodule SharedLib.Atoms do
  defguard allowed(x) when is_atom(x)
end
defmodule MyApp.Worker do
  import SharedLib.Numbers, only: [allowed: 1]
  def first(x) when allowed(x), do: x

  def both(x) do
    before = allowed(x)
    import SharedLib.Numbers, only: []
    import SharedLib.Atoms, only: [allowed: 1]
    {before, allowed(x)}
  end
  def restored(x) when allowed(x), do: x

  import SharedLib.Numbers, only: []
  import SharedLib.Atoms, only: [allowed: 1]
  def second(x) when allowed(x), do: x
end
`
	const checks = `
1 = MyApp.Worker.first(1)
{true, false} = MyApp.Worker.both(1)
{false, true} = MyApp.Worker.both(:ok)
2 = MyApp.Worker.restored(2)
:ok = MyApp.Worker.second(:ok)
`
	t.Run("original", func(t *testing.T) { checkElixir(t, src+checks) })
	s, cleanup := setupTestServer(t)
	defer cleanup()
	indexFile(t, s.store, s.projectRoot, "lib/worker.ex", src)
	both, err := s.CalleesOf("MyApp.Worker", "both")
	if err != nil || len(both) != 2 || both[0].Module != "SharedLib.Numbers" || !slices.Equal(both[0].Calls, []int{12}) ||
		both[1].Module != "SharedLib.Atoms" || !slices.Equal(both[1].Calls, []int{15}) {
		t.Errorf("both outgoing %+v, %v", both, err)
	}
	for _, tc := range []struct {
		fn, provider string
		line         int
		sites        []int
	}{
		{"first", "SharedLib.Numbers", 9, []int{2, 8, 9, 12, 17}},
		{"second", "SharedLib.Atoms", 21, []int{5, 14, 15, 20, 21}},
	} {
		t.Run(tc.fn, func(t *testing.T) {
			out, err := s.CalleesOf("MyApp.Worker", tc.fn)
			if err != nil || len(out) != 1 || out[0].Module != tc.provider || out[0].Function != "allowed" || !slices.Equal(out[0].Calls, []int{tc.line}) {
				t.Errorf("outgoing %+v, %v", out, err)
			}
			renamed := checkNavigation(t, src, "allowed", tc.sites)
			t.Run("Elixir", func(t *testing.T) { checkElixir(t, renamed+checks) })
		})
	}
}
