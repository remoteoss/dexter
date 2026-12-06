package mcp

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// containerDir lays out a folder that holds other repositories: a clone of a
// monorepo and two worktrees of it. The folder is a repository itself, with
// no Mix project of its own.
func containerDir(t *testing.T) (root, clone, featureA, featureB string) {
	t.Helper()
	root = t.TempDir()
	clone = filepath.Join(root, "shop")
	featureA = filepath.Join(root, "shop-worktrees", "feature-a")
	featureB = filepath.Join(root, "shop-worktrees", "feature-b")
	for _, d := range []string{filepath.Join(root, ".git"), filepath.Join(clone, ".git")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{clone, featureA, featureB} {
		writeSource(t, d, "apps/shop/mix.exs", "defmodule Shop.MixProject do\nend\n")
		writeSource(t, d, "apps/shop/lib/shop.ex", "defmodule Shop do\nend\n")
	}
	for _, d := range []string{featureA, featureB} {
		writeSource(t, d, ".git", "gitdir: "+filepath.Join(clone, ".git", "worktrees", filepath.Base(d))+"\n")
	}
	return root, clone, featureA, featureB
}

func markIndexed(t *testing.T, project string) {
	t.Helper()
	writeSource(t, project, ".dexter/dexter.db", "")
}

// A session started in a folder of repositories connects to no daemon for
// the folder, and a call without a project lists the projects.
func TestContainerSession_NoBackendAndListsProjects(t *testing.T) {
	e := setupNegotiation(t)
	root, _, _, _ := containerDir(t)
	cs, _ := e.connect(nil, fileURI(root))

	out, ok := toolText(t, cs, "dexter_definition", map[string]any{"module": "Shop"})
	if ok {
		t.Fatalf("a call without a project succeeded in a container session: %s", out)
	}
	wantContains(t, out, "holds 3 projects")
	wantContains(t, out, "Pass project")
	wantContains(t, out, filepath.Join("shop-worktrees", "feature-a"))
	if n := e.connCount(); n != 0 {
		t.Errorf("%d daemon connections for a container session, want 0", n)
	}

	// The overview lists the projects instead of failing.
	overview := mustTool(t, cs, "dexter_workspace", nil)
	wantContains(t, overview, "holds 3 Elixir projects")
}

// A call names its project with any file or directory in it, absolute or
// relative to the session's root.
func TestContainerSession_ProjectArgumentRoutesTheCall(t *testing.T) {
	e := setupNegotiation(t)
	root, clone, featureA, featureB := containerDir(t)
	cs, _ := e.connect(nil, fileURI(root))

	wantContains(t, mustTool(t, cs, "dexter_definition", map[string]any{"module": "Shop", "project": featureA}), "root="+featureA)
	wantContains(t, mustTool(t, cs, "dexter_definition", map[string]any{"module": "Shop", "project": "shop-worktrees/feature-b/apps/shop/lib/shop.ex"}), "root="+featureB)
	wantContains(t, mustTool(t, cs, "dexter_search", map[string]any{"query": "Shop", "project": "shop"}), "root="+clone)
	// The file of dexter_file_outline names its project.
	wantContains(t, mustTool(t, cs, "dexter_file_outline", map[string]any{"file": filepath.Join(featureB, "apps/shop/lib/shop.ex")}), "root="+featureB)

	if n := e.connCount(); n != 3 {
		t.Errorf("%d daemon connections, want 3 (one for each project)", n)
	}
	// The same project again shares its connection.
	mustTool(t, cs, "dexter_references", map[string]any{"module": "Shop", "project": featureA})
	if got := len(e.backendsFor(featureA)); got != 1 {
		t.Errorf("%d connections for feature-a, want 1", got)
	}

	// The session's end releases every project connection.
	_ = cs.Close()
	eventually(t, "the project connections close", func() bool { return e.connCount() == 0 })
}

// When one project in the folder has an index, a call without a project
// answers from it and says so.
func TestContainerSession_OnlyIndexedProjectAnswers(t *testing.T) {
	e := setupNegotiation(t)
	root, _, featureA, _ := containerDir(t)
	markIndexed(t, featureA)
	cs, _ := e.connect(nil, fileURI(root))

	out := mustTool(t, cs, "dexter_definition", map[string]any{"module": "Shop"})
	wantContains(t, out, "root="+featureA)
	wantContains(t, out, `Note: answered from project "shop-worktrees/feature-a" (the only indexed one). Pass project for another.`)
}

// A monorepo with a worktree inside it is one project: no change.
func TestProjectSession_MonorepoWithNestedWorktreeIsUnchanged(t *testing.T) {
	e := setupNegotiation(t)
	root, uri := projectDir(t)
	writeSource(t, root, "apps/shop/mix.exs", "defmodule Shop.MixProject do\nend\n")
	nested := filepath.Join(root, ".agents", "worktrees", "a1")
	writeSource(t, nested, ".git", "gitdir: "+filepath.Join(root, ".git", "worktrees", "a1")+"\n")
	writeSource(t, nested, "apps/shop/mix.exs", "defmodule Shop.MixProject do\nend\n")
	cs, _ := e.connect(nil, uri)

	out := mustTool(t, cs, "dexter_definition", map[string]any{"module": "Shop"})
	wantContains(t, out, "root="+root)
	// The nested worktree is its own project when a call names it.
	wantContains(t, mustTool(t, cs, "dexter_definition", map[string]any{"module": "Shop", "project": nested}), "root="+nested)
}

// An index left in the folder of projects, or in a sub-project of a
// monorepo, does not make that folder the project of a path: the nearest
// clone or worktree is.
func TestContainerSession_LeftoverIndexDoesNotCaptureAProject(t *testing.T) {
	e := setupNegotiation(t)
	root, clone, _, _ := containerDir(t)
	markIndexed(t, root)
	markIndexed(t, filepath.Join(clone, "apps", "shop"))
	cs, _ := e.connect(nil, fileURI(root))

	wantContains(t, mustTool(t, cs, "dexter_definition", map[string]any{"module": "Shop", "project": filepath.Join(clone, "apps/shop/lib/shop.ex")}), "root="+clone)
}

// A project argument that names a folder that is not a project, or a folder
// of projects, fails with no daemon: MCP has no -y, and an index there would
// read every file below it.
func TestProjectArgument_NotAProjectStartsNoDaemon(t *testing.T) {
	e := setupNegotiation(t)
	_, uri := projectDir(t)
	cs, _ := e.connect(nil, uri)

	loose := t.TempDir()
	writeSource(t, loose, "notes/a.ex", "defmodule Loose do\nend\n")
	out, ok := toolText(t, cs, "dexter_definition", map[string]any{"module": "Loose", "project": filepath.Join(loose, "notes")})
	if ok {
		t.Fatalf("a call for a folder that is not a project succeeded: %s", out)
	}
	wantContains(t, out, "does not look like an Elixir project")

	container, _, _, _ := containerDir(t)
	out, ok = toolText(t, cs, "dexter_search", map[string]any{"query": "Shop", "project": container})
	if ok {
		t.Fatalf("a call for a folder of projects succeeded: %s", out)
	}
	wantContains(t, out, "holds 3 projects")

	for _, dir := range []string{loose, filepath.Join(loose, "notes"), container} {
		if n := len(e.backendsFor(dir)); n != 0 {
			t.Errorf("%d daemon connections for %s, want 0", n, dir)
		}
	}
}

// A project named through a symlink shares the connection of the project in
// its own spelling: a second connection would fail the daemon's root check.
func TestProjectArgument_SymlinkSharesTheConnection(t *testing.T) {
	e := setupNegotiation(t)
	root, _, featureA, _ := containerDir(t)
	link := filepath.Join(t.TempDir(), "feature-link")
	if err := os.Symlink(featureA, link); err != nil {
		t.Fatal(err)
	}
	cs, _ := e.connect(nil, fileURI(root))

	wantContains(t, mustTool(t, cs, "dexter_definition", map[string]any{"module": "Shop", "project": featureA}), "root="+featureA)
	wantContains(t, mustTool(t, cs, "dexter_definition", map[string]any{"module": "Shop", "project": link}), "root="+featureA)
	if n := e.connCount(); n != 1 {
		t.Errorf("%d daemon connections, want 1 (the symlink is the same project)", n)
	}
}

// A project path in another spelling of the session root (/private/var for
// /var on macOS) gives the same project as the session's spelling: the
// repository, not an index in one of its apps.
func TestProjectArgument_OtherSpellingOfTheSessionRoot(t *testing.T) {
	e := setupNegotiation(t)
	root, clone, _, _ := containerDir(t)
	markIndexed(t, filepath.Join(clone, "apps", "shop"))
	resolved, err := filepath.EvalSymlinks(filepath.Join(clone, "apps", "shop"))
	if err != nil {
		t.Fatal(err)
	}
	cs, _ := e.connect(nil, fileURI(root))
	wantContains(t, mustTool(t, cs, "dexter_definition", map[string]any{"module": "Shop", "project": filepath.Join(clone, "apps", "shop")}), "root="+clone)
	wantContains(t, mustTool(t, cs, "dexter_definition", map[string]any{"module": "Shop", "project": resolved}), "root="+clone)
}

// A session whose root is refused (not a project, or the home directory)
// still answers a call that names a project: the project argument selects a
// checkout in any session. A call without one gets the next step.
func TestRefusedSessionRoot_ProjectArgumentWorks(t *testing.T) {
	e := setupNegotiation(t)
	loose := t.TempDir() // no mix.exs or .git
	writeSource(t, loose, "app/mix.exs", "defmodule App.MixProject do\nend\n")
	cs, _ := e.connect(nil, fileURI(loose))

	out, ok := toolText(t, cs, "dexter_search", map[string]any{"query": "x"})
	if ok {
		t.Fatalf("a call without a project succeeded in a refused session: %s", out)
	}
	wantContains(t, out, "does not look like an Elixir project", "Pass project with the path of an Elixir project (a directory with mix.exs or .git)")

	project, _ := projectDir(t)
	wantContains(t, mustTool(t, cs, "dexter_search", map[string]any{"query": "x", "project": project}), "root="+project)
	// A relative project starts at the refused root.
	wantContains(t, mustTool(t, cs, "dexter_definition", map[string]any{"module": "App", "project": "app"}), "root="+filepath.Join(loose, "app"))
	// A project argument that is not a project is still refused.
	out, ok = toolText(t, cs, "dexter_search", map[string]any{"query": "x", "project": loose})
	if ok {
		t.Fatalf("a project that is not one succeeded: %s", out)
	}
	wantContains(t, out, "does not look like an Elixir project")

	if n := e.connCount(); n != 2 {
		t.Errorf("%d daemon connections, want 2", n)
	}
	_ = cs.Close()
	eventually(t, "the project connections close", func() bool { return e.connCount() == 0 })
}

// A refused root is remembered until the client's roots change, so a session
// that names a project in each call does not ask the client for its roots
// and resolve them again at every call.
func TestRefusedRootIsRememberedUntilRootsChange(t *testing.T) {
	loose := t.TempDir() // no mix.exs or .git
	var resolves atomic.Int32
	e := setupNegotiationWith(t, Config{Root: t.TempDir(), ResolveRoot: func(dir string) (string, error) {
		if dir == loose {
			resolves.Add(1)
		}
		return defaultResolveRoot(dir)
	}})
	cs, client := e.connect(nil, fileURI(loose))
	project, projectURI := projectDir(t)
	for i := 0; i < 3; i++ {
		wantContains(t, mustTool(t, cs, "dexter_search", map[string]any{"query": "x", "project": project}), "root="+project)
	}
	if _, ok := toolText(t, cs, "dexter_search", map[string]any{"query": "x"}); ok {
		t.Fatal("a call without a project succeeded in a refused session")
	}
	if n := resolves.Load(); n != 1 {
		t.Errorf("the refused root was resolved %d times, want 1", n)
	}

	// New roots: the session negotiates again and gets the new project.
	client.RemoveRoots(fileURI(loose))
	client.AddRoots(&mcp.Root{URI: projectURI})
	eventually(t, "the session uses its new root", func() bool {
		out, ok := toolText(t, cs, "dexter_search", map[string]any{"query": "x"})
		return ok && strings.Contains(out, "root="+project)
	})
}

// A refusal ends by itself after refusalTTL: a client root that does not
// exist yet is resolved again when it is made, with no roots change (and a
// roots change that came before the refusal was stored cannot pin it).
func TestRefusedRootIsResolvedAgainAfterTheTTL(t *testing.T) {
	old := refusalTTL
	refusalTTL = 50 * time.Millisecond
	t.Cleanup(func() { refusalTTL = old })
	e := setupNegotiation(t)
	later := filepath.Join(t.TempDir(), "later")
	cs, _ := e.connect(nil, fileURI(later))
	if out, ok := toolText(t, cs, "dexter_search", map[string]any{"query": "x"}); ok {
		t.Fatalf("a root that does not exist was not refused: %s", out)
	}
	if err := os.MkdirAll(filepath.Join(later, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the session uses the root once it exists", func() bool {
		out, ok := toolText(t, cs, "dexter_search", map[string]any{"query": "x"})
		return ok && strings.Contains(out, "root="+later)
	})
}

// The same for a launch directory that is refused when the client gives no
// roots.
func TestRefusedFallbackRoot_ProjectArgumentWorks(t *testing.T) {
	e := setupNegotiationWith(t, Config{Root: t.TempDir(), FallbackErr: errors.New("refusing to use the launch directory")})
	cs, _ := e.connect(&mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
	project, _ := projectDir(t)
	wantContains(t, mustTool(t, cs, "dexter_search", map[string]any{"query": "x", "project": project}), "root="+project)
	// The session's root is negotiated again at each call: still refused.
	out, ok := toolText(t, cs, "dexter_search", map[string]any{"query": "x"})
	if ok || !strings.Contains(out, "refusing to use the launch directory") {
		t.Fatalf("session without roots was not refused: %s", out)
	}
}

// A project argument that does not exist names the path that was tried.
func TestProjectArgument_MissingSaysSo(t *testing.T) {
	e := setupNegotiation(t)
	root, uri := projectDir(t)
	cs, _ := e.connect(nil, uri)
	out, ok := toolText(t, cs, "dexter_search", map[string]any{"query": "x", "project": "nope"})
	if ok {
		t.Fatalf("a missing project succeeded: %s", out)
	}
	wantContains(t, out, `project "nope" does not exist (`+filepath.Join(root, "nope")+`). Pass a directory that dexter_workspace lists`)
	wantNotContains(t, out, "stat ")
}

// In a folder of repositories, a relative file of dexter_file_outline starts
// at the folder (as the project argument does), so it finds its project, and
// the project's daemon gets it as an absolute path. A path relative to the
// only indexed project still goes to that project.
func TestContainerSession_RelativeFileOutline(t *testing.T) {
	e := setupNegotiation(t)
	root, _, featureA, featureB := containerDir(t)
	markIndexed(t, featureA)
	cs, _ := e.connect(nil, fileURI(root))

	rel := filepath.Join("shop-worktrees", "feature-b", "apps", "shop", "lib", "shop.ex")
	wantContains(t, mustTool(t, cs, "dexter_file_outline", map[string]any{"file": rel}), "root="+featureB)
	var sent FileOutlineParams
	if err := json.Unmarshal(e.backendsFor(featureB)[0].args(), &sent); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, rel); sent.File != want {
		t.Errorf("the daemon got file %q, want %q", sent.File, want)
	}

	out := mustTool(t, cs, "dexter_file_outline", map[string]any{"file": "apps/shop/lib/shop.ex"})
	wantContains(t, out, "root="+featureA)
	if err := json.Unmarshal(e.backendsFor(featureA)[0].args(), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.File != "apps/shop/lib/shop.ex" {
		t.Errorf("the daemon got file %q, want the project-relative path", sent.File)
	}
}
