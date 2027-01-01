package lsp

import "testing"

func TestNavigationImportAndUseSameModule(t *testing.T) {
	const src = `defmodule SharedLib.One do
  def tag(value), do: {:one, value}
  defmacro __using__(_) do
    quote do
      def helper(), do: :ok
    end
  end
end
defmodule SharedLib.Two do
  def tag(other), do: {:two, other}
end
defmodule SharedLib.Tools do
  def extra(x), do: {:extra, x}
  defmacro __using__(_) do
    quote do
      import SharedLib.Two
    end
  end
end
` + hierarchyWorkerFile + `defmodule MyApp.Direct do
  alias SharedLib.One, as: First
  import First, only: [tag: 1]
  use SharedLib.One
  def run(x), do: tag(x)
  def local(x) do
    import First, except: [tag: 1]
    import SharedLib.Two
    tag(x)
  end
  def next(x), do: tag(x)
end
defmodule MyApp.Worker do
  use SharedLib.Tools
  import SharedLib.Tools
  def run(x), do: tag(x)
  def local(x) do
    alias SharedLib.Tools, as: T
    import T, only: [extra: 1]
    {tag(x), extra(x)}
  end
end
`
	const checks = `
{:one, 1} = MyApp.Direct.run(1)
{:two, 2} = MyApp.Direct.local(2)
{:one, 3} = MyApp.Direct.next(3)
{:two, 4} = MyApp.Worker.run(4)
{{:two, 5}, {:extra, 5}} = MyApp.Worker.local(5)
`
	t.Run("split", func(t *testing.T) {
		checkHierarchyAgainstElixir(t, src, checks, nil, "SharedLib.One.tag/1", "SharedLib.Two.tag/1", "SharedLib.Tools.extra/1")
	})
	t.Run("import_then_use", func(t *testing.T) {
		renamed := checkNavigationSites(t, src, "tag", navigationSites{lines: []int{2, 23, 25, 31}, except: []int{27}})
		t.Run("Elixir", func(t *testing.T) { checkElixir(t, renamed+checks) })
	})
	t.Run("use_then_import", func(t *testing.T) {
		renamed := checkNavigation(t, src, "tag", []int{10, 29, 36, 40})
		t.Run("Elixir", func(t *testing.T) { checkElixir(t, renamed+checks) })
	})
}
