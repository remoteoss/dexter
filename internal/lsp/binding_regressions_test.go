package lsp

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

// A second expansion is not a cycle. A wrapper can restore both imports
// and aliases introduced by another macro after a local customization.
func TestNavigationRepeatedUse(t *testing.T) {
	const providers = `defmodule SharedLib.One do
  def decorate(x), do: {:one, x}
end
defmodule SharedLib.Two do
  def decorate(x), do: {:two, x}
end
defmodule SharedLib.Helpers do
  defmacro __using__(_) do
    quote do
      import SharedLib.One, only: [decorate: 1]
      alias SharedLib.One, as: Tools
    end
  end
end
`
	const wrapper = `defmodule SharedLib.Wrapper do
  defmacro __using__(_) do
    quote do
      use SharedLib.Helpers
      import SharedLib.One, only: []
      alias SharedLib.Two, as: Tools
      use SharedLib.Helpers
    end
  end
end
`
	const worker = `defmodule MyApp.Worker do
  use SharedLib.Wrapper
  def run(x), do: decorate(x)
  def remote(x), do: Tools.decorate(x)
end
`
	const checks = "{:one, 1} = MyApp.Worker.run(1)\n{:one, 2} = MyApp.Worker.remote(2)\n"
	const src = providers + wrapper + worker
	t.Run("original", func(t *testing.T) { checkElixir(t, src+checks) })
	files := []bbFile{{"lib/providers.ex", providers}, {"lib/wrapper.ex", wrapper}, {"lib/worker.ex", worker}}
	s, cleanup := bbServer(t, files...)
	defer cleanup()
	target := hierarchyNode{files[0], "SharedLib.One", "decorate", 1, 2}
	for _, call := range []struct {
		name string
		line int
	}{{"run", 3}, {"remote", 4}} {
		caller := hierarchyNode{files[2], "MyApp.Worker", call.name, 1, call.line}
		caller.check(t, s, files[2], "def "+call.name, "def", nil, []hierarchyEdge{{target, call.line}})
	}
	renamed := checkNavigation(t, src, "decorate", []int{2, 10, 27, 28})
	t.Run("renamed", func(t *testing.T) { checkElixir(t, renamed+checks) })
}

func TestNavigationNestedUseOwnership(t *testing.T) {
	base := bbFile{"lib/base.ex", `defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      def decorate(parent), do: {:parent, parent}
      import SharedLib.Tools, only: [other: 1]
      alias SharedLib.Tools
    end
  end
end
`}
	tools := bbFile{"lib/tools.ex", `defmodule SharedLib.Tools do
  def decorate(child), do: {:child, child}
  def other(x), do: x
end
`}
	worker := bbFile{"lib/worker.ex", `defmodule MyApp.Parent do
  use SharedLib.Base
  def before(x), do: decorate(x)
  defmodule Child do
    def inherited(x), do: other(x)
    import Tools
    def run(x), do: decorate(x)
  end
  def again(x), do: decorate(x)
end
`}
	const checks = `{:parent, 1} = MyApp.Parent.before(1)
{:child, 2} = MyApp.Parent.Child.run(2)
3 = MyApp.Parent.Child.inherited(3)
{:parent, 4} = MyApp.Parent.again(4)
`
	t.Run("original", func(t *testing.T) { checkElixir(t, tools.src+base.src+worker.src+checks) })
	s, cleanup := bbServer(t, tools, base, worker)
	defer cleanup()
	doc := bbOpen(t, s, worker)
	bbOpen(t, s, tools)
	bbOpen(t, s, base)
	child := hierarchyNode{worker, "MyApp.Parent.Child", "run", 1, 7}
	target := hierarchyNode{tools, "SharedLib.Tools", "decorate", 1, 2}
	child.check(t, s, worker, "def run", "def", nil, []hierarchyEdge{{target, 7}})
	target.check(t, s, worker, "def run(x), do: decorate(x)", "def", []hierarchyEdge{{child, 7}}, nil)
	if out, err := s.CalleesOf(child.module, "inherited"); err != nil || len(out) != 1 || out[0].Module != target.module || out[0].Function != "other" {
		t.Errorf("lost inherited import: %+v, %v", out, err)
	}
	l, c := bbPos(t, worker.src, "before(x), do: decorate(x)", "decorate")
	refs := bbLines(referencesAt(t, s, doc, l, c), s.projectRoot)
	slices.Sort(refs)
	if !slices.Equal(refs, []string{"lib/worker.ex:3", "lib/worker.ex:9"}) {
		t.Errorf("parent references = %v", refs)
	}
	l, c = position(t, worker.src, "run(x), do: decorate(x)", "decorate")
	if got := bbLines(definitionAt(t, s, doc, l, c), s.projectRoot); !slices.Equal(got, []string{"lib/tools.ex:2"}) {
		t.Fatalf("child definition = %v", got)
	}
	h := navigationHead{module: target.module, name: target.name, params: "child", kind: "def", line: target.line, arity: 1}
	h.checkArguments(t, s, protocol.DocumentURI(doc), l, c, child.module, "    def run(x), do: decorate(x)", filepath.Join(s.projectRoot, tools.rel))
	if hover := hoverAt(t, s, doc, l, c); hover == nil || !strings.Contains(hover.Contents.Value, "def decorate(child)") {
		t.Errorf("child hover = %v", hover)
	}
	if prepareRenameAt(t, s, doc, l, c) == nil {
		t.Fatal("missing rename on imported call")
	}
	edit := renameAt(t, s, doc, l, c, "execute")
	if edit == nil || len(edit.Changes) != 2 {
		t.Fatalf("unexpected rename: %+v", edit)
	}
	a := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, tools.rel), tools.src)
	b := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, worker.rel), worker.src)
	if a != strings.Replace(tools.src, "decorate", "execute", 1) || b != strings.Replace(worker.src, "run(x), do: decorate", "run(x), do: execute", 1) {
		t.Fatalf("unexpected edits:\n%s%s", a, b)
	}
	t.Run("renamed", func(t *testing.T) { checkElixir(t, a+base.src+b+checks) })
}

func TestNavigationQualifiedSpecAndCall(t *testing.T) {
	const src = `defmodule SharedLib.Tools do
  @type decorate(t) :: {:ok, t}
  def decorate(x), do: {:ok, x}
end
defmodule MyApp.Worker do
  @spec run(integer()) :: SharedLib.Tools.decorate(integer()); def run(x), do: SharedLib.Tools.decorate(x)
  @spec again(integer()) :: SharedLib.Tools.decorate(integer())
  def again(x), do: SharedLib.Tools.decorate(x)
end
`
	renamed := checkNavigationSites(t, src, "decorate", navigationSites{lines: []int{3, 6, 8}, lastOnLines: []int{6}})
	checkElixir(t, renamed+"{:ok, 1} = MyApp.Worker.run(1)\n")
}

func TestNavigationBeforeUseSameLine(t *testing.T) {
	const src = `defmodule SharedLib.Base do
  defmacro __using__(_) do
    quote do
      def decorate(x), do: {:ok, x}
    end
  end
end
defmodule MyApp.Worker do
  def run(x), do: decorate(x); use SharedLib.Base
  def again(x), do: decorate(x)
end
`
	f := bbFile{"lib/worker.ex", src}
	s, cleanup := bbServer(t, f)
	defer cleanup()
	l, c := bbPos(t, src, "def decorate(x)", "decorate")
	got := bbLines(referencesAt(t, s, bbOpen(t, s, f), l, c), s.projectRoot)
	if !slices.Equal(got, []string{"lib/worker.ex:9", "lib/worker.ex:10"}) {
		t.Errorf("references before and after use = %v", got)
	}
	checkElixir(t, src+"{:ok, 1} = MyApp.Worker.run(1)\n")
}
