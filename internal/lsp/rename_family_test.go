package lsp

import (
	"strings"
	"testing"
)

// A callback of a behaviour in the Elixir standard library is outside the
// project, as one in a dependency is. The refusal must not say "dependency"
// for it: it names where such a behaviour can be.
func TestRenameRefusesAStdlibCallbackWithoutCallingItADependency(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	stdlib := t.TempDir()
	server.SetStdlibRoot(stdlib)
	indexFile(t, server.store, stdlib, "elixir/lib/gen_server.ex",
		"defmodule GenServer do\n  @callback handle_call(term, term, term) :: term\nend\n")
	indexFile(t, server.store, server.projectRoot, "lib/my_app/worker.ex",
		"defmodule MyApp.Worker do\n  @behaviour GenServer\n\n  @impl true\n  def handle_call(msg, from, state), do: {:reply, {msg, from}, state}\nend\n")

	_, err := server.renameFamily("MyApp.Worker", "handle_call")
	want := "cannot rename handle_call/3: it is a callback of GenServer, which is outside the project (a dependency, Elixir, or OTP)."
	if err == nil || err.Error() != want {
		t.Fatalf("renameFamily error = %v\nwant %q", err, want)
	}
	notices := server.index.renameNotices
	if len(notices) != 1 || notices[0].msg != "Dexter: "+want {
		t.Errorf("popup = %+v, want %q", notices, "Dexter: "+want)
	}
}

// A function with @impl whose behaviour Dexter cannot find is refused with a
// next step.
func TestRenameRefusesAnImplWithoutABehaviourWithANextStep(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	indexFile(t, server.store, server.projectRoot, "lib/my_app/worker.ex",
		"defmodule MyApp.Worker do\n  @impl true\n  def perform(job), do: job\nend\n")

	_, err := server.renameFamily("MyApp.Worker", "perform")
	if err == nil || !strings.HasPrefix(err.Error(), "cannot rename MyApp.Worker.perform: it has @impl") ||
		!strings.Contains(err.Error(), "then rename again.") {
		t.Fatalf("renameFamily error = %v, want the @impl refusal with a next step", err)
	}
}
