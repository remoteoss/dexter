package lsp

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/uri"

	"github.com/remoteoss/dexter/internal/parser"
)

func TestModuleUseCalls_OwnershipAndOptions(t *testing.T) {
	text := `defmodule MyApp.Worker do
  alias SharedLib.Provider, as: P
  use P, adapter: SharedLib.Adapter
  defmacro __using__(_) do
    quote do
      use SharedLib.Injected
    end
  end
  defmodule Inner, do: (use SharedLib.Inner)
  use SharedLib.Final, :worker
end
defmodule MyApp.Other, do: (use SharedLib.Other)`
	calls := moduleUseCalls(text, "MyApp.Worker")
	if len(calls) != 2 || calls[0].Module != "SharedLib.Provider" ||
		calls[0].Opts["adapter"] != "SharedLib.Adapter" ||
		calls[1].Module != "SharedLib.Final" || calls[1].Which != "worker" {
		t.Fatalf("worker uses = %+v", calls)
	}
	for mod, want := range map[string]string{"MyApp.Worker.Inner": "SharedLib.Inner", "MyApp.Other": "SharedLib.Other"} {
		if got := moduleUseCalls(text, mod); len(got) != 1 || got[0].Module != want {
			t.Errorf("%s uses = %+v, want %s", mod, got, want)
		}
	}
}

func TestUsesVisibleAt_SeparateBodies(t *testing.T) {
	tf := NewTokenizedFile(`defmodule MyApp.Worker do
  use SharedLib.Common
  def first do
    use SharedLib.First
    run()
  end
  def second, do: (use SharedLib.Second; run())
  use SharedLib.Last
end`)
	for line, want := range map[int]string{5: "SharedLib.First", 7: "SharedLib.Second"} {
		got := tf.usesVisibleAt(nil, line)
		if len(got) != 3 || got[0].Module != "SharedLib.Common" || got[1].Module != want || got[2].Module != "SharedLib.Last" {
			t.Errorf("line %d: uses = %+v", line, got)
		}
	}
}

func BenchmarkModuleUseCalls(b *testing.B) {
	body := strings.Repeat("  def run(x) when is_list(x), do: Enum.reverse(x)\n", 100)
	for _, tc := range []struct{ name, uses string }{
		{"None", ""}, {"One", "  use SharedLib.Provider\n"},
	} {
		text := "defmodule MyApp.Worker do\n" + tc.uses + body + "end\n"
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				moduleUseCalls(text, "MyApp.Worker")
			}
		})
	}
}

// `import unquote(__MODULE__)` in a __using__ quote imports the module that
// defines __using__ (unquote evaluates __MODULE__ where the macro is
// defined): a module that uses it calls its functions unqualified. The same
// holds for `alias unquote(__MODULE__)`, for a helper body of an atom
// dispatch, and for `unquote(__MODULE__).Sub`.
func TestUsing_ImportUnquoteModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	root := server.projectRoot
	indexFile(t, server.store, root, "lib/helpers.ex", `defmodule MyApp.Helpers do
  defmacro __using__(_opts) do
    quote do
      import unquote(__MODULE__)
      import unquote(__MODULE__).Extra
      alias unquote(__MODULE__).Extra, as: More
    end
  end

  def helper(x), do: x
end
`)
	indexFile(t, server.store, root, "lib/extra.ex", "defmodule MyApp.Helpers.Extra do\n  def extra(x), do: x\nend\n")
	indexFile(t, server.store, root, "lib/web.ex", `defmodule MyAppWeb do
  def controller do
    quote do
      import unquote(__MODULE__)
    end
  end

  def web_helper(x), do: x

  defmacro __using__(which) when is_atom(which) do
    apply(__MODULE__, which, [])
  end
end
`)
	userSrc := `defmodule MyApp.User do
  use MyApp.Helpers

  def a, do: helper(1)
  def b, do: extra(1)
  def c, do: More.extra(1)
end
`
	indexFile(t, server.store, root, "lib/user.ex", userSrc)
	ctrlSrc := "defmodule MyAppWeb.PageController do\n  use MyAppWeb, :controller\n  def a, do: web_helper(1)\nend\n"
	indexFile(t, server.store, root, "lib/page_controller.ex", ctrlSrc)

	userURI := string(uri.File(filepath.Join(root, "lib/user.ex")))
	server.docs.Set(userURI, userSrc)
	ctrlURI := string(uri.File(filepath.Join(root, "lib/page_controller.ex")))
	server.docs.Set(ctrlURI, ctrlSrc)
	where := func(docURI string, line, col uint32) string {
		locs := definitionAt(t, server, docURI, line, col)
		if len(locs) == 0 {
			return ""
		}
		rel, _ := filepath.Rel(root, locs[0].URI.Filename())
		return rel
	}
	for _, c := range []struct {
		uri       string
		line, col uint32
		want      string
	}{
		{userURI, 3, 14, "lib/helpers.ex"},
		{userURI, 4, 14, "lib/extra.ex"},
		{userURI, 5, 19, "lib/extra.ex"},
		{ctrlURI, 2, 15, "lib/web.ex"},
	} {
		if got := where(c.uri, c.line, c.col); got != c.want {
			t.Errorf("definition at %d:%d = %q, want %q", c.line, c.col, got, c.want)
		}
	}

	// The modules whose __using__ imports MyApp.Helpers include itself, so
	// references and a rename of helper/1 reach the unqualified calls.
	if got := server.findModulesWhoseUsingImports("MyApp.Helpers"); !slices.Contains(got, "MyApp.Helpers") {
		t.Errorf("findModulesWhoseUsingImports = %v, want MyApp.Helpers in it", got)
	}
	var labels []string
	for _, item := range completionAt(t, server, userURI, 3, 15) {
		labels = append(labels, item.Label)
	}
	if !slices.Contains(labels, "helper/1") {
		t.Errorf("completion of hel… = %s, want helper", strings.Join(labels, " "))
	}
}

// A `use` inside a quote is code for the module that calls the macro: it
// brings its functions into the code of that quote, not into the module that
// holds the quote. Go-to-definition follows the same scope as the use chain.
func TestDefinition_UseInQuoteIsScopedToTheQuote(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	root := server.projectRoot
	indexFile(t, server.store, root, "lib/other.ex", `defmodule MyApp.Other do
  defmacro __using__(_) do
    quote do
      import MyApp.Other
    end
  end

  def other_fn(x), do: x
end
`)
	src := `defmodule MyApp.Base do
  defmacro __using__(_) do
    quote do
      use MyApp.Other
      def wrapped(x), do: other_fn(x)
    end
  end

  def outside(x), do: other_fn(x)
end
`
	indexFile(t, server.store, root, "lib/base.ex", src)
	docURI := string(uri.File(filepath.Join(root, "lib/base.ex")))
	server.docs.Set(docURI, src)
	if locs := definitionAt(t, server, docURI, 4, 28); len(locs) == 0 || !strings.HasSuffix(locs[0].URI.Filename(), "other.ex") {
		t.Errorf("other_fn in the quote = %v, want lib/other.ex", locs)
	}
	if locs := definitionAt(t, server, docURI, 8, 24); len(locs) != 0 {
		t.Errorf("other_fn outside the quote = %v, want nothing: the quote's use does not reach it", locs)
	}
}

// In a quote, __MODULE__ is the module that calls the macro: a rename of the
// quote module's function does not change `__MODULE__.handle()` in its quote,
// and references do not list it.
func TestRename_ModuleCallInQuoteIsTheCaller(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	root := server.projectRoot
	lib := `defmodule MyLib do
  defmacro __using__(_) do
    quote do
      def run, do: __MODULE__.handle()
    end
  end

  def handle, do: __MODULE__.other()
  def other, do: :ok
  defmacro quoted, do: quote(do: (
    def later, do: __MODULE__.handle()
  ))
  defmacro message do
    quote do: """
    value: #{__MODULE__.handle()}
    """
  end
end
`
	indexFile(t, server.store, root, "lib/my_lib.ex", lib)
	indexFile(t, server.store, root, "lib/user.ex", "defmodule MyApp.User do\n  use MyLib\n  def handle, do: :mine\nend\n")
	locs, err := server.ReferenceNames("MyLib", "handle", NameReferenceOptions{ExcludeStdlib: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range locs {
		if strings.HasSuffix(l.FilePath, "my_lib.ex") && (l.Line == 4 || l.Line == 11 || l.Line == 15) {
			t.Errorf("references list the quote's __MODULE__.handle() (the caller's)")
		}
	}
	if _, err := server.RenameFunctionHeadless(context.Background(), "MyLib", "handle", "handle_new"); err != nil {
		t.Fatal(err)
	}
	got := readFile(t, filepath.Join(root, "lib/my_lib.ex"))
	if got != strings.Replace(lib, "def handle,", "def handle_new,", 1) {
		t.Errorf("my_lib.ex after the rename:\n%s", got)
	}
	// Outside the quote, __MODULE__ is the module itself.
	locs, _ = server.ReferenceNames("MyLib", "other", NameReferenceOptions{ExcludeStdlib: true})
	found := false
	for _, l := range locs {
		found = found || (strings.HasSuffix(l.FilePath, "my_lib.ex") && l.Line == 8)
	}
	if !found {
		t.Errorf("references of MyLib.other miss __MODULE__.other() at line 8: %v", locs)
	}
}

// A file indexed from an editor buffer has the same indexed mtime in every
// version, so what its `use` calls inject is not kept by that mtime: after
// the file changes, the injected functions follow it.
func TestInjectedMembers_BufferIndexedFileFollowsChanges(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	root := server.projectRoot
	for _, lib := range []string{"A", "B"} {
		indexFile(t, server.store, root, "lib/lib_"+strings.ToLower(lib)+".ex",
			"defmodule Lib"+lib+" do\n  defmacro __using__(_) do\n    quote do\n      def from_"+strings.ToLower(lib)+", do: :ok\n    end\n  end\nend\n")
	}
	path := filepath.Join(root, "lib/user.ex")
	index := func(src string) {
		writeFile(t, path, src)
		defs, refs, err := parser.ParseText(path, src)
		if err != nil {
			t.Fatal(err)
		}
		if err := server.store.IndexBufferWithRefs(path, defs, refs); err != nil {
			t.Fatal(err)
		}
	}
	names := func() string {
		var out []string
		for _, m := range server.injectedMembers("MyApp.User") {
			out = append(out, m.Name)
		}
		return strings.Join(out, " ")
	}
	index("defmodule MyApp.User do\n  use LibA\nend\n")
	if got := names(); got != "from_a" {
		t.Fatalf("injected = %q, want from_a", got)
	}
	index("defmodule MyApp.User do\n  use LibB\nend\n")
	if got := names(); got != "from_b" {
		t.Errorf("after the change, injected = %q, want from_b", got)
	}
}

func TestUsing_DeclarationBoundaries(t *testing.T) {
	const macro = `  defmacro __using__(opts) when is_list(opts) do
    quote do
      import MyApp.Shared
    end
  end
`
	// A quote belongs to the code generated by build/1. Even when an
	// incomplete module head would fail on expansion, using the provider
	// itself must still pick the outer __using__/1.
	generated := func(head string) string {
		return "defmodule MyApp.Provider do\n  defmacro build(name) do\n    quote do\n      " + head + " do\n" +
			strings.Replace(macro, "MyApp.Shared", "MyApp.Hidden", 1) + "      end\n    end\n  end\n" + macro + "end"
	}
	t.Run("Elixir", func(t *testing.T) {
		// The consumer uses the provider without expanding build/1.
		checkElixir(t, `defmodule MyApp.Shared do
  def helper, do: :shared
end
defmodule MyApp.Hidden do
  def helper, do: :hidden
end
`+generated("defmodule # generated\n        unquote(name)")+`
defmodule MyApp.Client do
  use MyApp.Provider
  def run, do: helper()
end
:shared = MyApp.Client.run()
`)
	})
	for _, tc := range []struct{ name, src string }{
		{"inline", "defmodule MyApp.Provider, do: (\n" + macro + ")"},
		{"nested inline", "defmodule MyApp do\n  defmodule Provider, do: (\n" + macro + ")\nend"},
		{"guard", "defmodule MyApp.Provider do\n" + strings.Replace(macro, "is_list(opts)", "not\n      is_nil(opts)", 1) + "end"},
		{"ignore generated provider", generated("defmodule unquote(name)")},
		{"newline after defmodule", generated("defmodule\n        unquote(name)")},
		{"comment after defmodule", generated("defmodule # generated\n        unquote(name)")},
		{"parenthesized name", generated("defmodule(\n        unquote(name)\n      )")},
		{"quoted clause without a module", "defmodule MyApp.Provider do\n  defmacro build do\n    quote do\n" +
			strings.Replace(macro, "MyApp.Shared", "MyApp.Hidden", 1) + "    end\n  end\n" + macro + "end"},
		{"inline quoted clause", "defmodule MyApp.Provider do\n  defmacro build, do: quote(do: (\n" +
			strings.Replace(macro, "MyApp.Shared", "MyApp.Hidden", 1) + "  ))\n" + macro + "end"},
		{"ignore inner provider", "defmodule MyApp.Provider, do: (\n  defmodule Inner, do: (\n" +
			strings.Replace(macro, "MyApp.Shared", "MyApp.Hidden", 1) + "  )\n" + macro + ")"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, cleanup := setupTestServer(t)
			defer cleanup()
			indexFile(t, s.store, s.projectRoot, "lib/shared.ex", "defmodule MyApp.Shared do\n  def helper, do: :ok\nend")
			indexFile(t, s.store, s.projectRoot, "lib/hidden.ex", "defmodule MyApp.Hidden do\n  def helper, do: :hidden\nend")
			indexFile(t, s.store, s.projectRoot, "lib/provider.ex", tc.src)
			if got := s.resolveModuleViaUseChainWithOpts("MyApp.Provider", "helper", nil, map[string]bool{}); got != "MyApp.Shared" {
				t.Errorf("helper resolves to %q, want MyApp.Shared", got)
			}
			if got := s.lookupInUsingEntry("MyApp.Provider", "helper", nil, map[string]bool{}); len(got) != 1 || got[0].Line != 2 || filepath.Base(got[0].FilePath) != "shared.ex" {
				t.Errorf("helper definition = %+v, want shared.ex line 2", got)
			}
			if got := s.findModulesWhoseUsingImports("MyApp.Shared"); !slices.Equal(got, []string{"MyApp.Provider"}) {
				t.Errorf("providers = %v, want [MyApp.Provider]", got)
			}
		})
	}
}

func TestUsing_ProviderOwnsClausesAndHelpers(t *testing.T) {
	const hidden = `  defmacro __using__(_) do
    quote do
      import MyApp.Hidden
    end
  end
`
	const helper = `  defp helpers do
    quote do
      import MyApp.Shared
    end
  end
  defmacro __using__(_) do
    helpers()
  end
`
	t.Run("inline delegation", func(t *testing.T) {
		src := "defmodule MyApp.Provider do\n" + strings.Replace(helper, " do\n    helpers()\n  end", ", do: helpers()", 1) + "end"
		imports, _, _, _, _ := parseUsingBody(src)
		if !slices.Equal(imports, []string{"MyApp.Shared"}) {
			t.Errorf("provider imports = %v, want only MyApp.Shared", imports)
		}
	})
	for _, tc := range []struct{ name, before string }{
		{"quoted attribute", "  @template quote do\n" + hidden + "  end\n"},
		{"inline attribute", "  @template quote(do: (\n" + hidden + "  ))\n"},
		{"inner helper", "  defmodule Inner do\n" + strings.Replace(hidden, "defmacro __using__(_)", "defp helpers", 1) + "  end\n"},
		{"quoted helper", "  defmacro build do\n    quote do\n" + strings.Replace(hidden, "defmacro __using__(_)", "defp helpers", 1) + "    end\n  end\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := "defmodule MyApp.Provider do\n" + tc.before + helper + "end"
			imports, _, _, _, _ := parseUsingBody(src)
			if !slices.Equal(imports, []string{"MyApp.Shared"}) {
				t.Errorf("provider imports = %v, want only MyApp.Shared", imports)
			}
		})
	}
}

func TestModuleUseCalls_QuotedAttribute(t *testing.T) {
	const src = `defmodule MyApp.Provider do
  @template quote do
    use MyApp.Hidden
  end
  use MyApp.Shared
end`
	if calls := moduleUseCalls(src, "MyApp.Provider"); len(calls) != 1 || calls[0].Module != "MyApp.Shared" {
		t.Errorf("provider uses = %+v, want only MyApp.Shared", calls)
	}
}

func TestUsing_QuoteIsolation(t *testing.T) {
	const provider = `defmodule MyApp.Provider do
  alias MyApp.Shared, as: Service
  defmacro build do
    quote do
      alias MyApp.Hidden, as: Service
    end
  end
  defmacro __using__(_) do
    quote do
      import Service
    end
  end
end`
	if got, _, _, _, _ := parseUsingBody(provider); !slices.Equal(got, []string{"MyApp.Shared"}) {
		t.Errorf("alias from another quote changed the provider imports to %v", got)
	}
	const local = `defmodule MyApp.Provider do
  defmacro __using__(_), do: build()
  defp build do
    alias MyApp.Shared, as: Service
    quote do
      import Service
    end
  end
end`
	if got, _, _, _, _ := parseUsingBody(local); !slices.Equal(got, []string{"MyApp.Shared"}) {
		t.Errorf("helper lost its own alias: %v", got)
	}
	for _, head := range []string{"defmodule Inner do", "defmodule unquote(name) do", "defmodule Inner, do: (", "defimpl MyApp.Protocol do"} {
		close := "end"
		if strings.HasSuffix(head, "(") {
			close = ")"
		}
		body := `    quote do
      ` + head + `
        import MyApp.Hidden
        use MyApp.Private
        def hidden, do: :hidden
      ` + close + `
      import MyApp.Shared
    end
`
		for _, form := range []string{"  defmacro __using__(_) do\n", "  defmacro __using__(_), do: build()\n  defp build do\n"} {
			src := "defmodule MyApp.Provider do\n" + form + body + "  end\nend"
			imports, defs, uses, _, _ := parseUsingBody(src)
			if !slices.Equal(imports, []string{"MyApp.Shared"}) || len(defs) != 0 || len(uses) != 0 {
				t.Errorf("%s in %s: imports %v, defs %v, uses %v", head, form, imports, defs, uses)
			}
		}
	}
}

func TestUsing_UnfinishedInlineQuote(t *testing.T) {
	const src = `defmodule MyApp.Provider do
  defmacro build, do: quote(do: (
    def generated, do: :hidden
  defmacro __using__(_) do
    quote do
      import MyApp.Shared
    end
  end
end`
	if got, _, _, _, _ := parseUsingBody(src); !slices.Equal(got, []string{"MyApp.Shared"}) {
		t.Errorf("missing provider after unfinished quote: %v", got)
	}
}

func TestRename_SelfCallsSharingQuoteLine(t *testing.T) {
	const src = `defmodule MyApp.Provider do
  def handle, do: :ok
  defmacro build do
    quote do: """
    #{__MODULE__.handle()}
    """; __MODULE__.handle()
    quote(do: __MODULE__.handle()); __MODULE__.handle()
    quote do: "#{__MODULE__.handle()}"; __MODULE__.handle()
  end
end
`
	s, cleanup := setupTestServer(t)
	defer cleanup()
	indexFile(t, s.store, s.projectRoot, "lib/provider.ex", src)
	path := filepath.Join(s.projectRoot, "lib/provider.ex")
	p := newSiteCollector(s).source(path)
	if got := selfCallLines(p, "handle"); !slices.Equal(got, []int{6, 7, 8}) {
		t.Errorf("self calls = %v, want [6 7 8]", got)
	}
	locs, err := s.ReferenceNames("MyApp.Provider", "handle", NameReferenceOptions{ExcludeStdlib: true})
	if err != nil {
		t.Fatal(err)
	}
	var lines []int
	for _, loc := range locs {
		lines = append(lines, loc.Line)
	}
	slices.Sort(lines)
	if !slices.Equal(lines, []int{6, 7, 8}) {
		t.Errorf("reference lines = %v", lines)
	}
	if _, err := s.RenameFunctionHeadless(context.Background(), "MyApp.Provider", "handle", "execute"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(src, "def handle,", "def execute,", 1)
	want = strings.ReplaceAll(want, "; __MODULE__.handle()", "; __MODULE__.execute()")
	if got := readFile(t, path); got != want {
		t.Errorf("wrong edits:\n%s", got)
	}
}
