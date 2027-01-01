package parser

import (
	"fmt"
	"testing"
)

// TestParseText_ImportedCalls checks which unqualified calls are recorded as
// calls of an imported module: they obey only: and except:, a call of a
// name and arity that the module defines is its own, and calls on a def
// line, in a script, and the keys of an only: list are recorded.
func TestParseText_ImportedCalls(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		want    []string // "Module.function:line:kind"
		notWant []string
	}{
		{
			name: "a grouped conditional restores the enclosing imports",
			src: `defmodule MyApp.Worker do
  import SharedLib.One
  def run(x) do
    if x, do: (
      import SharedLib.One, only: []
      import SharedLib.Two
      decorate(1)
    )
    decorate(2)
  end
end`,
			want:    []string{"SharedLib.Two.decorate:7:bare", "SharedLib.One.decorate:9:bare"},
			notWant: []string{"SharedLib.One.decorate:7:bare", "SharedLib.Two.decorate:9:bare"},
		},
		{
			name: "the first directive of a grouped inline body stays in the function",
			src: `defmodule MyApp.Worker do
  import SharedLib.One
  def first(x), do: (import SharedLib.One, only: []; import SharedLib.Two; run(x))
  def second(x), do: run(x)
end`,
			want:    []string{"SharedLib.Two.run:3:bare", "SharedLib.One.run:4:bare"},
			notWant: []string{"SharedLib.One.run:3:bare", "SharedLib.Two.run:4:bare"},
		},
		{
			name: "local use preserves the direct import and its filter",
			src: `defmodule MyApp.Worker do
  alias SharedLib.Tools, as: T
  import T, only: [tag: 1]
  def run(x) do
    use SharedLib.Tools
    {tag(x), extra(x)}
    import T, except: [tag: 1]
    {tag(x), extra(x)}
  end
  def next(x), do: tag(x)
end`,
			want: []string{
				"SharedLib.Tools.tag:6:bare", "SharedLib.Tools.tag:6:via_use", "SharedLib.Tools.extra:6:via_use",
				"SharedLib.Tools.tag:8:via_use", "SharedLib.Tools.extra:8:via_use", "SharedLib.Tools.tag:10:bare",
			},
			notWant: []string{
				"SharedLib.Tools.extra:6:bare", "SharedLib.Tools.tag:8:bare", "SharedLib.Tools.extra:8:bare",
				"SharedLib.Tools.tag:10:via_use",
			},
		},
		{
			name: "local import preserves use of the same module",
			src: `defmodule MyApp.Worker do
  alias SharedLib.Tools, as: T
  use T
  def run(x), do: (import SharedLib.Tools, only: :functions; tag(x))
  def next(x), do: tag(x)
end`,
			want:    []string{"SharedLib.Tools.tag:4:bare:functions", "SharedLib.Tools.tag:4:via_use", "SharedLib.Tools.tag:5:via_use"},
			notWant: []string{"SharedLib.Tools.tag:5:bare:functions"},
		},
		{
			name: "an except narrows the previous import and only resets it",
			src: `defmodule MyApp.Worker do
  import SharedLib.One, only: [run: 1, run: 2]
  import SharedLib.One, except: [run: 1]
  def a(x), do: {run(x), other(x)}
  def b(x), do: run(x, x)
  import SharedLib.One, only: [other: 1]
  def c(x), do: other(x)
end`,
			want:    []string{"SharedLib.One.run:5:bare", "SharedLib.One.other:7:bare"},
			notWant: []string{"SharedLib.One.run:4:bare", "SharedLib.One.other:4:bare"},
		},
		{
			name: "same-line imports have disjoint options",
			src: `defmodule MyApp.Worker do
  import SharedLib.One, only: [run: 1]; import SharedLib.Two, only: [other: 1]
  def test(x), do: {run(x), other(x)}
end`,
			want:    []string{"SharedLib.One.run:3:bare", "SharedLib.Two.other:3:bare"},
			notWant: []string{"SharedLib.One.other:2:import_only", "SharedLib.One.other:3:bare"},
		},
		{
			name: "block belongs to outer call after anonymous function argument",
			src: `defmodule MyApp.Worker do
  import SharedLib.Tools
  def run(value) do
    combine :ok, fn -> :foo end, value do
      :done
    end
  end
end`,
			want:    []string{"SharedLib.Tools.combine:4:bare"},
			notWant: []string{"SharedLib.Tools.value:4:bare"},
		},
		{
			name: "imported calls share pipe and signed argument syntax with local calls",
			src: `defmodule MyApp.Worker do
  import SharedLib.Tools, only: [decorate: 1]
  def wrapped(x), do: x |> ((decorate))
  def continued(x), do: x |>
    decorate
  def block do
    decorate -1
  end
  def capture, do: &(
    decorate/1
  )
  def no_call(decorate), do: decorate - 1
end`,
			want:    []string{"SharedLib.Tools.decorate:3:bare", "SharedLib.Tools.decorate:5:bare", "SharedLib.Tools.decorate:7:bare", "SharedLib.Tools.decorate:10:bare"},
			notWant: []string{"SharedLib.Tools.decorate:12:bare"},
		},
		{
			name: "filters distinguish arities of the same name",
			src: `defmodule MyApp.Worker do
  import SharedLib.One, only: [valid: 1, valid: 3]
  import SharedLib.Two, except: [valid: 1, valid: 3]
  def one(x), do: valid(x)
  def two(x), do: "#{valid(x, :ok)}"
  def three(x), do: x |> valid(1, 2)
end`,
			want:    []string{"SharedLib.One.valid:4:bare", "SharedLib.Two.valid:5:bare", "SharedLib.One.valid:6:bare"},
			notWant: []string{"SharedLib.Two.valid:4:bare", "SharedLib.One.valid:5:bare", "SharedLib.Two.valid:6:bare"},
		},
		{
			name: "imported and local calls in interpolations",
			src: `defmodule MyApp.Worker do
  import SharedLib.Tools, only: [format: 2]
  defp format(x), do: x
  def local(x), do: "#{format(x)}"
  def imported(x), do: "#{format(x, :tag)}"
  def remote(x), do: "#{Other.format(x, :tag)}"
  def variable(format), do: "#{format}"
end`,
			want:    []string{"SharedLib.Tools.format:5:bare"},
			notWant: []string{"SharedLib.Tools.format:4:bare", "SharedLib.Tools.format:6:bare", "SharedLib.Tools.format:7:bare"},
		},
		{
			name: "only list",
			src: `defmodule A do
  import Q, only: [from: 2]
  def a, do: from(x, y)
  def b(x) do
    where(x, y)
  end
end
`,
			want:    []string{"Q.from:2:import_only", "Q.from:3:bare"},
			notWant: []string{"Q.where:5:bare"},
		},
		{
			name: "call without parentheses",
			src: `defmodule A do
  import Q, only: [from: 2]
  def from(x), do: x

  def a do
    from :x
  end

  def b do
    from :x, :y
  end
end
`,
			want:    []string{"Q.from:2:import_only", "Q.from:10:bare"},
			notWant: []string{"Q.from:6:bare"},
		},
		{
			name: "call without parentheses inside an expression",
			src: `defmodule A do
  use S
  import Q

  def a(id) do
    value = fetch id
    {value, where :x, :y}
  end

  def b(x), do: x.fetch :z
end
`,
			want:    []string{"S.fetch:6:via_use", "Q.fetch:6:bare", "Q.where:7:bare"},
			notWant: []string{"S.fetch:10:via_use", "Q.fetch:10:bare"},
		},
		{
			name: "access on a variable and calls through a variable",
			src: `defmodule A do
  import Q

  def a(key, adapter, socket) do
    config[key]
    config [key]
    adapter.insert(1)
    socket.assigns.helper(2)
  end
end
`,
			want:    []string{"Q.config:6:bare"},
			notWant: []string{"Q.config:5:bare", "Q.insert:7:bare", "Q.helper:8:bare"},
		},
		{
			name: "arity of bitstring, piped, and def-line calls without parentheses",
			src: `defmodule A do
  import Q
  def pack(bin), do: bin
  def cast(a, b), do: {a, b}
  def a(x), do: pack(<<x, 1>>)
  def b(x), do: x |> cast :y
  def c(x), do: cast x
  def d(x), do: pack(<<x, 1>>, 2)
end
`,
			want:    []string{"Q.cast:7:bare", "Q.pack:8:bare"},
			notWant: []string{"Q.pack:5:bare", "Q.cast:6:bare"},
		},
		{
			name: "only list over several lines",
			src: `defmodule A do
  import Q,
    only: [
      other: 1,
      from: 2
    ]

  def a, do: from(1, 2)
end
`,
			want: []string{"Q.other:4:import_only", "Q.from:5:import_only", "Q.from:8:bare"},
		},
		{
			name: "except list",
			src: `defmodule A do
  import Q, except: [from: 2]
  def a(x) do
    from(x, 1)
    where(x, 1)
  end
end
`,
			want:    []string{"Q.where:5:bare"},
			notWant: []string{"Q.from:2:import_only", "Q.from:4:bare"},
		},
		{
			name: "category imports keep their restriction until lookup",
			src: `defmodule A do
  import Q, only: :functions
  import M, only: :macros
  def a(x) do
    from(x, 1)
  end
end
`,
			want: []string{"Q.from:5:bare:functions", "M.from:5:bare:macros"},
		},
		{
			name: "a local function of the same arity is the module's own",
			src: `defmodule A do
  import Q
  def cast(attrs), do: attrs
  def a(attrs) do
    cast(attrs)
    attrs |> cast(:x, :y)
    cast(attrs, :x, :y)
    cast(attrs, a: 1, b: 2)
  end
end
`,
			// Line 8 is cast/2: the keyword pairs are one argument.
			want:    []string{"Q.cast:6:bare", "Q.cast:7:bare", "Q.cast:8:bare"},
			notWant: []string{"Q.cast:5:bare"},
		},
		{
			name: "an import in a quote reaches the quote only",
			src: `defmodule MyAppWeb do
  def controller do
    quote do
      import Plug.Conn
      def act(conn), do: put_status(conn, 1)
    end
  end

  def helper(x), do: put_status(x, 1)
end
`,
			want:    []string{"Plug.Conn.put_status:5:bare"},
			notWant: []string{"Plug.Conn.put_status:9:bare"},
		},
		{
			name: "a callback or a type of the name is not a local function",
			src: `defmodule A do
  import Q
  @callback foo(term) :: term
  @type bar :: term
  def run(x), do: {foo(x), bar()}
end
`,
			want: []string{"Q.foo:5:bare", "Q.bar:5:bare"},
		},
		{
			name: "a local function in another module of the file does not count",
			src: `defmodule A do
  import Q
  def a(x), do: cast(x)
end

defmodule B do
  def cast(x), do: x
end
`,
			want: []string{"Q.cast:3:bare"},
		},
		{
			name: "def line: one-line body, guard, and default argument",
			src: `defmodule A do
  import Q
  def a(x) when is_ok(x), do: cast(x, 1)
  def b(x \\ fallback()), do: x
end
`,
			want:    []string{"Q.cast:3:bare", "Q.is_ok:3:bare", "Q.fallback:4:bare"},
			notWant: []string{"Q.a:3:bare", "Q.b:4:bare"},
		},
		{
			name: "a call after an attribute read on the same line",
			src: `defmodule A do
  import Q
  def a(x) do
    check(@handler, from(x))
    Enum.reduce(@days, cast(x, 1), fn d, acc -> acc end)
  end
end
`,
			want: []string{"Q.check:4:bare", "Q.from:4:bare", "Q.cast:5:bare"},
		},
		{
			name: "captures",
			src: `defmodule A do
  import Q
  def cast(x), do: x
  def a, do: {&cast/3, &cast/1, &Q.other/1}
end
`,
			// cast/1 is the module's own; Q.other is a qualified call.
			want:    []string{"Q.cast:4:bare"},
			notWant: []string{"Q.cast/1"},
		},
		{
			name: "__MODULE__ calls",
			src: `defmodule A do
  def a(x), do: {__MODULE__.b(x), &__MODULE__.b/1, __MODULE__.Sub.c(x)}
  def b(x), do: x
end
`,
			want: []string{"A.b:2:call", "A.Sub.c:2:call"},
		},
		{
			name: "script without a module",
			src: `import Q

query = from(x in "t", select: x)
query |> where(true)
`,
			want: []string{"Q.from:3:bare", "Q.where:4:bare"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, refs, err := ParseText("test.ex", tt.src)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]bool{}
			for _, r := range refs {
				if r.Function != "" {
					got[fmt.Sprintf("%s.%s:%d:%s", r.Module, r.Function, r.Line, r.Kind)] = true
				}
			}
			for _, w := range tt.want {
				if !got[w] {
					t.Errorf("missing %s; got %v", w, got)
				}
			}
			for _, w := range tt.notWant {
				if got[w] {
					t.Errorf("unexpected %s", w)
				}
			}
		})
	}
}

func TestCallArity(t *testing.T) {
	tests := []struct {
		src  string
		want int
	}{
		{"f()", 0},
		{"f(a)", 1},
		{"f(a, b)", 2},
		{"f(a, b: 1, c: 2)", 2},
		{"f(a, [b, c], %{d: 1})", 3},
		{"x |> f(a)", 2},
		{"x |> f", 1},
		{"f(a) do\n :ok\nend", 2},
		{"case f(a) do\n _ -> :ok\nend", 1},
		{"outer :ok, fn -> :ok end, f do\n :ok\nend", -1},
		{"outer :ok, fn -> if ok do :ok end end, f(a) do\n :ok\nend", 1},
		{"x = Mod.f(a) do\n :ok\nend", 2},
		{"g(f(a)) do\n :ok\nend", 1},
		{"f(fn x -> x end, b)", 2},
		{"f(\n  a,\n  b\n)", 2},
		{"f a", 1},
		{"f a, b: 1", 2},
		{"f", -1},
		{"&f/3", 3},
		{"&((f/3))", 3},
		{"&(\n  f/3\n)", 3},
		{"x |> ((f))", 1},
		{"x |> ((Mod.f(a)))", 2},
		{"x |> ((f(a).value))", 1},
		{"x |> ((f(a))).()", 1},
		{"g(x |> f(a)).value", 2},
		{"&((f/3) + 1)", -1},
		{"f(a, <<b, c>>)", 2},
		{"f(<<b::size(8), c>>)", 1},
		{"f(a >>> 1, b <<< 2)", 2},
		{"x |> f a", 2},
		{"x |> f a, b", 3},
	}
	for _, tt := range tests {
		src := []byte(tt.src)
		tokens := TokenizeFull(src).Tokens
		pos := -1
		for i, tok := range tokens {
			if tok.Kind == TokIdent && TokenText(src, tok) == "f" {
				pos = i
				break
			}
		}
		if got := callArity(src, tokens, len(tokens), pos); got != tt.want {
			t.Errorf("callArity(%q) = %d, want %d", tt.src, got, tt.want)
		}
	}
}

func TestTupleImportOptions(t *testing.T) {
	const src = `defmodule MyApp.Worker do
  import SharedLib.One, only: [{:decorate, 1}]
  import SharedLib.Two, except: [
    {:decorate,
     1}
  ]
  def first(x), do: decorate(x)
  def second(x), do: decorate(x, :tag)
  def other(x), do: {:decorate, 1, x}
end
`
	_, refs, err := ParseText("worker.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range refs {
		if r.Function == "decorate" {
			got = append(got, fmt.Sprintf("%s/%d@%d:%s", r.Module, r.Arity, r.Line, r.Kind))
		}
	}
	if fmt.Sprint(got) != "[SharedLib.One/1@2:import_only SharedLib.One/1@7:bare SharedLib.Two/2@8:bare]" {
		t.Fatalf("tuple import sites: %v", got)
	}
}

func TestImportedCallsInAttributesAndStructs(t *testing.T) {
	const src = `defmodule MyApp.Worker do
  import SharedLib.Config
  @type default_limit() :: integer()
  @spec check(default_limit()) :: default_limit()
  @limit default_limit(5)
  defstruct limit: default_limit(2)
  def check(x), do: x + @limit
end
`
	_, refs, err := ParseText("worker.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range refs {
		if r.Function == "default_limit" {
			got = append(got, fmt.Sprintf("%s/%d@%d:%s", r.Module, r.Arity, r.Line, r.Kind))
		}
	}
	if fmt.Sprint(got) != "[SharedLib.Config/1@5:bare SharedLib.Config/1@6:bare]" {
		t.Fatalf("attr/struct imported calls = %v", got)
	}
}

func TestIsHeadNameTypeDeclarations(t *testing.T) {
	const src = `defmodule MyApp.Worker do
  @type status() :: :ok
  @typep internal() :: :ok
  @opaque token() :: binary()
end
`
	raw := []byte(src)
	toks := TokenizeFull(raw).Tokens
	for _, name := range []string{"status", "internal", "token"} {
		found := false
		for i, tok := range toks {
			if tok.Kind == TokIdent && TokenText(raw, tok) == name {
				found = true
				if !IsHeadName(toks, i) {
					t.Errorf("IsHeadName(%s) = false, want true", name)
				}
				if _, call := BareCall(raw, toks, i, true); call {
					t.Errorf("BareCall(%s) = true on type head, want false", name)
				}
			}
		}
		if !found {
			t.Fatalf("missing token %s", name)
		}
	}
}

func TestInterpTriviaUnquoteSelfModuleAndElixirPrefix(t *testing.T) {
	const src = `defmodule MyApp.User do
  defstruct email: "a@b.com"
  def email(), do: "fn"
end
defmodule SharedLib.One do
  def decorate(x), do: x
end
defmodule SharedLib.Base do
  import SharedLib.One
  alias MyApp.User, as: SharedLib
  def build(mod), do: Kernel.struct!(mod)
  def helper(x), do: x
  def render(u) do
    a = "#{build(User).email} #{%User{}.email} #{1..2 |> decorate()}"
    b = Elixir.SharedLib.One.decorate(u)
    {a, b}
  end
  defmacro __using__(_) do
    quote do
      def val(), do: {unquote(__MODULE__.helper(1)), "#{unquote(__MODULE__.helper(2))}", __MODULE__.caller_only(3)}
    end
  end
end
`
	_, refs, err := ParseText("worker.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, r := range refs {
		if r.Function != "" {
			calls = append(calls, fmt.Sprintf("%s.%s/%d@%d:%s", r.Module, r.Function, r.Arity, r.Line, r.Kind))
		}
	}
	want := []string{
		"Kernel.struct!/1@11:call",
		"SharedLib.One.decorate/1@14:bare",
		"SharedLib.One.decorate/1@15:call",
		"SharedLib.Base.helper/1@20:call",
	}
	if fmt.Sprint(calls) != fmt.Sprint(want) {
		t.Fatalf("got calls %v, want %v", calls, want)
	}
}

func TestInlineQuoteTrailingOptionsResolveCallerScope(t *testing.T) {
	const src = `defmodule SharedLib.Provider do
  def path(), do: "custom.ex"
  def line_no(), do: 42
  def a(), do: quote(file: __MODULE__.path(), do: __MODULE__.caller_only())
  def b(), do: quote(do: __MODULE__.caller_only(), file: __MODULE__.path(), line: __MODULE__.line_no())
end
`
	_, refs, err := ParseText("provider.ex", src)
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, r := range refs {
		if r.Function != "" {
			calls = append(calls, fmt.Sprintf("%s.%s/%d@%d:%s", r.Module, r.Function, r.Arity, r.Line, r.Kind))
		}
	}
	want := []string{
		"SharedLib.Provider.path/0@4:call",
		"SharedLib.Provider.path/0@5:call",
		"SharedLib.Provider.line_no/0@5:call",
	}
	if fmt.Sprint(calls) != fmt.Sprint(want) {
		t.Fatalf("got calls %v, want %v", calls, want)
	}
}
