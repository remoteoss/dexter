package lsp

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

// checkNavigation starts at every occurrence, including the declaration.
// Lines are 1-based, with the declaration first and one occurrence of
// name per listed line (ASCII fixtures only). The expected sites come
// from the fixture, never from Dexter's references or rename collector.
func checkNavigation(t *testing.T, src, name string, lines []int) string {
	t.Helper()
	return checkNavigationSites(t, src, name, navigationSites{lines: lines})
}

type navigationSites struct {
	lines       []int // declaration followed by references
	except      []int // except: keys are edited but are not references
	lastOnLines []int // the second of two occurrences on each of these lines
}

func checkNavigationSites(t *testing.T, src, name string, sites navigationSites) string {
	t.Helper()
	lines := append(slices.Clone(sites.lines), sites.except...)
	s, cleanup := setupTestServer(t)
	defer cleanup()
	const rel = "lib/worker.ex"
	path := filepath.Join(s.projectRoot, rel)
	indexFile(t, s.store, s.projectRoot, rel, src)
	doc := pathToURI(path)
	s.docs.Set(string(doc), src)
	text := strings.Split(src, "\n")
	want := slices.Clone(text)
	cols := make(map[int]int)
	for _, line := range lines {
		if line < 1 || line > len(text) {
			t.Fatalf("line %d out of range", line)
		}
		col := strings.Index(text[line-1], name)
		if slices.Contains(sites.lastOnLines, line) {
			col = strings.LastIndex(text[line-1], name)
		}
		if col < 0 {
			t.Fatalf("missing %s at line %d", name, line)
		}
		cols[line] = col
		want[line-1] = text[line-1][:col] + "execute" + text[line-1][col+len(name):]
	}

	expected := strings.Join(want, "\n")
	var renamed string
	for _, line := range lines {
		l, c := uint32(line-1), uint32(cols[line])
		defs := definitionAt(t, s, string(doc), l, c)
		if len(defs) != 1 || defs[0].URI != doc || int(defs[0].Range.Start.Line)+1 != lines[0] {
			t.Fatalf("cursor line %d: definitions %v, want line %d", line, defs, lines[0])
		}
		// Exercise the editor entry point as well as the direct hierarchy
		// queries in the compiler comparison. A valid edge is of no use if
		// the client cannot prepare its item from this occurrence.
		items, err := s.PrepareCallHierarchy(t.Context(), &protocol.CallHierarchyPrepareParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: doc},
				Position:     protocol.Position{Line: l, Character: c + uint32(len(name)/2)},
			},
		})
		if err != nil || len(items) != 1 || items[0].URI != doc || int(items[0].Range.Start.Line)+1 != lines[0] {
			t.Fatalf("cursor line %d: prepared hierarchy %v, %v, want declaration on line %d", line, items, err, lines[0])
		}
		var got []int
		for _, ref := range referencesAt(t, s, string(doc), l, c) {
			if ref.URI != doc {
				t.Fatalf("cursor line %d: unexpected reference %v", line, ref)
			}
			got = append(got, int(ref.Range.Start.Line)+1)
		}
		slices.Sort(got)
		if !slices.Equal(got, sites.lines[1:]) {
			t.Fatalf("cursor line %d: references %v, want %v", line, got, sites.lines[1:])
		}
		r := prepareRenameAt(t, s, string(doc), l, c)
		if r == nil || r.Start != (protocol.Position{Line: l, Character: c}) || r.End != (protocol.Position{Line: l, Character: c + uint32(len(name))}) {
			t.Fatalf("cursor line %d: unexpected rename range %v", line, r)
		}
		edit := renameAt(t, s, string(doc), l, c, "execute")
		if edit == nil || len(edit.Changes) != 1 || len(edit.Changes[doc]) != len(lines) || len(edit.DocumentChanges) != 0 {
			t.Fatalf("cursor line %d: expected %d edits in %s", line, len(lines), doc)
		}
		renamed = bufferAfterEdits(t, edit, path, src)
		if renamed != expected {
			t.Fatalf("cursor line %d: wrong rename:\n%s", line, renamed)
		}
		// Rename indexes the proposed edits even when the editor never
		// applies them. Restore the original before the next cursor.
		if edit.indexed != nil {
			<-edit.indexed
		}
		if err := s.reindexForRename([]string{path}); err != nil {
			t.Fatal(err)
		}
	}
	return renamed
}

func TestNavigationWrappedReceiver(t *testing.T) {
	const src = `defmodule Worker do
  def run(x), do: {:other, x}
end

defmodule MyApp.Worker do
  def run(x), do: {:target, x}
end

defmodule MyApp.Caller do
  def call(x), do: MyApp.
    Worker.
    run(x)
  def other(x), do: Worker.run(x)
end
`
	checkNavigation(t, src, "run", []int{6, 12})
	checkNavigation(t, src, "run", []int{2, 13})
}

func TestNavigationDynamicReceiver(t *testing.T) {
	// Even in an incomplete buffer, a variable prefix must not turn
	// its suffix into a reference to the top-level Worker module.
	const src = `defmodule Worker do
  def run(x), do: x
end
defmodule MyApp.Caller do
  def call(mod, x), do: mod.Worker.
    run(x)
  def direct(x), do: Worker.run(x)
end
`
	checkNavigation(t, src, "run", []int{2, 7})
	if ctx := NewTokenizedFile(src).ExpressionAtCursor(5, 4); !ctx.Empty() {
		t.Errorf("dynamic call resolved to %+v", ctx)
	}
}

func TestNavigationVariations(t *testing.T) {
	const head = `defmodule Worker do
  def run(x), do: {:other, x}
end

defmodule MyApp.Worker do
  def run(x)
      when is_integer(x) and
             x > 0 do
    {:target, x}
  end
end

defmodule MyApp.Caller do
  alias MyApp, as: Team
  alias MyApp.Worker, as: Provider
  def other(x), do: Worker.run(x)
`
	var src, assertions strings.Builder
	src.WriteString(head)
	lines := []int{6}
	line := strings.Count(head, "\n")
	separators := []string{".", ".\n    ", "\n    .", ". # next\n    ", " . "}
	for _, prefix := range []string{"MyApp", "Team", "Provider"} {
		joins := separators
		if prefix == "Provider" {
			joins = []string{""}
		}
		for _, join := range joins {
			mod := prefix
			if join != "" {
				mod += join + "Worker"
			}
			for _, dot := range separators {
				for _, form := range []string{"%s(x)", "x |> %s()", "(&%s/1).(x)"} {
					n := len(lines)
					call := fmt.Sprintf(form, mod+dot+"run")
					fmt.Fprintf(&src, "  def check_%d(x), do: %s\n", n, call)
					line += 1 + strings.Count(call, "\n")
					lines = append(lines, line)
					fmt.Fprintf(&assertions, "{:target, 1} = MyApp.Caller.check_%d(1)\n", n)
				}
			}
		}
	}
	src.WriteString("end\n")
	assertions.WriteString("{:other, 1} = MyApp.Caller.other(1)\n")
	renamed := checkNavigation(t, src.String(), "run", lines)
	t.Logf("checked %d call shapes", len(lines)-1)
	t.Run("Elixir", func(t *testing.T) {
		checkElixir(t, src.String()+assertions.String())
		checkElixir(t, renamed+assertions.String())
	})
}

func checkElixir(t *testing.T, code string) {
	t.Helper()
	elixir, err := exec.LookPath("elixir")
	if err != nil || testing.Short() {
		t.Skip("compiler check requires elixir and a non-short test run")
	}
	cmd := exec.Command(elixir, "-e", "Code.eval_string(IO.read(:stdio, :eof))")
	cmd.Stdin = strings.NewReader(code)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Elixir: %v\n%s", err, out)
	}
}
