package mcp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/remoteoss/dexter/internal/store"
)

const workspaceToolName = "dexter_workspace"

// ProjectParam is the project argument of every tool. A session whose root
// holds several projects (clones and worktrees of other repositories, see
// store.IsProjectContainer) has no index of its own, so each call names the
// project it asks about. In any session, a call can name another project.
type ProjectParam struct {
	Project string `json:"project,omitempty" jsonschema:"Project directory, or any file in it (absolute, or relative to the session root). Needed only when the session root is a folder of repositories, or to query another project."`
}

func (p ProjectParam) projectPath() string { return p.Project }

type projectPather interface{ projectPath() string }

// containerPather is an argument that names a project only in a session
// whose root holds several projects (the file of dexter_file_outline).
type containerPather interface{ containerPath() string }

// fileRewriter is an argument whose file the frontend replaces with an
// absolute path, when it found a relative one below a container's root.
type fileRewriter interface{ withFile(abs string) any }

// projectPathOf is the project that the arguments name, or "", and the file
// that names it only in a container session.
func projectPathOf(args any) (project, file string) {
	if p, ok := args.(projectPather); ok {
		project = strings.TrimSpace(p.projectPath())
	}
	if p, ok := args.(containerPather); ok {
		file = p.containerPath()
	}
	return project, file
}

// errContainerRoot is backendFor's answer for a session whose root holds
// several projects; callBackend turns it into a containerError.
var errContainerRoot = errors.New("the session's root holds several projects")

// containerScan is the result of store.ContainerProjects for one root.
type containerScan struct{ projects []string }

// containerEntry is a cached containerScan (nil for a root that is not a
// container) and when it was made.
type containerEntry struct {
	scan *containerScan
	at   time.Time
}

// containerTTL bounds how long a scan is used again: a clone that the user
// adds to the folder during a session shows up after it.
const containerTTL = 30 * time.Second

// isContainer reports whether root only holds other projects. The store
// caches its scan; the list of projects (containerOf), which costs more, is
// made only for the messages that show it.
func (f *Frontend) isContainer(root string) bool { return store.IsProjectContainer(root) }

func (f *Frontend) containerOf(root string) *containerScan {
	f.mu.Lock()
	e, ok := f.containers[root]
	f.mu.Unlock()
	if ok && time.Since(e.at) < containerTTL {
		return e.scan
	}
	var scan *containerScan
	if projects, isContainer := store.ContainerProjects(root); isContainer && len(projects) > 0 {
		scan = &containerScan{projects: projects}
	}
	f.mu.Lock()
	if f.containers != nil {
		f.containers[root] = containerEntry{scan: scan, at: time.Now()}
	}
	f.mu.Unlock()
	return scan
}

// callBackend returns the Backend for one tool call, and a note to put before
// its answer. With no project, it is the session's Backend. A session whose
// root is a container uses its only indexed project, and says so; with no
// such project, the call fails with the list of projects. A project path goes
// to the project that holds it, also when the session's root was refused (the
// home directory, or a directory that is not a project).
//
// file is the containerPath of the arguments: a file path that, in a container
// session, names the project that holds it. When a relative file was found
// below the container's root, absFile is that file as an absolute path, which
// the call sends in place of the relative one: the daemon of the project
// would read it relative to the project.
func (f *Frontend) callBackend(ctx context.Context, ss *mcp.ServerSession, project, file string) (b Backend, note, absFile string, err error) {
	b, err = f.backendFor(ctx, ss)
	isContainer := errors.Is(err, errContainerRoot)
	refused := false
	if err != nil && !isContainer {
		if project == "" || errors.Is(err, errClosed) || ctx.Err() != nil {
			return nil, "", "", refusedRootError(err)
		}
		refused = true
	}
	base := f.sessionRoot(ss)
	if refused {
		// Relative to the root that was refused, which the agent sees as its
		// session's root.
		var npe *store.NotProjectError
		if errors.As(err, &npe) {
			base = npe.Dir
		}
	}
	if project == "" && isContainer && file != "" {
		path := file
		if !filepath.IsAbs(path) {
			path = filepath.Join(base, path)
			if _, statErr := os.Stat(path); statErr != nil {
				// Not below the container's root: a path relative to the
				// project that answers.
				path = ""
			} else {
				absFile = path
			}
		}
		project = path
	}
	if project == "" {
		if !isContainer {
			return b, "", "", nil
		}
		ce := f.newContainerError(base)
		if len(ce.indexed) != 1 {
			return nil, "", "", ce
		}
		only := ce.indexed[0]
		pb, err := f.projectBackend(ss, only)
		if err != nil {
			return nil, "", "", err
		}
		name := only
		if rel, relErr := filepath.Rel(ce.root, only); relErr == nil {
			name = rel
		}
		return pb, fmt.Sprintf("Note: answered from project %q (the only indexed one). Pass project for another.", name), "", nil
	}

	path := project
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	path = filepath.Clean(path)
	info, statErr := os.Stat(path)
	if statErr != nil {
		return nil, "", "", fmt.Errorf("project %q does not exist (%s). Pass a directory that dexter_workspace lists, or any file in it", project, path)
	}
	dir := path
	if !info.IsDir() {
		dir = filepath.Dir(path)
	}
	// Below the session's root, the project is the one that the editor's
	// proxy gives (store.NestedProject), else the session's root. Elsewhere,
	// and in a session whose root was refused, it is found as for any root.
	// Both paths are compared in their canonical spelling, so /tmp and
	// /private/tmp, or other letter case, give the same project.
	canonBase, canonDir := connKey(base), connKey(dir)
	var root string
	if refused {
		if root, err = f.resolve(dir); err != nil {
			return nil, "", "", projectError(project, err)
		}
	} else if nested := store.NestedProject(canonDir, canonBase, isContainer); nested != "" {
		// In the session root's spelling, as the answers use it.
		root = nested
		if rel, relErr := filepath.Rel(canonBase, nested); relErr == nil {
			root = filepath.Join(base, rel)
		}
	} else if rel, relErr := filepath.Rel(canonBase, canonDir); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		root = base
	} else if root, err = f.resolve(dir); err != nil {
		return nil, "", "", projectError(project, err)
	}
	if !refused && !isContainer && (root == base || store.SameDir(root, base)) {
		return b, "", absFile, nil
	}
	if f.isContainer(root) {
		return nil, "", "", f.newContainerError(root)
	}
	pb, err := f.projectBackend(ss, root)
	return pb, "", absFile, err
}

// refusedRootError adds the next step to a session root that was refused for
// a call without a project.
func refusedRootError(err error) error {
	var npe *store.NotProjectError
	if !errors.As(err, &npe) {
		return err
	}
	return fmt.Errorf("%w. Pass project with the path of an Elixir project (a directory with mix.exs or .git)", err)
}

// projectError is the answer for a project argument that is not a project.
func projectError(project string, err error) error {
	var npe *store.NotProjectError
	if errors.As(err, &npe) {
		if npe.Home {
			return fmt.Errorf("project %q is the home directory, not an Elixir project. Pass the directory of a project (with mix.exs or .git), or any file in it", project)
		}
		return fmt.Errorf("project %q does not look like an Elixir project: no mix.exs or .git in %s or above. Pass the directory of a project, or any file in it", project, npe.Dir)
	}
	return fmt.Errorf("project %q: %w", project, err)
}

// connKey is the key of root's connection: the folder in its canonical
// spelling, so that a symlink or other letter case shares one connection
// (a second connection in another spelling would fail the daemon's root
// check). A folder that does not exist keys as written.
func connKey(root string) string {
	if c := store.CanonicalDir(root); c != "" {
		return c
	}
	return root
}

// sessionRoot is the root that backendFor bound the session to.
func (f *Frontend) sessionRoot(ss *mcp.ServerSession) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.sessions[ss]; ok && !st.refused {
		return st.root
	}
	return f.cfg.Root
}

// projectBackend returns the Backend of root for the session, which then
// holds one user of its connection until it ends.
func (f *Frontend) projectBackend(ss *mcp.ServerSession, root string) (Backend, error) {
	key := connKey(root)
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil, errClosed
	}
	st, ok := f.sessions[ss]
	if !ok {
		// The session's root was refused, so the session has no state yet:
		// it gets one with no root, which only holds its project
		// connections. Its next call negotiates the root again.
		st = &sessionState{refused: true, dirty: true}
		f.sessions[ss] = st
		go func() {
			_ = ss.Wait()
			f.detach(ss)
		}()
	}
	if !st.container && !st.refused && st.key == key {
		b := f.conns[key].backend
		f.mu.Unlock()
		return b, nil
	}
	c, exists := f.conns[key]
	if !exists {
		c = &workspaceConn{backend: f.cfg.Connect(root)}
		f.conns[key] = c
	}
	if !st.projects[key] {
		if st.projects == nil {
			st.projects = make(map[string]bool)
		}
		st.projects[key] = true
		c.users++
	}
	f.mu.Unlock()
	if !exists {
		log.Printf("MCP session project: %s (log: %s)", root, daemonLogOf(root))
		if w, ok := c.backend.(warmer); ok && store.NonProjectRootError(root) == nil {
			go w.warm(context.Background())
		}
	}
	return c.backend, nil
}

// maxListedProjects bounds the projects that a container error lists.
const maxListedProjects = 40

// containerError is the answer to a call without a project in a session
// whose root holds several projects.
type containerError struct {
	root      string
	indexed   []string // the projects that have a Dexter index
	unindexed []string
}

// newContainerError lists the projects of the container root, each with
// whether it has an index now (one stat each).
func (f *Frontend) newContainerError(root string) *containerError {
	e := &containerError{root: root}
	scan := f.containerOf(root)
	if scan == nil {
		return e
	}
	for _, p := range scan.projects {
		if store.HasIndex(p) {
			e.indexed = append(e.indexed, p)
		} else {
			e.unindexed = append(e.unindexed, p)
		}
	}
	return e
}

func (e *containerError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s is not one Elixir project: it holds %d projects (clones and worktrees). Pass project with the directory of the project you work in, or any file in it, for example project: %q.", e.root, len(e.indexed)+len(e.unindexed), e.example())
	e.list(&b)
	return b.String()
}

// overview is the dexter_workspace answer for the container.
func (e *containerError) overview() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Workspace root: %s\nThis directory holds %d Elixir projects (clones and worktrees of other repositories), and has no index of its own. Every tool takes a project argument: the directory of the project you work in, or any file in it, for example project: %q. Call dexter_workspace with a project for its overview.", e.root, len(e.indexed)+len(e.unindexed), e.example())
	e.list(&b)
	return b.String()
}

func (e *containerError) example() string {
	all := append(append([]string(nil), e.indexed...), e.unindexed...)
	if len(all) == 0 {
		return e.root
	}
	if rel, err := filepath.Rel(e.root, all[0]); err == nil {
		return rel
	}
	return all[0]
}

func (e *containerError) list(b *strings.Builder) {
	n := 0
	write := func(title string, paths []string) {
		if len(paths) == 0 || n >= maxListedProjects {
			return
		}
		fmt.Fprintf(b, "\n\n%s:", title)
		for _, p := range paths {
			if n >= maxListedProjects {
				fmt.Fprintf(b, "\n- ... and %d more", len(e.indexed)+len(e.unindexed)-n)
				return
			}
			rel, err := filepath.Rel(e.root, p)
			if err != nil {
				rel = p
			}
			fmt.Fprintf(b, "\n- %s", rel)
			n++
		}
	}
	write("Projects with a Dexter index", e.indexed)
	write("Projects without an index (the first call that names one indexes it, which can take a minute on a large project)", e.unindexed)
}
