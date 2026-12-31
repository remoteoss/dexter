package parser

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func writeTempFile(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.ex")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFileParser_ReusesTokensWithoutChangingResults(t *testing.T) {
	var p FileParser
	first := writeTempFile(t, `defmodule MyApp.Worker do
  alias SharedLib.Formatter
  def run(x), do: "result: #{Formatter.format(x)}"
end`)
	second := writeTempFile(t, "defmodule MyApp.Other, do: (def run, do: :ok)")
	defs, refs, err := p.ParseFile(first)
	if err != nil {
		t.Fatal(err)
	}
	if cap(p.tokens) == 0 {
		t.Fatal("no token storage retained")
	}
	start := &p.tokens[:cap(p.tokens)][0]
	gotDefs, gotRefs, err := p.ParseFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if cap(p.tokens) == 0 || start != &p.tokens[:cap(p.tokens)][0] {
		t.Fatal("smaller file did not reuse token storage")
	}
	for _, result := range []struct {
		path string
		defs []Definition
		refs []Reference
	}{{first, defs, refs}, {second, gotDefs, gotRefs}} {
		wantDefs, wantRefs, err := ParseFile(result.path)
		if err != nil || !reflect.DeepEqual(result.defs, wantDefs) || !reflect.DeepEqual(result.refs, wantRefs) {
			t.Fatalf("%s: got %v, %v; want %v, %v (err %v)", result.path, result.defs, result.refs, wantDefs, wantRefs, err)
		}
	}
}

func TestFileParser_DoesNotRetainOversizedBuffer(t *testing.T) {
	var p FileParser
	path := writeTempFile(t, strings.Repeat("# comment\n", maxRetainedTokens))
	if _, _, err := p.ParseFile(path); err != nil {
		t.Fatal(err)
	}
	if cap(p.tokens) > maxRetainedTokens {
		t.Fatalf("retained capacity %d, limit %d", cap(p.tokens), maxRetainedTokens)
	}
}

func TestParseFile_SingleModule(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Handlers.Foo do
  def bar(arg) do
    :ok
  end

  defp baz do
    :secret
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if len(defs) != 3 {
		t.Fatalf("expected 3 definitions, got %d", len(defs))
	}

	// Module
	if defs[0].Module != "MyApp.Handlers.Foo" || defs[0].Kind != "module" || defs[0].Line != 1 {
		t.Errorf("unexpected module def: %+v", defs[0])
	}

	// Public function
	if defs[1].Module != "MyApp.Handlers.Foo" || defs[1].Function != "bar" || defs[1].Kind != "def" || defs[1].Line != 2 {
		t.Errorf("unexpected def: %+v", defs[1])
	}

	// Private function
	if defs[2].Module != "MyApp.Handlers.Foo" || defs[2].Function != "baz" || defs[2].Kind != "defp" || defs[2].Line != 6 {
		t.Errorf("unexpected defp: %+v", defs[2])
	}
}

func TestParseFile_MultipleFunctionHeads(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Webhooks do
  def process_event("completed", payload) do
    :ok
  end

  def process_event("declined", payload) do
    :declined
  end

  def process_event(_, _) do
    :unknown
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	funcDefs := 0
	for _, d := range defs {
		if d.Function == "process_event" {
			funcDefs++
			if d.Module != "MyApp.Webhooks" || d.Kind != "def" {
				t.Errorf("unexpected process_event def: %+v", d)
			}
		}
	}
	if funcDefs != 3 {
		t.Errorf("expected 3 process_event heads, got %d", funcDefs)
	}
}

func TestParseFile_NestedModules(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Outer do
  def outer_func do
    :ok
  end

  defmodule MyApp.Outer.Inner do
    def inner_func do
      :ok
    end
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	modules := map[string]bool{}
	for _, d := range defs {
		if d.Kind == "module" {
			modules[d.Module] = true
		}
	}

	if !modules["MyApp.Outer"] {
		t.Error("missing MyApp.Outer module")
	}
	// Elixir nests a nested defmodule even when its name is a full one:
	// `defmodule MyApp.Outer.Inner` inside MyApp.Outer is
	// MyApp.Outer.MyApp.Outer.Inner.
	const inner = "MyApp.Outer.MyApp.Outer.Inner"
	if !modules[inner] {
		t.Errorf("missing %s module; got %v", inner, modules)
	}
	for _, d := range defs {
		if d.Function == "inner_func" && d.Module != inner {
			t.Errorf("inner_func should belong to %s, got %s", inner, d.Module)
		}
	}
}

func TestParseFile_NestedModuleDoNextLine(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Outer do
  defmodule Inner
  do
    def inner_func, do: :ok
  end

  def outer_func, do: :ok
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var innerMod, innerFunc bool
	for _, d := range defs {
		if d.Kind == "module" && d.Module == "MyApp.Outer.Inner" {
			innerMod = true
		}
		if d.Function == "inner_func" {
			innerFunc = true
			if d.Module != "MyApp.Outer.Inner" {
				t.Errorf("inner_func should belong to MyApp.Outer.Inner, got %s", d.Module)
			}
		}
		if d.Function == "outer_func" && d.Module != "MyApp.Outer" {
			t.Errorf("outer_func should belong to MyApp.Outer, got %s", d.Module)
		}
	}
	if !innerMod {
		t.Error("missing inner module definition")
	}
	if !innerFunc {
		t.Error("missing inner_func")
	}
}

func TestParseFile_InlineDoModule(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Outer do
  defmodule Inline, do: (def greet, do: :hi)

  def outer_func, do: :ok
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var inlineMod bool
	for _, d := range defs {
		if d.Kind == "module" && d.Module == "MyApp.Outer.Inline" {
			inlineMod = true
		}
		if d.Function == "outer_func" && d.Module != "MyApp.Outer" {
			t.Errorf("outer_func should belong to MyApp.Outer, got %s", d.Module)
		}
	}
	if !inlineMod {
		t.Error("missing MyApp.Outer.Inline module definition from inline do: form")
	}
}

func TestParseFile_Macros(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Macros do
  defmacro my_macro(arg) do
    quote do: unquote(arg)
  end

  defmacrop private_macro do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	kinds := map[string]string{}
	for _, d := range defs {
		if d.Function != "" {
			kinds[d.Function] = d.Kind
		}
	}

	if kinds["my_macro"] != "defmacro" {
		t.Errorf("expected defmacro for my_macro, got %s", kinds["my_macro"])
	}
	if kinds["private_macro"] != "defmacrop" {
		t.Errorf("expected defmacrop for private_macro, got %s", kinds["private_macro"])
	}
}

// A def inside a quote is code that a macro generates in its caller, not a
// function of the module that holds the quote. That is also true for what
// __using__ injects and for a quote in a helper function: the use chain
// resolves those from the source of the body, so the index must not also list
// them as functions of the macro's own module.
func TestParseFile_DoesNotIndexDefsInsideMacroQuotes(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Dsl do
  defmacro __using__(_opts) do
    quote do
      import MyApp.Dsl
      def injected, do: :injected
    end
  end

  defmacro route(verb, path) do
    quote do
      def handle(unquote(verb), unquote(path)), do: :ok
    end
  end

  defmacro kept(name) do
    quote bind_quoted: [
            name: name
          ],
          location: :keep do
      def bound_def, do: name
    end
  end

  defmacro assigned do
    ast = quote do
      def assigned_def, do: :ok
    end
    ast
  end

  defmacro inline do
    quote do: def inline_def, do: :ok
  end

  defmacro __before_compile__(_env) do
    quote do
      def before_compile_def, do: :ok
    end
  end

  defmacro same_line(name), do: quote do
    def same_line_def, do: unquote(name)
  end

  defmacro next_line(name), do:
    quote do
      def next_line_def, do: unquote(name)
    end

  defmacro one_line do quote do
      def one_line_def, do: :ok
    end
  end

  defmacro compact, do: quote do: def compact_def, do: :ok

  defmacro guarded(x)
           when is_atom(x) do
    quote do
      def guarded_def, do: unquote(x)
    end
  end

  def controller do
    quote do
      def helper_quote_def, do: :ok
    end
  end

  def handle_request(conn), do: conn
  defmacro real_macro(x), do: x
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, d := range defs {
		if d.Function != "" {
			found[d.Function] = true
		}
	}
	for _, name := range []string{"__using__", "route", "kept", "assigned", "inline", "__before_compile__", "same_line", "next_line", "one_line", "compact", "guarded", "controller", "handle_request", "real_macro"} {
		if !found[name] {
			t.Errorf("%s should be indexed; got %v", name, found)
		}
	}
	for _, name := range []string{"injected", "helper_quote_def", "handle", "bound_def", "assigned_def", "inline_def", "before_compile_def", "same_line_def", "next_line_def", "one_line_def", "compact_def", "guarded_def"} {
		if found[name] {
			t.Errorf("%s is generated by a macro's quote and should not be indexed as MyApp.Dsl.%s", name, name)
		}
	}
}

// A defstruct, defexception, defmodule, or defimpl in a quote is expanded in
// the caller too. Indexing it under the macro's module gave that module a
// struct it does not have and a protocol a phantom implementation.
func TestParseFile_DoesNotIndexStructsOrModulesInsideQuotes(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.SchemaDsl do
  defmacro __using__(_opts) do
    quote do
      defstruct [:id]
      defexception [:message]
    end
  end

  defmacro schema(_source, do: block) do
    quote do
      unquote(block)
      defstruct [:id]
    end
  end

  defmacro __deriving__(module, _struct, _opts) do
    quote do
      defimpl MyApp.Proto, for: unquote(module) do
        def encode(_, _), do: "derived"
      end
      defmodule Helper do
        def help, do: :ok
      end
    end
  end

  def real, do: :ok
end

defmodule MyApp.Plain do
  defstruct [:a]
  defmodule Inner do
    defexception [:message]
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	type key struct{ module, function, kind string }
	got := map[key]bool{}
	for _, d := range defs {
		got[key{d.Module, d.Function, d.Kind}] = true
	}
	for _, k := range []key{
		{"MyApp.SchemaDsl", "", "module"},
		{"MyApp.SchemaDsl", "real", "def"},
		{"MyApp.Plain", "__struct__", "defstruct"},
		{"MyApp.Plain.Inner", "__struct__", "defexception"},
	} {
		if !got[k] {
			t.Errorf("missing %+v; got %v", k, got)
		}
	}
	for _, d := range defs {
		if d.Module == "MyApp.SchemaDsl" && (d.Function == "__struct__" || d.Function == "__exception__") {
			t.Errorf("%s is in a quote and must not be indexed as MyApp.SchemaDsl.%s (line %d)", d.Function, d.Function, d.Line)
		}
		if d.Module == "MyApp.Proto" || strings.HasSuffix(d.Module, ".Helper") || d.Function == "encode" || d.Function == "help" {
			t.Errorf("%+v is in a quote and must not be indexed", d)
		}
	}
}

func TestParseFile_DoesNotIndexUnquoteFragmentsAsDefinitions(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Generated do
  for name <- [:foo, :bar] do
    def unquote(name)(), do: :ok
  end

	quote do
		def unquote_splicing(definitions)
		@type unquote(type_name)() :: term()
		@opaque unquote_splicing(types) :: term()
		@callback unquote(callback_name)(term()) :: term()
		@macrocallback unquote_splicing(callbacks) :: Macro.t()
	end

  def source_function, do: :ok
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	functions := map[string]bool{}
	for _, def := range defs {
		functions[def.Function] = true
	}

	if functions["unquote"] {
		t.Error("unquote fragment must not be indexed as a literal function definition")
	}
	if functions["unquote_splicing"] {
		t.Error("unquote_splicing fragment must not be indexed as a literal definition")
	}
	if !functions["source_function"] {
		t.Error("ordinary definitions after unquote fragments must still be indexed")
	}
}

func TestParseFile_FunctionWithQuestionMark(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Guards do
  def valid?(thing) do
    true
  end

  def process!(thing) do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	funcs := map[string]bool{}
	for _, d := range defs {
		if d.Function != "" {
			funcs[d.Function] = true
		}
	}

	if !funcs["valid?"] {
		t.Error("missing valid? function")
	}
	if !funcs["process!"] {
		t.Error("missing process! function")
	}
}

func TestParseFile_HeredocDefmoduleIgnored(t *testing.T) {
	path := writeTempFile(t, `defmodule Tesla do
  @moduledoc """
  Example:

      defmodule MyApi do
        def new(opts) do
          Tesla.client(middleware, adapter)
        end
      end
  """

  def client(middleware, adapter \\ nil), do: build(middleware, adapter)

  defp build(middleware, adapter) do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// Should only have Tesla module, not MyApi
	modules := map[string]bool{}
	for _, d := range defs {
		if d.Kind == "module" {
			modules[d.Module] = true
		}
	}
	if !modules["Tesla"] {
		t.Error("missing Tesla module")
	}
	if modules["MyApi"] {
		t.Error("MyApi from heredoc should not be indexed")
	}

	// client should belong to Tesla
	found := false
	for _, d := range defs {
		if d.Function == "client" {
			found = true
			if d.Module != "Tesla" {
				t.Errorf("client should belong to Tesla, got %s", d.Module)
			}
		}
	}
	if !found {
		t.Error("missing client function")
	}

	// build should belong to Tesla too
	for _, d := range defs {
		if d.Function == "build" && d.Module != "Tesla" {
			t.Errorf("build should belong to Tesla, got %s", d.Module)
		}
	}
}

func TestParseFile_SigillHeredocIgnored(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Docs do
  @doc ~S"""
  Usage:

      defmodule Example do
        def example_func do
          :ok
        end
      end
  """
  def real_func do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	modules := map[string]bool{}
	funcs := map[string]string{}
	for _, d := range defs {
		if d.Kind == "module" {
			modules[d.Module] = true
		}
		if d.Function != "" {
			funcs[d.Function] = d.Module
		}
	}

	if modules["Example"] {
		t.Error("Example from sigil heredoc should not be indexed")
	}
	if funcs["example_func"] != "" {
		t.Error("example_func from sigil heredoc should not be indexed")
	}
	if funcs["real_func"] != "MyApp.Docs" {
		t.Errorf("real_func should belong to MyApp.Docs, got %s", funcs["real_func"])
	}
}

func TestParseFile_ModuleNestingRestoresAfterEnd(t *testing.T) {
	// After an inner module's `end`, functions should belong to the outer module
	path := writeTempFile(t, `defmodule MyApp.Outer do
  defmodule MyApp.Outer.Inner do
    def inner_func do
      :ok
    end
  end

  def outer_func do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	funcs := map[string]string{}
	for _, d := range defs {
		if d.Function != "" {
			funcs[d.Function] = d.Module
		}
	}

	if funcs["inner_func"] != "MyApp.Outer.MyApp.Outer.Inner" {
		t.Errorf("inner_func should belong to MyApp.Outer.MyApp.Outer.Inner (Elixir nests it), got %s", funcs["inner_func"])
	}
	if funcs["outer_func"] != "MyApp.Outer" {
		t.Errorf("outer_func should belong to MyApp.Outer, got %s", funcs["outer_func"])
	}
}

func TestParseFile_SingleLineDefWithDefaultArg(t *testing.T) {
	path := writeTempFile(t, `defmodule Tesla do
  def client(middleware, adapter \\ nil), do: build(middleware, adapter)
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	found := false
	for _, d := range defs {
		if d.Function == "client" {
			found = true
			if d.Module != "Tesla" {
				t.Errorf("client should belong to Tesla, got %s", d.Module)
			}
			if d.Line != 2 {
				t.Errorf("client should be on line 2, got %d", d.Line)
			}
		}
	}
	if !found {
		t.Error("missing client function")
	}
}

func TestParseFile_InlineModuledoc(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Simple do
  @moduledoc "A simple module"

  def hello do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	found := false
	for _, d := range defs {
		if d.Function == "hello" && d.Module == "MyApp.Simple" {
			found = true
		}
	}
	if !found {
		t.Error("missing hello function in MyApp.Simple")
	}
}

func TestParseFile_Defdelegate(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Accounts do
  defdelegate fetch(id), to: MyApp.Repo
  defdelegate create(attrs), to: MyApp.Accounts.Create
  defdelegate update(user, attrs), to: MyApp.Accounts.Update
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	funcs := map[string]bool{}
	for _, d := range defs {
		if d.Kind == "defdelegate" {
			funcs[d.Function] = true
			if d.Module != "MyApp.Accounts" {
				t.Errorf("%s should belong to MyApp.Accounts, got %s", d.Function, d.Module)
			}
		}
	}

	for _, name := range []string{"fetch", "create", "update"} {
		if !funcs[name] {
			t.Errorf("missing defdelegate %s", name)
		}
	}
}

func TestParseFile_DefdelegateTo(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Accounts do
  defdelegate fetch(id), to: MyApp.Repo
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range defs {
		if d.Function == "fetch" {
			if d.DelegateTo != "MyApp.Repo" {
				t.Errorf("expected DelegateTo MyApp.Repo, got %q", d.DelegateTo)
			}
			return
		}
	}
	t.Error("missing defdelegate fetch")
}

func TestParseFile_DefdelegateMultiLine(t *testing.T) {
	path := writeTempFile(t, `defmodule BusinessDomain.ThirdPartyProvider do
  alias BusinessDomain.ThirdPartyProvider.Finders.ListMatches

  defdelegate list_matches(slug, opts),
    to: ListMatches,
    as: :call

  defdelegate create_match(
                open_items,
                slug,
                user_slug
              ),
              to: ListMatches,
              as: :call
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range defs {
		if d.Function == "list_matches" {
			if d.DelegateTo != "BusinessDomain.ThirdPartyProvider.Finders.ListMatches" {
				t.Errorf("list_matches: expected DelegateTo BusinessDomain.ThirdPartyProvider.Finders.ListMatches, got %q", d.DelegateTo)
			}
		}
		if d.Function == "create_match" {
			if d.DelegateTo != "BusinessDomain.ThirdPartyProvider.Finders.ListMatches" {
				t.Errorf("create_match: expected DelegateTo BusinessDomain.ThirdPartyProvider.Finders.ListMatches, got %q", d.DelegateTo)
			}
		}
	}
}

func TestParseFile_DefdelegateAliasAsResolution(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Values.Timesheet do
  alias MyApp.Serializer.Date, as: DateSerializer

  defdelegate format(date), to: DateSerializer
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range defs {
		if d.Function == "format" {
			if d.DelegateTo != "MyApp.Serializer.Date" {
				t.Errorf("expected DelegateTo MyApp.Serializer.Date, got %q", d.DelegateTo)
			}
			return
		}
	}
	t.Error("missing defdelegate format")
}

func TestParseFile_DefdelegateModuleAlias(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.HRIS do
  alias __MODULE__.Services

  defdelegate link_via_team_membership(user_id, company_id),
    to: Services.AssociateWithTeam,
    as: :call
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range defs {
		if d.Function == "link_via_team_membership" {
			if d.DelegateTo != "MyApp.HRIS.Services.AssociateWithTeam" {
				t.Errorf("expected MyApp.HRIS.Services.AssociateWithTeam, got %q", d.DelegateTo)
			}
			return
		}
	}
	t.Error("missing defdelegate link_via_team_membership")
}

func TestParseFile_DefdelegateTo__MODULE__Directly(t *testing.T) {
	path := writeTempFile(t, `defmodule DataUtils.Banks do
  defdelegate account_number, to: __MODULE__, as: :scramble_alphanumeric
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range defs {
		if d.Function == "account_number" {
			if d.DelegateTo != "DataUtils.Banks" {
				t.Errorf("expected DataUtils.Banks, got %q", d.DelegateTo)
			}
			if d.DelegateAs != "scramble_alphanumeric" {
				t.Errorf("expected scramble_alphanumeric, got %q", d.DelegateAs)
			}
			return
		}
	}
	t.Error("missing defdelegate account_number")
}

func TestParseFile_AliasModuleAs(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.MyPayProvider do
  alias __MODULE__, as: MyPayProvider

  defdelegate process(payload), to: MyPayProvider.Processor, as: :call
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range defs {
		if d.Function == "process" {
			if d.DelegateTo != "MyApp.MyPayProvider.Processor" {
				t.Errorf("expected MyApp.MyPayProvider.Processor, got %q", d.DelegateTo)
			}
			return
		}
	}
	t.Error("missing defdelegate process")
}

func TestParseFile_FunctionsAfterNestedModules(t *testing.T) {
	// Functions defined after nested modules (which close with `end`) should
	// still belong to the outer module, not get mis-attributed due to over-popping.
	path := writeTempFile(t, `defmodule Outer.Module do
  defmodule Inner do
    defstruct [:x]
  end

  defmodule OtherInner do
    def helper do
      :ok
    end
  end

  def public_func(x) do
    x + 1
  end

  defp private_func do
    :hidden
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	funcs := map[string]string{}
	for _, d := range defs {
		if d.Function != "" {
			funcs[d.Function] = d.Module
		}
	}

	if funcs["public_func"] != "Outer.Module" {
		t.Errorf("public_func should belong to Outer.Module, got %q", funcs["public_func"])
	}
	if funcs["private_func"] != "Outer.Module" {
		t.Errorf("private_func should belong to Outer.Module, got %q", funcs["private_func"])
	}
	if funcs["helper"] != "Outer.Module.OtherInner" {
		t.Errorf("helper should belong to Outer.Module.OtherInner, got %q", funcs["helper"])
	}
}

func TestParseFile_MacroAfterManyFunctions(t *testing.T) {
	// Simulates the Ecto.Query pattern: a macro defined after many function bodies
	// whose `end`s would over-pop a naive module stack.
	path := writeTempFile(t, `defmodule EctoLike.Query do
  defmodule SubQuery do
    defstruct [:query]
  end

  def first(query) do
    query
  end

  def last(query) do
    query
  end

  defp build(query) do
    if query do
      :ok
    else
      :error
    end
  end

  defmacro from(expr, kw \\ []) do
    quote do
      unquote(expr)
    end
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	funcs := map[string]string{}
	for _, d := range defs {
		if d.Function != "" {
			funcs[d.Function] = d.Module
		}
	}

	if funcs["from"] != "EctoLike.Query" {
		t.Errorf("from macro should belong to EctoLike.Query, got %q", funcs["from"])
	}
	if funcs["first"] != "EctoLike.Query" {
		t.Errorf("first should belong to EctoLike.Query, got %q", funcs["first"])
	}
}

func TestParseFile_RelativeNestedModule(t *testing.T) {
	path := writeTempFile(t, `defmodule MyAppWeb.ApiDocs.Payslips do
  defmodule PayslipDownloadResponse do
    def schema do
      :ok
    end
  end

  def index do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	modules := map[string]int{}
	funcs := map[string]string{}
	for _, d := range defs {
		if d.Kind == "module" {
			modules[d.Module] = d.Line
		}
		if d.Function != "" {
			funcs[d.Function] = d.Module
		}
	}

	if _, ok := modules["MyAppWeb.ApiDocs.Payslips"]; !ok {
		t.Error("missing MyAppWeb.ApiDocs.Payslips")
	}
	if _, ok := modules["MyAppWeb.ApiDocs.Payslips.PayslipDownloadResponse"]; !ok {
		t.Error("missing MyAppWeb.ApiDocs.Payslips.PayslipDownloadResponse (relative nested module)")
	}
	if funcs["schema"] != "MyAppWeb.ApiDocs.Payslips.PayslipDownloadResponse" {
		t.Errorf("schema should belong to MyAppWeb.ApiDocs.Payslips.PayslipDownloadResponse, got %q", funcs["schema"])
	}
	if funcs["index"] != "MyAppWeb.ApiDocs.Payslips" {
		t.Errorf("index should belong to MyAppWeb.ApiDocs.Payslips, got %q", funcs["index"])
	}
}

func TestParseFile_Defguard(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Guards do
  defguard is_admin(user) when user.role == :admin
  defguardp is_active(user) when user.status == :active
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	kinds := map[string]string{}
	for _, d := range defs {
		if d.Function != "" {
			kinds[d.Function] = d.Kind
		}
	}

	if kinds["is_admin"] != "defguard" {
		t.Errorf("expected defguard for is_admin, got %q", kinds["is_admin"])
	}
	if kinds["is_active"] != "defguardp" {
		t.Errorf("expected defguardp for is_active, got %q", kinds["is_active"])
	}
}

func TestParseFile_Defprotocol(t *testing.T) {
	path := writeTempFile(t, `defprotocol MyApp.Formatter do
  @doc "Formats a value"
  def format(value)
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	foundProtocol := false
	foundFunc := false
	for _, d := range defs {
		if d.Module == "MyApp.Formatter" && d.Kind == "defprotocol" {
			foundProtocol = true
		}
		if d.Module == "MyApp.Formatter" && d.Function == "format" {
			foundFunc = true
		}
	}

	if !foundProtocol {
		t.Error("missing defprotocol MyApp.Formatter")
	}
	if !foundFunc {
		t.Error("missing def format in MyApp.Formatter")
	}
}

func TestParseFile_Defimpl(t *testing.T) {
	path := writeTempFile(t, `defimpl MyApp.Formatter, for: MyApp.User do
  def format(user) do
    user.name
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	foundImpl := false
	foundFunc := false
	for _, d := range defs {
		if d.Kind == "defimpl" && d.Module == "MyApp.Formatter" {
			foundImpl = true
		}
		if d.Function == "format" {
			foundFunc = true
		}
	}

	if !foundImpl {
		t.Error("missing defimpl MyApp.Formatter")
	}
	if !foundFunc {
		t.Error("missing def format in defimpl")
	}
}

func TestParseFile_Defstruct(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.User do
  defstruct [:name, :email, :role]

  def new(attrs) do
    struct!(__MODULE__, attrs)
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	foundStruct := false
	for _, d := range defs {
		if d.Kind == "defstruct" && d.Module == "MyApp.User" {
			foundStruct = true
		}
	}

	if !foundStruct {
		t.Error("missing defstruct in MyApp.User")
	}
}

func TestParseFile_Defexception(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.NotFoundError do
  defexception message: "not found"
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	foundException := false
	for _, d := range defs {
		if d.Kind == "defexception" && d.Module == "MyApp.NotFoundError" {
			foundException = true
		}
	}

	if !foundException {
		t.Error("missing defexception in MyApp.NotFoundError")
	}
}

func TestParseFile_WhenGuards(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Validators do
  def validate(x) when is_integer(x) and x > 0 do
    :ok
  end

  def validate(x) when is_binary(x) do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	count := 0
	for _, d := range defs {
		if d.Function == "validate" {
			count++
		}
	}
	if count != 2 {
		t.Errorf("expected 2 validate heads, got %d", count)
	}
}

func TestParseFile_ProtocolFollowedByModule(t *testing.T) {
	path := writeTempFile(t, `defprotocol Enumerable do
  @doc """
  Reduces the enumerable.
  """
  def reduce(enumerable, acc, fun)

  @doc """
  Counts the enumerable.
  """
  def count(enumerable)
end

defmodule Enum do
  def map(enumerable, fun) do
    :ok
  end

  def filter(enumerable, fun) do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	modules := map[string]string{}
	funcs := map[string]string{}
	for _, d := range defs {
		if d.Kind == "defprotocol" || d.Kind == "module" {
			modules[d.Module] = d.Kind
		}
		if d.Function != "" {
			funcs[d.Function] = d.Module
		}
	}

	if modules["Enumerable"] != "defprotocol" {
		t.Error("missing defprotocol Enumerable")
	}
	if modules["Enum"] != "module" {
		t.Errorf("expected Enum as module, got kind %q (modules: %v)", modules["Enum"], modules)
	}
	if funcs["reduce"] != "Enumerable" {
		t.Errorf("reduce should belong to Enumerable, got %q", funcs["reduce"])
	}
	if funcs["map"] != "Enum" {
		t.Errorf("map should belong to Enum, got %q", funcs["map"])
	}
	if funcs["filter"] != "Enum" {
		t.Errorf("filter should belong to Enum, got %q", funcs["filter"])
	}
}

func TestParseFile_StdlibStyleWithManyDocBlocks(t *testing.T) {
	content := "defmodule Enum do\n" +
		"  @moduledoc \"\"\"\n" +
		"  Functions for working with collections (known as enumerables).\n" +
		"\n" +
		"  All the functions in this module are eager.\n" +
		"  \"\"\"\n" +
		"\n" +
		"  @doc \"\"\"\n" +
		"  Returns `true` if all elements in `enumerable` are truthy.\n" +
		"\n" +
		"  ## Examples\n" +
		"\n" +
		"      iex> Enum.all?([1, 2, 3])\n" +
		"      true\n" +
		"\n" +
		"  \"\"\"\n" +
		"  @spec all?(t()) :: boolean()\n" +
		"  def all?(enumerable) when is_list(enumerable) do\n" +
		"    all_list(enumerable)\n" +
		"  end\n" +
		"\n" +
		"  def all?(enumerable) do\n" +
		"    Enumerable.reduce(enumerable, {:cont, true}, fn _, _ -> {:halt, false} end)\n" +
		"  end\n" +
		"\n" +
		"  @doc \"\"\"\n" +
		"  Returns the count of elements.\n" +
		"\n" +
		"  ## Examples\n" +
		"\n" +
		"      iex> Enum.count([1, 2, 3])\n" +
		"      3\n" +
		"\n" +
		"  \"\"\"\n" +
		"  @spec count(t()) :: non_neg_integer()\n" +
		"  def count(enumerable) when is_list(enumerable) do\n" +
		"    length(enumerable)\n" +
		"  end\n" +
		"\n" +
		"  def count(enumerable) do\n" +
		"    case Enumerable.count(enumerable) do\n" +
		"      {:ok, value} -> value\n" +
		"      {:error, _} -> 0\n" +
		"    end\n" +
		"  end\n" +
		"\n" +
		"  @doc \"\"\"\n" +
		"  Filters the enumerable.\n" +
		"\n" +
		"  ## Examples\n" +
		"\n" +
		"      iex> Enum.filter([1, 2, 3], fn x -> rem(x, 2) == 0 end)\n" +
		"      [2]\n" +
		"\n" +
		"  \"\"\"\n" +
		"  @spec filter(t(), (element() -> as_boolean(term()))) :: list()\n" +
		"  def filter(enumerable, fun) when is_list(enumerable) and is_function(fun, 1) do\n" +
		"    filter_list(enumerable, fun)\n" +
		"  end\n" +
		"\n" +
		"  def filter(enumerable, fun) when is_function(fun, 1) do\n" +
		"    :ok\n" +
		"  end\n" +
		"\n" +
		"  @doc \"\"\"\n" +
		"  Maps the given function over enumerable.\n" +
		"\n" +
		"  ## Examples\n" +
		"\n" +
		"      iex> Enum.map([1, 2, 3], fn x -> x * 2 end)\n" +
		"      [2, 4, 6]\n" +
		"\n" +
		"  \"\"\"\n" +
		"  @spec map(t(), (element() -> any())) :: list()\n" +
		"  def map(enumerable, fun) when is_list(enumerable) and is_function(fun, 1) do\n" +
		"    :lists.map(fun, enumerable)\n" +
		"  end\n" +
		"\n" +
		"  def map(enumerable, fun) when is_function(fun, 1) do\n" +
		"    :ok\n" +
		"  end\n" +
		"\n" +
		"  @doc \"\"\"\n" +
		"  Sorts the enumerable according to Erlang's term ordering.\n" +
		"\n" +
		"  ## Examples\n" +
		"\n" +
		"      iex> Enum.sort([3, 2, 1])\n" +
		"      [1, 2, 3]\n" +
		"\n" +
		"  \"\"\"\n" +
		"  @spec sort(t()) :: list()\n" +
		"  def sort(enumerable) when is_list(enumerable) do\n" +
		"    :lists.sort(enumerable)\n" +
		"  end\n" +
		"\n" +
		"  def sort(enumerable) do\n" +
		"    sort(enumerable, &(&1 <= &2))\n" +
		"  end\n" +
		"\n" +
		"  @doc \"\"\"\n" +
		"  Sorts the enumerable by the given function.\n" +
		"  \"\"\"\n" +
		"  @spec sort(t(), (element(), element() -> boolean())) :: list()\n" +
		"  def sort(enumerable, sorter)\n" +
		"\n" +
		"  def sort(enumerable, sorter) when is_list(enumerable) and is_function(sorter, 2) do\n" +
		"    :lists.sort(sorter, enumerable)\n" +
		"  end\n" +
		"\n" +
		"  def sort(enumerable, :asc) when is_list(enumerable), do: :lists.sort(enumerable)\n" +
		"  def sort(enumerable, :desc) when is_list(enumerable), do: :lists.reverse(:lists.sort(enumerable))\n" +
		"\n" +
		"  @doc \"\"\"\n" +
		"  Returns a subset list of the given enumerable by index_range.\n" +
		"\n" +
		"  ## Examples\n" +
		"\n" +
		"      iex> Enum.slice(1..100, 5..10)\n" +
		"      [6, 7, 8, 9, 10, 11]\n" +
		"\n" +
		"  \"\"\"\n" +
		"  @spec slice(t(), Range.t()) :: list()\n" +
		"  def slice(enumerable, first..last//step = index_range) when is_integer(first) do\n" +
		"    slice_range(enumerable, index_range)\n" +
		"  end\n" +
		"\n" +
		"  @doc \"\"\"\n" +
		"  Reduces the enumerable.\n" +
		"  \"\"\"\n" +
		"  @spec reduce(t(), any(), (element(), any() -> any())) :: any()\n" +
		"  def reduce(enumerable, acc, fun) when is_list(enumerable) and is_function(fun, 2) do\n" +
		"    :lists.foldl(fun, acc, enumerable)\n" +
		"  end\n" +
		"\n" +
		"  def reduce(enumerable, acc, fun) when is_function(fun, 2) do\n" +
		"    :ok\n" +
		"  end\n" +
		"\n" +
		"  defp all_list([h | t]) do\n" +
		"    if h, do: all_list(t), else: false\n" +
		"  end\n" +
		"\n" +
		"  defp all_list([]), do: true\n" +
		"\n" +
		"  defp filter_list([h | t], fun) do\n" +
		"    if fun.(h), do: [h | filter_list(t, fun)], else: filter_list(t, fun)\n" +
		"  end\n" +
		"\n" +
		"  defp filter_list([], _fun), do: []\n" +
		"\n" +
		"  defp slice_range(enumerable, range) do\n" +
		"    Enum.to_list(enumerable) |> Enum.slice(range)\n" +
		"  end\n" +
		"end\n"
	path := writeTempFile(t, content)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	funcs := map[string]bool{}
	privateFuncs := map[string]bool{}
	for _, d := range defs {
		if d.Module == "Enum" && d.Function != "" {
			switch d.Kind {
			case "def":
				funcs[d.Function] = true
			case "defp":
				privateFuncs[d.Function] = true
			}
		}
	}

	for _, name := range []string{"all?", "count", "filter", "map", "sort", "slice", "reduce"} {
		if !funcs[name] {
			t.Errorf("missing public function %q in Enum (found: %v)", name, funcs)
		}
	}

	for _, name := range []string{"all_list", "filter_list", "slice_range"} {
		if !privateFuncs[name] {
			t.Errorf("missing private function %q in Enum", name)
		}
	}

	if funcs["all_list"] || funcs["filter_list"] || funcs["slice_range"] {
		t.Error("private functions should not be in public funcs map")
	}
}

func TestParseFile_InlineDoSyntax(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Math do
  def add(a, b), do: a + b
  defp secret(x), do: x * 2
  def identity(x), do: x
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	funcs := map[string]string{}
	for _, d := range defs {
		if d.Function != "" {
			funcs[d.Function] = d.Kind
		}
	}

	if funcs["add"] != "def" {
		t.Errorf("expected def for add, got %q", funcs["add"])
	}
	if funcs["secret"] != "defp" {
		t.Errorf("expected defp for secret, got %q", funcs["secret"])
	}
	if funcs["identity"] != "def" {
		t.Errorf("expected def for identity, got %q", funcs["identity"])
	}
}

func TestParseFile_FnEndBlockDoesNotPopModule(t *testing.T) {
	path := writeTempFile(t, `defmodule Enum do
  def min_max(enumerable, empty_fallback) do
    reduce_fun = fn entry, [min | max] = acc ->
      cond do
        entry < min -> [entry | max]
        entry > max -> [min | entry]
        true -> acc
      end
    end

    first_fun = fn entry ->
      [entry | entry]
    end

    result = reduce(enumerable, :first, reduce_fun, first_fun)
    result
  end

  def sort(enumerable) when is_list(enumerable) do
    :lists.sort(enumerable)
  end

  def sort(enumerable) do
    sort(enumerable, &(&1 <= &2))
  end

  def zip(enumerables) do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	funcs := map[string]string{}
	for _, d := range defs {
		if d.Function != "" {
			funcs[d.Function] = d.Module
		}
	}

	for _, name := range []string{"min_max", "sort", "zip"} {
		if funcs[name] != "Enum" {
			t.Errorf("%s should belong to Enum, got %q (all funcs: %v)", name, funcs[name], funcs)
		}
	}
}

func TestParseFile_FnEndMisindentedDoesNotPopModule(t *testing.T) {
	// Regression: when fn...end is misformatted so the end aligns with defmodule,
	// indent-matching would incorrectly pop the module. Depth-counting handles this.
	path := writeTempFile(t, `defmodule MyModule do
  def build(items) do
    handler = fn item ->
      item
end
  end

  def next(x) do
    x + 1
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	funcs := map[string]string{}
	for _, d := range defs {
		if d.Function != "" {
			funcs[d.Function] = d.Module
		}
	}

	for _, name := range []string{"build", "next"} {
		if funcs[name] != "MyModule" {
			t.Errorf("%s should belong to MyModule, got %q (all funcs: %v)", name, funcs[name], funcs)
		}
	}
}

func TestParseFile_TrailingFnDoesNotPopModule(t *testing.T) {
	// Regression: "handler = fn" at end of line was not detected as a block
	// opener because ContainsFn required a space after "fn".
	path := writeTempFile(t, `defmodule MyModule do
  def build do
    handler = fn
      :ok -> true
      :error -> false
    end

    handler
  end

  def next(x) do
    x + 1
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	funcs := map[string]string{}
	for _, d := range defs {
		if d.Function != "" {
			funcs[d.Function] = d.Module
		}
	}

	for _, name := range []string{"build", "next"} {
		if funcs[name] != "MyModule" {
			t.Errorf("%s should belong to MyModule, got %q (all funcs: %v)", name, funcs[name], funcs)
		}
	}
}

func TestParseFile_FnEndWithTrailingParen(t *testing.T) {
	path := writeTempFile(t, `defmodule MyModule do
  def process(enumerable) do
    Enumerable.reduce(enumerable, {:cont, []}, fn entry, acc ->
      {:cont, [entry | acc]}
    end)
  end

  def next_func(x) do
    x + 1
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	funcs := map[string]string{}
	for _, d := range defs {
		if d.Function != "" {
			funcs[d.Function] = d.Module
		}
	}

	if funcs["process"] != "MyModule" {
		t.Errorf("process should belong to MyModule, got %q", funcs["process"])
	}
	if funcs["next_func"] != "MyModule" {
		t.Errorf("next_func should belong to MyModule, got %q", funcs["next_func"])
	}
}

func TestParseFile_DefaultParamExpansion(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Companies do
  def fetch_company_by_slug(slug, opts \\ []) do
    :ok
  end

  def no_defaults(a, b) do
    :ok
  end

  def multi_default(a, b \\ nil, c \\ []) do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// Collect all (function, arity) pairs
	type funcArity struct {
		name   string
		arity  int
		params string
	}
	var funcArities []funcArity
	for _, d := range defs {
		if d.Function != "" {
			funcArities = append(funcArities, funcArity{d.Function, d.Arity, d.Params})
		}
	}

	// fetch_company_by_slug should have arity 1 and 2
	found := map[string]bool{}
	paramsByKey := map[string]string{}
	for _, fa := range funcArities {
		key := fa.name + "/" + fmt.Sprintf("%d", fa.arity)
		found[key] = true
		paramsByKey[key] = fa.params
	}

	for _, expected := range []string{
		"fetch_company_by_slug/1",
		"fetch_company_by_slug/2",
		"no_defaults/2",
		"multi_default/1",
		"multi_default/2",
		"multi_default/3",
	} {
		if !found[expected] {
			t.Errorf("expected definition %s not found; got %v", expected, funcArities)
		}
	}

	// no_defaults should NOT have arity 1
	if found["no_defaults/1"] {
		t.Errorf("no_defaults/1 should not exist")
	}

	// Check params are correctly extracted
	if params := paramsByKey["fetch_company_by_slug/1"]; params != "slug" {
		t.Errorf("fetch_company_by_slug/1 params: got %q, want %q", params, "slug")
	}
	if params := paramsByKey["fetch_company_by_slug/2"]; params != "slug,opts" {
		t.Errorf("fetch_company_by_slug/2 params: got %q, want %q", params, "slug,opts")
	}
	if params := paramsByKey["multi_default/1"]; params != "a" {
		t.Errorf("multi_default/1 params: got %q, want %q", params, "a")
	}
	if params := paramsByKey["multi_default/3"]; params != "a,b,c" {
		t.Errorf("multi_default/3 params: got %q, want %q", params, "a,b,c")
	}
}

func TestParseFile_Arity(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Accounts do
  def create(attrs) do
    :ok
  end

  def list(opts, page) do
    :ok
  end

  def all do
    :ok
  end

  defp validate(changeset, rules) do
    :ok
  end

  defdelegate fetch(id), to: MyApp.Repo
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	arities := map[string]int{}
	for _, d := range defs {
		if d.Function != "" {
			arities[d.Function] = d.Arity
		}
	}

	if arities["create"] != 1 {
		t.Errorf("create: expected arity 1, got %d", arities["create"])
	}
	if arities["list"] != 2 {
		t.Errorf("list: expected arity 2, got %d", arities["list"])
	}
	if arities["all"] != 0 {
		t.Errorf("all: expected arity 0, got %d", arities["all"])
	}
	if arities["validate"] != 2 {
		t.Errorf("validate: expected arity 2, got %d", arities["validate"])
	}
	if arities["fetch"] != 1 {
		t.Errorf("fetch: expected arity 1, got %d", arities["fetch"])
	}
}

func TestParseFile_TypeDefinitions(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.User do
  @type t() :: %__MODULE__{}
  @type id :: pos_integer()
  @typep internal(a, b) :: {a, b}
  @opaque token :: String.t()

  def create(attrs) do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	byFunc := map[string]Definition{}
	for _, d := range defs {
		if d.Function != "" {
			byFunc[d.Function] = d
		}
	}

	cases := []struct {
		name string
		kind string
		line int
	}{
		{"t", "type", 2},
		{"id", "type", 3},
		{"token", "opaque", 5},
	}

	for _, tc := range cases {
		d, ok := byFunc[tc.name]
		if !ok {
			t.Errorf("expected %q to be indexed", tc.name)
			continue
		}
		if d.Kind != tc.kind {
			t.Errorf("%q: got kind %q, want %q", tc.name, d.Kind, tc.kind)
		}
		if d.Line != tc.line {
			t.Errorf("%q: got line %d, want %d", tc.name, d.Line, tc.line)
		}
		if d.Module != "MyApp.User" {
			t.Errorf("%q: got module %q, want MyApp.User", tc.name, d.Module)
		}
	}

	// @typep is not indexed
	if _, ok := byFunc["internal"]; ok {
		t.Error("@typep 'internal' should not be indexed in the DB")
	}
	// Non-parameterized type arity
	if byFunc["t"].Arity != 0 {
		t.Errorf("t: expected arity 0, got %d", byFunc["t"].Arity)
	}
}

func TestParseFile_TrailingWhitespaceOnEnd(t *testing.T) {
	// "end" with trailing whitespace must still pop the module stack,
	// otherwise the next module's definitions get lost.
	path := writeTempFile(t, "defmodule MyApp.Foxtrot do\n  def alpha do\n    :ok\n  end\nend   \n\ndefmodule MyApp.Sierra do\n  def beta do\n    :ok\n  end\nend\n")
	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var modules []string
	for _, d := range defs {
		if d.Kind == "module" {
			modules = append(modules, d.Module)
		}
	}
	if len(modules) != 2 || modules[0] != "MyApp.Foxtrot" || modules[1] != "MyApp.Sierra" {
		t.Errorf("expected [MyApp.Foxtrot, MyApp.Sierra], got %v", modules)
	}

	found := false
	for _, d := range defs {
		if d.Module == "MyApp.Sierra" && d.Function == "beta" {
			found = true
		}
	}
	if !found {
		t.Error("expected to find MyApp.Sierra.beta")
	}
}

func TestParseFile_ExtraWhitespaceBeforeDo(t *testing.T) {
	path := writeTempFile(t, "defmodule  MyApp.Echo  do\n  def run do\n    :ok\n  end\nend\n")
	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 2 {
		t.Fatalf("expected 2 definitions, got %d", len(defs))
	}
	if defs[0].Module != "MyApp.Echo" || defs[0].Kind != "module" {
		t.Errorf("unexpected module def: %+v", defs[0])
	}
}

func TestParseFile_TabSeparatedKeywords(t *testing.T) {
	path := writeTempFile(t, "defmodule\tMyApp.Tango\tdo\n\tdef\tmeow(arg) do\n\t\t:ok\n\tend\n\t@type\tname :: String.t()\nend\n")
	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var moduleFound, funcFound, typeFound bool
	for _, d := range defs {
		switch {
		case d.Kind == "module" && d.Module == "MyApp.Tango":
			moduleFound = true
		case d.Function == "meow" && d.Kind == "def":
			funcFound = true
		case d.Function == "name" && d.Kind == "type":
			typeFound = true
		}
	}
	if !moduleFound {
		t.Error("expected to find module MyApp.Tango")
	}
	if !funcFound {
		t.Error("expected to find def meow")
	}
	if !typeFound {
		t.Error("expected to find @type name")
	}
}

func TestParseFile_TypesNotIndexedOutsideModule(t *testing.T) {
	// @type at the top level (outside a defmodule) should not be indexed.
	path := writeTempFile(t, `@type orphan :: integer()
`)
	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range defs {
		if d.Function == "orphan" {
			t.Error("should not index @type outside of a defmodule")
		}
	}
}

func TestParseFileReferences_ModuleFunctionCalls(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Accounts do
  alias MyApp.Repo
  import Ecto.Query

  def list do
    Repo.all(MyApp.User)
  end

  def get(id) do
    Repo.get(MyApp.User, id)
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// Expect: alias MyApp.Repo, import Ecto.Query, Repo.all, MyApp.User (x2), Repo.get
	callRefs := filterRefs(refs, "call")
	aliasRefs := filterRefs(refs, "alias")
	importRefs := filterRefs(refs, "import")

	if len(aliasRefs) != 1 {
		t.Errorf("expected 1 alias ref, got %d", len(aliasRefs))
	}
	if len(importRefs) != 1 {
		t.Errorf("expected 1 import ref, got %d", len(importRefs))
	}

	// Repo.all and Repo.get should resolve via alias to MyApp.Repo
	var repoCallCount int
	for _, r := range callRefs {
		if r.Module == "MyApp.Repo" {
			repoCallCount++
		}
	}
	if repoCallCount != 2 {
		t.Errorf("expected 2 MyApp.Repo calls (via alias), got %d", repoCallCount)
	}
}

func TestParseFileReferences_AliasResolution(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Controller do
  alias MyApp.Accounts, as: Acc

  def index do
    Acc.list_users()
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	callRefs := filterRefs(refs, "call")
	found := false
	for _, r := range callRefs {
		if r.Module == "MyApp.Accounts" && r.Function == "list_users" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected Acc.list_users to resolve to MyApp.Accounts.list_users; refs: %+v", callRefs)
	}
}

func TestParseFileReferences_SkipsHeredocs(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Foo do
  @doc """
  Calls Other.Module.thing() in documentation
  """
  def bar do
    Real.Module.call()
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	callRefs := filterRefs(refs, "call")
	for _, r := range callRefs {
		if r.Module == "Other.Module" {
			t.Error("should not extract references from inside heredocs")
		}
	}

	found := false
	for _, r := range callRefs {
		if r.Module == "Real.Module" && r.Function == "call" {
			found = true
		}
	}
	if !found {
		t.Error("expected Real.Module.call reference")
	}
}

func TestParseFileReferences_SkipsCommentsAndStrings(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Foo do
  def bar do
    # This is a comment: Fake.Module.call()
    x = "a string with Fake.Module.call() inside"
    Real.Module.call()
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	callRefs := filterRefs(refs, "call")
	for _, r := range callRefs {
		if r.Module == "Fake.Module" {
			t.Errorf("should not extract references from comments or strings, got %+v", r)
		}
	}

	found := false
	for _, r := range callRefs {
		if r.Module == "Real.Module" && r.Function == "call" {
			found = true
		}
	}
	if !found {
		t.Error("expected Real.Module.call reference")
	}
}

func TestParseFileReferences_UseDeclaration(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Worker do
  use Oban.Worker

  def perform(job) do
    :ok
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	useRefs := filterRefs(refs, "use")
	if len(useRefs) != 1 {
		t.Fatalf("expected 1 use ref, got %d", len(useRefs))
	}
	if useRefs[0].Module != "Oban.Worker" {
		t.Errorf("expected Oban.Worker, got %q", useRefs[0].Module)
	}
}

func TestParseFileReferences_BareMacroCalls(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Schema do
  use MyApp.EctoSchema

  embedded_schema do
    field :name, :string
  end
end

defmodule MyApp.OtherSchema do
  use MyApp.EctoSchema

  schema "other_things" do
    field :value, :integer
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// embedded_schema and schema should be attributed to MyApp.EctoSchema (the use'd module)
	var foundEmbedded, foundSchema bool
	for _, r := range refs {
		if r.Kind == RefCallUsing && r.Module == "MyApp.EctoSchema" {
			if r.Function == "embedded_schema" {
				foundEmbedded = true
			}
			if r.Function == "schema" {
				foundSchema = true
			}
		}
	}
	if !foundEmbedded {
		t.Error("expected embedded_schema attributed to MyApp.EctoSchema")
	}
	if !foundSchema {
		t.Error("expected schema attributed to MyApp.EctoSchema")
	}

	// Elixir keywords must not be captured as bare macro calls
	for _, r := range refs {
		if r.Kind == RefCallUsing && r.Module != "" && elixirKeyword[r.Function] {
			t.Errorf("should not capture Elixir keyword %q as bare macro call", r.Function)
		}
	}
}

func TestParseFileReferences_BareInjectedCallWithoutParensOrBlock(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Policy do
  use SharedLib.Policy

  authorize_if always()
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range refs {
		if r.Kind == RefCallUsing && r.Module == "SharedLib.Policy" && r.Function == "authorize_if" {
			return
		}
	}
	t.Fatalf("expected authorize_if to be attributed to SharedLib.Policy, got %+v", refs)
}

func TestParseFileReferences_BareMacroNotWithoutInjector(t *testing.T) {
	// Bare calls without a preceding use/import should not be captured
	path := writeTempFile(t, `defmodule MyApp.NoUse do
  embedded_schema do
    field :name, :string
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range refs {
		if r.Kind == RefCallUsing && r.Function == "embedded_schema" {
			t.Errorf("should not capture bare call without a use/import injector, got %+v", r)
		}
	}
}

func filterRefs(refs []Reference, kind string) []Reference {
	var out []Reference
	for _, r := range refs {
		if r.Kind == kind {
			out = append(out, r)
		}
	}
	return out
}

func TestParseFile_CallbackDefinitions(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Worker do
  @callback init(args :: term) :: {:ok, state :: term} | {:error, reason :: term}
  @callback handle_call(request, from, state) :: {:reply, term, term}
  @callback name :: String.t()
  @macrocallback before_compile(env :: Macro.Env.t) :: Macro.t
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	type callbackExpectation struct {
		function string
		kind     string
		arity    int
	}

	expected := []callbackExpectation{
		{"init", "callback", 1},
		{"handle_call", "callback", 3},
		{"name", "callback", 0},
		{"before_compile", "macrocallback", 1},
	}

	var callbacks []Definition
	for _, d := range defs {
		if d.Kind == "callback" || d.Kind == "macrocallback" {
			callbacks = append(callbacks, d)
		}
	}

	if len(callbacks) != len(expected) {
		t.Fatalf("expected %d callbacks, got %d: %+v", len(expected), len(callbacks), callbacks)
	}

	for i, exp := range expected {
		cb := callbacks[i]
		if cb.Function != exp.function || cb.Kind != exp.kind || cb.Arity != exp.arity {
			t.Errorf("callback[%d]: expected {%s, %s, arity=%d}, got {%s, %s, arity=%d}",
				i, exp.function, exp.kind, exp.arity, cb.Function, cb.Kind, cb.Arity)
		}
		if cb.Module != "MyApp.Worker" {
			t.Errorf("callback[%d]: expected module MyApp.Worker, got %s", i, cb.Module)
		}
	}
}

func TestParseFile_CallbackOutsideModuleIgnored(t *testing.T) {
	path := writeTempFile(t, `@callback orphan(arg) :: term
defmodule MyApp.Worker do
  @callback valid(arg) :: term
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var callbacks []Definition
	for _, d := range defs {
		if d.Kind == "callback" || d.Kind == "macrocallback" {
			callbacks = append(callbacks, d)
		}
	}

	if len(callbacks) != 1 {
		t.Fatalf("expected 1 callback (only the one inside the module), got %d: %+v", len(callbacks), callbacks)
	}
	if callbacks[0].Function != "valid" {
		t.Errorf("expected callback 'valid', got %q", callbacks[0].Function)
	}
}

func TestParseFile_CallbackModuleRefsExtracted(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Behaviour do
  @callback fetch(id :: integer) :: {:ok, User.t()} | {:error, String.t()}
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// Module refs in the callback type annotation should still be extracted.
	// They are recorded under the "typespec" kind: they name types, not calls.
	refModules := map[string]bool{}
	for _, r := range refs {
		if r.Kind == "typespec" {
			refModules[r.Module+"."+r.Function] = true
		}
	}

	if !refModules["User.t"] {
		t.Errorf("expected User.t ref from callback type annotation, refs: %v", refs)
	}
	if !refModules["String.t"] {
		t.Errorf("expected String.t ref from callback type annotation, refs: %v", refs)
	}
}

// --- Regression tests for parser edge cases ---

func TestParseFile_CharLiteralDoesNotConfuseStringBlanking(t *testing.T) {
	// Bug 1: char literal ?" should not eat the module ref on the same line
	path := writeTempFile(t, "defmodule MyApp.Foo do\n  def bar do\n    x = ?\"\n    Real.Module.call()\n  end\nend\n")

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	found := false
	for _, r := range refs {
		if r.Module == "Real.Module" && r.Function == "call" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected Real.Module.call ref; got refs: %+v", refs)
	}
}

func TestParseFile_InterpolationDoesNotConfuseRefExtraction(t *testing.T) {
	// Bug 2: string interpolation with nested quotes containing module refs.
	// The code after the string must still be indexed.
	path := writeTempFile(t, "defmodule MyApp.Foo do\n  def bar do\n    x = \"hello #{Real.Module.call(\\\"arg\\\"}\"\n    Other.Module.work()\n  end\nend\n")

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// The interpolated call is a real reference; what must not happen is the
	// interpolation swallowing the code that follows it.
	interpolated := false
	for _, r := range refs {
		if r.Module == "Real.Module" && r.Function == "call" {
			interpolated = true
		}
	}
	if !interpolated {
		t.Errorf("expected the interpolated Real.Module.call ref, got %+v", refs)
	}

	found := false
	for _, r := range refs {
		if r.Module == "Other.Module" && r.Function == "work" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected Other.Module.work ref; got refs: %+v", refs)
	}
}

func TestParseFile_TripleQuoteInStringDoesNotToggleHeredoc(t *testing.T) {
	// Bug 3: """ inside a string should not cause subsequent lines to be skipped
	path := writeTempFile(t, "defmodule MyApp.Foo do\n  def bar do\n    x = \"contains \\\"\\\"\\\" triple quotes\"\n    Real.Module.call()\n  end\nend\n")

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	found := false
	for _, r := range refs {
		if r.Module == "Real.Module" && r.Function == "call" {
			found = true
		}
	}
	if !found {
		t.Errorf("Real.Module.call should be found; got refs: %+v", refs)
	}
}

func TestParseText_LineContinuation(t *testing.T) {
	// Bug 4: backslash at EOL joins with next line.
	// Use a case where the module name spans the continuation boundary.
	text := "defmodule MyApp.Foo do\n  alias Some.\\\n    Module\n  def bar, do: Some.Module.call()\nend\n"

	_, refs, err := ParseText("test.ex", text)
	if err != nil {
		t.Fatal(err)
	}

	found := false
	for _, r := range refs {
		if r.Module == "Some.Module" && r.Function == "call" {
			found = true
		}
	}
	if !found {
		t.Errorf("Some.Module.call should be resolved after line continuation; got refs: %+v", refs)
	}
}

// --- Regression tests for multi-line construct bugs ---

func TestParseFile_MultiLineAliasAs(t *testing.T) {
	// Bug: alias with multi-line as: was silently lost because the trailing
	// comma didn't trigger bracket joining and the parser saw two separate lines.
	path := writeTempFile(t, `defmodule MyApp do
  alias MyModule.MySubModule,
    as: Something

  def foo do
    Something.call()
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// The alias ref should be recorded
	foundAlias := false
	for _, r := range refs {
		if r.Kind == "alias" && r.Module == "MyModule.MySubModule" {
			foundAlias = true
		}
	}
	if !foundAlias {
		t.Error("expected alias ref for MyModule.MySubModule")
	}

	// Something.call() should resolve via the as: alias
	foundCall := false
	for _, r := range refs {
		if r.Kind == "call" && r.Module == "MyModule.MySubModule" && r.Function == "call" {
			foundCall = true
		}
	}
	if !foundCall {
		t.Error("expected Something.call() to resolve to MyModule.MySubModule.call via as: alias")
	}
}

func TestParseFile_MultiLineAliasAs_Defdelegate(t *testing.T) {
	// Multi-line alias ... as: must resolve for defdelegate targets too.
	path := writeTempFile(t, `defmodule MyApp do
  alias MyApp.Serializer.Date,
    as: DateSerializer

  defdelegate format(date), to: DateSerializer
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range defs {
		if d.Function == "format" {
			if d.DelegateTo != "MyApp.Serializer.Date" {
				t.Errorf("expected DelegateTo MyApp.Serializer.Date, got %q", d.DelegateTo)
			}
			return
		}
	}
	t.Error("missing defdelegate format")
}

func TestParseFile_SigilTripleQuoteDoesNotToggleHeredoc(t *testing.T) {
	// Bug: """ inside ~s(...) toggled heredoc mode on, causing subsequent
	// lines to be silently skipped by the parser.
	path := writeTempFile(t, `defmodule MyApp do
  def foo do
    x = ~s(this has """ inside parens)
    Real.Module.call()
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	found := false
	for _, r := range refs {
		if r.Module == "Real.Module" && r.Function == "call" {
			found = true
		}
	}
	if !found {
		t.Error("expected Real.Module.call ref — triple quote inside sigil may have toggled heredoc")
	}
}

func TestParseFile_SigilTripleQuoteDoesNotToggleHeredoc_Bracket(t *testing.T) {
	// Same bug with ~s[...] delimiter.
	path := writeTempFile(t, `defmodule MyApp do
  def foo do
    x = ~s[this has """ inside brackets]
    Real.Module.call()
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	found := false
	for _, r := range refs {
		if r.Module == "Real.Module" && r.Function == "call" {
			found = true
		}
	}
	if !found {
		t.Error("expected Real.Module.call ref")
	}
}

func TestParseFile_MultiLineSigilNoFalseRefs(t *testing.T) {
	// Bug: multi-line sigil content was indexed as real references because the
	// parser had no "inside sigil" tracking (only heredoc tracking).
	path := writeTempFile(t, `defmodule MyApp do
  @doc ~S(
    Fake.Module.ref() inside sigil
  )
  def foo do
    Real.Module.call()
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range refs {
		if r.Module == "Fake.Module" {
			t.Errorf("should not extract refs from inside multi-line sigil, got %+v", r)
		}
	}

	found := false
	for _, r := range refs {
		if r.Module == "Real.Module" && r.Function == "call" {
			found = true
		}
	}
	if !found {
		t.Error("expected Real.Module.call ref after multi-line sigil")
	}
}

func TestParseFile_MultiLineSigilNoFalseDefs(t *testing.T) {
	// Multi-line sigil should not swallow subsequent function definitions.
	path := writeTempFile(t, `defmodule MyApp do
  @doc ~S(
    multi-line sigil content
  )
  def foo do
    :ok
  end

  def bar do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	funcs := map[string]bool{}
	for _, d := range defs {
		if d.Function != "" {
			funcs[d.Function] = true
		}
	}
	if !funcs["foo"] {
		t.Error("missing def foo after multi-line sigil")
	}
	if !funcs["bar"] {
		t.Error("missing def bar after multi-line sigil")
	}
}

// --- Additional regression tests for edge cases ---

func TestParseFile_MultiLineUseWithOpts(t *testing.T) {
	// use with opts spanning multiple lines must produce correct refs
	path := writeTempFile(t, `defmodule MyApp.Worker do
  use GenServer,
    restart: :transient

  def init(state), do: {:ok, state}
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	found := false
	for _, r := range refs {
		if r.Module == "GenServer" && r.Kind == "use" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected use ref for GenServer; refs: %+v", refs)
	}
}

func TestParseFile_MultilineDefWithDefaults(t *testing.T) {
	// Function head with params spanning lines AND \\\\ defaults
	path := writeTempFile(t, `defmodule MyApp.Accounts do
  def fetch(
    slug,
    opts \\ []
  ) do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	found := map[string]bool{}
	for _, d := range defs {
		if d.Function == "fetch" {
			found[fmt.Sprintf("fetch/%d", d.Arity)] = true
		}
	}
	if !found["fetch/1"] || !found["fetch/2"] {
		t.Errorf("expected fetch/1 and fetch/2 from multiline def with defaults; got %v", found)
	}
}

func TestParseFile_StringContainingDirectiveComma(t *testing.T) {
	// A string literal that looks like "alias Foo," must NOT trigger joining
	path := writeTempFile(t, `defmodule MyApp.Foo do
  def bar do
    x = "alias Fake.Module,"
    Real.Module.call()
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	foundReal := false
	for _, r := range refs {
		if r.Module == "Real.Module" && r.Function == "call" {
			foundReal = true
		}
		if r.Module == "Fake.Module" {
			t.Errorf("should not extract refs from string content, got %+v", r)
		}
	}
	if !foundReal {
		t.Errorf("Real.Module.call should be found; refs: %+v", refs)
	}
}

func TestParseFile_MultiLineAliasAs_PreservesLineNumber(t *testing.T) {
	// Verify that joining preserves the original line number for definitions
	path := writeTempFile(t, `defmodule MyApp.Foo do
  alias MyModule.MySubModule,
    as: Something

  def bar do
    :ok
  end
end
`)

	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range defs {
		if d.Function == "bar" {
			if d.Line != 5 {
				t.Errorf("def bar should be on original line 5, got %d", d.Line)
			}
		}
	}
}

func TestParseFile_SigilContainingDirective(t *testing.T) {
	// Sigil content containing alias/use keywords should not produce refs
	path := writeTempFile(t, `defmodule MyApp.Foo do
  def bar do
    x = ~s(alias Fake.Module)
    y = ~s(use Fake.Module, key: val)
    Real.Module.call()
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range refs {
		if r.Module == "Fake.Module" {
			t.Errorf("should not extract refs from sigil content, got %+v", r)
		}
	}

	foundReal := false
	for _, r := range refs {
		if r.Module == "Real.Module" && r.Function == "call" {
			foundReal = true
		}
	}
	if !foundReal {
		t.Errorf("Real.Module.call should be found; refs: %+v", refs)
	}
}

func TestParseFile_TrailingCommaInAliasBlock(t *testing.T) {
	// Trailing comma after last child in alias block (common formatter output)
	path := writeTempFile(t, `defmodule MyApp.Web do
  alias MyApp.{
    Accounts,
    Users,
  }

  def foo do
    Accounts.list()
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	aliasRefs := filterRefs(refs, "alias")
	found := map[string]bool{}
	for _, r := range aliasRefs {
		found[r.Module] = true
	}
	if !found["MyApp.Accounts"] {
		t.Error("expected alias ref for MyApp.Accounts from block with trailing comma")
	}
	if !found["MyApp.Users"] {
		t.Error("expected alias ref for MyApp.Users from block with trailing comma")
	}

	callRefs := filterRefs(refs, "call")
	foundCall := false
	for _, r := range callRefs {
		if r.Module == "MyApp.Accounts" && r.Function == "list" {
			foundCall = true
		}
	}
	if !foundCall {
		t.Error("expected Accounts.list() to resolve to MyApp.Accounts.list via alias")
	}
}

func TestParseFile_BareMacroCallMultiTokenBeforeDo(t *testing.T) {
	// Bare macro calls with complex arguments before do must be detected.
	// These are real patterns from ExUnit (use ExUnit.Case injects setup/test).
	path := writeTempFile(t, `defmodule MyApp.Test do
  use ExUnit.Case

  setup %{conn: conn} do
    {:ok, conn: conn}
  end

  test "creates user", %{conn: conn} do
    assert conn
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	callRefs := filterRefs(refs, RefCallUsing)
	foundSetup := false
	foundTest := false
	for _, r := range callRefs {
		if r.Function == "setup" {
			foundSetup = true
		}
		if r.Function == "test" {
			foundTest = true
		}
	}
	if !foundSetup {
		t.Errorf("expected bare macro call ref for setup; got refs: %+v", callRefs)
	}
	if !foundTest {
		t.Errorf("expected bare macro call ref for test; got refs: %+v", callRefs)
	}
}

func TestParseFile_BareMacroCallDoOnNextLine(t *testing.T) {
	// do can appear on a separate line from the macro call in valid Elixir.
	path := writeTempFile(t, `defmodule MyApp.Test do
  use ExUnit.Case

  setup :ok
  do
    :ok
  end

  setup %{
    conn: conn
  } do
    {:ok, conn: conn}
  end
end
`)

	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}

	callRefs := filterRefs(refs, RefCallUsing)
	setupCount := 0
	for _, r := range callRefs {
		if r.Function == "setup" {
			setupCount++
		}
	}
	if setupCount < 2 {
		t.Errorf("expected 2 bare macro call refs for setup, got %d; refs: %+v", setupCount, callRefs)
	}
}

func TestTokenize_HeredocInterpolationWithNestedString(t *testing.T) {
	// #{"}"} inside a heredoc must not close the interpolation prematurely.
	source := []byte("x = \"\"\"\n#{\"}\"}\n\"\"\"")
	tokens := Tokenize(source)

	var kinds []TokenKind
	for _, tok := range tokens {
		if tok.Kind != TokEOL {
			kinds = append(kinds, tok.Kind)
		}
	}
	if len(kinds) < 3 {
		t.Fatalf("expected at least 3 non-EOL tokens, got %d: %v", len(kinds), kinds)
	}
	if kinds[2] != TokHeredoc {
		t.Errorf("expected TokHeredoc at position 2, got %v (tokens: %v)", kinds[2], kinds)
	}
	heredocTok := tokens[0]
	for _, tok := range tokens {
		if tok.Kind == TokHeredoc {
			heredocTok = tok
			break
		}
	}
	content := string(source[heredocTok.Start:heredocTok.End])
	if !strings.Contains(content, "#{") {
		t.Errorf("heredoc token should contain interpolation, got: %q", content)
	}
}

func TestBareMacroCall_NoFalsePositiveAcrossStatements(t *testing.T) {
	source := `defmodule Test do
  use SomeMacroLib

  x = 1
  if x > 0 do
    :positive
  end
end
`
	_, refs, _ := ParseText("test.ex", source)
	for _, r := range refs {
		if r.Kind == RefCallUsing && r.Function == "x" {
			t.Errorf("false positive: x detected as bare macro call: %+v", r)
		}
	}
}

func TestTokenAtOffset(t *testing.T) {
	source := []byte("defmodule Foo.Bar do\n  def baz(x), do: x\nend\n")
	tokens := Tokenize(source)

	tests := []struct {
		name   string
		offset int
		want   TokenKind
	}{
		{"defmodule keyword", 0, TokDefmodule},
		{"middle of defmodule", 5, TokDefmodule},
		{"Foo module", 10, TokModule},
		{"dot", 13, TokDot},
		{"Bar module", 14, TokModule},
		{"do keyword", 18, TokDo},
		{"def keyword", 23, TokDef},
		{"baz ident", 27, TokIdent},
		{"open paren", 30, TokOpenParen},
		{"x param", 31, TokIdent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			idx := TokenAtOffset(tokens, tt.offset)
			if idx < 0 {
				t.Fatalf("TokenAtOffset(%d) returned -1", tt.offset)
			}
			if tokens[idx].Kind != tt.want {
				t.Errorf("TokenAtOffset(%d) = %v, want %v", tt.offset, tokens[idx].Kind, tt.want)
			}
		})
	}

	// Offset in whitespace (between tokens) should return -1
	if idx := TokenAtOffset(tokens, 9); idx >= 0 {
		t.Errorf("expected -1 for whitespace offset 9, got token kind %v", tokens[idx].Kind)
	}
}

func TestLineColToOffset(t *testing.T) {
	source := []byte("defmodule Foo do\n  def bar, do: :ok\nend\n")
	result := TokenizeFull(source)

	tests := []struct {
		line, col int
		wantOff   int
	}{
		{0, 0, 0},   // start of file
		{0, 10, 10}, // "F" in "Foo"
		{1, 2, 19},  // "d" in "def"
		{2, 0, 36},  // "e" in "end"
	}
	for _, tt := range tests {
		got := LineColToOffset(result.LineStarts, tt.line, tt.col)
		if got != tt.wantOff {
			t.Errorf("LineColToOffset(line=%d, col=%d) = %d, want %d", tt.line, tt.col, got, tt.wantOff)
		}
	}

	// Out-of-range line
	if got := LineColToOffset(result.LineStarts, 99, 0); got != -1 {
		t.Errorf("expected -1 for out-of-range line, got %d", got)
	}
}

func TestBareMacroCall_CommentBetweenArgsAndDo(t *testing.T) {
	source := `defmodule Test do
  use SomeMacroLib

  setup %{
    # this sets up the connection
    conn: conn
  }
  # yeah, I know it's odd
  do
    :ok
  end
end
`
	_, refs, _ := ParseText("test.ex", source)
	found := false
	for _, r := range refs {
		if r.Kind == RefCallUsing && r.Function == "setup" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected bare macro call ref for setup with comment before do")
	}
}

// TestParseEmitsNoDuplicateRefs pins that a file never yields two identical ref
// rows. Refs are line-granular, so N identical calls on one line — most often a
// @spec repeating the same type, as in `String.t()` seven times — used to write
// N identical rows. They are invisible to every query (nothing counts refs, and
// the References handler dedupes by file+line) but they cost time in the
// single-threaded SQLite writer, which is the indexing bottleneck.
func TestParseEmitsNoDuplicateRefs(t *testing.T) {
	src := `defmodule MyApp.Reports do
  alias SharedLib.Details

  @spec build(String.t(), String.t(), String.t(), String.t()) :: Details.t()
  def build(a, b, c, d) do
    {a, b, c, d}
  end
end
`
	_, refs, err := ParseText("lib/my_app/reports.ex", src)
	if err != nil {
		t.Fatal(err)
	}

	seen := make(map[Reference]int)
	for _, r := range refs {
		seen[r]++
	}
	for r, n := range seen {
		if n > 1 {
			t.Errorf("duplicate ref emitted %d times: %+v", n, r)
		}
	}

	// Dedupe must keep the distinct rows: the @spec still records that this file
	// references String.t/0 on that line.
	var found bool
	for _, r := range refs {
		if r.Module == "String" && r.Function == "t" {
			found = true
		}
	}
	if !found {
		t.Error("dedupe dropped the String.t reference entirely")
	}
}

// TestCollectElixirFilesParallelMatchesWalk asserts that the parallel collector
// finds exactly the same files as the sequential walk, including the directory
// exclusions, so swapping it into the indexer cannot change what gets indexed.
func TestCollectElixirFilesParallelMatchesWalk(t *testing.T) {
	root := t.TempDir()

	files := []string{
		"lib/my_app.ex",
		"lib/my_app/accounts.ex",
		"lib/my_app/accounts/user.ex",
		"lib/nested/deep/deeper/worker.ex",
		"test/my_app_test.exs",
		"config/config.exs",
		"mix.exs",
		// Excluded directories, at several depths.
		"_build/dev/lib/my_app/ebin/skipped.ex",
		".git/hooks/skipped.exs",
		"node_modules/pkg/skipped.ex",
		"lib/vendor/node_modules/nested_skipped.ex",
		// Non-Elixir files.
		"lib/README.md",
		"lib/my_app/assets/app.js",
	}
	for _, f := range files {
		path := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("defmodule X do\nend\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var sequential []string
	if err := WalkElixirFiles(root, func(path string, d fs.DirEntry) error {
		sequential = append(sequential, path)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	parallel := CollectElixirFilesParallel(root)

	sort.Strings(sequential)
	sort.Strings(parallel)

	if !reflect.DeepEqual(sequential, parallel) {
		t.Errorf("parallel collector disagrees with WalkElixirFiles\n sequential (%d): %v\n parallel   (%d): %v",
			len(sequential), sequential, len(parallel), parallel)
	}

	if len(parallel) != 7 {
		t.Errorf("expected 7 Elixir files outside excluded dirs, got %d: %v", len(parallel), parallel)
	}
	for _, got := range parallel {
		if strings.Contains(got, "_build") || strings.Contains(got, ".git") || strings.Contains(got, "node_modules") {
			t.Errorf("excluded directory was walked: %s", got)
		}
	}
}

// TestCollectElixirFilesParallelEmptyAndMissing covers the degenerate roots.
func TestCollectElixirFilesParallelEmptyAndMissing(t *testing.T) {
	if got := CollectElixirFilesParallel(filepath.Join(t.TempDir(), "does-not-exist")); len(got) != 0 {
		t.Errorf("missing root should yield no files, got %v", got)
	}
	if got := CollectElixirFilesParallel(t.TempDir()); len(got) != 0 {
		t.Errorf("empty root should yield no files, got %v", got)
	}
}

// TestWalkAndCollectAgreeOnSymlinkedRoot pins the invariant that the cold build
// and the incremental sweep describe the same file set. The sweep prunes every
// stored path its walk does not yield, so a walker that disagrees with the
// collector on a symlinked root deletes the whole index.
func TestWalkAndCollectAgreeOnSymlinkedRoot(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(real, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a.ex", filepath.Join("lib", "b.ex")} {
		if err := os.WriteFile(filepath.Join(real, p), []byte("defmodule A do\nend\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	for _, root := range []string{real, link} {
		collected := len(CollectElixirFilesParallel(root))
		walked := 0
		_ = WalkElixirFiles(root, func(string, os.DirEntry) error { walked++; return nil })
		if collected != 2 || walked != 2 {
			t.Errorf("root %s: Collect=%d Walk=%d, want 2 and 2", root, collected, walked)
		}
	}
}

// TestWalkAndCollectSkipNestedLinkedWorktrees covers a linked git worktree
// checked out below the project root (e.g. `.claude/worktrees/<name>`): it is a
// full copy of the repository, so indexing it returns every definition twice.
// Submodules also carry a `.git` file, but theirs points into `.git/modules/`
// and they are indexed; so are directories with a `.git` directory, such as
// Mix git dependencies under deps/.
func TestWalkAndCollectSkipNestedLinkedWorktrees(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "my_app")
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mod := "defmodule X do\nend\n"
	write("lib/my_app.ex", mod)
	write(".git/HEAD", "ref: refs/heads/main\n")
	// Linked worktrees, absolute and relative gitdir, at two depths.
	write(".claude/worktrees/feature/.git", "gitdir: "+filepath.Join(root, ".git", "worktrees", "feature")+"\n")
	write(".claude/worktrees/feature/.formatter.exs", "[]\n")
	write(".claude/worktrees/feature/lib/my_app.ex", mod)
	write("wt/.git", "gitdir: ../.git/worktrees/wt\n")
	write("wt/lib/my_app.ex", mod)
	// Indexed: a submodule and a git dependency.
	write("vendor/shared_lib/.git", "gitdir: ../../.git/modules/vendor/shared_lib\n")
	write("vendor/shared_lib/lib/shared_lib.ex", mod)
	write("deps/dep_a/.git/HEAD", "ref: refs/heads/main\n")
	write("deps/dep_a/lib/dep_a.ex", mod)

	want := []string{
		filepath.Join(root, "deps/dep_a/lib/dep_a.ex"),
		filepath.Join(root, "lib/my_app.ex"),
		filepath.Join(root, "vendor/shared_lib/lib/shared_lib.ex"),
	}

	var walked []string
	if err := WalkElixirFiles(root, func(path string, d fs.DirEntry) error {
		walked = append(walked, path)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	collected := CollectElixirFilesParallel(root)
	sort.Strings(walked)
	sort.Strings(collected)
	if !reflect.DeepEqual(walked, want) {
		t.Errorf("WalkElixirFiles = %v, want %v", walked, want)
	}
	if !reflect.DeepEqual(collected, want) {
		t.Errorf("CollectElixirFilesParallel = %v, want %v", collected, want)
	}

	// A linked worktree opened as the project root is indexed normally.
	wt := filepath.Join(root, "wt")
	if got := CollectElixirFilesParallel(wt); len(got) != 1 {
		t.Errorf("worktree as root: Collect = %v, want its one file", got)
	}
	walked = walked[:0]
	_ = WalkElixirFiles(wt, func(path string, d fs.DirEntry) error { walked = append(walked, path); return nil })
	if len(walked) != 1 {
		t.Errorf("worktree as root: Walk = %v, want its one file", walked)
	}

	if !InLinkedWorktree(root, filepath.Join(root, "wt/lib/my_app.ex")) {
		t.Error("InLinkedWorktree missed a file in a nested worktree")
	}
	for _, p := range []string{"lib/my_app.ex", "vendor/shared_lib/lib/shared_lib.ex", "deps/dep_a/lib/dep_a.ex"} {
		if InLinkedWorktree(root, filepath.Join(root, p)) {
			t.Errorf("InLinkedWorktree(%s) = true", p)
		}
	}
	if InLinkedWorktree(wt, filepath.Join(wt, "lib/my_app.ex")) {
		t.Error("InLinkedWorktree treated the root itself as nested")
	}
	if InLinkedWorktree(root, filepath.Join(base, "elsewhere/lib/a.ex")) {
		t.Error("InLinkedWorktree matched a path outside the root")
	}
}

// TestLinkedWorktreeDetection uses git's own marker, the commondir file in a
// worktree's admin directory, so worktrees of bare repositories count and a
// submodule checked out at a path named worktrees/ does not.
func TestLinkedWorktreeDetection(t *testing.T) {
	base := t.TempDir()
	write := func(rel, content string) string {
		t.Helper()
		path := filepath.Join(base, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// A worktree of a bare repository.
	write("repo.git/worktrees/bare_wt/commondir", "../..\n")
	write("app/bare_wt/.git", "gitdir: "+filepath.Join(base, "repo.git/worktrees/bare_wt")+"\n")
	// A worktree whose admin directory git has pruned.
	write("app/pruned/.git", "gitdir: "+filepath.Join(base, "app/.git/worktrees/pruned")+"\n")
	// A submodule at worktrees/lib: its admin directory has no commondir.
	write("app/.git/modules/worktrees/lib/HEAD", "ref: refs/heads/main\n")
	write("app/worktrees/lib/.git", "gitdir: ../../.git/modules/worktrees/lib\n")
	// A submodule at worktrees/gone whose git directory is missing.
	write("app/worktrees/gone/.git", "gitdir: ../../.git/modules/worktrees/gone\n")

	for dir, want := range map[string]bool{
		"app/bare_wt":        true,
		"app/pruned":         true,
		"app/worktrees/lib":  false,
		"app/worktrees/gone": false,
		"app":                false,
	} {
		if got := IsLinkedWorktree(filepath.Join(base, dir)); got != want {
			t.Errorf("IsLinkedWorktree(%s) = %v, want %v", dir, got, want)
		}
	}

	for dir, want := range map[string]string{
		"app":               filepath.Join(base, "app/.git"),
		"app/bare_wt":       filepath.Join(base, "repo.git/worktrees/bare_wt"),
		"app/worktrees/lib": filepath.Join(base, "app/.git/modules/worktrees/lib"),
	} {
		if got, ok := GitDir(filepath.Join(base, dir)); !ok || got != want {
			t.Errorf("GitDir(%s) = %q, %v; want %q", dir, got, ok, want)
		}
	}
	if _, ok := GitDir(filepath.Join(base, "repo.git")); ok {
		t.Error("GitDir found a checkout in a bare repository's directory")
	}
}

// TestLinkedWorktreeDetectionWithGit checks the detection against the .git
// files that git itself writes: absolute and relative worktrees, a worktree of a
// bare repository, and a submodule.
func TestLinkedWorktreeDetectionWithGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	base := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "protocol.file.allow=always"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	lib := filepath.Join(base, "shared_lib")
	app := filepath.Join(base, "app")
	for _, dir := range []string{lib, app} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		git(dir, "init", "-q")
		git(dir, "commit", "-q", "--allow-empty", "-m", "init")
	}
	git(app, "submodule", "add", "-q", lib, "vendor/shared_lib")
	git(app, "commit", "-qm", "submodule")
	git(app, "worktree", "add", "-q", ".claude/worktrees/abs")
	git(app, "-c", "worktree.useRelativePaths=true", "worktree", "add", "-q", "wt_rel")
	git(base, "clone", "-q", "--bare", app, "bare.git")
	git(filepath.Join(base, "bare.git"), "worktree", "add", "-q", filepath.Join(app, "from_bare"))

	for dir, want := range map[string]bool{
		".claude/worktrees/abs": true,
		"wt_rel":                true,
		"from_bare":             true,
		"vendor/shared_lib":     false,
	} {
		if got := IsLinkedWorktree(filepath.Join(app, dir)); got != want {
			t.Errorf("IsLinkedWorktree(%s) = %v, want %v", dir, got, want)
		}
	}
	for _, dir := range []string{".", "wt_rel", "from_bare", "vendor/shared_lib"} {
		gitDir, ok := GitDir(filepath.Join(app, dir))
		if !ok {
			t.Errorf("GitDir(%s) found nothing", dir)
			continue
		}
		if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil {
			t.Errorf("GitDir(%s) = %s, which has no HEAD", dir, gitDir)
		}
	}
}

// gitRepoWithNestedWorktree makes a committed repository at base/app with a
// linked worktree at .claude/worktrees/feature, both with one Elixir file.
func gitRepoWithNestedWorktree(t *testing.T) (app, wt string, git func(args ...string)) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	app = filepath.Join(t.TempDir(), "app")
	git = func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Dir = app
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(filepath.Join(app, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "lib", "app.ex"), []byte("defmodule App do\nend\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("init", "-q")
	git("add", ".")
	git("commit", "-qm", "init")
	wt = filepath.Join(app, ".claude", "worktrees", "feature")
	git("worktree", "add", "-q", wt)
	return app, wt, git
}

func walkedAndCollected(t *testing.T, root string) ([]string, []string) {
	t.Helper()
	var walked []string
	if err := WalkElixirFiles(root, func(path string, d fs.DirEntry) error {
		walked = append(walked, path)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	collected := CollectElixirFilesParallel(root)
	sort.Strings(walked)
	sort.Strings(collected)
	return walked, collected
}

// git worktree remove, like rm -r, can delete a worktree's .git file before the
// rest of its checkout, and git's record of it last. A walk in between must
// still skip the worktree; once git no longer records it, it is a plain
// directory and is indexed.
func TestWalkAndCollectSkipWorktreeBeingRemoved(t *testing.T) {
	app, wt, git := gitRepoWithNestedWorktree(t)
	if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(app, "lib", "app.ex")}
	walked, collected := walkedAndCollected(t, app)
	if !reflect.DeepEqual(walked, want) || !reflect.DeepEqual(collected, want) {
		t.Errorf("while git records the worktree: Walk = %v, Collect = %v; want %v", walked, collected, want)
	}

	git("worktree", "prune")
	want = append(want, filepath.Join(wt, "lib", "app.ex"))
	sort.Strings(want)
	walked, collected = walkedAndCollected(t, app)
	if !reflect.DeepEqual(walked, want) || !reflect.DeepEqual(collected, want) {
		t.Errorf("after git worktree prune: Walk = %v, Collect = %v; want %v", walked, collected, want)
	}
}

// git worktree add writes the admin directory's gitdir file, then the .git
// file, then commondir. A watcher that reads the .git file in between must
// still see a worktree.
func TestLinkedWorktreeDetectedBeforeCommondir(t *testing.T) {
	app, wt, _ := gitRepoWithNestedWorktree(t)
	if err := os.Remove(filepath.Join(app, ".git", "worktrees", "feature", "commondir")); err != nil {
		t.Fatal(err)
	}
	if !IsLinkedWorktree(wt) {
		t.Error("IsLinkedWorktree missed a worktree whose commondir is not written yet")
	}
}

// git records a worktree's path with symlinks resolved. A root spelled
// through a symlink must still find it, in the root's spelling.
func TestNestedWorktreeTopsThroughSymlinkedRoot(t *testing.T) {
	app, _, _ := gitRepoWithNestedWorktree(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(app, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	want := []string{filepath.Join(link, ".claude", "worktrees", "feature")}
	if got := NestedWorktreeTops(link); !reflect.DeepEqual(got, want) {
		t.Errorf("NestedWorktreeTops(link) = %v, want %v", got, want)
	}
}

// A root that is a file is yielded by both walkers.
func TestWalkAndCollectAgreeOnFileRoot(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "one.ex")
	if err := os.WriteFile(file, []byte("defmodule One do\nend\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	walked, collected := walkedAndCollected(t, file)
	if want := []string{file}; !reflect.DeepEqual(walked, want) || !reflect.DeepEqual(collected, want) {
		t.Errorf("Walk = %v, Collect = %v; want %v", walked, collected, want)
	}
	other := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(other, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if walked, collected := walkedAndCollected(t, other); len(walked) != 0 || len(collected) != 0 {
		t.Errorf("non-Elixir file root: Walk = %v, Collect = %v", walked, collected)
	}
}

// TestParse_AliasOverExistingAlias covers alias chaining on alias lines:
// `alias SharedLib.Accounts` then `alias Accounts.Users` must record the
// canonical SharedLib.Accounts.Users, not the literal "Accounts.Users".
func TestParse_AliasOverExistingAlias(t *testing.T) {
	src := `defmodule MyApp.Web do
  alias SharedLib.Accounts
  alias Accounts.Users
  alias Accounts.Sessions, as: S
  alias Accounts.{Tokens, Roles}

  def bar do
    Users.list()
    S.current()
    Tokens.mint()
    Roles.all()
  end
end`
	_, refs, err := ParseText("lib/web.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, r := range refs {
		seen[r.Module] = true
	}
	for _, want := range []string{
		"SharedLib.Accounts.Users",
		"SharedLib.Accounts.Sessions",
		"SharedLib.Accounts.Tokens",
		"SharedLib.Accounts.Roles",
	} {
		if !seen[want] {
			t.Errorf("expected a reference to %s; got %v", want, seen)
		}
	}
	if seen["Accounts.Users"] || seen["Accounts.Sessions"] {
		t.Errorf("unresolved chained alias leaked into refs: %v", seen)
	}
}

// TestParse_TypespecRefsGetOwnKind covers module references that appear inside
// a typespec. `@spec put_meta(SharedLib.Schema.schema(), meta)` names the type
// SharedLib.Schema.schema, not the macro of the same name, so it must not be
// recorded as a call.
func TestParse_TypespecRefsGetOwnKind(t *testing.T) {
	src := `defmodule MyApp.Ecto do
  @type meta :: map()

  @spec put_meta(SharedLib.Schema.schema(), meta) :: SharedLib.Schema.schema()
        when meta: [source: SharedLib.Schema.source()]
  def put_meta(struct, opts), do: {struct, opts}

  @callback build(SharedLib.Schema.schema()) :: :ok

  @type wrapper :: SharedLib.Schema.schema()

  def go, do: SharedLib.Schema.schema("users")
end`
	_, refs, err := ParseText("lib/ecto.ex", src)
	if err != nil {
		t.Fatal(err)
	}

	kindByLine := make(map[int]string)
	for _, r := range refs {
		if r.Module == "SharedLib.Schema" {
			kindByLine[r.Line] = r.Kind
		}
	}

	for _, line := range []int{4, 5, 8, 10} {
		if kindByLine[line] != "typespec" {
			t.Errorf("line %d: got kind %q, want typespec", line, kindByLine[line])
		}
	}
	// The real call on line 12 stays a call.
	if kindByLine[12] != "call" {
		t.Errorf("line 12: got kind %q, want call", kindByLine[12])
	}
}

func TestParse_TypespecEndsBeforeFollowingExpression(t *testing.T) {
	src := `defmodule MyApp.Schema do
  @spec field(SharedLib.Schema.schema()) :: :ok
  SharedLib.Schema.schema("users")
end`
	_, refs, err := ParseText("lib/schema.ex", src)
	if err != nil {
		t.Fatal(err)
	}

	kindByLine := make(map[int]string)
	for _, r := range refs {
		if r.Module == "SharedLib.Schema" {
			kindByLine[r.Line] = r.Kind
		}
	}
	if kindByLine[2] != "typespec" {
		t.Errorf("typespec reference: got kind %q, want typespec", kindByLine[2])
	}
	if kindByLine[3] != "call" {
		t.Errorf("following expression: got kind %q, want call", kindByLine[3])
	}
}

// A predicate name inside a string interpolation ends in `?`, which also opens
// a char literal in Elixir (`?a`). Reading `#{dry_run?}` the second way
// swallows the closing brace, and everything after it in the file — every
// definition and every reference — was lost.
func TestParseText_InterpolatedPredicateNameKeepsRestOfFile(t *testing.T) {
	src := `defmodule MyApp.Migration do
  alias MyApp.Repo

  def run(dry_run?) do
    IO.puts("Backfilling (DRY RUN: #{dry_run?})...")
    Repo.all(MyApp.Site)
  end

  defp insert!(changeset) do
    Repo.insert!(changeset)
  end
end
`
	defs, refs, err := ParseText("/tmp/migration.ex", src)
	if err != nil {
		t.Fatal(err)
	}

	var haveInsert bool
	for _, d := range defs {
		if d.Function == "insert!" {
			haveInsert = true
		}
	}
	if !haveInsert {
		t.Errorf("expected insert!/1 to be indexed after the interpolation, got %+v", defs)
	}

	lines := make(map[int]bool)
	for _, r := range refs {
		if r.Module == "MyApp.Repo" || r.Module == "Repo" {
			lines[r.Line] = true
		}
	}
	for _, want := range []int{6, 10} {
		if !lines[want] {
			t.Errorf("expected a Repo reference on line %d, got %+v", want, refs)
		}
	}
}

// Predicate identifiers may end in a non-ASCII letter. The interpolation
// scanner must look at the preceding rune, not merely the preceding byte, or
// it mistakes the trailing question mark for a character literal and consumes
// the closing brace.
func TestParseText_InterpolatedUnicodePredicateNameKeepsRestOfFile(t *testing.T) {
	src := `defmodule MyApp.Validator do
  alias MyApp.Repo

  def run(validó?) do
    IO.puts("valid: #{validó?}")
    Repo.all(MyApp.Record)
  end

  def after_interpolation, do: Repo.count(MyApp.Record)
end
`
	defs, refs, err := ParseText("/tmp/validator.ex", src)
	if err != nil {
		t.Fatal(err)
	}

	var haveAfter bool
	for _, d := range defs {
		if d.Function == "after_interpolation" {
			haveAfter = true
		}
	}
	if !haveAfter {
		t.Errorf("expected the definition after the interpolation, got %+v", defs)
	}

	lines := make(map[int]bool)
	for _, r := range refs {
		if r.Module == "MyApp.Repo" {
			lines[r.Line] = true
		}
	}
	for _, want := range []int{6, 9} {
		if !lines[want] {
			t.Errorf("expected a Repo reference on line %d, got %+v", want, refs)
		}
	}
}

// The char literal itself still tokenizes: `?a` in operand position is a
// number, not the tail of an identifier.
func TestParseText_CharLiteralInInterpolation(t *testing.T) {
	src := `defmodule MyApp.Chars do
  def pad(s), do: String.pad_leading(s, 2, "#{[?0]}")

  def run, do: Repo.all(MyApp.Site)
end
`
	_, refs, err := ParseText("/tmp/chars.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range refs {
		if r.Function == "all" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected the call after a char literal in an interpolation, got %+v", refs)
	}
}

// Code inside a #{} interpolation is real code: it calls functions and names
// modules. The tokenizer used to read a string literal as one opaque token, so
// every call site inside an interpolation was missing from the index —
// find-references skipped it and a rename left it behind.
func TestParseText_InterpolationRefsAreIndexed(t *testing.T) {
	src := `defmodule MyApp.Notifier do
  alias SharedLib.Config
  alias SharedLib.Helpers

  def line(slug) do
    "<#{Config.admin_url(slug)}|#{slug}>"
  end

  def block(run) do
    """
    Run: #{Helpers.link(Config.run_url(run.slug), run.name)}
    """
  end

  def nested(x) do
    "outer #{"inner #{Config.format(x)}"} tail"
  end

  def struct_in_interpolation(x) do
    "#{%SharedLib.Point{x: x}}"
  end
end
`
	_, refs, err := ParseText("/tmp/notifier.ex", src)
	if err != nil {
		t.Fatal(err)
	}

	type want struct {
		module   string
		function string
		line     int
	}
	wants := []want{
		{"SharedLib.Config", "admin_url", 6},
		{"SharedLib.Helpers", "link", 11},
		{"SharedLib.Config", "run_url", 11},
		{"SharedLib.Config", "format", 16},
		{"SharedLib.Point", "", 20},
	}
	for _, w := range wants {
		found := false
		for _, r := range refs {
			if r.Module == w.module && r.Function == w.function && r.Line == w.line {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing ref %s.%s on line %d; got %+v", w.module, w.function, w.line, refs)
		}
	}
}

// Only the interpolated code counts. Literal text that happens to look like a
// module or a call must stay out of the index, or every log message would add
// phantom references.
func TestParseText_LiteralStringTextIsNotAReference(t *testing.T) {
	src := `defmodule MyApp.Logger do
  def report(x) do
    "SharedLib.Ghost.call() said #{SharedLib.Real.call(x)}"
  end

  @doc """
  SharedLib.DocGhost.call() is only prose.
  """
  def documented, do: :ok
end
`
	_, refs, err := ParseText("/tmp/logger.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range refs {
		if r.Module == "SharedLib.Ghost" || r.Module == "SharedLib.DocGhost" {
			t.Errorf("literal string text produced a reference: %+v", r)
		}
	}
	found := false
	for _, r := range refs {
		if r.Module == "SharedLib.Real" && r.Function == "call" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected SharedLib.Real.call from the interpolation, got %+v", refs)
	}
}

// A keyword inside an interpolation (`do`, `end`, `fn`) must not reach the
// block-depth tracker, or the module frame pops early and every definition
// after it is attributed to the wrong module.
func TestParseText_InterpolationKeywordsKeepModuleAttribution(t *testing.T) {
	src := `defmodule MyApp.Report do
  def render(list) do
    "#{Enum.map(list, fn i -> i end)} #{if list == [], do: "none", else: "some"}"
  end

  def after_it, do: :ok
end
`
	defs, _, err := ParseText("/tmp/report.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range defs {
		if d.Function == "after_it" {
			found = true
			if d.Module != "MyApp.Report" {
				t.Errorf("after_it attributed to %q, want MyApp.Report", d.Module)
			}
		}
	}
	if !found {
		t.Errorf("expected after_it to be indexed, got %+v", defs)
	}
}

// A lowercase sigil interpolates, so the code inside #{} is real code there
// too. An uppercase sigil does not: ~S is raw text.
func TestParseText_SigilInterpolationRefs(t *testing.T) {
	src := `defmodule MyApp.Matcher do
  def pattern(name), do: ~r/^#{SharedLib.Escaper.escape(name)}$/

  def raw, do: ~S(#{SharedLib.Ghost.call()})

  def joined(a), do: ~s(prefix-#{SharedLib.Fmt.pad(a)})
end
`
	_, refs, err := ParseText("/tmp/matcher.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	byModule := map[string]string{}
	for _, r := range refs {
		byModule[r.Module] = r.Function
	}
	if byModule["SharedLib.Escaper"] != "escape" {
		t.Errorf("expected SharedLib.Escaper.escape from the ~r sigil, got %+v", refs)
	}
	if byModule["SharedLib.Fmt"] != "pad" {
		t.Errorf("expected SharedLib.Fmt.pad from the ~s sigil, got %+v", refs)
	}
	if _, ok := byModule["SharedLib.Ghost"]; ok {
		t.Errorf("an uppercase sigil is raw text, it must not produce a reference: %+v", refs)
	}
}

// Interpolations nest, and Elixir allows almost anything inside one. Every
// case below was checked against the Elixir compiler itself, so a failure here
// is dexter's and not the fixture's. Each asserts two things: the reference
// written inside the interpolation is indexed, and the definition written
// after it survives — a scanner that loses the end of an interpolation reads
// the rest of the file as string content and drops all of it.
func TestParseText_InterpolationEdgeCases(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantRef string
		absent  string
	}{
		{
			name:    "four levels of nesting",
			body:    `    "a#{"b#{"c#{"d#{SharedLib.Deep.four(x)}"}"}"}"`,
			wantRef: "SharedLib.Deep.four",
		},
		{
			name: "comment holding a brace and a quote",
			body: `    "#{
      # a comment holding a } brace and a " quote
      SharedLib.Deep.cmt(x)
    }"`,
			wantRef: "SharedLib.Deep.cmt",
		},
		{
			name:    "char literals for brace and quote",
			body:    `    "#{[?}, ?{, ?"] ++ SharedLib.Deep.chars(x)}"`,
			wantRef: "SharedLib.Deep.chars",
		},
		{
			name:    "closing brace inside a nested string",
			body:    `    "#{SharedLib.Deep.brace("}")}"`,
			wantRef: "SharedLib.Deep.brace",
		},
		{
			name: "heredoc inside an interpolation",
			body: `    "#{SharedLib.Deep.hd("""
    inner #{SharedLib.Deep.inner(x)}
    """)}"`,
			wantRef: "SharedLib.Deep.inner",
		},
		{
			name:    "sigil delimited by braces",
			body:    `    "#{~s{a#{SharedLib.Deep.sbrace(x)}b}}"`,
			wantRef: "SharedLib.Deep.sbrace",
		},
		{
			name:    "raw sigil stays raw",
			body:    `    SharedLib.Deep.raw(~S"#{SharedLib.Ghost.call()}", x)`,
			wantRef: "SharedLib.Deep.raw",
			absent:  "SharedLib.Ghost",
		},
		{
			name:    "fn and end deep inside",
			body:    `    "a#{"b#{Enum.map([x], fn i -> SharedLib.Deep.fnend(i) end)}"}"`,
			wantRef: "SharedLib.Deep.fnend",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := "defmodule MyApp.Edge do\n  def probe(x) do\n" + tc.body +
				"\n  end\n\n  def sentinel(y), do: SharedLib.Sentinel.mark(y)\nend\n"
			defs, refs, err := ParseText("/tmp/edge.ex", src)
			if err != nil {
				t.Fatal(err)
			}

			seen := map[string]bool{}
			for _, r := range refs {
				seen[r.Module+"."+r.Function] = true
				if tc.absent != "" && r.Module == tc.absent {
					t.Errorf("raw text produced a reference: %+v", r)
				}
			}
			if !seen[tc.wantRef] {
				t.Errorf("missing %s; got %+v", tc.wantRef, refs)
			}

			// The interpolation must end where Elixir ends it: everything
			// after it is still code.
			if !seen["SharedLib.Sentinel.mark"] {
				t.Errorf("the call after the interpolation was swallowed; got %+v", refs)
			}
			sentinel := false
			for _, d := range defs {
				if d.Function == "sentinel" {
					sentinel = true
					if d.Module != "MyApp.Edge" {
						t.Errorf("sentinel/1 attributed to %q, want MyApp.Edge", d.Module)
					}
				}
			}
			if !sentinel {
				t.Errorf("the definition after the interpolation was swallowed; got %+v", defs)
			}
		})
	}
}

// A multi-line interpolation must report the line the code is actually on,
// including inside a heredoc nested in one, or every jump lands in the wrong
// place.
func TestParseText_InterpolationLineNumbers(t *testing.T) {
	src := `defmodule MyApp.Lines do
  def heredoc_in_interp(x) do
    "#{SharedLib.Deep.hd("""
    inner #{SharedLib.Deep.inner(x)}
    """)}"
  end

  def multiline_call(x) do
    "#{SharedLib.Deep.multi(
      x,
      "arg #{SharedLib.Deep.arg(x)}"
    )}"
  end
end
`
	_, refs, err := ParseText("/tmp/lines.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{
		"SharedLib.Deep.hd":    3,
		"SharedLib.Deep.inner": 4,
		"SharedLib.Deep.multi": 9,
		"SharedLib.Deep.arg":   11,
	}
	got := map[string]int{}
	for _, r := range refs {
		got[r.Module+"."+r.Function] = r.Line
	}
	for name, line := range want {
		if got[name] != line {
			t.Errorf("%s on line %d, want %d", name, got[name], line)
		}
	}
}

// TestHeredocLineContinuationClosesHeredoc covers a backslash line
// continuation inside a heredoc. The backslash removes the newline from the
// heredoc's content, but the line it ends is still a line: a closing """ on
// the next line closes the heredoc as usual.
//
// The scanner used to consume the escaped newline and carry straight on
// without testing the next line for the delimiter, so the heredoc never
// closed and the rest of the file was scanned as string content. Every
// definition and reference below it was silently missing from the index —
// the same failure as the `#{flag?}` and comment-in-interpolation bugs, with
// a different trigger.
func TestHeredocLineContinuationClosesHeredoc(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"continuation with interpolation", "    moved from #{a} to #{b} \\\n    and the #{b} update follows.\\\n"},
		{"continuation without interpolation", "    moved from a to b \\\n    and the update follows.\\\n"},
		{"continuation on the last content line", "    one line only \\\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := "defmodule MyApp.Worker do\n" +
				"  def run do\n" +
				"    log(\"\"\"\n" + tt.body + "    \"\"\")\n" +
				"  end\n\n" +
				"  defp helper, do: :ok\n" +
				"  defp other_helper, do: :ok\n" +
				"end\n"

			dir := t.TempDir()
			path := filepath.Join(dir, "worker.ex")
			if err := os.WriteFile(path, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
			defs, _, err := ParseFile(path)
			if err != nil {
				t.Fatal(err)
			}

			found := make(map[string]bool, len(defs))
			for _, d := range defs {
				found[d.Function] = true
			}
			for _, want := range []string{"run", "helper", "other_helper"} {
				if !found[want] {
					t.Errorf("%s missing from the index — the heredoc swallowed the rest of the file (got %v)", want, found)
				}
			}
		})
	}
}

// git worktree move renames a worktree and then writes its .git file again in
// place, so for a moment the file is empty. Both walkers skip such a
// directory, as the watchers do, rather than index a worktree on the move.
func TestWalkAndCollectSkipUnsettledGitFile(t *testing.T) {
	app := t.TempDir()
	for path, content := range map[string]string{
		filepath.Join(app, "lib", "app.ex"):              "defmodule App do\nend\n",
		filepath.Join(app, "moving", "lib", "moving.ex"): "defmodule Moving do\nend\n",
		filepath.Join(app, "moving", ".git"):             "",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{filepath.Join(app, "lib", "app.ex")}
	walked, collected := walkedAndCollected(t, app)
	if !reflect.DeepEqual(walked, want) || !reflect.DeepEqual(collected, want) {
		t.Errorf("Walk = %v, Collect = %v; want %v", walked, collected, want)
	}
}

// GitFile tells each kind of .git entry apart, from one read of the file.
func TestGitFileStates(t *testing.T) {
	app, wt, _ := gitRepoWithNestedWorktree(t)
	write := func(dir, content string) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	if err := os.MkdirAll(filepath.Join(app, ".git", "modules", "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		dir  string
		want GitFileState
	}{
		{"repository root (.git directory)", app, NoGitFile},
		{"no .git", filepath.Join(app, "lib"), NoGitFile},
		{"linked worktree", wt, WorktreeGitFile},
		{"submodule", write(filepath.Join(app, "deps", "shared"), "gitdir: ../../.git/modules/shared\n"), PlainGitFile},
		{"empty .git file", write(filepath.Join(app, "moving"), ""), UnsettledGitFile},
		{"not a gitdir line", write(filepath.Join(app, "odd"), "something else\n"), UnsettledGitFile},
		{"symlinked .git", symlinkedGit(t, app), NoGitFile},
	} {
		if got := GitFile(tc.dir); got != tc.want {
			t.Errorf("%s: GitFile = %v, want %v", tc.name, got, tc.want)
		}
		entries, err := os.ReadDir(tc.dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := GitFileFromEntries(tc.dir, entries); got != tc.want {
			t.Errorf("%s: GitFileFromEntries = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// git 2.48 and later rename a worktree on `git worktree move` and then write
// its .git file again in place: a reader can find it empty, and a moment later
// complete. One classification must use one read, so that it cannot see the
// empty file for one question and the complete file for the next, and then
// answer that a worktree is neither a worktree nor unsettled.
func TestGitFileReadsTheFileOnce(t *testing.T) {
	_, wt, _ := gitRepoWithNestedWorktree(t)
	content, err := os.ReadFile(filepath.Join(wt, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	previous := openGitFile
	t.Cleanup(func() { openGitFile = previous })
	openGitFile = func(string) (io.ReadCloser, error) {
		reads++
		if reads == 1 {
			return io.NopCloser(strings.NewReader("")), nil
		}
		return io.NopCloser(strings.NewReader(string(content))), nil
	}
	if got := GitFile(wt); got != UnsettledGitFile || reads != 1 {
		t.Errorf("GitFile = %v after %d reads, want %v after one read", got, reads, UnsettledGitFile)
	}
	reads = 0
	entries, err := os.ReadDir(wt)
	if err != nil {
		t.Fatal(err)
	}
	if got := GitFileFromEntries(wt, entries); got != UnsettledGitFile || reads != 1 {
		t.Errorf("GitFileFromEntries = %v after %d reads, want %v after one read", got, reads, UnsettledGitFile)
	}
}

// symlinkedGit makes a directory whose .git is a symlink to an empty file.
func symlinkedGit(t *testing.T, app string) string {
	t.Helper()
	dir := filepath.Join(app, "linked")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(app, "empty-gitfile")
	if err := os.WriteFile(target, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	return dir
}

// defstruct defines __struct__/0 and __struct__/1; defexception defines them
// too (its __exception__ is a key of the struct, not a function). The index
// had only __struct__/0, so a lookup of __struct__/1 found nothing without a
// compiled module.
func TestParseFile_StructDefinesBothArities(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Point do
  defstruct [:x, :y]
end

defmodule MyApp.Failure do
  defexception [:message]
end
`)
	defs, _, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, d := range defs {
		if d.Function != "" {
			got[fmt.Sprintf("%s.%s/%d", d.Module, d.Function, d.Arity)] = d.Kind + ":" + d.Params
		}
	}
	want := map[string]string{
		"MyApp.Point.__struct__/0":   "defstruct:",
		"MyApp.Point.__struct__/1":   "defstruct:kv",
		"MyApp.Failure.__struct__/0": "defexception:",
		"MyApp.Failure.__struct__/1": "defexception:kv",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
	if _, ok := got["MyApp.Failure.__exception__/0"]; ok {
		t.Error("__exception__ is a key of the exception struct, not a function")
	}
}

// `@behaviour Relation` after `alias Ecto.Changeset.Relation` names the full
// module: a rename of a callback family finds the implementation through it.
func TestBehaviourRefResolvesAlias(t *testing.T) {
	_, refs, err := ParseText("/x.ex", "defmodule MyApp.Embedded do\n  alias __MODULE__\n  alias MyApp.Changeset.Relation\n  @behaviour Relation\nend\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range refs {
		if r.Kind == "behaviour" {
			if r.Module != "MyApp.Changeset.Relation" {
				t.Fatalf("behaviour ref = %q, want MyApp.Changeset.Relation", r.Module)
			}
			return
		}
	}
	t.Fatal("no behaviour ref")
}

func TestParseFile_DefimplForIsAReference(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.Outer do
  alias MyApp.Things.Box

  defimpl Inspect, for: Box do
    def inspect(_, _), do: "box"
  end
end

defimpl String.Chars, for: [MyApp.A, MyApp.B] do
  def to_string(_), do: ""
end
`)
	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"MyApp.Things.Box": 4, "MyApp.A": 9, "MyApp.B": 9}
	for _, r := range refs {
		if line, ok := want[r.Module]; ok && r.Line == line {
			delete(want, r.Module)
		}
	}
	if len(want) > 0 {
		t.Errorf("missing defimpl for: references %v in %+v", want, refs)
	}
}

// @derive names protocols that the module implements: one, a tuple with
// options, or a list of both. Modules in the options are not protocols, and a
// @derive in a quote derives for the caller, not for the macro's module.
func TestParseFile_DeriveReferences(t *testing.T) {
	path := writeTempFile(t, `defmodule MyApp.One do
  alias MyApp.Proto
  @derive Proto
  defstruct [:a]
end

defmodule MyApp.Tuple do
  @derive {Jason.Encoder, only: [:a]}
  defstruct [:a, :b]
end

defmodule MyApp.List do
  @derive [Inspect, {Jason.Encoder, except: [:b]}, {MyApp.Other, key: MyApp.NotAProtocol}]
  defstruct [:a, :b]
end

defmodule MyApp.Parens do
  @derive(MyApp.Proto)
  defstruct [:a]
end

defmodule MyApp.Multi do
  @derive [
    MyApp.Proto,
    {Jason.Encoder, only: [:a]}
  ]
  defstruct [:a]
end

defmodule MyApp.Using do
  defmacro __using__(_opts) do
    quote do
      @derive MyApp.Proto
    end
  end
end
`)
	_, refs, err := ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range refs {
		if r.Kind == "derive" {
			got = append(got, fmt.Sprintf("%s<-%s@%d", r.Module, r.Function, r.Line))
		}
	}
	want := []string{
		"MyApp.Proto<-MyApp.One@3",
		"Jason.Encoder<-MyApp.Tuple@8",
		"Inspect<-MyApp.List@13",
		"Jason.Encoder<-MyApp.List@13",
		"MyApp.Other<-MyApp.List@13",
		"MyApp.Proto<-MyApp.Parens@18",
		"MyApp.Proto<-MyApp.Multi@23",
		"Jason.Encoder<-MyApp.Multi@23",
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("derive refs:\n got %v\nwant %v", got, want)
	}
}

// A `use` in the quote of a macro runs in the module that calls the macro:
// its ref has its own kind, and the macro's module does not use the module.
// A `use` in a __using__ quote stays a use: the use chain follows it.
func TestParseText_QuotedUse(t *testing.T) {
	_, refs, err := ParseText("x.ex", `defmodule MyApp.Macros do
  defmacro my_schema do
    quote do
      use MyApp.Base
    end
  end

  defmacro __using__(_) do
    quote do
      use MyApp.Other
    end
  end
end
`)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, r := range refs {
		if r.Function == "" {
			kinds[r.Module] = r.Kind
		}
	}
	if kinds["MyApp.Base"] != "quoted_use" {
		t.Errorf("use in a macro quote: kind %q, want quoted_use", kinds["MyApp.Base"])
	}
	if kinds["MyApp.Other"] != "use" {
		t.Errorf("use in a __using__ quote: kind %q, want use", kinds["MyApp.Other"])
	}
}

// A nested module is an alias in the module around it, so `Alpha.foo` there
// calls Outer.Alpha.foo. A defimpl protocol name is resolved through the
// aliases and is not nested under the module around it.
func TestParseText_NestedModuleAliasAndDefimplName(t *testing.T) {
	src := `defmodule MyApp do
  defmodule Alpha do
    def foo(x), do: x
    def inside, do: Alpha.foo(0)
  end

  def go, do: Alpha.foo(1)

  defprotocol Proto do
    def run(x)
  end

  defimpl Proto, for: Atom do
    def run(_), do: :impl
  end

  defmodule User do
    defstruct []

    defimpl Inspect, for: __MODULE__ do
      def inspect(_, _), do: "user"
    end
  end
end

defmodule Other do
  def go, do: Alpha.foo(2)
end
`
	defs, refs, err := ParseText("/x.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	gotRefs := map[string]bool{}
	for _, r := range refs {
		gotRefs[fmt.Sprintf("%s.%s:%d", r.Module, r.Function, r.Line)] = true
	}
	for _, want := range []string{"MyApp.Alpha.foo:4", "MyApp.Alpha.foo:7", "Alpha.foo:27"} {
		if !gotRefs[want] {
			t.Errorf("missing ref %s; got %v", want, gotRefs)
		}
	}
	gotDefs := map[string]bool{}
	for _, d := range defs {
		gotDefs[fmt.Sprintf("%s.%s:%s:%d", d.Module, d.Function, d.Kind, d.Line)] = true
	}
	for _, want := range []string{"MyApp.Proto.:defimpl:13", "MyApp.Proto.run:def:14", "Inspect.:defimpl:20", "Inspect.inspect:def:21"} {
		if !gotDefs[want] {
			t.Errorf("missing def %s; got %v", want, gotDefs)
		}
	}
}

// An alias or import in a function body ends with the function regardless of
// how its head wraps across lines.
func TestParseText_FunctionScopedAliasAndImport(t *testing.T) {
	for _, tc := range []struct{ name, head string }{
		{"single line", "def a(value) do"},
		{"comment after when", "def a(value)\n      when # guard\n        is_atom(value) do"},
		{"split guard", "def a(value) when is_integer(value) and\n        value >= 0 do"},
		{"split do", "def a(value)\n      do"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := `defmodule MyApp.User do
  alias MyApp.Outer

  ` + tc.head + `
    alias MyApp.Deep.Thing
    import MyApp.Helpers
    Thing.run()
    helper(1)
  end

  def b do
    Thing.run()
    helper(2)
    Outer.go()
  end
end
`
			_, refs, err := ParseText("/x.ex", src)
			if err != nil {
				t.Fatal(err)
			}
			extra := strings.Count(tc.head, "\n")
			got := map[string]bool{}
			for _, r := range refs {
				if r.Line > 4+extra && r.Function != "" {
					got[fmt.Sprintf("%s.%s:%d", r.Module, r.Function, r.Line-extra)] = true
				}
			}
			want := map[string]bool{"MyApp.Deep.Thing.run:7": true, "MyApp.Helpers.helper:8": true, "Thing.run:12": true, "MyApp.Outer.go:14": true}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("normalized references = %v, want %v", got, want)
			}
		})
	}
}

func TestParseText_SplitInlineQuote(t *testing.T) {
	src := `defmodule MyApp.Provider do
  defmacro build(options)
      when is_list(options),
      do:
        quote do
          def injected, do: :ok
        end

  def ordinary, do: :ok
end
`
	defs, _, err := ParseText("/x.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range defs {
		if d.Function != "" {
			names = append(names, d.Function)
		}
	}
	if !reflect.DeepEqual(names, []string{"build", "ordinary"}) {
		t.Errorf("module functions = %v, want [build ordinary]", names)
	}
}

func TestParseText_InlineModuleDoesNotOwnFollowingBlock(t *testing.T) {
	source := `defmodule MyApp.Outer do
  defmodule Inner, do: :ok
  if true do
    def enabled, do: :ok
  end
end
`
	defs, _, err := ParseText("/x.ex", source)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range defs {
		if d.Function == "enabled" && d.Module == "MyApp.Outer" {
			return
		}
	}
	t.Errorf("missing MyApp.Outer.enabled/0 in %v", defs)
}

// TestNestedModuleName follows Elixir: a nested defmodule is always nested and
// aliases its first segment, except __MODULE__.Sub and Elixir.Name.
func TestNestedModuleName(t *testing.T) {
	tests := []struct{ raw, current, name, short, full string }{
		{"Alpha", "", "Alpha", "", ""},
		{"MyApp.Alpha", "", "MyApp.Alpha", "", ""},
		{"Alpha", "Outer", "Outer.Alpha", "Alpha", "Outer.Alpha"},
		{"Deep.Inner", "Outer", "Outer.Deep.Inner", "Deep", "Outer.Deep"},
		{"MyApp.Fake", "MyApp.FooTest", "MyApp.FooTest.MyApp.Fake", "MyApp", "MyApp.FooTest.MyApp"},
		{"__MODULE__.Self", "Outer", "Outer.Self", "", ""},
		{"Elixir.Absolute", "Outer", "Absolute", "", ""},
	}
	for _, tt := range tests {
		name, short, full := NestedModuleName(tt.raw, tt.current)
		if name != tt.name || short != tt.short || full != tt.full {
			t.Errorf("NestedModuleName(%q, %q) = %q, %q, %q; want %q, %q, %q", tt.raw, tt.current, name, short, full, tt.name, tt.short, tt.full)
		}
	}
}

func TestParseText_DottedNestedModule(t *testing.T) {
	src := `defmodule Outer do
  defmodule Deep.Inner do
    def foo, do: :inner
    def self_call, do: Deep.Inner.foo()
  end

  defmodule __MODULE__.Self do
    def bar, do: :self
  end

  defmodule Elixir.Absolute do
    def baz, do: :absolute
  end

  def go, do: {Deep.Inner.foo(), Self.bar()}
end

defmodule Outer.Later do
  def go, do: Deep.Inner.foo()
end
`
	defs, refs, err := ParseText("/x.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	gotDefs := map[string]bool{}
	for _, d := range defs {
		gotDefs[d.Module+"."+d.Function] = true
	}
	for _, want := range []string{"Outer.Deep.Inner.foo", "Outer.Self.bar", "Absolute.baz"} {
		if !gotDefs[want] {
			t.Errorf("missing def %s; got %v", want, gotDefs)
		}
	}
	gotRefs := map[string]bool{}
	for _, r := range refs {
		gotRefs[fmt.Sprintf("%s.%s:%d", r.Module, r.Function, r.Line)] = true
	}
	for _, want := range []string{"Outer.Deep.Inner.foo:4", "Outer.Deep.Inner.foo:15", "Deep.Inner.foo:19"} {
		if !gotRefs[want] {
			t.Errorf("missing ref %s; got %v", want, gotRefs)
		}
	}
}

// TestParseText_ReferenceArity: each call ref carries its arity, also when a
// pipe or a capture is before a qualifier, and inside #{}; -1 when it
// cannot be read.
func TestParseText_ReferenceArity(t *testing.T) {
	src := `defmodule A do
  import Q, only: [from: 2, where: 3]

  def a(s, list) do
    s |> Base.decode64!()
    Enum.map(list, &Atom.to_string/1)
    "#{Scopes.w()} #{Scopes.w(1, 2)}"
    "#{s |> Mod.Sub.f(1)}"
    "#{"#{Deep.g(1)}"}"
    s |> Mod.Sub.f(1)
    __MODULE__.g(1, 2)
    "#{__MODULE__.h()}"
    {MapSet.new(), MapSet.new([1])}
    Q.go do
      :ok
    end
  end
end
`
	_, refs, err := ParseText("/x.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range refs {
		if r.Function != "" {
			got[fmt.Sprintf("%s.%s/%d:%d", r.Module, r.Function, r.Arity, r.Line)] = true
		}
	}
	for _, want := range []string{
		"Q.from/2:2", "Q.where/3:2",
		"Base.decode64!/1:5", "Atom.to_string/1:6", "Enum.map/2:6",
		"Scopes.w/0:7", "Scopes.w/2:7", "Mod.Sub.f/2:8", "Deep.g/1:9",
		"Mod.Sub.f/2:10", "A.g/2:11", "A.h/0:12",
		"MapSet.new/0:13", "MapSet.new/1:13", "Q.go/1:14",
	} {
		if !got[want] {
			t.Errorf("missing %s; got %v", want, got)
		}
	}
}

// Trailing keyword pairs in a head are one parameter, as in a call.
func TestParseText_KeywordHeadArity(t *testing.T) {
	defs, _, err := ParseText("/x.ex", "defmodule K do\n  def f(a, b: 1, c: 2), do: a\n  def g(b: 1), do: 1\n  def h(a, opts \\\\ [b: 1]), do: {a, opts}\n  def k(\n        a,\n        b: 1,\n      ), do: a\nend\n")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, d := range defs {
		if d.Function != "" {
			got[fmt.Sprintf("%s/%d", d.Function, d.Arity)] = true
		}
	}
	for _, want := range []string{"f/2", "g/1", "h/1", "h/2", "k/2"} {
		if !got[want] {
			t.Errorf("missing %s; got %v", want, got)
		}
	}
	if got["f/3"] {
		t.Errorf("f(a, b: 1, c: 2) indexed as f/3; got %v", got)
	}
}

// The commas of a default `fn ... end` or `do ... end` are not between
// parameters.
func TestParseText_DefaultWithBlockArity(t *testing.T) {
	defs, _, err := ParseText("/x.ex", "defmodule K do\n  def f(a, sorter \\\\ fn x, y -> x <= y end), do: {a, sorter}\n  def g(a, b \\\\ if(true, do: 1, else: 2), c \\\\ if true do 1 else 2 end), do: {a, b, c}\n  def h(list, fun \\\\ fn\n        x, y -> {x, y}\n      end), do: {list, fun}\nend\n")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, d := range defs {
		if d.Function != "" {
			got[fmt.Sprintf("%s/%d", d.Function, d.Arity)] = true
		}
	}
	want := []string{"f/1", "f/2", "g/1", "g/2", "g/3", "h/1", "h/2"}
	for _, w := range want {
		if !got[w] {
			t.Errorf("missing %s; got %v", w, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %v, want only %v", got, want)
	}
}

func TestCompilerDeclarationAritiesAndInlineModules(t *testing.T) {
	defs, _, err := ParseText("worker.ex", `defmodule MyApp.Worker do
  def sum left, right do
    left + right
  end
  def transform value, opts \\ [] do
    {value, opts}
  end
  defmodule Inner, do: (def value(), do: 1; def other(), do: 2)
  defdelegate ready, to: MyApp.Service
  def after_inner(), do: :ok
end`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range defs {
		if d.Function != "" {
			got = append(got, fmt.Sprintf("%s.%s/%d", d.Module, d.Function, d.Arity))
		}
	}
	want := []string{"MyApp.Worker.sum/2", "MyApp.Worker.transform/1", "MyApp.Worker.transform/2", "MyApp.Worker.Inner.value/0", "MyApp.Worker.Inner.other/0", "MyApp.Worker.ready/0", "MyApp.Worker.after_inner/0"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("indexed functions = %v, want %v", got, want)
	}
}

func TestParseTextPartialInlineModule(t *testing.T) {
	const source = "defmodule MyApp.Worker, do: (\n  def\n    value(x), do: x\n)"
	for end := 0; end <= len(source); end++ {
		if _, _, err := ParseText("worker.ex", source[:end]); err != nil {
			t.Fatalf("at byte %d: %v", end, err)
		}
	}
}

func TestAlternativeDefinitionHeads(t *testing.T) {
	defs, _, err := ParseText("sample.ex", `defmodule MyApp.Worker do
  def left ~>> right, do: left + right
  def(sum(a, b), do: a + b)
  def unquote(:fixed)(x), do: x
end`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range defs {
		if d.Function != "" {
			got = append(got, fmt.Sprintf("%s/%d", d.Function, d.Arity))
		}
	}
	if !reflect.DeepEqual(got, []string{"~>>/2", "sum/2", "fixed/1"}) {
		t.Errorf("indexed definitions = %v", got)
	}
}

func TestSplitRemoteCallArity(t *testing.T) {
	defs, refs, err := ParseText("sample.ex", `defmodule MyApp.Worker do
  def format(value), do: value |> MyApp.Target
    .format()
end`)
	if err != nil || len(defs) != 2 {
		t.Fatalf("defs=%v err=%v", defs, err)
	}
	for _, r := range refs {
		if r.Module == "MyApp.Target" && r.Function == "format" && r.Arity == 1 && r.Line == 3 {
			return
		}
	}
	t.Fatalf("missing piped format/1 on line 3: %+v", refs)
}

func TestSplitRemoteCallReferences(t *testing.T) {
	_, refs, err := ParseText("worker.ex", `defmodule MyApp.Worker do
  import MyApp.Helpers
  def run(x), do: MyApp.Target.
    format(x)
  def other(x) do
    x |> MyApp.Target
      .format()
  end
  def wrapped(x), do: x |> MyApp. # continued
    Target.
    format()
  def capture do
    &MyApp
      .Target.format/1
  end
end`)
	if err != nil {
		t.Fatal(err)
	}
	var got []Reference
	for _, r := range refs {
		if r.Kind == "call" {
			got = append(got, r)
		}
	}
	want := []Reference{
		{Module: "MyApp.Target", Line: 3, FilePath: "worker.ex", Kind: "call"},
		{Module: "MyApp.Target", Function: "format", Arity: 1, Line: 4, FilePath: "worker.ex", Kind: "call"},
		{Module: "MyApp.Target", Line: 6, FilePath: "worker.ex", Kind: "call"},
		{Module: "MyApp.Target", Function: "format", Arity: 1, Line: 7, FilePath: "worker.ex", Kind: "call"},
		{Module: "MyApp.Target", Line: 9, FilePath: "worker.ex", Kind: "call"},
		{Module: "MyApp.Target", Function: "format", Arity: 1, Line: 11, FilePath: "worker.ex", Kind: "call"},
		{Module: "MyApp.Target", Line: 13, FilePath: "worker.ex", Kind: "call"},
		{Module: "MyApp.Target", Function: "format", Arity: 1, Line: 14, FilePath: "worker.ex", Kind: "call"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("calls = %+v, want %+v", got, want)
	}
}

func TestQuoteDoesNotDeclareProviderMembers(t *testing.T) {
	for _, tc := range []struct{ name, open, close string }{
		{"module attribute", "  @template quote do", "  end"},
		{"inline quote in macro", "  defmacro build, do: quote(do: (", "  ))"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := "defmodule MyApp.Provider do\n" + tc.open + `
    use MyApp.Hidden
    defmacro __using__(_), do: :hidden
    def injected(), do: :hidden
` + tc.close + `
  defmacro __using__(_), do: :outer
  def ordinary(), do: :ok
end`
			defs, refs, err := ParseText("provider.ex", src)
			if err != nil {
				t.Fatal(err)
			}
			var lines []int
			for _, def := range defs {
				if def.Function != "" && def.Function != "build" {
					lines = append(lines, def.Line)
				}
			}
			if !reflect.DeepEqual(lines, []int{7, 8}) {
				t.Errorf("provider member lines = %v, want [7 8]", lines)
			}
			for _, ref := range refs {
				if ref.Kind == "use" && ref.Module == "MyApp.Hidden" {
					t.Error("quoted use leaked into provider")
				}
			}
		})
	}
}

func TestQuoteRestoresProviderScope(t *testing.T) {
	const src = `defmodule MyApp.Provider do
  alias MyApp.Shared, as: Service
  defmacro __using__(_) do
    quote do
      use MyApp.Hidden
      alias MyApp.Hidden, as: Service
      Service.run()
    end
  end
  def call do
    Service.run()
    helper()
  end
end`
	_, refs, err := ParseText("provider.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, ref := range refs {
		if ref.Function == "run" || ref.Function == "helper" {
			calls = append(calls, ref.Module+"."+ref.Function)
		}
	}
	if !reflect.DeepEqual(calls, []string{"MyApp.Hidden.run", "MyApp.Shared.run"}) {
		t.Errorf("calls = %v", calls)
	}
}

func TestUnfinishedInlineQuote(t *testing.T) {
	for _, ending := range []string{"\nend\n", "\n"} {
		src := `defmodule MyApp.Provider do
  defmacro build, do: quote do: (
    def generated, do: :hidden

  def ordinary, do: :ok
  defmacro __using__(_), do: :ok` + ending
		defs, _, err := ParseText("provider.ex", src)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, d := range defs {
			if d.Function != "" {
				names = append(names, d.Function)
			}
		}
		if !reflect.DeepEqual(names, []string{"build", "ordinary", "__using__"}) {
			t.Errorf("ending %q: provider functions = %v", ending, names)
		}
	}
}

func TestQuoteUnquoteProviderCalls(t *testing.T) {
	const src = `defmodule MyApp.Provider do
  def a, do: quote(bind_quoted: [x: 1], unquote: true, do: unquote(__MODULE__.handle()))
  def b, do: quote(unquote: true, bind_quoted: [x: 1], do: "#{unquote(__MODULE__.handle())}")
  def c, do: quote([{:bind_quoted, [x: 1]}, {:unquote, true}], do: unquote(__MODULE__.handle()))
  def d, do: quote(do: unquote(__MODULE__.handle()), unquote: false)
  def e, do: quote(do: "#{quote(do: "#{unquote(__MODULE__.handle())}")}")
  def f, do: quote(do: unquote(quote(do: "#{unquote(__MODULE__.handle())}")))
  def g, do: quote(do: unquote("#{quote(do: __MODULE__.handle())}"))
  def h, do: quote(bind_quoted: [x: [unquote: true]], do: unquote(__MODULE__.handle()))
end`
	_, refs, err := ParseText("provider.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	var lines []int
	for _, r := range refs {
		if r.Module == "MyApp.Provider" && r.Function == "handle" {
			lines = append(lines, r.Line)
		}
	}
	if want := []int{2, 3, 4, 7}; !reflect.DeepEqual(lines, want) {
		t.Errorf("provider handle calls = %v, want %v", lines, want)
	}
}

func TestInlineQuoteHeredocSelfCall(t *testing.T) {
	const src = `defmodule MyApp.Provider do
  defmacro build do
    quote do: """
    #{__MODULE__.handle()}
    """
  end
  def message, do: "#{__MODULE__.handle()}"
end`
	_, refs, err := ParseText("provider.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	var lines []int
	for _, r := range refs {
		if r.Module == "MyApp.Provider" && r.Function == "handle" {
			lines = append(lines, r.Line)
		}
	}
	if !reflect.DeepEqual(lines, []int{7}) {
		t.Errorf("provider handle calls = %v, want [7]", lines)
	}
}
