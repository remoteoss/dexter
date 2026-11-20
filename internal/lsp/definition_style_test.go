package lsp

import (
	"context"
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"
)

// definitionStyleServer indexes a module with two heads of format/1 and
// one format/2, and opens a caller of format/1. It returns the caller's URI.
func definitionStyleServer(t *testing.T, opts map[string]interface{}) (*Server, string) {
	t.Helper()
	server, cleanup := setupTestServer(t)
	t.Cleanup(cleanup)
	if opts != nil {
		if _, err := server.Initialize(context.Background(), &protocol.InitializeParams{
			RootURI:               protocol.DocumentURI("file://" + server.projectRoot),
			InitializationOptions: opts,
		}); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
	}
	indexFile(t, server.store, server.projectRoot, "lib/style.ex", `defmodule StyleFixture do
  def format(nil), do: ""
  def format(value), do: to_string(value)

  def format(value, opts), do: {value, opts}
end
`)
	callerPath := filepath.Join(server.projectRoot, "lib/style_caller.ex")
	caller := "file://" + callerPath
	server.docs.Set(caller, `defmodule StyleCaller do
  def run(x), do: StyleFixture.format(x)
end
`)
	return server, caller
}

func definitionLines(locs []protocol.Location) []uint32 {
	lines := make([]uint32, len(locs))
	for i, l := range locs {
		lines[i] = l.Range.Start.Line
	}
	return lines
}

// A function with several heads of one arity has a location for each head.
// definitionStyle "first" answers only the first one, so that Zed, which
// shows a picker for several locations, jumps at once.
func TestDefinitionStyle(t *testing.T) {
	// Line 1 of the caller, on "format" in StyleFixture.format(x).
	const line, col = 1, 32

	cases := []struct {
		name string
		opts map[string]interface{}
		want []uint32
	}{
		{"default is all", nil, []uint32{1, 2}},
		{"all", map[string]interface{}{"definitionStyle": "all"}, []uint32{1, 2}},
		{"first", map[string]interface{}{"definitionStyle": "first"}, []uint32{1}},
		{"unknown value keeps all", map[string]interface{}{"definitionStyle": "last"}, []uint32{1, 2}},
		{"non-string value keeps all", map[string]interface{}{"definitionStyle": true}, []uint32{1, 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, caller := definitionStyleServer(t, tc.opts)
			got := definitionLines(definitionAt(t, server, caller, line, col))
			if len(got) != len(tc.want) {
				t.Fatalf("definition lines: got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("definition lines: got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// "first" does not change an answer that has one location: the arity of
// the call still picks format/2, not the first head of format/1.
func TestDefinitionStyle_FirstKeepsArity(t *testing.T) {
	server, _ := definitionStyleServer(t, map[string]interface{}{"definitionStyle": "first"})
	caller := "file://" + filepath.Join(server.projectRoot, "lib/style_caller2.ex")
	server.docs.Set(caller, `defmodule StyleCaller2 do
  def run(x), do: StyleFixture.format(x, [])
end
`)
	got := definitionLines(definitionAt(t, server, caller, 1, 32))
	if len(got) != 1 || got[0] != 4 {
		t.Fatalf("definition lines: got %v, want [4] (format/2)", got)
	}
}
