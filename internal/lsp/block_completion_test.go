package lsp

import (
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

func TestBlockCompletionOnEnter(t *testing.T) {
	file := protocol.TextDocumentIdentifier{URI: "file:///example.ex"}
	for _, tt := range []struct {
		name, source, insertion string
	}{
		{"function", "def run do\n  |", "\nend"},
		{"nested", "defmodule Example do\n  def run do\n    |\nend", "\n  end"},
		{"closed", "def run do\n  |\nend", ""},
		{"edited opener with existing ends", "defmodule Example do\n    def run do\n      |\n  end\nend", ""},
		{"edited opener in incomplete parent", "defmodule Example do\n    def run do\n      |\n  end", ""},
		{"edited standalone opener", "  def run do\n    |\nend", ""},
		{"multiline do header with existing ends", "def run do\n  with {:ok, value} <- load(),\n       true <- ready?(value) do\n    |\n  end\nend", ""},
		{"closed with body", "def run do\n  |\n  :ok\nend", ""},
		{"existing body", "def run do\n  |\n  :ok", ""},
		{"function with comment", "def run do # body\n  |", "\nend"},
		{"anonymous function", "  callback = fn value ->\n    |", "\n  end"},
		{"multiline anonymous function", "  callback = fn\n    value ->\n      |", "\n  end"},
		{"closed anonymous function", "  callback = Enum.map(values, fn value ->\n    |\n  end)", ""},
		{"additional anonymous clause", "fn\n  :a -> :ok\n  :b ->\n    |", ""},
		{"case clause", "case result do\n  :ok ->\n    |", ""},
		{"keyword", "def run, do:\n  |", ""},
		{"string", "IO.puts(\"do\")\n|", ""},
		{"heredoc", "@doc \"\"\"\ndo\n|\n\"\"\"", ""},
		{"comment", "# do\n|", ""},
		{"remote call", "Example.do\n|", ""},
		{"text after cursor", "def run do\n  |:ok", ""},
		{"CRLF", "def run do\r\n  |\r\n", "\r\nend"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before, after, _ := strings.Cut(tt.source, "|")
			line := strings.Count(before, "\n")
			col := len(before) - strings.LastIndexByte(before, '\n') - 1
			position := protocol.Position{Line: uint32(line), Character: uint32(col)}
			server := &Server{docs: NewDocumentStore()}
			server.docs.Set(string(file.URI), before+after)
			edits, err := server.OnTypeFormatting(t.Context(), &protocol.DocumentOnTypeFormattingParams{
				TextDocument: file,
				Position:     position,
				Ch:           "\n",
			})
			if err != nil {
				t.Fatal(err)
			}
			if tt.insertion == "" {
				if len(edits) != 0 {
					t.Fatalf("unexpected edits: %+v", edits)
				}
				return
			}
			want := protocol.TextEdit{Range: protocol.Range{Start: position, End: position}, NewText: tt.insertion}
			if len(edits) != 1 || edits[0] != want {
				t.Fatalf("edits = %+v, want %+v", edits, want)
			}
		})
	}
}
