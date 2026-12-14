package lsp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/remoteoss/dexter/internal/parser"
)

// TestParsedSource_LinesMatchTokenScans checks that the one-pass maps of
// parsedSource give what the per-line token scans give, on every line of the
// test fixtures.
func TestParsedSource_LinesMatchTokenScans(t *testing.T) {
	root := "testdata"
	n := 0
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || (!strings.HasSuffix(p, ".ex") && !strings.HasSuffix(p, ".exs")) {
			return nil
		}
		data, _ := os.ReadFile(p)
		res := parser.TokenizeFull(data)
		ps := &parsedSource{text: string(data), src: data, tokens: res.Tokens, interp: res.Interp, lineStarts: res.LineStarts}
		tf := NewTokenizedFile(string(data))
		lines := strings.Count(string(data), "\n") + 1
		// The cursor and rename paths both skip tokens. Compare them with
		// the full walk used to inspect the contents of a module.
		full := newModuleWalker(data, res.Tokens)
		for l := 1; l <= lines; l++ {
			n++
			for full.More() {
				tok := full.Current()
				if tok.Line > l || (tok.Line == l && (tok.Kind == parser.TokEOL || tok.Kind == parser.TokEOF)) {
					break
				}
				full.advance()
			}
			owner := full.module()
			if a, b := ps.moduleAt(l), extractEnclosingModuleFromTokens(data, res.Tokens, l-1); a != owner || b != owner {
				t.Fatalf("%s:%d moduleAt %q, cursor %q, want %q", p, l, a, b, owner)
			}
			if a, b := ps.inTypespec(l), tf.InTypespec(l-1); a != b {
				t.Fatalf("%s:%d inTypespec %v want %v", p, l, a, b)
			}
		}
		return nil
	})
	if n == 0 {
		t.Fatal("no fixture lines")
	}
}

func BenchmarkFindDefinitionAcrossModules(b *testing.B) {
	var src strings.Builder
	for i := range 100 {
		fmt.Fprintf(&src, "defmodule MyApp.Worker%d do\n  def run(x), do: x\nend\n", i)
	}
	tf := NewTokenizedFile(src.String())
	b.ReportAllocs()
	for b.Loop() {
		if line, ok := tf.FindFunctionDefinitionArity("run", "MyApp.Worker99", 1); !ok || line != 299 {
			b.Fatal(line, ok)
		}
	}
}

// BenchmarkModuleScope measures two uses of an already tokenized file.
// Generate the source here so the benchmark also runs without Mix dependencies.
func BenchmarkModuleScope(b *testing.B) {
	var src strings.Builder
	src.WriteString("defmodule MyApp.Worker do\n")
	for i := range 1000 {
		fmt.Fprintf(&src, `  def run%d(items)
      when is_list(items) do
    Enum.map(items, fn x -> MyApp.Target.format(x) end)
  end
`, i)
	}
	src.WriteString("  defmodule Inner, do: (def value(), do: :ok)\n  def last, do: Inner.value()\nend\n")
	data := []byte(src.String())
	res := parser.TokenizeFull(data)
	line := len(res.LineStarts) - 2 // last function, 1-based
	if got := moduleLines(data, res.Tokens); got[line-1] != "MyApp.Worker.Inner" || got[line] != "MyApp.Worker" {
		b.Fatalf("unexpected owners %q, %q", got[line-1], got[line])
	}
	b.Run("CursorNearEnd", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			extractEnclosingModuleFromTokens(data, res.Tokens, line-1)
		}
	})
	b.Run("RenameAllLines", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			moduleLines(data, res.Tokens)
		}
	})
}
