package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/remoteoss/dexter/internal/lsp"
	"github.com/remoteoss/dexter/internal/notify"
	"github.com/remoteoss/dexter/internal/workspace"
)

const accountsSource = `defmodule MyApp.Accounts do
  @moduledoc """
  The accounts context.
  """

  @doc """
  Fetches a user by id.
  """
  @spec fetch_user(integer()) :: {:ok, map()} | {:error, :not_found}
  def fetch_user(id) do
    {:ok, %{id: id}}
  end

  def list_users(opts) do
    opts
  end

  defp validate(id), do: id

  defdelegate create_user(attrs), to: MyApp.Accounts.Creator, as: :create

  @type user_id :: integer()
end
`

const creatorSource = `defmodule MyApp.Accounts.Creator do
  def create(attrs) do
    attrs
  end
end
`

const workerSource = `defmodule MyApp.Worker do
  def run do
    MyApp.Accounts.fetch_user(1)
  end

  def run_all do
    MyApp.Accounts.list_users([])
    MyApp.Accounts.fetch_user(2)
  end
end
`

func setupProject(t *testing.T) *testEnv {
	t.Helper()
	e := setupTestEnv(t)
	e.indexFile("mix.exs", "defmodule MyApp.MixProject do\nend\n")
	e.indexFile("lib/my_app/accounts.ex", accountsSource)
	e.indexFile("lib/my_app/accounts/creator.ex", creatorSource)
	e.indexFile("lib/my_app/worker.ex", workerSource)
	return e
}

func TestWorkspaceTool(t *testing.T) {
	e := setupProject(t)
	out := e.callTool("dexter_workspace", nil)
	wantContains(t, out,
		"Project root: "+e.root,
		"mix.exs",
		"definitions",
		"references",
	)
}

func TestSearchTool(t *testing.T) {
	e := setupProject(t)

	out := e.callTool("dexter_search", map[string]any{"query": "fetch_user"})
	wantContains(t, out, "MyApp.Accounts.fetch_user/1", "lib/my_app/accounts.ex")

	out = e.callTool("dexter_search", map[string]any{"query": "zzz_nothing_matches"})
	wantContains(t, out, "No symbols matched")

	errText := e.callToolExpectError("dexter_search", map[string]any{"query": "  "})
	wantContains(t, errText, "query must not be empty")
}

func TestDefinitionTool_Function(t *testing.T) {
	e := setupProject(t)
	out := e.callTool("dexter_definition", map[string]any{"module": "MyApp.Accounts", "function": "fetch_user"})
	wantContains(t, out,
		"MyApp.Accounts.fetch_user/1 (def)",
		"lib/my_app/accounts.ex:10",
		"@spec fetch_user(integer())",
		"Fetches a user by id.",
		"def fetch_user(id) do",
	)
}

func TestDefinitionTool_FollowsDelegate(t *testing.T) {
	e := setupProject(t)
	out := e.callTool("dexter_definition", map[string]any{"module": "MyApp.Accounts", "function": "create_user"})
	wantContains(t, out,
		"(defdelegate)",
		"Delegates to MyApp.Accounts.Creator.create",
		"lib/my_app/accounts/creator.ex",
	)
}

func TestDefinitionTool_Module(t *testing.T) {
	e := setupProject(t)
	out := e.callTool("dexter_definition", map[string]any{"module": "MyApp.Accounts"})
	wantContains(t, out,
		"defmodule MyApp.Accounts - lib/my_app/accounts.ex:1",
		"The accounts context.",
	)
}

func TestDefinitionTool_NotFound(t *testing.T) {
	e := setupProject(t)
	out := e.callTool("dexter_definition", map[string]any{"module": "MyApp.Missing"})
	wantContains(t, out, "not in the index")
}

func TestReferencesTool(t *testing.T) {
	e := setupProject(t)
	out := e.callTool("dexter_references", map[string]any{"module": "MyApp.Accounts", "function": "fetch_user"})
	wantContains(t, out,
		"2 references to MyApp.Accounts.fetch_user",
		"lib/my_app/worker.ex",
		"MyApp.Accounts.fetch_user(1)",
		"MyApp.Accounts.fetch_user(2)",
	)
}

func TestReferencesTool_DelegateFacade(t *testing.T) {
	e := setupProject(t)
	// Calls to the facade MyApp.Accounts.create_user should count as
	// references to the delegate target Creator.create.
	e.indexFile("lib/my_app/caller.ex", `defmodule MyApp.Caller do
  def go(attrs) do
    MyApp.Accounts.create_user(attrs)
  end
end
`)
	out := e.callTool("dexter_references", map[string]any{"module": "MyApp.Accounts.Creator", "function": "create"})
	wantContains(t, out, "lib/my_app/caller.ex")
}

func TestReferencesTool_Truncation(t *testing.T) {
	e := setupProject(t)
	var b strings.Builder
	b.WriteString("defmodule MyApp.Spammy do\n  def go do\n")
	for i := 0; i < maxReferenceLines+20; i++ {
		fmt.Fprintf(&b, "    MyApp.Accounts.list_users(%d)\n", i)
	}
	b.WriteString("  end\nend\n")
	e.indexFile("lib/my_app/spammy.ex", b.String())

	out := e.callTool("dexter_references", map[string]any{"module": "MyApp.Accounts", "function": "list_users"})
	wantContains(t, out, "... and 21 more references not shown.")
	// A function search cannot be narrowed further.
	wantNotContains(t, out, "Pass function")
}

func TestModuleAPITool(t *testing.T) {
	e := setupProject(t)
	out := e.callTool("dexter_module_api", map[string]any{"module": "MyApp.Accounts"})
	wantContains(t, out,
		"module MyApp.Accounts - lib/my_app/accounts.ex:1",
		"The accounts context.",
		"Functions:",
		"fetch_user(id)",
		"Fetches a user by id.",
		"Delegates:",
		"create_user(attrs)",
		"→ MyApp.Accounts.Creator.create",
		"Types:",
		"user_id/0",
		"Submodules",
		"Creator",
	)
	wantNotContains(t, out, "validate")

	out = e.callTool("dexter_module_api", map[string]any{"module": "MyApp.Accounts", "include_private": true})
	wantContains(t, out, "validate")
}

func TestFileOutlineTool(t *testing.T) {
	e := setupProject(t)
	out := e.callTool("dexter_file_outline", map[string]any{"file": "lib/my_app/accounts.ex"})
	wantContains(t, out,
		"defmodule MyApp.Accounts (line 1)",
		"def fetch_user/1",
		"defp validate/1",
		"defdelegate create_user/1",
		"→ MyApp.Accounts.Creator.create",
		"@type user_id/0",
	)

	out = e.callTool("dexter_file_outline", map[string]any{"file": "lib/nope.ex"})
	wantContains(t, out, "File not found")
}

func TestFileOutlineTool_NestedModules(t *testing.T) {
	e := setupProject(t)
	e.indexFile("lib/my_app/outer.ex", `defmodule MyApp.Outer do
  def outer_fun, do: :ok

  defmodule Inner do
    def inner_fun, do: :ok
  end
end
`)
	out := e.callTool("dexter_file_outline", map[string]any{"file": "lib/my_app/outer.ex"})
	wantContains(t, out,
		"defmodule MyApp.Outer (line 1)",
		"defmodule MyApp.Outer.Inner (line 4)",
		"def inner_fun/0",
	)
}

// The outline parses the file on disk, so it is correct before the index has
// seen the change.
func TestFileOutlineTool_ReadsDiskNotIndex(t *testing.T) {
	e := setupProject(t)
	path := filepath.Join(e.root, "lib/my_app/accounts.ex")
	changed := `defmodule MyApp.Accounts do
  def not_yet_indexed, do: :ok
end
`
	if err := os.WriteFile(path, []byte(changed), 0644); err != nil {
		t.Fatal(err)
	}

	out := e.callTool("dexter_file_outline", map[string]any{"file": "lib/my_app/accounts.ex"})
	wantContains(t, out, "def not_yet_indexed/0")
	wantNotContains(t, out, "def fetch_user/1")
}

func TestImplementationsTool_Behaviour(t *testing.T) {
	e := setupProject(t)
	e.indexFile("lib/my_app/notifier.ex", `defmodule MyApp.Notifier do
  @callback deliver(map()) :: :ok | {:error, term()}
end
`)
	e.indexFile("lib/my_app/email_notifier.ex", `defmodule MyApp.EmailNotifier do
  @behaviour MyApp.Notifier

  @impl true
  def deliver(msg) do
    :ok
  end
end
`)
	out := e.callTool("dexter_implementations", map[string]any{"module": "MyApp.Notifier"})
	wantContains(t, out,
		"Modules implementing behaviour MyApp.Notifier",
		"MyApp.EmailNotifier",
		"@callback deliver/1",
	)

	out = e.callTool("dexter_implementations", map[string]any{"module": "MyApp.Notifier", "function": "deliver"})
	wantContains(t, out,
		"Implementations of callback MyApp.Notifier.deliver",
		"MyApp.EmailNotifier.deliver/1",
		"lib/my_app/email_notifier.ex",
	)
}

func TestImplementationsTool_Protocol(t *testing.T) {
	e := setupProject(t)
	e.indexFile("lib/my_app/size.ex", `defprotocol MyApp.Size do
  def size(data)
end
`)
	e.indexFile("lib/my_app/size_impls.ex", `defimpl MyApp.Size, for: BitString do
  def size(binary), do: byte_size(binary)
end

defimpl MyApp.Size, for: Map do
  def size(map), do: map_size(map)
end
`)
	out := e.callTool("dexter_implementations", map[string]any{"module": "MyApp.Size"})
	wantContains(t, out,
		"MyApp.Size is a protocol",
		"defimpl implementations (2)",
		"lib/my_app/size_impls.ex:1",
		"lib/my_app/size_impls.ex:5",
	)

	out = e.callTool("dexter_implementations", map[string]any{"module": "MyApp.Size", "function": "size"})
	wantContains(t, out,
		"Implementations of protocol function MyApp.Size.size",
		"lib/my_app/size_impls.ex:2",
		"lib/my_app/size_impls.ex:6",
	)
	wantNotContains(t, out, "lib/my_app/size_impls.ex:1", "lib/my_app/size_impls.ex:5")
}

func TestReindexTool(t *testing.T) {
	e := setupProject(t)

	// Write a new file WITHOUT indexing it: the tool must pick it up.
	path := filepath.Join(e.root, "lib/my_app/fresh.ex")
	if err := os.WriteFile(path, []byte("defmodule MyApp.Fresh do\n  def new_fun, do: :ok\nend\n"), 0644); err != nil {
		t.Fatal(err)
	}

	out := e.callTool("dexter_reindex", nil)
	wantContains(t, out, "Reindexed the workspace", "up to date")

	out = e.callTool("dexter_search", map[string]any{"query": "new_fun"})
	wantContains(t, out, "MyApp.Fresh.new_fun/0")
}

// A tool call while the initial index is still building answers from what is
// indexed and says so, instead of waiting without end or failing.
func TestToolNotesIndexStillBuilding(t *testing.T) {
	root := t.TempDir()
	release := make(chan struct{})
	rt := openTestRuntime(t, root, workspace.Options{BeforeInitialReconcile: func() { <-release }})
	// Registered after the runtime, so it runs before the runtime closes: a
	// close waits for the held reconciliation.
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	h := NewHandler(rt, rt.LanguageServices())

	out, err := h.Call(context.Background(), "dexter_search", json.RawMessage(`{"query":"x"}`), 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, out, "still building")

	// The rename finds its sites in the index, so it refuses until the index
	// is complete.
	_, err = h.Call(context.Background(), "dexter_rename_symbol", json.RawMessage(`{"module":"MyApp.A","new_name":"MyApp.B"}`), 10*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "still building") {
		t.Fatalf("rename during the initial build: %v, want a refusal", err)
	}

	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := rt.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	out, err = h.Call(context.Background(), "dexter_search", json.RawMessage(`{"query":"x"}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	wantNotContains(t, out, "still building")
}

// A degraded index condition, the same one an editor shows, is added to the
// tool answer so the agent does not take an incomplete answer as complete.
func TestToolNotesDegradedIndex(t *testing.T) {
	e := setupProject(t)
	e.rt.Reporter().Set(lsp.CondIndexFiles, notify.Warning, "Dexter: 2 files cannot be indexed (lib/a.ex and 1 more: permission denied). Navigation does not find their definitions. Dexter tries again when they change; run `dexter log` for details.")
	out := e.callTool("dexter_search", map[string]any{"query": "fetch_user"})
	// The editor's text is short and has relative paths, so the agent gets it.
	wantContains(t, out, "MyApp.Accounts.fetch_user/1", "2 files cannot be indexed (lib/a.ex and 1 more: permission denied)")
	wantNotContains(t, out, "Dexter: 2 files")

	// The workspace tool lists every active condition itself.
	out = e.callTool("dexter_workspace", nil)
	wantContains(t, out, "Workspace conditions:", "2 files cannot be indexed (lib/a.ex and 1 more")
}

// Regression: a call written through an alias that a `__using__` block
// injects is indexed under the short name. The editor's find-references found
// it, and dexter_references must find it too.
func TestReferencesTool_ViaUseInjectedAlias(t *testing.T) {
	e := setupProject(t)
	e.indexFile("lib/my_app/repo.ex", `defmodule MyApp.Repo do
  defmacro __using__(_) do
    quote do
      alias MyApp.Repo
    end
  end

  def all(q), do: q
end
`)
	e.indexFile("lib/my_app/users.ex", `defmodule MyApp.Users do
  use MyApp.Repo

  def list, do: Repo.all(:users)
end
`)
	out := e.callTool("dexter_references", map[string]any{"module": "MyApp.Repo", "function": "all"})
	wantContains(t, out, "lib/my_app/users.ex", "4: def list, do: Repo.all(:users)")
}

// MCP tools run in the daemon on the headless service, which shares the
// __using__ cache of every editor. A module that moves (git mv) must still
// resolve through use chains in a tool call: the cache follows the index.
func TestReferencesTool_UseInjectedAliasAfterModuleMoved(t *testing.T) {
	e := setupProject(t)
	repo := `defmodule MyApp.Repo do
  defmacro __using__(_) do
    quote do
      alias MyApp.Repo
    end
  end

  def all(q), do: q
end
`
	oldPath := e.indexFile("lib/my_app/repo.ex", repo)
	e.indexFile("lib/my_app/users.ex", `defmodule MyApp.Users do
  use MyApp.Repo

  def list, do: Repo.all(:users)
end
`)
	out := e.callTool("dexter_references", map[string]any{"module": "MyApp.Repo", "function": "all"})
	wantContains(t, out, "lib/my_app/users.ex")

	if err := os.Remove(oldPath); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.rt.ReindexPath(ctx, oldPath); err != nil {
		t.Fatal(err)
	}
	e.indexFile("lib/my_app/data/repo.ex", repo)

	out = e.callTool("dexter_references", map[string]any{"module": "MyApp.Repo", "function": "all"})
	wantContains(t, out, "lib/my_app/users.ex", "4: def list, do: Repo.all(:users)")
}

// A lookup that finds nothing does not send the agent to dexter_reindex: the
// index follows file changes. Only when file watching is off does the answer
// say so, and name the tool.
func TestNotFoundNamesReindexOnlyWithoutWatching(t *testing.T) {
	e := setupProject(t)
	for _, out := range []string{
		e.callTool("dexter_definition", map[string]any{"module": "MyApp.Missing"}),
		e.callTool("dexter_definition", map[string]any{"module": "MyApp.Accounts", "function": "missing"}),
		e.callTool("dexter_module_api", map[string]any{"module": "MyApp.Missing"}),
		e.callTool("dexter_references", map[string]any{"module": "MyApp.Missing", "function": "missing"}),
		e.callTool("dexter_search", map[string]any{"query": "zzz_nothing_matches"}),
		e.callTool("dexter_implementations", map[string]any{"module": "MyApp.Missing"}),
		e.callTool("dexter_implementations", map[string]any{"module": "MyApp.Accounts"}),
	} {
		// The test runtime does not watch files.
		wantContains(t, out, "File watching is not active, so call dexter_reindex after changing files.")
	}
}

// A lookup that finds nothing waits for the watcher's events only up to
// settleWait: behind a long reconcile (a git checkout of thousands of files)
// it answers at once and says that the index is still applying changes.
func TestNotFoundWaitIsBounded(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DEXTER_ELIXIR_LIB_ROOT", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("SHELL", "/bin/false")
	release := make(chan struct{})
	// The held initial reconcile stands in for a long one: the barrier that
	// settled queues waits behind it.
	rt, err := workspace.OpenWithOptions(root, workspace.Options{BeforeInitialReconcile: func() { <-release }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	// The watcher starts a moment after Open.
	for deadline := time.Now().Add(5 * time.Second); !rt.Watching() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !rt.Watching() {
		t.Skip("no native watcher on this system")
	}
	old := settleWait
	settleWait = 50 * time.Millisecond
	t.Cleanup(func() { settleWait = old })
	h := NewHandler(rt, rt.LanguageServices())

	for _, c := range []struct{ tool, args, want string }{
		{"dexter_definition", `{"module":"MyApp.Missing"}`, "is not in the index"},
	} {
		start := time.Now()
		out, err := h.Call(context.Background(), c.tool, json.RawMessage(c.args), 10*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		if el := time.Since(start); el > 5*time.Second {
			t.Fatalf("%s: answer took %s behind a held reconcile", c.tool, el)
		}
		// The note says that the lookup waited for pending changes.
		wantContains(t, out, c.want, "still applying file changes")
	}

	// Search and implementations do not wait: they answer at once, with no
	// note, also behind a held reconcile.
	settleWait = 5 * time.Second
	for _, c := range []struct{ tool, args, want string }{
		{"dexter_search", `{"query":"zzz_nothing_matches"}`, "No symbols matched"},
		{"dexter_implementations", `{"module":"MyApp.Missing"}`, "is not in the index"},
	} {
		start := time.Now()
		out, err := h.Call(context.Background(), c.tool, json.RawMessage(c.args), 10*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		if el := time.Since(start); el > time.Second {
			t.Errorf("%s waited %s for pending changes", c.tool, el)
		}
		wantContains(t, out, c.want)
		wantNotContains(t, out, "still applying file changes")
	}
}

// A lookup that finds nothing first waits for the file changes that the
// watcher has seen: a module the agent has just written is found by every
// lookup tool, not only by definition, module_api, and references.
// A write that the index applies after an empty lookup but before its wait
// still makes the lookup run again: the generation that settled compares is
// the one from the start of the call, not from the start of the wait.
func TestSettledSeesAWriteBeforeTheWait(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DEXTER_ELIXIR_LIB_ROOT", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("SHELL", "/bin/false")
	writeSource(t, root, "mix.exs", "defmodule MyApp.MixProject do\nend\n")
	rt, err := workspace.OpenWithOptions(root, workspace.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := rt.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); !rt.Watching() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !rt.Watching() {
		t.Skip("no native watcher on this system")
	}
	h := NewHandler(rt, rt.LanguageServices())
	call := &Handler{rt: h.rt, lsp: h.lsp, store: h.store, projectRoot: h.projectRoot, startGen: h.store.WriteGeneration()}

	// The empty lookup ran; now the watcher applies a write, before settled.
	writeSource(t, root, "lib/late.ex", "defmodule MyApp.Late do\nend\n")
	for deadline := time.Now().Add(10 * time.Second); h.store.WriteGeneration() == call.startGen; {
		if time.Now().After(deadline) {
			t.Fatal("the watcher did not index the write")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !call.settled(ctx) {
		t.Error("settled did not ask for the lookup again after a write that landed before the wait")
	}
}

func TestEmptyLookupWaitsForWatchedChanges(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DEXTER_ELIXIR_LIB_ROOT", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("SHELL", "/bin/false")
	writeSource(t, root, "mix.exs", "defmodule MyApp.MixProject do\nend\n")
	rt, err := workspace.OpenWithOptions(root, workspace.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := rt.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); !rt.Watching() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !rt.Watching() {
		t.Skip("no native watcher on this system")
	}
	old := settleWait
	settleWait = 10 * time.Second
	t.Cleanup(func() { settleWait = old })
	h := NewHandler(rt, rt.LanguageServices())

	writeSource(t, root, "lib/fresh_behaviour.ex", "defmodule MyApp.FreshBehaviour do\n  @callback run() :: :ok\nend\n")
	writeSource(t, root, "lib/fresh_impl.ex", "defmodule MyApp.FreshImpl do\n  @behaviour MyApp.FreshBehaviour\n  def run, do: :ok\nend\n")
	out, err := h.Call(ctx, "dexter_definition", json.RawMessage(`{"module":"MyApp.FreshImpl"}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, out, "MyApp.FreshImpl")

	writeSource(t, root, "lib/fresh_impl2.ex", "defmodule MyApp.FreshImpl2 do\n  def run, do: :ok\nend\n")
	out, err = h.Call(ctx, "dexter_references", json.RawMessage(`{"module":"MyApp.FreshImpl2","function":"run"}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	wantNotContains(t, out, "is not in the index")
}

// A rename refused while the index is rebuilt states the condition once, and
// gets no note that repeats it. A lookup gets one note for the rebuild, in
// words for an agent, not two.
func TestIndexRebuildIsStatedOnce(t *testing.T) {
	e := setupProject(t)
	e.rt.Reporter().Set(lsp.CondIndexRebuild, notify.Warning, "Dexter: the index was written by an older Dexter build (index version 3; this build uses 4). Rebuilding it now; navigation is limited until the rebuild ends. An editor that was open before the upgrade still runs the older build: restart it.")

	errText := e.callToolExpectError("dexter_rename_symbol", map[string]any{"module": "MyApp.Accounts", "new_name": "MyApp.Users"})
	wantContains(t, errText, "The index is being rebuilt, so a rename now could miss call sites. No file was changed. Retry when dexter_workspace shows \"Index state: ready\".")
	wantNotContains(t, errText, "Note", "index version", "restart")

	out := e.callTool("dexter_search", map[string]any{"query": "fetch_user"})
	wantContains(t, out, "Note: the index is being rebuilt; answers can be incomplete. Retry in a minute.")
	wantNotContains(t, out, "index version", "restart", "still building")
	if n := strings.Count(out, "Note:"); n != 1 {
		t.Errorf("%d notes, want 1:\n%s", n, out)
	}

	out = e.callTool("dexter_workspace", nil)
	wantContains(t, out, "Index state: being rebuilt")
}

// A refused rename gets no index notes: it changed no file, so an index
// condition does not matter to it.
func TestRefusedRenameHasNoIndexNotes(t *testing.T) {
	e := setupProject(t)
	e.rt.Reporter().Set(lsp.CondIndexFiles, notify.Warning, "Dexter: 1 file cannot be indexed (lib/a.ex: permission denied). Navigation does not find its definitions. Dexter tries again when it changes; run `dexter log` for details.")
	errText := e.callToolExpectError("dexter_rename_symbol", map[string]any{"module": "MyApp.Missing", "new_name": "MyApp.New"})
	wantContains(t, errText, "No file was changed")
	wantNotContains(t, errText, "Note")
}

// A module search lists the module's aliases, imports, and uses, not the
// calls of its functions: an empty answer says how to find those, and a
// module that is not indexed is named as such.
func TestReferencesTool_ModuleOnlyEmptyAndMissing(t *testing.T) {
	e := setupProject(t)
	out := e.callTool("dexter_references", map[string]any{"module": "MyApp.Worker"})
	wantContains(t, out, "No references to MyApp.Worker (calls of its functions need function).")

	out = e.callTool("dexter_references", map[string]any{"module": "MyApp.Nope", "function": "go"})
	wantContains(t, out, "MyApp.Nope is not in the index. Use dexter_search to find the right name.")
}
