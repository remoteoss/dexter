package lsp

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

// Keep the original combined reproduction in Dexter. The unrelated guard
// used to replace the private one, leaving the same number of callees.
func TestCallHierarchyGuardFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/guard_calls.exs")
	if err != nil {
		t.Fatal(err)
	}
	src := string(data)
	s, cleanup := bbServer(t, bbFile{"lib/guards.exs", src})
	defer cleanup()
	const mod = "MyApp.Navigation.Guards"
	out, err := s.CalleesOf(mod, "dispatch")
	if err != nil || len(out) != 3 {
		t.Fatalf("dispatch: %+v %v", out, err)
	}
	for i, key := range []callTarget{{mod, "ready", 1}, {"MyApp.Navigation.Pair", "matches", 2}, {mod, "encode", 1}} {
		c := out[i]
		if (callTarget{c.Module, c.Function, c.Arity}) != key || !slices.Equal(c.Calls, []int{18 + i}) {
			t.Errorf("got %+v, want %+v on line %d", c, key, 18+i)
		}
	}
	local := checkNavigation(t, src, "ready", []int{15, 18})
	one := checkNavigation(t, src, "matches", []int{4, 12, 15, 24})
	two := checkNavigation(t, src, "matches", []int{8, 13, 19, 25})
	t.Run("Elixir", func(t *testing.T) {
		for _, code := range []string{src, local, one, two} {
			checkElixir(t, code)
		}
	})
}

func TestCallHierarchyImportResolution(t *testing.T) {
	const providers = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule MyApp.Worker do
`
	const checks = `
{:one, 1} = MyApp.Worker.run()
{:two, 2} = MyApp.Worker.other()
`
	for _, tc := range []struct {
		name, src, checks string
		first, second     []int
		target            string
	}{
		{"rebound_alias", providers + `  alias SharedLib.One, as: Tools
  import Tools
  alias SharedLib.Two, as: Tools
  def run(), do: decorate(1)
  def other(), do: Tools.decorate(2)
end
`, checks, []int{2, 11}, []int{5, 12}, "SharedLib.One"},
		{"tuple", providers + `  import SharedLib.One, only: [
    {:decorate, 1} # decorate stays in this comment
  ]
  def run(), do: decorate(1)
  def other(), do: SharedLib.Two.decorate(2)
end
`, checks, []int{2, 9, 11}, []int{5, 12}, "SharedLib.One"},
		{"sigils", providers + `  import SharedLib.Two, only: :sigils
  import SharedLib.One

  def run(), do: decorate(1)
  def other(), do: SharedLib.Two.decorate(2)
end
`, checks, []int{2, 11}, []int{5, 12}, "SharedLib.One"},
		{"private_guard", `defmodule SharedLib.One do
  defguardp decorate(x) when is_integer(x)
  def tag(x) when decorate(x), do: :ok
end
defmodule SharedLib.Two do
  defguard decorate(x) when is_atom(x)
end
defmodule MyApp.Worker do
  import SharedLib.One
  import SharedLib.Two
  def run(), do: decorate(:ok)
  def other(), do: tag(1)
end
`, `
true = MyApp.Worker.run()
:ok = MyApp.Worker.other()
`, []int{2, 3}, []int{6, 11}, "SharedLib.Two"},
		{"private_function", `defmodule SharedLib.One do
  defp decorate(x), do: x
  def tag(), do: decorate(:ok)
end
defmodule SharedLib.Two do
  def decorate(x), do: x + 1
end
defmodule MyApp.Worker do
  import SharedLib.One, only: :functions
  import SharedLib.Two
  def run(), do: decorate(1)
  def other(), do: tag()
end
`, `
2 = MyApp.Worker.run()
:ok = MyApp.Worker.other()
`, []int{2, 3}, []int{6, 11}, "SharedLib.Two"},
		{"functions", `defmodule SharedLib.One do
  defmacro decorate(x), do: x
  def tag(), do: :ok
end
defmodule SharedLib.Two do
  def decorate(x), do: x + 1
end
defmodule MyApp.Worker do
  import SharedLib.One, only: :functions
  import SharedLib.Two, only: :functions
  def run(), do: "#{decorate(1)}"
  def other(), do: tag()
end
`, `
"2" = MyApp.Worker.run()
:ok = MyApp.Worker.other()
`, []int{2}, []int{6, 11}, "SharedLib.Two"},
		{"macros", `defmodule SharedLib.One do
  def decorate(x), do: x
  defmacro tag(), do: :ok
end
defmodule SharedLib.Two do
  defguard decorate(x) when is_integer(x)
end
defmodule MyApp.Worker do
  import SharedLib.One, only: :macros
  import SharedLib.Two, only: :macros
  def run(), do: decorate(1)
  def other(), do: tag()
end
`, `
true = MyApp.Worker.run()
:ok = MyApp.Worker.other()
`, []int{2}, []int{6, 11}, "SharedLib.Two"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, cleanup := bbServer(t, bbFile{"lib/worker.ex", tc.src})
			defer cleanup()
			out, err := s.CalleesOf("MyApp.Worker", "run")
			if err != nil || len(out) != 1 || out[0].Module != tc.target || out[0].Function != "decorate" || !slices.Equal(out[0].Calls, []int{11}) {
				t.Errorf("outgoing: %+v %v", out, err)
			}
			for provider, lines := range map[string][]int{"SharedLib.One": tc.first, "SharedLib.Two": tc.second} {
				t.Run(provider, func(t *testing.T) {
					in, err := s.IncomingCalls(context.Background(), &protocol.CallHierarchyIncomingCallsParams{Item: protocol.CallHierarchyItem{Data: map[string]string{"module": provider, "function": "decorate", "arity": "1"}}})
					var got []int
					for _, c := range in {
						for _, r := range c.FromRanges {
							got = append(got, int(r.Start.Line)+1)
						}
					}
					var want []int
					if len(lines) > 1 {
						want = lines[len(lines)-1:]
					}
					if err != nil || !slices.Equal(got, want) {
						t.Errorf("incoming: %v %v, want %v", got, err, want)
					}
					renamed := checkNavigation(t, tc.src, "decorate", lines)
					t.Run("Elixir", func(t *testing.T) { checkElixir(t, renamed+tc.checks) })
				})
			}
			t.Run("original", func(t *testing.T) { checkElixir(t, tc.src+tc.checks) })
		})
	}
}

// The consumer must be a separate file with no other occurrence. A keyword
// key or parenthesized call in the file would mask a prefilter miss.
func TestCallHierarchyUnrestrictedImports(t *testing.T) {
	const name = "decorate"
	one := bbFile{"lib/one.ex", "defmodule SharedLib.One do\n  def decorate(x), do: {:one,x}\nend\n"}
	two := bbFile{"lib/two.ex", "defmodule SharedLib.Two do\n  def decorate(x,y), do: {:two,x,y}\nend\n"}
	for label, expr := range map[string]string{"signed": "decorate -1", "pipe": "1 |> ((decorate))", "capture": "&(decorate/1)", "continued_capture": "&decorate/\n      1", "parenthesized": "decorate(1)"} {
		t.Run(label, func(t *testing.T) {
			worker := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
  import SharedLib.One
  import SharedLib.Two
  def run() do
    ` + expr + `
  end
end
`}
			files := []bbFile{one, two, worker}
			s, cleanup := bbServer(t, files...)
			defer cleanup()
			var paths, docs []string
			for _, f := range files {
				docs = append(docs, bbOpen(t, s, f))
				paths = append(paths, filepath.Join(s.projectRoot, f.rel))
			}
			programs := []string{one.src + two.src + worker.src}
			for _, i := range []int{1, 0, 2} {
				l, c := position(t, files[i].src, name, name)
				target := 0
				refs := []string{"lib/worker.ex:5"}
				if i == 1 {
					target = 1
					refs = nil
				}
				defs := bbLines(definitionAt(t, s, docs[i], l, c), s.projectRoot)
				if !slices.Equal(defs, []string{files[target].rel + ":2"}) {
					t.Fatalf("%s definition %v", files[i].rel, defs)
				}
				if got := bbLines(referencesAt(t, s, docs[i], l, c), s.projectRoot); !slices.Equal(got, refs) {
					t.Fatalf("%s references %v, want %v", files[i].rel, got, refs)
				}
				r := prepareRenameAt(t, s, docs[i], l, c)
				if r == nil || r.Start != (protocol.Position{Line: l, Character: c}) || r.End.Character != c+uint32(len(name)) {
					t.Fatalf("prepare: %v", r)
				}
				edit := renameAt(t, s, docs[i], l, c, "execute")
				if edit == nil {
					t.Fatal("nil rename")
				}
				var program strings.Builder
				for j, f := range files {
					want := f.src
					if j == target || j == 2 && target == 0 {
						want = strings.Replace(want, name, "execute", 1)
					}
					got := bufferAfterEdits(t, edit, paths[j], f.src)
					if got != want {
						t.Errorf("from %s unexpected edits in %s:\n%s", files[i].rel, f.rel, got)
					}
					program.WriteString(got)
				}
				if edit.indexed != nil {
					<-edit.indexed
				}
				if err := s.reindexForRename(paths); err != nil {
					t.Fatal(err)
				}
				if i < 2 {
					programs = append(programs, program.String())
				}
			}
			t.Run("Elixir", func(t *testing.T) {
				check := "\n{:one, _} = MyApp.Worker.run()"
				if strings.HasPrefix(expr, "&") {
					check += ".(1)"
				}
				for _, prog := range programs {
					checkElixir(t, prog+check)
				}
			})
		})
	}
}

func TestCallHierarchyDefaultHead(t *testing.T) {
	f := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
  defp helper(x), do: x
  def run(x \\ 1)
  def run(0), do: :ok
  def run(x), do: helper(x)
  def run(x,y), do: other(x+y)
  defp other(x), do: x
  def call(), do: run()
end
`}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	doc := bbOpen(t, s, f)
	for _, marker := range []string{"def run(x \\", "def run(x),", "do: run()", "def run(x,y)"} {
		l, c := bbPos(t, f.src, marker, "run")
		items, err := s.PrepareCallHierarchy(context.Background(), &protocol.CallHierarchyPrepareParams{TextDocumentPositionParams: protocol.TextDocumentPositionParams{TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(doc)}, Position: protocol.Position{Line: l, Character: c}}})
		if err != nil || len(items) != 1 {
			t.Fatalf("prepare: %v %v", items, err)
		}
		out, err := s.OutgoingCalls(context.Background(), &protocol.CallHierarchyOutgoingCallsParams{Item: items[0]})
		want := "MyApp.Worker.helper"
		if marker == "def run(x,y)" {
			want = "MyApp.Worker.other"
		}
		if err != nil || len(out) != 1 || out[0].To.Name != want {
			t.Errorf("%s outgoing: %+v %v", marker, out, err)
		}
	}
}

func TestCallHierarchyAdjacentArities(t *testing.T) {
	f := bbFile{"lib/worker.ex", `defmodule MyApp.Worker do
  def run(x), do: helper(x); def run(x,y), do: other(x+y)
  defp helper(x), do: x
  defp other(x), do: x
  def first(), do: run(1)
  def second(), do: run(1,2)
end
`}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	for arity, name := range map[int]string{1: "helper", 2: "other"} {
		out, err := s.calleesOf("MyApp.Worker", "run", arity)
		if err != nil || len(out) != 1 || out[0].Function != name {
			t.Errorf("run/%d outgoing: %+v %v", arity, out, err)
		}
		refs, err := s.ReferenceNames("MyApp.Worker", "run", NameReferenceOptions{Kind: NameKindCallable, Arity: arity, HasArity: true})
		if err != nil || len(refs) != 1 || refs[0].Line != 4+arity {
			t.Errorf("run/%d references: %+v %v", arity, refs, err)
		}
	}
}

func TestCallHierarchyImportExclusions(t *testing.T) {
	for label, opts := range map[string]string{
		"functions": "only: :functions, except: [decorate: 1]",
		"macros":    "except: [{:decorate, 1}], only: :macros",
	} {
		t.Run(label, func(t *testing.T) {
			src := `defmodule SharedLib.One do
  def decorate(x), do: {:one,x}
  def tag(), do: :ok
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two,x}
end
defmodule MyApp.Worker do
  import SharedLib.One, ` + opts + `
  import SharedLib.Two
  def run(), do: {decorate(1), tag()}
end
`
			if label == "macros" {
				src = strings.Replace(src, "def decorate(x), do: {:one,x}", "defmacro decorate(x), do: x", 1)
				src = strings.Replace(src, "def tag()", "defmacro tag()", 1)
			}
			s, cleanup := bbServer(t, bbFile{"lib/worker.ex", src})
			defer cleanup()
			out, err := s.CalleesOf("MyApp.Worker", "run")
			if err != nil || len(out) != 2 || out[0].Module != "SharedLib.Two" || out[0].Function != "decorate" || out[1].Module != "SharedLib.One" || out[1].Function != "tag" {
				t.Errorf("outgoing: %+v %v", out, err)
			}
			two := checkNavigation(t, src, "decorate", []int{6, 11})
			doc := bbOpen(t, s, bbFile{"lib/worker.ex", src})
			l, c := bbPos(t, src, "decorate(x), do: ", "decorate")
			if refs := referencesAt(t, s, doc, l, c); len(refs) != 0 {
				t.Errorf("excluded references: %v", refs)
			}
			edit := renameAt(t, s, doc, l, c, "execute")
			if edit == nil {
				t.Fatal("missing rename")
			}
			one := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, "lib/worker.ex"), src)
			want := strings.Replace(strings.Replace(src, "decorate(x)", "execute(x)", 1), opts, strings.Replace(opts, "decorate", "execute", 1), 1)
			if one != want {
				t.Fatalf("wrong edits:\n%s", one)
			}
			t.Run("Elixir", func(t *testing.T) {
				for _, code := range []string{src, one, two} {
					checkElixir(t, code+"\n{{:two,1}, :ok} = MyApp.Worker.run()")
				}
			})
		})
	}
}

func TestCallHierarchyNestedImports(t *testing.T) {
	const prefix = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule MyApp.Worker do
  import SharedLib.One
  def run(x) do
`
	for label, body := range map[string]string{
		"if": `    if x do
        import SharedLib.One, only: []
        import SharedLib.Two
        decorate(2)
    else
        decorate(1)
    end
`,
		"case": `    case x do
      true ->
        import SharedLib.One, only: []
        import SharedLib.Two
        decorate(2)
      false ->
        decorate(1)
    end
`,
		"after_block": `    if x do
        import SharedLib.One, only: []
        import SharedLib.Two
        decorate(2)
    end
    decorate(1)
`,
	} {
		t.Run(label, func(t *testing.T) {
			src := prefix + body + "  end\nend\n"
			first, second := 16, 14
			if label != "case" {
				first--
				second--
			}
			s, cleanup := bbServer(t, bbFile{"lib/worker.ex", src})
			defer cleanup()
			out, err := s.CalleesOf("MyApp.Worker", "run")
			if err != nil || len(out) != 2 || out[0].Module != "SharedLib.Two" || !slices.Equal(out[0].Calls, []int{second}) || out[1].Module != "SharedLib.One" || !slices.Equal(out[1].Calls, []int{first}) {
				t.Errorf("outgoing: %+v %v", out, err)
			}
			one := checkNavigation(t, src, "decorate", []int{2, first})
			two := checkNavigation(t, src, "decorate", []int{5, second})
			t.Run("Elixir", func(t *testing.T) {
				checks := "\n{:one,1} = MyApp.Worker.run(false)\n"
				if label != "after_block" {
					checks += "{:two,2} = MyApp.Worker.run(true)\n"
				}
				for _, code := range []string{src, one, two} {
					checkElixir(t, code+checks)
				}
			})
		})
	}
}

func TestCallHierarchySharedLineDefaults(t *testing.T) {
	const src = `defmodule SharedLib.One do
  def decorate(x, tag \\ :a), do: {tag,x}
end
defmodule MyApp.Worker do
  import SharedLib.One
  def run(), do: decorate(1); def second(), do: decorate(2, :b)
  def third(), do: decorate(3, :c)
end
`
	s, cleanup := bbServer(t, bbFile{"lib/worker.ex", src})
	defer cleanup()
	for _, arity := range []string{"1", "2"} {
		in, err := s.IncomingCalls(context.Background(), &protocol.CallHierarchyIncomingCallsParams{Item: protocol.CallHierarchyItem{Data: map[string]string{"module": "SharedLib.One", "function": "decorate", "arity": arity}}})
		var got []string
		for _, c := range in {
			got = append(got, c.From.Name)
		}
		slices.Sort(got)
		if err != nil || !slices.Equal(got, []string{"MyApp.Worker.run/0", "MyApp.Worker.second/0", "MyApp.Worker.third/0"}) {
			t.Errorf("decorate/%s incoming: %v %v", arity, got, err)
		}
	}
}

func TestCallHierarchyNextDeclarationAfterEnd(t *testing.T) {
	const src = `defmodule SharedLib.One do
  def decorate(x), do: {:one,x}
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two,x}
end
defmodule MyApp.Worker do
  def run() do
    SharedLib.One.decorate(1)
  end; def second(), do: SharedLib.Two.decorate(2)
end
`
	s, cleanup := bbServer(t, bbFile{"lib/worker.ex", src})
	defer cleanup()
	for fn, mod := range map[string]string{"run": "SharedLib.One", "second": "SharedLib.Two"} {
		out, err := s.CalleesOf("MyApp.Worker", fn)
		if err != nil || len(out) != 1 || out[0].Module != mod {
			t.Errorf("%s outgoing: %+v %v", fn, out, err)
		}
		in, err := s.IncomingCalls(context.Background(), &protocol.CallHierarchyIncomingCallsParams{Item: protocol.CallHierarchyItem{Data: map[string]string{"module": mod, "function": "decorate", "arity": "1"}}})
		if err != nil || len(in) != 1 || in[0].From.Name != "MyApp.Worker."+fn+"/0" {
			t.Errorf("%s incoming: %+v %v", fn, in, err)
		}
	}
}

func TestCallHierarchyImportThroughUseAlias(t *testing.T) {
	const src = `defmodule SharedLib.Two do
  def decorate(x), do: {:two,x}
end
defmodule SharedLib.One do
  def decorate(x), do: {:one,x}
end
defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      alias SharedLib.One, as: Tools
    end
  end
end
defmodule MyApp.Worker do
  use SharedLib.Base
  import Tools, only: [decorate: 1]
  def run(), do: decorate(1)
  def other(), do: SharedLib.Two.decorate(2)
end
`
	s, cleanup := bbServer(t, bbFile{"lib/worker.ex", src})
	defer cleanup()
	out, err := s.CalleesOf("MyApp.Worker", "run")
	if err != nil || len(out) != 1 || out[0].Module != "SharedLib.One" {
		t.Errorf("outgoing: %+v %v", out, err)
	}
	one := checkNavigation(t, src, "decorate", []int{5, 16, 17})
	two := checkNavigation(t, src, "decorate", []int{2, 18})
	// Without an only: key, the short alias has a candidate row for
	// both arities. Only the unary call belongs to the injected alias.
	split := strings.Replace(src, "import Tools, only: [decorate: 1]", "import Tools", 1)
	split = strings.Replace(split, "defmodule MyApp.Worker do", "defmodule SharedLib.Pair do\n  def decorate(x,y), do: {x,y}\nend\ndefmodule MyApp.Worker do\n  import SharedLib.Pair", 1)
	split = strings.Replace(split, "def other(), do: SharedLib.Two.decorate(2)", "def other(), do: decorate(2, :tag)", 1)
	renamed := checkNavigation(t, split, "decorate", []int{5, 21})
	t.Run("split", func(t *testing.T) {
		for _, code := range []string{split, renamed} {
			checkElixir(t, code+"\n{:one,1} = MyApp.Worker.run()\n{2,:tag} = MyApp.Worker.other()")
		}
	})
	t.Run("Elixir", func(t *testing.T) {
		for _, code := range []string{src, one, two} {
			checkElixir(t, code+"\n{:one,1} = MyApp.Worker.run()\n{:two,2} = MyApp.Worker.other()")
		}
	})
}

func TestModuleRenameOpenBufferWithImportedBareCalls(t *testing.T) {
	const provider = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
`
	const worker = `defmodule MyApp.Worker do
  import SharedLib.One, only: [
    decorate: 1
  ]
  def run(), do: decorate(1)
end
`
	fp := bbFile{"lib/shared_lib/one.ex", provider}
	fw := bbFile{"lib/my_app/worker.ex", worker}
	s, cleanup := bbServer(t, fp, fw)
	defer cleanup()
	docP := bbOpen(t, s, fp)
	_ = bbOpen(t, s, fw)
	l, c := position(t, provider, "SharedLib.One", "One")
	edit, err := s.RenameEdit(context.Background(), &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docP)},
			Position:     protocol.Position{Line: l, Character: c},
		},
		NewName: "Renamed",
	})
	if err != nil || edit == nil {
		t.Fatalf("module rename with open imported bare-call buffer failed: edit=%v err=%v", edit, err)
	}
	gotWorker := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, fw.rel), worker)
	if !strings.Contains(gotWorker, "import SharedLib.Renamed, only: [") {
		t.Fatalf("expected updated import in open worker buffer, got:\n%s", gotWorker)
	}
}

func TestCallHierarchyBareCallsInAttrAndStruct(t *testing.T) {
	const src = `defmodule SharedLib.Config do
  def default_limit(x), do: x * 10
end
defmodule SharedLib.Other do
  def default_limit(x), do: x + 1
end
defmodule MyApp.Worker do
  import SharedLib.Config
  @limit default_limit(5)
  defstruct limit: default_limit(2)
  def limit(), do: {@limit, SharedLib.Other.default_limit(1)}
end
`
	const checks = "\n{50, 2} = MyApp.Worker.limit()\n20 = struct!(MyApp.Worker).limit\n"
	cfg := checkNavigation(t, src, "default_limit", []int{2, 9, 10})
	other := checkNavigation(t, src, "default_limit", []int{5, 11})
	checkElixir(t, src+checks)
	checkElixir(t, cfg+checks)
	checkElixir(t, other+checks)
}

func TestPrepareCallHierarchyAndRenameSelfModule(t *testing.T) {
	const src = `defmodule MyApp.Worker.Tools do
  def decorate(x), do: {:ok, x}
end
defmodule MyApp.Worker do
  import __MODULE__.Tools, only: [decorate: 1]
  def direct(x), do: __MODULE__.Tools.decorate(x)
  def dep(x), do: __MODULE__.Dep.dep_fn(x)
end
`
	const dep = `defmodule MyApp.Worker.Dep do
  def dep_fn(x), do: x
end
`
	f := bbFile{"lib/worker.ex", src}
	fd := bbFile{"deps/dep/lib/dep.ex", dep}
	s, cleanup := bbServer(t, bbFile{"mix.exs", ""}, f, fd)
	defer cleanup()
	doc := bbOpen(t, s, f)
	ctx := context.Background()
	for _, marker := range []string{"only: [decorate: 1]", "__MODULE__.Tools.decorate(x)"} {
		l, c := position(t, src, marker, "decorate")
		items, err := s.PrepareCallHierarchy(ctx, &protocol.CallHierarchyPrepareParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(doc)},
				Position:     protocol.Position{Line: l, Character: c},
			},
		})
		if err != nil || len(items) != 1 || items[0].Name != "MyApp.Worker.Tools.decorate/1" {
			t.Errorf("%s: PrepareCallHierarchy = %+v, %v", marker, items, err)
		}
	}
	ld, cd := position(t, src, "dep_fn(x)", "dep_fn")
	if r := prepareRenameAt(t, s, doc, ld, cd); r != nil {
		t.Errorf("expected nil PrepareRename on __MODULE__.Dep in deps/, got %+v", r)
	}
}

func TestDelegateReferencesUnrestrictedFacadeImport(t *testing.T) {
	const src = `defmodule SharedLib.Target do
  def target_fn(x), do: {:target, x}
end
defmodule SharedLib.Other do
  def run(x, y), do: {x, y}
end
defmodule MyApp.Facade do
  defdelegate run(x), to: SharedLib.Target, as: :target_fn
  defp run(x, y), do: {:local, x, y}
  def other(), do: run(3, 4)
end
defmodule MyApp.Consumer do
  import MyApp.Facade
  import SharedLib.Other
  def unrelated(), do: run(1, 2)
end
`
	checkElixir(t, src+"{1, 2} = MyApp.Consumer.unrelated()\n{:local, 3, 4} = MyApp.Facade.other()\n")
	f := bbFile{"lib/all.ex", src}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	doc := bbOpen(t, s, f)
	l, c := position(t, src, "def target_fn(x)", "target_fn")
	if got := bbLines(referencesAt(t, s, doc, l, c), s.projectRoot); !slices.Equal(got, []string{"lib/all.ex:8"}) {
		t.Errorf("cursor references = %v, want [lib/all.ex:8]", got)
	}
	refs, err := s.ReferenceNames("SharedLib.Target", "target_fn", NameReferenceOptions{Kind: NameKindCallable, FollowDelegates: true})
	if err != nil || len(refs) != 1 || refs[0].Line != 8 {
		t.Errorf("unfiltered ReferenceNames = %+v, %v, want line 8 only", refs, err)
	}
}

func TestParenthesizedAndMultilineDefArityRange(t *testing.T) {
	for label, src := range map[string]string{
		"parenthesized": "defmodule MyApp.Worker do\n  def(run(x, y \\\\ 1), do: x + y)\nend\n",
		"multiline":     "defmodule MyApp.Worker do\n  def\n    run(x, y \\\\ 1), do: x + y\nend\n",
	} {
		t.Run(label, func(t *testing.T) {
			tf := NewTokenizedFile(src)
			l, c := position(t, src, "run", "run")
			lo, hi, ok := tf.arityRangeAt(int(l), int(c), "run")
			if !ok || lo != 1 || hi != 2 {
				t.Errorf("arityRangeAt = (%d, %d, %v), want (1, 2, true)", lo, hi, ok)
			}
		})
	}
}

func TestSharedLineSameCallerDedupe(t *testing.T) {
	const src = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
defmodule MyApp.Worker do
  def multi(0), do: SharedLib.One.decorate(0); def multi(x), do: SharedLib.One.decorate(x)
end
`
	s, cleanup := bbServer(t, bbFile{"lib/worker.ex", src})
	defer cleanup()
	in, err := s.IncomingCalls(context.Background(), &protocol.CallHierarchyIncomingCallsParams{
		Item: protocol.CallHierarchyItem{Data: map[string]string{"module": "SharedLib.One", "function": "decorate", "arity": "1"}},
	})
	if err != nil || len(in) != 1 || len(in[0].FromRanges) != 1 {
		t.Fatalf("IncomingCalls = %+v, %v, want 1 caller with 1 FromRange", in, err)
	}
}

func TestSelfModuleCursorAndElixirPrefixUnified(t *testing.T) {
	const src = `defmodule MyApp.Worker.Tools do
  @type my_t() :: :ok
  def decorate(x), do: {:tools, x}
end
defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
defmodule SharedLib.Helper do
  defmacro __using__(_), do: :ok
end
defmodule MyApp.Worker do
  use SharedLib.Helper
  alias MyApp.Worker.Tools, as: SharedLib
  alias __MODULE__.Tools
  @spec check(__MODULE__.Tools.my_t()) :: :ok
  def check(x), do: Elixir.SharedLib.One.decorate(x)
end
`
	f := bbFile{"lib/worker.ex", src}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	doc := bbOpen(t, s, f)
	ctx := context.Background()

	lm, cm := position(t, src, "alias __MODULE__.Tools", "Tools")
	if r := prepareRenameAt(t, s, doc, lm, cm); r == nil {
		t.Error("PrepareRename on Tools in `alias __MODULE__.Tools` returned nil")
	}
	edit, err := s.RenameEdit(ctx, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(doc)},
			Position:     protocol.Position{Line: lm, Character: cm},
		},
		NewName: "Helpers",
	})
	if err != nil || edit == nil {
		t.Fatalf("RenameEdit on `alias __MODULE__.Tools`: edit=%v err=%v", edit, err)
	}
	edited := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, f.rel), src)
	if !strings.Contains(edited, "defmodule MyApp.Worker.Helpers do") || !strings.Contains(edited, "alias __MODULE__.Helpers") {
		t.Errorf("unexpected module rename output:\n%s", edited)
	}

	// Re-index original for TypeDefinition & CalleesOf checks
	s2, cleanup2 := bbServer(t, f)
	defer cleanup2()
	doc2 := bbOpen(t, s2, f)
	lt, ct := position(t, src, "__MODULE__.Tools.my_t()", "my_t")
	tdefs, err := s2.TypeDefinition(ctx, &protocol.TypeDefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(doc2)},
			Position:     protocol.Position{Line: lt, Character: ct},
		},
	})
	if err != nil || len(tdefs) != 1 || tdefs[0].Range.Start.Line != 1 {
		t.Errorf("TypeDefinition on `__MODULE__.Tools.my_t()` = %+v, %v, want line 2", tdefs, err)
	}
	if out, err := s2.CalleesOf("MyApp.Worker", "check"); err != nil || len(out) != 1 || out[0].Module != "SharedLib.One" {
		t.Errorf("CalleesOf Elixir.SharedLib.One.decorate = %+v, %v, want SharedLib.One", out, err)
	}
}

func TestModuleMembersMultiModulePhantomImportAndInterpCalls(t *testing.T) {
	const src = `defmodule MyApp.User do
  defstruct email: "a@b.com"
  def email(), do: "fn"
end
defmodule SharedLib.Tools do
  def tool_fn(x), do: x
end
defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      import SharedLib.Tools
      def injected_fn(x), do: x
    end
  end
end
defmodule MyApp.WithUse do
  use SharedLib.Base
  alias MyApp.User
  def build(mod), do: struct!(mod)
  def render(), do: "#{build(User).email} #{%User{}.email} #{1..2 |> tool_fn()}"
end
defmodule MyApp.WithoutUse do
  def bad_call(), do: MyApp.WithUse.tool_fn(1)
end
`
	f := bbFile{"lib/multi.ex", src}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	doc := bbOpen(t, s, f)

	if got := s.ModuleMembers("MyApp.WithoutUse"); len(got) != 0 {
		t.Errorf("ModuleMembers(MyApp.WithoutUse) leaked sibling injected defs: %+v", got)
	}
	if got := s.ModuleMembers("MyApp.WithUse"); len(got) != 1 || got[0].Name != "injected_fn" {
		t.Errorf("ModuleMembers(MyApp.WithUse) = %+v, want [injected_fn/1]", got)
	}
	if out, err := s.CalleesOf("MyApp.WithoutUse", "bad_call"); err != nil || len(out) != 0 {
		t.Errorf("CalleesOf phantom Consumer.imported_fn = %+v, %v, want empty", out, err)
	}
	le, ce := position(t, src, "def email()", "email")
	if refs := bbLines(referencesAt(t, s, doc, le, ce), s.projectRoot); len(refs) != 0 {
		t.Errorf("false User.email refs from interp field access: %v", refs)
	}
	out, err := s.CalleesOf("MyApp.WithUse", "render")
	if err != nil {
		t.Fatal(err)
	}
	var calleeNames []string
	for _, cal := range out {
		calleeNames = append(calleeNames, cal.Module+"."+cal.Function)
	}
	slices.Sort(calleeNames)
	if !slices.Equal(calleeNames, []string{"MyApp.WithUse.build", "SharedLib.Tools.tool_fn"}) {
		t.Errorf("render callees = %v, want [MyApp.WithUse.build SharedLib.Tools.tool_fn]", calleeNames)
	}
}
