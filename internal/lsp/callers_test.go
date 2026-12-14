package lsp

import (
	"context"
	"maps"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

func setupCallersProject(t *testing.T) (*Server, string) {
	t.Helper()
	server, cleanup := setupTestServer(t)
	t.Cleanup(cleanup)
	root := server.projectRoot
	indexFile(t, server.store, root, "lib/shared_lib/base_worker.ex", `defmodule SharedLib.BaseWorker do
  defmacro __using__(_opts) do
    quote do
      def new(args, opts \\ []), do: {args, opts}
    end
  end
end
`)
	indexFile(t, server.store, root, "lib/my_app/mailer.ex", `defmodule MyApp.Mailer do
  use SharedLib.BaseWorker
end
`)
	indexFile(t, server.store, root, "lib/my_app/alpha.ex", `defmodule MyApp.Alpha do
  def old_name(x), do: x
  def hello, do: :hi
end
`)
	indexFile(t, server.store, root, "lib/my_app/flow.ex", `defmodule MyApp.Flow do
  import MyApp.Alpha, only: [old_name: 1]
  alias MyApp.Mailer

  def run(x) do
    a = old_name(x)
    b = Mailer.new(%{a: a})
    c = helper(b)
    MyApp.Alpha.hello()
    {c, Enum.map([1], & &1)}
  end

  defp helper(x), do: x
end
`)
	indexFile(t, server.store, root, "test/my_app/alpha_test.exs", `defmodule MyApp.AlphaTest do
  use ExUnit.Case
  alias MyApp.Alpha

  def helper, do: :ok

  describe "old_name/1" do
    test "returns its argument" do
      assert Alpha.old_name(1) == 1
    end
  end

  test "other" do
    assert MyApp.Alpha.old_name(2) == 2
  end

  def later, do: Alpha.old_name(3)
end
`)
	return server, root
}

// A call in a test block has no enclosing def. The caller is the test block,
// not the def above it, and the call is not dropped.
func TestIncomingCalls_TestBlocksAreCallers(t *testing.T) {
	server, _ := setupCallersProject(t)
	calls, err := server.IncomingCalls(context.Background(), &protocol.CallHierarchyIncomingCallsParams{
		Item: protocol.CallHierarchyItem{Data: map[string]string{"module": "MyApp.Alpha", "function": "old_name"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range calls {
		lines := make([]string, 0, len(c.FromRanges))
		for _, r := range c.FromRanges {
			lines = append(lines, strconv.Itoa(int(r.Start.Line)+1))
		}
		got = append(got, c.From.Name+"@"+strings.Join(lines, ","))
	}
	sort.Strings(got)
	want := []string{
		`MyApp.AlphaTest test "other"@14`,
		`MyApp.AlphaTest test "returns its argument"@9`,
		`MyApp.AlphaTest.later/0@17`,
		`MyApp.Flow.run/1@6`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("incoming callers:\n got %v\nwant %v", got, want)
	}
}

// Outgoing calls list the injected function, the local private function, and
// the imported bare call, as definition resolves them; the stdlib is left out.
func TestOutgoingCalls_InjectedLocalAndImported(t *testing.T) {
	server, root := setupCallersProject(t)
	calls, err := server.OutgoingCalls(context.Background(), &protocol.CallHierarchyOutgoingCallsParams{
		Item: protocol.CallHierarchyItem{Data: map[string]string{"module": "MyApp.Flow", "function": "run"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range calls {
		rel, _ := filepath.Rel(root, c.To.URI.Filename())
		got[c.To.Name] = rel + ":" + strconv.Itoa(int(c.To.Range.Start.Line)+1)
	}
	want := map[string]string{
		"MyApp.Alpha.old_name": "lib/my_app/alpha.ex:2",
		"MyApp.Mailer.new":     "lib/shared_lib/base_worker.ex:4",
		"MyApp.Flow.helper":    "lib/my_app/flow.ex:13",
		"MyApp.Alpha.hello":    "lib/my_app/alpha.ex:3",
	}
	if len(got) != len(want) {
		t.Errorf("callees = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

func TestCallHierarchy_MultilineFunctionHead(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	indexFile(t, server.store, server.projectRoot, "lib/buffer.ex", `defmodule MyApp.Buffer do
  defstruct [:size, :next_key, :items]

  def slice(%__MODULE__{} = buffer, offset, count)
      when is_integer(offset) and offset >= 0 and is_integer(count) and count >= 1 do
    if offset >= buffer.size do
      []
    else
      first_key = buffer.next_key - buffer.size + offset
      iterator = :gb_trees.iterator_from(first_key, buffer.items)
      collect(iterator, min(count, buffer.size - offset), [])
    end
  end

  defp collect(_iterator, _count, acc), do: acc
end
`)
	ctx := context.Background()
	outgoing, err := server.OutgoingCalls(ctx, &protocol.CallHierarchyOutgoingCallsParams{
		Item: protocol.CallHierarchyItem{Data: map[string]string{"module": "MyApp.Buffer", "function": "slice"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(outgoing) != 1 || outgoing[0].To.Name != "MyApp.Buffer.collect" ||
		len(outgoing[0].FromRanges) != 1 || outgoing[0].FromRanges[0].Start.Line != 10 {
		t.Errorf("outgoing calls = %+v, want collect on line 11", outgoing)
	}
	incoming, err := server.IncomingCalls(ctx, &protocol.CallHierarchyIncomingCallsParams{
		Item: protocol.CallHierarchyItem{Data: map[string]string{"module": "MyApp.Buffer", "function": "collect"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(incoming) != 1 || incoming[0].From.Name != "MyApp.Buffer.slice/3" || incoming[0].From.Range.Start.Line != 3 {
		t.Errorf("incoming calls = %+v, want slice/3 on line 4", incoming)
	}
}

func TestCalleesOf_ConditionalPrivateDefinitions(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	indexFile(t, server.store, server.projectRoot, "lib/dispatch.ex", `defmodule MyApp.Dispatch do
  def dispatch(message, opts) do
    opts = check_options(opts)
    deliver(message, opts)
  end

  defp check_options(opts), do: opts

  if Application.compile_env(:my_app, :remote) do
    @compile {:inline, deliver: 2}
    defp deliver(message, opts), do: GenServer.call(__MODULE__, {message, opts})
  else
    defp deliver(message, opts) do
      {:ok, message, opts}
    end
  end
end
`)
	callees, err := server.CalleesOf("MyApp.Dispatch", "dispatch")
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]int)
	for _, c := range callees {
		if len(c.Calls) != 1 {
			t.Fatalf("callee %s has call lines %v, want one line", c.Function, c.Calls)
		}
		got[c.Module+"."+c.Function] = c.Calls[0]
	}
	want := map[string]int{"MyApp.Dispatch.check_options": 3, "MyApp.Dispatch.deliver": 4}
	if !maps.Equal(got, want) {
		t.Errorf("callees = %v, want %v", got, want)
	}
}

func TestCalleesOf_SplitBodyOpeners(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	indexFile(t, server.store, server.projectRoot, "lib/worker.ex", `defmodule MyApp.Worker do
  def block(value)
  do
    process(value)
  end

  def keyword(value),
    do:
      value
      |> process()

  defp process(value), do: {:ok, value}
end
`)
	for name, wantLine := range map[string]int{"block": 4, "keyword": 10} {
		t.Run(name, func(t *testing.T) {
			callees, err := server.CalleesOf("MyApp.Worker", name)
			if err != nil {
				t.Fatal(err)
			}
			if len(callees) != 1 || callees[0].Function != "process" || len(callees[0].Calls) != 1 || callees[0].Calls[0] != wantLine {
				t.Errorf("callees = %+v, want process on line %d", callees, wantLine)
			}
		})
	}
}

// The call hierarchy starts on a function that `use` injects, as definition
// does, with no compiled module.
func TestPrepareCallHierarchy_InjectedFunction(t *testing.T) {
	server, root := setupCallersProject(t)
	path := filepath.Join(root, "lib/my_app/flow.ex")
	text, _, _ := server.readFileText(path)
	docURI := string(uri.File(path))
	server.docs.Set(docURI, text)
	items, err := server.PrepareCallHierarchy(context.Background(), &protocol.CallHierarchyPrepareParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
			Position:     protocol.Position{Line: 6, Character: 16}, // on "new" in Mailer.new
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Name != "MyApp.Mailer.new/1" || !strings.HasSuffix(items[0].URI.Filename(), "base_worker.ex") {
		t.Fatalf("items = %#v", items)
	}
}

// `Module.` completes what `use` injects into the module from source, before
// any compile, as definition finds it.
func TestCompletion_InjectedFunctionsWithoutBeam(t *testing.T) {
	server, root := setupCallersProject(t)
	path := filepath.Join(root, "lib/my_app/comp.ex")
	text := "defmodule MyApp.Comp do\n  alias MyApp.Mailer\n  def x, do: Mailer.\nend\n"
	indexFile(t, server.store, root, "lib/my_app/comp.ex", text)
	docURI := string(uri.File(path))
	server.docs.Set(docURI, text)
	items := completionAt(t, server, docURI, 2, 20)
	var labels []string
	for _, item := range items {
		labels = append(labels, item.Label+"/"+item.Detail)
	}
	if !hasCompletionItem(items, "new") {
		t.Errorf("Mailer. should complete the injected new: %v", labels)
	}
}

// Workspace symbols: one row for a function with several clauses, and the
// functions that `use` injects for a Module.function query.
func TestWorkspaceSymbols_ClausesAndInjected(t *testing.T) {
	server, root := setupCallersProject(t)
	indexFile(t, server.store, root, "lib/my_app/multi.ex", `defmodule MyApp.Multi do
  def humanize(:a), do: "A"
  def humanize(:b), do: "B"
end
`)
	names := func(query string) []string {
		symbols, err := server.Symbols(context.Background(), &protocol.WorkspaceSymbolParams{Query: query})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, s := range symbols {
			out = append(out, s.Name)
		}
		return out
	}
	if got := names("humanize"); strings.Join(got, " ") != "MyApp.Multi.humanize/1" {
		t.Errorf("humanize: %v", got)
	}
	got := strings.Join(names("MyApp.Mailer.ne"), " ")
	if !strings.Contains(got, "MyApp.Mailer.new/1") || !strings.Contains(got, "MyApp.Mailer.new/2") {
		t.Errorf("MyApp.Mailer.ne: %v", got)
	}
}

// Callees include calls without parentheses that are surely calls (after a
// pipe, and `name arg` at the start of a statement), not keywords or
// variables; and a function that a `use` injects has the callees of its def
// in the quote.
func TestCalleesOf_NoParensAndInjected(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	root := server.projectRoot
	indexFile(t, server.store, root, "lib/flow.ex", `defmodule MyApp.Flow do
  def run(x) do
    helper x
    if x do
      other(x)
    end
    value = x
    value |> third
  end

  def helper(x), do: x
  def other(x), do: x
  def third(x), do: x
end
`)
	indexFile(t, server.store, root, "lib/base.ex", `defmodule MyApp.Base do
  defmacro __using__(_) do
    quote do
      def build(x), do: MyApp.Flow.helper(x)
    end
  end
end
`)
	indexFile(t, server.store, root, "lib/user.ex", "defmodule MyApp.User do\n  use MyApp.Base\nend\n")
	names := func(module, function string) []string {
		callees, err := server.CalleesOf(module, function)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range callees {
			out = append(out, c.Module+"."+c.Function)
		}
		sort.Strings(out)
		return out
	}
	if got := strings.Join(names("MyApp.Flow", "run"), " "); got != "MyApp.Flow.helper MyApp.Flow.other MyApp.Flow.third" {
		t.Errorf("callees of run = %s", got)
	}
	if got := strings.Join(names("MyApp.User", "build"), " "); got != "MyApp.Flow.helper" {
		t.Errorf("callees of the injected build = %s", got)
	}
}

func TestInlineCallerSpanBeforeCapture(t *testing.T) {
	spans := scanCallerSpans([]byte("defmodule MyApp.Worker do\n  def run(), do: :ok\n  &MyApp.Other.work/1\nend"))
	if len(spans.defs) != 1 || spans.defs[0].end != 2 {
		t.Errorf("definition spans = %+v, want run to end on line 2", spans.defs)
	}
}

func TestCompilerInlineCallerBoundaries(t *testing.T) {
	for _, tc := range []struct {
		body string
		end  int
	}{
		{"[x ~>> 1\n  ]", 3}, {"x <<< 1", 2}, {"x >>> 1", 2}, {"x <<~ 1", 2},
		{"String\n    .length(x)", 3}, {"x\n    not in []", 3},
		{"x\n    ~~~1", 2},
	} {
		source := "defmodule MyApp.Worker do\n  def run(x), do: " + tc.body + "\n  def next(), do: :ok\nend"
		spans := scanCallerSpans([]byte(source))
		if len(spans.defs) != 2 || spans.defs[0].end != tc.end {
			t.Errorf("%q spans = %+v, want two functions and first end on %d", tc.body, spans.defs, tc.end)
		}
	}
}

func TestCallHierarchyMultilineRemoteCalls(t *testing.T) {
	s, cleanup := setupTestServer(t)
	defer cleanup()
	indexFile(t, s.store, s.projectRoot, "lib/sample.ex", `defmodule MyApp.Target do
  def format(x), do: x
end
defmodule MyApp.Source do
  def render(x), do: """
  #{MyApp.Target.format(x)}
  """
  def split(x), do: MyApp.Target
    .format(x)
  def after_dot(x), do: MyApp.Target.
    format(x)
  def format(x), do: x
  def guarded(x) when not
      is_nil(x) do
    MyApp.Target.format(x)
  end
end`)
	ctx := context.Background()
	item := func(mod, fn string) protocol.CallHierarchyItem {
		return protocol.CallHierarchyItem{Data: map[string]string{"module": mod, "function": fn}}
	}
	for name, line := range map[string]int{"render": 6, "split": 9, "after_dot": 11, "guarded": 15} {
		out, err := s.OutgoingCalls(ctx, &protocol.CallHierarchyOutgoingCallsParams{Item: item("MyApp.Source", name)})
		if err != nil || len(out) != 1 || out[0].To.Name != "MyApp.Target.format" || int(out[0].FromRanges[0].Start.Line)+1 != line {
			t.Errorf("%s outgoing = %+v, %v", name, out, err)
		}
	}
	in, err := s.IncomingCalls(ctx, &protocol.CallHierarchyIncomingCallsParams{Item: item("MyApp.Target", "format")})
	got := map[string]int{}
	for _, c := range in {
		got[c.From.Name] = int(c.FromRanges[0].Start.Line) + 1
	}
	if err != nil || !maps.Equal(got, map[string]int{
		"MyApp.Source.render/1": 6, "MyApp.Source.split/1": 9,
		"MyApp.Source.after_dot/1": 11, "MyApp.Source.guarded/1": 15,
	}) {
		t.Errorf("incoming = %v, %v", got, err)
	}
}
