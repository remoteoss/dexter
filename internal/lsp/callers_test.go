package lsp

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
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

func checkIncomingCallSites(t *testing.T, s *Server, item protocol.CallHierarchyItem, want ...string) {
	t.Helper()
	in, err := s.IncomingCalls(context.Background(), &protocol.CallHierarchyIncomingCallsParams{Item: item})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range in {
		for _, r := range c.FromRanges {
			got = append(got, c.From.Name+"@"+filepath.Base(c.From.URI.Filename())+":"+strconv.Itoa(int(r.Start.Line)+1))
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("incoming to %v = %v, want %v", item.Data, got, want)
	}
}

func TestCallHierarchySharedQuotedAndDirect(t *testing.T) {
	base := bbFile{"lib/base.ex", `defmodule SharedLib.Base do
  def tag(x), do: {:export, x}
  defmacro __using__(_) do
    quote do
      def tag(x, mode \\ :ok), do: {mode, x}
    end
  end
end
`}
	worker := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
  use SharedLib.Base
  def tag(x, y, z), do: {x, y, z}
  def local(), do: tag(1); def exported(), do: SharedLib.Base.tag(2)
end
`}
	caller := bbFile{"lib/caller.ex", `defmodule MyApp.Caller do
  alias MyApp.Worker
  def one(), do: Worker.tag(1); def two(), do: Worker.tag(2, :custom); def direct(), do: Worker.tag(1, 2, 3); def exported(), do: SharedLib.Base.tag(4)
end
`}
	s, cleanup := bbServer(t, base, worker, caller)
	defer cleanup()
	for _, tc := range []struct {
		fn, file, quoted string
		line, arity      int
	}{
		{"one", "base.ex", "SharedLib.Base", 5, 1},
		{"two", "base.ex", "SharedLib.Base", 5, 2},
		{"direct", "worker.ex", "", 3, 3},
	} {
		out, err := s.CalleesOf("MyApp.Caller", tc.fn)
		if err != nil || len(out) != 1 || out[0].Module != "MyApp.Worker" || out[0].Function != "tag" ||
			out[0].Arity != tc.arity || filepath.Base(out[0].FilePath) != tc.file || out[0].Line != tc.line ||
			out[0].quotedBy != tc.quoted || !slices.Equal(out[0].Calls, []int{3}) {
			t.Errorf("%s outgoing = %+v, %v, want Worker.tag/%d at %s:%d", tc.fn, out, err, tc.arity, tc.file, tc.line)
		}
	}
	checkIncomingCallSites(t, s, protocol.CallHierarchyItem{
		URI: protocol.DocumentURI(bbOpen(t, s, base)), Range: lineRange(4),
		Data: map[string]string{"module": "SharedLib.Base", "function": "tag", "arity": "1", "quoted": "true"},
	}, "MyApp.Caller.one/0@caller.ex:3", "MyApp.Caller.two/0@caller.ex:3", "MyApp.Worker.local/0@worker.ex:4")
	checkIncomingCallSites(t, s, protocol.CallHierarchyItem{
		Data: map[string]string{"module": "SharedLib.Base", "function": "tag", "arity": "1"},
	}, "MyApp.Caller.exported/0@caller.ex:3", "MyApp.Worker.exported/0@worker.ex:4")
}

func TestCallHierarchySharedRenamedDelegate(t *testing.T) {
	f := bbFile{"lib/all.ex", `defmodule SharedLib.Impl do
  def target(x), do: x
  def target(x, opts), do: {x, opts}
end
defmodule SharedLib.Facade do
  defdelegate run(x, opts \\ []), to: SharedLib.Impl, as: :target
  def run(x, y, z), do: {x, y, z}
  defdelegate fetch(x), to: SharedLib.Impl, as: :target; defdelegate take(x), to: SharedLib.Impl, as: :target; def local(), do: fetch(3)
end
defmodule MyApp.Caller do
  import SharedLib.Facade, only: [run: 1]
  alias SharedLib.Facade, as: API
  def first(), do: run(1); def second(), do: API.run(2, []); def third(), do: API.run(1, 2, 3)
  def other(), do: SharedLib.Impl.target(4); def again(), do: API.take(4)
end
`}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	checkIncomingCallSites(t, s, protocol.CallHierarchyItem{
		Data: map[string]string{"module": "SharedLib.Impl", "function": "target", "arity": "2"},
	}, "SharedLib.Facade.run/2@all.ex:6", "MyApp.Caller.first/0@all.ex:13", "MyApp.Caller.second/0@all.ex:13")
	checkIncomingCallSites(t, s, protocol.CallHierarchyItem{
		Data: map[string]string{"module": "SharedLib.Impl", "function": "target", "arity": "1"},
	}, "SharedLib.Facade.fetch/1@all.ex:8", "SharedLib.Facade.take/1@all.ex:8", "SharedLib.Facade.local/0@all.ex:8",
		"MyApp.Caller.other/0@all.ex:14", "MyApp.Caller.again/0@all.ex:14")
	for fn, arity := range map[string]int{"first": 1, "second": 2} {
		out, err := s.CalleesOf("MyApp.Caller", fn)
		if err != nil || len(out) != 1 || out[0].Module != "SharedLib.Facade" || out[0].Function != "run" ||
			out[0].Arity != arity || out[0].Line != 6 || !slices.Equal(out[0].Calls, []int{13}) {
			t.Errorf("%s outgoing = %+v, %v, want Facade.run/%d at line 6", fn, out, err, arity)
		}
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

func TestCallHierarchyLocalGuards(t *testing.T) {
	s, cleanup := setupTestServer(t)
	defer cleanup()
	const src = `defmodule MyApp.Worker do
  defguardp valid(x) when is_integer(x)
  defguard positive(x) when valid(x) and x > 0

  def process(x)
      when valid(x) and x < 0 do
    normalize(x)
  end
  def process(x) when valid(x) and positive(x), do: x

  defp normalize(x), do: -x
end

defmodule SharedLib.Worker do
  defguardp valid(x) when is_atom(x)
  def process(x) when valid(x), do: x
end
`
	checkNavigation(t, src, "valid", []int{2, 3, 6, 9})
	checkNavigation(t, src, "normalize", []int{11, 7})
	indexFile(t, s.store, s.projectRoot, "lib/worker.ex", src)
	doc := pathToURI(filepath.Join(s.projectRoot, "lib/worker.ex"))
	s.docs.Set(string(doc), src)
	l, c := position(t, src, "when valid(x) and x < 0", "valid")
	items, err := s.PrepareCallHierarchy(t.Context(), &protocol.CallHierarchyPrepareParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: doc},
			Position:     protocol.Position{Line: l, Character: c},
		},
	})
	if err != nil || len(items) != 1 || items[0].Name != "MyApp.Worker.valid/1" {
		t.Fatalf("private guard hierarchy = %v, %v", items, err)
	}
	in, err := s.IncomingCalls(context.Background(), &protocol.CallHierarchyIncomingCallsParams{Item: items[0]})
	if err != nil {
		t.Fatal(err)
	}
	callers := map[string][]int{}
	for _, c := range in {
		for _, r := range c.FromRanges {
			callers[c.From.Name] = append(callers[c.From.Name], int(r.Start.Line)+1)
		}
	}
	expected := map[string][]int{"MyApp.Worker.positive/1": {3}, "MyApp.Worker.process/1": {6, 9}}
	if !maps.EqualFunc(callers, expected, slices.Equal[[]int]) {
		t.Errorf("valid incoming = %v, want %v", callers, expected)
	}
	for name, want := range map[string]map[string][]int{
		"process":  {"valid": {6, 9}, "normalize": {7}, "positive": {9}},
		"positive": {"valid": {3}},
	} {
		out, err := s.OutgoingCalls(context.Background(), &protocol.CallHierarchyOutgoingCallsParams{
			Item: protocol.CallHierarchyItem{Data: map[string]string{"module": "MyApp.Worker", "function": name}},
		})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][]int{}
		for _, call := range out {
			fn := strings.TrimPrefix(call.To.Name, "MyApp.Worker.")
			for _, r := range call.FromRanges {
				got[fn] = append(got[fn], int(r.Start.Line)+1)
			}
		}
		if !maps.EqualFunc(got, want, slices.Equal[[]int]) {
			t.Errorf("%s outgoing = %v, want %v", name, got, want)
		}
	}
}

func TestCallHierarchyLocalSites(t *testing.T) {
	const src = `defmodule SharedLib.Worker do
  def format(x), do: x
end

defmodule MyApp.Worker do
  defp format(x), do: x
  def defaulted(x \\ format(1)), do: x
  def interpolated(x), do: "#{format(x)}"
  def inline(x), do: format x
  def assigned(x) do
    y = format x
    y
  end
  def captured(), do: &format/1
  def piped(x), do: x |> format
  def block(x) do
    format x
  end
  def mixed(x) do
    text = "#{format(x)}"
    {text, format(x)}
  end
  def unrelated(format), do: {format, SharedLib.Worker.format(format)}
  def in_pipe(x), do: "#{x |> format}"
  def in_call(x), do: "#{format x}"
  def in_capture(), do: "#{inspect(&format/1)}"
  def wrapped_capture(), do: &(format/1)
  def wrapped_pipe(x), do: x |> (format)
  def wrapped_call(x), do: x |> (format())
  def mapped(xs), do: Enum.map(xs, &format(&1))
  def matched(x) do
    with {:ok, value} <- format(x), do: value
  end
  def binary(x), do: <<format(x)::8>>
  def nested(x), do: fn -> format(x) end
  def template(x), do: ~s[value=#{format(x)}]
  def isolated(x), do: """
  #{format(x)}
  """
  def conditional(x) do
    case x do
      {:ok, v} -> format(v)
      _ -> :error
    end
  end
  def negative(), do: format -1
  def positive(), do: format +1
  def deep_pipe(x), do: x |> ((format))
  def deep_capture(), do: &((format/1))
  def multiline_capture(), do: &(
    format/1
  )
end`
	const mod = "MyApp.Worker"
	want := map[string][]int{
		"defaulted/1": {7}, "interpolated/1": {8}, "inline/1": {9},
		"assigned/1": {11}, "captured/0": {14}, "piped/1": {15},
		"block/1": {17}, "mixed/1": {20, 21},
		"in_pipe/1": {24}, "in_call/1": {25}, "in_capture/0": {26},
		"wrapped_capture/0": {27}, "wrapped_pipe/1": {28}, "wrapped_call/1": {29},
		"mapped/1": {30}, "matched/1": {32}, "binary/1": {34}, "nested/1": {35},
		"template/1": {36}, "isolated/1": {38}, "conditional/1": {42},
		"negative/0": {46}, "positive/0": {47}, "deep_pipe/1": {48}, "deep_capture/0": {49}, "multiline_capture/0": {51},
	}
	s, cleanup := setupTestServer(t)
	defer cleanup()
	indexFile(t, s.store, s.projectRoot, "lib/worker.ex", src)
	item := func(fn string) protocol.CallHierarchyItem {
		return protocol.CallHierarchyItem{Data: map[string]string{"module": mod, "function": fn}}
	}
	ctx := context.Background()
	in, err := s.IncomingCalls(ctx, &protocol.CallHierarchyIncomingCallsParams{Item: item("format")})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]int{}
	for _, c := range in {
		name := strings.TrimPrefix(c.From.Name, mod+".")
		for _, r := range c.FromRanges {
			got[name] = append(got[name], int(r.Start.Line)+1)
		}
	}
	if !maps.EqualFunc(got, want, slices.Equal[[]int]) {
		t.Errorf("incoming = %v, want %v", got, want)
	}
	for caller, lines := range want {
		fn, _, _ := strings.Cut(caller, "/")
		out, err := s.OutgoingCalls(ctx, &protocol.CallHierarchyOutgoingCallsParams{Item: item(fn)})
		if err != nil || len(out) != 1 || out[0].To.Name != mod+".format" {
			t.Errorf("%s outgoing = %+v, %v", fn, out, err)
			continue
		}
		var actual []int
		for _, r := range out[0].FromRanges {
			actual = append(actual, int(r.Start.Line)+1)
		}
		if !slices.Equal(actual, lines) {
			t.Errorf("%s outgoing lines = %v, want %v", fn, actual, lines)
		}
	}
	out, err := s.CalleesOf(mod, "unrelated")
	if err != nil || len(out) != 1 || out[0].Module != "SharedLib.Worker" || out[0].Function != "format" {
		t.Errorf("unrelated outgoing = %+v, %v", out, err)
	}
	lines := []int{6}
	for _, sites := range want {
		lines = append(lines, sites...)
	}
	slices.Sort(lines)
	renamed := checkNavigation(t, src, "format", lines)
	t.Run("Elixir", func(t *testing.T) {
		const assertions = `
1 = MyApp.Worker.wrapped_capture().(1)
2 = MyApp.Worker.wrapped_pipe(2)
3 = MyApp.Worker.deep_capture().(3)
3 = MyApp.Worker.multiline_capture().(3)
4 = MyApp.Worker.deep_pipe(4)
-1 = MyApp.Worker.negative()
1 = MyApp.Worker.positive()
"5" = MyApp.Worker.in_pipe(5)
"6" = MyApp.Worker.in_call(6)
{7, 7} = MyApp.Worker.unrelated(7)
`
		checkElixir(t, src+assertions)
		checkElixir(t, renamed+assertions)
	})
}
