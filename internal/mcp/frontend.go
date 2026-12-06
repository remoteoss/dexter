package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/remoteoss/dexter/internal/store"
	"github.com/remoteoss/dexter/internal/version"
)

var errClosed = errors.New("the MCP server is shutting down")

// errRootsChanged is the error of a call whose workspace connection closed
// because the client's roots changed to another project.
var errRootsChanged = errors.New("the MCP client's workspace roots changed during the call, so the call ended; retry it")

// retirer is a Backend that can close with the error its calls in flight get.
type retirer interface {
	retire(reason error) error
}

// Config configures a Frontend.
type Config struct {
	// Root is the workspace root for sessions that give no usable MCP root.
	// With Fixed it is the root of every session.
	Root  string
	Fixed bool
	// FallbackErr, when set, refuses sessions that give no usable MCP root
	// instead of using Root.
	FallbackErr error

	// ResolveRoot finds the project root for a directory that a client gives
	// as an MCP root. It must resolve the way the CLI and the editor do, so
	// that every frontend attaches to the same daemon. Nil uses the store's
	// marker search.
	ResolveRoot func(dir string) (string, error)

	// Connect returns the Backend for a resolved root. Nil connects to the
	// shared workspace daemon. Tests replace it.
	Connect func(root string) Backend
}

// Frontend is the MCP side of `dexter mcp`. It owns no workspace state: each
// session's root is negotiated through MCP roots (or fixed), and every tool
// call goes to the Backend of that root, normally the shared workspace daemon.
// Sessions whose roots resolve to the same project share one Backend.
type Frontend struct {
	cfg Config

	mu     sync.Mutex
	closed bool
	// conns holds one connection for each project, keyed by connKey: two
	// spellings of one folder (a symlink, other letter case) share one.
	conns    map[string]*workspaceConn
	sessions map[*mcp.ServerSession]*sessionState
	// containers caches store.ContainerProjects for each resolved root: nil
	// for a root that is a project.
	containers map[string]containerEntry
}

type workspaceConn struct {
	backend Backend
	users   int
}

type sessionState struct {
	root  string
	key   string // connKey(root)
	dirty bool   // the client's roots changed; resolve again on the next call
	// container is true when root only holds other projects: the session
	// has no Backend of its own (see store.IsProjectContainer).
	container bool
	// refused is true when the session's root was refused: the session has
	// no root and no Backend of its own, only the projects that its calls
	// named. refusedErr is the refusal, which the calls get for refusalTTL
	// after refusedAt, or until the client's roots change (dirty): asking
	// the client again at every call would add its round trip to each call
	// that names a project. The time limit lets a refusal end without a roots
	// change (a root directory that is made later), and covers a roots change
	// that arrived before the refusal was stored.
	refused    bool
	refusedErr error
	refusedAt  time.Time
	// projects are the connKeys of the other roots that the session's calls
	// named with the project argument; each holds one user of its
	// connection.
	projects map[string]bool
}

// NewFrontend returns a Frontend for cfg.
func NewFrontend(cfg Config) *Frontend {
	if cfg.Connect == nil {
		cfg.Connect = DaemonBackend
	}
	return &Frontend{
		cfg:        cfg,
		conns:      make(map[string]*workspaceConn),
		sessions:   make(map[*mcp.ServerSession]*sessionState),
		containers: make(map[string]containerEntry),
	}
}

// backendFor returns the Backend of the session's workspace, negotiating the
// root first when the session is new or its roots changed.
func (f *Frontend) backendFor(ctx context.Context, ss *mcp.ServerSession) (Backend, error) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil, errClosed
	}
	if st, ok := f.sessions[ss]; ok && !st.dirty && (!st.refused || (st.refusedErr != nil && time.Since(st.refusedAt) < refusalTTL)) {
		if st.refused {
			err := st.refusedErr
			f.mu.Unlock()
			return nil, err
		}
		if st.container {
			f.mu.Unlock()
			return nil, errContainerRoot
		}
		b := f.conns[st.key].backend
		f.mu.Unlock()
		return b, nil
	}
	f.mu.Unlock()

	// Outside the lock: ListRoots waits on the client.
	root, source, err := f.rootFor(ctx, ss)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, errListingRoots) {
			f.rememberRefusal(ss, err)
		}
		return nil, err
	}
	container := f.isContainer(root)
	key := connKey(root)

	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil, errClosed
	}
	st, bound := f.sessions[ss]
	if bound && !st.refused && st.key == key {
		st.dirty = false
		if st.container {
			f.mu.Unlock()
			return nil, errContainerRoot
		}
		b := f.conns[key].backend
		f.mu.Unlock()
		return b, nil
	}
	var orphan Backend
	var projects map[string]bool
	if bound {
		if !st.container && !st.refused {
			orphan = f.releaseLocked(st.key)
		}
		projects = st.projects
	}
	if container {
		// No daemon for a container: its index would copy the projects in
		// it. Calls name their project (see callBackend).
		f.sessions[ss] = &sessionState{root: root, key: key, container: true, projects: projects}
		f.mu.Unlock()
		log.Printf("MCP session workspace: %s (%s) holds several projects; calls name the project", root, source)
		if !bound {
			go func() {
				_ = ss.Wait()
				f.detach(ss)
			}()
		}
		if orphan != nil {
			closeBackend(orphan)
		}
		return nil, errContainerRoot
	}
	c, exists := f.conns[key]
	if !exists {
		c = &workspaceConn{backend: f.cfg.Connect(root)}
		f.conns[key] = c
	}
	c.users++
	f.sessions[ss] = &sessionState{root: root, key: key, projects: projects}
	f.mu.Unlock()

	log.Printf("MCP session workspace: %s (%s; log: %s)", root, source, daemonLogOf(root))
	if !bound {
		go func() {
			_ = ss.Wait()
			f.detach(ss)
		}()
	}
	if orphan != nil {
		if r, ok := orphan.(retirer); ok {
			if err := r.retire(errRootsChanged); err != nil {
				log.Printf("MCP: closing workspace connection: %v", err)
			}
		} else {
			closeBackend(orphan)
		}
	}
	// Warm only a project: a root that the user gave explicitly but that is
	// not one starts its daemon at the first tool call, not before.
	if w, ok := c.backend.(warmer); ok && !exists && store.NonProjectRootError(root) == nil {
		go w.warm(context.WithoutCancel(ctx))
	}
	return c.backend, nil
}

// rootFor resolves the workspace root of a session.
func (f *Frontend) rootFor(ctx context.Context, ss *mcp.ServerSession) (root, source string, err error) {
	if f.cfg.Fixed {
		return f.cfg.Root, "command line", nil
	}
	root, ok, err := negotiatedRoot(ctx, ss, f.resolve)
	if err != nil {
		return "", "", err
	}
	if !ok {
		if f.cfg.FallbackErr != nil {
			return "", "", f.cfg.FallbackErr
		}
		return f.cfg.Root, "fallback", nil
	}
	return root, "client roots", nil
}

func (f *Frontend) resolve(dir string) (string, error) {
	if f.cfg.ResolveRoot != nil {
		return f.cfg.ResolveRoot(dir)
	}
	return defaultResolveRoot(dir)
}

// releaseLocked drops one user of the connection key and returns its Backend
// when no session uses it any more. The caller closes it outside the lock.
func (f *Frontend) releaseLocked(key string) Backend {
	c, ok := f.conns[key]
	if !ok {
		return nil
	}
	c.users--
	if c.users > 0 {
		return nil
	}
	delete(f.conns, key)
	return c.backend
}

// detach drops a closed session, and closes its workspace connection when no
// other session uses it.
func (f *Frontend) detach(ss *mcp.ServerSession) {
	f.mu.Lock()
	var orphan Backend
	var orphans []Backend
	if st, ok := f.sessions[ss]; ok {
		delete(f.sessions, ss)
		if !st.container && !st.refused {
			orphan = f.releaseLocked(st.key)
		}
		for key := range st.projects {
			if b := f.releaseLocked(key); b != nil {
				orphans = append(orphans, b)
			}
		}
	}
	f.mu.Unlock()
	if orphan != nil {
		closeBackend(orphan)
	}
	for _, b := range orphans {
		closeBackend(b)
	}
}

func closeBackend(b Backend) {
	if err := b.Close(); err != nil {
		log.Printf("MCP: closing workspace connection: %v", err)
	}
}

// rememberRefusal keeps a refused root for the session until its roots
// change. A session bound to a root keeps it: that case negotiates again.
func (f *Frontend) rememberRefusal(ss *mcp.ServerSession, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	st, ok := f.sessions[ss]
	if ok && !st.refused {
		return
	}
	if !ok {
		st = &sessionState{refused: true}
		f.sessions[ss] = st
		go func() {
			_ = ss.Wait()
			f.detach(ss)
		}()
	}
	st.refusedErr = err
	st.refusedAt = time.Now()
	st.dirty = false
}

// refusalTTL is how long a session keeps a refused root (see sessionState).
var refusalTTL = 5 * time.Second

// onInitialized starts the new session's workspace, so the index is already
// building at the first tool call. Failures show at that first call, which
// negotiates again with its own context.
func (f *Frontend) onInitialized(ctx context.Context, req *mcp.InitializedRequest) {
	_, _ = f.backendFor(ctx, req.Session)
}

// onRootsChanged marks the session for a new negotiation. It happens at the
// session's next tool call, whose request context reaches the client on every
// transport. Roots that still resolve to the same project keep the workspace.
func (f *Frontend) onRootsChanged(_ context.Context, req *mcp.RootsListChangedRequest) {
	f.mu.Lock()
	if st, ok := f.sessions[req.Session]; ok {
		st.dirty = true
	}
	f.mu.Unlock()
}

// Close closes every workspace connection. The daemons stay up for their
// other clients, and stop on their idle timeout.
func (f *Frontend) Close() {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	conns := f.conns
	f.conns = nil
	f.sessions = nil
	f.mu.Unlock()
	for _, c := range conns {
		closeBackend(c.backend)
	}
}

// addTool declares one tool on srv. Its handler sends the typed arguments to
// the Backend of the session's workspace.
func addTool[In any](srv *mcp.Server, f *Frontend, t mcp.Tool) {
	mcp.AddTool(srv, &t, func(ctx context.Context, req *mcp.CallToolRequest, args In) (*mcp.CallToolResult, any, error) {
		project, file := projectPathOf(args)
		b, note, absFile, err := f.callBackend(ctx, req.Session, project, file)
		var ce *containerError
		if errors.As(err, &ce) && t.Name == workspaceToolName {
			// The overview of a container is its list of projects.
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: ce.overview()}}}, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		var sent any = args
		if absFile != "" {
			if r, ok := sent.(fileRewriter); ok {
				sent = r.withFile(absFile)
			}
		}
		raw, err := json.Marshal(sent)
		if err != nil {
			return nil, nil, err
		}
		text, err := b.CallTool(ctx, t.Name, raw)
		if err != nil {
			return nil, nil, err
		}
		if note != "" {
			text = note + "\n\n" + text
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
	})
}

// NewServer returns an MCP protocol server with all dexter tools declared.
func NewServer(f *Frontend) *mcp.Server {
	opts := &mcp.ServerOptions{Instructions: Instructions, InitializedHandler: f.onInitialized}
	if !f.cfg.Fixed {
		opts.RootsListChangedHandler = f.onRootsChanged
	}
	srv := mcp.NewServer(
		&mcp.Implementation{Name: "dexter", Title: "Dexter Elixir language tools", Version: version.Version},
		opts,
	)
	for _, spec := range toolSpecs() {
		spec.register(srv, f, spec.tool)
	}
	return srv
}
