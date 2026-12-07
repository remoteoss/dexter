package lsp

import (
	"context"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

func unusedNames(fns []UnusedFunction) []string {
	out := make([]string, 0, len(fns))
	for _, f := range fns {
		out = append(out, f.Module+"."+f.Function)
	}
	sort.Strings(out)
	return out
}

func indexUnusedFixture(t *testing.T, server *Server) {
	t.Helper()
	dir := server.projectRoot
	files := map[string]string{
		// Called from lib: in use. Called only from a test: reported. Called by
		// nothing: reported in the other group.
		"lib/accounts.ex": `defmodule MyApp.Accounts do
  def used(x), do: x
  def only_tested(x), do: x
  def never_called, do: :ok

  # A bare call in the module: the index has no ref for it.
  def locally_called(x), do: x
  def entry(x), do: locally_called(x) |> piped()
  def piped(x), do: x
  def captured, do: Enum.map([1], &captured_target/1)
  def captured_target(x), do: x
  def via_module_attr(x), do: __MODULE__.module_target(x)
  def module_target(x), do: x

  # Recursion alone is not a use.
  def recursive(0), do: :done
  def recursive(n), do: recursive(n - 1)

  # foo/1 calls foo/2: the name is used, but foo/1 has no caller.
  def with_default(x), do: with_default(x, [])
  def with_default(x, opts), do: {x, opts}
end
`,
		"lib/web.ex": `defmodule MyApp.Web do
  alias MyApp.Accounts

  def show(x), do: Accounts.used(x) && Accounts.entry(x) && Accounts.captured() && Accounts.via_module_attr(x)
  def handlers, do: [{Accounts.Tuples, :by_atom}]
end
`,
		"lib/tuples.ex": `defmodule MyApp.Accounts.Tuples do
  def by_atom(x), do: x
end
`,
		// A facade: the delegate is called from lib, so the target is in use.
		// The second delegate is called only from a test.
		"lib/facade.ex": `defmodule MyApp.Facade do
  defdelegate create(attrs), to: MyApp.Facade.Create, as: :call
  defdelegate tested_only(attrs), to: MyApp.Facade.Tested, as: :call
end
`,
		"lib/facade/create.ex": `defmodule MyApp.Facade.Create do
  def call(attrs), do: attrs
end
`,
		"lib/facade/tested.ex": `defmodule MyApp.Facade.Tested do
  def call(attrs), do: attrs
end
`,
		"lib/caller.ex": `defmodule MyApp.Caller do
  def run, do: MyApp.Facade.create(%{})
end
`,
		// Callbacks: a behaviour of the project, a use chain whose __using__
		// calls the name, a quote that defines the name (an override), and a
		// use of an unknown module (use unquote(mod)).
		"lib/behaviour.ex": `defmodule MyApp.Handler do
  @callback handle(term()) :: term()
end
`,
		"lib/impl.ex": `defmodule MyApp.Impl do
  @behaviour MyApp.Handler
  def handle(x), do: x
end
`,
		"lib/worker_base.ex": `defmodule MyApp.WorkerBase do
  defmacro __using__(opts) do
    quote do
      use unquote(Keyword.fetch!(opts, :module))
      def perform(job), do: process(job)
      def retry_delay(_attempt), do: 10
      defoverridable retry_delay: 1
    end
  end
end
`,
		// A behaviour of a dependency: the worker gets it through
		// use unquote(mod), which the index cannot follow.
		"deps/some_lib/lib/worker.ex": `defmodule SomeLib.Worker do
  @callback on_failure(term(), term()) :: term()
end
`,
		"lib/worker.ex": `defmodule MyApp.Worker do
  use MyApp.WorkerBase, module: SomeLib.Worker
  def process(job), do: job
  def retry_delay(attempt), do: attempt * 2
  def on_failure(_job, _reason), do: :ok
  def helper_only_tested(x), do: x
end
`,
		// Protocol implementations are called through the protocol.
		"lib/impl_protocol.ex": `defmodule MyApp.Money do
  defstruct [:amount]

  defimpl String.Chars do
    def to_string(m), do: "#{m.amount}"
  end
end
`,
		// A family: three modules with the same unused name and arity are
		// called through a variable.
		"lib/steps/a.ex": "defmodule MyApp.Steps.A do\n  def run_step(x), do: x\nend\n",
		"lib/steps/b.ex": "defmodule MyApp.Steps.B do\n  def run_step(x), do: x\nend\n",
		"lib/steps/c.ex": "defmodule MyApp.Steps.C do\n  def run_step(x), do: x\nend\n",
		"lib/scripts/backfill.ex": `defmodule MyApp.Scripts.Backfill do
  def start, do: :ok
end
`,
		// Test files: a test, and a test helper under test/support.
		"test/accounts_test.exs": `defmodule MyApp.AccountsTest do
  use ExUnit.Case
  test "it" do
    MyApp.Accounts.only_tested(1)
    MyApp.Accounts.with_default(1)
    MyApp.Facade.tested_only(%{})
    MyApp.Worker.helper_only_tested(1)
    MyApp.Support.Factory.build()
  end
end
`,
		"test/support/factory.ex": `defmodule MyApp.Support.Factory do
  def build, do: %{}
end
`,
	}
	for rel, content := range files {
		indexFile(t, server.store, dir, rel, content)
	}
}

func TestUnusedFunctions(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	indexUnusedFixture(t, server)

	report, err := server.UnusedFunctions(UnusedOptions{Context: context.Background()})
	if err != nil {
		t.Fatal(err)
	}

	wantTestOnly := []string{
		"MyApp.Accounts.only_tested",
		"MyApp.Accounts.with_default",
		"MyApp.Facade.Tested.call",
		"MyApp.Worker.helper_only_tested",
	}
	if got := unusedNames(report.TestOnly); !reflect.DeepEqual(got, wantTestOnly) {
		t.Errorf("TestOnly = %v\nwant %v", got, wantTestOnly)
	}
	wantUnreferenced := []string{
		"MyApp.Accounts.never_called",
		"MyApp.Accounts.recursive",
		"MyApp.Caller.run",
		"MyApp.Scripts.Backfill.start",
		"MyApp.Web.handlers",
		"MyApp.Web.show",
	}
	if got := unusedNames(report.Unreferenced); !reflect.DeepEqual(got, wantUnreferenced) {
		t.Errorf("Unreferenced = %v\nwant %v", got, wantUnreferenced)
	}

	for _, f := range report.TestOnly {
		if f.Module+"."+f.Function != "MyApp.Accounts.only_tested" {
			continue
		}
		if want := filepath.Join(server.projectRoot, "test/accounts_test.exs"); !reflect.DeepEqual(f.TestFiles, []string{want}) {
			t.Errorf("only_tested TestFiles = %v, want [%s]", f.TestFiles, want)
		}
		if f.Line != 3 || !reflect.DeepEqual(f.Arities, []int{1}) {
			t.Errorf("only_tested at line %d arities %v, want line 3 arity [1]", f.Line, f.Arities)
		}
	}
}

func TestUnusedFunctions_IgnoreAndPath(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	indexUnusedFixture(t, server)

	report, err := server.UnusedFunctions(UnusedOptions{Ignore: []string{"MyApp.Scripts.*", "*.show"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range unusedNames(report.Unreferenced) {
		if name == "MyApp.Scripts.Backfill.start" || name == "MyApp.Web.show" {
			t.Errorf("%s matched an ignore pattern but is listed", name)
		}
	}
	if report.Ignored != 2 {
		t.Errorf("Ignored = %d, want 2", report.Ignored)
	}

	report, err = server.UnusedFunctions(UnusedOptions{Path: filepath.Join(server.projectRoot, "lib", "facade")})
	if err != nil {
		t.Fatal(err)
	}
	got := append(unusedNames(report.TestOnly), unusedNames(report.Unreferenced)...)
	if want := []string{"MyApp.Facade.Tested.call"}; !reflect.DeepEqual(got, want) {
		t.Errorf("with path lib/facade: %v, want %v", got, want)
	}
}

func TestUnusedFunctions_Canceled(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	indexUnusedFixture(t, server)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := server.UnusedFunctions(UnusedOptions{Context: ctx}); err == nil {
		t.Error("a canceled report returned no error")
	}
}

func TestScanSource(t *testing.T) {
	src := []byte(`defmodule M do
  @spec a(term()) :: term()
  def a(x), do: b(x) |> c() |> Enum.map(&d/1)
  def b(x), do: x.e(1) && Other.f(1) && __MODULE__.g(1)
  def h, do: "#{i()}" <> j
  # k(1) in a comment
  def l(_), do: [:m, :"n o"]
  use unquote(mod)
end
`)
	f := scanSource(src)
	for _, name := range []string{"b", "c", "d", "g", "i"} {
		if len(f.called[name]) == 0 {
			t.Errorf("%s is called, but the scan has no call", name)
		}
	}
	for _, name := range []string{"a", "e", "f", "k", "j", "spec"} {
		if len(f.called[name]) != 0 {
			t.Errorf("%s is not called, but the scan has a call from %v", name, f.called[name])
		}
	}
	if len(f.idents["j"]) == 0 {
		t.Error("j is a bare identifier (a zero-arity call or a variable), but the scan has none")
	}
	if !f.hasAtom("m") || !f.hasAtom("n o") {
		t.Errorf("atoms = %v, want m and \"n o\"", f.atoms)
	}
	if _, ok := f.defined["l"]; !ok {
		t.Error("l is defined, but the scan has no definition")
	}
	if !f.dynamicUse {
		t.Error("use unquote(mod) is a dynamic use, but the scan did not see it")
	}
	if got := f.called["b"]; len(got) != 1 {
		t.Errorf("b is called from a: holders %v", got)
	} else if _, ok := got["a"]; !ok {
		t.Errorf("b is called from a: holders %v", got)
	}
}

func TestClassifyFile(t *testing.T) {
	s := &Server{projectRoot: "/p"}
	cases := map[string]fileClass{
		"/p/lib/a.ex":                     fileProject,
		"/p/apps/x/lib/a.ex":              fileProject,
		"/p/test/a_test.exs":              fileTest,
		"/p/test/support/factory.ex":      fileTest,
		"/p/apps/x/test/support/f.ex":     fileTest,
		"/p/priv/contract/spec_test.exs":  fileTest,
		"/p/deps/jason/lib/jason.ex":      fileOther,
		"/p/apps/x/deps/y/lib/y.ex":       fileOther,
		"/p/_build/dev/lib/a.ex":          fileOther,
		"/elixir/lib/elixir/lib/enum.ex":  fileOther,
		"/p/lib/testing/helpers.ex":       fileProject,
		"/p/lib/my_test_helpers/thing.ex": fileProject,
	}
	for p, want := range cases {
		if got := s.classifyFile(p); got != want {
			t.Errorf("classifyFile(%s) = %d, want %d", p, got, want)
		}
	}
}
