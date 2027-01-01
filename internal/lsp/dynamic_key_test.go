package lsp

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const keyTools = `defmodule SharedLib.Tools do
  def tag(x), do: {:tools, x}
end
`

const keyOther = `defmodule SharedLib.Other do
  def tag(x), do: {:other, x}
end
`

const keyInjector = `defmodule SharedLib.Options do
  defmacro __using__(opts) do
    mod = Keyword.fetch!(opts, :mod)
    quote do
      import unquote(mod), only: [tag: 1]
    end
  end
end
`

const keyCaller = `defmodule MyApp.Worker do
  use SharedLib.Options, mod: SharedLib.Tools
  def run(x), do: tag(x)
end
`

func TestNavigationRequiredImportKey(t *testing.T) {
	for _, read := range []string{"fetch!", "get"} {
		for _, kind := range []string{"only", "except"} {
			t.Run(read+"/"+kind, func(t *testing.T) {
				src := keyTools + keyOther + strings.Replace(keyInjector, "fetch!", read, 1) + keyCaller
				sites := navigationSites{lines: []int{2, 11, 17}}
				result := ":tools"
				if kind == "except" {
					src = strings.Replace(src, "only: [tag: 1]", "except: [tag: 1]\n      import SharedLib.Other", 1)
					sites = navigationSites{lines: []int{2}, except: []int{11}}
					result = ":other"
				}
				renamed := checkNavigationSites(t, src, "tag", sites)
				t.Run("Elixir", func(t *testing.T) {
					assert := "{" + result + ", 1} = MyApp.Worker.run(1)\n"
					checkElixir(t, src+assert)
					checkElixir(t, renamed+assert)
				})
			})
		}
	}
}

func TestNavigationRequiredImportKeySplit(t *testing.T) {
	tools := bbFile{"lib/tools.ex", keyTools}
	options := bbFile{"lib/options.ex", keyInjector}
	worker := bbFile{"lib/worker.ex", keyCaller}
	other := bbFile{"lib/other.ex", keyOther}
	s, cleanup := bbServer(t, tools, other, options, worker)
	defer cleanup()
	doc := bbOpen(t, s, options)
	l, c := position(t, keyInjector, "only: [tag: 1]", "tag")
	if got := bbLines(definitionAt(t, s, doc, l, c+1), s.projectRoot); !slices.Equal(got, []string{"lib/tools.ex:2"}) {
		t.Errorf("key definitions: %v", got)
	}
	refs := bbLines(referencesAt(t, s, bbOpen(t, s, tools), 1, 6), s.projectRoot)
	slices.Sort(refs)
	if !slices.Equal(refs, []string{"lib/options.ex:5", "lib/worker.ex:3"}) {
		t.Errorf("provider references: %v", refs)
	}
	edit := renameAt(t, s, bbOpen(t, s, worker), 2, 18, "execute")
	for _, f := range []bbFile{tools, options, worker} {
		got := bufferAfterEdits(t, edit, filepath.Join(s.projectRoot, f.rel), f.src)
		if got != strings.Replace(f.src, "tag", "execute", 1) {
			t.Errorf("%s after rename:\n%s", f.rel, got)
		}
	}
}

func TestNavigationRequiredImportKeyConflict(t *testing.T) {
	for _, option := range []string{"SharedLib.Other", "pick_module()"} {
		t.Run(option, func(t *testing.T) {
			second := strings.NewReplacer("MyApp.Worker", "MyApp.Second", "SharedLib.Tools", option).Replace(keyCaller)
			base := bbFile{"lib/worker.ex", keyTools + keyOther + keyInjector + keyCaller}
			s, cleanup := bbServer(t, base, bbFile{"lib/second.ex", second})
			defer cleanup()
			l, c := position(t, base.src, "only: [tag: 1]", "tag")
			if defs := definitionAt(t, s, bbOpen(t, s, base), l, c); len(defs) != 0 {
				t.Errorf("ambiguous key resolved to %v", defs)
			}
			if err := newSiteCollector(s).collect("SharedLib.Tools", "tag", nil); err == nil || !strings.Contains(err.Error(), "shared import") {
				t.Errorf("expected shared import refusal, got %v", err)
			}
		})
	}
}
