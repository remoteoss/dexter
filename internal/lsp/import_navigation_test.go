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
