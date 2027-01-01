package lsp

import (
	"fmt"
	"strings"
	"testing"
)

// Each provider exports both arities of the same function and guard. Vary
// who supplies /1 independently of which import comes first. Reuse exactly
// the same directives directly and through two levels of __using__.
func TestCallHierarchyBindingMatrix(t *testing.T) {
	var providers, workers, checks strings.Builder
	var targets, callers []string
	for _, mod := range []string{"SharedLib.One", "SharedLib.Two"} {
		fmt.Fprintf(&providers, `defmodule %s do
  defguard valid(x) when x == __MODULE__
  defguard valid(x, y) when x != y and y == __MODULE__
  def decorate(x), do: {__MODULE__, x}
  def decorate(x, y), do: {__MODULE__, x, y}
end
`, mod)
		for _, name := range []string{"valid/1", "valid/2", "decorate/1", "decorate/2"} {
			targets = append(targets, mod+"."+name)
		}
	}

	worker := func(mod, setup, unary, binary string) {
		fmt.Fprintf(&workers, "defmodule %s do\n  %s\n", mod, setup)
		fmt.Fprintf(&checks, `x = SharedLib.%s
y = SharedLib.%s
outer = {{x, x}, {y, x, y}}
inner = {{y, y}, true, true, {y, y}, {x, y, x}}
`, unary, binary)
		// The inner import must stay bound when Tools is rebound. Check
		// both the sibling branch and the restored scope, including a capture.
		for _, scope := range []struct{ name, start, next, end string }{
			{"branch", "case swap do\n      true ->", "false ->", "end"},
			{"keyword", "if swap, do: (", "), else: (", ")"},
		} {
			fmt.Fprintf(&workers, `  def %s(x, y, swap) when valid(x) and valid(x, y) do
    before = {decorate(x), x |> decorate(y)}
    inside = %s
        import Tools, only: [valid: 2, decorate: 2]
        alias SharedLib.%s, as: Tools; import Tools, only: [valid: 1, decorate: 1]
        remote = Tools.decorate(y)
        {remote, valid(y), valid(y, x), decorate(y), y |> decorate(x)}
      %s
        {Tools.decorate(x), x |> decorate(y)}
    %s
    remote = Tools.decorate(x)
    restored = &decorate/1
    {before, inside, remote, restored.(x), {decorate(x), decorate(x, y)}}
  end
`, scope.name, scope.start, binary, scope.next, scope.end)
			caller := mod + "." + scope.name
			callers = append(callers, caller+"/3")
			fmt.Fprintf(&checks, `{^outer, ^inner, {^x, ^x}, {^x, ^x}, ^outer} = %s(x, y, true)
{^outer, ^outer, {^x, ^x}, {^x, ^x}, ^outer} = %s(x, y, false)
`, caller, caller)
		}
		workers.WriteString("end\n")
	}

	for _, order := range [][2]string{{"One", "Two"}, {"Two", "One"}} {
		unary, binary := order[0], order[1]
		for _, filter := range []struct{ name, unary, binary string }{
			{"Only", "only: [valid: 1, decorate: 1]", "only: [valid: 2, decorate: 2]"},
			{"Except", "except: [valid: 2, decorate: 2]", "except: [valid: 1, decorate: 1]"},
		} {
			one := "import Tools, " + filter.unary
			two := "import SharedLib." + binary + ", " + filter.binary
			for _, imports := range []struct{ order, directives string }{
				{"UnaryFirst", one + "; " + two}, {"BinaryFirst", two + "; " + one},
			} {
				id := filter.name + unary + imports.order
				bindings := "alias SharedLib." + unary + ", as: Tools; " + imports.directives
				fmt.Fprintf(&providers, `defmodule SharedLib.Base%[1]s do
  defmacro __using__(_) do
    quote do
      %[2]s
    end
  end
end
defmodule SharedLib.Layer%[1]s do
  defmacro __using__(_) do
    quote do
      use SharedLib.Base%[1]s
    end
  end
end
`, id, bindings)
				worker("MyApp.Direct"+id, bindings, unary, binary)
				worker("MyApp.Nested"+id, "use SharedLib.Layer"+id, unary, binary)
			}
		}
	}
	t.Logf("checking %d binding combinations", len(callers))
	src := providers.String() + hierarchyWorkerFile + workers.String()
	checkHierarchyAgainstElixir(t, src, checks.String(), nil, append(callers, targets...)...)
}
