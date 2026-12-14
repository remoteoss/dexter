package lsp

import (
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

// entrypointSrc mirrors the Phoenix-style atom dispatch entrypoint:
//
//	defmacro __using__(which) when is_atom(which), do: apply(__MODULE__, which, [])
//
// Each `def <name> do quote do ... end end` is a separate injection target,
// selected by the atom the consumer passes to `use`.
const dispatchEntrypointSrc = `defmodule MyAppWeb do
  def controller do
    quote do
      import MyApp.ControllerHelpers

      def render_page(conn), do: conn
    end
  end

  def view do
    quote do
      import MyApp.ViewHelpers
    end
  end

  def live_view(opts \\ []) do
    quote do
      import MyApp.LiveHelpers
    end
  end

  defmacro __using__(which) when is_atom(which) do
    apply(__MODULE__, which, [])
  end

  defmacro __using__([{which, opts}]) when is_atom(which) do
    apply(__MODULE__, which, [List.wrap(opts)])
  end
end`

const controllerHelpersSrc = `defmodule MyApp.ControllerHelpers do
  def assign_defaults(conn), do: conn
end`

const viewHelpersSrc = `defmodule MyApp.ViewHelpers do
  def format_money(amount), do: amount
end`

const liveHelpersSrc = `defmodule MyApp.LiveHelpers do
  def assign_socket(socket), do: socket
end`

func setupDispatchServer(t *testing.T) (*Server, func()) {
	t.Helper()
	server, cleanup := setupTestServer(t)
	indexFile(t, server.store, server.projectRoot, "lib/my_app_web.ex", dispatchEntrypointSrc)
	indexFile(t, server.store, server.projectRoot, "lib/controller_helpers.ex", controllerHelpersSrc)
	indexFile(t, server.store, server.projectRoot, "lib/view_helpers.ex", viewHelpersSrc)
	indexFile(t, server.store, server.projectRoot, "lib/live_helpers.ex", liveHelpersSrc)
	return server, cleanup
}

// callerDefinition indexes callerSrc and asks for the definition at line/col.
func callerDefinition(t *testing.T, server *Server, callerSrc string, line, col uint32) []protocol.Location {
	t.Helper()
	callerURI := "file://" + filepath.Join(server.projectRoot, "lib/caller.ex")
	server.docs.Set(callerURI, callerSrc)
	return definitionAt(t, server, callerURI, line, col)
}

func TestDispatch_ResolvesImportFromDispatchedBlock(t *testing.T) {
	server, cleanup := setupDispatchServer(t)
	defer cleanup()

	src := `defmodule MyApp.PageController do
  use MyAppWeb, :controller

  def index(conn) do
    assign_defaults(conn)
  end
end`
	// line 4, col 4 is on `assign_defaults`
	if got := callerDefinition(t, server, src, 4, 4); len(got) == 0 {
		t.Fatal("expected assign_defaults to resolve through `use MyAppWeb, :controller`")
	}
}

func TestDispatch_ResolvesInlineDefFromDispatchedBlock(t *testing.T) {
	server, cleanup := setupDispatchServer(t)
	defer cleanup()

	src := `defmodule MyApp.PageController do
  use MyAppWeb, :controller

  def index(conn) do
    render_page(conn)
  end
end`
	if got := callerDefinition(t, server, src, 4, 4); len(got) == 0 {
		t.Fatal("expected render_page (inline def in the dispatched quote block) to resolve")
	}
}

// The anti-fuzziness test: `:controller` must not pick up `:view`'s imports.
func TestDispatch_DoesNotLeakAcrossDispatchTargets(t *testing.T) {
	server, cleanup := setupDispatchServer(t)
	defer cleanup()

	src := `defmodule MyApp.PageController do
  use MyAppWeb, :controller

  def index(conn) do
    format_money(conn)
  end
end`
	if got := callerDefinition(t, server, src, 4, 4); len(got) != 0 {
		t.Fatalf("format_money is imported only by `:view`; `:controller` must not see it, got %d results", len(got))
	}
}

func TestDispatch_KeywordForm(t *testing.T) {
	server, cleanup := setupDispatchServer(t)
	defer cleanup()

	src := `defmodule MyApp.PageLive do
  use MyAppWeb, live_view: :no_sentry_context

  def mount(socket) do
    assign_socket(socket)
  end
end`
	if got := callerDefinition(t, server, src, 4, 4); len(got) == 0 {
		t.Fatal("expected assign_socket to resolve through `use MyAppWeb, live_view: :no_sentry_context`")
	}
}

// Gate: the atom must name a def that exists in the entrypoint module.
func TestDispatch_UnknownAtomResolvesNothing(t *testing.T) {
	server, cleanup := setupDispatchServer(t)
	defer cleanup()

	src := `defmodule MyApp.PageController do
  use MyAppWeb, :nonexistent

  def index(conn) do
    assign_defaults(conn)
  end
end`
	if got := callerDefinition(t, server, src, 4, 4); len(got) != 0 {
		t.Fatalf("`:nonexistent` names no def; expected no results, got %d", len(got))
	}
}

// Gate: apply/3 must target __MODULE__, not some other module.
func TestDispatch_RequiresSelfModuleApply(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	entrypoint := `defmodule MyAppWeb do
  def controller do
    quote do
      import MyApp.ControllerHelpers
    end
  end

  defmacro __using__(which) when is_atom(which) do
    apply(MyApp.Elsewhere, which, [])
  end
end`
	indexFile(t, server.store, server.projectRoot, "lib/my_app_web.ex", entrypoint)
	indexFile(t, server.store, server.projectRoot, "lib/controller_helpers.ex", controllerHelpersSrc)

	src := `defmodule MyApp.PageController do
  use MyAppWeb, :controller

  def index(conn) do
    assign_defaults(conn)
  end
end`
	if got := callerDefinition(t, server, src, 4, 4); len(got) != 0 {
		t.Fatalf("apply/3 targets another module; expected no results, got %d", len(got))
	}
}

// Gate: the dispatched name must come from the __using__ clause's own parameter.
func TestDispatch_RequiresUsingParameterAsName(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	entrypoint := `defmodule MyAppWeb do
  def controller do
    quote do
      import MyApp.ControllerHelpers
    end
  end

  defmacro __using__(which) when is_atom(which) do
    apply(__MODULE__, :something_else, [])
  end
end`
	indexFile(t, server.store, server.projectRoot, "lib/my_app_web.ex", entrypoint)
	indexFile(t, server.store, server.projectRoot, "lib/controller_helpers.ex", controllerHelpersSrc)

	src := `defmodule MyApp.PageController do
  use MyAppWeb, :controller

  def index(conn) do
    assign_defaults(conn)
  end
end`
	if got := callerDefinition(t, server, src, 4, 4); len(got) != 0 {
		t.Fatalf("apply/3 does not dispatch on the __using__ parameter; expected no results, got %d", len(got))
	}
}

// A plain `use Mod` on a dispatch module injects nothing: there is no atom.
func TestDispatch_PlainUseInjectsNothing(t *testing.T) {
	server, cleanup := setupDispatchServer(t)
	defer cleanup()

	src := `defmodule MyApp.PageController do
  use MyAppWeb

  def index(conn) do
    assign_defaults(conn)
  end
end`
	if got := callerDefinition(t, server, src, 4, 4); len(got) != 0 {
		t.Fatalf("`use MyAppWeb` passes no atom; expected no results, got %d", len(got))
	}
}

// References must reach call sites in modules that got the import through a
// dispatch target, not just through a plain __using__ body.
func TestDispatch_ReferencesThroughDispatchedImport(t *testing.T) {
	server, cleanup := setupDispatchServer(t)
	defer cleanup()

	callerSrc := `defmodule MyApp.PageController do
  use MyAppWeb, :controller

  def index(conn) do
    assign_defaults(conn)
  end
end`
	indexFile(t, server.store, server.projectRoot, "lib/page_controller.ex", callerSrc)

	helpersURI := "file://" + filepath.Join(server.projectRoot, "lib/controller_helpers.ex")
	server.docs.Set(helpersURI, controllerHelpersSrc)

	// line 1, col 6 is on `assign_defaults` in its definition
	locs := referencesAt(t, server, helpersURI, 1, 6)
	found := false
	for _, l := range locs {
		if filepath.Base(string(l.URI)) == "page_controller.ex" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected the call site in page_controller.ex, got %d locations", len(locs))
	}
}

func TestDispatch_ReferencesThroughDispatchedImportNestedCall(t *testing.T) {
	server, cleanup := setupDispatchServer(t)
	defer cleanup()

	callerSrc := `defmodule MyApp.PageController do
  use MyAppWeb, :controller

  def index(conn) do
    render(meta: assign_defaults(conn))
  end
end`
	indexFile(t, server.store, server.projectRoot, "lib/nested_page_controller.ex", callerSrc)

	helpersURI := "file://" + filepath.Join(server.projectRoot, "lib/controller_helpers.ex")
	server.docs.Set(helpersURI, controllerHelpersSrc)

	locs := referencesAt(t, server, helpersURI, 1, 6)
	for _, l := range locs {
		if filepath.Base(string(l.URI)) == "nested_page_controller.ex" {
			return
		}
	}
	t.Fatalf("expected the nested call site in nested_page_controller.ex, got %d locations", len(locs))
}

func TestDispatch_CompletionUsesSelectedBody(t *testing.T) {
	server, cleanup := setupDispatchServer(t)
	defer cleanup()

	uri := "file://" + filepath.Join(server.projectRoot, "lib/caller.ex")
	server.docs.Set(uri, `defmodule MyApp.PageController do
  use MyAppWeb, :controller

  assign_d
end`)

	items := completionAt(t, server, uri, 3, 10)
	if !hasCompletionItem(items, "assign_defaults") {
		t.Fatal("expected completion from the selected dispatch body")
	}

	server.docs.Set(uri, `defmodule MyApp.PageController do
  use MyAppWeb, :controller

  for
end`)
	items = completionAt(t, server, uri, 3, 5)
	if hasCompletionItem(items, "format_money") {
		t.Fatal("completion leaked from a different dispatch body")
	}
}

func TestDispatch_CompletionFollowsUnquotedHelperInTransitiveUse(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/shared_lib/router.ex", `defmodule SharedLib.Router do
  defmacro __using__(opts) do
    quote do
      unquote(prelude(opts))
    end
  end

  defp prelude(_opts) do
    quote do
      import SharedLib.Router
    end
  end

  defmacro pipeline(name, do: block), do: {name, block}
  defmacro plug(name, opts \\ []), do: {name, opts}
end
`)
	indexFile(t, server.store, server.projectRoot, "lib/my_app_web.ex", `defmodule MyAppWeb do
  def router do
    quote do
      use SharedLib.Router, helpers: false
    end
  end

  defmacro __using__(which) when is_atom(which), do: apply(__MODULE__, which, [])
end
`)

	uri := "file://" + filepath.Join(server.projectRoot, "lib/router.ex")
	server.docs.Set(uri, `defmodule MyApp.Router do
  use MyAppWeb, :router

  pipe
  plu
end`)

	if items := completionAt(t, server, uri, 3, 6); !hasCompletionItem(items, "pipeline") {
		t.Fatal("expected pipeline completion imported by the unquoted helper")
	}
	if items := completionAt(t, server, uri, 4, 5); !hasCompletionItem(items, "plug") {
		t.Fatal("expected plug completion imported by the unquoted helper")
	}
}

func TestDispatch_MergesAliasesFromSelectedBody(t *testing.T) {
	server, cleanup := setupDispatchServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/router_helpers.ex", `defmodule MyApp.Router.Helpers do
  def page_path(conn, action), do: {conn, action}
end`)
	indexFile(t, server.store, server.projectRoot, "lib/aliased_web.ex", `defmodule MyApp.AliasedWeb do
  def controller do
    quote do
      alias MyApp.Router.Helpers, as: Routes
    end
  end

  defmacro __using__(which) when is_atom(which), do: apply(__MODULE__, which, [])
end`)

	src := `defmodule MyApp.PageController do
  use MyApp.AliasedWeb, :controller

  def index(conn), do: Routes.page_path(conn, :index)
end`
	if got := callerDefinition(t, server, src, 3, 31); len(got) == 0 {
		t.Fatal("expected alias injected by selected dispatch body to resolve")
	}
}

func TestDispatch_FollowsNestedDispatchOnSameModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/nested_web.ex", `defmodule MyApp.NestedWeb do
  def controller do
    quote do
      import MyApp.ControllerHelpers
    end
  end

  def api_controller do
    quote do
      use MyApp.NestedWeb, :controller
    end
  end

  defmacro __using__(which) when is_atom(which), do: apply(__MODULE__, which, [])
end`)
	indexFile(t, server.store, server.projectRoot, "lib/controller_helpers.ex", controllerHelpersSrc)

	src := `defmodule MyApp.APIController do
  use MyApp.NestedWeb, :api_controller

  def index(conn), do: assign_defaults(conn)
end`
	if got := callerDefinition(t, server, src, 3, 23); len(got) == 0 {
		t.Fatal("expected nested use to retain its dispatch atom")
	}
}

func TestDispatch_FollowsQuotedLocalHelper(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/composed_web.ex", `defmodule MyApp.ComposedWeb do
  def controller do
    quote do
      unquote(shared_helpers())
    end
  end

  defp shared_helpers do
    quote location: :keep do
      import MyApp.ControllerHelpers
    end
  end

  defmacro __using__(which) when is_atom(which), do: apply(__MODULE__, which, [])
end`)
	indexFile(t, server.store, server.projectRoot, "lib/controller_helpers.ex", controllerHelpersSrc)

	src := `defmodule MyApp.PageController do
  use MyApp.ComposedWeb, :controller

  def index(conn), do: assign_defaults(conn)
end`
	if got := callerDefinition(t, server, src, 3, 23); len(got) == 0 {
		t.Fatal("expected dispatched quote to include its local quoted helper")
	}
}

func TestDispatch_DoesNotReadTargetsFromSiblingModule(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	indexFile(t, server.store, server.projectRoot, "lib/multiple.ex", `defmodule MyAppWeb do
  defmacro __using__(which) when is_atom(which), do: apply(__MODULE__, which, [])
end

defmodule SharedLib.OtherWeb do
  def controller do
    quote do
      import MyApp.ControllerHelpers
    end
  end
end`)
	indexFile(t, server.store, server.projectRoot, "lib/controller_helpers.ex", controllerHelpersSrc)

	src := `defmodule MyApp.PageController do
  use MyAppWeb, :controller

  def index(conn), do: assign_defaults(conn)
end`
	if got := callerDefinition(t, server, src, 3, 23); len(got) != 0 {
		t.Fatal("dispatch target from a sibling module leaked into MyAppWeb")
	}
}

func TestDispatch_OnlyProviderDeclarations(t *testing.T) {
	const dispatch = "  defmacro __using__(which), do: apply(__MODULE__, which, [])\n"
	const target = `  def worker do
    quote do
      import MyApp.Shared
    end
  end
`
	for _, tc := range []struct{ name, src string }{
		{"nested dispatcher", "  defmodule Inner do\n" + dispatch + "  end\n"},
		{"quoted dispatcher", "  defmacro build do\n    quote do\n" + dispatch + "    end\n  end\n"},
		{"apply in another function", "  defmacro __using__(which), do: which\n  defp call(which), do: apply(__MODULE__, which, [])\n"},
		{"apply inside quote", "  defmacro __using__(which) do\n    quote do\n      apply(__MODULE__, which, [])\n    end\n  end\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := newHelperSource("defmodule MyApp.Provider do\n" + tc.src + target + "end").parseDispatchBodies(); len(got) != 0 {
				t.Errorf("unexpected dispatch targets: %v", got)
			}
		})
	}
	t.Run("nested targets", func(t *testing.T) {
		src := "defmodule MyApp.Provider do\n" + dispatch + "  defmodule Inner do\n" +
			strings.Replace(target, "worker", "hidden", 1) + "  end\n" + target + "end"
		got := newHelperSource(src).parseDispatchBodies()
		if len(got) != 1 || got["worker"] == nil {
			t.Errorf("dispatch targets = %v, want only worker", got)
		}
	})
}
