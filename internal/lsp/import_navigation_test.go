package lsp

import (
	"context"
	"fmt"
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

func TestReviewFindingsUnifiedRegressions(t *testing.T) {
	ctx := context.Background()

	t.Run("1_shadowed_root_qualifier_rename", func(t *testing.T) {
		const toolsSrc = `defmodule Tools do
  def run(), do: :root
end
`
		const otherSrc = `defmodule SharedLib.Other do
  def run(), do: :other
end
`
		const callerSrc = `defmodule MyApp.Caller do
  alias SharedLib.Other, as: Tools
  def both(), do: {Elixir.Tools.run(), Tools.run()}
end
`
		fTools := bbFile{"lib/tools.ex", toolsSrc}
		fOther := bbFile{"lib/other.ex", otherSrc}
		fCaller := bbFile{"lib/caller.ex", callerSrc}
		s, cleanup := bbServer(t, fTools, fOther, fCaller)
		defer cleanup()
		toolsDoc := bbOpen(t, s, fTools)
		bbOpen(t, s, fOther)
		callerDoc := bbOpen(t, s, fCaller)

		l, c := position(t, toolsSrc, "def run()", "run")
		edit := renameAt(t, s, toolsDoc, l, c, "exec")
		gotTools := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, fTools.rel), toolsSrc)
		gotCaller := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, fCaller.rel), callerSrc)
		const wantCaller = `defmodule MyApp.Caller do
  alias SharedLib.Other, as: Tools
  def both(), do: {Elixir.Tools.exec(), Tools.run()}
end
`
		if gotCaller != wantCaller {
			t.Fatalf("shadowed qualifier rename:\n%s\nwant:\n%s", gotCaller, wantCaller)
		}
		if len(edit.Changes[protocol.DocumentURI(callerDoc)]) != 1 {
			t.Fatalf("expected 1 edit on caller line, got %v", edit.Changes[protocol.DocumentURI(callerDoc)])
		}
		t.Run("Elixir", func(t *testing.T) {
			checkElixir(t, gotTools+"\n"+otherSrc+"\n"+gotCaller+"\n{:root, :other} = MyApp.Caller.both()\n")
		})
	})

	t.Run("2_macro_local_alias_and_import_before_quote", func(t *testing.T) {
		const wrongSrc = `defmodule SharedLib.Wrong.Tools do
  def run(), do: :wrong
  def macro_only(), do: :macro
end
`
		const rightSrc = `defmodule SharedLib.Right.Tools do
  def run(), do: :right
end
`
		const innerSrc = `defmodule SharedLib.Inner do
  def inner_fn(), do: :inner
end
`
		const baseSrc = `defmodule SharedLib.Base do
  defmacro __using__(_) do
    alias SharedLib.Wrong.Tools
    import SharedLib.Wrong.Tools, only: [macro_only: 0]
    alias SharedLib.Inner, as: LocalInner
    quote do
      import LocalInner
    end
  end
end
`
		const consumerSrc = `defmodule MyApp.Consumer do
  alias SharedLib.Right.Tools
  use SharedLib.Base
  import Tools
  def go(), do: {run(), inner_fn()}
end
`
		fWrong := bbFile{"lib/wrong.ex", wrongSrc}
		fRight := bbFile{"lib/right.ex", rightSrc}
		fInner := bbFile{"lib/inner.ex", innerSrc}
		fBase := bbFile{"lib/base.ex", baseSrc}
		fConsumer := bbFile{"lib/consumer.ex", consumerSrc}
		s, cleanup := bbServer(t, fWrong, fRight, fInner, fBase, fConsumer)
		defer cleanup()
		bbOpen(t, s, fWrong)
		rightDoc := bbOpen(t, s, fRight)
		bbOpen(t, s, fInner)
		bbOpen(t, s, fBase)
		consumerDoc := bbOpen(t, s, fConsumer)

		cl, cc := position(t, consumerSrc, "def go(), do: {run()", "run")
		defs := definitionAt(t, s, consumerDoc, cl, cc)
		if len(defs) != 1 || defs[0].URI != protocol.DocumentURI(rightDoc) {
			t.Fatalf("Definition(run) = %+v, want %s", defs, rightDoc)
		}
		rl, rc := position(t, rightSrc, "def run()", "run")
		edit := renameAt(t, s, rightDoc, rl, rc, "exec")
		gotRight := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, fRight.rel), rightSrc)
		gotConsumer := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, fConsumer.rel), consumerSrc)
		const wantConsumer = `defmodule MyApp.Consumer do
  alias SharedLib.Right.Tools
  use SharedLib.Base
  import Tools
  def go(), do: {exec(), inner_fn()}
end
`
		if gotConsumer != wantConsumer {
			t.Fatalf("consumer after rename:\n%s\nwant:\n%s", gotConsumer, wantConsumer)
		}
		t.Run("Elixir", func(t *testing.T) {
			checkElixir(t, wrongSrc+"\n"+gotRight+"\n"+innerSrc+"\n"+baseSrc+"\n"+gotConsumer+"\n{:right, :inner} = MyApp.Consumer.go()\n")
		})
	})

	t.Run("3_injected_rename_and_refs_with_type_or_other_arity", func(t *testing.T) {
		const baseSrc = `defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      def status(), do: :ok
      def work(x), do: {:base, x}
    end
  end
end
`
		const workerSrc = `defmodule MyApp.Worker do
  use SharedLib.Base
  @type status() :: :ok
  def work(x, y), do: {x, y}
  def run(), do: status()
end
`
		const callerSrc = `defmodule MyApp.Caller do
  def a(), do: MyApp.Worker.status()
  def b(), do: MyApp.Worker.work(1)
  def c(), do: MyApp.Worker.work(1, 2)
end
`
		fBase := bbFile{"lib/base.ex", baseSrc}
		fWorker := bbFile{"lib/worker.ex", workerSrc}
		fCaller := bbFile{"lib/caller.ex", callerSrc}
		s, cleanup := bbServer(t, fBase, fWorker, fCaller)
		defer cleanup()
		bbOpen(t, s, fBase)
		workerDoc := bbOpen(t, s, fWorker)
		callerDoc := bbOpen(t, s, fCaller)

		for _, tc := range []struct {
			doc     string
			src     string
			linePat string
			token   string
		}{
			{callerDoc, callerSrc, "MyApp.Worker.status()", "status"},
			{callerDoc, callerSrc, "MyApp.Worker.work(1)", "work"},
			{callerDoc, callerSrc, "MyApp.Worker.work(1, 2)", "work"},
			{workerDoc, workerSrc, "def work(x, y)", "work"},
		} {
			l, c := position(t, tc.src, tc.linePat, tc.token)
			if r, err := s.PrepareRename(ctx, &protocol.PrepareRenameParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(tc.doc)},
					Position:     protocol.Position{Line: l, Character: c},
				},
			}); err != nil || r != nil {
				t.Errorf("PrepareRename(%s) = %v, %v, want nil, nil", tc.linePat, r, err)
			}
			if edit, err := s.Rename(ctx, &protocol.RenameParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(tc.doc)},
					Position:     protocol.Position{Line: l, Character: c},
				},
				NewName: "renamed",
			}); err == nil || edit != nil {
				t.Errorf("Rename(%s) succeeded unexpectedly: edit=%v err=%v", tc.linePat, edit, err)
			}
		}

		sl, sc := position(t, callerSrc, "MyApp.Worker.status()", "status")
		statusRefs := bbLines(referencesAt(t, s, callerDoc, sl, sc), s.projectRoot)
		slices.Sort(statusRefs)
		if !slices.Equal(statusRefs, []string{"lib/caller.ex:2", "lib/worker.ex:5"}) {
			t.Errorf("References(MyApp.Worker.status) = %v, want [lib/caller.ex:2 lib/worker.ex:5]", statusRefs)
		}
		wl, wc := position(t, callerSrc, "MyApp.Worker.work(1)", "work")
		work1Refs := bbLines(referencesAt(t, s, callerDoc, wl, wc), s.projectRoot)
		if !slices.Equal(work1Refs, []string{"lib/caller.ex:3"}) {
			t.Errorf("References(MyApp.Worker.work/1) = %v, want [lib/caller.ex:3]", work1Refs)
		}
		items, err := s.PrepareCallHierarchy(ctx, &protocol.CallHierarchyPrepareParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(callerDoc)},
				Position:     protocol.Position{Line: wl, Character: wc},
			},
		})
		if err != nil || len(items) != 1 || items[0].Range.Start.Line != 4 {
			t.Errorf("PrepareCallHierarchy(MyApp.Worker.work/1) = %+v, %v, want lib/base.ex:5", items, err)
		}
	})

	t.Run("4_aliased_injector_reverse_discovery", func(t *testing.T) {
		const toolsSrc = `defmodule SharedLib.Tools do
  def work(), do: :target
end
`
		const decoySrc = `defmodule SharedLib.Decoy do
  def work(), do: :decoy
end
`
		const rootSrc = `defmodule SharedLib.Root do
  defmacro __using__(_) do
    quote do
      alias SharedLib.App.Base
    end
  end
end
`
		const baseSrc = `defmodule SharedLib.App.Base do
  defmacro __using__(_) do
    quote do
      alias SharedLib.Tools
    end
  end
end
`
		const consumerSrc = `defmodule MyApp.Consumer do
  use SharedLib.Root
  use Base
  def run(), do: {Tools.work(), SharedLib.Decoy.work()}
end
`
		fTools := bbFile{"lib/tools.ex", toolsSrc}
		fDecoy := bbFile{"lib/decoy.ex", decoySrc}
		fRoot := bbFile{"lib/root.ex", rootSrc}
		fBase := bbFile{"lib/base.ex", baseSrc}
		fConsumer := bbFile{"lib/consumer.ex", consumerSrc}
		s, cleanup := bbServer(t, fTools, fDecoy, fRoot, fBase, fConsumer)
		defer cleanup()
		toolsDoc := bbOpen(t, s, fTools)
		bbOpen(t, s, fDecoy)
		bbOpen(t, s, fRoot)
		bbOpen(t, s, fBase)
		bbOpen(t, s, fConsumer)

		tl, tc := position(t, toolsSrc, "def work()", "work")
		refs := bbLines(referencesAt(t, s, toolsDoc, tl, tc), s.projectRoot)
		if !slices.Equal(refs, []string{"lib/consumer.ex:4"}) {
			t.Fatalf("References(SharedLib.Tools.work) = %v, want [lib/consumer.ex:4]", refs)
		}
		edit := renameAt(t, s, toolsDoc, tl, tc, "exec")
		gotTools := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, fTools.rel), toolsSrc)
		gotConsumer := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, fConsumer.rel), consumerSrc)
		const wantConsumer = `defmodule MyApp.Consumer do
  use SharedLib.Root
  use Base
  def run(), do: {Tools.exec(), SharedLib.Decoy.work()}
end
`
		if gotConsumer != wantConsumer {
			t.Fatalf("consumer after rename:\n%s\nwant:\n%s", gotConsumer, wantConsumer)
		}
		t.Run("Elixir", func(t *testing.T) {
			checkElixir(t, gotTools+"\n"+decoySrc+"\n"+rootSrc+"\n"+baseSrc+"\n"+gotConsumer+"\n{:target, :decoy} = MyApp.Consumer.run()\n")
		})
	})

	t.Run("5_injected_alias_overriding_earlier_explicit_alias", func(t *testing.T) {
		const oneSrc = `defmodule SharedLib.One do
  def work(), do: :one
end
`
		const twoSrc = `defmodule SharedLib.Two do
  def work(), do: :two
end
`
		const baseSrc = `defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      alias SharedLib.Two, as: Tools
    end
  end
end
`
		const workerSrc = `defmodule MyApp.Worker do
  alias SharedLib.One, as: Tools
  use SharedLib.Base
  def run(), do: Tools.work()
end
`
		fOne := bbFile{"lib/one.ex", oneSrc}
		fTwo := bbFile{"lib/two.ex", twoSrc}
		fBase := bbFile{"lib/base.ex", baseSrc}
		fWorker := bbFile{"lib/worker.ex", workerSrc}
		s, cleanup := bbServer(t, fOne, fTwo, fBase, fWorker)
		defer cleanup()
		oneDoc := bbOpen(t, s, fOne)
		twoDoc := bbOpen(t, s, fTwo)
		bbOpen(t, s, fBase)
		bbOpen(t, s, fWorker)

		l1, c1 := position(t, oneSrc, "def work()", "work")
		if refs1 := bbLines(referencesAt(t, s, oneDoc, l1, c1), s.projectRoot); len(refs1) != 0 {
			t.Errorf("References(SharedLib.One.work) = %v, want empty", refs1)
		}
		l2, c2 := position(t, twoSrc, "def work()", "work")
		refs2 := bbLines(referencesAt(t, s, twoDoc, l2, c2), s.projectRoot)
		if !slices.Equal(refs2, []string{"lib/worker.ex:4"}) {
			t.Fatalf("References(SharedLib.Two.work) = %v, want [lib/worker.ex:4]", refs2)
		}
		edit := renameAt(t, s, twoDoc, l2, c2, "exec")
		gotTwo := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, fTwo.rel), twoSrc)
		gotWorker := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, fWorker.rel), workerSrc)
		const wantWorker = `defmodule MyApp.Worker do
  alias SharedLib.One, as: Tools
  use SharedLib.Base
  def run(), do: Tools.exec()
end
`
		if gotWorker != wantWorker {
			t.Fatalf("worker after rename:\n%s\nwant:\n%s", gotWorker, wantWorker)
		}
		t.Run("Elixir", func(t *testing.T) {
			checkElixir(t, oneSrc+"\n"+gotTwo+"\n"+baseSrc+"\n"+gotWorker+"\n:two = MyApp.Worker.run()\n")
		})
	})

	t.Run("6_semicolon_after_use_option_and_unknown_shared_key", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			c2   string
		}{
			{"semicolon_option", "defmodule MyApp.C2 do\n  use SharedLib.Base, mod: SharedLib.Two; def go(), do: run()\nend\n"},
			{"dynamic_option", "defmodule MyApp.C2 do\n  use SharedLib.Base, mod: pick_mod()\n  def go(), do: run()\nend\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fOne := bbFile{"lib/one.ex", "defmodule SharedLib.One do\n  def run(), do: :one\nend\n"}
				fTwo := bbFile{"lib/two.ex", "defmodule SharedLib.Two do\n  def run(), do: :two\nend\n"}
				fBase := bbFile{"lib/base.ex", "defmodule SharedLib.Base do\n  defmacro __using__(opts) do\n    m = Keyword.get(opts, :mod, SharedLib.One)\n    quote do\n      import unquote(m), only: [run: 0]\n    end\n  end\nend\n"}
				fC1 := bbFile{"lib/c1.ex", "defmodule MyApp.C1 do\n  use SharedLib.Base\n  def go(), do: run()\nend\n"}
				fC2 := bbFile{"lib/c2.ex", tc.c2}
				s, cleanup := bbServer(t, fOne, fTwo, fBase, fC1, fC2)
				defer cleanup()
				oneDoc := bbOpen(t, s, fOne)
				bbOpen(t, s, fTwo)
				bbOpen(t, s, fBase)
				bbOpen(t, s, fC1)
				bbOpen(t, s, fC2)

				edit, err := s.Rename(ctx, &protocol.RenameParams{
					TextDocumentPositionParams: protocol.TextDocumentPositionParams{
						TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(oneDoc)},
						Position:     protocol.Position{Line: 1, Character: 6},
					},
					NewName: "exec",
				})
				if err == nil || edit != nil {
					t.Fatalf("expected shared-key rename refusal for %s, got edit=%v err=%v", tc.name, edit, err)
				}
			})
		}
	})

	t.Run("7_disabled_and_nested_unquotes", func(t *testing.T) {
		const src = `defmodule MyApp.Quotes do
  def helper(), do: :evaluated
  def q_disabled(), do: quote(unquote: false, do: unquote(__MODULE__.helper()))
  def q_bind(), do: quote(bind_quoted: [x: __MODULE__.helper()], do: {x, unquote(__MODULE__.helper())})
  def q_nested() do
    quote do
      quote do
        unquote(__MODULE__.helper())
      end
    end
  end
end
`
		f := bbFile{"lib/quotes.ex", src}
		s, cleanup := bbServer(t, f)
		defer cleanup()
		doc := bbOpen(t, s, f)

		hl, hc := position(t, src, "def helper()", "helper")
		refs := bbLines(referencesAt(t, s, doc, hl, hc), s.projectRoot)
		if !slices.Equal(refs, []string{"lib/quotes.ex:4"}) {
			t.Fatalf("References(helper) = %v, want [lib/quotes.ex:4]", refs)
		}
		edit := renameAt(t, s, doc, hl, hc, "renamed")
		got := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, f.rel), src)
		const want = `defmodule MyApp.Quotes do
  def renamed(), do: :evaluated
  def q_disabled(), do: quote(unquote: false, do: unquote(__MODULE__.helper()))
  def q_bind(), do: quote(bind_quoted: [x: __MODULE__.renamed()], do: {x, unquote(__MODULE__.helper())})
  def q_nested() do
    quote do
      quote do
        unquote(__MODULE__.helper())
      end
    end
  end
end
`
		if got != want {
			t.Fatalf("disabled/nested unquote rename:\n%s\nwant:\n%s", got, want)
		}
		t.Run("Elixir", func(t *testing.T) {
			checkElixir(t, got+"\n:evaluated = MyApp.Quotes.renamed()\n_ = MyApp.Quotes.q_disabled()\n_ = MyApp.Quotes.q_bind()\n_ = MyApp.Quotes.q_nested()\n")
		})
	})

	t.Run("8_interpolation_field_cursor", func(t *testing.T) {
		const src = `defmodule MyApp.User do
  def email(), do: :fn
end
defmodule MyApp.View do
  def build(_), do: %{email: "a@b.com"}
  def render(), do: "#{build(MyApp.User).email}"
end
`
		f := bbFile{"lib/view.ex", src}
		s, cleanup := bbServer(t, f)
		defer cleanup()
		doc := bbOpen(t, s, f)

		l, c := position(t, src, "build(MyApp.User).email", "email")
		if defs := definitionAt(t, s, doc, l, c); len(defs) != 0 {
			t.Errorf("Definition on interpolated field = %+v, want empty", defs)
		}
		if r, err := s.PrepareRename(ctx, &protocol.PrepareRenameParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(doc)},
				Position:     protocol.Position{Line: l, Character: c},
			},
		}); err != nil || r != nil {
			t.Errorf("PrepareRename on interpolated field = %v, %v, want nil, nil", r, err)
		}
	})

	t.Run("9_range_operator_in_interpolation_and_import_rename", func(t *testing.T) {
		const cfgSrc = `defmodule SharedLib.Config do
  def max_val(), do: 3
end
`
		const viewSrc = `defmodule MyApp.View do
  import SharedLib.Config
  def limit(), do: 2
  def render(), do: "#{inspect(1..limit())}"
  def span(), do: Enum.to_list(1..max_val())
end
`
		const rangeOnlySrc = `defmodule MyApp.RangeOnly do
  import SharedLib.Config
  def r(), do: Enum.to_list(1..max_val())
end
`
		fCfg := bbFile{"lib/cfg.ex", cfgSrc}
		fView := bbFile{"lib/view.ex", viewSrc}
		fRange := bbFile{"lib/range_only.ex", rangeOnlySrc}
		s, cleanup := bbServer(t, fCfg, fView, fRange)
		defer cleanup()
		cfgDoc := bbOpen(t, s, fCfg)
		viewDoc := bbOpen(t, s, fView)
		bbOpen(t, s, fRange)

		callees, err := s.CalleesOf("MyApp.View", "render")
		if err != nil || len(callees) != 1 || callees[0].Function != "limit" {
			t.Fatalf("CalleesOf(MyApp.View.render) = %+v, %v, want [MyApp.View.limit]", callees, err)
		}
		ll, lc := position(t, viewSrc, "def limit()", "limit")
		editLimit := renameAt(t, s, viewDoc, ll, lc, "cap")
		gotView1 := bufferAfterEdits(t, editLimit, filepath.Join(s.projectRoot, fView.rel), viewSrc)
		if !strings.Contains(gotView1, `"#{inspect(1..cap())}"`) {
			t.Fatalf("interp range rename missed limit():\n%s", gotView1)
		}

		ml, mc := position(t, cfgSrc, "def max_val()", "max_val")
		editMax := renameAt(t, s, cfgDoc, ml, mc, "top_val")
		gotCfg := bufferAfterEdits(t, editMax, filepath.Join(s.projectRoot, fCfg.rel), cfgSrc)
		gotRange := bufferAfterEdits(t, editMax, filepath.Join(s.projectRoot, fRange.rel), rangeOnlySrc)
		const wantRange = `defmodule MyApp.RangeOnly do
  import SharedLib.Config
  def r(), do: Enum.to_list(1..top_val())
end
`
		if gotRange != wantRange {
			t.Fatalf("range-only consumer after rename:\n%s\nwant:\n%s", gotRange, wantRange)
		}
		t.Run("Elixir", func(t *testing.T) {
			checkElixir(t, gotCfg+"\n"+gotRange+"\n[1, 2, 3] = MyApp.RangeOnly.r()\n")
		})
	})

	t.Run("10_default_arg_delegate_outgoing_callees", func(t *testing.T) {
		fImpl := bbFile{"lib/impl.ex", "defmodule SharedLib.Impl do\n  def run(x, opts), do: {x, opts}\nend\n"}
		fFacade := bbFile{"lib/facade.ex", "defmodule SharedLib.Facade do\n  defdelegate run(x, opts \\\\ []), to: SharedLib.Impl\nend\n"}
		fCaller := bbFile{"lib/caller.ex", "defmodule MyApp.Caller do\n  def go(), do: SharedLib.Facade.run(1)\nend\n"}
		s, cleanup := bbServer(t, fImpl, fFacade, fCaller)
		defer cleanup()
		callees, err := s.CalleesOf("MyApp.Caller", "go")
		if err != nil || len(callees) != 1 || callees[0].Module != "SharedLib.Facade" || callees[0].Function != "run" || callees[0].Arity != 1 {
			t.Fatalf("CalleesOf(MyApp.Caller.go) = %+v, %v, want [SharedLib.Facade.run/1]", callees, err)
		}
	})

	t.Run("11_same_line_typespec_and_def", func(t *testing.T) {
		const helperSrc = `defmodule SharedLib.Helpers do
  def ext_fn(), do: :ext
end
`
		const workerSrc = `defmodule MyApp.Worker do
  import SharedLib.Helpers
  @type status() :: :ok
  def status(), do: :ok
  @spec run() :: status(); def run(), do: {helper(), ext_fn(), status()}
  defp helper(), do: :local
end
`
		fHelper := bbFile{"lib/helpers.ex", helperSrc}
		fWorker := bbFile{"lib/worker.ex", workerSrc}
		s, cleanup := bbServer(t, fHelper, fWorker)
		defer cleanup()
		helperDoc := bbOpen(t, s, fHelper)
		workerDoc := bbOpen(t, s, fWorker)

		callees, err := s.CalleesOf("MyApp.Worker", "run")
		if err != nil || len(callees) != 3 {
			t.Fatalf("CalleesOf(MyApp.Worker.run) = %+v, %v, want 3 callees", callees, err)
		}
		tl, tc := position(t, workerSrc, "@spec run() :: status()", "status")
		tdefs := definitionAt(t, s, workerDoc, tl, tc)
		if len(tdefs) != 1 || tdefs[0].Range.Start.Line != 2 {
			t.Errorf("Definition(@spec status) = %+v, want line 3 (@type)", tdefs)
		}
		cl := tl
		cc := uint32(strings.LastIndex(strings.Split(workerSrc, "\n")[cl], "status"))
		cdefs := definitionAt(t, s, workerDoc, cl, cc)
		if len(cdefs) != 1 || cdefs[0].Range.Start.Line != 3 {
			t.Errorf("Definition(def body status) = %+v, want line 4 (def)", cdefs)
		}
		for _, name := range []string{"status", "helper"} {
			l, c := position(t, workerSrc, name+"(), do:", name)
			if got := bbLines(referencesAt(t, s, workerDoc, l, c), s.projectRoot); !slices.Equal(got, []string{"lib/worker.ex:5"}) {
				t.Errorf("%s/0 references = %v, want the call after the spec", name, got)
			}
		}
		hl, hc := position(t, helperSrc, "def ext_fn()", "ext_fn")
		edit := renameAt(t, s, helperDoc, hl, hc, "renamed_ext")
		gotWorker := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, fWorker.rel), workerSrc)
		if !strings.Contains(gotWorker, "renamed_ext()") {
			t.Fatalf("rename skipped imported call after same-line @spec:\n%s", gotWorker)
		}
	})

	t.Run("12_shared_line_qualified_quoted_and_delegate_callers", func(t *testing.T) {
		const baseSrc = `defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      def work(), do: :ok
    end
  end
end
`
		const implSrc = `defmodule SharedLib.Impl do
  def target(), do: :ok
end
`
		const facadeSrc = `defmodule SharedLib.Facade do
  defdelegate target(), to: SharedLib.Impl
end
`
		const workerSrc = `defmodule MyApp.Worker do
  use SharedLib.Base
end
`
		const callerSrc = `defmodule MyApp.Caller do
  def a(), do: MyApp.Worker.work(); def b(), do: MyApp.Worker.work()
  def c(), do: SharedLib.Facade.target(); def d(), do: SharedLib.Facade.target()
end
`
		fBase := bbFile{"lib/base.ex", baseSrc}
		fImpl := bbFile{"lib/impl.ex", implSrc}
		fFacade := bbFile{"lib/facade.ex", facadeSrc}
		fWorker := bbFile{"lib/worker.ex", workerSrc}
		fCaller := bbFile{"lib/caller.ex", callerSrc}
		s, cleanup := bbServer(t, fBase, fImpl, fFacade, fWorker, fCaller)
		defer cleanup()
		baseDoc := bbOpen(t, s, fBase)
		implDoc := bbOpen(t, s, fImpl)
		bbOpen(t, s, fFacade)
		bbOpen(t, s, fWorker)
		bbOpen(t, s, fCaller)

		bl, bc := position(t, baseSrc, "def work()", "work")
		qItems, err := s.PrepareCallHierarchy(ctx, &protocol.CallHierarchyPrepareParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(baseDoc)},
				Position:     protocol.Position{Line: bl, Character: bc},
			},
		})
		if err != nil || len(qItems) != 1 {
			t.Fatalf("PrepareCallHierarchy(work) = %+v, %v", qItems, err)
		}
		qIn, err := s.IncomingCalls(ctx, &protocol.CallHierarchyIncomingCallsParams{Item: qItems[0]})
		if err != nil || len(qIn) != 2 {
			t.Fatalf("IncomingCalls(quoted work) = %+v, %v, want 2 callers (a and b)", qIn, err)
		}

		il, ic := position(t, implSrc, "def target()", "target")
		dItems, err := s.PrepareCallHierarchy(ctx, &protocol.CallHierarchyPrepareParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(implDoc)},
				Position:     protocol.Position{Line: il, Character: ic},
			},
		})
		if err != nil || len(dItems) != 1 {
			t.Fatalf("PrepareCallHierarchy(target) = %+v, %v", dItems, err)
		}
		dIn, err := s.IncomingCalls(ctx, &protocol.CallHierarchyIncomingCallsParams{Item: dItems[0]})
		if err != nil || len(dIn) != 3 {
			t.Fatalf("IncomingCalls(delegated target) = %+v, %v, want 3 callers (Facade.target, Caller.c, Caller.d)", dIn, err)
		}
	})

	t.Run("13_multi_module_consumer_quoted_references_linear", func(t *testing.T) {
		measure := func(n int) float64 {
			const baseSrc = "defmodule SharedLib.Base do\n  defmacro __using__(_) do\n    quote do\n      def work(x), do: x\n    end\n  end\nend\n"
			var b strings.Builder
			for i := range n {
				fmt.Fprintf(&b, "defmodule MyApp.Consumer%d do\n  use SharedLib.Base\n  def run(x), do: work(x)\nend\n", i)
			}
			fBase := bbFile{"lib/base.ex", baseSrc}
			fConsumers := bbFile{"lib/consumers.ex", b.String()}
			s, cleanup := bbServer(t, fBase, fConsumers)
			defer cleanup()
			baseDoc := bbOpen(t, s, fBase)
			bbOpen(t, s, fConsumers)
			// Warm caches once, then count per-request allocations.
			_ = referencesAt(t, s, baseDoc, 3, 10)
			return testing.AllocsPerRun(3, func() {
				locs := referencesAt(t, s, baseDoc, 3, 10)
				if len(locs) != n {
					t.Fatalf("got %d refs, want %d", len(locs), n)
				}
			})
		}
		small := measure(8)
		large := measure(32) // 4x modules: linear stays well under 6x, quadratic is ~16x
		if large > small*6 {
			t.Fatalf("multi-module quoted references allocated %.0f objects for 32 modules vs %.0f for 8 (quadratic growth)", large, small)
		}
	})
}
