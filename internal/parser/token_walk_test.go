package parser

import (
	"reflect"
	"testing"
)

func TestIsStatementBoundaryToken_IncludesTypeAndCallbackAttrs(t *testing.T) {
	if !IsStatementBoundaryToken(TokAttrType) {
		t.Fatal("expected TokAttrType to be a statement boundary")
	}
	if !IsStatementBoundaryToken(TokAttrCallback) {
		t.Fatal("expected TokAttrCallback to be a statement boundary")
	}
}

func TestTrackBlockDepth(t *testing.T) {
	depth := 0

	TrackBlockDepth(TokEnd, &depth)
	if depth != 0 {
		t.Fatalf("unexpected negative depth handling: got %d", depth)
	}

	TrackBlockDepth(TokDo, &depth)
	TrackBlockDepth(TokFn, &depth)
	if depth != 2 {
		t.Fatalf("expected depth 2 after do+fn, got %d", depth)
	}

	TrackBlockDepth(TokEnd, &depth)
	TrackBlockDepth(TokEnd, &depth)
	if depth != 0 {
		t.Fatalf("expected depth back to 0, got %d", depth)
	}
}

func TestScanFunctionHeadEnd(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		kind   TokenKind
		line   int
	}{
		{"guard after newline", "def run(x)\n  when is_atom(x) do\n  x\nend", TokDo, 2},
		{"comment after when", "def run(x)\n  when # guard\n    is_atom(x) do\n  x\nend", TokDo, 3},
		{"trailing guard operator", "def run(x) when is_integer(x) and\n    x > 0 do\n  x\nend", TokDo, 2},
		{"leading guard operator", "def run(x) when is_integer(x)\n    and x > 0, do: x", TokComma, 2},
		{"split do", "def run(x)\n  do\n  x\nend", TokDo, 2},
		{"semicolon after bodyless head", "def run(x); def run(x) do\n x\nend", TokOther, 1},
		{"bodyless head", "def run(x \\\\ 0)\nif true do\n  def run(x), do: x\nend", TokEOL, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := []byte(tc.source)
			tokens := Tokenize(source)
			end := tokens[ScanFunctionHeadEnd(source, tokens, 1)]
			if end.Kind != tc.kind || end.Line != tc.line {
				t.Errorf("head ended on %q at line %d, want %v on line %d", tc.source[end.Start:end.End], end.Line, tc.kind, tc.line)
			}
		})
	}
}

func TestScanDeclarationBody_StopsBeforeUnaryExpression(t *testing.T) {
	source := []byte("def run(value), do: value\n  + helper()\n")
	tokens := Tokenize(source)
	headEnd := ScanFunctionHeadEnd(source, tokens, 1)
	_, end := ScanDeclarationBody(source, tokens, headEnd)
	if tokens[end].Kind != TokEOL || tokens[end].Line != 1 {
		t.Errorf("body ends at %v on line %d, want the first newline", tokens[end].Kind, tokens[end].Line)
	}
}

func TestScanModuleHeadEnd(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		kind   TokenKind
		line   int
	}{
		{"split do", "defmodule MyApp.Worker\n  do\nend", TokDo, 2},
		{"protocol target", "defimpl MyApp.Protocol,\n  for: [MyApp.Worker, MyApp.Other]\n  do\nend", TokDo, 3},
		{"inline protocol target", "defimpl MyApp.Protocol,\n  for: MyApp.Worker,\n  do: :ok", TokComma, 2},
		{"inline module", "defmodule MyApp.Worker, do: :ok\nif true do\n  :ok\nend", TokComma, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := []byte(tc.source)
			tokens := Tokenize(source)
			end := tokens[ScanModuleHeadEnd(source, tokens, 1)]
			if end.Kind != tc.kind || end.Line != tc.line {
				t.Errorf("head ended on %q at line %d, want %v on line %d", tc.source[end.Start:end.End], end.Line, tc.kind, tc.line)
			}
		})
	}
}

func TestAliasShortName(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"Foo", "Foo"},
		{"Foo.Bar", "Bar"},
		{"Foo.Bar.Baz", "Baz"},
	}

	for _, tt := range tests {
		if got := AliasShortName(tt.in); got != tt.want {
			t.Fatalf("AliasShortName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestScanForwardToMacroCallBlockDo(t *testing.T) {
	// firstIdentAfter returns the index just after the first ident matching name.
	firstIdentAfter := func(tokens []Token, source []byte, name string) int {
		for i, tok := range tokens {
			if tok.Kind == TokIdent && string(source[tok.Start:tok.End]) == name {
				return i + 1
			}
		}
		return -1
	}

	tests := []struct {
		name   string
		source string
		ident  string
		wantDo bool
	}{
		{
			name:   "macro with do on same line",
			source: "describe \"users\" do\n  :ok\nend\n",
			ident:  "describe",
			wantDo: true,
		},
		{
			name:   "macro with do on its own continuation line",
			source: "describe \"x\"\ndo\n  :ok\nend\n",
			ident:  "describe",
			wantDo: true,
		},
		{
			name:   "macro with multi-line keyword-arg head",
			source: "test \"x\",\n  async: true do\n  :ok\nend\n",
			ident:  "test",
			wantDo: true,
		},
		{
			name:   "macro with keyword head split across several lines",
			source: "test \"x\",\n  async: true,\n  tags: [:foo] do\n  :ok\nend\n",
			ident:  "test",
			wantDo: true,
		},
		{
			name:   "non-trailing comma does not bridge to a later statement's do",
			source: "foo a,\n  b\n\nx = case y do\n  :ok -> :ok\nend\n",
			ident:  "foo",
			wantDo: false,
		},
		{
			name:   "assignment whose later statement opens a do",
			source: "changeset = build_changeset(a, b)\n\nsocket =\n  case foo(changeset) do\n    :ok -> :ok\n  end\n",
			ident:  "changeset",
			wantDo: false,
		},
		{
			name:   "call whose argument fn body opens a do",
			source: "paginate_async(socket, fn page ->\n  case Rpc.call(x) do\n    :ok -> :ok\n  end\nend)\n",
			ident:  "paginate_async",
			wantDo: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := []byte(tt.source)
			tokens := Tokenize(source)
			n := len(tokens)
			from := firstIdentAfter(tokens, source, tt.ident)
			if from < 0 {
				t.Fatalf("ident %q not found in source", tt.ident)
			}
			doIdx, _, hasDo := ScanForwardToMacroCallBlockDo(tokens, n, from)
			if hasDo != tt.wantDo {
				t.Errorf("hasDo = %v, want %v (doIdx=%d)", hasDo, tt.wantDo, doIdx)
			}
			if hasDo && tokens[doIdx].Kind != TokDo {
				t.Errorf("doIdx points to %v, want TokDo", tokens[doIdx].Kind)
			}
		})
	}
}

func TestScanKeywordOptionValue(t *testing.T) {
	source := []byte("alias Foo.Bar, as: Baz")
	tokens := Tokenize(source)
	n := len(tokens)

	aliasIdx := -1
	for i, tok := range tokens {
		if tok.Kind == TokAlias {
			aliasIdx = i
			break
		}
	}
	if aliasIdx < 0 {
		t.Fatal("missing TokAlias in test source")
	}

	j := NextSigToken(tokens, n, aliasIdx+1)
	_, k := CollectModuleName(source, tokens, n, j)

	value, _, ok := ScanKeywordOptionValue(source, tokens, n, k, "as")
	if !ok {
		t.Fatal("expected as: option to be detected")
	}
	if value != "Baz" {
		t.Fatalf("expected alias value Baz, got %q", value)
	}

	if _, _, ok := ScanKeywordOptionValue(source, tokens, n, k, "nope"); ok {
		t.Fatal("unexpected option match for invalid key")
	}
}

func TestScanMultiAliasChildren(t *testing.T) {
	source := []byte("alias Parent.{A, B, C}")
	tokens := Tokenize(source)
	n := len(tokens)

	aliasIdx := -1
	for i, tok := range tokens {
		if tok.Kind == TokAlias {
			aliasIdx = i
			break
		}
	}
	if aliasIdx < 0 {
		t.Fatal("missing TokAlias in test source")
	}

	j := NextSigToken(tokens, n, aliasIdx+1)
	_, k := CollectModuleName(source, tokens, n, j)

	children, _, ok := ScanMultiAliasChildren(source, tokens, n, k, false)
	if !ok {
		t.Fatal("expected multi-alias children to be detected")
	}
	want := []string{"A", "B", "C"}
	if !reflect.DeepEqual(children, want) {
		t.Fatalf("children mismatch: got %v, want %v", children, want)
	}
}

func TestScanMultiAliasChildren_StopAtStatement(t *testing.T) {
	source := []byte("alias Parent.{A, def foo, do: :ok}")
	tokens := Tokenize(source)
	n := len(tokens)

	aliasIdx := -1
	for i, tok := range tokens {
		if tok.Kind == TokAlias {
			aliasIdx = i
			break
		}
	}
	if aliasIdx < 0 {
		t.Fatal("missing TokAlias in test source")
	}

	j := NextSigToken(tokens, n, aliasIdx+1)
	_, k := CollectModuleName(source, tokens, n, j)

	children, nextPos, ok := ScanMultiAliasChildren(source, tokens, n, k, true)
	if !ok {
		t.Fatal("expected scan to return even for malformed multi-alias")
	}
	if len(children) != 1 || children[0] != "A" {
		t.Fatalf("expected only first child before statement boundary, got %v", children)
	}
	if nextPos >= n || tokens[nextPos].Kind != TokDef {
		t.Fatalf("expected nextPos at TokDef boundary, got nextPos=%d kind=%v", nextPos, tokens[nextPos].Kind)
	}
}

// =============================================================================
// TokenWalker tests
// =============================================================================

func TestTokenWalker_BasicIteration(t *testing.T) {
	source := []byte("def foo do\n  :ok\nend")
	tokens := Tokenize(source)
	w := NewTokenWalker(source, tokens)

	var kinds []TokenKind
	for w.More() {
		kinds = append(kinds, w.CurrentKind())
		w.Advance()
	}

	if len(kinds) == 0 {
		t.Fatal("expected some tokens")
	}
	if kinds[0] != TokDef {
		t.Errorf("first token: got %v, want TokDef", kinds[0])
	}
}

func TestTokenWalker_DepthTracking(t *testing.T) {
	source := []byte("foo(bar(x), [y])")
	tokens := Tokenize(source)
	w := NewTokenWalker(source, tokens)

	// Find positions manually
	maxDepth := 0
	for w.More() {
		if w.Depth() > maxDepth {
			maxDepth = w.Depth()
		}
		w.Advance()
	}

	// Depth should hit 2 for nested parens
	if maxDepth < 2 {
		t.Errorf("expected max depth >= 2, got %d", maxDepth)
	}

	// After full iteration, should be back to 0
	if w.Depth() != 0 {
		t.Errorf("final depth: got %d, want 0", w.Depth())
	}
}

func TestTokenWalker_BlockDepthTracking(t *testing.T) {
	source := []byte("def foo do\n  fn -> :ok end\nend")
	tokens := Tokenize(source)
	w := NewTokenWalker(source, tokens)

	maxBlockDepth := 0
	for w.More() {
		if w.BlockDepth() > maxBlockDepth {
			maxBlockDepth = w.BlockDepth()
		}
		w.Advance()
	}

	// Block depth should hit 2 (def do + fn)
	if maxBlockDepth != 2 {
		t.Errorf("expected max block depth 2, got %d", maxBlockDepth)
	}

	// After full iteration, should be back to 0
	if w.BlockDepth() != 0 {
		t.Errorf("final block depth: got %d, want 0", w.BlockDepth())
	}
}

func TestTokenWalker_NegativeDepthClamp(t *testing.T) {
	// Start mid-expression with unmatched closing bracket
	source := []byte(") + x")
	tokens := Tokenize(source)
	w := NewTokenWalker(source, tokens)

	for w.More() {
		w.Advance()
	}

	// Depth should never go negative
	if w.Depth() < 0 {
		t.Errorf("depth went negative: %d", w.Depth())
	}
}

func TestTokenWalker_SkipToEndOfStatement(t *testing.T) {
	source := []byte("foo(x,\n  y)\nbar()")
	tokens := Tokenize(source)
	w := NewTokenWalker(source, tokens)

	w.SkipToEndOfStatement()

	// Should stop at EOL after the first complete statement
	if w.CurrentKind() != TokEOL {
		t.Errorf("expected TokEOL, got %v", w.CurrentKind())
	}
}

func TestTokenWalker_EnsureProgress(t *testing.T) {
	source := []byte("foo bar")
	tokens := Tokenize(source)
	w := NewTokenWalker(source, tokens)

	prevPos := w.Pos()
	// Simulate a function that doesn't advance
	w.EnsureProgress(prevPos)

	if w.Pos() == prevPos {
		t.Error("EnsureProgress should have advanced position")
	}
}

func TestTokenWalker_CollectModuleName(t *testing.T) {
	source := []byte("Foo.Bar.Baz")
	tokens := Tokenize(source)
	w := NewTokenWalker(source, tokens)

	name := w.CollectModuleName()
	if name != "Foo.Bar.Baz" {
		t.Errorf("got %q, want Foo.Bar.Baz", name)
	}
}

func TestTokenWalker_IsModuleDefiningToken(t *testing.T) {
	tests := []struct {
		source string
		want   bool
	}{
		{"defmodule Foo do end", true},
		{"defprotocol P do end", true},
		{"defimpl P, for: M do end", true},
		{"def foo do end", false},
		{"alias Foo", false},
	}

	for _, tt := range tests {
		tokens := Tokenize([]byte(tt.source))
		w := NewTokenWalker([]byte(tt.source), tokens)

		got := w.IsModuleDefiningToken()
		if got != tt.want {
			t.Errorf("%q: got %v, want %v", tt.source, got, tt.want)
		}
	}
}

func TestStaticDeclarationName(t *testing.T) {
	tests := []struct {
		source string
		want   string
		ok     bool
	}{
		{"def ordinary(arg), do: arg", "ordinary", true},
		{"defmacro defstruct(fields), do: fields", "defstruct", true},
		{"@type ordinary() :: term()", "ordinary", true},
		{"@callback ordinary(term()) :: term()", "ordinary", true},
		{"def unquote(name)(), do: :ok", "", false},
		{"@type unquote(name)() :: term()", "", false},
		{"@callback unquote_splicing(callbacks)", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.source, func(t *testing.T) {
			source := []byte(tt.source)
			tokens := Tokenize(source)
			got, _, ok := StaticDeclarationName(source, tokens, len(tokens), 0)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("StaticDeclarationName() = (%q, %v), want (%q, %v)", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestDeclarationLeadingBinaryOperator(t *testing.T) {
	for _, op := range []string{"++", "--", "!=", "&&", "^^^"} {
		source := []byte("def run(a, b), do: a\n  " + op + " b\n")
		tokens := Tokenize(source)
		head := ScanFunctionHeadEnd(source, tokens, 1)
		_, end := ScanDeclarationBody(source, tokens, head)
		if tokens[end-1].Line != 2 {
			t.Errorf("body with %s ends on line %d, want 2", op, tokens[end-1].Line)
		}
	}
}

func TestScanQuoteHeadBoundaries(t *testing.T) {
	for _, tc := range []struct {
		source string
		want   TokenKind
	}{
		{"quote(do: :ok)", TokIdent},
		{"quote([do: :ok])", TokIdent},
		{"quote([context: Elixir], [do: :ok])", TokIdent},
		{"quote(bind_quoted: [a: [do: :ok]]) do\n :ok\nend", TokDo},
		{"quote(opts); if true do\n :ok\nend", TokEOF},
	} {
		source := []byte(tc.source)
		tokens := Tokenize(source)
		do := ScanQuoteHead(source, tokens, 1)
		got := TokEOF
		if do >= 0 {
			got = tokens[do].Kind
		}
		if got != tc.want {
			t.Errorf("%q opener = %v, want %v", tc.source, got, tc.want)
		}
	}
}

func TestScanQuoteEnd(t *testing.T) {
	for _, tc := range []struct{ body, after string }{
		{"quote do\n  fn -> :ok end\nend", "; next()"},
		{"quote do: (\n  def run, do: :ok\n)", "\nnext()"},
		{"quote do: (\ndef run, do: :ok\n)", "\nnext()"},
		{"quote do: (\n  def generated, do: :ok", "\ndef next(), do: :ok"},
		{"quote do: (\n  def generated, do: :ok", "\ndef next(), do: :ok\nend"},
		{"quote(do: (\n  use MyApp.Shared\n)", ")\nnext()"},
		{"quote([do: :ok", "])\nnext()"},
		{"quote", "(opts); next()"},
	} {
		src := []byte(tc.body + tc.after)
		tokens := Tokenize(src)
		end := ScanQuoteEnd(src, tokens, 1)
		if end >= len(tokens) || tokens[end].Start != len(tc.body) {
			t.Errorf("%q: quote ended at token %d, want byte %d", src, end, len(tc.body))
		}
	}
}

func TestScanQuoteBodyWithOptions_TrailingQuoteOptions(t *testing.T) {
	cases := []struct {
		src       string
		wantBody  string
		wantAllow bool
	}{
		{`quote(do: :ok, file: __MODULE__.path())`, `:ok`, true},
		{`quote(do: :ok, line: __MODULE__.line())`, `:ok`, true},
		{`quote(do: :ok, location: :keep)`, `:ok`, true},
		{`quote(do: :ok, context: __MODULE__)`, `:ok`, true},
		{`quote(do: :ok, generated: true)`, `:ok`, true},
		{`quote(do: :ok, location: :keep, unquote: false)`, `:ok`, false},
		{`quote(do: :ok, file: __MODULE__.path(), bind_quoted: [x: 1])`, `:ok`, false},
		{`quote([do: :ok, file: __MODULE__.path(), unquote: false])`, `:ok`, false},
	}
	for _, tc := range cases {
		raw := []byte(tc.src)
		tokens := Tokenize(raw)
		start, end, allow := ScanQuoteBodyWithOptions(raw, tokens, 1)
		if start >= end {
			t.Fatalf("%s: empty quote body [%d, %d)", tc.src, start, end)
		}
		got := string(raw[tokens[start].Start:tokens[end-1].End])
		if got != tc.wantBody || allow != tc.wantAllow {
			t.Errorf("%s: got body=%q allow=%v, want body=%q allow=%v", tc.src, got, allow, tc.wantBody, tc.wantAllow)
		}
	}
}
