package lsp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/remoteoss/dexter/internal/parser"
	"github.com/remoteoss/dexter/internal/stdlib"
	"github.com/remoteoss/dexter/internal/store"
	"github.com/remoteoss/dexter/internal/version"
)

func setupTestServer(t testing.TB) (*Server, func()) {
	t.Helper()
	dir := t.TempDir()

	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	server := NewServer(s, dir)
	server.snippetSupport = true
	// Match real editors (Neovim, VS Code, Helix, Zed): they all apply rename
	// resource operations. Fallback behaviour has its own tests.
	server.renameFileOpsSupported = true

	// Resolve the mix binary so formatting tests work
	if p, err := exec.LookPath("mix"); err == nil {
		server.mixBin = p
	}

	return server, func() {
		server.index.backgroundWork.Wait()
		if err := s.Close(); err != nil {
			t.Errorf("failed to close store: %v", err)
		}
	}
}

func indexFile(t testing.TB, s *store.Store, dir, relPath, content string) {
	t.Helper()
	path := filepath.Join(dir, relPath)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	defs, refs, err := parser.ParseFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.IndexFileWithRefs(path, defs, refs); err != nil {
		t.Fatal(err)
	}
}

func TestServer_FollowDelegates_Default(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  alias MyApp.Accounts.Create

  defdelegate create(attrs), to: Create, as: :call
end
`)
	indexFile(t, server.store, server.projectRoot, "lib/accounts/create.ex", `defmodule MyApp.Accounts.Create do
  def call(attrs) do
    :ok
  end
end
`)

	// followDelegates defaults to true — should jump to Create.call
	results, err := server.store.LookupFollowDelegate("MyApp.Accounts", "create")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected results")
	}
	if results[0].Kind == "defdelegate" {
		t.Error("with followDelegates=true, should not return defdelegate line")
	}
}

func TestServer_FollowDelegates_False(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	server.followDelegates = false

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  alias MyApp.Accounts.Create

  defdelegate create(attrs), to: Create, as: :call
end
`)
	indexFile(t, server.store, server.projectRoot, "lib/accounts/create.ex", `defmodule MyApp.Accounts.Create do
  def call(attrs) do
    :ok
  end
end
`)

	// followDelegates=false — should return the defdelegate line itself
	results, err := server.store.LookupFunction("MyApp.Accounts", "create")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected results")
	}
	if results[0].Kind != "defdelegate" {
		t.Errorf("with followDelegates=false, expected defdelegate kind, got %q", results[0].Kind)
	}
}

// waitFor polls condition every 10ms until it returns true or ten seconds elapse.
func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met within timeout")
}

// Regression: waitFor gave up after two seconds, so its tests failed on a
// loaded machine where the background work took longer.
func TestWaitForAllowsSlowConditions(t *testing.T) {
	t.Parallel()
	start := time.Now()
	waitFor(t, func() bool { return time.Since(start) > 3*time.Second })
}

func TestServer_DidChangeWatchedFiles_Create(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	path := filepath.Join(server.projectRoot, "lib", "my_module.ex")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`defmodule MyApp.MyModule do
  def hello, do: :world
end`), 0644); err != nil {
		t.Fatal(err)
	}

	err := server.DidChangeWatchedFiles(context.Background(), &protocol.DidChangeWatchedFilesParams{
		Changes: []*protocol.FileEvent{
			{URI: uri.File(path), Type: protocol.FileChangeTypeCreated},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	waitFor(t, func() bool {
		_, found := server.store.GetFileMtime(path)
		return found
	})

	results, err := server.store.LookupFunction("MyApp.MyModule", "hello")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Error("expected hello/0 to be indexed after DidChangeWatchedFiles create event")
	}
}

func TestServer_DidChangeWatchedFiles_Delete(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_module.ex", `defmodule MyApp.MyModule do
  def hello, do: :world
end`)
	path := filepath.Join(server.projectRoot, "lib", "my_module.ex")

	results, err := server.store.LookupFunction("MyApp.MyModule", "hello")
	if err != nil || len(results) == 0 {
		t.Fatal("file should be indexed before delete test")
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	err = server.DidChangeWatchedFiles(context.Background(), &protocol.DidChangeWatchedFilesParams{
		Changes: []*protocol.FileEvent{
			{URI: uri.File(path), Type: protocol.FileChangeTypeDeleted},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	waitFor(t, func() bool {
		results, _ := server.store.LookupFunction("MyApp.MyModule", "hello")
		return len(results) == 0
	})
}

func TestServer_backgroundReindex_PrunesDeletedFiles(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/gone.ex", `defmodule Gone do
  def bye, do: :poof
end`)
	path := filepath.Join(server.projectRoot, "lib", "gone.ex")

	results, err := server.store.LookupFunction("Gone", "bye")
	if err != nil || len(results) == 0 {
		t.Fatal("should be indexed before deletion")
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	server.backgroundReindex()

	waitFor(t, func() bool {
		results, _ := server.store.LookupFunction("Gone", "bye")
		return len(results) == 0
	})
}

func TestServer_InitializationOptions(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		server, cleanup := setupTestServer(t)
		defer cleanup()
		if !server.followDelegates {
			t.Error("followDelegates should default to true")
		}
		if server.debug {
			t.Error("debug should default to false")
		}
	})

	// Claude Code plugin template substitution yields strings, not booleans.
	// Verify coerceBool handles both native bools and string-encoded bools.
	cases := []struct {
		name          string
		opts          map[string]interface{}
		wantFollowDel bool
		wantDebug     bool
	}{
		{"bool true/false", map[string]interface{}{"followDelegates": false, "debug": true}, false, true},
		{"string true/false", map[string]interface{}{"followDelegates": "false", "debug": "true"}, false, true},
		{"string 1/0", map[string]interface{}{"followDelegates": "0", "debug": "1"}, false, true},
		{"empty string leaves default", map[string]interface{}{"followDelegates": "", "debug": ""}, true, false},
		{"unsupported type leaves default", map[string]interface{}{"followDelegates": 1, "debug": 0}, true, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, cleanup := setupTestServer(t)
			defer cleanup()
			dir := t.TempDir()
			_, err := server.Initialize(context.Background(), &protocol.InitializeParams{
				RootURI:               protocol.DocumentURI("file://" + dir),
				InitializationOptions: tc.opts,
			})
			if err != nil {
				t.Fatalf("Initialize returned error: %v", err)
			}
			if server.followDelegates != tc.wantFollowDel {
				t.Errorf("followDelegates: got %v, want %v", server.followDelegates, tc.wantFollowDel)
			}
			if server.debug != tc.wantDebug {
				t.Errorf("debug: got %v, want %v", server.debug, tc.wantDebug)
			}
		})
	}
}

func definitionAt(t *testing.T, server *Server, uri string, line, col uint32) []protocol.Location {
	t.Helper()
	result, err := server.Definition(context.Background(), &protocol.DefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: line, Character: col},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func referencesAt(t *testing.T, server *Server, uri string, line, col uint32) []protocol.Location {
	t.Helper()
	result, err := server.References(context.Background(), &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: line, Character: col},
		},
		Context: protocol.ReferenceContext{IncludeDeclaration: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func completionAt(t *testing.T, server *Server, uri string, line, col uint32) []protocol.CompletionItem {
	t.Helper()
	result, err := server.Completion(context.Background(), &protocol.CompletionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: line, Character: col},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		return nil
	}
	return result.Items
}

func hasCompletionItem(items []protocol.CompletionItem, label string) bool {
	for _, item := range items {
		if item.Label == label || item.FilterText == label {
			return true
		}
	}
	return false
}

func TestCompletion_FunctionAfterDot(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def create(attrs) do
    :ok
  end

  def list(opts) do
    :ok
  end

  defp validate(attrs) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, "  MyApp.Accounts.")

	items := completionAt(t, server, uri, 0, 17)
	if !hasCompletionItem(items, "create") {
		t.Error("expected 'create' in completions")
	}
	if !hasCompletionItem(items, "list") {
		t.Error("expected 'list' in completions")
	}
	if hasCompletionItem(items, "validate") {
		t.Error("should not include private function 'validate'")
	}
}

func TestCompletion_GeneratedFunctionsFromConsumerBEAM(t *testing.T) {
	if _, err := exec.LookPath("mix"); err != nil {
		t.Skip("mix not available")
	}
	server, cleanup := setupTestServer(t)
	defer cleanup()

	mixExs := `defmodule GeneratedCompletion.MixProject do
  use Mix.Project

  def project do
    [app: :generated_completion, version: "0.1.0", elixir: "~> 1.18"]
  end
end
`
	if err := os.WriteFile(filepath.Join(server.projectRoot, "mix.exs"), []byte(mixExs), 0644); err != nil {
		t.Fatal(err)
	}
	indexFile(t, server.store, server.projectRoot, "lib/shared_lib/generator.ex", `defmodule SharedLib.Generator do
  defmacro __using__(_opts) do
    quote generated: true, location: :keep do
      @doc "Runs the generated action."
      def generated_action(value, opts \\ []), do: {value, opts}

      @doc "Expands an application-local generated macro."
      defmacro generated_macro(value), do: value

      @doc false
      def generated_hidden(value), do: value
    end
  end
end
`)
	indexFile(t, server.store, server.projectRoot, "lib/shared_lib/resource.ex", `defmodule SharedLib.Resource do
  use SharedLib.Generator

  @type generated_action(value) :: value
  def source_action(value), do: value
end
`)

	cmd := exec.Command("mix", "compile")
	cmd.Dir = server.projectRoot
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile generated-function fixture: %v\n%s", err, output)
	}
	caller := "SharedLib.Resource.gen"
	callerPath := filepath.Join(server.projectRoot, "lib", "caller.ex")
	callerURI := string(uri.File(callerPath))
	server.docs.Set(callerURI, caller)
	items := completionAt(t, server, callerURI, 0, uint32(len(caller)))

	for _, label := range []string{"generated_action/1", "generated_action/2", "generated_macro/1"} {
		if !hasCompletionItem(items, label) {
			t.Errorf("expected %s from consumer BEAM, got %#v", label, items)
		}
	}
	for _, item := range items {
		if item.Label == "generated_action/1" && item.Kind != protocol.CompletionItemKindFunction {
			t.Errorf("source type hid a compiled export: %+v", item)
		}
	}
	// @doc false controls documentation, not visibility. Oban marks its generated
	// new/1 and new/2 constructors hidden, but they remain public API called by
	// application code and must be completable just like source-defined @doc false.
	if !hasCompletionItem(items, "generated_hidden/1") {
		t.Error("public @doc false generated function should still be offered")
	}

	hoverText := "SharedLib.Resource.generated_hidden(value)"
	hoverPath := filepath.Join(server.projectRoot, "lib", "hover_caller.ex")
	hoverURI := string(uri.File(hoverPath))
	server.docs.Set(hoverURI, hoverText)
	hover, err := server.Hover(context.Background(), &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(hoverURI)},
			Position: protocol.Position{
				Line:      0,
				Character: uint32(strings.Index(hoverText, "generated_hidden") + 1),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if hover == nil || !strings.Contains(hover.Contents.Value, "def generated_hidden(value)") {
		t.Fatalf("public @doc false generated function should hover by signature, got %#v", hover)
	}
	if strings.Contains(hover.Contents.Value, "defmodule SharedLib.Resource") {
		t.Fatalf("function hover must not fall through to the module, got %q", hover.Contents.Value)
	}
}

func TestCompletion_AshGeneratedFunctionsIntegration(t *testing.T) {
	root := os.Getenv("DEXTER_ASH_FIXTURE")
	if root == "" {
		root = filepath.Join("testdata", "ash_generated_functions")
		beamPath := filepath.Join(root, "_build", "dev", "lib", "dexter_ash_beam_fixture",
			"ebin", "Elixir.DexterAshBeamFixture.Accounts.User.beam")
		if _, err := os.Stat(beamPath); err != nil {
			t.Skip("compile testdata/ash_generated_functions or set DEXTER_ASH_FIXTURE")
		}
	}

	storeDir := t.TempDir()
	s, err := store.Open(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	server := NewServer(s, root)
	server.snippetSupport = true

	resourcePath := filepath.Join(root, "lib", "dexter_ash_beam_fixture", "accounts", "user.ex")
	defs, refs, err := parser.ParseFile(resourcePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.IndexFileWithRefs(resourcePath, defs, refs); err != nil {
		t.Fatal(err)
	}

	caller := "DexterAshBeamFixture.Accounts.User."
	callerURI := string(uri.File(filepath.Join(root, "lib", "completion_probe.ex")))
	server.docs.Set(callerURI, caller)
	items := completionAt(t, server, callerURI, 0, uint32(len(caller)))
	for _, label := range []string{"create!/1", "create!/4", "get_by_id/1", "list!/0"} {
		if !hasCompletionItem(items, label) {
			t.Errorf("expected Ash generated completion %s", label)
		}
	}
}

func BenchmarkGeneratedFunctionsForModuleCached(b *testing.B) {
	root := os.Getenv("DEXTER_ASH_FIXTURE")
	if root == "" {
		b.Skip("set DEXTER_ASH_FIXTURE to a compiled Ash fixture app")
	}

	s, err := store.Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	server := NewServer(s, root)
	resourcePath := filepath.Join(root, "lib", "dexter_ash_beam_fixture", "accounts", "user.ex")
	defs, refs, err := parser.ParseFile(resourcePath)
	if err != nil {
		b.Fatal(err)
	}
	if err := s.IndexFileWithRefs(resourcePath, defs, refs); err != nil {
		b.Fatal(err)
	}
	if functions := server.generatedFunctionsForModule("DexterAshBeamFixture.Accounts.User"); len(functions) == 0 {
		b.Fatal("fixture exposed no generated functions")
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		server.generatedFunctionsForModule("DexterAshBeamFixture.Accounts.User")
	}
}

func TestCompletion_SubModuleAfterDot(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/ecto/query.ex", `defmodule Ecto.Query do
  def from(expr, kw \\ []) do
    :ok
  end
end

defmodule Ecto.Query.API do
end

defmodule Ecto.Schema do
end
`)

	uri := "file:///test.ex"

	// Typing "Ecto." should offer only immediate sub-module segments
	server.docs.Set(uri, "  Ecto.")
	items := completionAt(t, server, uri, 0, 7)
	if !hasCompletionItem(items, "Query") {
		t.Error("expected 'Query' sub-module after 'Ecto.'")
	}
	if !hasCompletionItem(items, "Schema") {
		t.Error("expected 'Schema' sub-module after 'Ecto.'")
	}
	// Ecto.Query.API should appear as "Query" (immediate segment), not "Query.API"
	if hasCompletionItem(items, "Query.API") {
		t.Error("should not show deep nested 'Query.API' after 'Ecto.' — only immediate children")
	}

	// Query appears exactly once even though Ecto.Query and Ecto.Query.API both exist
	queryCount := 0
	for _, item := range items {
		if item.Label == "Query" {
			queryCount++
		}
	}
	if queryCount != 1 {
		t.Errorf("expected 'Query' exactly once, got %d", queryCount)
	}

	// Typing "Ecto.Q" (prefix search) should still show full names
	server.docs.Set(uri, "  Ecto.Q")
	items = completionAt(t, server, uri, 0, 8)
	if !hasCompletionItem(items, "Ecto.Query") {
		t.Error("expected 'Ecto.Query' when typing 'Ecto.Q'")
	}
	if hasCompletionItem(items, "Ecto.Schema") {
		t.Error("should not include 'Ecto.Schema' — doesn't match prefix 'Ecto.Q'")
	}
}

func TestCompletion_FunctionSnippet(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def create(name, email) do
    :ok
  end

  def all do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, "  MyApp.Accounts.")

	items := completionAt(t, server, uri, 0, 17)

	var foundCreate, foundAll bool
	for _, item := range items {
		if item.Label == "create/2" {
			foundCreate = true
			if item.InsertText != "create(${1:name}, ${2:email})$0" {
				t.Errorf("create/2: expected snippet insert text, got %q", item.InsertText)
			}
			if item.InsertTextFormat != protocol.InsertTextFormatSnippet {
				t.Errorf("create/2: expected snippet format, got %v", item.InsertTextFormat)
			}
		}
		if item.Label == "all/0" {
			foundAll = true
			if item.InsertText != "all()" {
				t.Errorf("all/0: expected plain call for zero-arity, got %q", item.InsertText)
			}
			if item.InsertTextFormat == protocol.InsertTextFormatSnippet {
				t.Error("all/0: should not have snippet format for zero-arity")
			}
		}
	}
	if !foundCreate {
		t.Error("expected to find completion item create/2")
	}
	if !foundAll {
		t.Error("expected to find completion item all/0")
	}
}

func TestCompletion_PipeSnippet(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def transform(data, format, opts) do
    :ok
  end

  def validate(data) do
    :ok
  end
end
`)

	uri := "file:///test.ex"

	// Pipe context: first arg should be omitted from snippet
	server.docs.Set(uri, "  |> MyApp.Accounts.trans")
	items := completionAt(t, server, uri, 0, 25)
	for _, item := range items {
		if item.Label == "transform/3" {
			if item.InsertText != "transform(${1:format}, ${2:opts})$0" {
				t.Errorf("pipe transform/3: expected pipe snippet, got %q", item.InsertText)
			}
			break
		}
	}

	// Single-arity in pipe: should become zero-arg call
	server.docs.Set(uri, "  |> MyApp.Accounts.vali")
	items = completionAt(t, server, uri, 0, 24)
	for _, item := range items {
		if item.Label == "validate/1" {
			if item.InsertText != "validate()" {
				t.Errorf("pipe validate/1: expected empty parens, got %q", item.InsertText)
			}
			break
		}
	}

	// Non-pipe context: all args should be present
	server.docs.Set(uri, "  MyApp.Accounts.trans")
	items = completionAt(t, server, uri, 0, 21)
	for _, item := range items {
		if item.Label == "transform/3" {
			if item.InsertText != "transform(${1:data}, ${2:format}, ${3:opts})$0" {
				t.Errorf("non-pipe transform/3: expected full snippet, got %q", item.InsertText)
			}
			break
		}
	}
}

func TestApplySnippet_PipeGenericParamNamesPreserveOriginalIndex(t *testing.T) {
	var item protocol.CompletionItem
	applySnippet(&item, "call", 3, "", "def", true, true)

	if item.Label != "call/3" {
		t.Fatalf("expected label call/3, got %q", item.Label)
	}
	if item.FilterText != "call" {
		t.Fatalf("expected filter text call, got %q", item.FilterText)
	}
	if item.InsertText != "call(${1:arg2}, ${2:arg3})$0" {
		t.Fatalf("expected piped generic snippet to start at arg2, got %q", item.InsertText)
	}
	if item.InsertTextFormat != protocol.InsertTextFormatSnippet {
		t.Fatalf("expected snippet insert format, got %v", item.InsertTextFormat)
	}
}

func TestCompletion_ElixirFormSnippets(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"

	tests := []struct {
		prefix  string
		label   string
		snippet string
	}{
		{"d", "do", "do\n\t$0\nend"},
		{"defmod", "defmodule", "defmodule ${1:Name} do\n\t$0\nend"},
		{"def", "def", "def ${1:name}$2 do\n\t$0\nend"},
		{"def", "defp", "defp ${1:name}$2 do\n\t$0\nend"},
		{"defm", "defmacro", "defmacro ${1:name}$2 do\n\t$0\nend"},
		{"defmacr", "defmacrop", "defmacrop ${1:name}$2 do\n\t$0\nend"},
		{"defs", "defstruct", "defstruct [${1:fields}]$0"},
		{"defex", "defexception", "defexception [${1:fields}]$0"},
		{"defprot", "defprotocol", "defprotocol ${1:Name} do\n\t$0\nend"},
		{"defim", "defimpl", "defimpl ${1:Protocol}, for: ${2:Type} do\n\t$0\nend"},
		{"defdel", "defdelegate", "defdelegate ${1:func}$2, to: ${3:module}$0"},
		{"defgua", "defguard", "defguard ${1:name}$2 when ${3:condition}$0"},
		{"defguar", "defguardp", "defguardp ${1:name}$2 when ${3:condition}$0"},
		{"defov", "defoverridable", "defoverridable ${1:name}: ${2:arity}$0"},
		{"fo", "for", "for ${1:pattern} <- ${2:enumerable} do\n\t$0\nend"},
		{"wi", "with", "with ${1:pattern} <- ${2:expression} do\n\t$0\nend"},
		{"cas", "case", "case ${1:expression} do\n\t${2:pattern} ->\n\t\t$0\nend"},
		{"con", "cond", "cond do\n\t${1:condition} ->\n\t\t$0\nend"},
		{"i", "if", "if ${1:condition} do\n\t$0\nelse\n\t${2}\nend"},
		{"unl", "unless", "unless ${1:condition} do\n\t$0\nend"},
		{"rec", "receive", "receive do\n\t${1:pattern} ->\n\t\t$0\nend"},
		{"tr", "try", "try do\n\t$0\nrescue\n\t${1:exception} ->\n\t\t${2:handler}\nend"},
		{"quo", "quote", "quote do\n\t$0\nend"},
		{"f", "fn", "fn ${1:args} -> $0 end"},
	}

	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			server.docs.Set(uri, "  "+tt.prefix)
			items := completionAt(t, server, uri, 0, uint32(2+len(tt.prefix)))

			var found bool
			for _, item := range items {
				if item.Label == tt.label {
					found = true
					if item.InsertText != tt.snippet {
						t.Errorf("expected snippet %q, got %q", tt.snippet, item.InsertText)
					}
					if item.InsertTextFormat != protocol.InsertTextFormatSnippet {
						t.Error("expected InsertTextFormatSnippet")
					}
					if item.Kind != protocol.CompletionItemKindKeyword {
						t.Errorf("expected Keyword kind, got %v", item.Kind)
					}
					break
				}
			}
			if !found {
				t.Errorf("expected to find completion item %q", tt.label)
			}
		})
	}
}

func TestCompletion_ElixirFormSnippets_NoDuplicateWithKernel(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/kernel.ex", `defmodule Kernel do
  defmacro if(condition, clauses) do
    :ok
  end

  defmacro unless(condition, clauses) do
    :ok
  end

  defmacro def(call, expr) do
    :ok
  end

  defmacro defmodule(alias, do_block) do
    :ok
  end

  defmacro defstruct(fields) do
    :ok
  end

  defmacro defexception(fields) do
    :ok
  end

  defmacro defprotocol(name, do_block) do
    :ok
  end

  defmacro defimpl(protocol, opts) do
    :ok
  end

  defmacro defdelegate(call, opts) do
    :ok
  end

  defmacro defguard(name, opts) do
    :ok
  end

  defmacro defguardp(name, opts) do
    :ok
  end

  defmacro defoverridable(opts) do
    :ok
  end
end
`)

	uri := "file:///test.ex"

	// Each entry to check: prefix, label to look for, and the expected form snippet.
	type check struct {
		prefix  string
		label   string
		snippet string
	}
	checks := []check{
		{"i", "if", elixirFormSnippets["if"]},
		{"de", "def", elixirFormSnippets["def"]},
		{"defs", "defstruct", elixirFormSnippets["defstruct"]},
		{"defprot", "defprotocol", elixirFormSnippets["defprotocol"]},
	}

	for _, c := range checks {
		server.docs.Set(uri, "  "+c.prefix)
		items := completionAt(t, server, uri, 0, uint32(2+len(c.prefix)))

		// Verify exactly one occurrence (form snippet, no dup from Kernel).
		count := 0
		for _, item := range items {
			if item.Label == c.label || strings.HasPrefix(item.Label, c.label+"/") {
				count++
			}
		}
		if count != 1 {
			// Scan any labels matching to help debug.
			var labels []string
			for _, item := range items {
				if strings.HasPrefix(item.Label, c.label) {
					labels = append(labels, item.Label)
				}
			}
			t.Errorf("%q: expected exactly 1 completion matching %q, got %d (matching labels: %v)", c.prefix, c.label, count, labels)
		}

		// The one we get should be the form snippet, not the kernel function form.
		for _, item := range items {
			if item.Label == c.label {
				if item.Kind != protocol.CompletionItemKindKeyword {
					t.Errorf("%q: expected Keyword kind, got %v", c.label, item.Kind)
				}
				if item.InsertText != c.snippet {
					t.Errorf("%q: expected form snippet %q, got %q", c.label, c.snippet, item.InsertText)
				}
			}
		}
	}
}

func TestCompletion_ElixirFormSnippets_NoSnippetSupport(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	server.snippetSupport = false

	uri := "file:///test.ex"
	server.docs.Set(uri, "  fo")
	items := completionAt(t, server, uri, 0, 4)

	for _, item := range items {
		if item.Label == "for" {
			t.Error("form snippets should not appear when client lacks snippet support")
		}
	}
}

func TestCompletion_DoKeyword(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, "  defmodule Foo do")
	items := completionAt(t, server, uri, 0, 17)

	var found bool
	for _, item := range items {
		if item.Label == "do" {
			found = true
			if item.Kind != protocol.CompletionItemKindKeyword {
				t.Errorf("expected Keyword kind for 'do', got %v", item.Kind)
			}
			if item.InsertText != elixirFormSnippets["do"] {
				t.Errorf("expected form snippet for 'do', got %q", item.InsertText)
			}
			if item.InsertTextFormat != protocol.InsertTextFormatSnippet {
				t.Error("expected InsertTextFormatSnippet for 'do'")
			}
			break
		}
	}
	if !found {
		t.Error("expected 'do' in completions")
	}
}

func TestCompletion_DoKeyword_NoSnippetSupport(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	server.snippetSupport = false

	uri := "file:///test.ex"
	server.docs.Set(uri, "  defmodule Foo do")
	items := completionAt(t, server, uri, 0, 17)

	var found bool
	for _, item := range items {
		if item.Label == "do" {
			found = true
			if item.Kind != protocol.CompletionItemKindKeyword {
				t.Errorf("expected Keyword kind for 'do', got %v", item.Kind)
			}
			if !item.Preselect {
				t.Error("expected 'do' item to have Preselect=true")
			}
			if item.InsertText != "" {
				t.Errorf("expected no InsertText for 'do' without snippet support, got %q", item.InsertText)
			}
			break
		}
	}
	if !found {
		t.Error("expected 'do' in completions")
	}
}

func TestCompletion_MultiArity(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def fetch(id) do
    :ok
  end

  def fetch(id, opts) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, "  MyApp.Accounts.")

	items := completionAt(t, server, uri, 0, 17)
	fetchCount := 0
	for _, item := range items {
		if item.FilterText == "fetch" {
			fetchCount++
		}
	}
	if fetchCount != 2 {
		t.Errorf("expected 2 fetch completions (arity 1 and 2), got %d", fetchCount)
	}
	if !hasCompletionItem(items, "fetch/1") {
		t.Error("expected 'fetch/1' label in completions")
	}
	if !hasCompletionItem(items, "fetch/2") {
		t.Error("expected 'fetch/2' label in completions")
	}
}

func TestCompletion_FunctionPrefix(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def create(attrs) do
    :ok
  end

  def cancel(id) do
    :ok
  end

  def list(opts) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, "  MyApp.Accounts.cr")

	items := completionAt(t, server, uri, 0, 19)
	if !hasCompletionItem(items, "create") {
		t.Error("expected 'create' in completions")
	}
	if hasCompletionItem(items, "list") {
		t.Error("should not include 'list' — doesn't match prefix 'cr'")
	}
}

func TestCompletion_ModulePrefix(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/handlers.ex", `defmodule MyApp.Handlers do
end

defmodule MyApp.Handlers.Webhooks do
end

defmodule MyApp.Repo do
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, "  MyApp.Hand")

	items := completionAt(t, server, uri, 0, 12)
	if !hasCompletionItem(items, "MyApp.Handlers") {
		t.Error("expected 'MyApp.Handlers' in completions")
	}
	if !hasCompletionItem(items, "MyApp.Handlers.Webhooks") {
		t.Error("expected 'MyApp.Handlers.Webhooks' in completions")
	}
	if hasCompletionItem(items, "MyApp.Repo") {
		t.Error("should not include 'MyApp.Repo' — doesn't match prefix")
	}
}

func TestCompletion_AliasedModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def create(attrs) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  alias MyApp.Accounts

  Accounts.
end`)

	items := completionAt(t, server, uri, 3, 12)
	if !hasCompletionItem(items, "create") {
		t.Error("expected 'create' via aliased module")
	}
}

func TestCompletion_AliasedModulePrefix(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/feature_flag.ex", `defmodule MyApp.Services.IsFeatureFlagEnabled do
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  alias MyApp.Services.IsFeatureFlagEnabled

  IsFeatureFl
end`)

	items := completionAt(t, server, uri, 3, 13)
	if !hasCompletionItem(items, "IsFeatureFlagEnabled") {
		t.Error("expected 'IsFeatureFlagEnabled' via alias prefix")
	}
}

func TestCompletion_AliasedModulePrefix_WithAs(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/handlers.ex", `defmodule MyApp.Handlers.Foo do
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  alias MyApp.Handlers.Foo, as: MyFoo

  MyF
end`)

	items := completionAt(t, server, uri, 3, 5)
	if !hasCompletionItem(items, "MyFoo") {
		t.Error("expected 'MyFoo' via alias as: prefix")
	}
}

func TestCompletion_AliasedModulePrefix_MultiAlias(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/handlers.ex", `defmodule MyApp.Handlers.Foo do
end

defmodule MyApp.Handlers.Bar do
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  alias MyApp.Handlers.{Foo, Bar}

  Fo
end`)

	items := completionAt(t, server, uri, 3, 4)
	if !hasCompletionItem(items, "Foo") {
		t.Error("expected 'Foo' via multi-alias prefix")
	}
	if hasCompletionItem(items, "Bar") {
		t.Error("should not include 'Bar' — doesn't match prefix 'Fo'")
	}
}

func TestCompletion_AliasedModulePrefix_ModuleReference(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/feature_flag.ex", `defmodule MyApp.HRIS.Services.IsFeatureFlagEnabled do
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.HRIS do
  alias __MODULE__.Services.IsFeatureFlagEnabled

  IsFeature
end`)

	items := completionAt(t, server, uri, 3, 11)
	if !hasCompletionItem(items, "IsFeatureFlagEnabled") {
		t.Error("expected 'IsFeatureFlagEnabled' via __MODULE__ alias prefix")
	}
}

func TestCompletion_AliasedModulePrefix_PartialPath(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/feature_flag.ex", `defmodule MyApp.HRIS.Services.IsFeatureFlagEnabled do
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.HRIS do
  alias __MODULE__.Services

  Services.IsFeature
end`)

	items := completionAt(t, server, uri, 3, 20)
	if !hasCompletionItem(items, "Services.IsFeatureFlagEnabled") {
		t.Error("expected 'Services.IsFeatureFlagEnabled' via partial alias path")
	}
}

func TestCompletion_AliasedModulePrefix_NoFalsePositives(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  alias MyApp.Accounts

  NonExist
end`)

	items := completionAt(t, server, uri, 3, 10)
	if len(items) != 0 {
		t.Errorf("expected no completions for 'NonExist', got %d", len(items))
	}
}

func TestCompletion_AliasBlock_SimplePrefix(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/services.ex", `defmodule MyApp.Services.Accounts do
end

defmodule MyApp.Services.Analytics do
end

defmodule MyApp.Services.Billing do
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  alias MyApp.Services.{
    Ac
  }
end`)

	// cursor at "Ac" → line 2, col 6
	items := completionAt(t, server, uri, 2, 6)
	if !hasCompletionItem(items, "Accounts") {
		t.Error("expected 'Accounts' in alias block completions")
	}
	if hasCompletionItem(items, "Analytics") {
		t.Error("should not include 'Analytics' — doesn't match prefix 'Ac'")
	}
	if hasCompletionItem(items, "Billing") {
		t.Error("should not include 'Billing' — doesn't match prefix 'Ac'")
	}
}

func TestCompletion_AliasBlock_DottedPrefix(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/ecto.ex", `defmodule MyApp.Ecto.Paginator do
end

defmodule MyApp.Ecto.ChangesetHelpers do
end

defmodule MyApp.Accounts do
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  alias MyApp.{
    Ecto.
  }
end`)

	// cursor after "Ecto." → line 2, col 9
	items := completionAt(t, server, uri, 2, 9)
	if !hasCompletionItem(items, "Ecto.Paginator") {
		t.Error("expected 'Ecto.Paginator' in alias block completions")
	}
	if !hasCompletionItem(items, "Ecto.ChangesetHelpers") {
		t.Error("expected 'Ecto.ChangesetHelpers' in alias block completions")
	}
	if hasCompletionItem(items, "Accounts") {
		t.Error("should not include 'Accounts' — not a child of MyApp.Ecto")
	}
}

func TestCompletion_AliasBlock_DottedPrefixWithPartial(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/ecto.ex", `defmodule MyApp.Ecto.Paginator do
end

defmodule MyApp.Ecto.ChangesetHelpers do
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  alias MyApp.{
    Ecto.Pag
  }
end`)

	// cursor at "Ecto.Pag" → line 2, col 12
	items := completionAt(t, server, uri, 2, 12)
	if !hasCompletionItem(items, "Ecto.Paginator") {
		t.Error("expected 'Ecto.Paginator' in alias block completions")
	}
	if hasCompletionItem(items, "Ecto.ChangesetHelpers") {
		t.Error("should not include 'Ecto.ChangesetHelpers' — doesn't match prefix 'Pag'")
	}
}

func TestCompletion_AliasBlock_EmptyPrefix(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/services.ex", `defmodule MyApp.Accounts do
end

defmodule MyApp.Billing do
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  alias MyApp.{

  }
end`)

	// cursor on blank line inside the block → line 2, col 4
	items := completionAt(t, server, uri, 2, 4)
	if !hasCompletionItem(items, "Accounts") {
		t.Error("expected 'Accounts' in alias block completions with empty prefix")
	}
	if !hasCompletionItem(items, "Billing") {
		t.Error("expected 'Billing' in alias block completions with empty prefix")
	}
}

func TestCompletion_ImportedFunctions(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/helpers.ex", `defmodule MyApp.Helpers do
  def format_date(d) do
    :ok
  end

  def format_currency(amount) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  import MyApp.Helpers

  format_d
end`)

	items := completionAt(t, server, uri, 3, 10)
	if !hasCompletionItem(items, "format_date") {
		t.Error("expected 'format_date' via import")
	}
	if hasCompletionItem(items, "format_currency") {
		t.Error("should not include 'format_currency' — doesn't match prefix 'format_d'")
	}
}

func TestCompletion_LocalBufferFunctions(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  def process(data) do
    :ok
  end

  defp private_helper(data) do
    :ok
  end

  pr
end`)

	items := completionAt(t, server, uri, 9, 4)
	if !hasCompletionItem(items, "process") {
		t.Error("expected 'process' from buffer")
	}
	if !hasCompletionItem(items, "private_helper") {
		t.Error("expected 'private_helper' from buffer")
	}
}

func TestCompletion_TypesAfterDot(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  @type status :: :active | :inactive
  @opaque token :: binary()
  @typep internal_id :: integer()

  def create(attrs) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, "  MyApp.Accounts.")

	items := completionAt(t, server, uri, 0, 17)
	if !hasCompletionItem(items, "status") {
		t.Error("expected public @type 'status' in completions")
	}
	if !hasCompletionItem(items, "token") {
		t.Error("expected @opaque 'token' in completions")
	}
	if hasCompletionItem(items, "internal_id") {
		t.Error("should not include private @typep 'internal_id' from another module")
	}

	var statusItem *protocol.CompletionItem
	for _, item := range items {
		if item.FilterText == "status" || item.Label == "status" {
			item := item
			statusItem = &item
			break
		}
	}
	if statusItem == nil {
		t.Fatal("status item not found")
		return
	}
	if statusItem.Kind != protocol.CompletionItemKindTypeParameter {
		t.Errorf("expected TypeParameter kind for @type, got %v", statusItem.Kind)
	}
}

func TestCompletion_BufferLocalTypes(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  @type status :: :active | :inactive
  @typep internal_id :: integer()

  sta
end`)

	// "sta" prefix should surface @type status
	items := completionAt(t, server, uri, 4, 5)
	if !hasCompletionItem(items, "status") {
		t.Error("expected @type 'status' from buffer")
	}

	// "inter" prefix should surface @typep internal_id (private types visible in same file)
	server.docs.Set(uri, `defmodule MyModule do
  @type status :: :active | :inactive
  @typep internal_id :: integer()

  inter
end`)
	items = completionAt(t, server, uri, 4, 7)
	if !hasCompletionItem(items, "internal_id") {
		t.Error("expected @typep 'internal_id' from same buffer")
	}
}

func TestCompletion_Variables(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  def process(user, account) do
    name = user.name
    email = user.email
    na
  end
end`)

	items := completionAt(t, server, uri, 4, 6)
	if !hasCompletionItem(items, "name") {
		t.Error("expected variable 'name' in completions")
	}
	if hasCompletionItem(items, "email") {
		t.Error("should not include 'email' — doesn't match prefix 'na'")
	}

	// Check it returns the right kind
	for _, item := range items {
		if item.Label == "name" {
			if item.Kind != protocol.CompletionItemKindVariable {
				t.Errorf("expected Variable kind, got %v", item.Kind)
			}
			break
		}
	}
}

func TestCompletion_VariablesIncludesParams(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  def process(user_data, opts) do
    us
  end
end`)

	items := completionAt(t, server, uri, 2, 6)
	if !hasCompletionItem(items, "user_data") {
		t.Error("expected function param 'user_data' in completions")
	}
}

func TestCompletion_NoResults(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, "  ")

	items := completionAt(t, server, uri, 0, 2)
	if len(items) != 0 {
		t.Errorf("expected no completions on whitespace, got %d", len(items))
	}
}

func TestCompletion_IgnoresStringsAndComments(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def create(attrs) do
    :ok
  end
end
`)

	uri := "file:///test.ex"

	t.Run("string", func(t *testing.T) {
		line := `  "MyApp.Acc"`
		server.docs.Set(uri, line)

		items := completionAt(t, server, uri, 0, uint32(len(line)-1))
		if len(items) != 0 {
			t.Errorf("expected no completions inside string, got %d: %v", len(items), items)
		}
	})

	t.Run("comment", func(t *testing.T) {
		line := "  # MyApp.Acc"
		server.docs.Set(uri, line)

		items := completionAt(t, server, uri, 0, uint32(len(line)))
		if len(items) != 0 {
			t.Errorf("expected no completions inside comment, got %d: %v", len(items), items)
		}
	})
}

func TestCompletion_FunctionResultDotNoResults(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def list, do: []
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.Web do
  alias MyApp.Accounts
  Accounts.list.
end`)

	// col 16 = right after "Accounts.list." on line 2
	items := completionAt(t, server, uri, 2, 16)
	if len(items) != 0 {
		t.Errorf("expected no completions after function result dot, got %d: %v", len(items), items)
	}
}

func TestCompletion_VariableDotNoResults(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.Web do
  def run(config) do
    config.
  end
end`)

	// col 11 = right after "config." on line 2
	items := completionAt(t, server, uri, 2, 11)
	if len(items) != 0 {
		t.Errorf("expected no completions after variable dot, got %d: %v", len(items), items)
	}
}

func TestCompletionResolve_WithDoc(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  @doc """
  Creates a new account with the given attributes.
  """
  @spec create(map()) :: {:ok, term()} | {:error, term()}
  def create(attrs) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, "  MyApp.Accounts.")

	items := completionAt(t, server, uri, 0, 17)
	if !hasCompletionItem(items, "create") {
		t.Fatal("expected 'create' in completions")
	}

	var createItem protocol.CompletionItem
	for _, item := range items {
		if item.FilterText == "create" {
			createItem = item
			break
		}
	}

	resolved, err := server.CompletionResolve(context.Background(), &createItem)
	if err != nil {
		t.Fatal(err)
	}

	doc, ok := resolved.Documentation.(protocol.MarkupContent)
	if !ok {
		t.Fatalf("expected MarkupContent documentation, got %T", resolved.Documentation)
	}
	if !strings.Contains(doc.Value, "Creates a new account") {
		t.Errorf("expected doc to contain 'Creates a new account', got: %s", doc.Value)
	}
	if !strings.Contains(doc.Value, "@spec create") {
		t.Errorf("expected doc to contain '@spec create', got: %s", doc.Value)
	}
}

func TestCompletionResolve_NoData(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	item := &protocol.CompletionItem{
		Label: "something",
	}
	resolved, err := server.CompletionResolve(context.Background(), item)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Documentation != nil {
		t.Error("expected nil documentation when no data is set")
	}
}

func TestCompletionResolve_PathTraversal(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	item := &protocol.CompletionItem{
		Label: "create",
		Data: map[string]interface{}{
			"filePath": "/etc/passwd",
			"line":     1,
		},
	}
	resolved, err := server.CompletionResolve(context.Background(), item)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Documentation != nil {
		t.Error("expected nil documentation for path outside project root")
	}
}

func TestCompletionResolve_StdlibPath(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	stdlibDir := t.TempDir()
	server.SetStdlibRoot(stdlibDir)

	stdlibFile := filepath.Join(stdlibDir, "lib", "enum.ex")
	if err := os.MkdirAll(filepath.Dir(stdlibFile), 0755); err != nil {
		t.Fatal(err)
	}
	content := `defmodule Enum do
  @doc """
  Returns the count of elements in the enumerable.
  """
  @spec count(t()) :: non_neg_integer()
  def count(enumerable) do
    :erlang.length(enumerable)
  end
end
`
	if err := os.WriteFile(stdlibFile, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	item := &protocol.CompletionItem{
		Label: "count",
		Data: map[string]interface{}{
			"filePath": stdlibFile,
			"line":     float64(6),
		},
	}

	resolved, err := server.CompletionResolve(context.Background(), item)
	if err != nil {
		t.Fatal(err)
	}

	doc, ok := resolved.Documentation.(protocol.MarkupContent)
	if !ok {
		t.Fatalf("expected MarkupContent documentation, got %T", resolved.Documentation)
	}
	if !strings.Contains(doc.Value, "Returns the count") {
		t.Errorf("expected doc to contain 'Returns the count', got: %s", doc.Value)
	}
}

func TestCompletion_StdlibModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	stdlibDir := t.TempDir()
	server.SetStdlibRoot(stdlibDir)

	stdlibFile := filepath.Join(stdlibDir, "elixir", "lib", "enum.ex")
	if err := os.MkdirAll(filepath.Dir(stdlibFile), 0755); err != nil {
		t.Fatal(err)
	}
	content := `defmodule Enum do
  @doc """
  Returns the count.
  """
  def count(enumerable) do
    :erlang.length(enumerable)
  end

  def map(enumerable, fun) do
    :lists.map(fun, enumerable)
  end

  def filter(enumerable, fun) do
    :lists.filter(fun, enumerable)
  end

  defp reduce_list([], acc, _fun), do: acc
end
`
	if err := os.WriteFile(stdlibFile, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	defs, _, err := parser.ParseFile(stdlibFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.store.IndexFile(stdlibFile, defs); err != nil {
		t.Fatal(err)
	}

	uri := "file:///test.ex"
	server.docs.Set(uri, "  Enum.")

	items := completionAt(t, server, uri, 0, 7)
	if !hasCompletionItem(items, "count") {
		t.Error("expected 'count' in Enum completions")
	}
	if !hasCompletionItem(items, "map") {
		t.Error("expected 'map' in Enum completions")
	}
	if !hasCompletionItem(items, "filter") {
		t.Error("expected 'filter' in Enum completions")
	}
	if hasCompletionItem(items, "reduce_list") {
		t.Error("should not include private function 'reduce_list'")
	}
}

func TestCompletion_StdlibModulePrefix(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	stdlibDir := t.TempDir()
	server.SetStdlibRoot(stdlibDir)

	stdlibFile := filepath.Join(stdlibDir, "elixir", "lib", "enum.ex")
	if err := os.MkdirAll(filepath.Dir(stdlibFile), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stdlibFile, []byte(`defmodule Enum do
end
`), 0644); err != nil {
		t.Fatal(err)
	}

	defs, _, err := parser.ParseFile(stdlibFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.store.IndexFile(stdlibFile, defs); err != nil {
		t.Fatal(err)
	}

	uri := "file:///test.ex"
	server.docs.Set(uri, "  Enu")

	items := completionAt(t, server, uri, 0, 5)
	if !hasCompletionItem(items, "Enum") {
		t.Error("expected 'Enum' in module prefix completions")
	}
}

func TestCompletion_UseInjectedImport(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Index the used module — __using__ imports itself (alias Schema → MyApp.Schema)
	indexFile(t, server.store, server.projectRoot, "lib/schema.ex", `defmodule MyApp.Schema do
  alias MyApp.Schema

  defmacro __using__(_opts) do
    quote do
      import Schema
    end
  end

  @doc "Defines a schema."
  defmacro schema(source, do: block) do
    :ok
  end

  defmacro embedded_schema(do: block) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.User do
  use MyApp.Schema

  sch
end`)

	// col=5 — cursor after "sch" (prefix "sch")
	items := completionAt(t, server, uri, 3, 5)
	if !hasCompletionItem(items, "schema") {
		t.Errorf("expected 'schema' in completions from use-injected import, got %v",
			func() []string {
				var labels []string
				for _, item := range items {
					labels = append(labels, item.Label)
				}
				return labels
			}())
	}
}

func TestCompletion_UseInjectedInlineDef(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/helpers.ex", `defmodule MyApp.Helpers do
  defmacro __using__(_opts) do
    quote do
      def double(x), do: x * 2
      def triple(x), do: x * 3
    end
  end
end
`)

	uri := "file:///test.ex"

	// "do" prefix — should match double
	server.docs.Set(uri, `defmodule MyApp.User do
  use MyApp.Helpers

  do
end`)
	items := completionAt(t, server, uri, 3, 4)
	if !hasCompletionItem(items, "double") {
		t.Error("expected 'double' in completions from use-injected inline def")
	}

	// "tr" prefix — should match triple
	server.docs.Set(uri, `defmodule MyApp.User do
  use MyApp.Helpers

  tr
end`)
	items = completionAt(t, server, uri, 3, 4)
	if !hasCompletionItem(items, "triple") {
		t.Error("expected 'triple' in completions from use-injected inline def")
	}
}

func TestCompletion_MultilineUseOpts(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/custom_mock.ex", `defmodule MyApp.CustomMock do
  def mock_func, do: :ok
end
`)

	indexFile(t, server.store, server.projectRoot, "lib/mox_base.ex", `defmodule MyApp.MoxBase do
  defmacro __using__(opts) do
    mod = Keyword.get(opts, :mod, MyApp.DefaultMod)
    quote do
      import unquote(mod)
    end
  end
end
`)

	uri := "file:///test.ex"
	src := `defmodule MyApp.Test do
  use MyApp.MoxBase,
    mod: MyApp.CustomMock

  def test, do: mock_func()
end`
	server.docs.Set(uri, src)

	calls := server.moduleLevelUses(NewTokenizedFile(src))
	found := false
	for _, c := range calls {
		if c.Module == "MyApp.MoxBase" && c.Opts["mod"] == "MyApp.CustomMock" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected use MyApp.MoxBase with mod: MyApp.CustomMock; got %+v", calls)
	}
}

func TestCompletion_UseInjectedSkippedForFormSnippet(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Module that exports `if` (name overlaps with elixirFormSnippets)
	indexFile(t, server.store, server.projectRoot, "lib/custom_if.ex", `defmodule MyApp.CustomIf do
  alias MyApp.CustomIf

  defmacro __using__(_opts) do
    quote do
      import CustomIf
    end
  end

  defmacro if(condition, clauses), do: {:if, condition, clauses}
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.Test do
  use MyApp.CustomIf

  i
end`)

	// col=3 — cursor after "i" (prefix "i")
	items := completionAt(t, server, uri, 3, 3)

	var count int
	for _, item := range items {
		if item.Label == "if" || item.Label == "if/2" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 'if' completion via use-injection, got %d", count)
	}

	// The one we get should be the form snippet, not the function-call form
	for _, item := range items {
		if item.Label == "if" {
			if item.Kind != protocol.CompletionItemKindKeyword {
				t.Errorf("expected Keyword kind for 'if', got %v", item.Kind)
			}
			if item.InsertText != elixirFormSnippets["if"] {
				t.Errorf("expected form snippet for 'if', got %q", item.InsertText)
			}
		}
	}
}

func TestCompletion_DoBlockSnippets(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Module exporting macros whose names match doBlockSnippets templates.
	// When imported, these should produce the custom do/end block snippet
	// instead of an auto-generated arg list like test(${1:arg1}, ${2:arg2}).
	indexFile(t, server.store, server.projectRoot, "lib/test_macros.ex", `defmodule MyApp.TestMacros do
  defmacro test(description, block) do
    :ok
  end

  defmacro describe(description, block) do
    :ok
  end

  defmacro setup(block) do
    :ok
  end

  defmacro assert_raise(exception, block) do
    :ok
  end
end
`)

	uri := "file:///test.ex"

	tests := []struct {
		prefix  string
		label   string
		snippet string
	}{
		{"tes", "test/2", "test \"${1:description}\" do\n\t$0\nend"},
		{"desc", "describe/2", "describe \"${1:description}\" do\n\t$0\nend"},
		{"set", "setup/1", "setup do\n\t$0\nend"},
		{"assert_rai", "assert_raise/2", "assert_raise ${1:exception} do\n\t$0\nend"},
	}

	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			// Single-line file: import on line 0, prefix on line 1.
			doc := "import MyApp.TestMacros\n  " + tt.prefix
			server.docs.Set(uri, doc)
			items := completionAt(t, server, uri, 1, uint32(2+len(tt.prefix)))

			var found bool
			for _, item := range items {
				if item.Label == tt.label {
					found = true
					if item.InsertText != tt.snippet {
						t.Errorf("expected snippet %q, got %q", tt.snippet, item.InsertText)
					}
					if item.InsertTextFormat != protocol.InsertTextFormatSnippet {
						t.Error("expected InsertTextFormatSnippet")
					}
					break
				}
			}
			if !found {
				t.Errorf("expected to find completion item %q", tt.label)
			}
		})
	}
}

func TestCompletion_DoBlockSnippets_RequireMacroKind(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/plain_helpers.ex", `defmodule MyApp.PlainHelpers do
  def test(description, block) do
    :ok
  end

  def setup(block) do
    :ok
  end
end
`)

	uri := "file:///test.ex"

	tests := []struct {
		prefix string
		label  string
		text   string
	}{
		{"tes", "test/2", "test ${1:description}, ${2:block}$0"},
		{"set", "setup/1", "setup ${1:block}$0"},
	}

	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			doc := "import MyApp.PlainHelpers\n  " + tt.prefix
			server.docs.Set(uri, doc)
			items := completionAt(t, server, uri, 1, uint32(2+len(tt.prefix)))

			var found bool
			for _, item := range items {
				if item.Label == tt.label {
					found = true
					if item.InsertText != tt.text {
						t.Errorf("expected normal call snippet %q, got %q", tt.text, item.InsertText)
					}
					if item.InsertTextFormat != protocol.InsertTextFormatSnippet {
						t.Error("expected InsertTextFormatSnippet")
					}
					break
				}
			}
			if !found {
				t.Errorf("expected to find completion item %q", tt.label)
			}
		})
	}
}

func TestCompletion_DoBlockSnippets_NoSnippetSupport(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	server.snippetSupport = false

	indexFile(t, server.store, server.projectRoot, "lib/test_macros2.ex", `defmodule MyApp.TestMacros2 do
  defmacro test(description, block) do
    :ok
  end

  defmacro setup(block) do
    :ok
  end
end
`)

	uri := "file:///test.ex"

	// Without snippets, doBlockSnippets templates are skipped. The noParenFuncs
	// check still applies, so test/2 and setup/1 use no-paren call style.
	// Parameter names come from the module definition.
	tests := []struct {
		prefix string
		label  string
		text   string
	}{
		{"tes", "test/2", "test description, block"},
		{"set", "setup/1", "setup block"},
	}

	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			doc := "import MyApp.TestMacros2\n  " + tt.prefix
			server.docs.Set(uri, doc)
			items := completionAt(t, server, uri, 1, uint32(2+len(tt.prefix)))

			var found bool
			for _, item := range items {
				if item.Label == tt.label {
					found = true
					if item.InsertText != tt.text {
						t.Errorf("expected %q, got %q", tt.text, item.InsertText)
					}
					if item.InsertTextFormat == protocol.InsertTextFormatSnippet {
						t.Error("should not have snippet format")
					}
					break
				}
			}
			if !found {
				t.Errorf("expected to find completion item %q", tt.label)
			}
		})
	}
}

func TestCompletion_NoParenCallStyle(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/assertions.ex", `defmodule MyApp.Assertions do
  defmacro assert(expression) do
    :ok
  end

  defmacro refute(expression) do
    :ok
  end

  def validate(input) do
    :ok
  end
end
`)

	uri := "file:///test.ex"

	// assert and refute are in noParenFuncs → no parentheses.
	// validate is a regular function → parentheses.
	// Parameter names come from the module definition.
	tests := []struct {
		prefix  string
		label   string
		snippet string
	}{
		{"ass", "assert/1", "assert ${1:expression}$0"},
		{"ref", "refute/1", "refute ${1:expression}$0"},
		{"val", "validate/1", "validate(${1:input})$0"},
	}

	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			doc := "import MyApp.Assertions\n  " + tt.prefix
			server.docs.Set(uri, doc)
			items := completionAt(t, server, uri, 1, uint32(2+len(tt.prefix)))

			var found bool
			for _, item := range items {
				if item.Label == tt.label {
					found = true
					if item.InsertText != tt.snippet {
						t.Errorf("expected snippet %q, got %q", tt.snippet, item.InsertText)
					}
					if item.InsertTextFormat != protocol.InsertTextFormatSnippet {
						t.Error("expected InsertTextFormatSnippet")
					}
					break
				}
			}
			if !found {
				t.Errorf("expected to find completion item %q", tt.label)
			}
		})
	}
}

func TestCompletion_NoParenCallStyle_NoSnippetSupport(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	server.snippetSupport = false

	indexFile(t, server.store, server.projectRoot, "lib/assertions2.ex", `defmodule MyApp.Assertions2 do
  defmacro assert(expression) do
    :ok
  end

  defmacro refute(expression) do
    :ok
  end

  def validate(input) do
    :ok
  end
end
`)

	uri := "file:///test.ex"

	// Without snippets, assert/refute still use no-paren style.
	// validate uses regular paren style.
	// Parameter names come from the module definition.
	tests := []struct {
		prefix string
		label  string
		text   string
	}{
		{"ass", "assert/1", "assert expression"},
		{"ref", "refute/1", "refute expression"},
		{"val", "validate/1", "validate(input)"},
	}

	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			doc := "import MyApp.Assertions2\n  " + tt.prefix
			server.docs.Set(uri, doc)
			items := completionAt(t, server, uri, 1, uint32(2+len(tt.prefix)))

			var found bool
			for _, item := range items {
				if item.Label == tt.label {
					found = true
					if item.InsertText != tt.text {
						t.Errorf("expected %q, got %q", tt.text, item.InsertText)
					}
					if item.InsertTextFormat == protocol.InsertTextFormatSnippet {
						t.Error("should not have snippet format")
					}
					break
				}
			}
			if !found {
				t.Errorf("expected to find completion item %q", tt.label)
			}
		})
	}
}

func TestCompletion_ErlangUsesFileBuildRootInMonorepo(t *testing.T) {
	if _, err := exec.LookPath("mix"); err != nil {
		t.Skip("mix not available in PATH")
	}

	server, cleanup := setupTestServer(t)
	defer cleanup()
	defer server.closeBeams()

	appRoot := filepath.Join(server.projectRoot, "apps", "tiger")
	if err := os.MkdirAll(filepath.Join(appRoot, "_build"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appRoot, "lib", "tiger"), 0755); err != nil {
		t.Fatal(err)
	}

	filePath := filepath.Join(appRoot, "lib", "tiger", "docusign.ex")
	docURI := string(uri.File(filePath))

	server.docs.Set(docURI, "  :c")
	_ = completionAt(t, server, docURI, 0, 4)

	waitFor(t, func() bool {
		server.beamMu.Lock()
		defer server.beamMu.Unlock()
		return len(server.beams) > 0
	})
	waitFor(t, func() bool {
		return server.erlangModulesAvailable(filePath)
	})

	server.docs.Set(docURI, "  :code.")
	items := completionAt(t, server, docURI, 0, 8)
	if len(items) == 0 {
		t.Fatal("expected Erlang exports for :code.")
	}
	if !hasCompletionItem(items, "all_loaded") {
		t.Fatal("expected code exports to include all_loaded")
	}

	server.beamMu.Lock()
	defer server.beamMu.Unlock()
	var buildRoots []string
	for buildRoot := range server.beams {
		buildRoots = append(buildRoots, buildRoot)
	}
	if len(server.beams) != 1 {
		t.Fatalf("expected exactly 1 BEAM process, got %d", len(server.beams))
	}
	if _, ok := server.beams[appRoot]; !ok {
		t.Fatalf("expected BEAM for app build root %s, got %v", appRoot, buildRoots)
	}
	if _, ok := server.beams[server.projectRoot]; ok {
		t.Fatalf("did not expect BEAM for project root %s", server.projectRoot)
	}
}

func TestDidOpen_WarmsErlangModulesInBackground(t *testing.T) {
	if _, err := exec.LookPath("mix"); err != nil {
		t.Skip("mix not available in PATH")
	}

	server, cleanup := setupTestServer(t)
	defer cleanup()
	defer server.closeBeams()

	appRoot := filepath.Join(server.projectRoot, "apps", "tiger")
	if err := os.MkdirAll(filepath.Join(appRoot, "_build"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appRoot, "lib", "tiger"), 0755); err != nil {
		t.Fatal(err)
	}

	filePath := filepath.Join(appRoot, "lib", "tiger", "docusign.ex")
	docURI := string(uri.File(filePath))

	err := server.DidOpen(context.Background(), &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        protocol.DocumentURI(docURI),
			LanguageID: "elixir",
			Version:    1,
			Text:       "  :c",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	waitFor(t, func() bool {
		return server.erlangModulesAvailable(filePath)
	})

	items := completionAt(t, server, docURI, 0, 4)
	if !hasCompletionItem(items, ":code") {
		t.Fatal("expected background warmup to make :code available on first completion")
	}
}

func TestCompletion_ErlangFunctionSnippet(t *testing.T) {
	if _, err := exec.LookPath("mix"); err != nil {
		t.Skip("mix not available in PATH")
	}

	server, cleanup := setupTestServer(t)
	defer cleanup()
	defer server.closeBeams()

	appRoot := filepath.Join(server.projectRoot, "apps", "tiger")
	if err := os.MkdirAll(filepath.Join(appRoot, "_build"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appRoot, "lib", "tiger"), 0755); err != nil {
		t.Fatal(err)
	}

	filePath := filepath.Join(appRoot, "lib", "tiger", "docusign.ex")
	docURI := string(uri.File(filePath))

	err := server.DidOpen(context.Background(), &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:        protocol.DocumentURI(docURI),
			LanguageID: "elixir",
			Version:    1,
			Text:       "  :ets.",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	waitFor(t, func() bool {
		return server.erlangModulesAvailable(filePath)
	})

	items := completionAt(t, server, docURI, 0, 7)

	var found bool
	for _, item := range items {
		if item.Label == "new/2" {
			found = true
			if item.FilterText != "new" {
				t.Errorf("new/2: expected filter text 'new', got %q", item.FilterText)
			}
			if item.InsertText != "new(${1:name}, ${2:options})$0" {
				t.Errorf("new/2: expected snippet insert text, got %q", item.InsertText)
			}
			if item.InsertTextFormat != protocol.InsertTextFormatSnippet {
				t.Errorf("new/2: expected snippet format, got %v", item.InsertTextFormat)
			}
			if item.Detail != ":ets.new/2" {
				t.Errorf("new/2: expected detail :ets.new/2, got %q", item.Detail)
			}
			break
		}
	}
	if !found {
		t.Fatal("expected to find Erlang completion item new/2")
	}
}

func TestDidOpen_SharesErlangRuntimeCacheAcrossBuildRoots(t *testing.T) {
	if _, err := exec.LookPath("mix"); err != nil {
		t.Skip("mix not available in PATH")
	}

	server, cleanup := setupTestServer(t)
	defer cleanup()
	defer server.closeBeams()

	appOne := filepath.Join(server.projectRoot, "apps", "tiger")
	appTwo := filepath.Join(server.projectRoot, "apps", "lynx")
	for _, appRoot := range []string{appOne, appTwo} {
		if err := os.MkdirAll(filepath.Join(appRoot, "_build"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(appRoot, "lib"), 0755); err != nil {
			t.Fatal(err)
		}
	}

	fileOne := filepath.Join(appOne, "lib", "one.ex")
	fileTwo := filepath.Join(appTwo, "lib", "two.ex")

	open := func(path, text string) {
		t.Helper()
		err := server.DidOpen(context.Background(), &protocol.DidOpenTextDocumentParams{
			TextDocument: protocol.TextDocumentItem{
				URI:        protocol.DocumentURI(uri.File(path)),
				LanguageID: "elixir",
				Version:    1,
				Text:       text,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	open(fileOne, "  :c")
	waitFor(t, func() bool {
		return server.erlangModulesAvailable(fileOne)
	})

	open(fileTwo, "  :c")
	waitFor(t, func() bool {
		return server.erlangModulesAvailable(fileTwo)
	})

	buildRootOne := server.erlangBuildRoot(fileOne)
	buildRootTwo := server.erlangBuildRoot(fileTwo)

	server.erlangRuntimeMu.Lock()
	defer server.erlangRuntimeMu.Unlock()

	stateOne := server.erlangBuildRoots[buildRootOne]
	stateTwo := server.erlangBuildRoots[buildRootTwo]
	if stateOne == nil || stateOne.runtimeKey == "" {
		t.Fatalf("expected runtime key for %s", buildRootOne)
	}
	if stateTwo == nil || stateTwo.runtimeKey == "" {
		t.Fatalf("expected runtime key for %s", buildRootTwo)
	}
	if stateOne.runtimeKey != stateTwo.runtimeKey {
		t.Fatalf("expected shared runtime key, got %q and %q", stateOne.runtimeKey, stateTwo.runtimeKey)
	}
	if len(server.erlangRuntimeCache) != 1 {
		t.Fatalf("expected exactly 1 Erlang runtime cache, got %d", len(server.erlangRuntimeCache))
	}
}

func TestDefinition_ModuleKeyword(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule MyApp.Accounts do
  @moduledoc "Manages accounts."

  alias __MODULE__.User

  def get_user(id), do: id
end`
	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", src)
	fileURI := "file://" + filepath.Join(server.projectRoot, "lib/accounts.ex")
	server.docs.Set(fileURI, src)

	// col=9 is on '__MODULE__' in the alias line (line 3)
	locs := definitionAt(t, server, fileURI, 3, 9)
	if len(locs) == 0 {
		t.Fatal("expected definition for __MODULE__")
	}
	if locs[0].Range.Start.Line != 0 {
		t.Errorf("expected jump to defmodule on line 0, got line %d", locs[0].Range.Start.Line)
	}
}

func TestDefinition_ModuleKeywordSubmodule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts/user.ex", `defmodule MyApp.Accounts.User do
  def new, do: %{}
end`)
	src := `defmodule MyApp.Accounts do
  alias __MODULE__.User

  def get_user(id), do: User.new()
end`
	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", src)
	fileURI := "file://" + filepath.Join(server.projectRoot, "lib/accounts.ex")
	server.docs.Set(fileURI, src)

	// col=20 is on 'User' in alias __MODULE__.User (line 1)
	locs := definitionAt(t, server, fileURI, 1, 20)
	if len(locs) == 0 {
		t.Fatal("expected definition for __MODULE__.User")
	}
	if locs[0].Range.Start.Line != 0 {
		t.Errorf("expected jump to MyApp.Accounts.User defmodule on line 0, got line %d", locs[0].Range.Start.Line)
	}
}

func TestDefinition_KernelAutoImport(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/kernel.ex", `defmodule Kernel do
  def to_timeout(duration), do: duration
end`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.Worker do
  def run do
    to_timeout({:second, 5})
  end
end`)

	// col=5 is on 'to_timeout' (line 2)
	locs := definitionAt(t, server, uri, 2, 5)
	if len(locs) == 0 {
		t.Fatal("expected definition for Kernel auto-imported to_timeout")
	}
}

func TestDefinition_UsingInDocstring(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Regression: parseUsingBody was matching `defmacro __using__` inside @moduledoc
	// example code (heredoc) before finding the real implementation, causing
	// cachedUsing to return stale/wrong data and go-to-definition to fail.
	macroProviderSrc := `defmodule MyApp.MacroProvider do
  def embedded_schema(block), do: block
end`
	schemaBaseSrc := `defmodule MyApp.SchemaBase do
  @moduledoc """
  Example usage:

      defmodule MyApp.Schema do
        defmacro __using__(_) do
          quote do
            use MyApp.SchemaBase
          end
        end
      end

  """

  defmacro __using__(_) do
    quote do
      import MyApp.MacroProvider
    end
  end
end`
	callerSrc := `defmodule MyApp.Record do
  use MyApp.SchemaBase

  embedded_schema do
    :ok
  end
end`

	indexFile(t, server.store, server.projectRoot, "lib/macro_provider.ex", macroProviderSrc)
	indexFile(t, server.store, server.projectRoot, "lib/schema_base.ex", schemaBaseSrc)
	schemaBaseURI := "file://" + filepath.Join(server.projectRoot, "lib/schema_base.ex")
	server.docs.Set(schemaBaseURI, schemaBaseSrc)

	callerURI := "file://" + filepath.Join(server.projectRoot, "lib/record.ex")
	server.docs.Set(callerURI, callerSrc)

	// col=2 is on 'embedded_schema' (line 3 in callerSrc, 0-indexed)
	locs := definitionAt(t, server, callerURI, 3, 2)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for bare macro call; __using__ in docstring should not shadow real __using__")
	}
}

func TestDefinition_BareTypeReference(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Regression: bare type references (e.g. charge_type()) inside the same module
	// were not resolved because FindFunctionDefinition only checked FuncDefRe, not TypeDefRe.
	src := `defmodule MyApp.Payment do
  @type charge_type :: :OUR | :BEN | :SHA

  @type params :: %{
    required(:charge) => charge_type()
  }
end`
	path := filepath.Join(server.projectRoot, "lib", "payment.ex")
	indexFile(t, server.store, server.projectRoot, "lib/payment.ex", src)
	fileURI := "file://" + path
	server.docs.Set(fileURI, src)

	// col=26 is on 'charge_type' in the @type params line (line 4)
	locs := definitionAt(t, server, fileURI, 4, 26)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for bare type reference charge_type()")
	}
	// Should jump to the @type charge_type definition on line 1 (0-indexed)
	if locs[0].Range.Start.Line != 1 {
		t.Errorf("expected jump to @type charge_type on line 1, got line %d", locs[0].Range.Start.Line)
	}
}

func TestDefinition_BareTypeReferenceInStructType(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Regression: bare type reference inside a struct type definition.
	src := `defmodule MyApp.Order do
  @type status :: :pending | :complete

  @type t :: %__MODULE__{
    status: status()
  }
end`
	path := filepath.Join(server.projectRoot, "lib", "order.ex")
	indexFile(t, server.store, server.projectRoot, "lib/order.ex", src)
	fileURI := "file://" + path
	server.docs.Set(fileURI, src)

	// col=13 is on 'status' in the @type t definition (line 4)
	locs := definitionAt(t, server, fileURI, 4, 13)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for bare type reference status()")
	}
	if locs[0].Range.Start.Line != 1 {
		t.Errorf("expected jump to @type status on line 1, got line %d", locs[0].Range.Start.Line)
	}
}

func TestDefinition_Variable(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  def process(user) do
    name = user.name
    IO.puts(name)
  end
end`)

	// Cursor on "name" at line 3 col 12 (the reference in IO.puts)
	locs := definitionAt(t, server, uri, 3, 12)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for variable 'name'")
	}
	// Should jump to line 2 where name is first assigned
	if locs[0].Range.Start.Line != 2 {
		t.Errorf("expected definition on line 2, got line %d", locs[0].Range.Start.Line)
	}
}

func TestDefinition_VariableParam(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  def process(user) do
    IO.puts(user)
  end
end`)

	// Cursor on "user" at line 2 col 12 (the reference in IO.puts)
	locs := definitionAt(t, server, uri, 2, 12)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for param 'user'")
	}
	// Should jump to line 1 where user is the function param
	if locs[0].Range.Start.Line != 1 {
		t.Errorf("expected definition on line 1, got line %d", locs[0].Range.Start.Line)
	}
}

func TestDefinition_ImportedFunctionViaUseChain(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Regression: `import MyApp.Factory` where MyApp.Factory uses ExMachina
	// (which injects `insert` via __using__). go-to-definition on `insert`
	// was returning nil because the import lookup only checked direct
	// definitions, not the imported module's use chain.
	exMachinaSrc := `defmodule MyApp.ExMachina do
  defmacro __using__(_opts) do
    quote do
      def insert(factory_name, attrs \\ []), do: :ok
    end
  end
end`
	factorySrc := `defmodule MyApp.Factory do
  use MyApp.ExMachina
end`
	callerSrc := `defmodule MyApp.SomeTest do
  import MyApp.Factory

  def run do
    insert(:user)
  end
end`

	indexFile(t, server.store, server.projectRoot, "lib/ex_machina.ex", exMachinaSrc)
	exMachinaURI := "file://" + filepath.Join(server.projectRoot, "lib/ex_machina.ex")
	server.docs.Set(exMachinaURI, exMachinaSrc)

	indexFile(t, server.store, server.projectRoot, "lib/factory.ex", factorySrc)
	factoryURI := "file://" + filepath.Join(server.projectRoot, "lib/factory.ex")
	server.docs.Set(factoryURI, factorySrc)

	callerURI := "file://" + filepath.Join(server.projectRoot, "test/some_test.exs")
	server.docs.Set(callerURI, callerSrc)

	// col=4 is on `insert` (line 4, 0-indexed)
	locs := definitionAt(t, server, callerURI, 4, 4)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for `insert` imported from a module that uses ExMachina")
	}
}

func TestDefinition_AliasInjectedByUse(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// MyApp.Schema.__using__ injects `alias MyApp.Meta` into consumer modules.
	// Go-to-definition on `Meta.source(x)` should resolve Meta → MyApp.Meta
	// via the use-injected alias.
	schemaSrc := `defmodule MyApp.Schema do
  defmacro __using__(_opts) do
    quote do
      alias MyApp.Meta
      alias MyApp.Config
    end
  end
end`
	metaSrc := `defmodule MyApp.Meta do
  def source(x), do: x
end`
	callerSrc := `defmodule MyApp.MyCheck do
  use MyApp.Schema

  def run do
    Meta.source(:foo)
  end
end`

	indexFile(t, server.store, server.projectRoot, "lib/schema.ex", schemaSrc)
	schemaURI := "file://" + filepath.Join(server.projectRoot, "lib/schema.ex")
	server.docs.Set(schemaURI, schemaSrc)

	indexFile(t, server.store, server.projectRoot, "lib/meta.ex", metaSrc)

	callerURI := "file://" + filepath.Join(server.projectRoot, "lib/my_check.ex")
	server.docs.Set(callerURI, callerSrc)

	// line 4 (0-indexed): `    Meta.source(:foo)` — col 4 is on `Meta`
	locs := definitionAt(t, server, callerURI, 4, 4)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for `Meta` resolved via alias injected by `use MyApp.Schema`")
	}

	// Should resolve to the MyApp.Meta module definition
	found := false
	for _, loc := range locs {
		if strings.Contains(string(loc.URI), "meta.ex") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected definition location in meta.ex, got %v", locs)
	}
}

func TestHover_AliasInjectedByUse(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	schemaSrc := `defmodule MyApp.Schema do
  defmacro __using__(_opts) do
    quote do
      alias MyApp.Meta
    end
  end
end`
	metaSrc := `defmodule MyApp.Meta do
  @doc "Returns the source from meta"
  def source(x), do: x
end`
	callerSrc := `defmodule MyApp.MyCheck do
  use MyApp.Schema

  def run do
    Meta.source(:foo)
  end
end`

	indexFile(t, server.store, server.projectRoot, "lib/schema.ex", schemaSrc)
	schemaURI := "file://" + filepath.Join(server.projectRoot, "lib/schema.ex")
	server.docs.Set(schemaURI, schemaSrc)

	indexFile(t, server.store, server.projectRoot, "lib/meta.ex", metaSrc)

	callerURI := "file://" + filepath.Join(server.projectRoot, "lib/my_check.ex")
	server.docs.Set(callerURI, callerSrc)

	// line 4 (0-indexed): `    Meta.source(:foo)` — col 9 is on `source`
	hover, err := server.Hover(context.Background(), &protocol.HoverParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(callerURI)},
			Position:     protocol.Position{Line: 4, Character: 9},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if hover == nil {
		t.Fatal("expected hover result for Meta.source resolved via use-injected alias, got nil")
	}
}

func TestDefinition_AliasInjectedByUse_MultiAliasUnexpectedTokens_NoHang(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Regression: malformed tokens inside a multi-alias brace list must not hang
	// alias parsing, and valid children in the same list should still resolve.
	schemaSrc := `defmodule MyApp.Schema do
  defmacro __using__(_opts) do
    quote do
      alias MyApp.{:unexpected, Meta, 42}
    end
  end
end`
	metaSrc := `defmodule MyApp.Meta do
  def source(x), do: x
end`
	callerSrc := `defmodule MyApp.MyCheck do
  use MyApp.Schema

  def run do
    Meta.source(:foo)
  end
end`

	indexFile(t, server.store, server.projectRoot, "lib/schema.ex", schemaSrc)
	indexFile(t, server.store, server.projectRoot, "lib/meta.ex", metaSrc)

	callerURI := "file://" + filepath.Join(server.projectRoot, "lib/my_check.ex")
	server.docs.Set(callerURI, callerSrc)

	type definitionResult struct {
		locs []protocol.Location
		err  error
	}
	done := make(chan definitionResult, 1)
	go func() {
		locs, err := server.Definition(context.Background(), &protocol.DefinitionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(callerURI)},
				Position:     protocol.Position{Line: 4, Character: 4},
			},
		})
		done <- definitionResult{locs: locs, err: err}
	}()

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if len(got.locs) == 0 {
			t.Fatal("expected definition for Meta from use-injected alias")
		}
		foundMeta := false
		for _, loc := range got.locs {
			if strings.Contains(string(loc.URI), "meta.ex") {
				foundMeta = true
				break
			}
		}
		if !foundMeta {
			t.Fatalf("expected definition location in meta.ex, got %v", got.locs)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("definition timed out; possible infinite loop in multi-alias brace scanning")
	}
}

func TestReferences_UseWithOptOverride(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Remote.Mox: imports the `mod` opt (default Mox) via unquote
	indexFile(t, server.store, server.projectRoot, "lib/mox.ex", `defmodule Remote.Mox do
  defmacro __using__(opts \\ []) do
    mod = Keyword.get(opts, :mod, Mox)
    quote do
      import unquote(mod)
    end
  end
end
`)
	indexFile(t, server.store, server.projectRoot, "lib/mox_lib.ex", `defmodule Mox do
  def expect(mock, name, fun), do: :ok
end
`)
	indexFile(t, server.store, server.projectRoot, "lib/hammox_lib.ex", `defmodule Hammox do
  def expect(mock, name, fun), do: :ok
end
`)

	// Two consumers: one with default Mox, one with mod: Hammox override
	defaultCallerSrc := `defmodule DefaultTest do
  use Remote.Mox

  def run do
    expect(MyMock, :foo, fn -> :ok end)
  end
end
`
	overrideCallerSrc := `defmodule OverrideTest do
  use Remote.Mox, mod: Hammox

  def run do
    expect(MyMock, :foo, fn -> :ok end)
  end
end
`
	overridePath := filepath.Join(server.projectRoot, "test", "override_test.ex")
	indexFile(t, server.store, server.projectRoot, "test/default_test.ex", defaultCallerSrc)
	indexFile(t, server.store, server.projectRoot, "test/override_test.ex", overrideCallerSrc)

	// Go-to-references on `expect` from the override file (mod: Hammox)
	overrideURI := "file://" + overridePath
	server.docs.Set(overrideURI, overrideCallerSrc)

	locs := referencesAt(t, server, overrideURI, 4, 4)
	if len(locs) == 0 {
		t.Fatal("expected references for expect with mod: Hammox override")
	}

	// The consumers share an injector, but their expect/3 providers differ.
	foundDefault, foundOverride := false, false
	for _, loc := range locs {
		locStr := string(loc.URI)
		if strings.Contains(locStr, "default_test.ex") {
			foundDefault = true
		}
		if strings.Contains(locStr, "override_test.ex") {
			foundOverride = true
		}
	}
	if foundDefault {
		t.Error("Hammox.expect must not include a call to Mox.expect in default_test.ex")
	}
	if !foundOverride {
		t.Error("expected reference in override_test.ex")
	}
}

// A consumer may override a function injected by __using__. References to that
// explicit consumer definition must not expand through the injector to bare
// calls in every other consumer: each consumer owns a distinct generated
// function. Oban.Worker.new/1 is a real-world instance of this pattern.
func TestReferences_ExplicitOverrideExcludesOtherUseConsumers(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	injectorSrc := `defmodule SharedLib.Worker do
  defmacro __using__(_opts) do
    quote do
      def generated_action(arg), do: arg
      defoverridable generated_action: 1
    end
  end
end
`
	overrideSrc := `defmodule MyApp.SpecialWorker do
  use SharedLib.Worker

  def generated_action(arg), do: super(arg)
end
`
	otherSrc := `defmodule MyApp.OtherWorker do
  use SharedLib.Worker

  def run(arg) do
    generated_action(arg)
  end
end
`
	callerSrc := `defmodule MyApp.Caller do
  def run(arg), do: MyApp.SpecialWorker.generated_action(arg)
end
`

	indexFile(t, server.store, server.projectRoot, "lib/shared_lib/worker.ex", injectorSrc)
	overridePath := filepath.Join(server.projectRoot, "lib/my_app/special_worker.ex")
	indexFile(t, server.store, server.projectRoot, "lib/my_app/special_worker.ex", overrideSrc)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/other_worker.ex", otherSrc)
	callerPath := filepath.Join(server.projectRoot, "lib/my_app/caller.ex")
	indexFile(t, server.store, server.projectRoot, "lib/my_app/caller.ex", callerSrc)

	overrideURI := string(uri.File(overridePath))
	server.docs.Set(overrideURI, overrideSrc)
	locs := referencesAt(t, server, overrideURI, 3, 6)

	if len(locs) != 1 || uriToPath(locs[0].URI) != callerPath {
		t.Fatalf("expected only the qualified call to the explicit override, got %v", locs)
	}
}

// Later use declarations win when multiple macros inject the same overridable
// name. Resolution and references must choose the same injector rather than
// merging calls from unrelated consumers of both providers.
func TestReferences_LaterUseShadowsEarlierInjector(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	firstSrc := `defmodule SharedLib.FirstWorker do
  defmacro __using__(_opts) do
    quote do
      def injected_action(arg), do: {:first, arg}
      defoverridable injected_action: 1
    end
  end
end
`
	secondSrc := `defmodule SharedLib.SecondWorker do
  defmacro __using__(_opts) do
    quote do
      def injected_action(arg), do: {:second, arg}
    end
  end
end
`
	bothSrc := `defmodule MyApp.CombinedWorker do
  use SharedLib.FirstWorker
  use SharedLib.SecondWorker

  def run(arg) do
    injected_action(arg)
  end
end
`
	firstCallerSrc := `defmodule MyApp.FirstCaller do
  use SharedLib.FirstWorker

  def run(arg) do
    injected_action(arg)
  end
end
`
	secondCallerSrc := `defmodule MyApp.SecondCaller do
  use SharedLib.SecondWorker

  def run(arg) do
    injected_action(arg)
  end
end
`

	indexFile(t, server.store, server.projectRoot, "lib/shared_lib/first_worker.ex", firstSrc)
	indexFile(t, server.store, server.projectRoot, "lib/shared_lib/second_worker.ex", secondSrc)
	bothPath := filepath.Join(server.projectRoot, "lib/my_app/combined_worker.ex")
	indexFile(t, server.store, server.projectRoot, "lib/my_app/combined_worker.ex", bothSrc)
	firstCallerPath := filepath.Join(server.projectRoot, "lib/my_app/first_caller.ex")
	indexFile(t, server.store, server.projectRoot, "lib/my_app/first_caller.ex", firstCallerSrc)
	secondCallerPath := filepath.Join(server.projectRoot, "lib/my_app/second_caller.ex")
	indexFile(t, server.store, server.projectRoot, "lib/my_app/second_caller.ex", secondCallerSrc)

	bothURI := string(uri.File(bothPath))
	server.docs.Set(bothURI, bothSrc)
	tf := NewTokenizedFile(bothSrc)
	if got := server.resolveCursorCall(bothPath, tf, 5, 6, "", "injected_action").declarationModule(); got != "SharedLib.SecondWorker" {
		t.Fatalf("later use should win resolution: got %q", got)
	}

	locs := referencesAt(t, server, bothURI, 5, 6)
	seen := make(map[string]bool, len(locs))
	for _, loc := range locs {
		seen[uriToPath(loc.URI)] = true
	}
	if !seen[bothPath] || !seen[secondCallerPath] {
		t.Fatalf("expected combined and second-provider calls, got %v", locs)
	}
	if seen[firstCallerPath] {
		t.Fatalf("earlier shadowed injector leaked an unrelated call: %v", locs)
	}
}

func TestReferences_TransitiveUseChain(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// The macro provider defines `special_field` as a macro.
	macroProviderSrc := `defmodule MyApp.MacroProvider do
  defmacro special_field(name, type) do
    quote do: :ok
  end
end`

	// The base worker injects the macro provider via its __using__.
	baseWorkerSrc := `defmodule MyApp.BaseWorker do
  defmacro __using__(_opts) do
    quote do
      import MyApp.MacroProvider
    end
  end
end`

	// The concrete worker uses BaseWorker, making special_field available.
	workerSrc := `defmodule MyApp.ConcreteWorker do
  use MyApp.BaseWorker

  special_field :name, :string
end`

	indexFile(t, server.store, server.projectRoot, "lib/macro_provider.ex", macroProviderSrc)
	indexFile(t, server.store, server.projectRoot, "lib/base_worker.ex", baseWorkerSrc)
	workerPath := filepath.Join(server.projectRoot, "lib/worker.ex")
	indexFile(t, server.store, server.projectRoot, "lib/worker.ex", workerSrc)

	macroProviderURI := "file://" + filepath.Join(server.projectRoot, "lib/macro_provider.ex")
	server.docs.Set(macroProviderURI, macroProviderSrc)
	baseWorkerURI := "file://" + filepath.Join(server.projectRoot, "lib/base_worker.ex")
	server.docs.Set(baseWorkerURI, baseWorkerSrc)
	workerURI := "file://" + filepath.Join(server.projectRoot, "lib/worker.ex")
	server.docs.Set(workerURI, workerSrc)

	// Hovering on `special_field` at line 1 of macro_provider.ex (col on the name)
	locs := referencesAt(t, server, macroProviderURI, 1, 13)
	if len(locs) == 0 {
		t.Fatal("expected references for special_field via transitive use chain")
	}
	found := false
	for _, loc := range locs {
		if strings.Contains(string(loc.URI), "worker.ex") && loc.Range.Start.Line == 3 {
			found = true
		}
	}
	if !found {
		t.Errorf("expected worker.ex:3 in references, got: %v", locs)
	}
	_ = workerPath
}

func TestReferences_DeepTransitiveUseChain(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Regression: `use A` → A.__using__ calls `use B` → B.__using__ calls `use C`
	// → C defines a macro. go-to-references on C.macro should find callers even
	// when the use chain is 3 hops deep.
	definerSrc := `defmodule MyApp.MacroDefs do
  defmacro schema_field(name) do
    quote do: :ok
  end
end`
	levelCSrc := `defmodule MyApp.Level.C do
  defmacro __using__(_) do
    quote do
      import MyApp.MacroDefs
    end
  end
end`
	levelBSrc := `defmodule MyApp.Level.B do
  defmacro __using__(_) do
    quote do
      use MyApp.Level.C
    end
  end
end`
	levelASrc := `defmodule MyApp.Level.A do
  defmacro __using__(_) do
    quote do
      use MyApp.Level.B
    end
  end
end`
	callerSrc := `defmodule MyApp.Caller do
  use MyApp.Level.A

  schema_field :name
end`

	indexFile(t, server.store, server.projectRoot, "lib/macro_defs.ex", definerSrc)
	indexFile(t, server.store, server.projectRoot, "lib/level_c.ex", levelCSrc)
	indexFile(t, server.store, server.projectRoot, "lib/level_b.ex", levelBSrc)
	indexFile(t, server.store, server.projectRoot, "lib/level_a.ex", levelASrc)
	indexFile(t, server.store, server.projectRoot, "lib/caller.ex", callerSrc)

	definerURI := "file://" + filepath.Join(server.projectRoot, "lib/macro_defs.ex")
	server.docs.Set(definerURI, definerSrc)
	callerURI := "file://" + filepath.Join(server.projectRoot, "lib/caller.ex")
	server.docs.Set(callerURI, callerSrc)
	for _, f := range []struct{ uri, src string }{
		{"file://" + filepath.Join(server.projectRoot, "lib/level_c.ex"), levelCSrc},
		{"file://" + filepath.Join(server.projectRoot, "lib/level_b.ex"), levelBSrc},
		{"file://" + filepath.Join(server.projectRoot, "lib/level_a.ex"), levelASrc},
	} {
		server.docs.Set(f.uri, f.src)
	}

	// col=13 is on `schema_field` definition in macro_defs.ex (line 1)
	locs := referencesAt(t, server, definerURI, 1, 13)
	if len(locs) == 0 {
		t.Fatal("expected references for schema_field via 3-hop transitive use chain")
	}
	found := false
	for _, loc := range locs {
		if strings.Contains(string(loc.URI), "caller.ex") && loc.Range.Start.Line == 3 {
			found = true
		}
	}
	if !found {
		t.Errorf("expected caller.ex:3 in references for deep transitive use chain, got: %v", locs)
	}
}

func TestReferences_UsingMacroShowsUseSites(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	macroSrc := `defmodule MyApp.Schema do
  defmacro __using__(_opts) do
    quote do
      import Ecto.Schema
    end
  end
end`
	callerASrc := `defmodule MyApp.User do
  use MyApp.Schema
end`
	callerBSrc := `defmodule MyApp.Post do
  use MyApp.Schema
end`

	indexFile(t, server.store, server.projectRoot, "lib/schema.ex", macroSrc)
	indexFile(t, server.store, server.projectRoot, "lib/user.ex", callerASrc)
	indexFile(t, server.store, server.projectRoot, "lib/post.ex", callerBSrc)

	schemaURI := "file://" + filepath.Join(server.projectRoot, "lib/schema.ex")
	server.docs.Set(schemaURI, macroSrc)

	// col=13 is on `__using__` in "  defmacro __using__(_opts) do"
	locs := referencesAt(t, server, schemaURI, 1, 13)
	if len(locs) != 2 {
		t.Fatalf("expected 2 use sites, got %d: %v", len(locs), locs)
	}

	paths := make(map[string]bool)
	for _, loc := range locs {
		paths[string(loc.URI)] = true
	}
	userURI := "file://" + filepath.Join(server.projectRoot, "lib/user.ex")
	postURI := "file://" + filepath.Join(server.projectRoot, "lib/post.ex")
	if !paths[userURI] {
		t.Errorf("expected user.ex in use sites, got: %v", locs)
	}
	if !paths[postURI] {
		t.Errorf("expected post.ex in use sites, got: %v", locs)
	}
}

func TestReferences_BareFunctionCalls(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule MyApp.Service do
  def run(args) do
    result = do_work(args)
    result |> validate
  end

  defp do_work(args) do
    {:ok, args}
  end

  defp validate(result) do
    result
  end
end`

	indexFile(t, server.store, server.projectRoot, "lib/service.ex", src)
	serviceURI := "file://" + filepath.Join(server.projectRoot, "lib/service.ex")
	server.docs.Set(serviceURI, src)

	// References for do_work (private function) — cursor on the defp line
	locs := referencesAt(t, server, serviceURI, 6, 8)
	found := false
	for _, loc := range locs {
		if loc.Range.Start.Line == 2 { // call on line 3 (0-indexed = 2)
			found = true
		}
	}
	if !found {
		t.Errorf("expected bare call to do_work on line 3, got: %v", locs)
	}

	// References for validate (pipe call) — cursor on the defp line
	locs = referencesAt(t, server, serviceURI, 10, 8)
	found = false
	for _, loc := range locs {
		if loc.Range.Start.Line == 3 { // pipe call on line 4 (0-indexed = 3)
			found = true
		}
	}
	if !found {
		t.Errorf("expected pipe call to validate on line 4, got: %v", locs)
	}
}

func TestReferences_PublicBarePipeCall(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Mimics: def get_company_by_slug, then |> get_company_by_slug() in same module,
	// plus a qualified call from another file.
	defSrc := `defmodule MyApp.Companies.CRUD do
  def get_company_by_slug(slug), do: {:ok, slug}
  def get_company_by_slug!(slug), do: slug

  def fetch_company_by_slug(slug) do
    slug
    |> get_company_by_slug()
  end
end`

	callerSrc := `defmodule MyApp.Web do
  def show(slug) do
    MyApp.Companies.CRUD.get_company_by_slug(slug)
  end
end`

	indexFile(t, server.store, server.projectRoot, "lib/crud.ex", defSrc)
	indexFile(t, server.store, server.projectRoot, "lib/web.ex", callerSrc)
	defURI := "file://" + filepath.Join(server.projectRoot, "lib/crud.ex")
	server.docs.Set(defURI, defSrc)

	// Trigger refs from the def line (line 1, col 6) — cursor on "get_company_by_slug"
	locs := referencesAt(t, server, defURI, 1, 6)

	// Should find:
	// - line 6: |> get_company_by_slug() (bare pipe call in same module)
	// - line 2 in web.ex: qualified call
	foundPipe := false
	foundQualified := false
	for _, loc := range locs {
		if loc.Range.Start.Line == 6 { // pipe call (0-indexed)
			foundPipe = true
		}
		if strings.Contains(string(loc.URI), "web.ex") {
			foundQualified = true
		}
	}
	if !foundPipe {
		lines := make([]string, len(locs))
		for i, loc := range locs {
			lines[i] = fmt.Sprintf("  %s:%d", loc.URI, loc.Range.Start.Line)
		}
		t.Errorf("expected bare pipe call on line 6, got:\n%s", strings.Join(lines, "\n"))
	}
	if !foundQualified {
		t.Error("expected qualified call from web.ex")
	}

	// Also trigger refs from the pipe call site (line 6, col 7) — cursor on "get_company_by_slug" in the pipe
	locs2 := referencesAt(t, server, defURI, 6, 7)
	foundDef := false
	foundQualified2 := false
	for _, loc := range locs2 {
		if loc.Range.Start.Line == 1 || loc.Range.Start.Line == 2 { // def lines
			foundDef = true
		}
		if strings.Contains(string(loc.URI), "web.ex") {
			foundQualified2 = true
		}
	}
	if !foundDef {
		lines := make([]string, len(locs2))
		for i, loc := range locs2 {
			lines[i] = fmt.Sprintf("  %s:%d", loc.URI, loc.Range.Start.Line)
		}
		t.Errorf("refs from pipe call site: expected def lines, got:\n%s", strings.Join(lines, "\n"))
	}
	if !foundQualified2 {
		lines := make([]string, len(locs2))
		for i, loc := range locs2 {
			lines[i] = fmt.Sprintf("  %s:%d", loc.URI, loc.Range.Start.Line)
		}
		t.Errorf("refs from pipe call site: expected qualified call from web.ex, got:\n%s", strings.Join(lines, "\n"))
	}
}

func TestReferences_FollowDelegateReverse(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// MyApp.Accounts.CRUD defines the real function
	crudSrc := `defmodule MyApp.Accounts.CRUD do
  def list_users, do: []

  def other do
    list_users()
  end
end`

	// MyApp.Accounts delegates to CRUD
	facadeSrc := `defmodule MyApp.Accounts do
  defdelegate list_users(), to: MyApp.Accounts.CRUD
end`

	// Callers use the facade module
	callerSrc := `defmodule MyApp.Web do
  alias MyApp.Accounts

  def index do
    Accounts.list_users()
  end
end`

	indexFile(t, server.store, server.projectRoot, "lib/crud.ex", crudSrc)
	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", facadeSrc)
	indexFile(t, server.store, server.projectRoot, "lib/web.ex", callerSrc)

	crudURI := "file://" + filepath.Join(server.projectRoot, "lib/crud.ex")
	server.docs.Set(crudURI, crudSrc)

	// Go-to-refs on the real definition in CRUD (line 1: "def list_users")
	locs := referencesAt(t, server, crudURI, 1, 6)

	// Should find the call through the delegate facade in web.ex
	foundDelegateRef := false
	for _, loc := range locs {
		if strings.Contains(string(loc.URI), "web.ex") {
			foundDelegateRef = true
		}
	}
	if !foundDelegateRef {
		lines := make([]string, len(locs))
		for i, loc := range locs {
			lines[i] = fmt.Sprintf("  %s:%d", loc.URI, loc.Range.Start.Line)
		}
		t.Errorf("expected ref from web.ex (via defdelegate), got:\n%s", strings.Join(lines, "\n"))
	}
}

func TestReferences_NestedModuleDefinition(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Nested module: defmodule MoneyResponse inside Money creates
	// MyApp.Money.MoneyResponse, but the defmodule line says just "MoneyResponse"
	defSrc := `defmodule MyApp.Money do
  defmodule MoneyResponse do
    def schema, do: %{}
  end
end
`
	callerSrc := `defmodule MyApp.Cards do
  alias MyApp.Money.MoneyResponse

  def show do
    MoneyResponse.schema()
  end
end
`
	defPath := filepath.Join(server.projectRoot, "lib", "money.ex")
	indexFile(t, server.store, server.projectRoot, "lib/money.ex", defSrc)
	indexFile(t, server.store, server.projectRoot, "lib/cards.ex", callerSrc)

	defURI := "file://" + defPath
	server.docs.Set(defURI, defSrc)

	// Go-to-references on "MoneyResponse" in the defmodule line (line 1, col 13)
	locs := referencesAt(t, server, defURI, 1, 13)
	if len(locs) == 0 {
		t.Fatal("expected references for nested module MoneyResponse")
	}
	// Should find the alias and/or usage in cards.ex
	foundCallerRef := false
	for _, loc := range locs {
		if strings.Contains(string(loc.URI), "cards.ex") {
			foundCallerRef = true
			break
		}
	}
	if !foundCallerRef {
		t.Error("expected reference in cards.ex for nested module MoneyResponse")
	}
}

func TestReferences_NestedDefmoduleWithConflictingAlias(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// The nested defmodule TransactionRecord creates MyApp.Payments.TransactionRecord,
	// but inside it there's `alias MyApp.Billing.TransactionRecord` (a different module).
	// Go-to-references on the defmodule line should find references to the API module,
	// NOT the billing module.
	defSrc := `defmodule MyApp.Payments do
  defmodule TransactionRecord do
    alias MyApp.Billing.TransactionRecord

    def schema, do: %{}
  end
end
`
	callerSrc := `defmodule MyApp.Web do
  alias MyApp.Payments.TransactionRecord

  def show do
    TransactionRecord.schema()
  end
end
`
	// Also index the billing module so the alias has a target
	billingSrc := `defmodule MyApp.Billing.TransactionRecord do
  def get(id), do: id
end
`
	defPath := filepath.Join(server.projectRoot, "lib", "payments.ex")
	indexFile(t, server.store, server.projectRoot, "lib/payments.ex", defSrc)
	indexFile(t, server.store, server.projectRoot, "lib/web.ex", callerSrc)
	indexFile(t, server.store, server.projectRoot, "lib/billing.ex", billingSrc)

	defURI := "file://" + defPath
	server.docs.Set(defURI, defSrc)

	// Go-to-references on "TransactionRecord" in the defmodule line (line 1, col 13)
	locs := referencesAt(t, server, defURI, 1, 13)

	// Should find references to MyApp.Payments.TransactionRecord (the API module),
	// NOT MyApp.Billing.TransactionRecord
	foundWebRef := false
	foundBillingRef := false
	for _, loc := range locs {
		locStr := string(loc.URI)
		if strings.Contains(locStr, "web.ex") {
			foundWebRef = true
		}
		if strings.Contains(locStr, "billing.ex") {
			foundBillingRef = true
		}
	}
	if !foundWebRef {
		t.Error("expected reference in web.ex for the API TransactionRecord module")
	}
	if foundBillingRef {
		t.Error("should NOT return references to MyApp.Billing.TransactionRecord")
	}
}

func TestDefinition_QualifiedCallOnNestedModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Inner.helper() called from parent Outer — "Inner" is an implicit alias
	// for MyApp.Outer.Inner created by the nested defmodule.
	content := `defmodule MyApp.Outer do
  defmodule Inner do
    def helper, do: :ok
  end

  def run do
    Inner.helper()
  end
end
`
	path := filepath.Join(server.projectRoot, "lib", "outer.ex")
	indexFile(t, server.store, server.projectRoot, "lib/outer.ex", content)
	docURI := "file://" + path
	server.docs.Set(docURI, content)

	// Go-to-definition on "helper" in Inner.helper() (line 6, col 10)
	locs := definitionAt(t, server, docURI, 6, 10)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for Inner.helper() via implicit alias")
	}
	// Should jump to def helper on line 2
	if locs[0].Range.Start.Line != 2 {
		t.Errorf("expected jump to line 2 (def helper), got line %d", locs[0].Range.Start.Line)
	}
}

func TestDefinition_TripleNestedModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule MyApp.A do
  defmodule B do
    defmodule C do
      def deep, do: :ok
    end
  end

  def run do
    B.C.deep()
  end
end
`
	path := filepath.Join(server.projectRoot, "lib", "a.ex")
	indexFile(t, server.store, server.projectRoot, "lib/a.ex", content)
	docURI := "file://" + path
	server.docs.Set(docURI, content)

	// Go-to-definition on "deep" in B.C.deep() (line 8, col 8)
	locs := definitionAt(t, server, docURI, 8, 8)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for triple-nested B.C.deep()")
	}
	if locs[0].Range.Start.Line != 3 {
		t.Errorf("expected jump to line 3 (def deep), got line %d", locs[0].Range.Start.Line)
	}
}

func TestResolveBareFunctionModule_ParentScopeFunction(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Function defined in Outer, bare-called from inside Inner.
	// The enclosing module at the call site is Inner (which doesn't define it),
	// so the file-scan fallback should find it in Outer.
	content := `defmodule MyApp.Outer do
  def shared_helper, do: :ok

  defmodule Inner do
    def run do
      shared_helper()
    end
  end
end
`
	path := filepath.Join(server.projectRoot, "lib", "outer.ex")
	indexFile(t, server.store, server.projectRoot, "lib/outer.ex", content)
	docURI := "file://" + path
	server.docs.Set(docURI, content)

	// Go-to-definition on shared_helper() inside Inner (line 5, col 6)
	locs := definitionAt(t, server, docURI, 5, 6)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for parent-scope function called from nested module")
	}
	if locs[0].Range.Start.Line != 1 {
		t.Errorf("expected jump to line 1 (def shared_helper in Outer), got line %d", locs[0].Range.Start.Line)
	}
}

func TestReferences_ModuleOnlyExcludesFunctionCalls(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	guardsSrc := `defmodule MyApp.Guards do
  defguard is_positive(x) when x > 0
  defguard is_negative(x) when x < 0
end`

	consumerSrc := `defmodule MyApp.Consumer do
  import MyApp.Guards

  def check(x) when is_positive(x), do: :pos
  def check(x) when is_negative(x), do: :neg
end`

	indexFile(t, server.store, server.projectRoot, "lib/guards.ex", guardsSrc)
	indexFile(t, server.store, server.projectRoot, "lib/consumer.ex", consumerSrc)

	consumerURI := "file://" + filepath.Join(server.projectRoot, "lib/consumer.ex")
	server.docs.Set(consumerURI, consumerSrc)

	// References on the module name "MyApp.Guards" at the import line
	// should return only the import, not the bare guard function calls.
	locs := referencesAt(t, server, consumerURI, 1, 10)

	for _, loc := range locs {
		locURI := string(loc.URI)
		line := loc.Range.Start.Line
		// Lines 3 and 4 are bare guard calls — they should NOT appear.
		if strings.Contains(locURI, "consumer.ex") && (line == 3 || line == 4) {
			t.Errorf("module-only references should not include function call at line %d", line)
		}
	}
}

func TestReferences_Variable(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp do
  def process(data) do
    result = transform(data)
    log(result)
    result
  end
end`)

	// Cursor on "result" at line 2 (0-based), col 4
	locs := referencesAt(t, server, uri, 2, 4)
	if len(locs) != 3 {
		t.Fatalf("expected 3 occurrences of 'result', got %d", len(locs))
	}
	for _, loc := range locs {
		if string(loc.URI) != uri {
			t.Errorf("expected URI %q, got %q", uri, loc.URI)
		}
	}
	lines := []uint32{locs[0].Range.Start.Line, locs[1].Range.Start.Line, locs[2].Range.Start.Line}
	expected := []uint32{2, 3, 4}
	for i, got := range lines {
		if got != expected[i] {
			t.Errorf("occurrence %d: expected line %d, got %d", i, expected[i], got)
		}
	}
}

func TestReferences_VariableScopedToFunction(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp do
  def first(x) do
    x + 1
  end

  def second(x) do
    x * 2
  end
end`)

	// Cursor on "x" in first/1 at line 1, col 12
	locs := referencesAt(t, server, uri, 1, 12)
	if len(locs) != 2 {
		t.Fatalf("expected 2 occurrences of 'x' in first/1, got %d", len(locs))
	}
	for _, loc := range locs {
		line := loc.Range.Start.Line
		if line != 1 && line != 2 {
			t.Errorf("unexpected line %d — should only see lines 1 and 2 (first/1 scope)", line)
		}
	}
}

func TestReferences_BareFunctionCallInsideWithBlock(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule MyApp.Service do
  def run(args) do
    with {:ok, result} <- do_work(args) do
      format(result)
    end
  end

  defp do_work(args) do
    {:ok, args}
  end

  defp format(result) do
    result
  end
end`

	indexFile(t, server.store, server.projectRoot, "lib/service.ex", src)
	serviceURI := "file://" + filepath.Join(server.projectRoot, "lib/service.ex")
	server.docs.Set(serviceURI, src)

	// References for "do_work" from the call site inside with (line 2, col 30)
	// "    with {:ok, result} <- do_work(args) do"
	// do_work starts at col 27
	locs := referencesAt(t, server, serviceURI, 2, 27)
	if len(locs) == 0 {
		t.Fatal("expected function references for 'do_work' inside with block, got none")
	}

	// References for "format" from inside with do block (line 3, col 6)
	locs = referencesAt(t, server, serviceURI, 3, 6)
	if len(locs) == 0 {
		t.Fatal("expected function references for 'format' inside with do block, got none")
	}
}

func TestReferences_BareFunctionCallInsideCaseBlock(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule MyApp.Service do
  def run(args) do
    case do_work(args) do
      {:ok, result} ->
        format(result)
      _ ->
        :error
    end
  end

  defp do_work(args) do
    {:ok, args}
  end

  defp format(result) do
    result
  end
end`

	indexFile(t, server.store, server.projectRoot, "lib/service.ex", src)
	serviceURI := "file://" + filepath.Join(server.projectRoot, "lib/service.ex")
	server.docs.Set(serviceURI, src)

	// References for "do_work" from the call site inside case (line 2)
	locs := referencesAt(t, server, serviceURI, 2, 9)
	if len(locs) == 0 {
		t.Fatal("expected function references for 'do_work' inside case block, got none")
	}

	// References for "format" from inside case arm (line 4, col 8)
	locs = referencesAt(t, server, serviceURI, 4, 8)
	if len(locs) == 0 {
		t.Fatal("expected function references for 'format' inside case arm, got none")
	}
}

func TestServer_Formatting(t *testing.T) {
	_, err := exec.LookPath("mix")
	if err != nil {
		t.Skip("mix not available in PATH")
	}

	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Create mix.exs so findMixRoot succeeds
	if err := os.WriteFile(filepath.Join(server.projectRoot, "mix.exs"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}

	unformatted := `defmodule   MyApp.Fmt   do
def   hello(   ), do:    :world
end
`
	filePath := filepath.Join(server.projectRoot, "lib", "fmt.ex")
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		t.Fatal(err)
	}
	docURI := string(uri.File(filePath))
	server.docs.Set(docURI, unformatted)

	edits, err := server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits == nil {
		t.Fatal("expected formatting edits, got nil")
	}
	if len(edits) != 1 {
		t.Fatalf("expected 1 edit, got %d", len(edits))
	}
	// Minimal edit should NOT start at line 0 — the "end\n" suffix is shared
	if edits[0].Range.Start.Character != 0 {
		t.Error("expected edit to start at character 0")
	}
	if !strings.Contains(edits[0].NewText, "defmodule MyApp.Fmt do") {
		t.Errorf("expected formatted output, got: %s", edits[0].NewText)
	}
	// The edit range should be smaller than the whole document
	if edits[0].Range.End.Line > 3 {
		t.Errorf("expected minimal edit range, but end line is %d", edits[0].Range.End.Line)
	}
}

func TestServer_Formatting_OutsideProjectRoot(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///etc/shadow.ex"
	server.docs.Set(uri, "defmodule Evil do\nend\n")

	edits, err := server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits != nil {
		t.Error("expected nil edits for file outside project root")
	}
}

func TestServer_Formatting_NonElixirFile(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.go"
	server.docs.Set(uri, "package main")

	edits, err := server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits != nil {
		t.Error("expected nil edits for non-Elixir file")
	}
}

func TestServer_Formatting_AlreadyFormatted(t *testing.T) {
	_, err := exec.LookPath("mix")
	if err != nil {
		t.Skip("mix not available in PATH")
	}

	server, cleanup := setupTestServer(t)
	defer cleanup()

	if err := os.WriteFile(filepath.Join(server.projectRoot, "mix.exs"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}

	formatted := "defmodule MyApp.Fmt do\n  def hello, do: :world\nend\n"
	filePath := filepath.Join(server.projectRoot, "lib", "fmt.ex")
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		t.Fatal(err)
	}
	docURI := string(uri.File(filePath))
	server.docs.Set(docURI, formatted)

	edits, err := server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits != nil {
		t.Error("expected nil edits for already-formatted file")
	}
}

func TestDetectElixirStdlibRoot(t *testing.T) {
	root, ok := stdlib.DetectElixirLibRoot("")
	if !ok {
		t.Skip("elixir not available in PATH")
	}

	enumPath := filepath.Join(root, "elixir", "lib", "enum.ex")
	if _, err := os.Stat(enumPath); os.IsNotExist(err) {
		t.Errorf("expected stdlib enum.ex at %s", enumPath)
	}
}

func TestFindMixRoot(t *testing.T) {
	root := t.TempDir()

	// Create a monorepo structure (no root mix.exs):
	//   root/my_app/mix.exs
	//   root/my_app/lib/
	//   root/other_project/mix.exs
	//   root/other_project/lib/
	myApp := filepath.Join(root, "my_app")
	if err := os.MkdirAll(filepath.Join(myApp, "lib"), 0755); err != nil {
		t.Fatal(err)
	}
	myAppMix := filepath.Join(myApp, "mix.exs")
	if err := os.WriteFile(myAppMix, []byte(""), 0644); err != nil {
		t.Fatal(err)
	}
	otherProject := filepath.Join(root, "other_project")
	if err := os.MkdirAll(filepath.Join(otherProject, "lib"), 0755); err != nil {
		t.Fatal(err)
	}
	otherMix := filepath.Join(otherProject, "mix.exs")
	if err := os.WriteFile(otherMix, []byte(""), 0644); err != nil {
		t.Fatal(err)
	}

	t.Run("finds nearest mix.exs from project lib dir", func(t *testing.T) {
		got := findMixRoot(filepath.Join(myApp, "lib"))
		if got != myApp {
			t.Errorf("expected %s, got %s", myApp, got)
		}
	})

	t.Run("finds mix.exs in same directory", func(t *testing.T) {
		got := findMixRoot(myApp)
		if got != myApp {
			t.Errorf("expected %s, got %s", myApp, got)
		}
	})

	t.Run("each project resolves to its own mix root", func(t *testing.T) {
		got := findMixRoot(filepath.Join(otherProject, "lib"))
		if got != otherProject {
			t.Errorf("expected %s, got %s", otherProject, got)
		}
	})

	t.Run("returns empty when no mix.exs exists", func(t *testing.T) {
		empty := t.TempDir()
		got := findMixRoot(empty)
		if got != "" {
			t.Errorf("expected empty string, got %s", got)
		}
	})
}

func TestFormatting_NoDocument(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	edits, err := server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{
			URI: "file:///nonexistent.ex",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits != nil {
		t.Error("expected nil edits for unknown document")
	}
}

func TestFormatting_NoMixProject(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	docURI := "file:///tmp/nomixroot/lib/foo.ex"
	server.docs.Set(docURI, "defmodule Foo do\nend\n")

	edits, err := server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{
			URI: protocol.DocumentURI(docURI),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits != nil {
		t.Error("expected nil edits when no mix.exs exists")
	}
}

func TestFormatter_PersistentProcessReuse(t *testing.T) {
	_, err := exec.LookPath("mix")
	if err != nil {
		t.Skip("mix not available in PATH")
	}

	server, cleanup := setupTestServer(t)
	defer cleanup()

	if err := os.WriteFile(filepath.Join(server.projectRoot, "mix.exs"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(server.projectRoot, "lib", "test.ex")
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		t.Fatal(err)
	}
	docURI := string(uri.File(filePath))
	server.docs.Set(docURI, "defmodule   Test   do\nend\n")

	// First format — starts the persistent process
	edits1, err := server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits1 == nil {
		t.Fatal("expected edits from first format")
	}

	// Second format — should reuse the same process (much faster)
	server.docs.Set(docURI, "defmodule   Test2   do\nend\n")
	start := time.Now()
	edits2, err := server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits2 == nil {
		t.Fatal("expected edits from second format")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("second format took %s, expected reuse of persistent process", elapsed)
	}
}

func TestFormatter_RestartAfterCrash(t *testing.T) {
	_, err := exec.LookPath("mix")
	if err != nil {
		t.Skip("mix not available in PATH")
	}

	server, cleanup := setupTestServer(t)
	defer cleanup()

	if err := os.WriteFile(filepath.Join(server.projectRoot, "mix.exs"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(server.projectRoot, "lib", "test.ex")
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		t.Fatal(err)
	}
	docURI := string(uri.File(filePath))
	server.docs.Set(docURI, "defmodule   Test   do\nend\n")

	// Start the persistent process
	_, err = server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Kill all persistent BEAM processes
	server.beamMu.Lock()
	for key, bp := range server.beams {
		bp.Close()
		delete(server.beams, key)
	}
	server.beamMu.Unlock()

	// Next format should recover (restart or fall back)
	server.docs.Set(docURI, "defmodule   Test2   do\nend\n")
	edits, err := server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits == nil {
		t.Fatal("expected formatting to recover after process crash")
	}
	if !strings.Contains(edits[0].NewText, "defmodule Test2 do") {
		t.Errorf("unexpected format result: %s", edits[0].NewText)
	}
}

func TestDidSave_FormatterConfigRestartDoesNotHoldBeamMuWhileClosing(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	configPath := filepath.Join(server.projectRoot, ".formatter.exs")
	if err := os.WriteFile(configPath, []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("sleep", "30")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	cmdDone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(cmdDone)
	}()
	defer func() {
		_ = cmd.Process.Kill()
		<-cmdDone
	}()

	bp := &beamProcess{
		cmd:    &commandHandle{process: cmd.Process, done: cmdDone},
		stdin:  stdin,
		ready:  make(chan struct{}),
		closed: make(chan struct{}),
	}
	bp.writeMu.Lock()
	writeLocked := true
	defer func() {
		if writeLocked {
			bp.writeMu.Unlock()
		}
	}()

	buildRoot := server.findBuildRoot(filepath.Dir(configPath))
	server.beams = map[string]*beamProcess{buildRoot: bp}

	done := make(chan error, 1)
	go func() {
		done <- server.DidSave(context.Background(), &protocol.DidSaveTextDocumentParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri.File(configPath))},
		})
	}()

	waitFor(t, func() bool {
		if !server.beamMu.TryLock() {
			return false
		}
		defer server.beamMu.Unlock()
		_, ok := server.beams[buildRoot]
		return !ok
	})

	select {
	case err := <-done:
		t.Fatalf("DidSave returned before Close was unblocked: %v", err)
	default:
	}

	if !server.beamMu.TryLock() {
		t.Fatal("expected beamMu to be released while Close was blocked")
	}
	server.beamMu.Unlock()

	bp.writeMu.Unlock()
	writeLocked = false

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("DidSave did not finish after Close was unblocked")
	}
}

func TestDidSave_FormatterConfigRestartPicksUpUpdatedConfig(t *testing.T) {
	if _, err := exec.LookPath("mix"); err != nil {
		t.Skip("mix not available in PATH")
	}

	server, cleanup := setupTestServer(t)
	defer cleanup()

	if err := os.WriteFile(filepath.Join(server.projectRoot, "mix.exs"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join(server.projectRoot, ".formatter.exs")
	if err := os.WriteFile(configPath, []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}

	filePath := filepath.Join(server.projectRoot, "lib", "test.ex")
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		t.Fatal(err)
	}
	docURI := string(uri.File(filePath))
	input := "defmodule Test do\n  def hello, do: :world\nend\n"
	server.docs.Set(docURI, input)

	edits, err := server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits != nil {
		t.Fatalf("expected initial formatting to match input, got %#v", edits)
	}

	if err := os.WriteFile(configPath, []byte("[force_do_end_blocks: true]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := server.DidSave(context.Background(), &protocol.DidSaveTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri.File(configPath))},
	}); err != nil {
		t.Fatal(err)
	}

	server.docs.Set(docURI, input)
	edits, err = server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits == nil {
		t.Fatal("expected formatting edits after .formatter.exs change")
	}
	if !strings.Contains(edits[0].NewText, "def hello do") {
		t.Fatalf("expected updated formatter config to force do/end blocks, got:\n%s", edits[0].NewText)
	}
}

func TestFormatter_ExternalFormatterConfigChangePicksUpUpdatedConfig(t *testing.T) {
	if _, err := exec.LookPath("mix"); err != nil {
		t.Skip("mix not available in PATH")
	}

	server, cleanup := setupTestServer(t)
	defer cleanup()
	defer server.closeBeams()

	if err := os.WriteFile(filepath.Join(server.projectRoot, "mix.exs"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join(server.projectRoot, ".formatter.exs")
	if err := os.WriteFile(configPath, []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}

	filePath := filepath.Join(server.projectRoot, "lib", "test.ex")
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		t.Fatal(err)
	}
	docURI := string(uri.File(filePath))
	input := "defmodule Test do\n  def hello, do: :world\nend\n"
	server.docs.Set(docURI, input)

	edits, err := server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits != nil {
		t.Fatalf("expected initial formatting to match input, got %#v", edits)
	}

	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(configPath, []byte("[force_do_end_blocks: true]\n"), 0644); err != nil {
		t.Fatal(err)
	}

	server.docs.Set(docURI, input)
	edits, err = server.Formatting(context.Background(), &protocol.DocumentFormattingParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits == nil {
		t.Fatal("expected formatting edits after external .formatter.exs change")
	}
	if !strings.Contains(edits[0].NewText, "def hello do") {
		t.Fatalf("expected external formatter config change to force do/end blocks, got:\n%s", edits[0].NewText)
	}
}

func TestFormatter_WillSaveWaitUntil(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	if err := os.WriteFile(filepath.Join(server.projectRoot, "mix.exs"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(server.projectRoot, "lib", "test.ex")
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		t.Fatal(err)
	}
	docURI := string(uri.File(filePath))
	server.docs.Set(docURI, "defmodule   Test   do\nend\n")

	edits, err := server.WillSaveWaitUntil(context.Background(), &protocol.WillSaveTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edits != nil {
		t.Fatal("expected WillSaveWaitUntil to return no edits, formatting should only happen via textDocument/formatting")
	}
}

func TestFormatter_DidOpen_SkipsDepsFiles(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Create project root mix.exs so isDepsFile can detect deps/ relative to it
	if err := os.WriteFile(filepath.Join(server.projectRoot, "mix.exs"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}

	// Create a deps structure: projectRoot/deps/some_dep/lib/foo.ex
	depsDir := filepath.Join(server.projectRoot, "deps", "some_dep", "lib")
	if err := os.MkdirAll(depsDir, 0755); err != nil {
		t.Fatal(err)
	}

	depFile := filepath.Join(depsDir, "foo.ex")
	depURI := string(uri.File(depFile))

	// Open a dep file — should NOT start a formatter process.
	// We verify by checking that no goroutine was launched: isDepsFile
	// returns true, so the eager-start path is skipped entirely.
	_ = server.DidOpen(context.Background(), &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{
			URI:  protocol.DocumentURI(depURI),
			Text: "defmodule SomeDep.Foo do\nend\n",
		},
	})

	server.beamMu.Lock()
	beamCount := len(server.beams)
	server.beamMu.Unlock()

	if beamCount != 0 {
		t.Errorf("expected no BEAM processes for dep file, got %d", beamCount)
	}
}

func TestMixCommand_SetsDir(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	dir := t.TempDir()
	cmd := server.mixCommand(context.Background(), dir, "format", "-")
	if cmd.Dir != dir {
		t.Errorf("expected Dir=%s, got %s", dir, cmd.Dir)
	}
}

// === DocumentSymbol tests ===

func documentSymbols(t *testing.T, server *Server, docURI string) []protocol.DocumentSymbol {
	t.Helper()
	result, err := server.DocumentSymbol(context.Background(), &protocol.DocumentSymbolParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
	})
	if err != nil {
		t.Fatal(err)
	}
	var symbols []protocol.DocumentSymbol
	for _, item := range result {
		if sym, ok := item.(protocol.DocumentSymbol); ok {
			symbols = append(symbols, sym)
		}
	}
	return symbols
}

func findSymbol(symbols []protocol.DocumentSymbol, name string) *protocol.DocumentSymbol {
	for i := range symbols {
		if symbols[i].Name == name {
			return &symbols[i]
		}
		if found := findSymbol(symbols[i].Children, name); found != nil {
			return found
		}
	}
	return nil
}

func collectNames(symbols []protocol.DocumentSymbol) []string {
	var names []string
	for _, s := range symbols {
		names = append(names, s.Name)
	}
	return names
}

func TestDocumentSymbol_BasicModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule MyApp.Accounts do
  @type status :: :active | :inactive

  defstruct [:name, :email]

  def list_users do
    []
  end

  defp format_user(user) do
    user
  end

  defmacro is_admin(user) do
    quote do: unquote(user).role == :admin
  end

  @opaque internal_state :: map()

  defdelegate create(params), to: MyApp.Creator
end
`
	docURI := "file:///test/accounts.ex"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)

	if len(symbols) != 1 {
		t.Fatalf("expected 1 top-level symbol, got %d", len(symbols))
	}

	mod := symbols[0]
	if mod.Name != "MyApp.Accounts" {
		t.Errorf("expected module name MyApp.Accounts, got %q", mod.Name)
	}
	if mod.Kind != protocol.SymbolKindModule {
		t.Errorf("expected Module kind, got %v", mod.Kind)
	}
	if mod.Detail != "defmodule" {
		t.Errorf("expected defmodule detail, got %q", mod.Detail)
	}

	childNames := collectNames(mod.Children)
	expectedChildren := []string{"status/0", "defstruct", "list_users/0", "format_user/1", "is_admin/1", "internal_state/0", "create/1"}
	if len(childNames) != len(expectedChildren) {
		t.Fatalf("expected %d children, got %d: %v", len(expectedChildren), len(childNames), childNames)
	}
	for i, name := range expectedChildren {
		if childNames[i] != name {
			t.Errorf("child %d: expected %q, got %q", i, name, childNames[i])
		}
	}

	// Verify kinds
	if s := findSymbol(symbols, "status/0"); s != nil && s.Kind != protocol.SymbolKindTypeParameter {
		t.Errorf("expected TypeParameter for @type, got %v", s.Kind)
	}
	if s := findSymbol(symbols, "defstruct"); s != nil && s.Kind != protocol.SymbolKindStruct {
		t.Errorf("expected Struct for defstruct, got %v", s.Kind)
	}
	if s := findSymbol(symbols, "list_users/0"); s != nil && s.Kind != protocol.SymbolKindFunction {
		t.Errorf("expected Function for def, got %v", s.Kind)
	}
	if s := findSymbol(symbols, "list_users/0"); s != nil && s.Detail != "def" {
		t.Errorf("expected def detail, got %q", s.Detail)
	}
	if s := findSymbol(symbols, "format_user/1"); s != nil && s.Detail != "defp" {
		t.Errorf("expected defp detail, got %q", s.Detail)
	}
	if s := findSymbol(symbols, "is_admin/1"); s != nil && s.Detail != "defmacro" {
		t.Errorf("expected defmacro detail, got %q", s.Detail)
	}
}

func TestDocumentSymbol_IgnoresGeneratedDeclarationNames(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule Generated do
  quote do
    def unquote(function_name)(), do: :ok
    @type unquote(type_name)() :: term()
    @callback unquote(callback_name)(term()) :: term()
  end

  def ordinary, do: :ok
end`
	docURI := "file:///test/generated.ex"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)
	if symbol := findSymbol(symbols, "unquote/1"); symbol != nil {
		t.Fatalf("generated declaration appeared as document symbol: %+v", symbol)
	}
	if symbol := findSymbol(symbols, "ordinary/0"); symbol == nil {
		t.Fatal("ordinary declaration missing from document symbols")
	}
}

func TestDocumentSymbol_NestedModules(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule MyApp.Parent do
  def parent_func, do: :ok

  defmodule Child do
    def child_func, do: :ok

    defmodule GrandChild do
      def grandchild_func, do: :ok
    end
  end
end
`
	docURI := "file:///test/nested.ex"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)
	if len(symbols) != 1 {
		t.Fatalf("expected 1 top-level, got %d", len(symbols))
	}

	parent := symbols[0]
	if parent.Name != "MyApp.Parent" {
		t.Errorf("expected MyApp.Parent, got %q", parent.Name)
	}

	// Parent should have parent_func and Child as children
	childNames := collectNames(parent.Children)
	if len(childNames) != 2 {
		t.Fatalf("expected 2 children of Parent, got %d: %v", len(childNames), childNames)
	}
	if childNames[0] != "parent_func/0" {
		t.Errorf("expected parent_func/0, got %q", childNames[0])
	}
	if childNames[1] != "Child" {
		t.Errorf("expected Child, got %q", childNames[1])
	}

	// Child should have child_func and GrandChild
	child := findSymbol(parent.Children, "Child")
	if child == nil {
		t.Fatal("Child not found")
		return
	}
	grandChild := findSymbol(child.Children, "GrandChild")
	if grandChild == nil {
		t.Fatal("GrandChild not found")
		return
	}
	if findSymbol(grandChild.Children, "grandchild_func/0") == nil {
		t.Error("grandchild_func/0 not found in GrandChild")
	}
}

func TestDocumentSymbol_EndOnTheSameLine(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule MyApp.A do
  def foo do :ok end
  def bar, do: 1
end

defmodule MyApp.B do
  test "x" do assert true end
  def baz do
    :ok
  end
end
`
	docURI := "file:///test/inline_end.ex"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)
	if names := collectNames(symbols); len(names) != 2 || names[0] != "MyApp.A" || names[1] != "MyApp.B" {
		t.Fatalf("top-level symbols = %v, want [MyApp.A MyApp.B]", names)
	}
	if names := collectNames(symbols[0].Children); len(names) != 2 || names[0] != "foo/0" || names[1] != "bar/0" {
		t.Errorf("MyApp.A children = %v, want [foo/0 bar/0]", names)
	}
	if foo := findSymbol(symbols[0].Children, "foo/0"); foo != nil && foo.Range.End.Line != 1 {
		t.Errorf("foo/0 range ends on line %d, want 1", foo.Range.End.Line)
	}
	if findSymbol(symbols[1].Children, "baz/0") == nil {
		t.Errorf("baz/0 not a child of MyApp.B: %v", collectNames(symbols[1].Children))
	}
}

func TestDocumentSymbol_FunctionBodyRanges(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule MyApp do
  def multi_line(x) do
    x + 1
  end

  def inline(x), do: x
end
`
	docURI := "file:///test/ranges.ex"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)
	mod := symbols[0]

	multiLine := findSymbol(mod.Children, "multi_line/1")
	if multiLine == nil {
		t.Fatal("multi_line/1 not found")
		return
	}
	// multi_line should span from def line to end line (lines 1-3, 0-based)
	if multiLine.Range.Start.Line != 1 {
		t.Errorf("multi_line start line: expected 1, got %d", multiLine.Range.Start.Line)
	}
	if multiLine.Range.End.Line != 3 {
		t.Errorf("multi_line end line: expected 3, got %d", multiLine.Range.End.Line)
	}

	inline := findSymbol(mod.Children, "inline/1")
	if inline == nil {
		t.Fatal("inline/1 not found")
		return
	}
	// inline should be single-line (line 5, 0-based)
	if inline.Range.Start.Line != 5 {
		t.Errorf("inline start line: expected 5, got %d", inline.Range.Start.Line)
	}
	if inline.Range.End.Line != 5 {
		t.Errorf("inline end line: expected 5, got %d", inline.Range.End.Line)
	}
}

func TestDocumentSymbol_SelectionRangeContainedInRange(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule MyApp.Accounts do
  def list_users do
    []
  end

  defmodule Permissions do
    def can_edit?(user) do
      true
    end
  end
end
`
	docURI := "file:///test/contained.ex"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)

	var checkContainment func(syms []protocol.DocumentSymbol, path string)
	checkContainment = func(syms []protocol.DocumentSymbol, path string) {
		for _, s := range syms {
			fullPath := path + "/" + s.Name
			r := s.Range
			sr := s.SelectionRange

			if sr.Start.Line < r.Start.Line || sr.End.Line > r.End.Line {
				t.Errorf("%s: selectionRange lines [%d-%d] not within range lines [%d-%d]",
					fullPath, sr.Start.Line, sr.End.Line, r.Start.Line, r.End.Line)
			}
			if sr.Start.Line == r.Start.Line && sr.Start.Character < r.Start.Character {
				t.Errorf("%s: selectionRange start char %d before range start char %d",
					fullPath, sr.Start.Character, r.Start.Character)
			}
			if sr.End.Line == r.End.Line && sr.End.Character > r.End.Character {
				t.Errorf("%s: selectionRange end char %d after range end char %d",
					fullPath, sr.End.Character, r.End.Character)
			}
			checkContainment(s.Children, fullPath)
		}
	}
	checkContainment(symbols, "")
}

func TestDocumentSymbol_DescribeTestBlocks(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule MyAppTest do
  use ExUnit.Case

  describe "user creation" do
    setup do
      {:ok, user: build(:user)}
    end

    test "creates a valid user" do
      assert true
    end

    test "fails with invalid data" do
      assert true
    end
  end

  defp build_user(attrs) do
    Map.merge(%{name: "test"}, attrs)
  end

  describe "user deletion" do
    test "deletes user" do
      assert true
    end
  end
end
`
	docURI := "file:///test/my_test.exs"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)
	mod := symbols[0]

	// Should have 2 describe blocks + 1 defp as direct children of the module
	describes := []protocol.DocumentSymbol{}
	var privateFn *protocol.DocumentSymbol
	for i, c := range mod.Children {
		if c.Detail == "describe" {
			describes = append(describes, c)
		}
		if c.Detail == "defp" {
			privateFn = &mod.Children[i]
		}
	}
	if len(describes) != 2 {
		t.Fatalf("expected 2 describe blocks, got %d", len(describes))
	}
	if privateFn == nil {
		t.Fatal("expected defp build_user/1 as direct child of module")
		return
	}
	if privateFn.Name != "build_user/1" {
		t.Errorf("expected build_user/1, got %q", privateFn.Name)
	}

	// Verify ordering: first describe, then defp, then second describe
	childNames := collectNames(mod.Children)
	if len(childNames) != 3 {
		t.Fatalf("expected 3 direct children of module, got %d: %v", len(childNames), childNames)
	}
	if childNames[0] != "describe user creation" {
		t.Errorf("expected first child 'describe user creation', got %q", childNames[0])
	}
	if childNames[1] != "build_user/1" {
		t.Errorf("expected second child 'build_user/1', got %q", childNames[1])
	}
	if childNames[2] != "describe user deletion" {
		t.Errorf("expected third child 'describe user deletion', got %q", childNames[2])
	}

	// First describe should have setup + 2 tests as children
	desc1 := describes[0]
	if desc1.Name != "describe user creation" {
		t.Errorf("expected 'describe user creation', got %q", desc1.Name)
	}
	if len(desc1.Children) != 3 {
		t.Fatalf("expected 3 children in first describe, got %d: %v", len(desc1.Children), collectNames(desc1.Children))
	}

	// Verify setup is a child
	if desc1.Children[0].Detail != "setup" {
		t.Errorf("expected setup as first child, got %q", desc1.Children[0].Detail)
	}
	// Verify tests are children
	if desc1.Children[1].Detail != "test" {
		t.Errorf("expected test as second child, got detail=%q", desc1.Children[1].Detail)
	}

	// Second describe should have 1 test
	desc2 := describes[1]
	if len(desc2.Children) != 1 {
		t.Fatalf("expected 1 child in second describe, got %d", len(desc2.Children))
	}
}

// TestDocumentSymbol_NoLocalVarsOrCalls reproduces issue #69: local variable
// assignments and ordinary function calls inside a function body were surfacing
// as document symbols because the scan for a macro's `do` block crossed statement
// boundaries and latched onto a later `case ... do`.
func TestDocumentSymbol_NoLocalVarsOrCalls(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule Web.OpportunitiesLive do
  def handle_params(unsigned_params, _uri, socket) do
    changeset = build_changeset(search_form_data, unsigned_params, scopes, context)

    socket =
      case Ecto.Changeset.apply_action(changeset, :update) do
        {:ok, search_form_data} ->
          paginate_async(socket, unsigned_params, [per_page: @per_page], fn page, per_page ->
            params = build_es_query_params(search_form_data, page, per_page)

            case Rpc.call("rb.search", [live_action]) do
              {:ok, result} -> result
              {:error, reason} -> {0, []}
            end
          end)

        {:error, _changeset} ->
          socket
      end

    {:noreply, socket}
  end
end
`
	docURI := "file:///test/opportunities_live.ex"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)
	handleParams := findSymbol(symbols, "handle_params/3")
	if handleParams == nil {
		t.Fatal("expected handle_params/3 symbol")
	}

	// The function body must not produce any child symbols: neither the
	// `changeset = ...` assignment nor the `paginate_async(...)` call.
	if len(handleParams.Children) != 0 {
		t.Errorf("expected no children for handle_params/3, got %v", collectNames(handleParams.Children))
	}

	// Belt and suspenders: neither offending construct from the screenshot
	// (issue #69) should surface as a symbol anywhere in the tree.
	var walk func(syms []protocol.DocumentSymbol)
	walk = func(syms []protocol.DocumentSymbol) {
		for _, s := range syms {
			if strings.Contains(s.Name, "build_changeset") || strings.Contains(s.Name, "paginate_async") {
				t.Errorf("local var/call leaked into symbols: %q", s.Name)
			}
			walk(s.Children)
		}
	}
	walk(symbols)
}

// TestDocumentSymbol_SplitLineMacroHead verifies that an ExUnit macro whose
// keyword-argument head spans multiple lines (trailing comma continuation) is
// still captured as a symbol.
func TestDocumentSymbol_SplitLineMacroHead(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule MyAppTest do
  use ExUnit.Case

  test "creates a user",
       tags: [:integration] do
    assert true
  end
end
`
	docURI := "file:///test/my_split_test.exs"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)
	want := `test "creates a user", tags: [:integration]`
	if findSymbol(symbols, want) == nil {
		t.Errorf("expected split-line test macro %q to be captured; got %v", want, collectNames(symbols[0].Children))
	}
}

func TestDocumentSymbol_BrokenCode(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule MyApp.InProgress do
  def completed_func(x) do
    x + 1
  end

  def half_written_func(

  defp another_complete(y) do
    y * 2
  end
`
	docURI := "file:///test/broken.ex"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)
	if len(symbols) != 1 {
		t.Fatalf("expected 1 top-level symbol even with broken code, got %d", len(symbols))
	}

	mod := symbols[0]
	names := collectNames(mod.Children)
	// Should still find all three functions despite the broken one
	if len(names) < 2 {
		t.Errorf("expected at least 2 children from broken file, got %d: %v", len(names), names)
	}
	if findSymbol(mod.Children, "completed_func/1") == nil {
		t.Error("completed_func/1 should still be found in broken code")
	}
	if findSymbol(mod.Children, "another_complete/1") == nil {
		t.Error("another_complete/1 should still be found in broken code")
	}
}

func TestDocumentSymbol_Protocol(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defprotocol Printable do
  @spec to_string(t) :: String.t()
  def to_string(data)
end
`
	docURI := "file:///test/protocol.ex"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)
	if len(symbols) != 1 {
		t.Fatalf("expected 1 symbol, got %d", len(symbols))
	}
	if symbols[0].Kind != protocol.SymbolKindInterface {
		t.Errorf("expected Interface kind for defprotocol, got %v", symbols[0].Kind)
	}
}

func TestDocumentSymbol_EmptyFile(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	server.docs.Set("file:///test/empty.ex", "")
	symbols := documentSymbols(t, server, "file:///test/empty.ex")
	if len(symbols) != 0 {
		t.Errorf("expected 0 symbols for empty file, got %d", len(symbols))
	}
}

func TestDocumentSymbol_UnopenedFile(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	symbols := documentSymbols(t, server, "file:///test/nonexistent.ex")
	if len(symbols) != 0 {
		t.Errorf("expected 0 symbols for unopened file, got %d", len(symbols))
	}
}

// === Workspace Symbol tests ===

func workspaceSymbols(t *testing.T, server *Server, query string) []protocol.SymbolInformation {
	t.Helper()
	result, err := server.Symbols(context.Background(), &protocol.WorkspaceSymbolParams{
		Query: query,
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestWorkspaceSymbol_SearchModules(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def list_users, do: []
end
`)
	indexFile(t, server.store, server.projectRoot, "lib/users.ex", `defmodule MyApp.Users do
  def get(id), do: nil
end
`)

	results := workspaceSymbols(t, server, "Accounts")
	found := false
	for _, r := range results {
		if r.Name == "MyApp.Accounts" {
			found = true
			if r.Kind != protocol.SymbolKindModule {
				t.Errorf("expected Module kind, got %v", r.Kind)
			}
			break
		}
	}
	if !found {
		t.Error("expected to find MyApp.Accounts in results")
	}

	// Should not find Users when searching for Accounts
	for _, r := range results {
		if strings.Contains(r.Name, "Users") && !strings.Contains(r.Name, "Accounts") {
			t.Errorf("unexpected result %q when searching for Accounts", r.Name)
		}
	}
}

func TestWorkspaceSymbol_SearchFunctions(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def list_users, do: []
  def create_user(attrs), do: attrs
end
`)

	results := workspaceSymbols(t, server, "list_users")
	found := false
	for _, r := range results {
		if strings.Contains(r.Name, "list_users") {
			found = true
			if r.Kind != protocol.SymbolKindFunction {
				t.Errorf("expected Function kind, got %v", r.Kind)
			}
			if r.ContainerName != "MyApp.Accounts" {
				t.Errorf("expected container MyApp.Accounts, got %q", r.ContainerName)
			}
			break
		}
	}
	if !found {
		t.Error("expected to find list_users in results")
	}
}

func TestWorkspaceSymbol_EmptyQuery(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/foo.ex", `defmodule MyApp.Foo do
  def bar, do: :ok
end
`)

	results := workspaceSymbols(t, server, "")
	if len(results) != 0 {
		t.Errorf("expected 0 results for empty query, got %d", len(results))
	}
}

func TestWorkspaceSymbol_ExcludesStdlib(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	// Simulate stdlib by setting stdlibRoot and indexing a file under it
	stdlibDir := filepath.Join(server.projectRoot, "stdlib")
	server.SetStdlibRoot(stdlibDir)

	indexFile(t, server.store, server.projectRoot, "stdlib/elixir/lib/enum.ex", `defmodule Enum do
  def map(list, fun), do: list
end
`)
	indexFile(t, server.store, server.projectRoot, "lib/my_enum.ex", `defmodule MyEnum do
  def my_map(list), do: list
end
`)

	results := workspaceSymbols(t, server, "Enum")
	for _, r := range results {
		if r.Name == "Enum" {
			t.Error("stdlib module Enum should be excluded from workspace symbols")
		}
	}

	// But MyEnum should be found
	found := false
	for _, r := range results {
		if r.Name == "MyEnum" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected to find MyEnum in results")
	}
}

func TestWorkspaceSymbol_LocationIsCorrect(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def list_users, do: []
end
`)

	results := workspaceSymbols(t, server, "list_users")
	for _, r := range results {
		if strings.Contains(r.Name, "list_users") {
			expectedPath := filepath.Join(server.projectRoot, "lib", "accounts.ex")
			gotPath := uri.URI(r.Location.URI).Filename()
			if gotPath != expectedPath {
				t.Errorf("expected path %q, got %q", expectedPath, gotPath)
			}
			// list_users is on line 2 (1-indexed) = line 1 (0-indexed)
			if r.Location.Range.Start.Line != 1 {
				t.Errorf("expected line 1, got %d", r.Location.Range.Start.Line)
			}
			return
		}
	}
	t.Error("list_users not found in results")
}

func TestWorkspaceSymbol_KindMapping(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/kinds.ex", `defmodule MyApp.Kinds do
  @type my_type :: atom()
  defstruct [:field]
  def my_func, do: :ok
  defmacro my_macro, do: :ok
end
`)
	indexFile(t, server.store, server.projectRoot, "lib/my_protocol.ex", `defprotocol MyApp.MyProtocol do
  def to_string(data)
end
`)

	tests := []struct {
		query    string
		expected protocol.SymbolKind
	}{
		{"MyApp.Kinds", protocol.SymbolKindModule},
		{"my_type", protocol.SymbolKindTypeParameter},
		{"__struct__", protocol.SymbolKindStruct},
		{"my_func", protocol.SymbolKindFunction},
		{"my_macro", protocol.SymbolKindFunction},
		{"MyApp.MyProtocol", protocol.SymbolKindInterface},
	}

	for _, tt := range tests {
		results := workspaceSymbols(t, server, tt.query)
		found := false
		for _, r := range results {
			if strings.Contains(r.Name, tt.query) {
				found = true
				if r.Kind != tt.expected {
					t.Errorf("query %q: expected kind %v, got %v", tt.query, tt.expected, r.Kind)
				}
				break
			}
		}
		if !found {
			names := []string{}
			for _, r := range results {
				names = append(names, r.Name)
			}
			t.Errorf("query %q: not found in results: %v", tt.query, names)
		}
	}
}

func TestDocumentSymbol_NameWithArity(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule MyApp do
  def zero_arity, do: :ok
  def one_arity(a), do: a
  def two_arity(a, b), do: {a, b}
  def default_args(a, b \\ nil), do: {a, b}
end
`
	docURI := "file:///test/arity.ex"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)
	mod := symbols[0]

	expected := map[string]bool{
		"zero_arity/0":   true,
		"one_arity/1":    true,
		"two_arity/2":    true,
		"default_args/2": true,
	}

	for _, c := range mod.Children {
		if !expected[c.Name] {
			t.Errorf("unexpected symbol %q", c.Name)
		}
		delete(expected, c.Name)
	}
	for name := range expected {
		t.Errorf("missing expected symbol %q", name)
	}
}

func TestDocumentSymbol_ForReduceDoesNotAddDepth(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule MyApp.Chat do
  defp handle_event(socket, message) do
    for {_key, %State{} = state} <- socket.assigns,
        state.topic == message.topic,
        reduce: socket do
      socket ->
        process(socket, state, message)
    end
  end

  defp other_func(x) do
    x + 1
  end
end
`
	docURI := "file:///test/chat.ex"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)

	if len(symbols) != 1 {
		t.Fatalf("expected 1 top-level symbol, got %d", len(symbols))
	}

	mod := symbols[0]
	childNames := collectNames(mod.Children)

	// Both functions should be direct children of the module, not nested.
	// The "reduce: socket do" line must NOT be treated as a macro call.
	expectedChildren := []string{"handle_event/2", "other_func/1"}
	if len(childNames) != len(expectedChildren) {
		t.Fatalf("expected %d children of module, got %d: %v", len(expectedChildren), len(childNames), childNames)
	}
	for i, name := range expectedChildren {
		if childNames[i] != name {
			t.Errorf("child %d: expected %q, got %q", i, name, childNames[i])
		}
	}

	// Verify "reduce" is not present as a symbol anywhere
	if found := findSymbol(symbols, "reduce socket"); found != nil {
		t.Error("reduce should not appear as a document symbol")
	}
}

func TestDocumentSymbol_MisindentedInnerEndDoesNotCloseFunction(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule MyApp do
  def outer do
    if true do
      :ok
  end
      :still_in_outer
      end

  def after_func, do: :ok
end
`
	docURI := "file:///test/misindented_end.ex"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)
	if len(symbols) != 1 {
		t.Fatalf("expected 1 top-level symbol, got %d", len(symbols))
	}

	mod := symbols[0]
	childNames := collectNames(mod.Children)
	expectedChildren := []string{"outer/0", "after_func/0"}
	if len(childNames) != len(expectedChildren) {
		t.Fatalf("expected %d children of module, got %d: %v", len(expectedChildren), len(childNames), childNames)
	}
	for i, name := range expectedChildren {
		if childNames[i] != name {
			t.Errorf("child %d: expected %q, got %q", i, name, childNames[i])
		}
	}

	outer := findSymbol(mod.Children, "outer/0")
	if outer == nil {
		t.Fatal("outer/0 not found")
		return
	}
	if outer.Range.End.Line != 6 {
		t.Errorf("outer end line: expected 6, got %d", outer.Range.End.Line)
	}
}

func TestDocumentSymbol_SplitLineDoTracksFunctionBody(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule MyApp do
  def split(
        x
      )
      do
    x + 1
  end
end
`
	docURI := "file:///test/split_line_do.ex"
	server.docs.Set(docURI, content)

	symbols := documentSymbols(t, server, docURI)
	if len(symbols) != 1 {
		t.Fatalf("expected 1 top-level symbol, got %d", len(symbols))
	}

	mod := symbols[0]
	split := findSymbol(mod.Children, "split/1")
	if split == nil {
		t.Fatal("split/1 not found")
		return
	}
	if split.Range.Start.Line != 1 {
		t.Errorf("split start line: expected 1, got %d", split.Range.Start.Line)
	}
	if split.Range.End.Line != 6 {
		t.Errorf("split end line: expected 6, got %d", split.Range.End.Line)
	}
}

func TestDocumentSymbol_FunctionHeadDoesNotOwnFollowingBlock(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	const content = `defmodule MyApp.Worker do
  def run(value \\ :default)
  if true do
    def run(value),
      do: {:ok, value}
  end
end
`
	const docURI = "file:///test/bodyless_head.ex"
	server.docs.Set(docURI, content)
	symbols := documentSymbols(t, server, docURI)
	if len(symbols) != 1 || len(symbols[0].Children) != 2 {
		t.Fatalf("want two function symbols directly inside the module, got %+v", symbols)
	}
	head, clause := symbols[0].Children[0], symbols[0].Children[1]
	if head.Range.Start.Line != 1 || head.Range.End.Line != 1 || clause.Range.Start.Line != 3 || clause.Range.End.Line != 4 {
		t.Errorf("want a bodyless head on line 2 and a clause from lines 4–5, got %+v and %+v", head.Range, clause.Range)
	}
}

// Verify capabilities are advertised
func TestServer_Capabilities_DocumentSymbolAndWorkspaceSymbol(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	result, err := server.Initialize(context.Background(), &protocol.InitializeParams{
		RootURI: protocol.DocumentURI(fmt.Sprintf("file://%s", server.projectRoot)),
	})
	if err != nil {
		t.Fatal(err)
	}

	caps := result.Capabilities
	if caps.DocumentSymbolProvider != true {
		t.Error("DocumentSymbolProvider should be true")
	}
	if caps.WorkspaceSymbolProvider != true {
		t.Error("WorkspaceSymbolProvider should be true")
	}
	if caps.DocumentHighlightProvider != true {
		t.Error("DocumentHighlightProvider should be true")
	}
	if caps.TypeDefinitionProvider != true {
		t.Error("TypeDefinitionProvider should be true")
	}
	if caps.SignatureHelpProvider == nil {
		t.Error("SignatureHelpProvider should not be nil")
	}
}

// === DocumentHighlight ===

func TestDocumentHighlight_Variable(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp do
  def process(data) do
    result = transform(data)
    result
  end
end`)

	result, err := server.DocumentHighlight(context.Background(), &protocol.DocumentHighlightParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: 2, Character: 4}, // cursor on "result"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 2 {
		t.Fatalf("expected 2 highlights for 'result', got %d", len(result))
	}
}

func TestDocumentHighlight_Function(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp do
  def process(data) do
    process(data)
    # process comment
    "process string"
  end
end`)

	result, err := server.DocumentHighlight(context.Background(), &protocol.DocumentHighlightParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: 2, Character: 4}, // cursor on process() call
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Should find def process and process() call, NOT comment or string
	if len(result) != 2 {
		t.Fatalf("expected 2 highlights for 'process', got %d", len(result))
	}
}

// === TypeDefinition ===

func TestTypeDefinition(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  @type status :: :active | :inactive
  @opaque token :: String.t()

  def create(attrs) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, "  MyApp.Accounts.status")

	result, err := server.TypeDefinition(context.Background(), &protocol.TypeDefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: 0, Character: 18}, // cursor on "status"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result) == 0 {
		t.Fatal("expected type definition result for 'status'")
	}
}

func TestTypeDefinition_SkipsNonTypes(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def create(attrs) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, "  MyApp.Accounts.create")

	result, err := server.TypeDefinition(context.Background(), &protocol.TypeDefinitionParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: 0, Character: 18}, // cursor on "create"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 0 {
		t.Errorf("expected no type definition for regular function 'create', got %d", len(result))
	}
}

// === SignatureHelp ===

func TestSignatureHelp_QualifiedCall(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  @doc "Creates an account"
  @spec create(map(), keyword()) :: {:ok, term()}
  def create(attrs, opts) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.Test do
  alias MyApp.Accounts
  def run do
    Accounts.create(attrs, )
  end
end`)

	// cursor on the space after the comma in "Accounts.create(attrs, )"
	result, err := server.SignatureHelp(context.Background(), &protocol.SignatureHelpParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: 3, Character: 27},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("expected signature help result")
		return
	}
	if len(result.Signatures) != 1 {
		t.Fatalf("expected 1 signature, got %d", len(result.Signatures))
	}
	sig := result.Signatures[0]
	if sig.Label != "create(attrs, opts)" {
		t.Errorf("unexpected label: %s", sig.Label)
	}
	if len(sig.Parameters) != 2 {
		t.Errorf("expected 2 parameters, got %d", len(sig.Parameters))
	}
	if result.ActiveParameter != 1 {
		t.Errorf("expected active parameter 1, got %d", result.ActiveParameter)
	}
}

func TestSignatureHelp_LocalFunction(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.Test do
  def process(data, opts) do
    :ok
  end

  def run do
    process(x, )
  end
end`)

	// cursor after comma in process(x, )
	result, err := server.SignatureHelp(context.Background(), &protocol.SignatureHelpParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: 6, Character: 15},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("expected signature help for local function")
		return
	}
	if result.Signatures[0].Label != "process(data, opts)" {
		t.Errorf("unexpected label: %s", result.Signatures[0].Label)
	}
}

func TestSignatureHelp_Nested(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/string_helper.ex", `defmodule MyApp.StringHelper do
  def upcase(text) do
    String.upcase(text)
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.Test do
  alias MyApp.StringHelper
  def run do
    Enum.map(list, fn x -> StringHelper.upcase() end)
  end
end`)

	// cursor between the parens of StringHelper.upcase()
	// col 47 is the ) — cursor just before it, inside the empty args
	result, err := server.SignatureHelp(context.Background(), &protocol.SignatureHelpParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: 3, Character: 47},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("expected signature help for nested call")
		return
	}
	if result.Signatures[0].Label != "upcase(text)" {
		t.Errorf("expected upcase(text), got: %s", result.Signatures[0].Label)
	}
	if result.ActiveParameter != 0 {
		t.Errorf("expected active parameter 0, got %d", result.ActiveParameter)
	}
}

func TestSignatureHelp_BareNameIgnoresCrossModulePrivateFunctions(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/shared_lib/worker.ex", `defmodule SharedLib.Worker do
  def visible(value), do: value
  defp concealed(value), do: value
end
`)
	indexFile(t, server.store, server.projectRoot, "lib/kernel.ex", `defmodule Kernel do
  defp kernel_secret(value), do: value
end
`)

	signatureFor := func(source, function string) *protocol.SignatureHelp {
		t.Helper()
		docURI := "file:///" + function + "_caller.ex"
		server.docs.Set(docURI, source)
		lines := strings.Split(source, "\n")
		line := -1
		col := -1
		for i, text := range lines {
			if start := strings.Index(text, function+"("); start >= 0 {
				line = i
				col = start + len(function) + 1
				break
			}
		}
		if line < 0 {
			t.Fatalf("fixture has no call to %s", function)
		}
		result, err := server.SignatureHelp(context.Background(), &protocol.SignatureHelpParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(docURI)},
				Position:     protocol.Position{Line: uint32(line), Character: uint32(col)},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	if got := signatureFor(`defmodule MyApp.PublicCaller do
  import SharedLib.Worker
  def run, do: visible(value)
end
`, "visible"); got == nil {
		t.Fatal("public imported function should provide signature help")
	}

	if got := signatureFor(`defmodule MyApp.PrivateCaller do
  import SharedLib.Worker
  def run, do: concealed(value)
end
`, "concealed"); got != nil {
		t.Fatalf("private imported function leaked into signature help: %#v", got)
	}

	if got := signatureFor(`defmodule MyApp.KernelCaller do
  def run, do: kernel_secret(value)
end
`, "kernel_secret"); got != nil {
		t.Fatalf("private Kernel function leaked into signature help: %#v", got)
	}
}

// === OutgoingCalls ===

func TestOutgoingCalls(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	const accountsSource = `defmodule MyApp.Accounts do
  def create(attrs) do
    MyApp.Repo.insert(attrs)
    MyApp.Mailer.send(attrs)
  end

  def list do
    MyApp.Repo.all()
  end
end
`
	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", accountsSource)

	// Simulate an index created before parser-level ref deduplication. Outgoing
	// call hierarchy should not return the same line range twice.
	accountsPath := filepath.Join(server.projectRoot, "lib/accounts.ex")
	defs, refs, err := parser.ParseText(accountsPath, accountsSource)
	if err != nil {
		t.Fatal(err)
	}
	duplicated := false
	for _, ref := range refs {
		if ref.Module == "MyApp.Repo" && ref.Function == "insert" {
			refs = append(refs, ref)
			duplicated = true
			break
		}
	}
	if !duplicated {
		t.Fatal("test setup did not find the Repo.insert reference to duplicate")
	}
	if err := server.store.IndexFileWithRefs(accountsPath, defs, refs); err != nil {
		t.Fatal(err)
	}

	indexFile(t, server.store, server.projectRoot, "lib/repo.ex", `defmodule MyApp.Repo do
  def insert(attrs) do
    :ok
  end
  def all do
    :ok
  end
end
`)

	indexFile(t, server.store, server.projectRoot, "lib/mailer.ex", `defmodule MyApp.Mailer do
  def send(attrs) do
    :ok
  end
end
`)

	// Open the accounts file in the doc store so PrepareCallHierarchy can read it
	accountsContent, _ := os.ReadFile(accountsPath)
	accountsURI := string(uri.File(accountsPath))
	server.docs.Set(accountsURI, string(accountsContent))

	// Prepare call hierarchy for create/1
	items, err := server.PrepareCallHierarchy(context.Background(), &protocol.CallHierarchyPrepareParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{
				URI: protocol.DocumentURI(accountsURI),
			},
			Position: protocol.Position{Line: 1, Character: 6}, // on "create"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) == 0 {
		t.Fatal("expected PrepareCallHierarchy to return an item")
	}

	calls, err := server.OutgoingCalls(context.Background(), &protocol.CallHierarchyOutgoingCallsParams{
		Item: items[0],
	})
	if err != nil {
		t.Fatal(err)
	}

	// create() calls Repo.insert and Mailer.send
	if len(calls) < 2 {
		t.Fatalf("expected at least 2 outgoing calls from create, got %d", len(calls))
	}

	names := make(map[string]bool)
	for _, c := range calls {
		names[c.To.Name] = true
		if c.To.Name == "MyApp.Repo.insert" && len(c.FromRanges) != 1 {
			t.Errorf("Repo.insert FromRanges = %d, want 1 unique line", len(c.FromRanges))
		}
	}
	if !names["MyApp.Repo.insert"] {
		t.Error("expected outgoing call to MyApp.Repo.insert")
	}
	if !names["MyApp.Mailer.send"] {
		t.Error("expected outgoing call to MyApp.Mailer.send")
	}
}

// === FoldingRanges ===

func TestFoldingRanges(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.Accounts do
  def create(attrs) do
    :ok
  end

  def list do
    :ok
  end
end`)

	result, err := server.FoldingRanges(context.Background(), &protocol.FoldingRangeParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Should have 3 fold ranges: defmodule (0-8), create (1-3), list (5-7)
	if len(result) != 3 {
		t.Fatalf("expected 3 folding ranges, got %d: %+v", len(result), result)
	}

	// Verify the module-level fold
	foundModule := false
	for _, r := range result {
		if r.StartLine == 0 && r.EndLine == 8 {
			foundModule = true
		}
	}
	if !foundModule {
		t.Error("expected folding range for defmodule (lines 0-8)")
	}
}

func runFoldingRanges(t *testing.T, source string) []protocol.FoldingRange {
	t.Helper()
	server, cleanup := setupTestServer(t)
	defer cleanup()
	uri := "file:///test.ex"
	server.docs.Set(uri, source)
	result, err := server.FoldingRanges(context.Background(), &protocol.FoldingRangeParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func hasRange(ranges []protocol.FoldingRange, start, end uint32) bool {
	for _, r := range ranges {
		if r.StartLine == start && r.EndLine == end {
			return true
		}
	}
	return false
}

func TestFoldingRanges_Documentation(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		want   protocol.FoldingRangeKind
	}{
		{"@doc ", protocol.CommentFoldingRange},
		{"@moduledoc ~S", protocol.CommentFoldingRange},
		{"@typedoc ", protocol.CommentFoldingRange},
		{"@doc ~s", protocol.CommentFoldingRange},
		{"@moduledoc ", protocol.CommentFoldingRange},
		{"@example ", ""},
		{"value = ", ""},
	} {
		ranges := runFoldingRanges(t, tc.prefix+`"""
Some text.
"""`)
		if len(ranges) != 1 || !hasRange(ranges, 0, 2) || ranges[0].Kind != tc.want {
			t.Errorf("%q: want fold 0-2 with kind %q, got %+v", tc.prefix, tc.want, ranges)
		}
	}
}

func TestFoldingRanges_Map(t *testing.T) {
	result := runFoldingRanges(t, `foo = %{
  a: 1,
  b: 2
}`)
	if !hasRange(result, 0, 3) {
		t.Errorf("expected map fold (0-3), got %+v", result)
	}
}

func TestFoldingRanges_NestedMaps(t *testing.T) {
	result := runFoldingRanges(t, `%{
  outer: %{
    inner: 1
  }
}`)
	if !hasRange(result, 0, 4) {
		t.Errorf("expected outer map fold (0-4), got %+v", result)
	}
	if !hasRange(result, 1, 3) {
		t.Errorf("expected inner map fold (1-3), got %+v", result)
	}
}

func TestFoldingRanges_List(t *testing.T) {
	result := runFoldingRanges(t, `[
  1,
  2
]`)
	if !hasRange(result, 0, 3) {
		t.Errorf("expected list fold (0-3), got %+v", result)
	}
}

func TestFoldingRanges_Tuple(t *testing.T) {
	result := runFoldingRanges(t, `{:ok,
 :result
}`)
	if !hasRange(result, 0, 2) {
		t.Errorf("expected tuple fold (0-2), got %+v", result)
	}
}

func TestFoldingRanges_FunctionCall(t *testing.T) {
	result := runFoldingRanges(t, `foo(
  arg1,
  arg2
)`)
	if !hasRange(result, 0, 3) {
		t.Errorf("expected function-call fold (0-3), got %+v", result)
	}
}

func TestFoldingRanges_Binary(t *testing.T) {
	result := runFoldingRanges(t, `<<
  1, 2,
  3
>>`)
	if !hasRange(result, 0, 3) {
		t.Errorf("expected binary fold (0-3), got %+v", result)
	}
}

func TestFoldingRanges_SingleLineMapDoesNotFold(t *testing.T) {
	result := runFoldingRanges(t, `foo = %{a: 1, b: 2}`)
	if len(result) != 0 {
		t.Errorf("expected no folds for single-line map, got %+v", result)
	}
}

func TestFoldingRanges_BracketsInsideStringsAreIgnored(t *testing.T) {
	result := runFoldingRanges(t, `foo = "open { brace"
bar = "close } brace"`)
	if len(result) != 0 {
		t.Errorf("expected no folds when brackets are inside strings, got %+v", result)
	}
}

func TestFoldingRanges_BracketsInsideCommentsAreIgnored(t *testing.T) {
	result := runFoldingRanges(t, `foo = 1 # open {
bar = 2 # close }`)
	if len(result) != 0 {
		t.Errorf("expected no folds when brackets are inside comments, got %+v", result)
	}
}

func TestFoldingRanges_BracketsSpanningHeredoc(t *testing.T) {
	result := runFoldingRanges(t, `foo = %{
  doc: """
    a } looking like a closer
    """,
  other: 1
}`)
	if !hasRange(result, 0, 5) {
		t.Errorf("expected map fold (0-5) across heredoc, got %+v", result)
	}
	if !hasRange(result, 1, 3) {
		t.Errorf("expected heredoc fold (1-3), got %+v", result)
	}
}

func TestFoldingRanges_StrayCloserDoesNotPopDoFrame(t *testing.T) {
	result := runFoldingRanges(t, `def foo do
  }
  :ok
end`)
	if !hasRange(result, 0, 3) {
		t.Errorf("expected def fold (0-3) preserved despite stray }, got %+v", result)
	}
}

func TestFoldingRanges_DoBlockWithMapBody(t *testing.T) {
	result := runFoldingRanges(t, `defmodule M do
  def list do
    %{
      a: 1
    }
  end
end`)
	if !hasRange(result, 0, 6) {
		t.Errorf("expected defmodule fold (0-6), got %+v", result)
	}
	if !hasRange(result, 1, 5) {
		t.Errorf("expected def fold (1-5), got %+v", result)
	}
	if !hasRange(result, 2, 4) {
		t.Errorf("expected map fold (2-4), got %+v", result)
	}
}

// === CodeAction ===

func TestCodeAction_AddAlias(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def create(attrs) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.Test do
  def run do
    Accounts.create(attrs)
  end
end`)

	actions, err := server.CodeAction(context.Background(), &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
		Range: protocol.Range{
			Start: protocol.Position{Line: 2, Character: 4}, // on "Accounts"
			End:   protocol.Position{Line: 2, Character: 12},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(actions) == 0 {
		t.Fatal("expected at least one code action for unaliased Accounts")
	}

	found := false
	for _, a := range actions {
		if a.Title == "Add alias MyApp.Accounts" {
			found = true
			break
		}
	}
	if !found {
		var titles []string
		for _, a := range actions {
			titles = append(titles, a.Title)
		}
		t.Errorf("expected 'Add alias MyApp.Accounts' action, got: %v", titles)
	}
}

func TestCodeAction_ManyAliasTargets(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	var src strings.Builder
	for i := range 110 {
		// Case variants sort before the valid targets and must not use up the limit.
		fmt.Fprintf(&src, "defmodule Alpha.Group%03d.API.Client do\nend\n", i)
		fmt.Fprintf(&src, "defmodule MyApp.Group%03d.Api.Client do\nend\n", i)
		if i < 32 {
			fmt.Fprintf(&src, "defmodule MyApp.Group%03d.Worker do\nend\n", i)
		}
	}
	indexFile(t, server.store, server.projectRoot, "lib/clients.ex", src.String())

	const uri = "file:///test.ex"
	for _, tc := range []struct {
		ref, alias string
		want       int
	}{
		{"Worker", "Worker", 32},
		{"Api.Client", "Api", 100},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			server.docs.Set(uri, "defmodule MyApp.Caller do\n  def run, do: "+tc.ref+".request()\nend")
			pos := protocol.Position{Line: 1, Character: 15}
			actions, err := server.CodeAction(context.Background(), &protocol.CodeActionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri},
				Range:        protocol.Range{Start: pos, End: pos},
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(actions) != tc.want {
				t.Fatalf("got %d alias actions, want %d", len(actions), tc.want)
			}
			for i, action := range actions {
				target := fmt.Sprintf("MyApp.Group%03d.%s", i, tc.alias)
				if action.Title != "Add alias "+target {
					t.Fatalf("action %d = %q, want alias for %s", i, action.Title, target)
				}
				edits := action.Edit.Changes[uri]
				if len(edits) != 1 || edits[0].NewText != "  alias "+target+"\n" {
					t.Fatalf("unexpected edits for %s: %+v", target, edits)
				}
			}
		})
	}
}

func TestCodeAction_NoActionWhenAliased(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def create(attrs) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.Test do
  alias MyApp.Accounts
  def run do
    Accounts.create(attrs)
  end
end`)

	actions, err := server.CodeAction(context.Background(), &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
		Range: protocol.Range{
			Start: protocol.Position{Line: 3, Character: 4},
			End:   protocol.Position{Line: 3, Character: 12},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(actions) != 0 {
		t.Errorf("expected no code actions when module is already aliased, got %d", len(actions))
	}
}

func TestCodeAction_DottedModuleRef(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/random_api/client.ex", `defmodule MyApp.RandomAPI.Client do
  def request(url) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.Test do
  def run do
    RandomAPI.Client.request("/api")
  end
end`)

	actions, err := server.CodeAction(context.Background(), &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
		Range: protocol.Range{
			Start: protocol.Position{Line: 2, Character: 4}, // on "RandomAPI"
			End:   protocol.Position{Line: 2, Character: 12},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(actions) == 0 {
		t.Fatal("expected code action for unaliased RandomAPI.Client")
	}

	found := false
	for _, a := range actions {
		if a.Title == "Add alias MyApp.RandomAPI" {
			found = true
			break
		}
	}
	if !found {
		var titles []string
		for _, a := range actions {
			titles = append(titles, a.Title)
		}
		t.Errorf("expected 'Add alias MyApp.RandomAPI' action, got: %v", titles)
	}
}

func TestDeclaration_ImplTrueFallback(t *testing.T) {
	// When the behaviour chain can't be statically resolved (e.g. dynamic
	// `use unquote(mod)`), Declaration should fall back to a global @callback
	// search when @impl true is present above the function definition.
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_behaviour.ex", `defmodule MyApp.MyBehaviour do
  @callback process(job :: term()) :: :ok | {:error, term()}
end
`)

	uri := "file:///test_worker.ex"
	server.docs.Set(uri, `defmodule MyApp.Worker do
  use MyApp.SomeWrapper

  @impl true
  def process(job) do
    :ok
  end
end`)

	// Cursor on "process" (line 4, 0-based — the def process line)
	actions, err := server.Declaration(context.Background(), &protocol.DeclarationParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: 4, Character: 6},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(actions) == 0 {
		t.Fatal("expected at least one declaration location via @impl true fallback, got none")
	}
	found := false
	for _, loc := range actions {
		if strings.Contains(string(loc.URI), "my_behaviour.ex") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a location in my_behaviour.ex, got: %v", actions)
	}
}

func TestDeclaration_ImplModule(t *testing.T) {
	// When @impl SomeModule is explicit, Declaration should use it directly
	// without needing to resolve the behaviour chain.
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_behaviour.ex", `defmodule MyApp.MyBehaviour do
  @callback process(job :: term()) :: :ok | {:error, term()}
end
`)

	uri := "file:///test_worker2.ex"
	server.docs.Set(uri, `defmodule MyApp.Worker2 do
  @impl MyApp.MyBehaviour
  def process(job) do
    :ok
  end
end`)

	actions, err := server.Declaration(context.Background(), &protocol.DeclarationParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
			Position:     protocol.Position{Line: 2, Character: 6},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(actions) == 0 {
		t.Fatal("expected a declaration location via @impl MyApp.MyBehaviour, got none")
	}
	if !strings.Contains(string(actions[0].URI), "my_behaviour.ex") {
		t.Errorf("expected location in my_behaviour.ex, got: %s", actions[0].URI)
	}
}

func TestCodeAction_SplitCallKeepsFunctionLine(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	indexFile(t, server.store, server.projectRoot, "lib/worker.ex", "defmodule MyApp.Worker do\n  def run(), do: :ok\nend\n")
	const doc = "file:///test.ex"
	server.docs.Set(doc, "MyApp.Worker.\n  run()")
	actions, err := server.CodeAction(context.Background(), &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: doc},
		Range:        protocol.Range{Start: protocol.Position{Line: 1, Character: 3}},
	})
	if err != nil || len(actions) != 0 {
		t.Fatalf("unexpected alias action on a line without the receiver: %v, %v", actions, err)
	}
}

func TestCodeAction_CancelWhileWaitingForAliasLookup(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	const uri = "file:///test.ex"
	server.docs.Set(uri, "defmodule MyApp.Caller do\n  def run, do: Api.Client.request()\nend")
	pos := protocol.Position{Line: 1, Character: 15}
	params := &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
		Range:        protocol.Range{Start: pos, End: pos},
	}

	// Occupy both connections. The dotted reference checks for an exact
	// module before looking up suffixes. Neither query should outlive ctx.
	first, err := server.store.BeginBatch()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Rollback() }()
	second, err := server.store.BeginBatch()
	if err != nil {
		t.Fatal(err)
	}
	// Release a connection even if a regression blocks the request forever.
	released := make(chan struct{})
	watchdog := time.AfterFunc(2*time.Second, func() {
		_ = second.Rollback()
		close(released)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	actions, err := server.CodeAction(ctx, params)
	if !watchdog.Stop() {
		<-released
		t.Fatal("canceled code action waited for a database connection")
	}
	_ = second.Rollback()
	if !errors.Is(err, context.DeadlineExceeded) || len(actions) != 0 {
		t.Fatalf("got %d actions, %v, want no actions and deadline exceeded", len(actions), err)
	}
}

func TestCodeAction_FullyQualifiedModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/random_api/client.ex", `defmodule MyApp.RandomAPI.Client do
  def new(opts) do
    :ok
  end
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyApp.Test do
  def run do
    MyApp.RandomAPI.Client.new(opts)
  end
end`)

	// Cursor on "Client" within the fully qualified module name
	actions, err := server.CodeAction(context.Background(), &protocol.CodeActionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(uri)},
		Range: protocol.Range{
			Start: protocol.Position{Line: 2, Character: 19}, // on "Client"
			End:   protocol.Position{Line: 2, Character: 25},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(actions) == 0 {
		t.Fatal("expected code action for fully qualified MyApp.RandomAPI.Client")
	}

	// Check the action title
	if actions[0].Title != "Add alias MyApp.RandomAPI.Client" {
		t.Errorf("unexpected title: %s", actions[0].Title)
	}

	// Check that the edit includes both the alias insertion and the module replacement
	edits := actions[0].Edit.Changes[protocol.DocumentURI(uri)]
	if len(edits) != 2 {
		t.Fatalf("expected 2 edits (alias + replacement), got %d", len(edits))
	}

	// One edit should insert the alias, the other should replace the module ref
	hasAlias := false
	hasReplacement := false
	for _, e := range edits {
		if strings.Contains(e.NewText, "alias MyApp.RandomAPI.Client") {
			hasAlias = true
		}
		if e.NewText == "Client" {
			hasReplacement = true
		}
	}
	if !hasAlias {
		t.Error("expected an edit inserting 'alias MyApp.RandomAPI.Client'")
	}
	if !hasReplacement {
		t.Error("expected an edit replacing the module ref with 'Client'")
	}
}

func TestDefinition_RequireWithAs(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	snapshotSrc := `defmodule MyApp.Snapshots.ContractSnapshotSchema do
  defmacro snapshot_fields do
    quote do
      field(:snapshot_data, :map)
    end
  end
end`

	contractSrc := `defmodule MyApp.Contract do
  require MyApp.Snapshots.ContractSnapshotSchema, as: ContractSnapshotSchema

  schema "contracts" do
    ContractSnapshotSchema.snapshot_fields()
  end
end`

	indexFile(t, server.store, server.projectRoot, "lib/snapshots/contract_snapshot_schema.ex", snapshotSrc)
	snapshotURI := "file://" + filepath.Join(server.projectRoot, "lib/snapshots/contract_snapshot_schema.ex")
	server.docs.Set(snapshotURI, snapshotSrc)

	contractURI := "file://" + filepath.Join(server.projectRoot, "lib/contract.ex")
	server.docs.Set(contractURI, contractSrc)

	// line 4 (0-indexed): `    ContractSnapshotSchema.snapshot_fields()` — col 4 is on ContractSnapshotSchema
	locs := definitionAt(t, server, contractURI, 4, 4)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for ContractSnapshotSchema resolved via require with as:")
	}

	found := false
	for _, loc := range locs {
		if strings.Contains(string(loc.URI), "contract_snapshot_schema.ex") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected definition location in contract_snapshot_schema.ex, got %v", locs)
	}
}

func TestDefinition_ErlangAtomModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  def run do
    :code.all_loaded()
  end
end`)

	// col=5 on ":code" — should take the Erlang path, not fall through
	// to Elixir resolution. If a BEAM process is available, we get a result
	// pointing to the .erl source; if not, we get nil. Either way, it must
	// not crash or produce an Elixir result.
	locs := definitionAt(t, server, uri, 2, 5)
	for _, loc := range locs {
		if !strings.HasSuffix(string(loc.URI), ".erl") {
			t.Errorf("expected .erl file or no result, got %s", loc.URI)
		}
	}

	// col=10 on "all_loaded" function
	locs = definitionAt(t, server, uri, 2, 10)
	for _, loc := range locs {
		if !strings.HasSuffix(string(loc.URI), ".erl") {
			t.Errorf("expected .erl file or no result, got %s", loc.URI)
		}
	}
}

func TestDefinition_ErlangAtomDoesNotAffectElixir(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def create(attrs), do: :ok
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  alias MyApp.Accounts
  Accounts.create(attrs)
end`)

	// Normal Elixir go-to-definition still works
	locs := definitionAt(t, server, uri, 2, 13)
	if len(locs) == 0 {
		t.Fatal("expected Elixir definition to still work")
	}
	if !strings.Contains(string(locs[0].URI), "accounts.ex") {
		t.Errorf("expected accounts.ex, got %s", locs[0].URI)
	}
}

func TestHover_ErlangAtomModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  def run do
    :lists.flatten(data)
  end
end`)

	// col=5 on ":lists" — should take the Erlang path. If a BEAM process
	// is available, we get Erlang docs; if not, nil. Must not crash.
	hover := hoverAt(t, server, uri, 2, 5)
	if hover != nil && hover.Contents.Kind != protocol.Markdown {
		t.Errorf("expected markdown or nil, got %v", hover.Contents.Kind)
	}

	// col=12 on "flatten"
	hover = hoverAt(t, server, uri, 2, 12)
	if hover != nil {
		if !strings.Contains(hover.Contents.Value, "flatten") {
			t.Errorf("expected hover about flatten, got %q", hover.Contents.Value)
		}
	}
}

func TestHover_ErlangAtomDoesNotAffectElixir(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  @doc "Creates a new account."
  def create(attrs), do: :ok
end
`)

	uri := "file:///test.ex"
	server.docs.Set(uri, `defmodule MyModule do
  alias MyApp.Accounts
  Accounts.create(attrs)
end`)

	// Normal Elixir hover still works
	hover := hoverAt(t, server, uri, 2, 13)
	if hover == nil {
		t.Fatal("expected Elixir hover to still work")
		return
	}
	if !strings.Contains(hover.Contents.Value, "Creates a new account") {
		t.Errorf("expected doc content, got %q", hover.Contents.Value)
	}
}

// An empty index goes through the same pipeline as `dexter init`: parse on
// every core, one bulk transaction, indexes rebuilt at the end. The server used
// to have its own slower implementation of this.
func TestServer_backgroundReindex_EmptyIndexUsesFullBuild(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	writeTestFile(t, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def create_user(attrs), do: SharedLib.Worker.perform(attrs)
end`)
	writeTestFile(t, server.projectRoot, "lib/worker.ex", `defmodule SharedLib.Worker do
  def perform(attrs), do: attrs
end`)

	if !server.store.IsEmpty() {
		t.Fatal("store should start empty")
	}

	server.backgroundReindex()
	server.index.backgroundWork.Wait()

	results, err := server.store.LookupFunction("MyApp.Accounts", "create_user")
	if err != nil || len(results) == 0 {
		t.Fatalf("create_user not indexed: %v", err)
	}
	if results, _ := server.store.LookupFunction("SharedLib.Worker", "perform"); len(results) == 0 {
		t.Error("perform not indexed")
	}

	// Only the full build records the index version. The incremental fallback
	// never has, so this is what distinguishes the two paths.
	if got := server.store.GetIndexVersion(); got != version.IndexVersion {
		t.Errorf("index version = %d, want %d — the full build path did not run", got, version.IndexVersion)
	}
}

// A full build must leave its own output alone. The walk that fills `seen` and
// the prune that consumes it are both inside the `!fullBuilt` branch, so this
// pins the outcome rather than the mechanism: whatever the branch does, a cold
// start ends with the index it just built.
func TestServer_backgroundReindex_FullBuildDoesNotPrune(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	writeTestFile(t, server.projectRoot, "lib/kept.ex", `defmodule Kept do
  def here, do: :ok
end`)

	server.backgroundReindex()
	server.index.backgroundWork.Wait()

	paths, err := server.store.ListFilePaths()
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("every file was pruned after the full build")
	}
	if results, _ := server.store.LookupFunction("Kept", "here"); len(results) == 0 {
		t.Error("Kept.here was pruned after the full build")
	}
}

// A second reindex on a populated index takes the incremental path, and must
// still prune. This is the other side of the branch above.
func TestServer_backgroundReindex_IncrementalStillPrunes(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	path := writeTestFile(t, server.projectRoot, "lib/gone.ex", `defmodule Gone do
  def bye, do: :poof
end`)

	server.backgroundReindex()
	server.index.backgroundWork.Wait()

	if results, _ := server.store.LookupFunction("Gone", "bye"); len(results) == 0 {
		t.Fatal("should be indexed by the full build first")
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	server.backgroundReindex()
	server.index.backgroundWork.Wait()

	if results, _ := server.store.LookupFunction("Gone", "bye"); len(results) != 0 {
		t.Error("deleted file was not pruned by the incremental path")
	}
}

func writeTestFile(t *testing.T, dir, relPath, content string) string {
	t.Helper()
	path := filepath.Join(dir, relPath)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

// A non-empty index is not an error, it is a race the caller has to hear about:
// a save or a watched-file event can write a row between backgroundReindex's
// check and this lock. fullBuild reports it as ran=false so the caller falls
// through to the incremental path instead of logging a failure.
func TestServer_fullBuildSkipsNonEmptyIndex(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/existing.ex", `defmodule Existing do
  def value, do: :ok
end`)

	_, ran, err := server.fullBuild()
	if err != nil {
		t.Fatalf("fullBuild on a non-empty index should not error: %v", err)
	}
	if ran {
		t.Fatal("fullBuild ran on a non-empty index")
	}
	if results, _ := server.store.LookupFunction("Existing", "value"); len(results) == 0 {
		t.Error("skipping the full build removed the existing index")
	}
}

// The prune deletes rows for files that are gone, and `seen` is one traversal's
// answer to what is on disk. A file created and saved after that traversal
// passed its directory is missing from `seen` and present on disk, so the prune
// re-checks the filesystem before deleting. Without that check the sweep
// deletes rows a concurrent save has just written — and, if the walkers ever
// disagree about the file set again, the entire index. The seen set here names
// neither file, standing in for a walk that missed both.
func TestServer_pruneMissingFiles_KeepsFilesOnDisk(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	onDisk := writeTestFile(t, server.projectRoot, "lib/concurrent.ex", `defmodule Concurrent do
  def saved, do: :ok
end`)
	indexFile(t, server.store, server.projectRoot, "lib/concurrent.ex", `defmodule Concurrent do
  def saved, do: :ok
end`)
	deleted := writeTestFile(t, server.projectRoot, "lib/removed.ex", `defmodule Removed do
  def gone, do: :ok
end`)
	indexFile(t, server.store, server.projectRoot, "lib/removed.ex", `defmodule Removed do
  def gone, do: :ok
end`)
	if err := os.Remove(deleted); err != nil {
		t.Fatal(err)
	}

	if err := server.pruneMissingFiles(map[string]struct{}{}); err != nil {
		t.Fatal(err)
	}

	if results, _ := server.store.LookupFunction("Concurrent", "saved"); len(results) == 0 {
		t.Errorf("pruned %s, which exists on disk", onDisk)
	}
	if results, _ := server.store.LookupFunction("Removed", "gone"); len(results) != 0 {
		t.Error("did not prune a file that is gone from disk")
	}
}

func TestServer_pruneMissingFiles_KeepsFilesOnStatError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root, an inaccessible directory is still searchable")
	}

	server, cleanup := setupTestServer(t)
	defer cleanup()

	path := filepath.Join(server.projectRoot, "private", "kept.ex")
	indexFile(t, server.store, server.projectRoot, "private/kept.ex", `defmodule Kept do
	def present, do: :ok
end`)
	privateDir := filepath.Dir(path)
	if err := os.Chmod(privateDir, 0o000); err != nil {
		t.Skipf("cannot make directory inaccessible: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(privateDir, 0o755) })

	if err := server.pruneMissingFiles(map[string]struct{}{}); err != nil {
		t.Fatal(err)
	}
	if results, _ := server.store.LookupFunction("Kept", "present"); len(results) == 0 {
		t.Error("pruned a file after Lstat failed for a reason other than non-existence")
	}
}

func TestServer_IndexUnavailableRejectsIncrementalWrite(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	path := writeTestFile(t, server.projectRoot, "lib/rejected.ex", `defmodule Rejected do
  def value, do: :ok
end`)
	server.index.writes.Lock()
	server.index.unavailable = true
	server.index.writes.Unlock()
	_ = server.indexOneFile(path)

	if results, _ := server.store.LookupFunction("Rejected", "value"); len(results) != 0 {
		t.Error("incremental write proceeded after index recreation failed")
	}
}

func TestServer_buildTextEdits_OpenReindexWaitsForFullBuild(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	path := writeTestFile(t, server.projectRoot, "lib/accounts.ex", `defmodule MyApp.Accounts do
  def old_name, do: :ok
end`)
	server.docs.Set(string(uri.File(path)), `defmodule MyApp.Accounts do
  def old_name, do: :ok
end`)

	server.index.writes.Lock()
	locked := true
	defer func() {
		if locked {
			server.index.writes.Unlock()
		}
	}()

	if _, err := server.buildTextEdits(context.Background(), []renameSite{{filePath: path, line: 2, fromIndex: true, bareOK: true}}, "MyApp.Accounts", "old_name", "new_name"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		server.index.backgroundWork.Wait()
		close(done)
	}()

	select {
	case <-done:
		t.Error("open-buffer rename wrote through the index while a full build held the write lock")
	case <-time.After(100 * time.Millisecond):
	}

	server.index.writes.Unlock()
	locked = false
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("open-buffer rename did not finish after the full build released the write lock")
	}

	if results, _ := server.store.LookupFunction("MyApp.Accounts", "new_name"); len(results) == 0 {
		t.Error("renamed open-buffer definition was not indexed")
	}
}

// TestDefinition_ImportedCallSkipsPrivateNamesake mirrors Ecto.Schema, which
// exports `defmacro field/3` and also keeps a private `defp field/4` helper.
// A call injected by `use` reaches only the public macro, so go-to-definition
// must not offer the private helper as a second target.
func TestDefinition_ImportedCallSkipsPrivateNamesake(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	schemaSrc := `defmodule SharedLib.Schema do
  defmacro __using__(_opts) do
    quote do
      import SharedLib.Schema, only: [field: 2, field: 3]
    end
  end

  defmacro field(name, type, opts \\ []) do
    quote do: {unquote(name), unquote(type), unquote(opts)}
  end

  defp field(mod, name, type, opts) do
    {mod, name, type, opts}
  end
end
`
	callerSrc := `defmodule MyApp.User do
  use SharedLib.Schema

  schema "users" do
    field :email, :string
  end
end
`
	indexFile(t, server.store, server.projectRoot, "lib/schema.ex", schemaSrc)
	indexFile(t, server.store, server.projectRoot, "lib/user.ex", callerSrc)
	callerPath := filepath.Join(server.projectRoot, "lib", "user.ex")
	callerURI := "file://" + callerPath
	server.docs.Set(callerURI, callerSrc)

	locs := definitionAt(t, server, callerURI, 4, 4)
	if len(locs) != 1 {
		t.Fatalf("expected exactly the public macro, got %d locations: %+v", len(locs), locs)
	}
	// line 7 (0-based) is `defmacro field(...)`; line 11 is `defp field(...)`
	if locs[0].Range.Start.Line != 7 {
		t.Errorf("expected the public defmacro on line 7, got line %d", locs[0].Range.Start.Line)
	}
}

// TestDefinition_QualifiedCallSkipsPrivateNamesake covers the same rule for an
// explicit remote call.
func TestDefinition_QualifiedCallSkipsPrivateNamesake(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	schemaSrc := `defmodule SharedLib.Schema do
  def build(name), do: name

  defp build(mod, name), do: {mod, name}
end
`
	callerSrc := `defmodule MyApp.User do
  def go do
    SharedLib.Schema.build(:email)
  end
end
`
	indexFile(t, server.store, server.projectRoot, "lib/schema.ex", schemaSrc)
	indexFile(t, server.store, server.projectRoot, "lib/user.ex", callerSrc)
	callerPath := filepath.Join(server.projectRoot, "lib", "user.ex")
	callerURI := "file://" + callerPath
	server.docs.Set(callerURI, callerSrc)

	locs := definitionAt(t, server, callerURI, 2, 21)
	if len(locs) != 1 {
		t.Fatalf("expected exactly the public def, got %d locations: %+v", len(locs), locs)
	}
	if locs[0].Range.Start.Line != 1 {
		t.Errorf("expected the public def on line 1, got line %d", locs[0].Range.Start.Line)
	}
}

// TestDefinition_SameModulePrivateStillResolves guards the fix: a bare call to
// a module's own private helper must still jump to it.
func TestDefinition_SameModulePrivateStillResolves(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule MyApp.Worker do
  def run do
    normalize(:a)
  end

  defp normalize(value), do: value
end
`
	indexFile(t, server.store, server.projectRoot, "lib/worker.ex", src)
	path := filepath.Join(server.projectRoot, "lib", "worker.ex")
	uri := "file://" + path
	server.docs.Set(uri, src)

	locs := definitionAt(t, server, uri, 2, 4)
	if len(locs) == 0 {
		t.Fatal("expected the private helper to resolve from inside its own module")
	}
	if locs[0].Range.Start.Line != 5 {
		t.Errorf("expected defp on line 5, got line %d", locs[0].Range.Start.Line)
	}
}

// TestDefinition_PrivateOnlyRemoteStillResolves guards the fallback: when a
// module has no public namesake, the private definition is still offered
// rather than nothing.
func TestDefinition_PrivateOnlyRemoteStillResolves(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	libSrc := `defmodule SharedLib.Secret do
  defp hidden(value), do: value
end
`
	callerSrc := `defmodule MyApp.User do
  def go, do: SharedLib.Secret.hidden(:a)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/secret.ex", libSrc)
	indexFile(t, server.store, server.projectRoot, "lib/user.ex", callerSrc)
	callerPath := filepath.Join(server.projectRoot, "lib", "user.ex")
	callerURI := "file://" + callerPath
	server.docs.Set(callerURI, callerSrc)

	locs := definitionAt(t, server, callerURI, 1, 33)
	if len(locs) == 0 {
		t.Error("expected the private definition as a last-resort target")
	}
}

// TestDefinition_InjectedPrivateHelperStillResolves guards the private filter:
// a `defp` inside a `__using__` quote block becomes a private function of the
// module that uses it, so a bare call must still find it.
func TestDefinition_InjectedPrivateHelperStillResolves(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	libSrc := `defmodule SharedLib.Helpers do
  defmacro __using__(_opts) do
    quote do
      defp normalize_value(value), do: value
    end
  end
end
`
	callerSrc := `defmodule MyApp.Worker do
  use SharedLib.Helpers

  def run do
    normalize_value(:a)
  end
end
`
	indexFile(t, server.store, server.projectRoot, "lib/helpers.ex", libSrc)
	indexFile(t, server.store, server.projectRoot, "lib/worker.ex", callerSrc)
	callerPath := filepath.Join(server.projectRoot, "lib", "worker.ex")
	callerURI := "file://" + callerPath
	server.docs.Set(callerURI, callerSrc)

	locs := definitionAt(t, server, callerURI, 4, 4)
	if len(locs) == 0 {
		t.Error("expected the injected private helper to still resolve")
	}
}

// TestDefinition_PrivateInSecondModuleOfFile guards the enclosing-module check:
// the filter must use the module enclosing the cursor, not the first module in
// the file.
func TestDefinition_PrivateInSecondModuleOfFile(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule MyApp.First do
  def normalize(value), do: value
end

defmodule MyApp.Second do
  def run do
    normalize(:a)
  end

  defp normalize(value), do: {:ok, value}
end
`
	indexFile(t, server.store, server.projectRoot, "lib/two.ex", src)
	path := filepath.Join(server.projectRoot, "lib", "two.ex")
	uri := "file://" + path
	server.docs.Set(uri, src)

	locs := definitionAt(t, server, uri, 6, 4)
	if len(locs) == 0 {
		t.Fatal("expected the private helper of the enclosing module to resolve")
	}
	if locs[0].Range.Start.Line != 9 {
		t.Errorf("expected MyApp.Second's defp on line 9, got line %d", locs[0].Range.Start.Line)
	}
}

// TestDefinition_BareCallPrefersFunctionOverType mirrors Ecto.Schema, which
// declares `@type schema` above `defmacro schema/2` and `defp schema/4`. A bare
// call names the function, so go-to-definition must not land on the type just
// because it appears first in the file.
func TestDefinition_BareCallPrefersFunctionOverType(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule MyApp.Schema do
  @type schema :: %{optional(atom) => any}

  defmacro schema(source, do: block) do
    schema(source, true, block)
  end

  defp schema(source, meta?, block), do: {source, meta?, block}
end
`
	path := filepath.Join(server.projectRoot, "lib", "schema.ex")
	indexFile(t, server.store, server.projectRoot, "lib/schema.ex", src)
	fileURI := "file://" + path
	server.docs.Set(fileURI, src)

	// line 4 is `    schema(source, true, block)` — col 4 is on the call
	locs := definitionAt(t, server, fileURI, 4, 4)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for the bare call schema/3")
	}
	if locs[0].Range.Start.Line == 1 {
		t.Error("jumped to `@type schema` instead of the function definition")
	}
	if locs[0].Range.Start.Line != 3 && locs[0].Range.Start.Line != 7 {
		t.Errorf("expected a function definition (line 3 or 7), got line %d", locs[0].Range.Start.Line)
	}
}

// TestDefinition_BareTypeInSpecPrefersType is the other half of the rule: in a
// typespec the same bare name refers to the type, even when a function of that
// name also exists.
func TestDefinition_BareTypeInSpecPrefersType(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule MyApp.Order do
  @type status :: :pending | :complete

  @spec status(status()) :: status()
  def status(value), do: value
end
`
	path := filepath.Join(server.projectRoot, "lib", "order.ex")
	indexFile(t, server.store, server.projectRoot, "lib/order.ex", src)
	fileURI := "file://" + path
	server.docs.Set(fileURI, src)

	// line 3 is the @spec; col 15 is on the `status()` argument type
	locs := definitionAt(t, server, fileURI, 3, 15)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for the bare type reference status()")
	}
	if locs[0].Range.Start.Line != 1 {
		t.Errorf("expected @type status on line 1, got line %d", locs[0].Range.Start.Line)
	}
}

func TestDefinition_BareCallAfterSpecPrefersFunction(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule MyApp.Order do
  @type status :: :pending | :complete
  def status(value), do: value

  @spec normalize(status()) :: status()
  status(:pending)
end
`
	path := filepath.Join(server.projectRoot, "lib", "order.ex")
	indexFile(t, server.store, server.projectRoot, "lib/order.ex", src)
	fileURI := "file://" + path
	server.docs.Set(fileURI, src)

	locs := definitionAt(t, server, fileURI, 5, 3)
	if len(locs) == 0 {
		t.Fatal("expected go-to-definition for the call after the spec")
	}
	if locs[0].Range.Start.Line != 2 {
		t.Errorf("expected function status on line 2, got line %d", locs[0].Range.Start.Line)
	}
}

// TestReferences_TypespecRefsSeparatedFromCalls covers a module that declares
// both `@type schema` and `defmacro schema/2`, as Ecto.Schema does. A
// `Mod.schema()` written in an `@spec` names the type, so it must not appear
// among the references to the macro — and the references to the type must be
// exactly those typespec sites.
func TestReferences_TypespecRefsSeparatedFromCalls(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	libSrc := `defmodule SharedLib.Schema do
  @type schema :: %{optional(atom) => any}

  defmacro schema(source, do: block), do: {source, block}
end
`
	callerSrc := `defmodule MyApp.Ecto do
  @spec put_meta(SharedLib.Schema.schema(), map()) :: SharedLib.Schema.schema()
  def put_meta(struct, opts), do: {struct, opts}

  def go do
    SharedLib.Schema.schema("users", do: nil)
  end
end
`
	indexFile(t, server.store, server.projectRoot, "lib/schema.ex", libSrc)
	indexFile(t, server.store, server.projectRoot, "lib/ecto.ex", callerSrc)
	libPath := filepath.Join(server.projectRoot, "lib", "schema.ex")
	callerPath := filepath.Join(server.projectRoot, "lib", "ecto.ex")
	libURI := "file://" + libPath
	server.docs.Set(libURI, libSrc)
	server.docs.Set("file://"+callerPath, callerSrc)

	callerLines := func(locs []protocol.Location) map[uint32]bool {
		lines := make(map[uint32]bool)
		for _, l := range locs {
			if strings.Contains(string(l.URI), "ecto.ex") {
				lines[l.Range.Start.Line] = true
			}
		}
		return lines
	}

	// Cursor on `schema` in `defmacro schema(...)` — the macro.
	macroRefs := callerLines(referencesAt(t, server, libURI, 3, 11))
	if macroRefs[1] {
		t.Error("the @spec type reference on line 1 must not be a reference to the macro")
	}
	if !macroRefs[5] {
		t.Errorf("expected the real call on line 5 among the macro references, got %v", macroRefs)
	}

	// Cursor on `schema` in `@type schema :: ...` — the type.
	typeRefs := callerLines(referencesAt(t, server, libURI, 1, 8))
	if !typeRefs[1] {
		t.Errorf("expected the @spec type reference on line 1, got %v", typeRefs)
	}
	if typeRefs[5] {
		t.Error("the call on line 5 must not be a reference to the type")
	}
}

func TestReferences_IncludeDeclarationKeepsTypeAndFunctionSeparate(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule SharedLib.Schema do
  @type schema :: map()
  @type wrapper :: schema()

  def schema(value), do: value
  def call(value), do: schema(value)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/schema.ex", src)
	path := filepath.Join(server.projectRoot, "lib", "schema.ex")
	fileURI := "file://" + path
	server.docs.Set(fileURI, src)

	references := func(line, col uint32) map[uint32]bool {
		t.Helper()
		locs, err := server.References(context.Background(), &protocol.ReferenceParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: protocol.DocumentURI(fileURI)},
				Position:     protocol.Position{Line: line, Character: col},
			},
			Context: protocol.ReferenceContext{IncludeDeclaration: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		lines := make(map[uint32]bool)
		for _, loc := range locs {
			lines[loc.Range.Start.Line] = true
		}
		return lines
	}

	typeRefs := references(1, 9)
	if !typeRefs[1] || !typeRefs[2] {
		t.Errorf("expected the type declaration and use, got %v", typeRefs)
	}
	if typeRefs[4] {
		t.Error("function declaration must not be included with type references")
	}

	functionRefs := references(4, 7)
	if !functionRefs[4] || !functionRefs[5] {
		t.Errorf("expected the function declaration and call, got %v", functionRefs)
	}
	if functionRefs[1] {
		t.Error("type declaration must not be included with function references")
	}
}

// TestReferences_TypeNameNotShadowedByVariableScan covers a type whose name is
// repeated in another typespec in the same file, as `Ecto.Schema` does with
// `@type schema` and `@type t :: schema | embedded_schema`. The tree-sitter
// variable scan claims those occurrences, which used to hide the real
// cross-file references to the type.
func TestReferences_TypeNameNotShadowedByVariableScan(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	libSrc := `defmodule SharedLib.Schema do
  @type schema :: %{optional(atom) => any}
  @type embedded :: %{optional(atom) => any}
  @type t :: schema | embedded

  defmacro schema(source, do: block), do: {source, block}
end
`
	callerSrc := `defmodule MyApp.Ecto do
  @spec put_meta(SharedLib.Schema.schema(), map()) :: SharedLib.Schema.schema()
  def put_meta(struct, opts), do: {struct, opts}

  def go, do: SharedLib.Schema.schema("users", do: nil)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/schema.ex", libSrc)
	indexFile(t, server.store, server.projectRoot, "lib/ecto.ex", callerSrc)
	libURI := "file://" + filepath.Join(server.projectRoot, "lib", "schema.ex")
	server.docs.Set(libURI, libSrc)
	server.docs.Set("file://"+filepath.Join(server.projectRoot, "lib", "ecto.ex"), callerSrc)

	// Cursor on `schema` in `@type schema :: ...`
	locs := referencesAt(t, server, libURI, 1, 8)
	foundSpec := false
	for _, l := range locs {
		if strings.Contains(string(l.URI), "ecto.ex") {
			if l.Range.Start.Line == 1 {
				foundSpec = true
			}
			if l.Range.Start.Line == 4 {
				t.Error("the call on line 4 must not be a reference to the type")
			}
		}
	}
	if !foundSpec {
		t.Errorf("expected the @spec type reference in ecto.ex, got %+v", locs)
	}
}

// TestReferences_TypeParameterStillUsesVariableScan guards the change above: a
// type parameter such as the `t` in `@type wrapper(t) :: t | nil` has no
// definition to look up, so the variable occurrences remain the right answer.
func TestReferences_TypeParameterStillUsesVariableScan(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule MyApp.Types do
  @type wrapper(t) :: t | nil
end
`
	indexFile(t, server.store, server.projectRoot, "lib/types.ex", src)
	uri := "file://" + filepath.Join(server.projectRoot, "lib", "types.ex")
	server.docs.Set(uri, src)

	// Cursor on the `t` parameter in `@type wrapper(t)`
	locs := referencesAt(t, server, uri, 1, 16)
	if len(locs) == 0 {
		t.Error("expected the type parameter occurrences from the variable scan")
	}
}

// TestReferences_SameModuleTypeAndCall covers the bare names the file scan
// finds inside a module: a type used in another typespec belongs to the type's
// references, and a real call belongs to the function's. (An `@spec` head is
// deliberately not a reference — FindBareFunctionCalls skips those lines.)
func TestReferences_SameModuleTypeAndCall(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule SharedLib.Schema do
  @type schema :: %{optional(atom) => any}
  @type embedded :: %{optional(atom) => any}
  @type t :: schema | embedded

  @spec schema(binary(), keyword()) :: schema()
  def schema(source, opts), do: {source, opts}

  def build(source), do: schema(source, [])
end
`
	indexFile(t, server.store, server.projectRoot, "lib/schema.ex", src)
	uri := "file://" + filepath.Join(server.projectRoot, "lib", "schema.ex")
	server.docs.Set(uri, src)

	lineSet := func(locs []protocol.Location) map[uint32]bool {
		out := make(map[uint32]bool)
		for _, l := range locs {
			out[l.Range.Start.Line] = true
		}
		return out
	}

	// Cursor on `schema` in `@type schema :: ...` — the type.
	typeRefs := lineSet(referencesAt(t, server, uri, 1, 8))
	if !typeRefs[3] {
		t.Errorf("expected `@type t :: schema | embedded` on line 3 among the type references, got %v", typeRefs)
	}

	if typeRefs[8] {
		t.Error("the call on line 8 must not be a reference to the type")
	}

	// Cursor on `schema` in `def schema(...)` — the function.
	funcRefs := lineSet(referencesAt(t, server, uri, 6, 6))
	if !funcRefs[8] {
		t.Errorf("expected the call on line 8 among the function references, got %v", funcRefs)
	}
	if funcRefs[3] {
		t.Error("`@type t :: schema | embedded` must not be a reference to the function")
	}
}

// TestDefinition_QualifiedTypeInSpec covers a qualified name written in a
// typespec: `@spec put_meta(SharedLib.Schema.schema(), ...)` names the type, so
// definition and hover must describe `@type schema`, not the macro of the same
// name. Outside the spec the same expression is the macro.
func TestDefinition_QualifiedTypeInSpec(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	libSrc := `defmodule SharedLib.Schema do
  @type schema :: %{optional(atom) => any}

  defmacro schema(source, do: block), do: {source, block}
end
`
	callerSrc := `defmodule MyApp.Ecto do
  @spec put_meta(SharedLib.Schema.schema(), map()) :: map()
  def put_meta(struct, opts), do: {struct, opts}

  def go, do: SharedLib.Schema.schema("users", do: nil)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/schema.ex", libSrc)
	indexFile(t, server.store, server.projectRoot, "lib/ecto.ex", callerSrc)
	callerURI := "file://" + filepath.Join(server.projectRoot, "lib", "ecto.ex")
	server.docs.Set(callerURI, callerSrc)
	server.docs.Set("file://"+filepath.Join(server.projectRoot, "lib", "schema.ex"), libSrc)

	// line 1, col 35 is on `schema` in `SharedLib.Schema.schema()` in the @spec
	specLocs := definitionAt(t, server, callerURI, 1, 35)
	if len(specLocs) == 0 {
		t.Fatal("expected go-to-definition for the type in the spec")
	}
	if specLocs[0].Range.Start.Line != 1 {
		t.Errorf("expected `@type schema` on line 1, got line %d", specLocs[0].Range.Start.Line)
	}

	// line 4, col 31 is on `schema` in the real call
	callLocs := definitionAt(t, server, callerURI, 4, 31)
	if len(callLocs) == 0 {
		t.Fatal("expected go-to-definition for the call")
	}
	if callLocs[0].Range.Start.Line != 3 {
		t.Errorf("expected the macro on line 3, got line %d", callLocs[0].Range.Start.Line)
	}

	specHover := hoverAt(t, server, callerURI, 1, 35)
	if specHover == nil || !strings.Contains(specHover.Contents.Value, "@type schema") {
		t.Errorf("expected the type declaration on hover in a spec, got %+v", specHover)
	}
}

// A module whose short name reaches call sites only through an alias injected
// by a __using__ block. The files holding those calls declare no alias, so the
// index has them under the bare short name.
const injectedAliasFixture = `defmodule MyApp.Repo do
  defmacro __using__(_) do
    quote do
      alias MyApp.Repo
    end
  end
end
`

func TestReferences_ModuleViaUseInjectedAlias(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/accounts.ex", `defmodule MyApp.Accounts do
  use MyApp.Repo

  def list_users do
    Repo.all(User)
  end
end
`)
	// Same short name, no `use` — a different module entirely.
	indexFile(t, server.store, server.projectRoot, "lib/my_app/unrelated.ex", `defmodule MyApp.Unrelated do
  def count do
    Repo.aggregate(:count)
  end
end
`)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	accountsPath := filepath.Join(server.projectRoot, "lib/my_app/accounts.ex")
	unrelatedPath := filepath.Join(server.projectRoot, "lib/my_app/unrelated.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	// Cursor on `MyApp.Repo` in the defmodule line.
	locs := referencesAt(t, server, repoURI, 0, 16)

	// A module lookup answers with the sites that name the module — here the
	// `use` line — not with every call made through the injected alias.
	found := make(map[string]bool)
	for _, l := range locs {
		found[uriToPath(l.URI)] = true
	}
	if !found[accountsPath] {
		t.Errorf("expected the `use MyApp.Repo` site in accounts.ex, got %v", locs)
	}
	if found[unrelatedPath] {
		t.Error("a bare Repo. in a file that does not use MyApp.Repo is a different module and should NOT be reported")
	}
}

func TestReferences_FunctionViaUseInjectedAlias(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	repoContent := `defmodule MyApp.Repo do
  defmacro __using__(_) do
    quote do
      alias MyApp.Repo
    end
  end

  def all(queryable), do: queryable
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", repoContent)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/accounts.ex", `defmodule MyApp.Accounts do
  use MyApp.Repo

  def list_users do
    Repo.all(User)
  end
end
`)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	accountsPath := filepath.Join(server.projectRoot, "lib/my_app/accounts.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, repoContent)

	// Cursor on `all` in `def all(queryable)`.
	locs := referencesAt(t, server, repoURI, 7, 6)

	found := false
	for _, l := range locs {
		if uriToPath(l.URI) == accountsPath {
			found = true
		}
	}
	if !found {
		t.Errorf("expected the Repo.all/1 call in accounts.ex, got %v", locs)
	}
}

func TestRenameModuleDoesNotTouchInjectedAliasOutsideUsingModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	consumer := `defmodule MyApp.UsesRepo do
  use MyApp.Repo
  def all, do: Repo.all(User)
end

defmodule MyApp.Unrelated do
  def all, do: Repo.all(User)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/combined.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/combined.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}

	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, "Database.all(User)") {
		t.Errorf("expected the using module's call to be renamed, got:\n%s", text)
	}
	if !strings.Contains(text, "def all, do: Repo.all(User)\nend\n") {
		t.Errorf("the sibling module's unrelated Repo call was renamed:\n%s", text)
	}
}

func TestRenameModuleKeepsCustomInjectedAliasSpelling(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	repo := `defmodule MyApp.Repo do
  defmacro __using__(_) do
    quote do
      alias MyApp.Repo, as: Database
    end
  end
end
`
	consumer := `defmodule MyApp.Consumer do
  use MyApp.Repo
  def all, do: Database.all(User)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", repo)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/consumer.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/consumer.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, repo)

	if edit := renameAt(t, server, repoURI, 0, 16, "Storage"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "Database.all(User)") {
		t.Errorf("custom alias spelling should remain stable:\n%s", got)
	}
}

func TestRenameChildModuleViaUseInjectedParentAlias(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	child := `defmodule MyApp.Repo.Migrations do
  def run, do: :ok
end
`
	consumer := `defmodule MyApp.Release do
  use MyApp.Repo
  def migrate, do: Repo.Migrations.run()
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo/migrations.ex", child)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/release.ex", consumer)

	childPath := filepath.Join(server.projectRoot, "lib/my_app/repo/migrations.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/release.ex")
	childURI := "file://" + childPath
	server.docs.Set(childURI, child)

	if edit := renameAt(t, server, childURI, 0, 23, "Changes"); edit == nil {
		t.Fatal("expected non-nil edit")
	}

	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "Repo.Changes.run()") {
		t.Errorf("expected the child name behind the injected parent alias to be renamed, got:\n%s", got)
	}
}

func TestRenameInjectedAliasRespectsUseDispatchTarget(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", `defmodule MyApp.Repo do
end
`)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/entry.ex", `defmodule MyApp.Entry do
  defmacro __using__(which) when is_atom(which), do: apply(__MODULE__, which, [])

  def repo do
    quote do
      alias MyApp.Repo
    end
  end

  def plain do
    quote do
      :ok
    end
  end
end
`)
	selected := `defmodule MyApp.Selected do
  use MyApp.Entry, :repo
  def all, do: Repo.all(User)
end
`
	unselected := `defmodule MyApp.Unselected do
  use MyApp.Entry, :plain
  def all, do: Repo.all(User)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/selected.ex", selected)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/unselected.ex", unselected)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	selectedPath := filepath.Join(server.projectRoot, "lib/my_app/selected.ex")
	unselectedPath := filepath.Join(server.projectRoot, "lib/my_app/unselected.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, `defmodule MyApp.Repo do
end
`)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}

	selectedGot, err := os.ReadFile(selectedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(selectedGot), "Database.all(User)") {
		t.Errorf("selected dispatch target was not renamed:\n%s", selectedGot)
	}

	unselectedGot, err := os.ReadFile(unselectedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unselectedGot), "Repo.all(User)") {
		t.Errorf("unselected dispatch target was incorrectly renamed:\n%s", unselectedGot)
	}
}

func TestRenameInjectedAliasRespectsLexicalBlockAndOrder(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	consumer := `defmodule MyApp.Conditional do
  def before_use, do: Repo.all(:before)

  if true do
    use MyApp.Repo
    def inside_block, do: Repo.all(:inside)
  end

  def after_block, do: Repo.all(:after)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/conditional.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/conditional.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}

	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, "Database.all(:inside)") {
		t.Errorf("call inside the use's lexical block was not renamed:\n%s", text)
	}
	for _, unchanged := range []string{"Repo.all(:before)", "Repo.all(:after)"} {
		if !strings.Contains(text, unchanged) {
			t.Errorf("call outside the use's lexical extent was renamed; missing %q:\n%s", unchanged, text)
		}
	}
}

func TestRenameInjectedAliasDoesNotCrossElseBranch(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	consumer := `defmodule MyApp.Branches do
  if enabled?() do
    use MyApp.Repo
    def enabled, do: Repo.all(:enabled)
  else
    def disabled, do: Repo.all(:disabled)
  end
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/branches.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/branches.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, "Database.all(:enabled)") {
		t.Errorf("alias was not applied inside its branch:\n%s", text)
	}
	if !strings.Contains(text, "Repo.all(:disabled)") {
		t.Errorf("alias crossed into the else branch:\n%s", text)
	}
}

func TestRenameInjectedAliasDoesNotCrossStabClause(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	consumer := `defmodule MyApp.Clauses do
  case mode() do
    :enabled ->
      use MyApp.Repo
      Repo.all(:enabled)

    :disabled ->
      Repo.all(:disabled)
  end
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/clauses.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/clauses.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, "Database.all(:enabled)") {
		t.Errorf("alias was not applied inside its clause:\n%s", text)
	}
	if !strings.Contains(text, "Repo.all(:disabled)") {
		t.Errorf("alias crossed into the next stab clause:\n%s", text)
	}
}

func TestRenameInjectedAliasChecksEveryUseDispatchOnSameLine(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	repo := `defmodule MyApp.Repo do
end
`
	entry := `defmodule MyApp.Entry do
  defmacro __using__(which) when is_atom(which), do: apply(__MODULE__, which, [])

  def plain do
    quote do
      :ok
    end
  end

  def repo do
    quote do
      alias MyApp.Repo
    end
  end
end
`
	consumer := `defmodule MyApp.Consumer do
  use MyApp.Entry, :plain; use MyApp.Entry, :repo
  def all, do: Repo.all(User)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", repo)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/entry.ex", entry)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/consumer.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/consumer.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, repo)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "Database.all(User)") {
		t.Errorf("the second dispatch on the shared line injects the alias, got:\n%s", got)
	}
}

func TestRenameInjectedAliasPairsSameLineUseWithItsModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	repo := `defmodule MyApp.Repo do
end
`
	entry := `defmodule MyApp.Entry do
  defmacro __using__(which) when is_atom(which), do: apply(__MODULE__, which, [])

  def plain do
    quote do
      :ok
    end
  end

  def repo do
    quote do
      alias MyApp.Repo
    end
  end
end
`
	other := `defmodule MyApp.Other do
  defmacro __using__(_), do: quote(do: :ok)
end
`
	consumer := `defmodule MyApp.Consumer do
  alias MyApp.Entry
  use Entry, :plain; use MyApp.Other, :repo
  def all, do: Repo.all(User)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", repo)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/entry.ex", entry)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/other.ex", other)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/consumer.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/consumer.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, repo)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "Repo.all(User)") {
		t.Errorf("a sibling use was paired with MyApp.Entry and leaked its alias:\n%s", got)
	}
}

func TestRenameInjectedAliasResolvesAliasAtUseToken(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	repo := `defmodule MyApp.Repo do
end
`
	entry := `defmodule MyApp.Entry do
  defmacro __using__(_) do
    quote do
      alias MyApp.Repo
    end
  end
end
`
	other := `defmodule MyApp.Other do
end
`
	consumer := `defmodule MyApp.Consumer do
  alias MyApp.Entry, as: Injector
  use Injector; alias MyApp.Other, as: Injector
  def all, do: Repo.all(User)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", repo)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/entry.ex", entry)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/other.ex", other)
	indexFile(t, server.store, server.projectRoot, "lib/my_app/consumer.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/consumer.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, repo)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "Database.all(User)") {
		t.Errorf("later alias rebind changed the earlier use target:\n%s", got)
	}
}

func TestRenameInjectedAliasUseBeforeSameLineEndStaysBlockScoped(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	consumer := `defmodule MyApp.InlineEnd do
  if true do use MyApp.Repo end
  def all, do: Repo.all(User)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/inline_end.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/inline_end.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "Repo.all(User)") {
		t.Errorf("alias from the closed block escaped into module scope:\n%s", got)
	}
}

func TestRenameInjectedAliasCallBeforeSameLineEndStaysInScope(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	consumer := `defmodule MyApp.InlineCall do
  if true do use MyApp.Repo; Repo.all(User) end
  def all, do: Repo.all(User)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/inline_call.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/inline_call.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, "Database.all(User) end") {
		t.Errorf("call before the same-line end was missed:\n%s", text)
	}
	if !strings.Contains(text, "def all, do: Repo.all(User)") {
		t.Errorf("alias escaped to the call after the block:\n%s", text)
	}
}

func TestRenameInjectedAliasUseBeforeSameLineDoRemainsModuleScoped(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	consumer := `defmodule MyApp.InlineDo do
  use MyApp.Repo; if true do
    :ok
  end
  def all, do: Repo.all(User)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/inline_do.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/inline_do.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "Database.all(User)") {
		t.Errorf("module-scoped alias was incorrectly nested under the later block:\n%s", got)
	}
}

func TestRenameInjectedAliasDoesNotEscapeInlineDoBlock(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	consumer := `defmodule MyApp.InlineConditional do
  if true, do: use MyApp.Repo
  def all, do: Repo.all(User)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/inline_conditional.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/inline_conditional.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "Repo.all(User)") {
		t.Errorf("alias from inline do block escaped into the module scope:\n%s", got)
	}
}

func TestRenameInjectedAliasAfterInlineDoStatementStillApplies(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	consumer := `defmodule MyApp.AfterInlineConditional do
  if true, do: :ok; use MyApp.Repo
  def all, do: Repo.all(User)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/after_inline.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/after_inline.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "Database.all(User)") {
		t.Errorf("module-scoped use after the inline statement did not apply:\n%s", got)
	}
}

func TestRenameInjectedAliasDoesNotEscapeInlineElseBlock(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	consumer := `defmodule MyApp.InlineElse do
  if false, do: :ok, else: use MyApp.Repo
  def all, do: Repo.all(User)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/inline_else.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/inline_else.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "Repo.all(User)") {
		t.Errorf("alias from inline else block escaped into the module scope:\n%s", got)
	}
}

func TestRenameInjectedAliasDoesNotEscapeSplitInlineBlock(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	consumer := `defmodule MyApp.SplitInline do
  if true,
    do:
      use MyApp.Repo

  def all, do: Repo.all(User)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/split_inline.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/split_inline.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "Repo.all(User)") {
		t.Errorf("alias from split inline block escaped into module scope:\n%s", got)
	}
}

func TestRenameInjectedAliasDoesNotApplyBeforeSameLineUse(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	consumer := `defmodule MyApp.SameLineOrder do
  Repo.all(:before); use MyApp.Repo; Repo.all(:after)
end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/same_line_order.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/same_line_order.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, "Repo.all(:before)") {
		t.Errorf("alias applied before the use token:\n%s", text)
	}
	if !strings.Contains(text, "Database.all(:after)") {
		t.Errorf("alias did not apply after the use token:\n%s", text)
	}
	if !strings.Contains(text, "use MyApp.Database") {
		t.Errorf("the use site itself was not renamed:\n%s", text)
	}
}

func TestRenameInjectedAliasDistinguishesSameLineModules(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	consumer := `defmodule MyApp.Consumer do use MyApp.Repo; Repo.all(:inside) end; defmodule MyApp.Other do Repo.all(:outside) end
`
	indexFile(t, server.store, server.projectRoot, "lib/my_app/same_line_modules.ex", consumer)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	consumerPath := filepath.Join(server.projectRoot, "lib/my_app/same_line_modules.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}
	got, err := os.ReadFile(consumerPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, "Database.all(:inside)") {
		t.Errorf("alias was not applied in its same-line module:\n%s", text)
	}
	if !strings.Contains(text, "Repo.all(:outside)") {
		t.Errorf("alias crossed into the next same-line module:\n%s", text)
	}
}

// The alias travels one more step: a module `use`s the injector inside its own
// __using__, so its own users get the alias too.
func TestRenameModuleUpdatesTransitivelyInjectedAliasCallSites(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/my_app/repo.ex", injectedAliasFixture)
	indexFile(t, server.store, server.projectRoot, "lib/my_app_web.ex", `defmodule MyAppWeb do
  defmacro __using__(_) do
    quote do
      use MyApp.Repo
    end
  end
end
`)
	indexFile(t, server.store, server.projectRoot, "lib/my_app_web/user_controller.ex", `defmodule MyAppWeb.UserController do
  use MyAppWeb

  def index(conn, _params) do
    render(conn, users: Repo.all(User))
  end
end
`)

	repoPath := filepath.Join(server.projectRoot, "lib/my_app/repo.ex")
	controllerPath := filepath.Join(server.projectRoot, "lib/my_app_web/user_controller.ex")
	repoURI := "file://" + repoPath
	server.docs.Set(repoURI, injectedAliasFixture)

	if edit := renameAt(t, server, repoURI, 0, 16, "Database"); edit == nil {
		t.Fatal("expected non-nil edit")
	}

	got, err := os.ReadFile(controllerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "Database.all(User)") {
		t.Errorf("expected the transitively injected call site to be renamed, got:\n%s", got)
	}
}

// A call written inside a #{} interpolation is a call. The whole string used
// to be one opaque token, so go-to-definition, hover and find-references all
// stopped at the quote.
func TestDefinition_InsideStringInterpolation(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/config.ex", `defmodule SharedLib.Config do
  @doc "Builds an admin URL."
  def admin_url(slug), do: slug
end`)
	src := `defmodule MyApp.Notifier do
  alias SharedLib.Config

  def line(slug) do
    "<#{Config.admin_url(slug)}|#{slug}>"
  end
end`
	indexFile(t, server.store, server.projectRoot, "lib/notifier.ex", src)
	fileURI := "file://" + filepath.Join(server.projectRoot, "lib/notifier.ex")
	server.docs.Set(fileURI, src)

	// line 4 is `    "<#{Config.admin_url(slug)}|#{slug}>"`
	// col 8 is on Config, col 16 on admin_url
	for _, col := range []uint32{8, 16} {
		locs := definitionAt(t, server, fileURI, 4, col)
		if len(locs) == 0 {
			t.Fatalf("col %d: expected a definition inside the interpolation", col)
		}
		if !strings.HasSuffix(string(locs[0].URI), "lib/config.ex") {
			t.Errorf("col %d: jumped to %s, want lib/config.ex", col, locs[0].URI)
		}
	}
}

func TestDefinition_InsideNestedStringInterpolation(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/config.ex", `defmodule SharedLib.Config do
  def format(x), do: x
end`)
	src := `defmodule MyApp.Notifier do
  alias SharedLib.Config

  def nested(x) do
    "outer #{"inner #{Config.format(x)}"} tail"
  end
end`
	indexFile(t, server.store, server.projectRoot, "lib/notifier.ex", src)
	fileURI := "file://" + filepath.Join(server.projectRoot, "lib/notifier.ex")
	server.docs.Set(fileURI, src)

	// col 22 is on Config inside the inner interpolation
	locs := definitionAt(t, server, fileURI, 4, 22)
	if len(locs) == 0 {
		t.Fatal("expected a definition inside the nested interpolation")
	}
	if !strings.HasSuffix(string(locs[0].URI), "lib/config.ex") {
		t.Errorf("jumped to %s, want lib/config.ex", locs[0].URI)
	}
}

func TestReferences_CallSiteInsideInterpolation(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule SharedLib.Config do
  def admin_url(slug), do: slug
end`
	indexFile(t, server.store, server.projectRoot, "lib/config.ex", src)
	indexFile(t, server.store, server.projectRoot, "lib/notifier.ex", `defmodule MyApp.Notifier do
  alias SharedLib.Config

  def line(slug) do
    """
    Link: #{Config.admin_url(slug)}
    """
  end
end`)
	fileURI := "file://" + filepath.Join(server.projectRoot, "lib/config.ex")
	server.docs.Set(fileURI, src)

	// cursor on the admin_url definition (line 1, col 6)
	locs := referencesAt(t, server, fileURI, 1, 6)
	found := false
	for _, loc := range locs {
		if strings.HasSuffix(string(loc.URI), "lib/notifier.ex") && loc.Range.Start.Line == 5 {
			found = true
		}
	}
	if !found {
		t.Errorf("expected the heredoc interpolation call site, got %+v", locs)
	}
}

// The tokenizer records a module attribute written inside an interpolation, so
// "#{@base_url}/path" must resolve like any other reference to it.
func TestDefinition_ModuleAttributeInsideInterpolation(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	src := `defmodule MyApp.Notifier do
  @base_url "https://example.test"

  def link(path) do
    "#{@base_url}/#{path}"
  end
end`
	indexFile(t, server.store, server.projectRoot, "lib/notifier.ex", src)
	fileURI := "file://" + filepath.Join(server.projectRoot, "lib/notifier.ex")
	server.docs.Set(fileURI, src)

	// col 8 is on @base_url inside the interpolation
	locs := definitionAt(t, server, fileURI, 4, 8)
	if len(locs) == 0 {
		t.Fatal("expected the attribute definition")
	}
	if locs[0].Range.Start.Line != 1 {
		t.Errorf("jumped to line %d, want line 1", locs[0].Range.Start.Line)
	}
}

// The daemon's headless service never receives initialize, so DEXTER_DEBUG has
// to take effect when the server is constructed.
func TestDebugEnvironmentAppliesWithoutInitialize(t *testing.T) {
	for value, want := range map[string]bool{"true": true, "": false, "1": false} {
		t.Setenv("DEXTER_DEBUG", value)
		if got := NewServerWithOptions(nil, t.TempDir(), ServerOptions{}).debug; got != want {
			t.Errorf("DEXTER_DEBUG=%q: debug = %v, want %v", value, got, want)
		}
	}
}

// Paths from editor URIs are stored as the editor spells them, so removing a
// root's files compares cleaned paths.
func TestRemoveFilesUnderRootMatchesUncleanStoredPaths(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	parent := t.TempDir()
	stdlib := filepath.Join(parent, "stdlib")
	sep := string(filepath.Separator)
	unclean := parent + sep + sep + "stdlib" + sep + "lib" + sep + "kernel.ex"
	kept := filepath.Join(t.TempDir(), "lib", "app.ex")
	for _, path := range []string{unclean, kept} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("defmodule K do\nend\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := server.store.IndexFileWithRefs(path, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := server.RemoveFilesUnderRoot(stdlib); err != nil {
		t.Fatal(err)
	}
	paths, err := server.store.ListFilePaths()
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0] != kept {
		t.Errorf("stored paths = %v, want only %s", paths, kept)
	}
}

// buildTextEdits runs a token rename over sites for an editor, as a rename
// does: it plans the edits and commits them under the rename lock.
func (s *Server) buildTextEdits(ctx context.Context, sites []renameSite, module, oldToken, newToken string) (*WorkspaceEdit, error) {
	end, err := s.beginRename(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	return s.commitTextEdits(s.planTextEdits(sites, []string{module}, nil, oldToken, newToken, requesterEditor))
}

func TestGetFileLine_AfterALongLine(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	path := filepath.Join(t.TempDir(), "long.ex")
	content := "defmodule Long do\n  @data \"" + strings.Repeat("x", 100*1024) + "\"\n  def foo, do: :ok\nend\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	line, ok := server.getFileLine(path, 3)
	if !ok || line != "  def foo, do: :ok" {
		t.Fatalf("getFileLine = %q, %v; want the line after the long one", line, ok)
	}
}

// TestColdBuildFallbackStampsTheIndexVersion: a cold build that falls back to
// the incremental pass leaves a full index in the current format. Without the
// version, the next start would take it for an unfinished build and delete it.
func TestColdBuildFallbackStampsTheIndexVersion(t *testing.T) {
	testHookFullBuild = func() error { return errors.New("bulk load failed") }
	t.Cleanup(func() { testHookFullBuild = nil })

	server, cleanup := setupTestServer(t)
	defer cleanup()
	for i := 0; i < 3; i++ {
		writeTestFile(t, server.projectRoot, fmt.Sprintf("lib/gen%d.ex", i), moduleSource(i, 0))
	}
	reindexOnce(t, server)
	if r, _ := server.store.LookupFunction("MyApp.Gen2", "run_v0"); len(r) != 1 {
		t.Fatal("the fallback did not index the files")
	}
	if got := server.store.GetIndexVersion(); got != version.IndexVersion {
		t.Fatalf("index version after the fallback = %d, want %d", got, version.IndexVersion)
	}
}

// TestDefinition_DottedNestedModule: Elixir nests `defmodule Deep.Inner`
// inside Outer as Outer.Deep.Inner and aliases Deep in Outer, so the call
// `Deep.Inner.foo()` there goes to it. A defimpl in a module is not nested.
func TestDefinition_DottedNestedModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	content := `defmodule Outer do
  defmodule Deep.Inner do
    def foo, do: :inner
  end

  def go, do: Deep.Inner.foo()
end
`
	indexFile(t, server.store, server.projectRoot, "lib/outer.ex", content)
	docURI := "file://" + filepath.Join(server.projectRoot, "lib/outer.ex")
	server.docs.Set(docURI, content)

	if aliases := ExtractAliasesInScope(content, 5); aliases["Deep"] != "Outer.Deep" {
		t.Errorf("aliases at the call = %v, want Deep: Outer.Deep", aliases)
	}
	locs := definitionAt(t, server, docURI, 5, 26)
	if len(locs) != 1 || locs[0].Range.Start.Line != 2 {
		t.Fatalf("definition of Deep.Inner.foo = %v, want line 2", locs)
	}
	symbols := documentSymbols(t, server, docURI)
	if len(symbols) != 1 || findSymbol(symbols[0].Children, "Deep.Inner") == nil {
		t.Errorf("document symbols = %v, want Deep.Inner under Outer", collectNames(symbols[0].Children))
	}
}

// TestInitializeAcceptsItsOwnRootFromAProxy: the `dexter lsp` proxy gives the
// daemon of each project an initialize whose workspace folder is that
// daemon's own root. A daemon accepts it and answers with the result that
// the proxy gives an editor itself; a folder outside its root is still
// refused.
func TestInitializeAcceptsItsOwnRootFromAProxy(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	server.workspaceEvents = &recordedEvents{}
	own := string(uri.File(server.projectRoot))
	result, err := server.Initialize(context.Background(), &protocol.InitializeParams{
		RootURI:          protocol.DocumentURI(own),
		WorkspaceFolders: []protocol.WorkspaceFolder{{URI: own, Name: filepath.Base(server.projectRoot)}},
	})
	if err != nil {
		t.Fatalf("Initialize with the daemon's own root: %v", err)
	}
	if !reflect.DeepEqual(result, NewInitializeResult()) {
		t.Fatalf("Initialize result differs from NewInitializeResult")
	}
	other := string(uri.File(t.TempDir()))
	if _, err := server.Initialize(context.Background(), &protocol.InitializeParams{
		WorkspaceFolders: []protocol.WorkspaceFolder{{URI: other, Name: "other"}},
	}); err == nil {
		t.Fatal("Initialize with a folder outside the daemon root was accepted")
	}
}

// Regression: the warm-up that DidOpen starts read the index in a goroutine
// that the workspace did not wait for. A close could return while its query
// ran; the query's connection then closed after the store, and SQLite
// touched the index files after the close (in tests: "TempDir RemoveAll
// cleanup: .dexter: directory not empty"). The index part of the warm-up is
// now background work that the close waits for.
func TestDocumentWarmUpIsWaitedForAtClose(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	path := filepath.Join(server.projectRoot, "lib", "warm.ex")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	text := "defmodule Warm do\nend\n"
	if err := os.WriteFile(path, []byte(text), 0644); err != nil {
		t.Fatal(err)
	}

	entered, release := make(chan struct{}), make(chan struct{})
	previous := prewarmDocument
	prewarmDocument = func(*Server, string, string) {
		close(entered)
		<-release
	}
	t.Cleanup(func() { prewarmDocument = previous })

	if err := server.DidOpen(context.Background(), &protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri.File(path), LanguageID: "elixir", Version: 1, Text: text},
	}); err != nil {
		t.Fatal(err)
	}
	<-entered
	closed := make(chan struct{})
	go func() {
		server.WaitForIndexWork()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("the workspace close returned while the warm-up still read the index")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the workspace close did not return after the warm-up ended")
	}
}

func TestDocumentSymbolInlineModuleMembers(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	const uri = "file:///test/inline.ex"
	const content = "defmodule MyApp.Worker do\n  defmodule Inner, do: (def value(), do: 1)\n  def sum left, right do\n    left + right\n  end\nend"
	server.docs.Set(uri, content)
	symbols := documentSymbols(t, server, uri)
	if len(symbols) != 1 {
		t.Fatal(symbols)
	}
	inner := findSymbol(symbols[0].Children, "Inner")
	if inner == nil || findSymbol(inner.Children, "value/0") == nil || findSymbol(symbols[0].Children, "sum/2") == nil {
		t.Fatalf("unexpected document symbols: %+v", symbols)
	}
}
