package lsp

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

// Keep all type declarations and uses at the same locations while changing
// the callable namespace. The provider must not be visible via a file fallback.
func TestNavigationTypeNamespace(t *testing.T) {
	provider := bbFile{"lib/provider.ex", `defmodule SharedLib.Helpers do
  def status(), do: :imported
end

defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      def status(), do: :injected
    end
  end
end
`}
	reader := bbFile{"lib/reader.ex", `defmodule MyApp.Reader do
  @spec read() :: MyApp.Worker.status()
  def read(), do: MyApp.Worker.check()
end
`}
	for _, tc := range []struct {
		name, setup, body, def, value string
	}{
		{"no_function", "", ":none", "", ":none"},
		{"import", "import SharedLib.Helpers", "status()", "lib/provider.ex:2", ":imported"},
		{"use", "use SharedLib.Base", "status()", "lib/provider.ex:8", ":injected"},
		{"local", "def status(), do: :local", "status()", "lib/worker.ex:5", ":local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := bbFile{"lib/worker.ex", `defmodule Other.Worker do
  @type status :: :other
end
defmodule MyApp.Worker do
  ` + tc.setup + `
  @type status :: :none | :local | :imported | :injected
  @type record :: {:ok, status()}
  @callback report(status()) :: :ok
  @spec check() ::
    status(); def check(), do: ` + tc.body + `
end
`}
			s, cleanup := bbServer(t, provider, worker, reader)
			defer cleanup()
			providerDoc := bbOpen(t, s, provider)
			workerDoc := bbOpen(t, s, worker)
			readerDoc := bbOpen(t, s, reader)
			for _, site := range []struct{ doc, src, marker string }{
				{workerDoc, worker.src, "@type status :: :none"},
				{workerDoc, worker.src, "{:ok, status()}"},
				{workerDoc, worker.src, "report(status())"},
				{workerDoc, worker.src, "status(); def"},
				{readerDoc, reader.src, "MyApp.Worker.status()"},
			} {
				l, c := bbPos(t, site.src, site.marker, "status")
				p := protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(site.doc)}, Position: protocol.Position{Line: l, Character: c}}
				types, err := s.TypeDefinition(t.Context(), &protocol.TypeDefinitionParams{TextDocumentPositionParams: p})
				if err != nil || !slices.Equal(bbLines(types, s.projectRoot), []string{"lib/worker.ex:6"}) {
					t.Errorf("%s type definition: %v, %v", site.marker, types, err)
				}
				if got := bbLines(definitionAt(t, s, site.doc, l, c), s.projectRoot); !slices.Equal(got, []string{"lib/worker.ex:6"}) {
					t.Errorf("%s definition: %v", site.marker, got)
				}
				if h := hoverAt(t, s, site.doc, l, c); h == nil || !strings.Contains(h.Contents.Value, "@type status :: :none") {
					t.Errorf("%s hover: %v", site.marker, h)
				}
				refs, err := s.References(t.Context(), &protocol.ReferenceParams{TextDocumentPositionParams: p, Context: protocol.ReferenceContext{IncludeDeclaration: true}})
				got := bbLines(refs, s.projectRoot)
				slices.Sort(got)
				want := []string{"lib/reader.ex:2", "lib/worker.ex:10", "lib/worker.ex:6", "lib/worker.ex:7", "lib/worker.ex:8"}
				if err != nil || !slices.Equal(got, want) {
					t.Errorf("%s references: %v, %v, want %v", site.marker, got, err, want)
				}
				if items, err := s.PrepareCallHierarchy(t.Context(), &protocol.CallHierarchyPrepareParams{TextDocumentPositionParams: p}); err != nil || len(items) != 0 {
					t.Errorf("%s prepared a type as a call: %v, %v", site.marker, items, err)
				}
				if r := prepareRenameAt(t, s, site.doc, l, c); r != nil {
					t.Errorf("%s offered a function rename: %v", site.marker, r)
				}
				if edit, err := s.RenameEdit(t.Context(), &protocol.RenameParams{TextDocumentPositionParams: p, NewName: "execute"}); edit != nil {
					t.Fatalf("%s renamed the wrong namespace: %v, %v", site.marker, edit, err)
				}
			}
			l, c := position(t, worker.src, "status(); def", "status")
			checkStatusCompletion(t, s, workerDoc, l, c, protocol.CompletionItemKindTypeParameter)
			sig, err := s.SignatureHelp(t.Context(), &protocol.SignatureHelpParams{TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(workerDoc)},
				Position:     protocol.Position{Line: l, Character: c + uint32(len("status("))},
			}})
			if err != nil || sig != nil {
				t.Errorf("callable signature at a type: %v, %v", sig, err)
			}
			checks := tc.value + " = MyApp.Reader.read()\n"
			t.Run("Elixir", func(t *testing.T) { checkElixir(t, provider.src+worker.src+reader.src+checks) })
			if tc.def == "" {
				return
			}
			l, c = position(t, worker.src, "do: status()", "status")
			checkStatusCompletion(t, s, workerDoc, l, c, protocol.CompletionItemKindFunction)
			if got := bbLines(definitionAt(t, s, workerDoc, l, c), s.projectRoot); !slices.Equal(got, []string{tc.def}) {
				t.Errorf("real call after the spec: got %v, want %s", got, tc.def)
			}
			if tc.name != "import" {
				return
			}
			// Renaming from the real call or declaration changes neither
			// the local type on the same line nor the qualified type use.
			for _, cursor := range []string{workerDoc, providerDoc} {
				if cursor == providerDoc {
					l, c = position(t, provider.src, "def status()", "status")
				}
				if prepareRenameAt(t, s, cursor, l, c) == nil {
					t.Fatal("missing prepare rename on function")
				}
				edit := renameAt(t, s, cursor, l, c, "execute")
				if edit == nil || len(edit.Changes) != 2 {
					t.Fatalf("unexpected function rename: %+v", edit)
				}
				paths := []string{filepath.Join(s.projectRoot, provider.rel), filepath.Join(s.projectRoot, worker.rel)}
				p := bufferAfterEdits(t, edit, paths[0], provider.src)
				w := bufferAfterEdits(t, edit, paths[1], worker.src)
				if p != strings.Replace(provider.src, "def status()", "def execute()", 1) || w != strings.Replace(worker.src, "do: status()", "do: execute()", 1) {
					t.Fatalf("renamed a type or missed a call:\n%s%s", p, w)
				}
				if edit.indexed != nil {
					<-edit.indexed
				}
				if err := s.reindexForRename(paths); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func checkStatusCompletion(t *testing.T, s *Server, doc string, l, c uint32, want protocol.CompletionItemKind) {
	t.Helper()
	var kinds []protocol.CompletionItemKind
	for _, item := range completionAt(t, s, doc, l, c+3) {
		if item.Label == "status/0" {
			kinds = append(kinds, item.Kind)
		}
	}
	if !slices.Equal(kinds, []protocol.CompletionItemKind{want}) {
		t.Errorf("status/0 completions at %d:%d: got %v, want %v", l+1, c, kinds, want)
	}
}

func TestNavigationQualifiedCompletionNamespaces(t *testing.T) {
	const fn = "  def status(), do: :ok\n"
	const typ = "  @type status() :: :ok\n"
	for _, tc := range []struct {
		name, declarations string
		defLine, typeLine  int
	}{
		{"function_first", fn + typ, 2, 3},
		{"type_first", typ + fn, 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := bbFile{"lib/tools.ex", "defmodule SharedLib.Tools do\n" + tc.declarations + `  @opaque ticket() :: reference()
  @typep hidden() :: :private
  def work(), do: :ok
end
defmodule SharedLib.Tools.Child do
  @type t() :: :child
end
`}
			s, cleanup := bbServer(t, tools)
			defer cleanup()
			for _, p := range []struct {
				line string
				kind protocol.CompletionItemKind
				decl int
			}{
				{"@spec a() :: SharedLib.Tools.stat", protocol.CompletionItemKindTypeParameter, tc.typeLine},
				{"@spec b() :: SharedLib.Tools.", protocol.CompletionItemKindTypeParameter, tc.typeLine},
				{"@type result :: Tools.", protocol.CompletionItemKindTypeParameter, tc.typeLine},
				{"def a(), do: SharedLib.Tools.stat", protocol.CompletionItemKindFunction, tc.defLine},
				{"def b(), do: Tools.", protocol.CompletionItemKindFunction, tc.defLine},
			} {
				t.Run(p.line, func(t *testing.T) {
					const doc = "file:///caller.ex"
					s.docs.Set(doc, "defmodule MyApp.Caller do\n  alias SharedLib.Tools\n"+p.line+"\nend\n")
					items := completionAt(t, s, doc, 2, uint32(len(p.line)))
					var status, child int
					for _, item := range items {
						switch item.Label {
						case "status/0":
							status++
							data, _ := item.Data.(map[string]any)
							if item.Kind != p.kind || data["line"] != p.decl || data["filePath"] != filepath.Join(s.projectRoot, tools.rel) {
								t.Errorf("status: got %+v, want %v at tools.ex:%d", item, p.kind, p.decl)
							}
						case "Child":
							child++
							if item.Kind != protocol.CompletionItemKindModule || item.Detail != "SharedLib.Tools.Child" {
								t.Errorf("wrong child module: %+v", item)
							}
						}
					}
					if status != 1 || hasCompletionItem(items, "hidden") {
						t.Errorf("want one status and no private type: %+v", items)
					}
					if strings.HasSuffix(p.line, ".") {
						if child != 1 || !hasCompletionItem(items, "ticket") || hasCompletionItem(items, "work") != (p.kind == protocol.CompletionItemKindFunction) {
							t.Errorf("wrong module, type or function suggestions after dot: %+v", items)
						}
					} else if child != 0 || len(items) != 1 {
						t.Errorf("prefix should match only status: %+v", items)
					}
				})
			}
		})
	}
}

func TestNavigationQualifiedCompletionLimit(t *testing.T) {
	// The ordinary completion limit must not let unrelated functions
	// push a type out of the results before the namespace is selected.
	var src strings.Builder
	src.WriteString("defmodule SharedLib.Tools do\n")
	for i := range 101 {
		src.WriteString("  def f" + strconv.Itoa(i) + "(), do: :ok\n")
	}
	src.WriteString("  @type status() :: :ok\n  def status(), do: :ok\nend\n")
	s, cleanup := bbServer(t, bbFile{"lib/tools.ex", src.String()})
	defer cleanup()
	const doc = "file:///caller.ex"
	for line, kind := range map[string]protocol.CompletionItemKind{
		"@spec result() :: SharedLib.Tools.stat": protocol.CompletionItemKindTypeParameter,
		"SharedLib.Tools.stat":                   protocol.CompletionItemKindFunction,
	} {
		s.docs.Set(doc, line)
		checkStatusCompletion(t, s, doc, 0, uint32(strings.Index(line, "stat")), kind)
	}
}

func TestNavigationQualifiedCompletionInjected(t *testing.T) {
	base := bbFile{"lib/base.ex", `defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      def status(), do: :ok
    end
  end
end
`}
	worker := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
  use SharedLib.Base
  @type status() :: :ok
end
`}
	s, cleanup := bbServer(t, base, worker)
	defer cleanup()
	if members := s.ModuleMembers("MyApp.Worker"); len(members) != 1 || members[0].Name != "status" || members[0].Arity != 0 || members[0].Kind != "def" {
		t.Errorf("source type hid an injected member: %+v", members)
	}
	const doc = "file:///caller.ex"
	for line, kind := range map[string]protocol.CompletionItemKind{
		"@spec result() :: MyApp.Worker.stat": protocol.CompletionItemKindTypeParameter,
		"MyApp.Worker.stat":                   protocol.CompletionItemKindFunction,
	} {
		s.docs.Set(doc, line)
		checkStatusCompletion(t, s, doc, 0, uint32(strings.Index(line, "stat")), kind)
	}
}

func TestNavigationTypeParameterRename(t *testing.T) {
	f := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
  @type wrapper(value) :: {:ok, value}
  def value(), do: :other
end
`}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	doc := bbOpen(t, s, f)
	l, c := position(t, f.src, "wrapper(value)", "value")
	if prepareRenameAt(t, s, doc, l, c) == nil {
		t.Fatal("type parameter should still support a variable rename")
	}
	edit := renameAt(t, s, doc, l, c, "item")
	want := strings.Replace(f.src, "value", "item", 2)
	if got := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, f.rel), f.src); got != want {
		t.Errorf("type parameter rename: %s", got)
	}
}

func TestNavigationSpecHeadAndType(t *testing.T) {
	f := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
  @type status() :: :ok
  @spec status() :: status()
  def status(), do: :ok
  def run(), do: status()
end
`}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	doc := bbOpen(t, s, f)
	for marker, want := range map[string]string{"@spec status()": "lib/worker.ex:4", ":: status()": "lib/worker.ex:2"} {
		l, c := position(t, f.src, marker, "status")
		if got := bbLines(definitionAt(t, s, doc, l, c), s.projectRoot); !slices.Equal(got, []string{want}) {
			t.Errorf("%s definition: got %v, want %s", marker, got, want)
		}
	}
	l, c := position(t, f.src, "@spec status()", "status")
	if prepareRenameAt(t, s, doc, l, c) == nil {
		t.Fatal("spec head cannot rename its function")
	}
	edit := renameAt(t, s, doc, l, c, "execute")
	want := `defmodule MyApp.Worker do
  @type status() :: :ok
  @spec execute() :: status()
  def execute(), do: :ok
  def run(), do: execute()
end
`
	if got := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, f.rel), f.src); got != want {
		t.Errorf("spec head rename:\n%s", got)
	}
}

func TestNavigationTypeWithoutLocalDefinition(t *testing.T) {
	// The unfinished type must not fall back to a same-named function.
	f := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
  def missing(), do: :not_a_type
  @spec run() :: missing()
  def run(), do: missing()
end
`}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	doc := bbOpen(t, s, f)
	l, c := bbPos(t, f.src, ":: missing()", "missing")
	if got := definitionAt(t, s, doc, l, c); len(got) != 0 {
		t.Errorf("undefined type matched function: %v", got)
	}
	if h := hoverAt(t, s, doc, l, c); h != nil && strings.Contains(h.Contents.Value, "not_a_type") {
		t.Errorf("type hover matched function: %v", h)
	}
}

func TestNavigationArityMismatchReferences(t *testing.T) {
	tools := bbFile{"lib/tools.ex", "defmodule SharedLib.Tools do\n  def format(x), do: x\nend\n"}
	user := bbFile{"lib/user.ex", `defmodule MyApp.User do
  def good(x), do: SharedLib.Tools.format(x)
  def wrong(), do: SharedLib.Tools.format()
  def capture(), do: &SharedLib.Tools.format/2
  def editing(x), do: SharedLib.Tools.format(x,
`}
	s, cleanup := bbServer(t, tools, user)
	defer cleanup()
	for _, f := range []bbFile{tools, user} {
		l, c := bbPos(t, f.src, "format(x)", "format")
		got := bbLines(referencesAt(t, s, bbOpen(t, s, f), l, c), s.projectRoot)
		slices.Sort(got)
		if !slices.Equal(got, []string{"lib/user.ex:2", "lib/user.ex:5"}) {
			t.Errorf("%s references: got %v, want matching and unfinished calls only", f.rel, got)
		}
	}
}

func TestNavigationKernelBeforeFallbacks(t *testing.T) {
	kernel := bbFile{"stdlib/kernel.ex", "defmodule Kernel do\n  def length(list), do: :erlang.length(list)\nend\n"}
	tools := bbFile{"lib/tools.ex", "defmodule SharedLib.Tools do\n  def length(x, y), do: {x, y}\nend\n"}
	f := bbFile{"lib/worker.ex", `defmodule MyApp.Sibling do
  def length(x), do: {:other, x}
end
defmodule MyApp.Worker do
  def run(x), do: x |> length()
end
defmodule MyApp.Typed do
  @type length() :: integer()
  def run(x), do: length(x)
end
defmodule MyApp.Local do
  def length(x, y), do: {x, y}
  def run(x), do: length(x)
  def explicit(x), do: Kernel.length(x)
end
`}
	imported := bbFile{"lib/imported.ex", `defmodule MyApp.Imported do
  import SharedLib.Tools
  def run(x), do: length(x)
end
`}
	s, cleanup := bbServer(t, kernel, tools, f, imported)
	defer cleanup()
	s.SetStdlibRoot(filepath.Join(s.projectRoot, "stdlib"))
	bbOpen(t, s, tools)
	for _, tc := range []struct {
		file   bbFile
		module string
		line   int
	}{{f, "MyApp.Worker", 5}, {f, "MyApp.Typed", 9}, {f, "MyApp.Local", 13}, {imported, "MyApp.Imported", 3}} {
		doc := bbOpen(t, s, tc.file)
		l := uint32(tc.line - 1)
		text, _ := nthLine(tc.file.src, int(l))
		c := uint32(strings.Index(text, "length") + 1)
		if got := bbLines(definitionAt(t, s, doc, l, c), s.projectRoot); !slices.Equal(got, []string{"stdlib/kernel.ex:2"}) {
			t.Errorf("%s definition: %v", tc.module, got)
		}
		if h := hoverAt(t, s, doc, l, c); h == nil || !strings.Contains(h.Contents.Value, "def length(list)") {
			t.Errorf("%s hover: %v", tc.module, h)
		}
		p := protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(doc)}, Position: protocol.Position{Line: l, Character: c}}
		items, err := s.PrepareCallHierarchy(t.Context(), &protocol.CallHierarchyPrepareParams{TextDocumentPositionParams: p})
		target := hierarchyNode{kernel, "Kernel", "length", 1, 2}
		if err != nil || len(items) != 1 || !target.matches(s, items[0], false) {
			t.Errorf("%s hierarchy: %v, %v", tc.module, items, err)
		}
		if refs := bbLines(referencesAt(t, s, doc, l, c), s.projectRoot); !slices.Contains(refs, "lib/worker.ex:14") {
			t.Errorf("%s missing explicit Kernel.length reference: %v", tc.module, refs)
		}
		if tc.module != "MyApp.Worker" {
			args := p
			args.Position.Character += uint32(len("length"))
			sig, err := s.SignatureHelp(t.Context(), &protocol.SignatureHelpParams{TextDocumentPositionParams: args})
			if err != nil || sig == nil || int(sig.ActiveSignature) >= len(sig.Signatures) || sig.Signatures[sig.ActiveSignature].Label != "length(list)" {
				t.Errorf("%s signature: %v, %v", tc.module, sig, err)
			}
		}
		if r := prepareRenameAt(t, s, doc, l, c); r != nil {
			t.Errorf("%s offered stdlib rename: %v", tc.module, r)
		}
		if edit, err := s.RenameEdit(t.Context(), &protocol.RenameParams{TextDocumentPositionParams: p, NewName: "execute"}); edit != nil {
			t.Errorf("%s renamed another binding: %v, %v", tc.module, edit, err)
		}
	}
	// A different-arity import remains only an editor hint when the
	// matching Kernel export is explicitly excluded.
	excluded := bbFile{"lib/excluded.ex", `defmodule MyApp.Excluded do
  import Kernel, except: [length: 1]
  import SharedLib.Tools
  def editing(x), do: length(x)
end
`}
	indexFile(t, s.store, s.projectRoot, excluded.rel, excluded.src)
	hierarchyNode{name: "length"}.check(t, s, excluded, "do: length(x)", "", nil, nil)
	t.Run("Elixir", func(t *testing.T) {
		checkElixir(t, tools.src+f.src+imported.src+`for mod <- [MyApp.Typed, MyApp.Worker, MyApp.Local, MyApp.Imported], do: (2 = mod.run([1, 2]))`)
	})
}

func TestNavigationKernelExcluded(t *testing.T) {
	const src = `defmodule MyApp.Other do
  def length(x), do: x
end
defmodule MyApp.Worker do
  import Kernel, except: [length: 1]
  def length(x), do: {:local, x}
  def run(x), do: length(x)
end
`
	renamed := checkNavigation(t, src, "length", []int{6, 7})
	t.Run("Elixir", func(t *testing.T) {
		checkElixir(t, src+"{:local, 2} = MyApp.Worker.run(2)\n"+renamed+"{:local, 2} = MyApp.Worker.run(2)\n")
	})
}

func TestNavigationHoverVisibility(t *testing.T) {
	provider := bbFile{"lib/provider.ex", `defmodule SharedLib.Provider do
  defp work(secret), do: secret
  def work(first, second), do: {work(first), second}
end
`}
	facade := bbFile{"lib/facade.ex", `defmodule SharedLib.Facade do
  defdelegate work(first, second), to: SharedLib.Provider
end
`}
	for _, mod := range []string{"SharedLib.Provider", "SharedLib.Facade"} {
		t.Run(mod, func(t *testing.T) {
			worker := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
  import ` + mod + `
  def typing(), do: work(1)
  def correct(), do: work(1, 2)
end
`}
			s, cleanup := bbServer(t, provider, facade, worker)
			defer cleanup()
			s.followDelegates = true
			doc := bbOpen(t, s, worker)
			for _, marker := range []string{"work(1)", "work(1, 2)"} {
				l, c := bbPos(t, worker.src, marker, "work")
				h := hoverAt(t, s, doc, l, c)
				if h == nil || !strings.Contains(h.Contents.Value, "def work(first, second)") || strings.Contains(h.Contents.Value, "secret") {
					t.Errorf("%s: want public work/2, got %v", marker, h)
				}
			}
			l, c := position(t, provider.src, "{work(first)", "work")
			if h := hoverAt(t, s, bbOpen(t, s, provider), l, c); h == nil || !strings.Contains(h.Contents.Value, "defp work(secret)") {
				t.Errorf("missing private local hover: %v", h)
			}
		})
	}
}
