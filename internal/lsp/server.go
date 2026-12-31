package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
	"go.uber.org/zap"

	"github.com/remoteoss/dexter/internal/beam"
	"github.com/remoteoss/dexter/internal/indexer"
	"github.com/remoteoss/dexter/internal/notify"
	"github.com/remoteoss/dexter/internal/parser"
	"github.com/remoteoss/dexter/internal/pathcase"
	"github.com/remoteoss/dexter/internal/store"
	"github.com/remoteoss/dexter/internal/treesitter"
	"github.com/remoteoss/dexter/internal/version"
)

// optBinding represents a dynamic import/use in __using__ driven by opts.
// For example: `mod = Keyword.get(opts, :mod, Mox)` followed by `import unquote(mod)`
// produces: {optKey: "mod", defaultMod: "Mox", kind: "import"}.
type optBinding struct {
	callsBefore int    // literal uses preceding this dynamic use in the quote
	optKey      string // keyword key in opts (e.g. "mod")
	defaultMod  string // default module if opt not provided (e.g. "Mox"); empty if none; unknownOpt if it cannot be read
	kind        string // "import" or "use"
	// readEdits are the edits that the options had where the key was read:
	// `opts = Keyword.put_new(opts, :mod, X)` before `Keyword.get(opts, :mod)`.
	// An edit after the read does not change what it read.
	readEdits []optEdit
	// forwardOpts is set for `use unquote(mod), unquote(opts)`: the used
	// module's __using__ gets the options too, with forwardEdits.
	forwardOpts  bool
	forwardEdits []optEdit
}

// unknownOpt is the value of an option that Dexter cannot read, such as a
// function call: no default replaces it, because the default can be wrong.
const unknownOpt = "\x00unknown"

// optEdit is a change that a __using__ body makes to one options variable
// (`opts = Keyword.put_new(opts, :key, Mod)`). The edits of a variable are
// in source order.
type optEdit struct {
	op   string   // "put", "put_new", "update", "delete", "take", "unknown" (any key, any value), or "unknown_new" (any value for a key that is not set)
	key  string   // for put, put_new, update, delete
	mod  string   // the value (for update: the one put when the key is not set); unknownOpt when it is not a module
	keys []string // for take: the keys that are kept
}

// optAnyKey, as a key of an options map, marks options whose keys Dexter
// cannot know (`opts = if ..., do: ..., else: ...`): every key that the map
// does not hold has a value that Dexter cannot read. optAbsent, as a value,
// is a key that such options are known not to hold (deleted after it).
const (
	optAnyKey = "\x00any"
	optAbsent = "\x00absent"
)

// optLookup is the value of key in an options map; set is false when the
// options do not hold the key. A key that options of unknown keys can hold
// has the value unknownOpt.
func optLookup(opts map[string]string, key string) (v string, set bool) {
	if v, ok := opts[key]; ok {
		if v == optAbsent {
			return "", false
		}
		return v, true
	}
	if _, anyKey := opts[optAnyKey]; anyKey {
		return unknownOpt, true
	}
	return "", false
}

// effectiveOpts are the caller's options with edits applied: the caller
// wins over put_new, put wins over the caller, and (with forward) delete and
// take change what is passed on. The caller's map is not changed.
func effectiveOpts(consumer map[string]string, edits []optEdit) map[string]string {
	if len(edits) == 0 {
		return consumer
	}
	out := make(map[string]string, len(consumer)+len(edits))
	for k, v := range consumer {
		out[k] = v
	}
	for _, e := range edits {
		switch e.op {
		case "put":
			out[e.key] = e.mod
		case "put_new":
			if v, set := optLookup(out, e.key); !set {
				out[e.key] = e.mod
			} else if v == unknownOpt {
				// The key can be set or not: either value.
				out[e.key] = unknownOpt
			}
		case "update":
			// Keyword.update(opts, :key, default, fun): fun changes a value
			// that is set, and Dexter cannot read what it gives.
			if _, set := optLookup(out, e.key); set {
				out[e.key] = unknownOpt
			} else {
				out[e.key] = e.mod
			}
		case "delete":
			if _, anyKey := out[optAnyKey]; anyKey {
				out[e.key] = optAbsent
			} else {
				delete(out, e.key)
			}
		case "take":
			_, anyKey := out[optAnyKey]
			for k := range out {
				if !slices.Contains(e.keys, k) {
					delete(out, k)
				}
			}
			if anyKey {
				for _, k := range e.keys {
					if _, ok := out[k]; !ok {
						out[k] = unknownOpt
					}
				}
			}
		case "unknown":
			clear(out)
			out[optAnyKey] = unknownOpt
		case "unknown_new":
			// A key that the options do not hold can have any value.
			for k, v := range out {
				if v == optAbsent {
					delete(out, k)
				}
			}
			out[optAnyKey] = unknownOpt
		}
	}
	return out
}

// bindingModule is the module that an optBinding names for the caller's
// options: the option's value, or the default when no step sets it. ok is
// false, and mod empty, when there is none or the value cannot be known.
func bindingModule(binding optBinding, consumer map[string]string) (mod string, ok bool) {
	if v, set := optLookup(effectiveOpts(consumer, binding.readEdits), binding.optKey); set {
		if v == unknownOpt || v == "" {
			return "", false
		}
		return v, true
	}
	if binding.defaultMod == unknownOpt {
		return "", false
	}
	return binding.defaultMod, binding.defaultMod != ""
}

// bindingUnknown reports whether the option an optBinding reads has a value
// that Dexter cannot read.
func bindingUnknown(binding optBinding, consumer map[string]string) bool {
	v, set := optLookup(effectiveOpts(consumer, binding.readEdits), binding.optKey)
	if !set {
		// The default applies: `opts[:key] || build()` cannot be read.
		return binding.defaultMod == unknownOpt
	}
	return v == unknownOpt
}

// callOpts are the options that a use in a __using__ body passes to the
// used module: its literal options, and the body's own options, with their
// edits, when it passes them on (`use Mod, unquote(opts)`).
func callOpts(call UseCall, consumer map[string]string) map[string]string {
	if !call.forwardOpts {
		return call.Opts
	}
	forwarded := effectiveOpts(consumer, call.forwardEdits)
	if call.callerWins {
		return overlayOpts(call.Opts, forwarded)
	}
	return overlayOpts(forwarded, call.Opts)
}

// overlayOpts are the options low with the keys of high over them.
func overlayOpts(low, high map[string]string) map[string]string {
	out := make(map[string]string, len(low)+len(high))
	maps.Copy(out, low)
	for k, v := range high {
		if v == optAbsent {
			if _, ok := low[k]; ok {
				// high does not hold the key: the value of low stays.
				continue
			}
		}
		out[k] = v
	}
	if _, anyKey := high[optAnyKey]; anyKey {
		// high can hold every other key too.
		for k := range low {
			if _, ok := high[k]; !ok {
				out[k] = unknownOpt
			}
		}
	}
	return out
}

// bindingOpts are the options that `use unquote(mod), unquote(opts)` passes
// to mod's __using__.
func bindingOpts(binding optBinding, consumer map[string]string) map[string]string {
	if !binding.forwardOpts {
		return nil
	}
	return effectiveOpts(consumer, binding.forwardEdits)
}

// usingCacheEntry holds the full parsed result of a module's defmacro __using__
// body, keyed by module name. Storing filePath avoids a LookupModule query on
// cache hits; mtime invalidates the entry when the source file changes.
type usingCacheEntry struct {
	mtime    int64
	filePath string
	usingBody

	// dispatch holds one body per target of an atom-dispatch __using__, keyed by
	// the atom the consumer passes (`use MyAppWeb, :controller` → "controller").
	// Nil for ordinary __using__ macros. Selection happens at lookup time from
	// the literal atom, so targets never merge.
	dispatch map[string]*usingBody
	// atomBody is the body of the clause that a `use Mod, :name` selects,
	// for a module whose __using__ has a clause for a keyword list and
	// another one (`when is_atom(which)`) that does not dispatch. Nil
	// otherwise.
	atomBody *usingBody

	// checkedGen is the store's write generation when filePath was last
	// known to be the file that the index gives for the module. A hit with
	// another generation asks the index again, once.
	checkedGen atomic.Uint64
}

type erlangBuildRootState struct {
	runtimeKey string
	loading    bool
}

type erlangRuntimeCache struct {
	otpRelease  string
	codeRootDir string
	moduleNames map[string]bool
	exports     map[string][]ErlangExport
	loading     bool
	readyCh     chan struct{}
}

// WorkspaceEvents receives disk-backed workspace changes from an LSP session.
// A daemon-backed session uses this to feed the workspace's single mutation
// coordinator instead of writing the index independently; an embedded Server
// that owns its store leaves it nil and writes directly.
type WorkspaceEvents interface {
	ReconcileFile(path string)
	// ReconcileSavedFile is ReconcileFile for a file that an editor saved:
	// its spelling is checked whatever its age (a save after a rename that
	// changed only the case can use the old spelling).
	ReconcileSavedFile(path string)
	RemoveFile(path string)
	SetStdlibRoot(ctx context.Context, path string) error
}

// IndexCoordinator contains the write-side state that must be shared by every
// language-service session attached to one store. Session-local state (open
// documents, client capabilities, and connections) deliberately remains on
// Server.
type IndexCoordinator struct {
	reindexing sync.Mutex
	stdlibMu   sync.RWMutex
	stdlibRoot string
	// explicitStdlib is the first stdlibPath that an editor sent; see
	// claimExplicitStdlib. Guarded by stdlibMu.
	explicitStdlib string
	toolchain      toolchainCache // see DetectStdlib and searchMix

	// writes is held for writing by a cold full build and for reading by every
	// single-file write. The bulk path is insert-only and cannot overlap any
	// incremental mutation.
	writes      sync.RWMutex
	unavailable bool // guarded by writes

	backgroundWork workGroup

	// reporter tells every attached editor about failures, degraded states,
	// and long work. It is shared like the store: one workspace, one set of
	// conditions.
	reporter *notify.Reporter
	failures fileFailures
	// firstBuildReported makes the first-build report once per workspace.
	firstBuildReported atomic.Bool
	// reclaiming is set while startReclaimFreePages runs.
	reclaiming   atomic.Bool
	otp          otpOutcomes  // see reportBeamOTP
	beamFailures beamFailures // see rememberBeamFailure

	// caches are shared by every session; see sharedCaches.
	caches sharedCaches
	// injectedDelegates keeps the defdelegate facades of __using__ quotes;
	// see injectedDelegatesTo.
	injectedDelegates injectedDelegateCache
	// The list of providers comes from the index. Their parsed bodies
	// still check file mtimes on every lookup.
	providersMu sync.Mutex
	providers   usingProviders
	// optionInjectors keeps the optionInjectors of the __using__ bodies,
	// built again after each index write.
	optionInjectors optionInjectorCache
	// useCalls keeps the use calls of module files for completion; see
	// fileUseCalls.
	useCalls useCallsCache

	// rootPath and rootInfo are the project root and its identity when
	// checkProjectRoot first saw it. See ErrRootGone.
	rootMu   sync.Mutex
	rootPath string
	rootInfo os.FileInfo

	// worktrees caches the nested worktrees that git records for the project
	// root, for single-file writes; see Indexable.
	worktrees worktreeRecords

	// staleFailures counts passes and batches in a row that could not walk
	// or prune; see reportStale.
	staleFailures atomic.Int32

	// work is canceled by CancelWork when the workspace shuts down. A
	// reconciliation pass, a prune, and a cold build check it and stop.
	work       context.Context
	cancelWork context.CancelFunc

	// openDocs is every session's set of open documents. A rename uses it to
	// keep its disk writes away from buffers that another editor has open.
	openDocs *openDocRegistry

	// renameSerial keeps renames one at a time across every session of the
	// workspace, editor and headless (MCP) alike. It is held by a rename from
	// the reads that plan it to the end of its disk writes. Two renames in different sessions therefore
	// cannot read the same file and each write it back with only its own
	// change. renameNotices are the messages of the running rename; they are
	// sent after renameSerial is released, so a slow editor does not hold up
	// the next rename. renameSerial guards them.
	renameSerial  sync.Mutex
	renameNotices []renameNotice
	// lastRenameIndexed closes when the index has the last rename; see
	// beginRename. renameSerial guards it.
	lastRenameIndexed <-chan struct{}
	// renameReport receives what the running rename changed on disk, for a
	// caller without an editor (see RenameSummary), or is nil. renameSerial
	// guards it.
	renameReport *RenameSummary
	// renameCtx is the request of the running rename: a rename whose
	// request ends before its writes changes nothing (see commitDisk).
	renameCtx context.Context
	// flushEvents, when set, waits until the index has every file change
	// the watcher has seen or will see; see SetEventFlusher.
	flushEvents func(context.Context) error
	// clientMoves are the moves that earlier replies asked editors to make,
	// old path → new path, until a rename needs them; see reindexForRename.
	// renameSerial guards it.
	clientMoves map[string]string

	// renameMu is held for writing by a rename only for a short time: while
	// it checks again that no editor opened or changed a file it will write,
	// and puts the staged files in place. didOpen, didChange, and didClose
	// hold it for reading, so no document opens or changes between that
	// check and the writes, and an editor never waits for the slow part of
	// a rename (reading and staging the files).
	renameMu sync.RWMutex
	// onFault is set by the workspace; see OnFault.
	onFault atomic.Pointer[func(what string)]
}

type renameNotice struct {
	sev notify.Severity
	msg string
}

// renameIndexWait bounds how long a rename waits for the index update of the
// rename before it. Tests lower it.
var renameIndexWait = 10 * time.Second

// beginRename starts a rename: it waits for the rename that runs, if any, and
// then for the index update of the last rename, because the rename plans from
// the index: a file that the last rename moved or changed is not where the
// index says until that update is done. The wait costs one channel check when
// the update is done. It stops at renameIndexWait or when ctx ends; the
// rename is then refused. The returned function ends the rename and then
// sends its messages.
func (s *Server) beginRename(ctx context.Context) (end func(), err error) {
	s.index.renameSerial.Lock()
	if last := s.index.lastRenameIndexed; last != nil {
		select {
		case <-last:
		default:
			timer := time.NewTimer(renameIndexWait)
			select {
			case <-last:
				timer.Stop()
			case <-timer.C:
				err = errors.New("cannot rename: the index is still being updated after the last rename. Wait a few seconds, then rename again")
			case <-ctx.Done():
				timer.Stop()
				err = ctx.Err()
			}
		}
	}
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		s.index.renameSerial.Unlock()
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("the rename was canceled before it changed any file: %w", err)
		}
		s.notifySession(notify.Error, "Dexter: "+err.Error()+".")
		return nil, err
	}
	return func() {
		notices := s.index.renameNotices
		s.index.renameNotices = nil
		s.index.renameSerial.Unlock()
		for _, n := range notices {
			s.notifySession(n.sev, n.msg)
		}
	}, nil
}

// SetEventFlusher gives the coordinator the workspace's event barrier (the
// runtime's FlushEvents). A rename calls it when a file it plans from is gone
// and no earlier reply moved it: a move that the watcher has not indexed yet.
// Without one (an embedded server, a test), the rename removes the gone file
// from the index and goes on. Call it before any session renames.
func (c *IndexCoordinator) SetEventFlusher(flush func(context.Context) error) {
	c.flushEvents = flush
}

// recordClientMoves remembers the file moves a reply asks the editor to make.
// The caller holds renameSerial.
func (c *IndexCoordinator) recordClientMoves(moves map[string]string) {
	if len(moves) == 0 {
		return
	}
	if c.clientMoves == nil || len(c.clientMoves) > 1000 {
		c.clientMoves = make(map[string]string, len(moves))
	}
	for from, to := range moves {
		c.clientMoves[from] = to
	}
}

// takeClientMove returns, and forgets, the new path of a file that an editor
// was asked to move. The caller holds renameSerial.
func (c *IndexCoordinator) takeClientMove(from string) (string, bool) {
	to, ok := c.clientMoves[from]
	if ok {
		delete(c.clientMoves, from)
	}
	return to, ok
}

// renameNotify queues a message of the running rename for the requesting
// editor. The caller holds renameSerial (see beginRename).
func (s *Server) renameNotify(sev notify.Severity, msg string) {
	s.index.renameNotices = append(s.index.renameNotices, renameNotice{sev, msg})
	if r := s.index.renameReport; r != nil && sev != notify.Error {
		// An error is the rename's returned error too.
		r.Warnings = append(r.Warnings, strings.TrimPrefix(msg, "Dexter: "))
	}
}

// CancelWork stops the reconciliation in flight and makes every later one
// return at once. The workspace calls it first when it shuts down, so a pass
// over a large change set cannot keep the process (and its workspace lock)
// alive for minutes. A stopped pass leaves no file half written: each write
// transaction holds whole files, and a canceled one rolls back. The files it
// did not reach keep their old mtime, so the next start picks them up.
func (c *IndexCoordinator) CancelWork() { c.cancelWork() }

func (c *IndexCoordinator) setStdlibRoot(root string) (string, bool) {
	c.stdlibMu.Lock()
	defer c.stdlibMu.Unlock()
	if c.stdlibRoot == root {
		return c.stdlibRoot, false
	}
	old := c.stdlibRoot
	c.stdlibRoot = root
	return old, true
}

func (c *IndexCoordinator) getStdlibRoot() string {
	c.stdlibMu.RLock()
	defer c.stdlibMu.RUnlock()
	return c.stdlibRoot
}

// NewIndexCoordinator returns write coordination for one workspace store.
func NewIndexCoordinator() *IndexCoordinator {
	work, cancel := context.WithCancel(context.Background())
	return &IndexCoordinator{reporter: notify.New(), work: work, cancelWork: cancel, caches: newSharedCaches(), openDocs: newOpenDocRegistry()}
}

// ServerOptions configures a Server attached to a daemon-owned workspace.
// Embedded callers that own their store and workspace lifecycle — the
// package's tests, for example — use NewServer instead.
type ServerOptions struct {
	Index             *IndexCoordinator
	Events            WorkspaceEvents
	ManageWorkspace   bool
	InitialStdlibRoot string
}

type Server struct {
	store           *store.Store
	docs            *DocumentStore
	projectRoot     string
	explicitRoot    bool // true when projectRoot was provided via CLI, not inferred from Initialize
	initialized     bool
	client          protocol.Client
	clientLog       *clientLog // forwards this session's log lines to its editor
	followDelegates bool
	definitionFirst bool // definitionStyle "first": Definition answers one location
	debug           bool
	mixBin          string // resolved path to the mix binary

	beams  map[string]*beamProcess // build root → persistent BEAM process
	beamMu sync.Mutex
	// beamsClosed is set by closeBeams under beamMu; getBeamProcess then
	// starts nothing.
	beamsClosed bool

	erlangBuildRoots   map[string]*erlangBuildRootState // build root → runtime resolution state
	erlangRuntimeCache map[string]*erlangRuntimeCache   // runtime key → cached OTP modules/exports
	erlangRuntimeMu    sync.Mutex

	// The caches below are the IndexCoordinator's, shared by every session of
	// the workspace; see sharedCaches.
	usingCache     *usingCache // module name → parsed __using__ result
	generatedCache *generatedFunctionCache
	beamLibs       *beamLibIndexCache // build root → compiled application directories
	buildRoots     *buildRootCache    // compiled Mix projects in the workspace
	mixApps        *mixAppCache       // mix.exs → application name
	ebinIndexes    *ebinIndexCache    // ebin dir → modules compiled into it
	depsCache      *depsCache         // dir → whether files in that dir are deps

	conn                   jsonrpc2.Conn // raw connection for server-initiated requests not on the Client interface
	showDocumentSupported  bool          // client supports window/showDocument (LSP 3.16+)
	renameFileOpsSupported bool          // client applies rename resource operations in a WorkspaceEdit
	snippetSupport         bool          // client supports snippet insert text in completions
	// positionEncoding is the unit the client counts Position.Character in.
	// Dexter never negotiates, so this is always UTF-16 in practice — see the
	// type's doc comment for why — and columns are converted at the edges by
	// inCol/outCol. It stays a field rather than a constant so a future
	// negotiation can set it without touching every call site.
	positionEncoding PositionEncoding

	index           *IndexCoordinator
	workspaceEvents WorkspaceEvents
	manageWorkspace bool
	closeOnce       sync.Once
	sessionClosed   atomic.Bool

	workDoneProgress bool         // client supports window/workDoneProgress/create
	mixMissing       bool         // Initialize found no mix binary for this session
	stdlibConflict   string       // a message for this editor: its stdlibPath is not used
	detachReporter   atomic.Value // func(); set when the client sent initialized
}

func (s *Server) debugf(format string, args ...interface{}) {
	if s.debug {
		line := "[debug] " + fmt.Sprintf(format, args...)
		log.Print(line)
		s.clientLog.send(line)
	}
}

func (s *Server) debugNow() time.Time {
	if s.debug {
		return time.Now()
	}
	return time.Time{}
}

func NewServer(s *store.Store, projectRoot string) *Server {
	return NewServerWithOptions(s, projectRoot, ServerOptions{ManageWorkspace: true})
}

// NewServerWithOptions constructs an LSP session over shared workspace state.
// Daemon sessions pass one IndexCoordinator and set ManageWorkspace false so
// only the daemon performs startup reconciliation and owns watchers.
func NewServerWithOptions(s *store.Store, projectRoot string, opts ServerOptions) *Server {
	index := opts.Index
	if index == nil {
		index = NewIndexCoordinator()
	}
	if opts.InitialStdlibRoot != "" {
		_, _ = index.setStdlibRoot(opts.InitialStdlibRoot)
	}
	docs := NewDocumentStore()
	docs.registry = index.openDocs
	return &Server{
		store:           s,
		docs:            docs,
		projectRoot:     projectRoot,
		explicitRoot:    projectRoot != "",
		followDelegates: true,
		// Read here as well as in Initialize: the daemon's headless service
		// answers CLI and MCP calls and never receives an initialize request.
		debug:              os.Getenv("DEXTER_DEBUG") == "true",
		erlangBuildRoots:   make(map[string]*erlangBuildRootState),
		erlangRuntimeCache: make(map[string]*erlangRuntimeCache),
		usingCache:         index.caches.using,
		generatedCache:     index.caches.generated,
		beamLibs:           index.caches.beamLibs,
		buildRoots:         index.caches.buildRoots,
		mixApps:            index.caches.mixApps,
		ebinIndexes:        index.caches.ebinIndexes,
		depsCache:          index.caches.deps,
		index:              index,
		workspaceEvents:    opts.Events,
		manageWorkspace:    opts.ManageWorkspace,
		// What every client sends when the server declares no encoding, which
		// Dexter does not.
		positionEncoding: EncodingUTF16,
	}
}

// StdlibRoot returns the workspace-wide stdlib root shared by all sessions.
func (s *Server) StdlibRoot() string { return s.index.getStdlibRoot() }

// SetStdlibRoot changes the workspace-wide stdlib root and returns its previous
// value. Workspace runtimes use both values to reconcile the shared index.
func (s *Server) SetStdlibRoot(root string) (string, bool) { return s.index.setStdlibRoot(root) }

func (s *Server) isStdlibPath(path string) bool {
	root := s.StdlibRoot()
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// ServeStream runs one preconstructed LSP session over a stream the session is
// allowed to close. Workspace daemons use this so an editor's `exit`
// notification ends that session — releasing its registration and its lease on
// the daemon — instead of waiting for the peer to hang up. Sessions share index
// coordination while keeping independent document overlays and client
// capabilities.
//
// A closed stream is what a normal shutdown looks like, so it is reported as nil.
func ServeStream(server *Server, rwc io.ReadWriteCloser) error {
	logger, _ := zap.NewProduction()
	stream := jsonrpc2.NewStream(rwc)
	conn := jsonrpc2.NewConn(stream)
	server.client = protocol.ClientDispatcher(conn, logger)
	server.conn = conn
	server.clientLog = startClientLog(server.client, conn.Done())

	// Messages run one after the other. A slow request runs off the reader's
	// goroutine, so that a $/cancelRequest reaches it (see serialDispatcher).
	// The recover is inside, on the goroutine that runs the handler.
	dispatcher := newSerialDispatcher(server.recoverHandler(hookHandler(server.renameHandler(protocol.ServerHandler(server, nil)))))
	handler := cancelHandler(dispatcher.handle)
	// Every handler's context comes from this one, which ends with the
	// connection: work for a client that is gone stops.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	conn.Go(ctx, handler)
	<-conn.Done()
	cancel()
	// The caller releases the session when this returns. A queued message
	// must not run on a released session (it could start a BEAM that nobody
	// stops), so the queue is dropped, and the message that runs now gets a
	// moment to see its canceled context.
	if !dispatcher.close(sessionDrainWait) {
		log.Printf("Warning: an LSP request still runs %s after its connection closed", sessionDrainWait)
	}
	server.detachFromReporter()
	if err := conn.Err(); err != nil && !isStreamClosed(err) {
		return err
	}
	return nil
}

// sessionDrainWait bounds how long a closed connection waits for the request
// that runs on it. A request that does not check its context outlives it; the
// session then refuses to start anything new (see CloseSession).
var sessionDrainWait = 5 * time.Second

// isStreamClosed reports whether an error is just the stream ending: the expected
// result of an `exit` notification or a disconnecting client, not a failure worth
// surfacing to an editor's log.
func isStreamClosed(err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE)
}

// WaitForIndexWork stops accepting background index work in this workspace,
// and waits for the work already accepted. A session that is still running
// (a rename that outlives its connection) cannot start more: its index update
// is left to the next start, which finds the files changed.
func (s *Server) WaitForIndexWork() {
	s.index.backgroundWork.closeAndWait()
}

// workGroup is a WaitGroup that stops accepting work when it closes, so that
// no work can start while, or after, the workspace waits for it to end.
type workGroup struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

// start accepts one piece of work, unless the group is closed. The caller
// calls done when it ends.
func (g *workGroup) start() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.wg.Add(1)
	return true
}

func (g *workGroup) done() { g.wg.Done() }

// Wait waits for the work accepted so far.
func (g *workGroup) Wait() { g.wg.Wait() }

func (g *workGroup) closeAndWait() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.wg.Wait()
}

// OpenDocuments reports how many buffers this session holds. Daemon status
// uses it to describe attached editor sessions; it is diagnostic only.
func (s *Server) OpenDocuments() int { return s.docs.Count() }

// ProjectRoot returns the workspace root this session answers for.
func (s *Server) ProjectRoot() string { return s.projectRoot }

// startWarmUsingCache runs warmUsingCache in the background, as index work
// that the workspace waits for when it closes. The warm-up is marked as in
// progress before the goroutine starts, so a request that arrives first waits
// for it instead of parsing the same files at the same time.
func (s *Server) startWarmUsingCache() {
	end, ok := s.usingCache.beginWarm()
	if !ok {
		return
	}
	if !s.index.backgroundWork.start() {
		end()
		return
	}
	go func() {
		defer s.index.backgroundWork.done()
		defer end()
		defer s.index.reporter.Recover("cache", "the warm-up of the __using__ cache")
		s.fillUsingCache()
	}()
}

// startReclaimFreePages gives the free pages of the index file back in the
// background (see store.ReclaimFreePages), one reclaim at a time for the
// workspace. It is index work that the workspace waits for, or cancels, when
// it closes. A reclaim that stops (a writer that held the lock too long, a
// shutdown) goes on after the next pass.
func (s *Server) startReclaimFreePages() {
	if !s.index.reclaiming.CompareAndSwap(false, true) {
		return
	}
	if !s.index.backgroundWork.start() {
		s.index.reclaiming.Store(false)
		return
	}
	go func() {
		defer s.index.backgroundWork.done()
		defer s.index.reclaiming.Store(false)
		defer s.index.reporter.Recover("index", "the reclaim of free index pages")
		start := time.Now()
		freed, err := s.store.ReclaimFreePages(s.index.work)
		switch {
		case err != nil && s.index.work.Err() == nil:
			log.Printf("Index file: reclaimed %d MB of free pages, then stopped: %v", freed>>20, err)
		case freed > 0:
			log.Printf("Index file: reclaimed %d MB of free pages (%s)", freed>>20, time.Since(start).Round(time.Millisecond))
		}
	}()
}

// warmUsingCache parses every module's defmacro __using__ body ahead of the
// first request that needs one.
//
// findModulesWhoseUsingImports, on the References slow path, has to consult
// every __using__ module in the codebase. Those bodies are cached, but nothing
// fills the cache, so the first such request pays for all of them at once: on a
// 70k-file monorepo that is 563 file reads and parses, about 440ms, in front of
// a user waiting on a reference lookup. Every later request costs 1-2ms.
//
// The work is the same either way; this only moves it off the request path. It
// starts as soon as the index has the modules: at the start of a background
// pass when the index already exists (an entry is checked against the file's
// mtime when it is read, so an index that the pass then updates is safe to
// read), and right after a cold build commits. A request that needs every
// entry while it runs waits for it rather than parse the same files again. It
// runs once more at the end of the pass, where it only checks mtimes. It is
// bounded to NumCPU readers so that a speculative warm-up cannot storm the
// filesystem while the editor is starting.
//
// Nothing here is required for correctness. Entries are validated against file
// mtime when they are read, so a warmed entry that goes stale is simply
// re-parsed, and a file that cannot be read is skipped exactly as it would be
// on the request path.
func (s *Server) warmUsingCache() {
	end, ok := s.usingCache.beginWarm()
	if !ok {
		s.usingCache.waitWarm()
		return
	}
	defer end()
	s.fillUsingCache()
}

// fillUsingCache is the work of warmUsingCache. The caller holds the warm-up
// mark of the cache (beginWarm).
func (s *Server) fillUsingCache() {
	providers := s.usingProviders()
	usingModules := providers.unique
	if len(usingModules) == 0 {
		return
	}

	start := time.Now()
	s.visitUsingProviders(providers, "cache", nil)
	s.debugf("warmUsingCache: %d __using__ modules in %s", len(usingModules), time.Since(start).Round(time.Millisecond))
}

// Bound both speculative and on-demand reads. Each worker owns its output
// slots. Warm-up only populates the cache and needs no output slice.
func (s *Server) visitUsingProviders(providers usingProviders, operation string, entries []usingEntryRef) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(runtime.NumCPU(), len(providers.unique)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer s.index.reporter.Recover(operation, "the __using__ cache")
			for {
				i := int(next.Add(1)) - 1
				if i >= len(providers.unique) {
					return
				}
				um := providers.unique[i]
				entry := s.cachedUsingWithPath(um.Module, um.FilePath, providers.gen)
				if entries != nil && entry != nil {
					entries[i] = usingEntryRef{um.Module, entry}
				}
			}
		}()
	}
	wg.Wait()
}

// uniqueUsingModules keeps one file for each module, with the rule of
// usingSourceFile: the first path in byte order. Each row of
// LookupUsingModules is one (module, file) pair, so a module defined in two
// files has two rows; a caller that passed both to cachedUsingWithPath would
// make each replace the entry of the other and parse it again.
func uniqueUsingModules(usingModules []store.UsingModule) []store.UsingModule {
	chosen := make(map[string]int, len(usingModules))
	unique := make([]store.UsingModule, 0, len(usingModules))
	for _, m := range usingModules {
		m.FilePath = filepath.Clean(m.FilePath)
		if i, ok := chosen[m.Module]; ok {
			if m.FilePath < unique[i].FilePath {
				unique[i].FilePath = m.FilePath
			}
			continue
		}
		chosen[m.Module] = len(unique)
		unique = append(unique, m)
	}
	return unique
}

// pruneMissingFiles removes stored files that the sweep did not see on disk, and
// stored files inside a nested worktree or below a symlinked directory, which
// the sweep skips.
//
// It holds indexWrites for writing, so no single-file write can land between
// the decision and the delete, and it re-checks each candidate against the
// filesystem first. The re-check is what makes the prune safe rather than
// merely unlikely to be wrong: seen is one traversal's answer, and a file
// created and saved after that traversal passed its directory is absent from
// seen but present on disk and in the index.
//
// It is also the backstop for the two walkers ever disagreeing about the file
// set again. A walk that yields nothing then deletes nothing, because every
// stored path still stats — while a project whose last file was genuinely
// removed is still pruned, which is why the check is per candidate rather than
// a test on seen being empty.
//
// The per-candidate check cannot see a project root that went away: then every
// stored path is missing. So the prune checks the root, under the lock, before
// it deletes anything, and returns an ErrRootGone error instead. It returns an
// ErrIncomplete error when the delete fails.
func (s *Server) pruneMissingFiles(seen map[string]struct{}) error {
	ctx := s.index.work
	if ctx.Err() != nil {
		return nil
	}
	s.index.writes.Lock()
	defer s.index.writes.Unlock()
	if s.index.unavailable {
		return nil
	}

	storedPaths, err := s.store.ListFilePaths()
	if err != nil {
		// A root that went away also fails the read: the pool opens a new
		// connection by the index's path, which is gone with the root. Say
		// that, not only that the pass is incomplete.
		if rootErr := s.checkProjectRoot(); errors.Is(rootErr, ErrRootGone) {
			return rootErr
		}
		return fmt.Errorf("%w: listing stored files: %v", ErrIncomplete, err)
	}

	var toRemove []string
	// Files in a nested worktree exist, but no walk yields them, and indexes
	// built before worktrees were skipped still hold them. The answer is the
	// same for every file in a directory, so it is looked up once per directory,
	// and only for the few paths the sweep did not see. The walk also skips
	// worktrees that git records after their .git file is gone.
	//
	// A file below a symlinked directory exists too, through the link, but the
	// walk does not follow a symlinked directory, so it never yields that path.
	// A directory that became a symlink (a checkout can do that) left such
	// rows, which duplicated the files the walk indexes at their real path.
	inWorktree := make(map[string]bool)
	viaLink := make(map[string]bool)
	var recorded map[string]struct{}
	recordedRead := false
	for i, storedPath := range storedPaths {
		if _, ok := seen[storedPath]; ok {
			continue
		}
		if i&1023 == 0 && ctx.Err() != nil {
			return nil
		}
		// No walk yields a path below neither root, or a path in a
		// directory that the walk skips, so the index does not keep one
		// (see Indexable). Both are string work.
		root := s.walkRootOf(storedPath)
		if root == "" || hasSkippedDir(root, storedPath) {
			toRemove = append(toRemove, storedPath)
			continue
		}
		_, err := os.Lstat(storedPath)
		if err != nil && !IsMissing(err) {
			continue
		}
		if err == nil {
			dir := filepath.Dir(storedPath)
			in, ok := inWorktree[dir]
			if !ok {
				if !recordedRead {
					recorded, recordedRead = s.index.worktrees.refresh(s.projectRoot), true
				}
				in = underTop(s.projectRoot, dir, recorded) || parser.InLinkedWorktree(s.projectRoot, storedPath) ||
					s.underSymlinkedDir(dir, viaLink)
				inWorktree[dir] = in
			}
			// A path in the old spelling after a rename that changed only
			// the case: a stat finds the new spelling, but the walk saw only
			// that one. One open and one fcntl, only for unseen paths.
			if !in && pathcase.SpelledBelow(root, storedPath) {
				continue
			}
		}
		toRemove = append(toRemove, storedPath)
	}
	if len(toRemove) == 0 {
		return nil
	}
	if err := s.checkProjectRoot(); err != nil {
		return err
	}
	start := time.Now()
	err = s.testRemoveFault(toRemove)
	if err == nil {
		err = s.store.RemoveFilesContext(ctx, toRemove)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		log.Printf("Warning: removing %d files from the index: %v", len(toRemove), err)
		return fmt.Errorf("%w: removing %d files: %v", ErrIncomplete, len(toRemove), err)
	}
	log.Printf("Removed %d files from the index (%s)", len(toRemove), time.Since(start).Round(time.Millisecond))
	return nil
}

// underSymlinkedDir reports whether dir, or a directory between dir and the
// walk root that holds it (the project root or the stdlib root), is a symlink.
// The root itself is not checked: a root spelled through a symlink is followed
// by the walk. Each component is checked with Lstat, not by a compare with
// filepath.EvalSymlinks, which would also resolve the root. cache holds the
// answer per directory; a cached ancestor gives the answer for the components
// above it. Only paths the walk did not see get here, so it costs nothing on a
// normal pass.
func (s *Server) underSymlinkedDir(dir string, cache map[string]bool) bool {
	root := s.walkRootOf(dir)
	if root == "" {
		return false
	}
	result := false
	for d := dir; len(d) > len(root); d = filepath.Dir(d) {
		if v, ok := cache[d]; ok {
			result = v
			break
		}
		if info, err := os.Lstat(d); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			result = true
			break
		}
	}
	if cache != nil {
		cache[dir] = result
	}
	return result
}

// walkRootOf returns the walk root (the project root or the stdlib root) that
// holds path below it, or "" when path is below neither. path must be clean.
func (s *Server) walkRootOf(path string) string {
	for _, r := range []string{s.projectRoot, s.StdlibRoot()} {
		if r != "" && len(path) > len(r) && strings.HasPrefix(path, r) && path[len(r)] == filepath.Separator {
			return r
		}
	}
	return ""
}

// InWalkRoot reports whether path is below the project root or the stdlib
// root. It is string work only.
func (s *Server) InWalkRoot(path string) bool { return s.walkRootOf(filepath.Clean(path)) != "" }

// Indexable reports whether the full walk can yield path: it is below the
// project root or the stdlib root, spelled as the walk spells it, and not
// below a symlinked directory or in a nested worktree. The index holds only
// such paths. A path dependency outside the project root is not indexed, and
// neither is another spelling of the root through a symlink: the prune could
// not tell such a row from a stale one, and it duplicated the walk's rows.
// The check is string work plus one Lstat per directory level below the root,
// and a read of a .git file only where one exists.
func (s *Server) Indexable(path string) bool {
	root := s.walkRootOf(path)
	if root == "" || hasSkippedDir(root, path) {
		return false
	}
	dir := filepath.Dir(path)
	// A worktree that git still records after its .git file is gone, as
	// during git worktree remove; the walk skips it too. The cached records
	// can be stale: git worktree move rewrites only a file inside a record,
	// and NFS can cache the directory's mtime for up to a minute. So a
	// rejection, which is rare, reads the records again first.
	if root == s.projectRoot && underTop(root, dir, s.index.worktrees.get(root)) &&
		underTop(root, dir, s.index.worktrees.refresh(root)) {
		return false
	}
	return !s.underSymlinkedDir(dir, nil) && !parser.InLinkedWorktree(s.projectRoot, path)
}

// hasSkippedDir reports whether a directory between root and path is one that
// the walk skips (_build, .git, node_modules). path must be below root.
func hasSkippedDir(root, path string) bool {
	rel := path[len(root)+1:]
	for {
		i := strings.IndexByte(rel, filepath.Separator)
		if i < 0 {
			return false
		}
		if parser.SkipDir(rel[:i]) {
			return true
		}
		rel = rel[i+1:]
	}
}

// worktreeRecords caches parser.NestedWorktreeSet for one root. The set
// changes when git adds or drops a worktree record, which changes the mtime
// of the records directory, so a cached set costs one stat to check.
//
// A file system can store mtimes coarsely (one second, or more on some
// network and VM mounts), so a change soon after a read can leave the same
// mtime. As git does for its index, a set read less than racyWindow after
// the directory's mtime is not trusted, and is read again.
type worktreeRecords struct {
	mu     sync.Mutex
	root   string
	dir    string // parser.WorktreeRecordsDir; "" when root has no .git
	stamp  int64  // mtime of dir when set was read; -1 when dir is missing
	readAt int64  // when set was read
	set    map[string]struct{}
	valid  bool
}

// racyWindow bounds the mtime granularity that worktreeRecords allows for.
const racyWindow = int64(2 * time.Second)

// get returns the recorded worktrees below root, read again when the records
// changed.
func (w *worktreeRecords) get(root string) map[string]struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.load(root, false)
}

// refresh reads the records again. A full pass uses it, so a change that
// leaves the directory's mtime alone (git worktree move rewrites a file in a
// record) is seen at the next pass.
func (w *worktreeRecords) refresh(root string) map[string]struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.load(root, true)
}

func (w *worktreeRecords) load(root string, force bool) map[string]struct{} {
	if w.root != root || w.dir == "" {
		w.root, w.dir, w.set, w.valid = root, "", nil, false
		var ok bool
		if w.dir, ok = parser.WorktreeRecordsDir(root); !ok {
			return nil
		}
	}
	stamp := int64(-1)
	if info, err := os.Stat(w.dir); err == nil {
		stamp = info.ModTime().UnixNano()
	}
	if force || !w.valid || stamp != w.stamp || w.readAt-w.stamp < racyWindow {
		w.readAt = time.Now().UnixNano()
		w.set, w.stamp, w.valid = parser.NestedWorktreeSet(root), stamp, true
	}
	return w.set
}

// underTop reports whether dir is one of tops or lies below one, not counting
// root itself.
func underTop(root, dir string, tops map[string]struct{}) bool {
	if len(tops) == 0 {
		return false
	}
	for ; len(dir) > len(root); dir = filepath.Dir(dir) {
		if _, ok := tops[dir]; ok {
			return true
		}
	}
	return false
}

// notifySession logs a report about this editor's own request and shows it
// to this editor only. Workspace states go through the shared reporter.
func (s *Server) notifySession(sev notify.Severity, message string) {
	prefix := map[notify.Severity]string{notify.Error: "Error: ", notify.Warning: "Warning: "}[sev]
	log.Printf("%s%s", prefix, strings.TrimPrefix(message, "Dexter: "))
	if s.client != nil {
		notify.Show(context.Background(), s.client, sev, message)
	}
}

// detachFromReporter stops sending workspace reports to this editor.
func (s *Server) detachFromReporter() {
	if detach, ok := s.detachReporter.Load().(func()); ok {
		detach()
	}
}

// fullBuild rebuilds the whole index in-process, through the same pipeline
// `dexter init` uses: parse on every core, then one bulk transaction that
// drops the indexes and builds them again before it commits. It is only correct on an empty index, so backgroundReindex
// is the only caller.
//
// The emptiness test is made here, under the same lock that holds for the whole
// build, and reported through the ran return value. A caller cannot sample it
// beforehand and act on the sample: a save or a watched-file event arriving in
// between takes indexWrites for reading unopposed and writes a row, and the
// build must then be skipped rather than attempted. ran is false with a nil
// error for exactly that case, which is not a failure — the incremental path
// handles what is already there.
//
// The whole build, its SQL indexes included, is one WAL transaction, so the
// -wal file grows to roughly the size of the database before
// backgroundReindex's checkpoint reclaims it; wal_autocheckpoint cannot touch
// frames belonging to an open transaction. On a very large repository that is
// about 1 GiB of transient disk. The indexes are in the transaction so that
// readers never see the rows without them.
//
// InProcess suppresses the connection-wide pragmas. They cannot be applied
// reliably or undone on a live pool — leaving WAL needs exclusive access, and
// the per-connection ones land on whichever pooled connection happens to serve
// them. They were also the smallest part of the win.
// testHookFullBuild, when set by a test, makes the fast full build fail with
// its error, so that the incremental fallback runs.
var testHookFullBuild func() error

func (s *Server) fullBuild() (stats indexer.Stats, ran bool, err error) {
	s.index.writes.Lock()
	defer s.index.writes.Unlock()
	if !s.store.IsEmpty() {
		return indexer.Stats{}, false, nil
	}
	if testHookFullBuild != nil {
		if err := testHookFullBuild(); err != nil {
			return indexer.Stats{}, true, err
		}
	}

	var failed buildFailures
	stats, err = indexer.FullBuild(s.store, s.projectRoot, indexer.Options{
		StdlibRoot: s.StdlibRoot(),
		InProcess:  true,
		Context:    s.index.work,
		Warn: func(format string, args ...interface{}) {
			log.Printf("Warning: "+format, args...)
		},
		FileError: failed.add,
	})
	if errors.Is(err, indexer.ErrUnindexed) {
		s.index.unavailable = true
	}
	if err == nil {
		// The build saw every file, so its failures are the whole set.
		s.index.failures.replace(failed.paths)
	}
	return stats, true, err
}

// indexOneFile parses and indexes a single file, the incremental path. It
// returns an ErrIncomplete error when the write fails.
func (s *Server) indexOneFile(path string) error {
	s.index.writes.RLock()
	defer s.index.writes.RUnlock()
	if s.index.unavailable {
		return nil
	}
	err := s.indexOneFileLocked(path)
	s.index.reportFileFailures(s.projectRoot)
	return err
}

// indexOneFileLocked is indexOneFile for callers already holding indexWrites.
// Go's RWMutex is not reentrant, so the two must stay separate. A file that
// does not parse is not a write failure: no retry can change it, and the next
// save or pass reads it again.
// testHookAfterParse, when set by a test, runs in indexOneFileLocked after
// the parse and before the write.
var testHookAfterParse func(path string)

func (s *Server) indexOneFileLocked(path string) error {
	// Watchers and editors report changes in nested worktrees, below
	// symlinked directories, and outside the roots too. The full walk never
	// yields such a path, so a single-file write must skip it as well, or the
	// next prune removes it again.
	path = filepath.Clean(path)
	if !s.Indexable(path) {
		return nil
	}
	// The stat comes first; see store.IndexFileWithRefsAt. A file that cannot
	// be read is what the parse reported before: no retry can change it.
	info, err := os.Stat(path)
	if err != nil {
		log.Printf("Error parsing %s: %v", path, err)
		s.index.failures.fail(path, err)
		return nil
	}
	defs, refs, err := parser.ParseFile(path)
	if err != nil {
		log.Printf("Error parsing %s: %v", path, err)
		s.index.failures.fail(path, err)
		return nil
	}
	if testHookAfterParse != nil {
		testHookAfterParse(path)
	}
	err = testWriteFault(path)
	if err == nil {
		err = s.store.IndexFileWithRefsAt(path, info.ModTime().UnixNano(), defs, refs)
	}
	if err != nil {
		log.Printf("Error indexing %s: %v", path, err)
		s.index.failures.fail(path, err)
		return fmt.Errorf("%w: %s: %v", ErrIncomplete, path, err)
	}
	s.index.failures.ok(path)
	return nil
}

// backgroundReindex runs in the background. If the index is empty it does a
// full build, otherwise it does an incremental mtime-based update.
func (s *Server) backgroundReindex() {
	s.startBackgroundReindex()
}

// startBackgroundReindex starts one pass. The channel receives its result and
// then closes: nil for a complete or canceled pass, an ErrRootGone error when
// the project root is gone, and an ErrIncomplete error when some files could
// not be written and a later pass must write them.
func (s *Server) startBackgroundReindex() <-chan error {
	done := make(chan error, 1)
	if !s.index.backgroundWork.start() {
		// The workspace is closing: the pass is canceled.
		done <- nil
		close(done)
		return done
	}
	go func() {
		var result error
		defer func() {
			done <- result
			close(done)
		}()
		defer s.index.backgroundWork.done()
		s.index.reindexing.Lock()
		defer s.index.reindexing.Unlock()
		// Deferred last so it runs first: the locks above are released after
		// it, and a write transaction that the panic left open is the reason
		// the workspace is told to restart its index.
		defer s.index.reporter.Recover("index", "the background index pass", s.index.faulted("the background index pass"))
		if s.index.work.Err() != nil {
			return // the workspace is shutting down
		}
		// The first check records the root's identity, so a later pass can
		// find a root that was replaced, even when this pass is a cold build.
		if err := s.checkProjectRoot(); err != nil {
			log.Printf("Error: background reindex stopped, the index is not changed: %v", err)
			if errors.Is(err, ErrIncomplete) {
				s.reportStale(err)
			}
			result = err
			return
		}
		// A full pass follows a mix.exs change, lost events and branch
		// switches: each can move the Mix projects.
		s.index.manifestChanged()

		start := time.Now()
		reindexed, failed := 0, 0
		coldStart := s.store.IsEmpty()
		if !coldStart {
			s.startWarmUsingCache()
		}
		fullBuilt := false
		var buildTask *notify.Task
		progress := reconcileProgress{reporter: s.index.reporter}

		if coldStart {
			buildTask = s.beginIndexBuild()

			stats, ran, err := s.fullBuild()
			switch {
			case errors.Is(err, indexer.ErrUnindexed):
				// The SQL indexes were missing after the bulk load committed,
				// and could not be created, so every query is a full table
				// scan. Falling back to the incremental walk would be far worse
				// than doing nothing:
				// each per-file write issues a DELETE by file_id against definitions
				// and refs tables, once per file on disk. FullBuild leaves the
				// index version unset, so the next editor start rebuilds from
				// scratch through cmdInit — in a process with no live readers,
				// where deleting the database is safe.
				s.indexBuildFailedUnindexed(buildTask, err)
				// Collapse any committed data in the WAL rather than leaving it at
				// its high-water mark for the rest of the process.
				if err := s.store.Checkpoint(); err != nil {
					log.Printf("Warning: WAL checkpoint: %v", err)
				}
				return
			case s.index.work.Err() != nil:
				log.Printf("Index build canceled")
				return
			case err != nil:
				// The incremental walk below needs nothing to be true of the
				// database, so it is the safe thing to fall back to. It is
				// slower, not wrong.
				s.indexBuildFellBack(err)
			case !ran:
				// Something wrote to the index between the check above and the
				// build's lock. Nothing was built, and the incremental path
				// below covers whatever is there.
				log.Printf("Index was no longer empty at build time, using incremental reindex")
			default:
				fullBuilt = true
				reindexed = stats.Files
				s.startWarmUsingCache()
			}
		}

		// A full build already indexed every file on disk from the traversal
		// this walk would repeat, so skipping it saves a second traversal. The
		// prune lives in the same branch and so cannot run without the walk
		// that fills `seen`.
		//
		// A pass that could not walk the project root stops before the prune
		// and before anything else: a root that was moved, deleted, or
		// unmounted walks as an empty project, and the prune would then delete
		// every stored file.
		if !fullBuilt {
			// A cold build that fell back to this pass already shows its
			// own progress; the pass counts its files only when it is warm.
			var passProgress *reconcileProgress
			if !coldStart {
				passProgress = &progress
			}
			seen, n, f, err := s.reconcileChangedFiles(passProgress)
			reindexed += n
			failed += f
			var pruneErr error
			if err == nil {
				pruneErr = s.pruneMissingFiles(seen)
				if errors.Is(pruneErr, ErrRootGone) {
					err = pruneErr
				} else if pruneErr == nil {
					// Failures of files that the walk no longer finds are
					// gone. Not after a failed prune: the files whose
					// delete failed are still in the index, and they
					// stay listed as failures.
					s.index.failures.retain(seen)
				}
			}
			if s.index.work.Err() != nil {
				log.Printf("Background reindex canceled after %d files (%s)", reindexed, time.Since(start).Round(time.Millisecond))
				buildTask.End("")
				return
			}
			if err != nil {
				buildTask.End("")
			}
			switch {
			case errors.Is(err, ErrRootGone):
				log.Printf("Error: background reindex stopped, nothing was pruned: %v", err)
				result = err
				return
			case errors.Is(err, errIndexUnavailable):
				return
			case errors.Is(err, ErrIncomplete):
				log.Printf("Error: background reindex stopped, nothing was pruned: %v", err)
				s.reportStale(err)
				result = err
				return
			case err != nil:
				log.Printf("Error: background reindex stopped, nothing was pruned: %v", err)
				result = fmt.Errorf("%w: %v", ErrIncomplete, err)
				s.reportStale(result)
				return
			}
			result = pruneErr
			if coldStart && pruneErr == nil {
				// The cold build fell back to this pass, which wrote every
				// file in the current format. Without the version, the next
				// start would take the index for an unfinished build and
				// delete it.
				if err := s.store.SetIndexVersion(version.IndexVersion); err != nil {
					log.Printf("Warning: failed to store index version: %v", err)
				}
			}
		}
		if result != nil {
			s.reportStale(result)
		} else {
			s.clearStale()
		}

		// Collapse the WAL back to disk now that the (potentially large) reindex
		// is complete, so the -wal file does not stay parked at its high-water
		// mark for the lifetime of the LSP process.
		if err := s.store.Checkpoint(); err != nil {
			log.Printf("Warning: WAL checkpoint after reindex: %v", err)
		}

		// The index is in place now, so fill the __using__ cache before a user
		// asks for it. See warmUsingCache.
		s.warmUsingCache()

		// A rebuild or a large prune leaves free pages in the index file. Only
		// after a pass that worked: a pass that found the root gone or could
		// not write must leave the index alone.
		if result == nil {
			s.startReclaimFreePages()
		}

		elapsed := time.Since(start).Round(time.Millisecond)
		if failed > 0 {
			// The failed files keep their old stored mtime, so the next pass
			// writes them again. The caller schedules that pass, and
			// finishReindex shows them to the editor.
			log.Printf("Background reindex: %d files updated, %d failed (%s)", reindexed, failed, elapsed)
			result = errors.Join(result, fmt.Errorf("%w: %d files", ErrIncomplete, failed))
		} else {
			log.Printf("Background reindex: %d files updated (%s)", reindexed, elapsed)
		}
		progress.end(elapsed)
		s.finishReindex(buildTask, reindexed, failed, elapsed)
	}()
	return done
}

// ReindexWorkspace schedules the standard full-or-incremental reconciliation
// and waits for all accepted index work. Daemon mutation coordinators call it
// serially, so a concurrent pass can safely satisfy the request. It returns
// the pass's result; see startBackgroundReindex.
func (s *Server) ReindexWorkspace() error {
	return <-s.startBackgroundReindex()
}

// ReconcileFile applies one disk-backed file change under the workspace-wide
// mutation lock shared by every attached LSP session. It returns an
// ErrIncomplete error when the write fails.
func (s *Server) ReconcileFile(path string) error {
	s.index.reindexing.Lock()
	defer s.index.reindexing.Unlock()
	return s.indexOneFile(path)
}

// RemoveFile removes one deleted path under the workspace-wide mutation lock.
// A failed delete is logged, and the next pass's prune removes the path.
func (s *Server) RemoveFile(path string) {
	_ = s.RemoveFiles([]string{path})
}

// RemoveFiles removes disk paths as one workspace mutation.
//
// It returns an ErrIncomplete error when the delete fails (a full disk can
// fail a delete too), so that the caller schedules a full pass, whose prune
// removes the files.
func (s *Server) RemoveFiles(paths []string) error {
	s.index.reindexing.Lock()
	defer s.index.reindexing.Unlock()
	s.index.writes.RLock()
	defer s.index.writes.RUnlock()
	if s.index.unavailable {
		return nil
	}
	// A large removal can rebuild the symbol tables, which takes seconds on a
	// large index, so shutdown must be able to stop it. A canceled removal
	// leaves the files in the index, and the next start's prune removes them.
	err := s.testRemoveFault(paths)
	if err == nil {
		err = s.store.RemoveFilesContext(s.index.work, paths)
	}
	if err != nil && s.index.work.Err() == nil {
		log.Printf("Error removing %d files from index: %v", len(paths), err)
		for _, path := range paths {
			s.index.failures.fail(path, err)
		}
		s.index.reportFileFailures(s.projectRoot)
		return fmt.Errorf("%w: removing %d files: %v", ErrIncomplete, len(paths), err)
	}
	for _, path := range paths {
		s.index.failures.removed(path)
	}
	s.index.reportFileFailures(s.projectRoot)
	return nil
}

// testRemoveFault applies SetTestWriteFault to a removal.
func (s *Server) testRemoveFault(paths []string) error {
	if testHookWrite.Load() == nil {
		return nil
	}
	for _, path := range paths {
		if err := testWriteFault(path); err != nil {
			return err
		}
	}
	return nil
}

// RemoveFilesUnderRoot removes indexed files below root as one workspace
// mutation. The runtime uses it before reconciling a changed stdlib root.
func (s *Server) RemoveFilesUnderRoot(root string) error {
	if root == "" {
		return nil
	}
	stored, err := s.store.ListFilePaths()
	if err != nil {
		return fmt.Errorf("%w: listing stored files: %v", ErrIncomplete, err)
	}
	prefix := filepath.Clean(root) + string(os.PathSeparator)
	paths := make([]string, 0)
	for _, path := range stored {
		if strings.HasPrefix(filepath.Clean(path), prefix) {
			paths = append(paths, path)
		}
	}
	return s.RemoveFiles(paths)
}

// watchGitHead polls .git/HEAD mtime and triggers reindex on branch switches.
func (s *Server) watchGitHead() {
	go func() {
		defer s.index.reporter.Recover("watch", "the Git HEAD poll")
		// In a linked worktree or a submodule, .git is a file that names the
		// git directory, and HEAD is there.
		gitDir, ok := parser.GitDir(s.projectRoot)
		if !ok {
			return
		}
		headPath := filepath.Join(gitDir, "HEAD")
		var lastMtime int64

		info, err := os.Stat(headPath)
		if err != nil {
			return // no .git, skip
		}
		lastMtime = info.ModTime().UnixNano()

		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()

		for range ticker.C {
			info, err := os.Stat(headPath)
			if err != nil {
				continue
			}
			currentMtime := info.ModTime().UnixNano()
			if currentMtime != lastMtime {
				lastMtime = currentMtime
				log.Printf("Git HEAD changed, reindexing...")
				s.backgroundReindex()
			}
		}
	}()
}

// isOTPMismatch reports whether BEAM or mix output says that the Elixir install
// was compiled for a newer OTP than the one that runs.
func isOTPMismatch(stderr string) bool {
	return strings.Contains(stderr, "requires a more recent Erlang/OTP")
}

// === LSP Lifecycle ===

// coerceBool accepts a JSON bool or a JSON string ("true"/"false"/"1"/"0"…).
// Claude Code plugin template substitution (e.g. "${user_config.debug}") produces
// a string, not a bool, so we accept both forms.
func coerceBool(v interface{}) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		if x == "" {
			return false, false
		}
		b, err := strconv.ParseBool(x)
		if err != nil {
			return false, false
		}
		return b, true
	}
	return false, false
}

func (s *Server) Initialize(ctx context.Context, params *protocol.InitializeParams) (*protocol.InitializeResult, error) {
	initStarted := time.Now()
	// The project root rule (store.ResolveRoot) anchors a monorepo on its
	// repository, not on the first nested Mix app, as for every frontend.
	var clientRoot string
	if len(params.WorkspaceFolders) > 0 {
		clientRoot = uriToPath(protocol.DocumentURI(params.WorkspaceFolders[0].URI))
	} else if params.RootURI != "" { //nolint:staticcheck // RootURI is deprecated but Neovim still sends it
		clientRoot = uriToPath(params.RootURI) //nolint:staticcheck
	}
	if !s.explicitRoot {
		if clientRoot != "" {
			s.projectRoot = store.FindProjectRoot(clientRoot)
		}
	} else if clientRoot != "" && s.workspaceEvents != nil {
		rel, err := filepath.Rel(s.projectRoot, clientRoot)
		if err == nil && (rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
			// The editor's workspace is above the project (an editor root
			// marker found a parent directory): Dexter serves its project,
			// and files outside it are not in its index.
			if up, upErr := filepath.Rel(clientRoot, s.projectRoot); upErr == nil && up != ".." && !strings.HasPrefix(up, ".."+string(os.PathSeparator)) {
				log.Printf("Initialize: the editor workspace %s is above the project %s; Dexter serves the project", clientRoot, s.projectRoot)
				clientRoot, rel = s.projectRoot, "."
			}
		}
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return nil, fmt.Errorf("the editor's workspace folder %s is not inside the project %s that this Dexter daemon serves. Set the editor's root for Dexter to %s, or open the project of %s in its own editor", clientRoot, s.projectRoot, s.projectRoot, clientRoot)
		}
		resolvedProject, projectErr := filepath.EvalSymlinks(s.projectRoot)
		resolvedClient, clientErr := filepath.EvalSymlinks(clientRoot)
		if projectErr == nil && clientErr == nil {
			resolvedRel, relErr := filepath.Rel(resolvedProject, resolvedClient)
			if relErr != nil || filepath.Clean(resolvedRel) != filepath.Clean(rel) {
				return nil, fmt.Errorf("the editor's workspace folder %s is the project %s under another name (a symlink). Open the project as %s, so that file paths match", clientRoot, s.projectRoot, s.projectRoot)
			}
		}
	}

	var explicitStdlibPath string
	if opts, ok := params.InitializationOptions.(map[string]interface{}); ok {
		if v, ok := coerceBool(opts["followDelegates"]); ok {
			s.followDelegates = v
		}
		if v, ok := opts["stdlibPath"].(string); ok {
			explicitStdlibPath = v
		}
		if v, ok := coerceBool(opts["debug"]); ok {
			s.debug = v
		}
		if v, ok := opts["maxTransientDocuments"].(float64); ok {
			s.docs.SetMaxTransient(int(v))
		}
		if v, ok := opts["definitionStyle"].(string); ok {
			switch v {
			case "all":
				s.definitionFirst = false
			case "first":
				s.definitionFirst = true
			default:
				log.Printf("Initialize: unknown definitionStyle %q; using \"all\"", v)
			}
		}
	}
	if os.Getenv("DEXTER_DEBUG") == "true" {
		s.debug = true
	}

	log.Printf("Initialize: projectRoot=%s debug=%v", s.projectRoot, s.debug)
	// An editor that connects is often one that the user restarted after a
	// fix, so BEAMs that failed to start are tried again.
	s.index.beamFailures.forget()

	// Detection runs version managers and login shells. Its result is kept by
	// the coordinator, so the editors after the first of a workspace, and the
	// daemon core that detected first, do not pay for it again.
	var root, mixFrom string
	if explicitStdlibPath != "" {
		inUse, granted := s.index.claimExplicitStdlib(explicitStdlibPath)
		if !granted {
			s.stdlibConflict = stdlibConflictMessage(explicitStdlibPath, inUse)
			log.Printf("Warning: %s", strings.TrimPrefix(s.stdlibConflict, "Dexter: "))
		}
		root = inUse
		if s.workspaceEvents != nil {
			if err := s.workspaceEvents.SetStdlibRoot(ctx, root); err != nil {
				return nil, err
			}
		} else {
			s.SetStdlibRoot(root)
		}
		// mix of the Elixir install that this editor asked for: formatting
		// is local to the session.
		mixFrom = explicitStdlibPath
	} else {
		root = s.index.DetectStdlib(s.store, s.projectRoot)
		switch {
		case root == "":
		case s.workspaceEvents == nil:
			s.SetStdlibRoot(root)
		case s.StdlibRoot() == "":
			// The workspace found no standard library when it started, and
			// this detection, made later, found one: the user installed it.
			if err := s.workspaceEvents.SetStdlibRoot(ctx, root); err != nil {
				return nil, err
			}
		}
		mixFrom = root
	}
	if root != "" {
		log.Printf("Elixir stdlib at: %s", root)
	}
	s.ReportStdlib()
	s.mixBin = s.index.findMix(mixFrom, initStarted)
	if s.mixBin != "" {
		log.Printf("Mix binary at: %s", s.mixBin)
	}
	s.mixMissing = s.mixBin == ""
	if s.mixMissing {
		log.Printf("Warning: %s", strings.TrimPrefix(mixMissingMessage, "Dexter: "))
	}

	if !s.initialized && s.manageWorkspace {
		s.initialized = true
		s.backgroundReindex()
		s.watchGitHead()
	}

	if params.Capabilities.Window != nil && params.Capabilities.Window.ShowDocument != nil {
		s.showDocumentSupported = params.Capabilities.Window.ShowDocument.Support
	}
	s.workDoneProgress = params.Capabilities.Window != nil && params.Capabilities.Window.WorkDoneProgress
	// Resource operations only exist inside documentChanges, so advertising
	// them implies documentChanges support. Neovim, for one, lists
	// resourceOperations without setting the separate documentChanges flag.
	if ws := params.Capabilities.Workspace; ws != nil && ws.WorkspaceEdit != nil {
		for _, op := range ws.WorkspaceEdit.ResourceOperations {
			if op == "rename" {
				s.renameFileOpsSupported = true
				break
			}
		}
	}
	if params.Capabilities.TextDocument != nil && params.Capabilities.TextDocument.Completion != nil &&
		params.Capabilities.TextDocument.Completion.CompletionItem != nil {
		s.snippetSupport = params.Capabilities.TextDocument.Completion.CompletionItem.SnippetSupport
	}

	result := NewInitializeResult()
	s.debugf("Initialize: capabilities: %+v", result.Capabilities)
	return result, nil
}

// NewInitializeResult is the answer to initialize. It does not depend on the
// client's request: every session of every daemon gets the same one. The
// `dexter lsp` proxy gives it to an editor whose start directory only holds
// other projects, where no daemon answers initialize (see docs/daemon.md).
func NewInitializeResult() *protocol.InitializeResult {
	return &protocol.InitializeResult{
		Capabilities: protocol.ServerCapabilities{
			TextDocumentSync: protocol.TextDocumentSyncOptions{
				OpenClose:         true,
				Change:            protocol.TextDocumentSyncKindFull,
				WillSaveWaitUntil: false,
				Save: &protocol.SaveOptions{
					IncludeText: false,
				},
			},
			DefinitionProvider:         true,
			TypeDefinitionProvider:     true,
			DeclarationProvider:        true,
			ImplementationProvider:     true,
			ReferencesProvider:         true,
			DocumentFormattingProvider: true,
			HoverProvider:              true,
			DocumentHighlightProvider:  true,
			DocumentSymbolProvider:     true,
			WorkspaceSymbolProvider:    true,
			FoldingRangeProvider:       true,
			CodeActionProvider:         true,
			RenameProvider:             &protocol.RenameOptions{PrepareProvider: true},
			CallHierarchyProvider:      true,
			CompletionProvider: &protocol.CompletionOptions{
				TriggerCharacters: []string{"."},
				ResolveProvider:   true,
			},
			SignatureHelpProvider: &protocol.SignatureHelpOptions{
				TriggerCharacters:   []string{"(", ","},
				RetriggerCharacters: []string{")"},
			},
		},
		ServerInfo: &protocol.ServerInfo{
			Name:    "dexter",
			Version: version.Version,
		},
	}
}

func (s *Server) Initialized(ctx context.Context, params *protocol.InitializedParams) error {
	// Workspace reports start now, not in Initialize: before the initialize
	// response, a server must not send requests such as
	// window/workDoneProgress/create. The reporter replays what started
	// earlier, so nothing is lost.
	if s.client != nil {
		detach := s.index.reporter.Attach(s.client, s.workDoneProgress)
		if previous, ok := s.detachReporter.Swap(detach).(func()); ok {
			previous()
		}
		if s.mixMissing {
			notify.Show(ctx, s.client, notify.Warning, mixMissingMessage)
		}
		if s.stdlibConflict != "" {
			notify.Show(ctx, s.client, notify.Warning, s.stdlibConflict)
		}
	}

	// Registered for daemon-backed sessions too. The workspace's native watcher
	// deliberately skips deps/ — one watch per dependency directory would cost
	// thousands of descriptors — while the editor's glob covers it, along with
	// path dependencies. Events from both sources coalesce by path in the one
	// mutation queue, so the overlap costs a map insert, not a second reindex.
	if s.client != nil {
		go func() {
			defer s.index.reporter.Recover("request", "the file watcher registration")
			// An editor that closes the session before it answers must not
			// keep this goroutine, and the session it holds, for ever.
			ctx, cancel := s.clientCallContext()
			defer cancel()
			if err := s.client.RegisterCapability(ctx, &protocol.RegistrationParams{
				Registrations: []protocol.Registration{
					{
						ID:     "dexter-file-watcher",
						Method: "workspace/didChangeWatchedFiles",
						RegisterOptions: protocol.DidChangeWatchedFilesRegistrationOptions{
							Watchers: []protocol.FileSystemWatcher{
								{GlobPattern: "**/*.ex", Kind: protocol.WatchKindCreate + protocol.WatchKindChange + protocol.WatchKindDelete},
								{GlobPattern: "**/*.exs", Kind: protocol.WatchKindCreate + protocol.WatchKindChange + protocol.WatchKindDelete},
							},
						},
					},
				},
			}); err != nil {
				log.Printf("RegisterCapability: %v", err)
			}
		}()
	}
	return nil
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.CloseSession()
	return nil
}

// CloseSession releases resources owned by one LSP client. Daemon transports
// call it even when a client disconnects without the protocol shutdown request.
func (s *Server) CloseSession() {
	s.closeOnce.Do(func() {
		// Lazy starts check this, so that work that outlives the session
		// (a request that ignored its context, a warm-up goroutine) does not
		// start a BEAM or other work for a session that is gone.
		s.sessionClosed.Store(true)
		s.detachFromReporter()
		s.closeBeams()
		s.docs.CloseAll()
	})
}

func (s *Server) Exit(ctx context.Context) error {
	if !s.manageWorkspace {
		if s.conn != nil {
			return s.conn.Close()
		}
		return nil
	}
	os.Exit(0)
	return nil
}

// === Document Sync ===

// prewarmDocument is the index part of the warm-up for an opened document. A
// test replaces it to hold the warm-up at a known point.
var prewarmDocument = (*Server).prewarmGeneratedFunctions

func (s *Server) DidOpen(ctx context.Context, params *protocol.DidOpenTextDocumentParams) error {
	docURI := string(params.TextDocument.URI)
	s.index.renameMu.RLock() // see IndexCoordinator.renameMu
	s.docs.Set(docURI, params.TextDocument.Text)
	s.index.renameMu.RUnlock()
	path := uriToPath(params.TextDocument.URI)

	// Eagerly start the persistent BEAM process so the first format is instant.
	// Skip deps and stdlib files — we don't format those.
	//
	// The part that reads the index is background work that the workspace
	// waits for when it closes: it is accepted here, before the goroutine
	// starts, so that a close that already waited cannot be followed by a
	// query on a closed store (whose connection would then close, and touch
	// the index files, after the close returned). The BEAM start that follows
	// is not waited for, so that closing a workspace does not wait for it.
	if path != "" && isFormattableFile(path) && s.isProjectFile(path) && !s.isDepsFile(path) && s.index.backgroundWork.start() {
		buildRoot := s.findBuildRoot(filepath.Dir(path))
		text := params.TextDocument.Text
		go func(path, buildRoot, text string) {
			defer s.index.reporter.Recover("request", "the warm-up for an opened document")
			func() {
				defer s.index.backgroundWork.done()
				if s.sessionClosed.Load() {
					return // the session closed before the warm-up started
				}
				prewarmDocument(s, path, text)
			}()
			if s.sessionClosed.Load() {
				return // the session closed during the warm-up
			}
			_ = s.getBeamProcess(context.Background(), buildRoot)
			s.startErlangModuleLoad(path)
		}(path, buildRoot, text)
	}

	return nil
}

func (s *Server) DidChange(ctx context.Context, params *protocol.DidChangeTextDocumentParams) error {
	if len(params.ContentChanges) > 0 {
		// Full sync mode — last change contains the full text
		text := params.ContentChanges[len(params.ContentChanges)-1].Text
		s.index.renameMu.RLock() // see IndexCoordinator.renameMu
		s.docs.SetChanged(string(params.TextDocument.URI), text)
		s.index.renameMu.RUnlock()
	}
	return nil
}

func (s *Server) DidClose(ctx context.Context, params *protocol.DidCloseTextDocumentParams) error {
	s.index.renameMu.RLock() // see IndexCoordinator.renameMu
	s.docs.Close(string(params.TextDocument.URI))
	s.index.renameMu.RUnlock()
	// A rename indexes the text of open buffers (see reindexAfterRename). If
	// the editor closes such a buffer without saving it, the disk still has
	// the old text, and the index must follow the disk again. One indexed
	// query on close; the reconcile runs only for such a file.
	if path := uriToPath(params.TextDocument.URI); path != "" && parser.IsElixirFile(path) {
		if mtime, ok := s.store.GetFileMtime(path); ok && mtime == store.BufferMtime {
			s.reconcileFromDisk(path)
		}
	}
	return nil
}

// reconcileFromDisk indexes path again from the disk, or removes it from the
// index when it is gone.
func (s *Server) reconcileFromDisk(path string) {
	if s.workspaceEvents != nil {
		// The runtime stats the path and removes a file that is gone.
		s.workspaceEvents.ReconcileFile(path)
		return
	}
	// Index work that the workspace waits for when it closes (see DidOpen).
	if !s.index.backgroundWork.start() {
		return
	}
	go func() {
		defer s.index.backgroundWork.done()
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			s.RemoveFile(path)
			return
		}
		if err := s.ReconcileFile(path); err != nil {
			log.Printf("Reconcile %s after close: %v", path, err)
		}
	}()
}

func (s *Server) restartBeamForFormatterConfig(path string) {
	buildRoot := s.findBuildRoot(filepath.Dir(path))
	var bp *beamProcess
	s.beamMu.Lock()
	if existing, ok := s.beams[buildRoot]; ok {
		delete(s.beams, buildRoot)
		bp = existing
	}
	s.beamMu.Unlock()
	if bp != nil {
		bp.Close()
		log.Printf("BEAM: restarting for %s (.formatter.exs changed)", buildRoot)
	}
}

func (s *Server) DidSave(ctx context.Context, params *protocol.DidSaveTextDocumentParams) error {
	s.docs.MarkSaved(string(params.TextDocument.URI))
	path := uriToPath(params.TextDocument.URI)
	if path == "" {
		return nil
	}

	// Restart the BEAM process when .formatter.exs changes so the new
	// config is picked up on the next format request.
	if filepath.Base(path) == ".formatter.exs" {
		s.restartBeamForFormatterConfig(path)
		return nil
	}

	if !parser.IsElixirFile(path) {
		return nil
	}
	// After a rename that changed only the case (`mv Foo.ex foo.ex`), an
	// editor can still save its buffer under the old spelling, which a stat
	// finds. Indexed under that spelling, the file would have two rows: the
	// old spelling is removed, and the file is indexed under the one on disk.
	// A save is rare, so it pays the open and fcntl that a watcher event
	// skips.
	if s.workspaceEvents != nil {
		s.workspaceEvents.ReconcileSavedFile(path)
		return nil
	}
	// ReconcileFile waits behind a reconciliation pass in flight. With only
	// the write coordinator's read lock, the save would race the pass's
	// batches for SQLite's write lock and could fail after busy_timeout, and
	// then stay unindexed until the next pass. A failed write is logged, and
	// the file keeps its old mtime for the next pass.
	// Index work that the workspace waits for when it closes (see DidOpen).
	if !s.index.backgroundWork.start() {
		return nil
	}
	go func() {
		defer s.index.backgroundWork.done()
		defer s.index.reporter.Recover("index", "a single-file index update")
		if disk, renamed := pathcase.SpellingBelow(s.projectRoot, path); renamed {
			s.RemoveFile(path)
			path = disk
		}
		_ = s.ReconcileFile(path)
	}()

	return nil
}

func (s *Server) isProjectFile(path string) bool {
	cleaned := filepath.Clean(path)
	return strings.HasPrefix(cleaned, s.projectRoot+string(os.PathSeparator))
}

func isFormattableFile(path string) bool {
	ext := filepath.Ext(path)
	return ext == ".ex" || ext == ".exs" || ext == ".heex"
}

func (s *Server) mixCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	bin := s.mixBin
	if bin == "" {
		bin = "mix"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = s.index.toolEnv(dir, s.mixBin)
	return cmd
}

// === Definition ===

// Definition answers go-to-definition. With definitionStyle "first" it
// answers only the first location, so that an editor which shows a picker
// for several locations (Zed) jumps at once: a function with several heads
// of one arity has a location for each head.
func (s *Server) Definition(ctx context.Context, params *protocol.DefinitionParams) ([]protocol.Location, error) {
	locations, err := s.definition(ctx, params)
	if s.definitionFirst && len(locations) > 1 {
		locations = locations[:1]
	}
	return locations, err
}

func (s *Server) definition(ctx context.Context, params *protocol.DefinitionParams) ([]protocol.Location, error) {
	docURI := string(params.TextDocument.URI)
	if s.debug {
		t0 := time.Now()
		s.debugf("Definition request: uri=%s line=%d col=%d", docURI, params.Position.Line, params.Position.Character)
		defer func() { s.debugf("Definition: total %s", time.Since(t0).Round(time.Microsecond)) }()
	}

	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		return nil, nil
	}

	lines := strings.Split(text, "\n")
	lineNum := int(params.Position.Line)
	col := s.inCol(lines, lineNum, params.Position.Character)

	if lineNum >= len(lines) {
		return nil, nil
	}

	// Get cached tokens for efficient multi-query operations
	tf := s.docs.GetTokenizedFile(docURI)
	if tf == nil {
		tf = NewTokenizedFile(text)
	}

	// Check for @module_attribute reference first
	if attrName := tf.ModuleAttributeAtCursor(lineNum, col); attrName != "" {
		if line, found := FindModuleAttributeDefinition(text, attrName); found {
			return []protocol.Location{{
				URI:   params.TextDocument.URI,
				Range: lineRange(line - 1),
			}}, nil
		}
		return nil, nil
	}

	// A key of a struct literal: `domain` in `%Site{domain: d}`.
	if loc, ok := s.structKeyLocation(tf, uriToPath(params.TextDocument.URI), lineNum, col); ok {
		return []protocol.Location{{URI: pathToURI(loc.FilePath), Range: lineRange(loc.Line - 1)}}, nil
	}

	exprCtx := tf.ExpressionAtCursor(lineNum, col)
	if exprCtx.Empty() {
		return nil, nil
	}

	// Erlang module atom (e.g. :code.all_loaded) — resolve via BEAM process.
	// Check before ExtractModuleAndFunction which doesn't handle atom-prefixed modules.
	if strings.HasPrefix(exprCtx.ModuleRef, ":") {
		erlModule := exprCtx.ModuleRef[1:] // strip the : prefix
		s.debugf("Definition: Erlang module %q function=%q", erlModule, exprCtx.FunctionName)
		return s.erlangDefinition(ctx, uriToPath(params.TextDocument.URI), erlModule, exprCtx.FunctionName)
	}

	moduleRef, functionName := exprCtx.ModuleRef, exprCtx.FunctionName
	if moduleRef != "" {
		if aliasParent, inBlock := tf.ExtractAliasBlockParent(lineNum); inBlock {
			moduleRef = aliasParent + "." + moduleRef
		}
	}

	s.debugf("Definition: module=%q function=%q", moduleRef, functionName)

	// Bare identifier — check variable first (cheap tree-sitter lookup), then functions
	if moduleRef == "" {
		if functionName == "" {
			return nil, nil
		}

		// Variable go-to-definition via tree-sitter.
		// The first occurrence in scope is the definition (pattern/assignment).
		if tree, src, release, ok := s.docs.GetTree(docURI); ok {
			defer release()
			if occs := treesitter.FindVariableOccurrencesWithTree(tree.RootNode(), src, uint(lineNum), uint(col)); len(occs) > 0 {
				s.debugf("Definition: returning variable definition at line %d", occs[0].Line)
				return []protocol.Location{{
					URI:   params.TextDocument.URI,
					Range: lineRange(int(occs[0].Line)),
				}}, nil
			}
		}

		enclosingModule := extractEnclosingModuleFromTokens(tf.source, tf.tokens, lineNum)
		if enclosingModule == "" {
			enclosingModule = tf.FirstDefmodule()
		}
		fullModule, quoted := s.resolveBareFunctionModule(uriToPath(protocol.DocumentURI(docURI)), tf, lineNum, col, functionName)
		if len(quoted) > 0 {
			return storeResultsToLocations(quoted), nil
		}
		s.debugf("Definition: resolved bare %q -> %q", functionName, fullModule)
		if fullModule == "" {
			currentModule := s.store.LookupEnclosingModule(uriToPath(protocol.DocumentURI(docURI)), lineNum+1)
			if provider, functions, found := s.generatedSymbolInScope(currentModule, func() []string {
				return s.enclosingBlockPath(docURI, lineNum, col)
			}, functionName); found {
				if results, precise := s.generatedDefinitionResultsFor(provider.module, provider.beamPath, functions); len(results) > 0 {
					s.debugf("Definition: generated bare %q provider=%s precise=%t", functionName, provider.module, precise)
					return storeResultsToLocations(results), nil
				}
			}
			if loc, ok := s.unknownUseLocation(tf, lineNum, functionName); ok {
				return loc, nil
			}
			s.debugf("Definition: could not resolve bare function %q", functionName)
			return nil, nil
		}

		// Current module — return buffer location directly (works before indexing).
		// In a typespec the bare name is the type, everywhere else the function.
		if fullModule == enclosingModule {
			find := func(name string) (int, bool) { return tf.findDefinitionInModule(name, fullModule, false) }
			if tf.InTypespecAt(lineNum, col) {
				find = func(name string) (int, bool) { return tf.findDefinitionInModule(name, fullModule, true) }
			} else if arity, ok := tf.callArityAt(lineNum, col, functionName); ok {
				// The heads of the module the call resolved to.
				find = func(name string) (int, bool) { return tf.FindFunctionDefinitionArity(name, fullModule, arity) }
			}
			if line, found := find(functionName); found {
				return []protocol.Location{{
					URI:   params.TextDocument.URI,
					Range: lineRange(line - 1),
				}}, nil
			}
		}

		kind := NameKindCallable
		if tf.InTypespecAt(lineNum, col) {
			kind = NameKindType
		}
		arity, hasArity := tf.callArityAt(lineNum, col, functionName)
		results, err := s.LookupName(fullModule, functionName, NameLookupOptions{
			Kind:            kind,
			FollowDelegates: s.followDelegates,
			External:        fullModule != extractEnclosingModuleFromTokens(tf.source, tf.tokens, lineNum),
			CallArity:       arity,
			HasArity:        hasArity,
		})
		if err == nil && len(results) > 0 {
			s.debugf("Definition: found %d semantic result(s) for %s.%s", len(results), fullModule, functionName)
			return nameLocationsToProtocol(results), nil
		}

		currentModule := s.store.LookupEnclosingModule(uriToPath(protocol.DocumentURI(docURI)), lineNum+1)
		if provider, functions, found := s.generatedSymbolInScope(currentModule, func() []string {
			return s.enclosingBlockPath(docURI, lineNum, col)
		}, functionName); found {
			if results, precise := s.generatedDefinitionResultsFor(provider.module, provider.beamPath, functions); len(results) > 0 {
				s.debugf("Definition: generated fallback for bare %q provider=%s precise=%t", functionName, provider.module, precise)
				return storeResultsToLocations(results), nil
			}
		}

		if loc, ok := s.unknownUseLocation(tf, lineNum, functionName); ok {
			return loc, nil
		}

		s.debugf("Definition: no result found for bare function %q in module %q", functionName, fullModule)

		return nil, nil
	}

	// Module.function call — resolve __MODULE__, aliases, and implicit nested-module aliases
	fullModule := s.resolveCursorModule(tf, moduleRef, uriToPath(params.TextDocument.URI), lineNum, col, true)
	if fullModule == "" {
		return nil, nil
	}
	s.debugf("Definition: qualified call resolved %q -> %q", moduleRef, fullModule)

	if functionName != "" {
		kind := NameKindCallable
		if tf.InTypespecAt(lineNum, col) {
			kind = NameKindType
		}
		arity, hasArity := tf.callArityAt(lineNum, col, functionName)
		results, err := s.LookupName(fullModule, functionName, NameLookupOptions{
			Kind:             kind,
			FollowDelegates:  s.followDelegates,
			External:         fullModule != extractEnclosingModuleFromTokens(tf.source, tf.tokens, lineNum),
			FallbackToModule: true,
			CallArity:        arity,
			HasArity:         hasArity,
		})
		if err != nil {
			return nil, nil
		}
		return nameLocationsToProtocol(results), nil
	}

	results, err := s.LookupName(fullModule, "", NameLookupOptions{})
	if err != nil {
		s.debugf("Definition: module fallback lookup failed for %s: %v", fullModule, err)
		return nil, nil
	}
	if len(results) == 0 {
		s.debugf("Definition: module fallback found no source for %s", fullModule)
		return nil, nil
	}
	s.debugf("Definition: module fallback for %s.%s -> %s:%d (%d result(s))", fullModule, functionName, results[0].FilePath, results[0].Line, len(results))
	return nameLocationsToProtocol(results), nil
}

func nameLocationsToProtocol(results []NameLocation) []protocol.Location {
	locations := make([]protocol.Location, 0, len(results))
	for _, result := range results {
		locations = append(locations, protocol.Location{
			URI:   uri.File(result.FilePath),
			Range: lineRange(result.Line - 1),
		})
	}
	return locations
}

func storeResultsToLocations(results []store.LookupResult) []protocol.Location {
	type locKey struct {
		filePath string
		line     int
	}
	seen := make(map[locKey]struct{}, len(results))
	var locations []protocol.Location
	for _, r := range results {
		k := locKey{r.FilePath, r.Line}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		locations = append(locations, protocol.Location{
			URI:   uri.File(r.FilePath),
			Range: lineRange(r.Line - 1), // LSP lines are 0-based
		})
	}
	return locations
}

var typeKinds = map[string]bool{"type": true, "typep": true, "opaque": true}

// publicOnly applies the same strict visibility rule as
// store.LookupPublicFunction after a delegate lookup has followed the public
// defdelegate to its final definition.
func publicOnly(results []store.LookupResult) []store.LookupResult {
	public := results[:0]
	for _, r := range results {
		if parser.IsFunctionKind(r.Kind) && !parser.IsPrivateFunctionKind(r.Kind) ||
			r.Kind == "defstruct" || r.Kind == "defexception" || r.Kind == "type" || r.Kind == "opaque" {
			public = append(public, r)
		}
	}
	return public
}

// filterOutPrivate drops private definitions from a lookup whose call site is
// outside the defining module. A module can export a public def and keep a
// private helper of the same name — Ecto.Schema does exactly this with
// `defmacro field/3` and `defp field/4` — and only the public one is reachable
// from a remote or imported call.
//
// If every result is private the results are returned unchanged: the call does
// not compile in Elixir, but a jump to the private helper is a better answer
// than none. Callers must apply this only when the call site's enclosing module
// differs from the module that was looked up.
func filterOutPrivate(results []store.LookupResult) []store.LookupResult {
	for _, r := range results {
		if !parser.IsPrivateFunctionKind(r.Kind) {
			return filterPublic(results)
		}
	}
	return results
}

// Store lookups and quotedDefs.lookup both return request-owned slices.
func filterPublic(results []store.LookupResult) []store.LookupResult {
	return slices.DeleteFunc(results, func(r store.LookupResult) bool { return parser.IsPrivateFunctionKind(r.Kind) })
}

func filterCallables(results []store.LookupResult) []store.LookupResult {
	return slices.DeleteFunc(results, func(r store.LookupResult) bool { return !parser.IsFunctionKind(r.Kind) })
}

func filterPublicCallables(results []store.LookupResult) []store.LookupResult {
	return slices.DeleteFunc(results, func(r store.LookupResult) bool {
		return !parser.IsFunctionKind(r.Kind) || parser.IsPrivateFunctionKind(r.Kind)
	})
}

// byKindForContext picks the definitions that match how the name is written:
// types inside a typespec, everything else outside one.
// byArityAt keeps the results of the arity of the call of name at the
// cursor, or all of them when it cannot be read or none has it: the hover on
// `|> Oban.insert!()` is the one of the insert!/1 head, not of insert!/2.
func byArityAt(tf *TokenizedFile, lineNum, col int, name string, results []store.LookupResult) []store.LookupResult {
	arity, ok := tf.callArityAt(lineNum, col, name)
	if !ok {
		return results
	}
	return filterArity(results, NameLookupOptions{CallArity: arity, HasArity: true})
}

func byKindForContext(tf *TokenizedFile, lineNum, col int, results []store.LookupResult) []store.LookupResult {
	if tf.InTypespecAt(lineNum, col) {
		return filterToTypes(results)
	}
	return filterOutTypes(results)
}

// filterToTypes is the mirror of filterOutTypes, for a name written inside a
// typespec: there `Mod.schema()` names the type, so the type definitions are
// the answer and a function of the same name is not. Results are returned
// unchanged when the module declares no such type.
func filterToTypes(results []store.LookupResult) []store.LookupResult {
	var types []store.LookupResult
	for _, r := range results {
		if typeKinds[r.Kind] {
			types = append(types, r)
		}
	}
	if len(types) > 0 {
		return types
	}
	return results
}

func filterOutTypes(results []store.LookupResult) []store.LookupResult {
	var nonTypes []store.LookupResult
	for _, r := range results {
		if !typeKinds[r.Kind] {
			nonTypes = append(nonTypes, r)
		}
	}
	if len(nonTypes) > 0 {
		return nonTypes
	}
	return results
}

func (s *Server) erlangBuildRoot(filePath string) string {
	if filePath != "" {
		return s.findBuildRoot(filepath.Dir(filePath))
	}
	return s.findBuildRoot(s.projectRoot)
}

func erlangRuntimeKey(info *ErlangRuntimeInfo) string {
	if info == nil {
		return ""
	}
	return info.OTPRelease + "\x00" + info.CodeRootDir
}

func decodeErlangModuleNames(payload []byte) ([]string, error) {
	reader := bytes.NewReader(payload)
	var count uint16
	if err := binary.Read(reader, binary.BigEndian, &count); err != nil {
		return nil, fmt.Errorf("read module count: %w", err)
	}

	names := make([]string, 0, count)
	for i := 0; i < int(count); i++ {
		var nameLen uint16
		if err := binary.Read(reader, binary.BigEndian, &nameLen); err != nil {
			return nil, fmt.Errorf("read module name length: %w", err)
		}
		nameBuf := make([]byte, nameLen)
		if _, err := io.ReadFull(reader, nameBuf); err != nil {
			return nil, fmt.Errorf("read module name: %w", err)
		}
		names = append(names, string(nameBuf))
	}

	return names, nil
}

func (s *Server) clearErlangWarmup(runtimeKey string, readyCh chan struct{}) {
	var notifyCh chan struct{}

	s.erlangRuntimeMu.Lock()
	cache := s.erlangRuntimeCache[runtimeKey]
	if cache != nil && cache.readyCh == readyCh {
		cache.loading = false
		notifyCh = cache.readyCh
		cache.readyCh = nil
	}
	s.erlangRuntimeMu.Unlock()

	if notifyCh != nil {
		close(notifyCh)
	}
}

func (s *Server) completeErlangWarmup(buildRoot string, names []string) {
	moduleNames := make(map[string]bool, len(names))
	for _, name := range names {
		moduleNames[name] = true
	}

	var notifyCh chan struct{}
	s.erlangRuntimeMu.Lock()
	state := s.erlangBuildRoots[buildRoot]
	if state == nil || state.runtimeKey == "" {
		s.erlangRuntimeMu.Unlock()
		return
	}

	cache := s.erlangRuntimeCache[state.runtimeKey]
	if cache == nil {
		cache = &erlangRuntimeCache{exports: make(map[string][]ErlangExport)}
		s.erlangRuntimeCache[state.runtimeKey] = cache
	}
	if cache.exports == nil {
		cache.exports = make(map[string][]ErlangExport)
	}
	cache.moduleNames = moduleNames
	cache.loading = false
	notifyCh = cache.readyCh
	cache.readyCh = nil
	s.erlangRuntimeMu.Unlock()

	if notifyCh != nil {
		close(notifyCh)
	}
}

func (s *Server) failErlangWarmup(buildRoot string) {
	var notifyCh chan struct{}

	s.erlangRuntimeMu.Lock()
	state := s.erlangBuildRoots[buildRoot]
	if state != nil && state.runtimeKey != "" {
		if cache := s.erlangRuntimeCache[state.runtimeKey]; cache != nil {
			cache.loading = false
			notifyCh = cache.readyCh
			cache.readyCh = nil
		}
	}
	s.erlangRuntimeMu.Unlock()

	if notifyCh != nil {
		close(notifyCh)
	}
}

func (s *Server) handleBeamNotification(buildRoot string, notification beamNotification) {
	switch notification.op {
	case beamNotificationOTPModulesReady:
		names, err := decodeErlangModuleNames(notification.payload)
		if err != nil {
			log.Printf("failed to decode Erlang module notification: %v", err)
			s.failErlangWarmup(buildRoot)
			return
		}
		s.completeErlangWarmup(buildRoot, names)

	case beamNotificationOTPModulesFailed:
		if len(notification.payload) > 0 {
			log.Printf("failed to warm Erlang modules: %s", strings.TrimSpace(string(notification.payload)))
		} else {
			log.Printf("failed to warm Erlang modules")
		}
		s.failErlangWarmup(buildRoot)
	}
}

// erlangHover fetches documentation for an Erlang module/function via the
// BEAM process's CodeIntel service.
func (s *Server) erlangHover(ctx context.Context, filePath, module, function string) (*protocol.Hover, error) {
	buildRoot := s.erlangBuildRoot(filePath)
	bp := s.getBeamProcess(ctx, buildRoot)
	if bp == nil {
		return nil, nil
	}
	if err := bp.Ready(ctx); err != nil {
		return nil, nil
	}

	doc, err := bp.ErlangDocs(ctx, module, function, -1)
	if err != nil || doc == "" {
		return nil, nil
	}

	return &protocol.Hover{
		Contents: protocol.MarkupContent{
			Kind:  protocol.Markdown,
			Value: doc,
		},
	}, nil
}

// erlangDefinition resolves an Erlang module/function to its .erl source via
// the BEAM process's CodeIntel service.
func (s *Server) erlangDefinition(ctx context.Context, filePath, module, function string) ([]protocol.Location, error) {
	buildRoot := s.erlangBuildRoot(filePath)
	bp := s.getBeamProcess(ctx, buildRoot)
	if bp == nil {
		s.debugf("Definition: no BEAM process available for Erlang resolution")
		return nil, nil
	}
	if err := bp.Ready(ctx); err != nil {
		s.debugf("Definition: BEAM process not ready: %v", err)
		return nil, nil
	}

	result, err := bp.ErlangSource(ctx, module, function, -1)
	if err != nil {
		s.debugf("Definition: Erlang source lookup failed: %v", err)
		return nil, nil
	}

	line := result.Line
	if line > 0 {
		line-- // convert 1-based to 0-based for LSP
	}

	return []protocol.Location{{
		URI:   uri.File(result.File),
		Range: lineRange(line),
	}}, nil
}

// startErlangModuleLoad kicks off a background warmup for the current file's
// runtime. Build roots first resolve to a runtime fingerprint, then runtime
// caches (OTP module names + exports) are loaded once per runtime.
func (s *Server) startErlangModuleLoad(filePath string) {
	if s.sessionClosed.Load() {
		return
	}
	buildRoot := s.erlangBuildRoot(filePath)

	s.erlangRuntimeMu.Lock()
	state, ok := s.erlangBuildRoots[buildRoot]
	if !ok {
		state = &erlangBuildRootState{}
		s.erlangBuildRoots[buildRoot] = state
	}

	if state.runtimeKey != "" {
		runtimeKey := state.runtimeKey
		cache := s.erlangRuntimeCache[runtimeKey]
		switch {
		case cache != nil && cache.moduleNames != nil:
			s.erlangRuntimeMu.Unlock()
			return
		case cache != nil && cache.loading:
			s.erlangRuntimeMu.Unlock()
			return
		default:
			if cache == nil {
				cache = &erlangRuntimeCache{exports: make(map[string][]ErlangExport)}
				s.erlangRuntimeCache[runtimeKey] = cache
			}
			if cache.exports == nil {
				cache.exports = make(map[string][]ErlangExport)
			}
			cache.loading = true
			cache.readyCh = make(chan struct{})
			readyCh := cache.readyCh
			s.erlangRuntimeMu.Unlock()
			go func() {
				defer s.index.reporter.Recover("beam", "the Erlang module warm-up", func(any) { s.clearErlangWarmup(runtimeKey, readyCh) })
				s.loadErlangRuntimeCache(buildRoot, runtimeKey, readyCh)
			}()
			return
		}
	}

	if state.loading {
		s.erlangRuntimeMu.Unlock()
		return
	}

	state.loading = true
	s.erlangRuntimeMu.Unlock()
	go func() {
		defer s.index.reporter.Recover("beam", "the Erlang runtime detection", func(any) {
			s.erlangRuntimeMu.Lock()
			if state := s.erlangBuildRoots[buildRoot]; state != nil {
				state.loading = false
			}
			s.erlangRuntimeMu.Unlock()
		})
		s.resolveErlangRuntime(buildRoot)
	}()
}

func (s *Server) resolveErlangRuntime(buildRoot string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	bp := s.getBeamProcess(ctx, buildRoot)
	if bp == nil {
		s.erlangRuntimeMu.Lock()
		if state := s.erlangBuildRoots[buildRoot]; state != nil {
			state.loading = false
		}
		s.erlangRuntimeMu.Unlock()
		return
	}
	if err := bp.Ready(ctx); err != nil {
		s.erlangRuntimeMu.Lock()
		if state := s.erlangBuildRoots[buildRoot]; state != nil {
			state.loading = false
		}
		s.erlangRuntimeMu.Unlock()
		return
	}

	info, err := bp.ErlangRuntimeInfo(ctx)
	if err != nil {
		s.erlangRuntimeMu.Lock()
		if state := s.erlangBuildRoots[buildRoot]; state != nil {
			state.loading = false
		}
		s.erlangRuntimeMu.Unlock()
		return
	}

	runtimeKey := erlangRuntimeKey(info)
	if runtimeKey == "" {
		s.erlangRuntimeMu.Lock()
		if state := s.erlangBuildRoots[buildRoot]; state != nil {
			state.loading = false
		}
		s.erlangRuntimeMu.Unlock()
		return
	}

	startLoad := false
	var readyCh chan struct{}
	s.erlangRuntimeMu.Lock()
	state := s.erlangBuildRoots[buildRoot]
	if state == nil {
		state = &erlangBuildRootState{}
		s.erlangBuildRoots[buildRoot] = state
	}
	state.runtimeKey = runtimeKey
	state.loading = false

	cache := s.erlangRuntimeCache[runtimeKey]
	if cache == nil {
		cache = &erlangRuntimeCache{
			otpRelease:  info.OTPRelease,
			codeRootDir: info.CodeRootDir,
			exports:     make(map[string][]ErlangExport),
		}
		s.erlangRuntimeCache[runtimeKey] = cache
	}
	if cache.exports == nil {
		cache.exports = make(map[string][]ErlangExport)
	}
	if cache.otpRelease == "" {
		cache.otpRelease = info.OTPRelease
	}
	if cache.codeRootDir == "" {
		cache.codeRootDir = info.CodeRootDir
	}
	if cache.moduleNames == nil && !cache.loading {
		cache.loading = true
		cache.readyCh = make(chan struct{})
		readyCh = cache.readyCh
		startLoad = true
	}
	s.erlangRuntimeMu.Unlock()

	if startLoad {
		go func() {
			defer s.index.reporter.Recover("beam", "the Erlang module warm-up", func(any) { s.clearErlangWarmup(runtimeKey, readyCh) })
			s.loadErlangRuntimeCache(buildRoot, runtimeKey, readyCh)
		}()
	}
}

func (s *Server) loadErlangRuntimeCache(buildRoot, runtimeKey string, readyCh chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	bp := s.getBeamProcess(ctx, buildRoot)
	if bp == nil {
		s.clearErlangWarmup(runtimeKey, readyCh)
		return
	}
	if err := bp.Ready(ctx); err != nil {
		s.clearErlangWarmup(runtimeKey, readyCh)
		return
	}

	if err := bp.WarmOTPModuleNames(ctx); err != nil {
		log.Printf("failed to start OTP module warmup: %v", err)
		s.clearErlangWarmup(runtimeKey, readyCh)
		return
	}

	select {
	case <-readyCh:
		return
	case <-ctx.Done():
		s.clearErlangWarmup(runtimeKey, readyCh)
		return
	}
}

func (s *Server) erlangModuleNamesForFile(filePath string) map[string]bool {
	buildRoot := s.erlangBuildRoot(filePath)

	s.erlangRuntimeMu.Lock()
	defer s.erlangRuntimeMu.Unlock()

	state := s.erlangBuildRoots[buildRoot]
	if state == nil || state.runtimeKey == "" {
		return nil
	}
	cache := s.erlangRuntimeCache[state.runtimeKey]
	if cache == nil {
		return nil
	}
	return cache.moduleNames
}

func (s *Server) erlangModulesAvailable(filePath string) bool {
	moduleNames := s.erlangModuleNamesForFile(filePath)
	return moduleNames != nil
}

// getErlangExports returns the cached exports for an Erlang module, fetching
// from the BEAM on first access. Export caches are shared across build roots
// that resolve to the same runtime fingerprint.
func (s *Server) getErlangExports(ctx context.Context, filePath, module string) []ErlangExport {
	buildRoot := s.erlangBuildRoot(filePath)

	s.erlangRuntimeMu.Lock()
	state := s.erlangBuildRoots[buildRoot]
	if state == nil || state.runtimeKey == "" {
		s.erlangRuntimeMu.Unlock()
		s.startErlangModuleLoad(filePath)
		return nil
	}

	runtimeKey := state.runtimeKey
	cache := s.erlangRuntimeCache[runtimeKey]
	if cache == nil || cache.moduleNames == nil {
		s.erlangRuntimeMu.Unlock()
		s.startErlangModuleLoad(filePath)
		return nil
	}
	if exports, ok := cache.exports[module]; ok {
		s.erlangRuntimeMu.Unlock()
		return exports
	}
	s.erlangRuntimeMu.Unlock()

	bp := s.getBeamProcess(ctx, buildRoot)
	if bp == nil {
		return nil
	}
	if err := bp.Ready(ctx); err != nil {
		return nil
	}

	exports, err := bp.ErlangExports(ctx, module)
	if err != nil {
		return nil
	}

	s.erlangRuntimeMu.Lock()
	cache = s.erlangRuntimeCache[runtimeKey]
	if cache != nil {
		if cache.exports == nil {
			cache.exports = make(map[string][]ErlangExport)
		}
		cache.exports[module] = exports
	}
	s.erlangRuntimeMu.Unlock()
	return exports
}

func lineRange(line int) protocol.Range {
	return protocol.Range{
		Start: protocol.Position{Line: uint32(line), Character: 0},
		End:   protocol.Position{Line: uint32(line), Character: 0},
	}
}

// nthLine returns the n-th line (0-based) from text without splitting the
// entire string. The bool indicates whether the line was found.
func nthLine(text string, n int) (string, bool) {
	start := 0
	for i := 0; i < n; i++ {
		idx := strings.IndexByte(text[start:], '\n')
		if idx < 0 {
			return "", false
		}
		start += idx + 1
	}
	end := strings.IndexByte(text[start:], '\n')
	if end < 0 {
		return text[start:], true
	}
	return text[start : start+end], true
}

// findMixRoot walks up from dir looking for the nearest mix.exs.
func findMixRoot(dir string) string {
	for {
		if _, err := os.Stat(filepath.Join(dir, "mix.exs")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// uriToPath returns the clean file path that a file URI names, or "" for a
// URI that is not a file URI. An editor sends such URIs too: VS Code sends
// `untitled:` buffers to a server whose document selector has no scheme. The
// handlers treat "" as a document with no file: it has no index rows and no
// rename, and buffer-only features still work. uri.URI.Filename panics on
// such a URI, and a panic in a handler goroutine ends the daemon and every
// editor's session with it, so nothing may call it on an editor's URI.
func uriToPath(u protocol.DocumentURI) string {
	_, path := docKeyPath(string(u))
	return path
}

// === No-op implementations for unused Server interface methods ===

func (s *Server) WorkDoneProgressCancel(ctx context.Context, params *protocol.WorkDoneProgressCancelParams) error {
	return nil
}
func (s *Server) LogTrace(ctx context.Context, params *protocol.LogTraceParams) error { return nil }
func (s *Server) SetTrace(ctx context.Context, params *protocol.SetTraceParams) error { return nil }
func (s *Server) CodeAction(ctx context.Context, params *protocol.CodeActionParams) ([]protocol.CodeAction, error) {
	docURI := string(params.TextDocument.URI)
	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		return nil, nil
	}

	lines := strings.Split(text, "\n")
	lineNum := int(params.Range.Start.Line)
	if lineNum >= len(lines) {
		return nil, nil
	}

	// Find the full dotted expression at the cursor so that "DocuSign.Client.request"
	// gives us the complete module reference, not just the segment under the cursor.
	col := s.inCol(lines, lineNum, params.Range.Start.Character)
	tf := s.docs.GetTokenizedFile(docURI)
	if tf == nil {
		tf = NewTokenizedFile(text)
	}

	exprCtx := tf.FullExpressionAtCursor(lineNum, col)
	if exprCtx.Empty() {
		return nil, nil
	}

	moduleRef := exprCtx.ModuleRef
	exprStart := exprCtx.ExprStart
	// Alias edits replace the receiver on this line. A split call can
	// resolve to a receiver on an earlier line.
	if moduleRef == "" || exprStart < 0 || exprStart > len(lines[lineNum]) ||
		!strings.HasPrefix(lines[lineNum][exprStart:], moduleRef) {
		return nil, nil
	}

	aliases := s.aliasesAt(tf, lineNum, col)

	// Check if the first segment is already aliased — if so, the reference
	// already resolves and no code action is needed.
	firstSegment := moduleRef
	if dot := strings.IndexByte(moduleRef, '.'); dot >= 0 {
		firstSegment = moduleRef[:dot]
	}
	if _, aliased := aliases[firstSegment]; aliased {
		return nil, nil
	}

	insertLine, indent := findAliasInsertPoint(lines)
	var actions []protocol.CodeAction

	// Case 1: Fully qualified module in the store (e.g. "MyApp.RandomAPI.Client").
	// Offer to alias it and replace the usage with the short form.
	if strings.Contains(moduleRef, ".") {
		exists, err := s.store.ModuleExists(ctx, moduleRef)
		if err != nil {
			return nil, err
		}
		if exists {
			lastSegment := moduleLastSegment(moduleRef)
			aliasText := indent + "alias " + moduleRef + "\n"

			var edits []protocol.TextEdit
			// Insert the alias line
			edits = append(edits, protocol.TextEdit{
				Range: protocol.Range{
					Start: protocol.Position{Line: uint32(insertLine), Character: 0},
					End:   protocol.Position{Line: uint32(insertLine), Character: 0},
				},
				NewText: aliasText,
			})
			// Replace the qualified module reference with the short name
			edits = append(edits, protocol.TextEdit{
				Range: protocol.Range{
					Start: s.outPos(lines, lineNum, exprStart),
					End:   s.outPos(lines, lineNum, exprStart+len(moduleRef)),
				},
				NewText: lastSegment,
			})
			actions = append(actions, protocol.CodeAction{
				Title: "Add alias " + moduleRef,
				Kind:  protocol.QuickFix,
				Edit: &protocol.WorkspaceEdit{
					Changes: map[protocol.DocumentURI][]protocol.TextEdit{
						protocol.DocumentURI(docURI): edits,
					},
				},
			})
		}
	}

	if len(actions) > 0 {
		return actions, nil
	}

	// Editors may request these automatically for the lightbulb. Bound the
	// picker even for common short names with thousands of matches.
	const aliasActionLimit = 100
	modules, err := s.store.AliasCandidates(ctx, moduleRef, aliasActionLimit)
	if err != nil {
		return nil, err
	}
	// For Api.Client, alias MyApp.Api so the existing reference resolves.
	tail := moduleRef[len(firstSegment):]
	for _, module := range modules {
		target := strings.TrimSuffix(module, tail)
		actions = append(actions, protocol.CodeAction{
			Title: "Add alias " + target,
			Kind:  protocol.QuickFix,
			Edit: &protocol.WorkspaceEdit{
				Changes: map[protocol.DocumentURI][]protocol.TextEdit{
					params.TextDocument.URI: {{
						Range:   lineRange(insertLine),
						NewText: indent + "alias " + target + "\n",
					}},
				},
			},
		})
	}
	return actions, nil
}

// findAliasInsertPoint returns the 0-based line number where a new alias should
// be inserted and the indentation prefix to use. Places it after the last
// existing alias/import/use block, matching their indentation.
func findAliasInsertPoint(lines []string) (insertLine int, indent string) {
	lastDirective := -1
	lastIndent := "  " // default to two spaces
	moduleLineFound := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "defmodule ") {
			moduleLineFound = true
			if lastDirective < 0 {
				lastDirective = i
			}
			continue
		}
		if moduleLineFound {
			if strings.HasPrefix(trimmed, "alias ") || strings.HasPrefix(trimmed, "import ") ||
				strings.HasPrefix(trimmed, "use ") || strings.HasPrefix(trimmed, "require ") {
				lastDirective = i
				lastIndent = line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			}
		}
	}
	if lastDirective >= 0 {
		return lastDirective + 1, lastIndent
	}
	return 0, lastIndent
}
func (s *Server) CodeLens(ctx context.Context, params *protocol.CodeLensParams) ([]protocol.CodeLens, error) {
	return nil, nil
}
func (s *Server) CodeLensResolve(ctx context.Context, params *protocol.CodeLens) (*protocol.CodeLens, error) {
	return nil, nil
}
func (s *Server) ColorPresentation(ctx context.Context, params *protocol.ColorPresentationParams) ([]protocol.ColorPresentation, error) {
	return nil, nil
}
func (s *Server) Completion(ctx context.Context, params *protocol.CompletionParams) (result *protocol.CompletionList, err error) {
	docURI := string(params.TextDocument.URI)
	filePath := uriToPath(params.TextDocument.URI)
	if s.debug {
		started := time.Now()
		s.debugf("Completion request: uri=%s line=%d col=%d", docURI, params.Position.Line, params.Position.Character)
		defer func() {
			items := 0
			if result != nil {
				items = len(result.Items)
			}
			s.debugf("Completion: total %s (%d items)", time.Since(started).Round(time.Microsecond), items)
		}()
	}

	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		return nil, nil
	}

	lines := strings.Split(text, "\n")
	lineNum := int(params.Position.Line)
	col := s.inCol(lines, lineNum, params.Position.Character)

	if lineNum >= len(lines) {
		return nil, nil
	}

	tf := s.docs.GetTokenizedFile(docURI)
	if tf == nil {
		tf = NewTokenizedFile(text)
	}

	completionCtx := tf.CompletionContextAtCursor(lineNum, col)
	prefix, afterDot, prefixStartCol := completionCtx.Prefix, completionCtx.AfterDot, completionCtx.StartCol

	// Inside a multi-line alias block: complete child module segments under the parent.
	if aliasParent, inBlock := tf.ExtractAliasBlockParent(lineNum); inBlock {
		searchParent := aliasParent
		segmentPrefix := prefix
		labelPrefix := ""

		if afterDot && prefix != "" {
			searchParent = aliasParent + "." + prefix
			segmentPrefix = ""
			labelPrefix = prefix + "."
		} else if prefix != "" {
			if dotIdx := strings.LastIndexByte(prefix, '.'); dotIdx >= 0 {
				searchParent = aliasParent + "." + prefix[:dotIdx]
				segmentPrefix = prefix[dotIdx+1:]
				labelPrefix = prefix[:dotIdx+1]
			}
		}

		segments, err := s.store.SearchSubmoduleSegments(searchParent, segmentPrefix)
		if err != nil {
			return nil, nil
		}
		var items []protocol.CompletionItem
		for _, segment := range segments {
			items = append(items, protocol.CompletionItem{
				Label:  labelPrefix + segment,
				Kind:   protocol.CompletionItemKindModule,
				Detail: searchParent + "." + segment,
			})
		}
		if len(items) == 0 {
			return nil, nil
		}
		return &protocol.CompletionList{
			IsIncomplete: len(items) >= 100,
			Items:        items,
		}, nil
	}

	if prefix == "" && !afterDot {
		return nil, nil
	}

	// Range covering the already-typed prefix through cursor — used for
	// textEdit on module items so the editor replaces rather than appends.
	prefixRange := protocol.Range{
		Start: s.outPos(lines, lineNum, prefixStartCol),
		End:   s.outPos(lines, lineNum, col),
	}
	inPipe := IsPipeContext(lines[lineNum], prefixStartCol)

	// Erlang module/function completions (prefix starts with ":")
	if strings.HasPrefix(prefix, ":") {
		s.startErlangModuleLoad(filePath)
		if !s.erlangModulesAvailable(filePath) {
			return nil, nil
		}
		moduleNames := s.erlangModuleNamesForFile(filePath)
		if moduleNames == nil {
			return nil, nil
		}
		erlPrefix := prefix[1:] // strip leading colon
		var items []protocol.CompletionItem

		if afterDot || strings.Contains(erlPrefix, ".") {
			// :module.func — complete exported functions
			var erlModule, erlFuncPrefix string
			if dotIdx := strings.IndexByte(erlPrefix, '.'); dotIdx >= 0 {
				erlModule = erlPrefix[:dotIdx]
				erlFuncPrefix = erlPrefix[dotIdx+1:]
			} else {
				erlModule = erlPrefix
			}
			if moduleNames[erlModule] {
				for _, e := range s.getErlangExports(ctx, filePath, erlModule) {
					if strings.HasPrefix(e.Function, erlFuncPrefix) {
						item := protocol.CompletionItem{
							Label:  e.Function,
							Kind:   protocol.CompletionItemKindFunction,
							Detail: fmt.Sprintf(":%s.%s/%d", erlModule, e.Function, e.Arity),
						}
						applySnippet(&item, e.Function, e.Arity, e.Params, "", inPipe, s.snippetSupport)
						items = append(items, item)
					}
				}
			}
		} else {
			// :mod — complete module names
			for name := range moduleNames {
				if strings.HasPrefix(name, erlPrefix) {
					items = append(items, protocol.CompletionItem{
						Label:  ":" + name,
						Kind:   protocol.CompletionItemKindModule,
						Detail: "Erlang module",
						TextEdit: &protocol.TextEdit{
							Range:   prefixRange,
							NewText: ":" + name,
						},
					})
				}
			}
		}

		if len(items) == 0 {
			return nil, nil
		}
		return &protocol.CompletionList{
			IsIncomplete: len(items) >= 100,
			Items:        items,
		}, nil
	}

	moduleRef, funcPrefix := ExtractModuleAndFunction(prefix)

	// "Module.func." or "variable." — dot after a function call result or
	// map/struct field access. We have no type info to complete the result.
	if afterDot && (funcPrefix != "" || moduleRef == "") {
		return nil, nil
	}

	var items []protocol.CompletionItem

	if moduleRef != "" && (afterDot || funcPrefix != "") {
		resolved := s.resolveCursorModule(tf, moduleRef, filePath, lineNum, col, true)
		if resolved == "" {
			return nil, nil
		}
		results, err := s.store.ListModuleFunctions(resolved, true)
		if err != nil {
			return nil, nil
		}
		seen := make(map[string]bool, len(results))
		for _, r := range results {
			if funcPrefix != "" && !strings.HasPrefix(r.Function, funcPrefix) {
				continue
			}
			seen[funcKey(r.Function, r.Arity)] = true
			item := protocol.CompletionItem{
				Label:  r.Function,
				Kind:   kindToCompletionItemKind(r.Kind),
				Detail: r.Kind,
				Data: map[string]interface{}{
					"filePath": r.FilePath,
					"line":     r.Line,
				},
			}
			applySnippet(&item, r.Function, r.Arity, r.Params, r.Kind, inPipe, s.snippetSupport)
			items = append(items, item)
		}

		s.addGeneratedFunctionCompletions(resolved, "", funcPrefix, seen, &items, inPipe, s.snippetSupport)
		// What `use` injects, from source, when no current compiled module
		// lists it: before the first compile, or after an edit since.
		if !s.hasCurrentBeam(resolved) {
			s.addInjectedFunctionCompletions(resolved, funcPrefix, seen, &items, inPipe)
		}

		if afterDot {
			segments, err := s.store.SearchSubmoduleSegments(resolved, funcPrefix)
			if err == nil {
				for _, segment := range segments {
					items = append(items, protocol.CompletionItem{
						Label:  segment,
						Kind:   protocol.CompletionItemKindModule,
						Detail: resolved + "." + segment,
					})
				}
			}
		}
	} else if moduleRef != "" {
		aliases := s.aliasesAt(tf, lineNum, col)
		seenModules := make(map[string]bool)

		addModuleItem := func(label, detail string) {
			if seenModules[label] {
				return
			}
			seenModules[label] = true
			items = append(items, protocol.CompletionItem{
				Label:  label,
				Kind:   protocol.CompletionItemKindModule,
				Detail: detail,
				TextEdit: &protocol.TextEdit{
					Range:   prefixRange,
					NewText: label,
				},
			})
		}

		for shortName, fullModule := range aliases {
			if strings.HasPrefix(shortName, moduleRef) {
				addModuleItem(shortName, fullModule)
			}
		}

		if parts := strings.SplitN(moduleRef, ".", 2); len(parts) == 2 {
			if resolved, ok := aliases[parts[0]]; ok {
				resolvedPrefix := resolved + "." + parts[1]
				aliasResults, err := s.store.SearchModules(resolvedPrefix)
				if err == nil {
					for _, r := range aliasResults {
						label := parts[0] + strings.TrimPrefix(r.Module, resolved)
						addModuleItem(label, r.Module)
					}
				}
			}
		}

		if dotIdx := strings.LastIndexByte(moduleRef, '.'); dotIdx >= 0 {
			parentModule := moduleRef[:dotIdx]
			segmentPrefix := moduleRef[dotIdx+1:]
			if resolved := s.resolveCursorModule(tf, parentModule, filePath, lineNum, col, true); resolved != "" {
				segments, err := s.store.SearchSubmoduleSegments(resolved, segmentPrefix)
				if err == nil {
					for _, segment := range segments {
						label := parentModule + "." + segment
						addModuleItem(label, resolved+"."+segment)
					}
				}
			}
		}

		results, err := s.store.SearchModules(moduleRef)
		if err != nil {
			return nil, nil
		}
		for _, r := range results {
			addModuleItem(r.Module, "module")
		}
	} else if funcPrefix != "" {
		seen := make(map[string]bool)
		enclosing := extractEnclosingModuleFromTokens(tf.source, tf.tokens, lineNum)
		var quotes quoteSpans
		offset := parser.LineColToOffset(tf.lineStarts, lineNum, col)
		quotes.local(s, tf, enclosing, offset).addCompletions(funcPrefix, seen, &items, inPipe, s.snippetSupport)
		for _, bf := range findBufferFunctionsFromTokens(tf.source, tf.tokens, enclosing) {
			key := funcKey(bf.Name, bf.Arity)
			if strings.HasPrefix(bf.Name, funcPrefix) && !seen[key] {
				seen[key] = true
				item := protocol.CompletionItem{
					Label:  bf.Name,
					Kind:   kindToCompletionItemKind(bf.Kind),
					Detail: bf.Kind,
				}
				applySnippet(&item, bf.Name, bf.Arity, bf.Params, bf.Kind, inPipe, s.snippetSupport)
				items = append(items, item)
			}
		}

		scope := s.visibleImports(tf, lineNum, offset)
		for _, defs := range scope.inline {
			defs.addCompletions(funcPrefix, seen, &items, inPipe, s.snippetSupport)
		}
		for _, imp := range scope.imports {
			s.addImportCompletions(imp.module, imp.filter, funcPrefix, seen, &items, inPipe, s.snippetSupport)
		}
		if !hasKernelImport(scope.imports) {
			s.addImportCompletions("Kernel", parser.ImportOptions{}, funcPrefix, seen, &items, inPipe, s.snippetSupport)
		}
		if currentModule := s.store.LookupEnclosingModule(filePath, lineNum+1); currentModule != "" {
			s.addGeneratedFunctionCompletions(currentModule, "", funcPrefix, seen, &items, inPipe, s.snippetSupport)
			// DSL macros are injected by provider modules that only the compiled
			// attributes name, so static use-chain resolution never reaches them.
			// Which ones are in scope depends on the do block the cursor sits in;
			// the walk is deferred because most modules have no DSL extensions.
			for _, provider := range s.dslProvidersInScope(currentModule, func() []string {
				return s.enclosingBlockPath(docURI, lineNum, col)
			}) {
				s.addGeneratedFunctionCompletions(provider.module, provider.beamPath, funcPrefix, seen, &items, inPipe, s.snippetSupport)
			}
		}

		// Variables in scope via tree-sitter
		var varsInScope []string
		if tree, src, release, ok := s.docs.GetTree(docURI); ok {
			defer release()
			varsInScope = treesitter.FindVariablesInScopeWithTree(tree.RootNode(), src, uint(lineNum), uint(col))
		}
		for _, varName := range varsInScope {
			if strings.HasPrefix(varName, funcPrefix) && !seen[varName] {
				seen[varName] = true
				items = append(items, protocol.CompletionItem{
					Label:  varName,
					Kind:   protocol.CompletionItemKindVariable,
					Detail: "variable",
				})
			}
		}

		if s.snippetSupport {
			for name, snippet := range elixirFormSnippets {
				if strings.HasPrefix(name, funcPrefix) && !seen[name] {
					seen[name] = true
					items = append(items, protocol.CompletionItem{
						Label:            name,
						Kind:             protocol.CompletionItemKindKeyword,
						Detail:           "special form",
						InsertText:       snippet,
						InsertTextFormat: protocol.InsertTextFormatSnippet,
					})
				}
			}
		}
		// Plain keyword completions (e.g., "do", "end"). These don't
		// expand to snippets; they just insert the keyword itself so
		// that pressing Enter doesn't replace the keyword with a
		// VS Code word-based suggestion.
		for _, kw := range elixirKeywords {
			if strings.HasPrefix(kw, funcPrefix) && !seen[kw] {
				seen[kw] = true
				items = append(items, protocol.CompletionItem{
					Label:     kw,
					Kind:      protocol.CompletionItemKindKeyword,
					Detail:    "keyword",
					Preselect: true,
				})
			}
		}
	}

	if len(items) == 0 {
		return nil, nil
	}

	return &protocol.CompletionList{
		IsIncomplete: len(items) >= 100,
		Items:        items,
	}, nil
}

// cachedUsing returns the parsed __using__ body for the given module name.
// The result is cached by module name; filePath is stored in the entry so
// LookupModule is only called on the first access. The cache is invalidated
// when the source file's mtime changes.
func (s *Server) cachedUsing(moduleName string) *usingCacheEntry {
	return s.cachedUsingWithPath(moduleName, "", 0)
}

// cachedUsingWithPath is like cachedUsing but accepts a known file path to
// skip the store query. knownPath must be the choice of usingSourceFile from a
// fresh read of the index (uniqueUsingModules makes it for a list), so an
// entry for another file is replaced, and two callers never replace the entry
// of each other.
//
// An entry is used while its file is unchanged and the index still gives that
// file for the module. The file is checked with one stat; the index with one
// query, only after a write to the index since the last check. Otherwise the
// entry is dropped and the module is looked up again: the module can have
// moved to another file (git mv), and an entry that kept the old path would
// make every use chain through it resolve to nothing for the life of the
// daemon. A file that does not define the module is never cached, so a
// request between a change and its reindex cannot keep another module's body.
func (s *Server) cachedUsingWithPath(moduleName, knownPath string, pathGen uint64) *usingCacheEntry {
	// Recorded before any read of the index; see Store.WriteGeneration.
	gen := s.store.WriteGeneration()
	// A write between enumerating providers and starting this worker
	// invalidates the path, even when the old file still exists.
	if gen != pathGen {
		knownPath = ""
	} else if knownPath != "" {
		knownPath = filepath.Clean(knownPath)
	}
	if entry, ok := s.usingCache.get(moduleName); ok {
		info, err := os.Stat(entry.filePath)
		if err == nil && info.ModTime().UnixNano() == entry.mtime {
			switch {
			case knownPath == entry.filePath || (knownPath == "" && entry.checkedGen.Load() == gen):
				entry.checkedGen.Store(gen)
				return entry
			case knownPath == "":
				indexed := s.usingSourceFile(moduleName)
				if indexed == entry.filePath {
					entry.checkedGen.Store(gen)
					return entry
				}
				knownPath = indexed
			}
		}
		s.usingCache.drop(moduleName, entry)
	}

	filePath := knownPath
	if filePath == "" {
		filePath = s.usingSourceFile(moduleName)
	}
	if filePath == "" {
		return nil
	}
	newEntry := s.parseUsingFile(filePath, moduleName)
	if newEntry == nil {
		return nil
	}
	newEntry.checkedGen.Store(gen)
	s.usingCache.put(moduleName, newEntry)
	return newEntry
}

// usingSourceFile picks the file whose __using__ body a module injects. When
// two files define the module (a copy in a test support directory, two
// releases of one library), the choice must not depend on which request or
// warm-up came first, or on the row order of the index: it is the file that
// defines __using__, and among several, the first path in byte order. The
// warm-up makes the same choice. A module without an indexed __using__ (an
// ExUnit.CaseTemplate `using` block) falls back to its module definitions with
// the same rule.
func (s *Server) usingSourceFile(moduleName string) string {
	if results, err := s.store.LookupFunction(moduleName, "__using__"); err == nil && len(results) > 0 {
		return firstPath(results)
	}
	if results, err := s.store.LookupModule(moduleName); err == nil && len(results) > 0 {
		return firstPath(results)
	}
	return ""
}

// firstPath returns the first file path of results in byte order: a
// deterministic choice when a module is defined in more than one file.
func firstPath(results []store.LookupResult) string {
	path := results[0].FilePath
	for _, r := range results[1:] {
		if r.FilePath < path {
			path = r.FilePath
		}
	}
	return filepath.Clean(path)
}

func (s *Server) parseUsingFile(filePath, moduleName string) *usingCacheEntry {
	f, err := os.Open(filePath)
	if err != nil {
		return nil
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil
	}
	fileData, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		return nil
	}
	text := string(fileData)
	// The file must still define the module: the index can be behind the
	// disk, and a file that now holds another module must not give its body.
	// The common one-module-per-file case avoids an extra tokenization.
	switch strings.Count(text, "defmodule") {
	case 0:
		return nil
	case 1:
		if !definesOnlyModule(text, moduleName) {
			return nil
		}
	default:
		scoped, ok := sourceForModule(text, moduleName)
		if !ok {
			return nil
		}
		text = scoped
	}
	hs := newHelperSource(text)
	var bothKinds bool
	primaryBody := hs.parseUsingBodyClause(false, &bothKinds)
	var atomBody *usingBody
	if bothKinds {
		// `use Mod, :name` selects the other clause.
		ab := hs.parseUsingBodyClause(true, nil)
		atomBody = &ab
	}
	return &usingCacheEntry{
		atomBody:  atomBody,
		mtime:     info.ModTime().UnixNano(),
		filePath:  filePath,
		usingBody: primaryBody,
		dispatch:  hs.parseDispatchBodies(),
	}
}

var singleDefmodulePattern = regexp.MustCompile(`\bdefmodule\s*\(?\s*([A-Za-z_][A-Za-z0-9_.]*)`)

// definesOnlyModule reports whether text, which holds one defmodule, defines
// moduleName.
func definesOnlyModule(text, moduleName string) bool {
	m := singleDefmodulePattern.FindStringSubmatch(text)
	return m != nil && strings.TrimPrefix(m[1], "Elixir.") == moduleName
}

// Only declarations, not imports in a use chain, belong to the consumer.
// Pass -1 for a name-wide lookup (notably rename safety).
func (s *Server) lookupQuotedThroughUseOf(module, name string, arity int) (string, []store.LookupResult) {
	injector, rows, _ := s.lookupUseDefinition(module, name, arity, NameLookupOptions{Kind: NameKindCallable})
	return injector, rows
}

// lookupPublicQuotedThroughUseOf restricts consumer lookup to exported quoted
// declarations, matching Elixir remote call visibility (Mod.fun).
func (s *Server) lookupPublicQuotedThroughUseOf(module, name string, arity int) (string, []store.LookupResult) {
	injector, rows, _ := s.lookupUseDefinition(module, name, arity, NameLookupOptions{Kind: NameKindCallable, publicOnly: true})
	return injector, rows
}

func (s *Server) lookupUseDefinition(module, name string, arity int, opts NameLookupOptions) (string, []store.LookupResult, store.LookupResult) {
	path, mtime, ok := s.store.ModuleFile(module)
	if !ok {
		return "", nil, store.LookupResult{}
	}
	calls := usesOfModule(s.fileUseCalls(path, mtime), module)
	injector, rows, unknownLine := s.lookupUseCalls(calls, name, arity, opts)
	var unknown store.LookupResult
	if len(rows) == 0 && unknownLine > 0 {
		unknown = store.LookupResult{FilePath: path, Line: unknownLine, Kind: "use"}
	}
	return injector, rows, unknown
}

func (s *Server) lookupUseCalls(calls []UseCall, name string, arity int, opts NameLookupOptions) (injector string, rows []store.LookupResult, unknownLine int) {
	visited := make(map[string]bool)
	for _, call := range slices.Backward(calls) {
		var expansion useExpansion
		expansion.expand(s, scopedImport{}, call.Module, call.dispatchAtom(), call.Opts, visited)
		// Name-only search also describes imported helpers behind generated
		// declarations. A qualified call must resolve to an actual declaration.
		if opts.Kind == NameKindAny && !opts.External {
			applyImportFilters(expansion.imports)
			if match := expansion.activeAt(0).lookup(s, name, arity, opts.FollowDelegates); len(match.rows) > 0 {
				return match.module, match.rows, 0
			}
		}
		for _, q := range slices.Backward(expansion.inline) {
			matches := q.lookup(name, arity)
			if opts.publicOnly {
				matches = filterPublic(matches)
			} else if opts.External {
				matches = filterOutPrivate(matches)
			}
			if len(matches) == 0 {
				continue
			}
			if arity >= 0 {
				return q.module, matches, 0
			}
			if len(rows) == 0 {
				injector, rows = q.module, matches
			} else {
				rows = append(rows, matches...)
			}
		}
		if unknownLine == 0 && visited[unknownChainKey] {
			unknownLine = call.line
		}
	}
	return injector, rows, unknownLine
}

func hasDirectCallable(defs []store.LookupResult, arity int, hasArity bool) bool {
	for _, d := range defs {
		if parser.IsFunctionKind(d.Kind) && (!hasArity || d.Arity == arity) {
			return true
		}
	}
	return false
}

// hasUnoverriddenQuotedCallable reports whether quoted injects at least one
// callable arity that direct does not explicitly define as a callable.
func hasUnoverriddenQuotedCallable(direct, quoted []store.LookupResult) bool {
	if len(quoted) == 0 {
		return false
	}
	var directArities map[int]bool
	for _, d := range direct {
		if parser.IsFunctionKind(d.Kind) {
			if directArities == nil {
				directArities = make(map[int]bool, len(direct))
			}
			directArities[d.Arity] = true
		}
	}
	for _, q := range quoted {
		if parser.IsFunctionKind(q.Kind) && !directArities[q.Arity] {
			return true
		}
	}
	return false
}

// bodyFor picks the injected body for a `use` call. An ordinary __using__ has a
// single body. An atom-dispatch entrypoint has one per target, selected by the
// literal atom; an atom that names no target injects nothing, because guessing
// a target would merge unrelated blocks.
func (e *usingCacheEntry) bodyFor(which string) *usingBody {
	name, keyword := strings.CutPrefix(which, keywordDispatch)
	if e.dispatch != nil && name != "" {
		return e.dispatch[name]
	}
	if e.atomBody != nil && name != "" && !keyword {
		return e.atomBody
	}
	return &e.usingBody
}

// bodies returns every body a module's __using__ can inject: the ordinary one
// plus each atom-dispatch target. Used where the question is which modules
// *could* inject a name, rather than which one a given `use` site selects.
func (e *usingCacheEntry) bodies() []*usingBody {
	out := make([]*usingBody, 0, 2+len(e.dispatch))
	out = append(out, &e.usingBody)
	if e.atomBody != nil {
		out = append(out, e.atomBody)
	}
	for _, b := range e.dispatch {
		out = append(out, b)
	}
	return out
}

// unknownUseLocation is, for a bare call that nothing else resolves, the
// `use` line of the module around the call when one of its use chains reads
// an option that Dexter cannot know.
func (s *Server) unknownUseLocation(tf *TokenizedFile, lineNum int, functionName string) ([]protocol.Location, bool) {
	enclosing := extractEnclosingModuleFromTokens(tf.source, tf.tokens, lineNum)
	if enclosing == "" {
		return nil, false
	}
	_, _, use := s.lookupUseDefinition(enclosing, functionName, -1, NameLookupOptions{Kind: NameKindCallable})
	if use.Line == 0 || !s.unknownChainCanInject(functionName) {
		return nil, false
	}
	return []protocol.Location{{URI: pathToURI(use.FilePath), Range: lineRange(use.Line - 1)}}, true
}

// unknownChainKey marks, in the visited set of a use-chain lookup, that the
// lookup met an option whose value it cannot read (see unknownOpt).
const unknownChainKey = "\x00unknown-option"

// unknownChainCanInject reports whether a use chain whose module Dexter cannot
// read can inject name: a __using__ body of the workspace defines it, or a
// module that one imports defines it as public. The names are cached for each
// write generation of the store, so a request does not read the files again.
func (s *Server) unknownChainCanInject(name string) bool {
	names, imports := s.usingCache.injectable(s.store.WriteGeneration(), s.loadUsingEntries)
	if names[name] {
		return true
	}
	results, err := s.store.LookupFunctionInModules(imports, name, -1)
	return err == nil && len(publicOnly(results)) > 0
}

// The file cache owns calls. Most files have just one module; borrow its
// slice and only allocate when the owner's uses straddle a nested module.
func usesOfModule(calls []UseCall, module string) []UseCall {
	var kept []UseCall
	first := -1
	for i, c := range calls {
		if c.line != 0 && c.owner != module {
			continue
		}
		if first < 0 {
			first = i
		}
		if i == first+len(kept) {
			kept = calls[first : i+1 : i+1]
		} else {
			kept = append(kept, c)
		}
	}
	return kept
}

// usingVisitKey identifies one expansion of a __using__ body in a use-chain
// walk. The options are part of it: Elixir expands a module again for each
// use, and `use unquote(mod)` makes the body depend on them, so a second use
// of the same module with other options can inject other code. Option values
// come from the source, so the walk has a finite number of keys;
// maxUseChainVisits bounds it on code that has very many.
func usingVisitKey(moduleName, which string, opts map[string]string) string {
	key := moduleName + "\x00" + which
	if len(opts) == 0 {
		return key
	}
	keys := slices.Sorted(maps.Keys(opts))
	var b strings.Builder
	b.WriteString(key)
	for _, k := range keys {
		b.WriteByte(0)
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(opts[k])
	}
	return b.String()
}

// maxUseChainVisits bounds the expansions of one use-chain walk. Real chains
// have a few dozen; the bound only stops a pathological option fan-out.
const maxUseChainVisits = 1024

// beginUsingVisit marks the expansion of key as visited, and reports false
// when it was visited already or the walk has reached maxUseChainVisits.
func beginUsingVisit(visited map[string]bool, key string) bool {
	if visited[key] || len(visited) >= maxUseChainVisits {
		return false
	}
	visited[key] = true
	return true
}

// lookupUsing returns the provider and its matching definitions together.
// A name can be imported from two different modules at different arities.
func (s *Server) lookupUsing(moduleName, functionName, which string, consumerOpts map[string]string, visited map[string]bool, arity int, follow bool) bindingMatch {
	var expansion useExpansion
	expansion.expand(s, scopedImport{}, moduleName, which, consumerOpts, visited)
	applyImportFilters(expansion.imports)
	return expansion.activeAt(0).lookup(s, functionName, arity, follow)
}

func (q quotedDefs) lookup(name string, arity int) []store.LookupResult {
	var rows []store.LookupResult
	for _, d := range q.defs[name] {
		if q.visible(d) && (arity < 0 || d.arity == arity) {
			rows = append(rows, store.LookupResult{Module: q.module, FilePath: q.path, Line: d.line, Arity: d.arity, Kind: d.kind})
		}
	}
	return rows
}

// usingEntryRef pairs a module with its parsed __using__ entry.
type usingEntryRef struct {
	module string
	entry  *usingCacheEntry
}

// loadUsingEntries returns the parsed __using__ entry of every module that
// defines one. Entries are loaded concurrently: each needs an os.Stat for
// mtime validation (and a file read on a cache miss), so the wall-clock cost
// is dominated by I/O rather than parsing.
func (s *Server) loadUsingEntries() []usingEntryRef {
	s.usingCache.waitWarm()
	providers := s.usingProviders()
	entries := make([]usingEntryRef, len(providers.unique))
	s.visitUsingProviders(providers, "request", entries)
	n := 0
	for _, c := range entries {
		if c.entry != nil {
			entries[n] = c
			n++
		}
	}
	return entries[:n]
}

// openInjectorUsersFor returns open option-bound wrappers used in files that
// reference targetModule directly or via an injected alias, using point
// lookups (Function == "") so bystander function calls are never scanned.
func (s *Server) openInjectorUsersFor(targetModule string, graph optionInjectors) []string {
	if s == nil || s.store == nil || len(graph.openUsers) == 0 {
		return nil
	}
	refs, _ := s.store.LookupReferences(targetModule, "")
	var out []string
	check := func(rows []store.ReferenceResult) {
		for _, r := range rows {
			for _, mod := range graph.openUsers[r.FilePath] {
				if !slices.Contains(out, mod) {
					out = append(out, mod)
				}
			}
		}
	}
	check(refs)
	if len(refs) > 0 {
		adapted := make([]store.ModuleReferenceResult, 0, len(refs))
		for _, r := range refs {
			adapted = append(adapted, store.ModuleReferenceResult{Module: targetModule, FilePath: r.FilePath, Line: r.Line, Kind: r.Kind})
		}
		for _, ia := range s.findInjectedAliasesFor(targetModule, adapted) {
			if targetModule == ia.module || strings.HasPrefix(targetModule, ia.module+".") {
				written := ia.shortName + targetModule[len(ia.module):]
				shortRefs, _ := s.store.LookupReferences(written, "")
				check(shortRefs)
			}
		}
	}
	return out
}

// closeOverUsingChain walks the use chain upward from direct, including both
// static transitive uses and dynamic `use unquote(mod)` wrappers.
// seen must already hold the direct modules.
func (s *Server) closeOverUsingChain(entries []usingEntryRef, direct []string, seen map[string]bool) []string {
	all := append([]string{}, direct...)
	queue := append([]string{}, direct...)
	var graph optionInjectors
	hasGraph := false

	add := func(mod string) {
		if !seen[mod] {
			seen[mod] = true
			all = append(all, mod)
			queue = append(queue, mod)
		}
	}

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		for _, c := range entries {
			if seen[c.module] {
				continue
			}
			for _, body := range c.entry.bodies() {
				found := false
				for _, tu := range body.graphUses() {
					if tu == current {
						add(c.module)
						found = true
						break
					}
				}
				if found {
					break
				}
			}
		}
		if s != nil && s.store != nil {
			if !hasGraph {
				graph = s.optionInjectorGraph()
				hasGraph = true
			}
			for _, mod := range graph.users[current] {
				add(mod)
			}
			for _, mod := range s.openInjectorUsersFor(current, graph) {
				add(mod)
			}
		}
	}

	return all
}

// findModulesWhoseUsingImports returns modules whose __using__ chain
// (directly or transitively via use) imports targetModule. Follows the chain
// upward: if C.__using__ imports targetModule, and B.__using__ uses C, and
// A.__using__ uses B, then all of [C, B, A] are returned.
//
// Instead of searching all refs for the target module (expensive for common
// modules like String), this iterates over the small set of modules that
// define __using__ and checks their cached import/transUse lists.
func (s *Server) findModulesWhoseUsingImports(targetModule string) []string {
	entries := s.loadUsingEntries()

	// Step 1: Find modules whose __using__ directly imports targetModule.
	seen := make(map[string]bool)
	var directInjectors []string
	dynamic := false
	for _, c := range entries {
		for _, body := range c.entry.bodies() {
			found := false
			for _, imp := range body.imports {
				dynamic = dynamic || imp.binding != nil
				if imp.module == targetModule || imp.binding != nil && imp.binding.defaultMod == targetModule {
					directInjectors = append(directInjectors, c.module)
					seen[c.module] = true
					found = true
					break
				}
			}
			if found {
				break
			}
		}
	}

	// An import unquote(mod) can take its module from the consumer.
	// Restrict those candidates to users whose file names the target.
	if dynamic {
		for _, mod := range s.openInjectorUsersFor(targetModule, s.optionInjectorGraph()) {
			if !seen[mod] {
				directInjectors = append(directInjectors, mod)
				seen[mod] = true
			}
		}
	}
	if len(directInjectors) == 0 {
		return nil
	}

	// Step 2: Walk upward — find modules whose __using__ transitively uses
	// any of the direct injectors (via transUses or dynamic use unquote).
	return s.closeOverUsingChain(entries, directInjectors, seen)
}

// injectedAlias is an alias that a __using__ block puts in the scope of every
// module that uses it. The call sites written through it carry only shortName,
// and the file holding them has no alias line of its own, so the index has
// them under that bare name.
type injectedAlias struct {
	shortName string   // name written at the call site — the last segment, or an `as:` name
	module    string   // module it resolves to: the target, or one under it
	injectors []string // modules whose `use` brings the alias in, transitively closed
}

type injectedAliasReference struct {
	store.ModuleReferenceResult
	arity   int
	written string
	columns []int
}

// matchInjectedAlias maps an alias declaration to the spelling and canonical
// module used for a target lookup. The alias may name the target, a descendant
// of it, or an ancestor of it.
func matchInjectedAlias(shortName, full, targetModule string) (written, resolved string, ok bool) {
	switch {
	case full == targetModule || strings.HasPrefix(full, targetModule+"."):
		return shortName, full, true
	case strings.HasPrefix(targetModule, full+"."):
		return shortName + targetModule[len(full):], targetModule, true
	default:
		return "", "", false
	}
}

// findInjectedAliasesFor returns the aliases that some module's __using__
// block binds to targetModule or a module under it.
//
// The alias line inside a __using__ body is itself an indexed reference to the
// target, so the injectors come out of targetRefs — the references the caller
// already looked up. That keeps this off the cost of loadUsingEntries, which
// stats every __using__ in the project; only the handful of modules that both
// define a __using__ and mention the target get their body loaded.
func (s *Server) findInjectedAliasesFor(targetModule string, targetRefs []store.ModuleReferenceResult) []injectedAlias {
	usingByFile := s.usingModulesByFile()
	if len(usingByFile) == 0 {
		return nil
	}

	// An injected alias may name a parent of the target: `alias MyApp.Repo`
	// makes `MyApp.Repo.Migrations` appear in consumer files as
	// `Repo.Migrations`. The target's own reference set cannot lead us to that
	// alias line, so add the exact references of each proper parent. These are
	// indexed point lookups, not prefix scans.
	refs := append([]store.ModuleReferenceResult(nil), targetRefs...)
	for parent := targetModule; ; {
		dot := strings.LastIndexByte(parent, '.')
		if dot < 0 {
			break
		}
		parent = parent[:dot]
		parentRefs, err := s.store.LookupReferences(parent, "")
		if err != nil {
			continue
		}
		for _, r := range parentRefs {
			refs = append(refs, store.ModuleReferenceResult{
				Module:   parent,
				FilePath: r.FilePath,
				Line:     r.Line,
				Kind:     r.Kind,
			})
		}
	}

	type aliasKey struct{ shortName, module string }
	direct := make(map[aliasKey][]string)
	checked := make(map[string]bool)
	for _, r := range refs {
		if r.Kind != "alias" && r.Kind != "require" && r.Kind != "import" {
			continue
		}
		for _, mod := range usingByFile[r.FilePath] {
			if checked[mod] {
				continue
			}
			checked[mod] = true
			// r.FilePath is one of the files of mod, not the choice of
			// usingSourceFile; the cache asks the index when it must.
			entry := s.cachedUsing(mod)
			if entry == nil {
				continue
			}
			for _, body := range entry.bodies() {
				for shortName, full := range body.aliases {
					written, resolved, ok := matchInjectedAlias(shortName, full, targetModule)
					if !ok {
						continue
					}
					k := aliasKey{written, resolved}
					direct[k] = append(direct[k], mod)
				}
			}
		}
	}
	if len(direct) == 0 {
		return nil
	}

	graph := s.optionInjectorGraph()
	result := make([]injectedAlias, 0, len(direct))
	for k, injectors := range direct {
		result = append(result, injectedAlias{
			shortName: k.shortName,
			module:    k.module,
			injectors: s.closeOverInjectors(injectors, usingByFile, graph),
		})
	}
	return result
}

// usingInjectsAlias reports whether the body selected by a concrete use call
// injects the requested alias, directly or through another use. Dispatch is
// significant: aliases from `:controller` must not leak into `:channel`. The
// options follow the chain as for a definition (consumerOpts are the ones
// this use gets): `use unquote(mod)` uses the module that the options name.
// When a chain reads an option that Dexter cannot know, every module that the
// body's option edits can put counts, as the use-chain graph has them.
func (s *Server) usingInjectsAlias(module, which string, consumerOpts map[string]string, targetModule, written, resolved string, visited map[string]bool) bool {
	if !beginUsingVisit(visited, usingVisitKey(module, which, consumerOpts)) {
		return false
	}

	entry := s.cachedUsing(module)
	if entry == nil {
		return false
	}
	body := entry.bodyFor(which)
	if body == nil {
		return false
	}
	for shortName, full := range body.aliases {
		gotWritten, gotResolved, ok := matchInjectedAlias(shortName, full, targetModule)
		if ok && gotWritten == written && gotResolved == resolved {
			return true
		}
	}
	unknown := false
	for _, b := range body.optBindings {
		if b.kind != "use" {
			continue
		}
		if bindingUnknown(b, consumerOpts) {
			unknown = true
			continue
		}
		if mod, ok := bindingModule(b, consumerOpts); ok && s.usingInjectsAlias(mod, "", bindingOpts(b, consumerOpts), targetModule, written, resolved, visited) {
			return true
		}
	}
	for i := len(body.transCalls) - 1; i >= 0; i-- {
		call := body.transCalls[i]
		if s.usingInjectsAlias(call.Module, call.dispatchAtom(), callOpts(call, consumerOpts), targetModule, written, resolved, visited) {
			return true
		}
	}
	uses := body.transUses
	if unknown {
		uses = body.graphUses()
	}
	for i := len(uses) - 1; i >= 0; i-- {
		if body.hasTransCall(uses[i]) {
			continue
		}
		if s.usingInjectsAlias(uses[i], "", nil, targetModule, written, resolved, visited) {
			return true
		}
	}
	return false
}

// Both views are immutable. A module defined in multiple files has one
// preferred source for body lookup, but every file can contain an alias.
type usingProviders struct {
	gen    uint64
	unique []store.UsingModule
	byFile map[string][]string
}

func (s *Server) usingModulesByFile() map[string][]string {
	return s.usingProviders().byFile
}

// Read the provider rows once per index generation. A references request
// looks for imported names and injected aliases concurrently, so share the
// result even on the first read after a write.
func (s *Server) usingProviders() usingProviders {
	c := s.index
	c.providersMu.Lock()
	defer c.providersMu.Unlock()
	gen := s.store.WriteGeneration()
	if c.providers.byFile != nil && c.providers.gen == gen {
		return c.providers
	}
	usingModules, err := s.store.LookupUsingModules()
	if err != nil {
		return usingProviders{}
	}
	byFile := make(map[string][]string, len(usingModules))
	for _, um := range usingModules {
		byFile[um.FilePath] = append(byFile[um.FilePath], um.Module)
	}

	// An ExUnit.CaseTemplate writes its injected body as `using do` rather
	// than `defmacro __using__`, so it has no __using__ definition for the
	// query above to find — and test files reach their aliases through one of
	// these. Its `use ExUnit.CaseTemplate` line is indexed, which locates it
	// just as cheaply.
	caseTemplates, err := s.store.LookupCaseTemplateModules()
	if err != nil {
		return usingProviders{gen: gen, unique: uniqueUsingModules(usingModules), byFile: byFile} // Retry the failed query on the next request.
	}
	for _, ct := range caseTemplates {
		if !slices.Contains(byFile[ct.FilePath], ct.Module) {
			byFile[ct.FilePath] = append(byFile[ct.FilePath], ct.Module)
		}
		usingModules = append(usingModules, store.UsingModule{Module: ct.Module, FilePath: ct.FilePath})
	}
	providers := usingProviders{gen: gen, unique: uniqueUsingModules(usingModules), byFile: byFile}
	c.providers = providers
	return providers
}

// closeOverInjectors walks the use chain upward: a module whose own __using__
// uses an injector passes the injected alias on to its own users. Candidates
// come from the index — the `use` sites of each injector — so this costs one
// indexed query per injector rather than a scan of every __using__ body.
func (s *Server) closeOverInjectors(direct []string, usingByFile map[string][]string, graph optionInjectors) []string {
	seen := make(map[string]bool, len(direct))
	all := make([]string, 0, len(direct))
	queue := make([]string, 0, len(direct))
	for _, m := range direct {
		if !seen[m] {
			seen[m] = true
			all = append(all, m)
			queue = append(queue, m)
		}
	}

	add := func(mod string) {
		if !seen[mod] {
			seen[mod] = true
			all = append(all, mod)
			queue = append(queue, mod)
		}
	}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		for _, mod := range graph.users[current] {
			add(mod)
		}

		refs, err := s.store.LookupReferences(current, "")
		if err != nil {
			continue
		}
		for _, r := range refs {
			if r.Kind != "use" {
				for _, mod := range graph.openUsers[r.FilePath] {
					add(mod)
				}
				continue
			}
			for _, mod := range usingByFile[r.FilePath] {
				if seen[mod] {
					continue
				}
				// The `use` has to sit inside the __using__ body to pass the
				// alias on. A module that uses the injector at its own top
				// level just consumes the alias.
				entry := s.cachedUsing(mod)
				if entry == nil {
					continue
				}
				passesOn := false
				for _, body := range entry.bodies() {
					for _, tu := range body.graphUses() {
						if tu == current {
							passesOn = true
							break
						}
					}
					if passesOn {
						break
					}
				}
				if !passesOn {
					continue
				}
				seen[mod] = true
				all = append(all, mod)
				queue = append(queue, mod)
			}
		}
	}

	return all
}

// optionInjectors are the use-chain edges that the index has no use reference
// for. A wrapper can name an injector in an option edit (`Keyword.put_new(opts,
// :base, Injector)`) or as the default of `use unquote(mod)`: users maps the
// injector to those wrappers. And a wrapper with `use unquote(mod)` (or one
// that passes its options on to such a wrapper) is open: it uses whatever
// module its caller's options name. It is a candidate for an injector that a
// file with a use of it names, and the check of each use site
// (usingInjectsAlias, with that caller's options) keeps only the right ones.
type optionInjectors struct {
	// openUsers maps a file to the open wrappers that it uses: in such a
	// file, a reference to a module (`use Wrapper, base: Injector`) can
	// select that module.
	openUsers      map[string][]string
	users          map[string][]string
	aliasProviders []string // modules that can introduce an alias, directly or via another use
}

type optionInjectorCache struct {
	mu    sync.Mutex
	gen   uint64
	valid bool
	graph optionInjectors
}

// optionInjectorGraph reads the optionInjectors from the parsed __using__
// bodies, once for each index generation.
func (s *Server) optionInjectorGraph() optionInjectors {
	c := &s.index.optionInjectors
	gen := s.store.WriteGeneration()
	c.mu.Lock()
	if c.valid && c.gen == gen {
		g := c.graph
		c.mu.Unlock()
		return g
	}
	c.mu.Unlock()
	g := s.buildOptionInjectorGraph()
	c.mu.Lock()
	c.graph, c.gen, c.valid = g, gen, true
	c.mu.Unlock()
	return g
}

func (s *Server) buildOptionInjectorGraph() optionInjectors {
	g := optionInjectors{users: make(map[string][]string), openUsers: make(map[string][]string)}
	entries := s.loadUsingEntries()
	open := make(map[string]bool)
	aliases := make(map[string]bool)
	for _, e := range entries {
		for _, body := range e.entry.bodies() {
			if len(body.aliasSteps) != 0 {
				aliases[e.module] = true
			}
			for _, m := range body.optUses {
				g.users[m] = append(g.users[m], e.module)
			}
			for _, imp := range body.imports {
				if imp.binding != nil {
					open[e.module] = true
				}
			}
			for _, b := range body.optBindings {
				if b.kind != "use" {
					continue
				}
				open[e.module] = true
				aliases[e.module] = true // dynamic use can select an alias provider
				if b.defaultMod != "" && b.defaultMod != unknownOpt {
					g.users[b.defaultMod] = append(g.users[b.defaultMod], e.module)
				}
			}
		}
	}
	// A wrapper that passes its options on to an open one is open too.
	for changed := true; changed; {
		changed = false
		for _, e := range entries {
			if open[e.module] && aliases[e.module] {
				continue
			}
			for _, body := range e.entry.bodies() {
				if !aliases[e.module] {
					for _, mod := range body.transUses {
						if aliases[mod] {
							aliases[e.module], changed = true, true
							break
						}
					}
				}
				for _, c := range body.transCalls {
					if !open[e.module] && c.forwardOpts && open[c.Module] {
						open[e.module], changed = true, true
					}
				}
			}
		}
	}
	g.aliasProviders = slices.Collect(maps.Keys(aliases))
	if len(open) == 0 {
		return g
	}
	// An earlier use can supply both the wrapper name and an option.
	// Index rows still use the short spelling. These are candidates only;
	// the binding at the call decides which module actually supplied it.
	wrappers := make(map[string][]string, len(open))
	for mod := range open {
		wrappers[mod] = []string{mod}
	}
	for _, e := range entries {
		for _, body := range e.entry.bodies() {
			for short, full := range body.aliases {
				for openMod := range open {
					if openMod == full || strings.HasPrefix(openMod, full+".") {
						written := short + openMod[len(full):]
						if !slices.Contains(wrappers[written], openMod) {
							wrappers[written] = append(wrappers[written], openMod)
						}
					}
				}
			}
		}
	}
	for written, modules := range wrappers {
		refs, err := s.store.LookupReferences(written, "")
		if err != nil {
			continue
		}
		for _, r := range refs {
			if r.Kind != "use" {
				continue
			}
			for _, mod := range modules {
				if !slices.Contains(g.openUsers[r.FilePath], mod) {
					g.openUsers[r.FilePath] = append(g.openUsers[r.FilePath], mod)
				}
			}
		}
	}
	return g
}

// filterOverriddenDirectCallRefs drops indexed qualified call rows where an
// earlier local alias was overridden before the call by a `use`-injected alias.
// Files with no preceding `use` line are kept without reading or tokenizing.
func (s *Server) filterOverriddenDirectCallRefs(module, function string, refs []store.ReferenceResult) []store.ReferenceResult {
	return s.filterOverriddenDirectCallRefsInModules([]string{module}, function, refs)
}

func (s *Server) filterOverriddenDirectCallRefsInModules(modules []string, function string, refs []store.ReferenceResult) []store.ReferenceResult {
	if function == "" || !slices.ContainsFunc(refs, func(r store.ReferenceResult) bool { return r.Kind == "call" }) {
		return refs
	}
	// The first injected alias must come from a use the index can resolve.
	// Only that use and later calls in its file can require source inspection.
	lines, err := s.store.AliasUseLines(modules, function, s.optionInjectorGraph().aliasProviders)
	if err == nil && len(lines) == 0 {
		return refs
	}
	var path string
	var tf *TokenizedFile
	var quotes quoteSpans
	kept := refs[:0]
	for _, r := range refs {
		if first := lines[r.FilePath]; r.Kind != "call" || err == nil && (first == 0 || first > r.Line) {
			kept = append(kept, r)
			continue
		}
		if path != r.FilePath {
			path, tf, quotes = r.FilePath, nil, nil
			if text, _, found := s.readFileText(path); found {
				tf = NewTokenizedFile(text)
			}
		}
		if tf == nil || s.lineHasQualifiedCallToModules(tf, &quotes, r.Line, modules, function, r.Arity) {
			kept = append(kept, r)
		}
	}
	return kept
}

func (s *Server) lineHasQualifiedCallToModules(tf *TokenizedFile, quotes *quoteSpans, line int, modules []string, function string, arity int) bool {
	enclosing := extractEnclosingModuleFromTokens(tf.source, tf.tokens, line-1)
	checkStream := func(toks []parser.Token, isInterp bool) bool {
		n := len(toks)
		start := sort.Search(n, func(k int) bool { return toks[k].Line >= line })
		for i := start; i < n && toks[i].Line == line; i++ {
			if toks[i].Kind != parser.TokIdent || parser.TokenText(tf.source, toks[i]) != function {
				continue
			}
			q, qualified := splitCallQualifier(tf.source, toks, i)
			if !qualified || q == "" {
				continue
			}
			var resolved string
			if rest, ok := strings.CutPrefix(q, "__MODULE__"); ok {
				if quotes.inCallerQuote(tf.source, tf.tokens, tf.interpSpans, toks[i].Start) {
					continue
				}
				if enclosing != "" {
					resolved = enclosing + rest
				}
			} else {
				col := toks[i].Start - tf.lineStarts[line-1]
				if isInterp {
					col = toks[i].Start - bytes.LastIndexByte(tf.source[:toks[i].Start], '\n') - 1
				}
				resolved = parser.ResolveModuleRef(q, s.aliasesAt(tf, line-1, col), enclosing)
			}
			if slices.Contains(modules, resolved) {
				if arity >= 0 {
					actual := qualifiedCallArity(tf, toks, i, isInterp)
					if actual >= 0 && actual != arity {
						continue
					}
				}
				return true
			}
		}
		return false
	}
	return checkStream(tf.tokens, false) || len(tf.interp) > 0 && checkStream(tf.interp, true)
}

func qualifiedCallArity(tf *TokenizedFile, tokens []parser.Token, pos int, interp bool) int {
	if interp {
		return parser.InterpCallArity(tf.source, tf.interpSpans, tokens[pos])
	}
	return parser.CallArity(tf.source, tokens, pos)
}

// injectedAliasRefs finds references written through an alias injected by
// use. Only files with candidate rows need their lexical bindings checked.
func (s *Server) injectedAliasRefs(targetModule, functionName string, targetRefs []store.ModuleReferenceResult, moduleSitesOnly bool) ([]injectedAliasReference, map[string]*importScanFile) {
	return s.injectedAliasRefsVisited(targetModule, functionName, targetRefs, moduleSitesOnly, map[string]bool{targetModule: true})
}

func (s *Server) injectedAliasRefsVisited(targetModule, functionName string, targetRefs []store.ModuleReferenceResult, moduleSitesOnly bool, visited map[string]bool) ([]injectedAliasReference, map[string]*importScanFile) {
	aliases := s.findInjectedAliasesFor(targetModule, targetRefs)
	if len(aliases) == 0 {
		return nil, nil
	}

	var out []injectedAliasReference
	directivesCache := make(map[string][]scopedImport)
	tokenizedFiles := make(map[string]*TokenizedFile)
	missingFiles := make(map[string]bool)
	type refKey struct {
		filePath string
		line     int
		module   string
		function string
	}
	type refOccurrence struct {
		offset int
		column int
		arity  int
	}
	refCache := make(map[refKey][]refOccurrence)
	var importsByPath map[string]*importScanFile
	tokenizedAt := func(filePath string) (*TokenizedFile, bool) {
		tf, ok := tokenizedFiles[filePath]
		if !ok {
			if missingFiles[filePath] {
				return nil, false
			}
			text, _, found := s.readFileText(filePath)
			if !found {
				missingFiles[filePath] = true
				return nil, false
			}
			tf = NewTokenizedFile(text)
			tokenizedFiles[filePath] = tf
		}
		return tf, true
	}
	directivesAt := func(filePath string) []scopedImport {
		if dirs, ok := directivesCache[filePath]; ok {
			return dirs
		}
		tf, ok := tokenizedAt(filePath)
		if !ok {
			return nil
		}
		dirs := scopedImports(tf.source, tf.tokens, 0, s)
		directivesCache[filePath] = dirs
		return dirs
	}
	scanRefStream := func(tf *TokenizedFile, tokens []parser.Token, line int, module, function string, interp bool) []refOccurrence {
		n := len(tokens)
		var occurrences []refOccurrence
		// Both streams are in byte order, so their lines never decrease and the
		// first token on the line can be found without walking the file.
		start := sort.Search(n, func(k int) bool { return tokens[k].Line >= line })
		for i := start; i < n; i++ {
			if tokens[i].Line > line {
				break
			}
			next, arity := i+1, -1
			if function != "" {
				// The indexed line belongs to the function, not necessarily
				// to its receiver. Recover split receivers from the dot.
				if tokens[i].Kind != parser.TokIdent || parser.TokenText(tf.source, tokens[i]) != function {
					continue
				}
				if q, ok := splitCallQualifier(tf.source, tokens, i); !ok || q != module {
					continue
				}
				arity = qualifiedCallArity(tf, tokens, i, interp)
			} else {
				if tokens[i].Kind != parser.TokModule {
					continue
				}
				modName, end := tokCollectModuleName(tf.source, tokens, n, i)
				if modName != module {
					continue
				}
				next = end
			}
			column := tokens[i].Start - tf.lineStarts[line-1]
			if interp {
				// LineStarts skips the newlines inside a string, so the column
				// of a token in a heredoc comes from the source itself.
				column = tokens[i].Start - bytes.LastIndexByte(tf.source[:tokens[i].Start], '\n') - 1
			}
			occurrences = append(occurrences, refOccurrence{
				offset: tokens[i].Start,
				column: column,
				arity:  arity,
			})
			i = next - 1
		}
		return occurrences
	}
	importsAt := func(path string) *importScanFile {
		if imports, ok := importsByPath[path]; ok {
			return imports
		}
		tf, found := tokenizedAt(path)
		if !found {
			return nil
		}
		if importsByPath == nil {
			importsByPath = make(map[string]*importScanFile)
		}
		p := &parsedSource{src: tf.source, tokens: tf.tokens, lineStarts: tf.lineStarts, interp: tf.interp, interpSpans: tf.interpSpans}
		dirs := slices.Clone(directivesAt(path))
		file := &importScanFile{
			p: p, directives: dirs, imports: s.bindings(dirs, -1).imports,
			calls: make(map[string][]bareCallHit),
		}
		importsByPath[path] = file
		return file
	}
	refOccurrencesAt := func(filePath string, line int, module, function string) ([]refOccurrence, bool) {
		key := refKey{filePath, line, module, function}
		if occurrences, ok := refCache[key]; ok {
			return occurrences, true
		}
		tf, ok := tokenizedAt(filePath)
		if !ok {
			return nil, false
		}
		occurrences := scanRefStream(tf, tf.tokens, line, module, function, false)
		if len(tf.interp) > 0 {
			// A call written inside a #{} interpolation is indexed like any
			// other, but the main stream keeps the whole string as one token.
			occurrences = append(occurrences, scanRefStream(tf, tf.interp, line, module, function, true)...)
		}
		refCache[key] = occurrences
		return occurrences, len(occurrences) > 0
	}
	for _, ia := range aliases {
		// Candidates come first: only a file holding one can yield a result, and
		// an injector is typically used by far more files than contain the name.
		// Tokenizing just those files is what keeps a hot target affordable.
		// Discover any `use` sites of an injector that were themselves written
		// via an injected alias (`use Root; use Base`), without touching
		// already-visited targets or reading direct consumers prematurely.
		var aliasedUseRefs map[string][]store.ReferenceResult
		var extraUseFiles []string
		extraSeen := make(map[string]bool)
		for _, inj := range ia.injectors {
			if visited[inj] {
				continue
			}
			injModRefs, err := s.store.LookupReferences(inj, "")
			if err != nil || len(injModRefs) == 0 {
				continue
			}
			nextVisited := maps.Clone(visited)
			nextVisited[inj] = true
			expanded := s.withInjectedAliasReferencesVisited(inj, "", injModRefs, nil, nextVisited)
			if len(expanded) == 0 {
				continue
			}
			if aliasedUseRefs == nil {
				aliasedUseRefs = make(map[string][]store.ReferenceResult)
			}
			for _, r := range expanded {
				if r.Kind == "use" {
					aliasedUseRefs[inj] = append(aliasedUseRefs[inj], r)
					if !extraSeen[r.FilePath] {
						extraSeen[r.FilePath] = true
						extraUseFiles = append(extraUseFiles, r.FilePath)
					}
				}
			}
		}

		firstSeg, _, _ := strings.Cut(ia.shortName, ".")
		var functionRefs []store.ReferenceResult
		var prefixRefs []store.ModuleReferenceResult
		candidateFiles := make(map[string]bool)
		var shortImports []store.ReferenceResult
		if functionName != "" {
			// Keep arity on a bare candidate even when a short name is
			// supplied by use. Unrestricted imports can share the name.
			refs, err := s.store.LookupReferencesInModules([]string{ia.shortName}, functionName)
			if err != nil {
				continue
			}
			// A consumer with an earlier local alias (`alias One, as: Tools; use Base`)
			// had `Tools.work()` indexed under `One` instead of `Tools`.
			if shadowed, sErr := s.store.LookupShadowedConsumerRefs(ia.injectors, extraUseFiles, firstSeg, functionName, ia.shortName); sErr == nil {
				for _, r := range shadowed {
					if r.Kind == "import" {
						shortImports = append(shortImports, r)
						candidateFiles[r.FilePath] = true
						continue
					}
					refs = append(refs, r)
				}
			}
			// A later "import Short, only: []" has no function row,
			// but can still clear an earlier direct or use-injected import.
			shortModuleRefs, _ := s.store.LookupReferences(ia.shortName, "")
			for _, r := range shortModuleRefs {
				if r.Kind == "import" {
					shortImports = append(shortImports, r)
					candidateFiles[r.FilePath] = true
				}
			}
			for _, r := range targetRefs {
				if r.Kind == "import" && r.Module == ia.module {
					candidateFiles[r.FilePath] = true
				}
			}
			functionRefs = refs
			for _, r := range refs {
				candidateFiles[r.FilePath] = true
			}
		} else {
			// The short name stands in for ia.module, so `Repo.Migrations` under
			// an injected `alias MyApp.Repo` names `MyApp.Repo.Migrations`.
			refs, err := s.store.LookupReferencesByPrefix(ia.shortName)
			if err != nil {
				continue
			}
			for _, r := range refs {
				if moduleSitesOnly && r.Kind != "alias" && r.Kind != "import" && r.Kind != "use" && r.Kind != "quoted_use" && r.Kind != "require" {
					continue
				}
				prefixRefs = append(prefixRefs, r)
				candidateFiles[r.FilePath] = true
			}
			if shadowed, sErr := s.store.LookupShadowedConsumerModuleRefs(ia.injectors, extraUseFiles, firstSeg, ia.shortName, moduleSitesOnly); sErr == nil {
				for _, r := range shadowed {
					r.Module = ia.shortName
					prefixRefs = append(prefixRefs, r)
					candidateFiles[r.FilePath] = true
				}
			}
		}
		if len(candidateFiles) == 0 {
			continue
		}

		// Scope belongs to the individual directive. Whether it injects
		// this alias depends only on the provider, dispatch and options.
		consumers := make(map[string][]*scopedImport)
		matches := make(map[string]bool)
		for _, inj := range ia.injectors {
			refs, _ := s.store.LookupReferences(inj, "")
			for _, r := range append(refs, aliasedUseRefs[inj]...) {
				if r.Kind != "use" || !candidateFiles[r.FilePath] {
					continue
				}
				dirs := directivesAt(r.FilePath)
				for i := range dirs {
					d := &dirs[i]
					if d.use == nil || d.line != r.Line || d.module != inj {
						continue
					}
					which := d.use.dispatchAtom()
					key := usingVisitKey(inj, which, d.use.Opts)
					match, known := matches[key]
					if !known {
						match = s.usingInjectsAlias(inj, which, d.use.Opts, targetModule, ia.shortName, ia.module, make(map[string]bool))
						matches[key] = match
					}
					if match {
						consumers[r.FilePath] = append(consumers[r.FilePath], d)
					}
				}
			}
		}
		if len(consumers) == 0 {
			continue
		}
		consumerColumns := func(filePath string, line int, module, function string, arity int) []int {
			useSites := consumers[filePath]
			if len(useSites) == 0 {
				return nil
			}
			occurrences, ok := refOccurrencesAt(filePath, line, module, function)
			if !ok {
				return nil
			}
			tf, _ := tokenizedAt(filePath)
			var columns []int
			for _, site := range useSites {
				if site.line > line {
					continue
				}
				for _, occurrence := range occurrences {
					if arity >= 0 && occurrence.arity >= 0 && occurrence.arity != arity {
						continue
					}
					if !site.inScope(occurrence.offset) || slices.Contains(columns, occurrence.column) {
						continue
					}
					if tf != nil {
						active := s.aliasesAt(tf, line-1, occurrence.column)
						short, _, _ := strings.Cut(ia.shortName, ".")
						if active[short] != "" && resolveModule(ia.shortName, active) != ia.module {
							continue
						}
					}
					columns = append(columns, occurrence.column)
				}
			}
			return columns
		}

		if functionName != "" {
			for _, r := range targetRefs {
				if r.Kind == "import" && r.Module == ia.module && len(consumers[r.FilePath]) != 0 {
					importsAt(r.FilePath)
				}
			}
			for _, r := range shortImports {
				if len(consumers[r.FilePath]) != 0 && len(consumerColumns(r.FilePath, r.Line, ia.shortName, "", -1)) > 0 {
					importsAt(r.FilePath)
				}
			}
			for _, r := range functionRefs {
				// For a call imported through an injected alias, the short
				// module name is written on the import, not the call. Check
				// the same lexical use scope there as for a qualified call.
				line, fn := r.Line, functionName
				if _, bare := parser.ImportFilterForRef(r.Kind); bare || r.Kind == "import_only" || r.Kind == parser.RefCallUsing {
					if len(consumers[r.FilePath]) == 0 {
						continue
					}
					file := importsAt(r.FilePath)
					if file == nil {
						continue
					}
					line, fn = 0, ""
					switch r.Kind {
					case "import_only":
						for _, imp := range file.imports {
							if imp.written != ia.shortName || imp.module != ia.module {
								continue
							}
							for _, key := range imp.opts.Keys {
								if key.Line == r.Line && key.Name == functionName {
									line = imp.line
								}
							}
						}
					case parser.RefCallUsing:
						for i := len(file.directives) - 1; i >= 0; i-- {
							d := &file.directives[i]
							if d.use != nil && d.written == ia.shortName && d.module == ia.module && d.line <= r.Line && (d.end == 0 || r.Line <= d.end) {
								line = d.line
								break
							}
						}
					default:
						if imp, ok := file.importForRef(ia.module, ia.shortName, functionName, r.Line, r.Arity); ok && imp != nil {
							line = imp.line
						}
					}
					if line == 0 {
						continue
					}
				}
				columns := consumerColumns(r.FilePath, line, ia.shortName, fn, r.Arity)
				if len(columns) == 0 {
					continue
				}
				out = append(out, injectedAliasReference{
					ModuleReferenceResult: store.ModuleReferenceResult{
						Module:   ia.module,
						FilePath: r.FilePath,
						Line:     r.Line,
						Kind:     r.Kind,
					},
					written: ia.shortName,
					arity:   r.Arity,
					columns: columns,
				})
			}
			continue
		}

		for _, r := range prefixRefs {
			columns := consumerColumns(r.FilePath, r.Line, r.Module, "", -1)
			if len(columns) == 0 {
				continue
			}
			written := r.Module
			r.Module = ia.module + r.Module[len(ia.shortName):]
			out = append(out, injectedAliasReference{ModuleReferenceResult: r, written: written, columns: columns, arity: -1})
		}
	}
	return out, importsByPath
}

// withInjectedAliasReferences merges direct and injected references for the References
// handler. moduleRefs are the module-level references to fullModule, which
// carry the alias line inside the injecting __using__ body.
func (s *Server) withInjectedAliasReferences(fullModule, functionName string, moduleRefs, direct []store.ReferenceResult) []store.ReferenceResult {
	out, _ := s.withInjectedAliasBindings(fullModule, functionName, moduleRefs, direct)
	return out
}

func (s *Server) withInjectedAliasReferencesVisited(fullModule, functionName string, moduleRefs, direct []store.ReferenceResult, visited map[string]bool) []store.ReferenceResult {
	out, _ := s.withInjectedAliasBindingsVisited(fullModule, functionName, moduleRefs, direct, visited)
	return out
}

func (s *Server) withInjectedAliasBindings(fullModule, functionName string, moduleRefs, direct []store.ReferenceResult) ([]store.ReferenceResult, map[string]*importScanFile) {
	return s.withInjectedAliasBindingsVisited(fullModule, functionName, moduleRefs, direct, map[string]bool{fullModule: true})
}

func (s *Server) withInjectedAliasBindingsVisited(fullModule, functionName string, moduleRefs, direct []store.ReferenceResult, visited map[string]bool) ([]store.ReferenceResult, map[string]*importScanFile) {
	if len(moduleRefs) == 0 {
		return direct, nil
	}
	adapted := make([]store.ModuleReferenceResult, 0, len(moduleRefs))
	for _, r := range moduleRefs {
		adapted = append(adapted, store.ModuleReferenceResult{
			Module:   fullModule,
			FilePath: r.FilePath,
			Line:     r.Line,
			Kind:     r.Kind,
		})
	}
	injected, bindings := s.injectedAliasRefsVisited(fullModule, functionName, adapted, functionName == "", visited)
	out := direct
	for _, r := range injected {
		// A module lookup answers with the alias/import/use sites that name
		// the module, not with every call made through it — the same
		// convention the direct lookup follows, which asks for refs with no
		// function. A function lookup wants exactly the call sites.
		if r.Kind == "import" && r.Module != fullModule {
			continue
		}
		if functionName == "" && r.Kind != "alias" && r.Kind != "import" && r.Kind != "use" && r.Kind != "quoted_use" && r.Kind != "require" {
			continue
		}
		out = append(out, store.ReferenceResult{FilePath: r.FilePath, Line: r.Line, Kind: r.Kind, Arity: r.arity})
	}
	// Only a use can hide the fact that two different import receivers
	// name one provider. Apply its effective filter to both sets of rows
	// and carry the current category through the provider check.
	if len(bindings) > 0 {
		kept := out[:0]
		for _, r := range out {
			if _, bare := parser.ImportFilterForRef(r.Kind); bare {
				imp, ok := bindings[r.FilePath].importForRef(fullModule, "", functionName, r.Line, r.Arity)
				if !ok {
					continue
				}
				if imp != nil {
					r.Kind = imp.filter.ReferenceKind()
				}
			}
			kept = append(kept, r)
		}
		out = kept
	}
	return out, bindings
}

func (q quotedDefs) addCompletions(funcPrefix string, seen map[string]bool, items *[]protocol.CompletionItem, inPipe, useSnippets bool) {
	for funcName, defs := range q.defs {
		if !strings.HasPrefix(funcName, funcPrefix) {
			continue
		}
		if useSnippets && elixirFormSnippets[funcName] != "" {
			continue
		}
		for _, d := range defs {
			if !q.visible(d) {
				continue
			}
			key := funcKey(funcName, d.arity)
			if !seen[key] {
				seen[key] = true
				item := protocol.CompletionItem{
					Label:  funcName,
					Kind:   kindToCompletionItemKind(d.kind),
					Detail: d.kind,
					Data: map[string]interface{}{
						"filePath": q.path,
						"line":     d.line,
					},
				}
				applySnippet(&item, funcName, d.arity, d.params, d.kind, inPipe, useSnippets)
				*items = append(*items, item)
			}
		}
	}

}

func (s *Server) addImportCompletions(mod string, filter parser.ImportOptions, funcPrefix string, seen map[string]bool, items *[]protocol.CompletionItem, inPipe, useSnippets bool) {
	results, err := s.store.ListModuleFunctions(mod, true)
	if err != nil {
		return
	}
	for _, r := range results {
		if !filter.AllowsKind(r.Kind) || !filter.Allows(r.Function, r.Arity) {
			continue
		}
		key := funcKey(r.Function, r.Arity)
		if strings.HasPrefix(r.Function, funcPrefix) && !seen[key] {
			if useSnippets && elixirFormSnippets[r.Function] != "" {
				continue
			}
			seen[key] = true
			item := protocol.CompletionItem{
				Label:  r.Function,
				Kind:   kindToCompletionItemKind(r.Kind),
				Detail: r.Module + " (" + r.Kind + ")",
				Data: map[string]interface{}{
					"filePath": r.FilePath,
					"line":     r.Line,
				},
			}
			applySnippet(&item, r.Function, r.Arity, r.Params, r.Kind, inPipe, useSnippets)
			*items = append(*items, item)
		}
	}
	s.addFilteredGeneratedCompletions(mod, "", filter, funcPrefix, seen, items, inPipe, useSnippets)
}

func (tf *TokenizedFile) bareArity(line, col int, name string) int {
	if a, ok := tf.callArityAt(line, col, name); ok {
		return a
	}
	return -1
}

// resolveBareFunctionModule returns the provider at the cursor and, for a
// quoted definition, its source rows. Looking up just the provider again
// could select its own export with the same name and arity.
func (s *Server) resolveBareFunctionModule(filePath string, tf *TokenizedFile, lineNum, col int, functionName string) (string, []store.LookupResult) {
	arity := tf.bareArity(lineNum, col, functionName)
	offset := parser.LineColToOffset(tf.lineStarts, lineNum, col)
	return s.resolveBareFunctionModuleWithOrigin(filePath, tf, lineNum, offset, functionName, arity)
}

// hasCallable ignores types and checks the arity when known.
func hasCallable(results []store.LookupResult, arity int, opts *parser.ImportOptions) bool {
	for _, r := range results {
		if (arity < 0 || r.Arity == arity) && parser.IsFunctionKind(r.Kind) && (opts == nil || opts.AllowsKind(r.Kind)) {
			return true
		}
	}
	return false
}

// A quoted definition has no indexed declaration in the provider.
// Keep its location alongside the module for outgoing calls and references.
func (s *Server) resolveBareFunctionModuleWithOrigin(filePath string, tf *TokenizedFile, lineNum, offset int, functionName string, arity int) (module string, quoted []store.LookupResult) {
	// The module around the cursor, read from the tokens: the index has no
	// module end lines, so after a nested module's end it would name the
	// nested module. A bare call there is a call of the outer module's.
	enclosing := extractEnclosingModuleFromTokens(tf.source, tf.tokens, lineNum)
	var quotes quoteSpans
	mod, rows, isQuoted := s.resolveBareFunctionInScope(filePath, tf, &quotes, enclosing, nil, lineNum, offset, functionName, arity)
	if isQuoted {
		return mod, rows
	}
	return mod, nil
}

// Outgoing hierarchy can supply a scope shared by consecutive calls. Cursor
// queries leave it nil so a local match never needs an import scan.
func (s *Server) resolveBareFunctionInScope(filePath string, tf *TokenizedFile, quotes *quoteSpans, enclosing string, scope *useExpansion, lineNum, offset int, functionName string, arity int) (module string, rows []store.LookupResult, quoted bool) {
	var localDefs []store.LookupResult
	if enclosing != "" {
		if qRows := quotes.local(s, tf, enclosing, offset).lookup(functionName, arity); len(qRows) > 0 {
			return enclosing, qRows, true
		}
		if defs, err := s.store.LookupFunction(enclosing, functionName); err == nil {
			localDefs = filterCallables(defs)
			if len(localDefs) > 0 && (arity < 0 || hasCallable(localDefs, arity, nil)) {
				if arity >= 0 {
					localDefs = slices.DeleteFunc(localDefs, func(r store.LookupResult) bool { return r.Arity != arity })
				}
				return enclosing, localDefs, false
			}
		}
	}

	// A sibling definition in this file is only a fallback. Two imports
	// can supply the same name at different arities, even from this file.
	if scope == nil {
		visible := s.visibleImports(tf, lineNum, offset)
		scope = &visible
	}
	match := scope.lookup(s, functionName, arity, false)
	if match.module != "" {
		return match.module, match.rows, match.quoted
	}
	if len(localDefs) > 0 {
		return enclosing, localDefs, false
	}
	if mod, ok := s.store.LookupFunctionInFile(filePath, functionName, lineNum+1); ok {
		return mod, nil, false
	}
	if match.fallback != "" {
		return match.fallback, nil, false
	}

	// An explicit Kernel import replaces the implicit selection.
	if !hasKernelImport(scope.imports) {
		if kRows := s.lookupImport("Kernel", functionName, parser.ImportOptions{}, arity, false); len(kRows) > 0 {
			return "Kernel", kRows, false
		}
	}

	// An imported module can export a function that a macro generated, which
	// only its BEAM knows about.
	for _, imp := range scope.imports {
		if !imp.filter.Allows(functionName, arity) {
			continue
		}
		if generated, found := s.generatedSymbol(imp.module, "", functionName); found {
			for _, fn := range generated {
				if (arity < 0 || fn.Arity == arity) && imp.filter.AllowsKind(fn.Kind) {
					return imp.module, nil, false
				}
			}
		}
	}

	// Slow fallback: the imported module may itself use a provider.
	for _, imp := range scope.imports {
		if !imp.filter.Allows(functionName, arity) {
			continue
		}
		if _, results := s.lookupPublicQuotedThroughUseOf(imp.module, functionName, arity); hasCallable(results, arity, &imp.filter) {
			return imp.module, nil, false
		}
	}

	return "", nil, false
}

func resolveModule(moduleRef string, aliases map[string]string) string {
	return parser.ExpandAliasPrefix(moduleRef, aliases)
}

func (s *Server) resolveModuleExprAt(tf *TokenizedFile, expr string, lineNum, offset int) string {
	if !strings.Contains(expr, "__MODULE__") {
		return expr
	}
	if offset >= 0 {
		var quotes quoteSpans
		if quotes.inCallerQuote(tf.source, tf.tokens, tf.interpSpans, offset) {
			return ""
		}
	}
	return tf.ResolveModuleExpr(expr, lineNum)
}

func (s *Server) resolveCursorModule(tf *TokenizedFile, moduleRef, filePath string, lineNum, col int, withNesting bool) string {
	offset := parser.LineColToOffset(tf.lineStarts, lineNum, col)
	resolvedRef := s.resolveModuleExprAt(tf, moduleRef, lineNum, offset)
	if resolvedRef == "" {
		return ""
	}
	aliases := s.aliasesAt(tf, lineNum, col)
	if withNesting {
		return s.resolveModuleWithNesting(resolvedRef, aliases, filePath, lineNum)
	}
	return resolveModule(resolvedRef, aliases)
}

func (s *Server) expandUseAliases(uc UseCall, record func(short, full string)) {
	if s == nil || s.store == nil {
		return
	}
	s.collectUseAliases(uc.Module, uc.dispatchAtom(), uc.Opts, record, make(map[string]bool))
}

func (s *Server) collectUseAliases(moduleName, which string, consumerOpts map[string]string, record func(short, full string), visited map[string]bool) {
	if !beginUsingVisit(visited, usingVisitKey(moduleName, which, consumerOpts)) {
		return
	}

	entry := s.cachedUsing(moduleName)
	if entry == nil {
		return
	}
	body := entry.bodyFor(which)
	if body == nil {
		return
	}

	call, binding := 0, 0
	expandTo := func(calls, bindings int) {
		for call < calls || binding < bindings {
			if binding == bindings || call < body.optBindings[binding].callsBefore {
				uc := body.transCalls[call]
				call++
				s.collectUseAliases(uc.Module, uc.dispatchAtom(), callOpts(uc, consumerOpts), record, visited)
				continue
			}
			b := body.optBindings[binding]
			binding++
			if b.kind == "use" {
				if mod, ok := bindingModule(b, consumerOpts); ok && mod != "" {
					s.collectUseAliases(mod, "", bindingOpts(b, consumerOpts), record, visited)
				}
			}
		}
	}
	for _, a := range body.aliasSteps {
		expandTo(a.callsBefore, a.bindingsBefore)
		record(a.short, a.full)
	}
	expandTo(len(body.transCalls), len(body.optBindings))
	for _, transModule := range body.transUses {
		if !body.hasTransCall(transModule) {
			s.collectUseAliases(transModule, "", nil, record, visited)
		}
	}
}

// resolveModuleWithNesting resolves a module reference, falling back to the
// implicit alias created by nested defmodule declarations. In Elixir,
// `defmodule Inner do` inside `defmodule Outer do` creates an implicit alias
// Inner → Outer.Inner within Outer's scope.
func (s *Server) resolveModuleWithNesting(moduleRef string, aliases map[string]string, filePath string, lineNum int) string {
	resolved := resolveModule(moduleRef, aliases)

	// If the alias map resolved it, or it already looks fully qualified, use it
	if resolved != moduleRef {
		return resolved
	}
	if results, err := s.store.LookupModule(resolved); err == nil && len(results) > 0 {
		return resolved
	}

	// Try implicit alias: prepend enclosing parent module(s).
	// Walk up the nesting until we find a match.
	enclosing := s.store.LookupEnclosingModule(filePath, lineNum+1)
	for enclosing != "" {
		candidate := enclosing + "." + moduleRef
		if results, err := s.store.LookupModule(candidate); err == nil && len(results) > 0 {
			return candidate
		}
		// Move up one level: "A.B.C" → "A.B"
		if dot := strings.LastIndex(enclosing, "."); dot >= 0 {
			enclosing = enclosing[:dot]
		} else {
			break
		}
	}

	return resolved
}

func funcKey(name string, arity int) string {
	return name + "/" + strconv.Itoa(arity)
}

// elixirKeywords are plain keyword completions (no snippet expansion).
// They prevent VS Code from falling back to word-based completions when the
// user types a keyword like "do" or "end" and presses Enter.
var elixirKeywords = []string{"do", "end"}

var elixirFormSnippets = map[string]string{
	"do":             "do\n\t$0\nend",
	"defmodule":      "defmodule ${1:Name} do\n\t$0\nend",
	"def":            "def ${1:name}$2 do\n\t$0\nend",
	"defp":           "defp ${1:name}$2 do\n\t$0\nend",
	"defmacro":       "defmacro ${1:name}$2 do\n\t$0\nend",
	"defmacrop":      "defmacrop ${1:name}$2 do\n\t$0\nend",
	"defstruct":      "defstruct [${1:fields}]$0",
	"defexception":   "defexception [${1:fields}]$0",
	"defprotocol":    "defprotocol ${1:Name} do\n\t$0\nend",
	"defimpl":        "defimpl ${1:Protocol}, for: ${2:Type} do\n\t$0\nend",
	"defdelegate":    "defdelegate ${1:func}$2, to: ${3:module}$0",
	"defguard":       "defguard ${1:name}$2 when ${3:condition}$0",
	"defguardp":      "defguardp ${1:name}$2 when ${3:condition}$0",
	"defoverridable": "defoverridable ${1:name}: ${2:arity}$0",
	"for":            "for ${1:pattern} <- ${2:enumerable} do\n\t$0\nend",
	"with":           "with ${1:pattern} <- ${2:expression} do\n\t$0\nend",
	"case":           "case ${1:expression} do\n\t${2:pattern} ->\n\t\t$0\nend",
	"cond":           "cond do\n\t${1:condition} ->\n\t\t$0\nend",
	"if":             "if ${1:condition} do\n\t$0\nelse\n\t${2}\nend",
	"unless":         "unless ${1:condition} do\n\t$0\nend",
	"receive":        "receive do\n\t${1:pattern} ->\n\t\t$0\nend",
	"try":            "try do\n\t$0\nrescue\n\t${1:exception} ->\n\t\t${2:handler}\nend",
	"quote":          "quote do\n\t$0\nend",
	"fn":             "fn ${1:args} -> $0 end",
}

// noParenFuncs are macros conventionally written without parentheses in Elixir,
// such as ExUnit's test/describe. When generating completion snippets or plain
// call text, these names produce `name arg1, arg2` instead of `name(arg1, arg2)`.
var noParenFuncs = map[string]bool{
	"test":            true,
	"describe":        true,
	"assert":          true,
	"refute":          true,
	"assert_raise":    true,
	"assert_receive":  true,
	"assert_received": true,
	"refute_receive":  true,
	"refute_received": true,
	"setup":           true,
	"setup_all":       true,
	"catch_error":     true,
	"catch_exit":      true,
	"catch_throw":     true,
}

// doBlockSnippets provides custom snippet templates for functions that take
// do/end blocks. These are applied when the function is in scope via the
// import/use-chain (unlike elixirFormSnippets which are global special forms).
var doBlockSnippets = map[string]string{
	"test":         "test \"${1:description}\" do\n\t$0\nend",
	"describe":     "describe \"${1:description}\" do\n\t$0\nend",
	"setup":        "setup do\n\t$0\nend",
	"setup_all":    "setup_all do\n\t$0\nend",
	"assert_raise": "assert_raise ${1:exception} do\n\t$0\nend",
}

func applySnippet(item *protocol.CompletionItem, name string, arity int, params string, kind string, inPipe bool, useSnippets bool) {
	item.Label = fmt.Sprintf("%s/%d", name, arity)
	item.FilterText = name

	// Check for a do-block snippet template first. These provide full
	// do/end block structure (e.g. `test "..." do ... end`) and take
	// priority over auto-generated arg lists.
	if useSnippets && isMacroKind(kind) {
		if tmpl, ok := doBlockSnippets[name]; ok {
			item.InsertTextFormat = protocol.InsertTextFormatSnippet
			item.InsertText = tmpl
			return
		}
	}

	snippetArity := arity
	snippetParams := params
	paramStartIndex := 1
	if inPipe && arity > 0 {
		snippetArity--
		paramStartIndex = 2
		if snippetParams != "" {
			if commaIdx := strings.IndexByte(snippetParams, ','); commaIdx >= 0 {
				snippetParams = snippetParams[commaIdx+1:]
			} else {
				snippetParams = ""
			}
		}
	}

	noParen := noParenFuncs[name]

	if !useSnippets {
		if snippetArity > 0 {
			item.InsertText = functionCallText(name, snippetArity, snippetParams, paramStartIndex, noParen)
		} else if noParen {
			item.InsertText = name
		} else {
			item.InsertText = name + "()"
		}
		return
	}

	if snippetArity > 0 {
		item.InsertTextFormat = protocol.InsertTextFormatSnippet
		item.InsertText = functionSnippet(name, snippetArity, snippetParams, paramStartIndex, noParen)
	} else if noParen {
		item.InsertText = name
	} else {
		item.InsertText = name + "()"
	}
}

func isMacroKind(kind string) bool {
	return kind == "defmacro" || kind == "defmacrop"
}

func functionSnippet(name string, arity int, params string, paramStartIndex int, noParen bool) string {
	return buildCallText(name, arity, params, true, paramStartIndex, noParen)
}

func functionCallText(name string, arity int, params string, paramStartIndex int, noParen bool) string {
	return buildCallText(name, arity, params, false, paramStartIndex, noParen)
}

func buildCallText(name string, arity int, params string, snippet bool, paramStartIndex int, noParen bool) string {
	if paramStartIndex < 1 {
		paramStartIndex = 1
	}
	var paramNames []string
	if params != "" {
		paramNames = strings.Split(params, ",")
	}
	var args []string
	for i := 0; i < arity; i++ {
		paramName := fmt.Sprintf("arg%d", paramStartIndex+i)
		if i < len(paramNames) {
			paramName = paramNames[i]
		}
		if snippet {
			args = append(args, fmt.Sprintf("${%d:%s}", i+1, paramName))
		} else {
			args = append(args, paramName)
		}
	}
	if noParen {
		if snippet {
			return name + " " + strings.Join(args, ", ") + "$0"
		}
		return name + " " + strings.Join(args, ", ")
	}
	call := name + "(" + strings.Join(args, ", ") + ")"
	if snippet {
		call += "$0"
	}
	return call
}

func kindToCompletionItemKind(kind string) protocol.CompletionItemKind {
	switch kind {
	case "module", "defprotocol":
		return protocol.CompletionItemKindModule
	case "type", "typep", "opaque":
		return protocol.CompletionItemKindTypeParameter
	default:
		return protocol.CompletionItemKindFunction
	}
}
func (s *Server) CompletionResolve(ctx context.Context, params *protocol.CompletionItem) (*protocol.CompletionItem, error) {
	if params.Data == nil {
		return params, nil
	}

	raw, err := json.Marshal(params.Data)
	if err != nil {
		return params, nil
	}

	var data struct {
		FilePath          string `json:"filePath"`
		Line              int    `json:"line"`
		GeneratedModule   string `json:"generatedModule"`
		GeneratedFunction string `json:"generatedFunction"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return params, nil
	}
	if data.GeneratedModule != "" && data.GeneratedFunction != "" {
		if hover := s.hoverFromGenerated(data.GeneratedModule, "", data.GeneratedFunction); hover != nil {
			params.Documentation = hover.Contents
		}
		return params, nil
	}
	if data.FilePath == "" {
		return params, nil
	}

	cleaned := filepath.Clean(data.FilePath)
	inProject := strings.HasPrefix(cleaned, s.projectRoot+string(os.PathSeparator))
	stdlibRoot := s.StdlibRoot()
	inStdlib := stdlibRoot != "" && strings.HasPrefix(cleaned, stdlibRoot+string(os.PathSeparator))
	if !inProject && !inStdlib {
		return params, nil
	}

	fileData, err := os.ReadFile(cleaned)
	if err != nil {
		return params, nil
	}

	lines := strings.Split(string(fileData), "\n")
	defIdx := data.Line - 1
	if defIdx < 0 || defIdx >= len(lines) {
		return params, nil
	}

	tf := NewTokenizedFile(string(fileData))
	doc, spec := tf.ExtractDocAbove(defIdx)
	signature := extractSignature(lines, defIdx)
	content := formatHoverContent(doc, spec, signature)

	if content != "" {
		params.Documentation = protocol.MarkupContent{
			Kind:  protocol.Markdown,
			Value: content,
		}
	}

	return params, nil
}
func (s *Server) Declaration(ctx context.Context, params *protocol.DeclarationParams) ([]protocol.Location, error) {
	docURI := string(params.TextDocument.URI)
	if s.debug {
		t0 := time.Now()
		s.debugf("Declaration request: uri=%s line=%d col=%d", docURI, params.Position.Line, params.Position.Character)
		defer func() { s.debugf("Declaration: total %s", time.Since(t0).Round(time.Microsecond)) }()
	}

	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		s.debugf("Declaration: document not open")
		return nil, nil
	}

	path := uriToPath(params.TextDocument.URI)
	lines := strings.Split(text, "\n")
	lineNum := int(params.Position.Line)
	col := s.inCol(lines, lineNum, params.Position.Character)

	if lineNum >= len(lines) {
		return nil, nil
	}

	// Use the enclosing function to get both name, arity, and module for precise matching.
	// Fall back to expression extraction if the cursor is not inside a function body.
	currentModule := ""
	functionName := ""
	arity := -1
	var tf *TokenizedFile
	ensureTF := func() *TokenizedFile {
		if tf == nil {
			tf = s.docs.GetTokenizedFile(docURI)
			if tf == nil {
				tf = NewTokenizedFile(text)
			}
		}
		return tf
	}
	if mod, fn, ar, _, found := s.store.LookupEnclosingFunction(path, lineNum+1); found {
		currentModule = mod
		functionName = fn
		arity = ar
	}
	if functionName == "" {
		exprCtx := ensureTF().ExpressionAtCursor(lineNum, col)
		if exprCtx.Empty() {
			s.debugf("Declaration: no expression at cursor")
			return nil, nil
		}
		functionName = exprCtx.FunctionName
		if functionName == "" {
			s.debugf("Declaration: no function name in expression")
			return nil, nil
		}
	}
	if currentModule == "" {
		t := ensureTF()
		currentModule = extractEnclosingModuleFromTokens(t.source, t.tokens, lineNum)
	}

	s.debugf("Declaration: module=%s function=%s arity=%d", currentModule, functionName, arity)

	appendCallbackLocations := func(locations []protocol.Location, behaviourModule string) []protocol.Location {
		callbacks, err := s.store.LookupCallbackDef(behaviourModule, functionName)
		if err != nil {
			return locations
		}
		s.debugf("Declaration: found %d callbacks in %s for %s", len(callbacks), behaviourModule, functionName)
		for _, cb := range callbacks {
			if arity >= 0 && cb.Arity != arity {
				continue
			}
			locations = append(locations, protocol.Location{
				URI:   uri.File(cb.FilePath),
				Range: lineRange(cb.Line - 1),
			})
		}
		return locations
	}

	var locations []protocol.Location

	// Check for callbacks defined in the current module itself (common pattern where
	// a module defines @callback and @impl def in the same file).
	if currentModule != "" {
		locations = appendCallbackLocations(locations, currentModule)
	}

	// Also check declared @behaviour and `use` modules for callbacks defined elsewhere.
	behaviours, err := s.store.LookupBehavioursForFile(path)
	s.debugf("Declaration: behaviours for file: %v (err=%v)", behaviours, err)
	if err == nil {
		for _, behaviour := range behaviours {
			if behaviour == currentModule {
				continue // already checked above
			}
			locations = appendCallbackLocations(locations, behaviour)
		}
	}

	// Fallback: walk the enclosing module's transitive use-chain (including
	// dynamic `use unquote(mod)` options) looking for @callback definitions.
	if len(locations) == 0 && functionName != "" {
		if callbacks := s.findCallbacksViaUseChain(ensureTF(), currentModule, functionName, arity); len(callbacks) > 0 {
			s.debugf("Declaration: found %d callbacks via use-chain for %s/%d", len(callbacks), functionName, arity)
			for _, cb := range callbacks {
				locations = append(locations, protocol.Location{
					URI:   uri.File(cb.FilePath),
					Range: lineRange(cb.Line - 1),
				})
			}
		}
	}

	// Last resort: if an @impl annotation is present but the chain still yielded
	// nothing, do a project-wide callback search by name/arity.
	if len(locations) == 0 && functionName != "" {
		implModule := extractImplAnnotation(lines, lineNum)
		if implModule == "true" {
			s.debugf("Declaration: @impl true global fallback for %s/%d", functionName, arity)
			if callbacks, err := s.store.LookupCallbackDefGlobal(functionName, arity); err == nil {
				for _, cb := range callbacks {
					locations = append(locations, protocol.Location{
						URI:   uri.File(cb.FilePath),
						Range: lineRange(cb.Line - 1),
					})
				}
			}
		} else if implModule != "" {
			s.debugf("Declaration: @impl %s fallback for %s/%d", implModule, functionName, arity)
			locations = appendCallbackLocations(locations, implModule)
		}
	}

	s.debugf("Declaration: returning %d locations", len(locations))
	return locations, nil
}

// extractImplAnnotation scans backward from lineNum for an @impl annotation
// on the preceding non-blank lines. Returns the module name ("true" for @impl true,
// the module string for @impl SomeModule, or "" if none found).
func extractImplAnnotation(lines []string, lineNum int) string {
	for i := lineNum - 1; i >= 0 && i >= lineNum-3; i-- {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "@impl ") {
			return strings.TrimSpace(trimmed[len("@impl "):])
		}
		// Stop at the first non-blank, non-@impl line
		break
	}
	return ""
}

// findCallbacksViaUseChain walks the transitive use-chain of currentModule
// (using the same cached __using__ entries and lexical alias/option resolution
// as navigation) and collects @callback definitions matching functionName/arity.
func (s *Server) findCallbacksViaUseChain(tf *TokenizedFile, currentModule, functionName string, arity int) []store.CallbackResult {
	visited := make(map[string]bool)
	var results []store.CallbackResult
	for _, call := range s.moduleLevelUses(tf) {
		if currentModule != "" && call.owner != "" && call.owner != currentModule {
			continue
		}
		s.collectCallbacksInChainFor(call.Module, call.dispatchAtom(), call.Opts, functionName, arity, visited, &results)
	}
	return results
}

func (s *Server) collectCallbacksInChainFor(moduleName, which string, opts map[string]string, functionName string, arity int, visited map[string]bool, results *[]store.CallbackResult) {
	if !beginUsingVisit(visited, usingVisitKey(moduleName, which, opts)) {
		return
	}

	if callbacks, err := s.store.LookupCallbackDef(moduleName, functionName); err == nil {
		for _, cb := range callbacks {
			if arity < 0 || cb.Arity == arity {
				*results = append(*results, cb)
			}
		}
	}

	entry := s.cachedUsing(moduleName)
	if entry == nil {
		return
	}
	body := entry.bodyFor(which)
	if body == nil {
		return
	}
	for _, call := range body.transCalls {
		s.collectCallbacksInChainFor(call.Module, call.dispatchAtom(), callOpts(call, opts), functionName, arity, visited, results)
	}
	for _, b := range body.optBindings {
		if b.kind == "use" {
			if mod, ok := bindingModule(b, opts); ok && mod != "" {
				s.collectCallbacksInChainFor(mod, "", bindingOpts(b, opts), functionName, arity, visited, results)
			}
		}
	}
	for _, transModule := range body.transUses {
		if !body.hasTransCall(transModule) {
			s.collectCallbacksInChainFor(transModule, "", nil, functionName, arity, visited, results)
		}
	}
	for _, optMod := range body.optUses {
		s.collectCallbacksInChainFor(optMod, "", nil, functionName, arity, visited, results)
	}
}

func (s *Server) DidChangeConfiguration(ctx context.Context, params *protocol.DidChangeConfigurationParams) error {
	return nil
}
func (s *Server) DidChangeWatchedFiles(ctx context.Context, params *protocol.DidChangeWatchedFilesParams) error {
	for _, change := range params.Changes {
		path := uriToPath(change.URI)
		if path == "" {
			continue
		}
		if filepath.Base(path) == ".formatter.exs" {
			s.restartBeamForFormatterConfig(path)
			continue
		}
		if base := filepath.Base(path); base == "mix.exs" || base == "mix.lock" {
			s.ManifestChanged()
		} else if strings.Contains(path, string(filepath.Separator)+"_build"+string(filepath.Separator)) {
			s.index.beamFailures.forget()
		}
		switch change.Type {
		case protocol.FileChangeTypeCreated, protocol.FileChangeTypeChanged:
			if s.workspaceEvents != nil {
				s.workspaceEvents.ReconcileFile(path)
			} else {
				if s.index.backgroundWork.start() {
					go func() { // see DidSave
						defer s.index.backgroundWork.done()
						defer s.index.reporter.Recover("index", "a single-file index update")
						_ = s.ReconcileFile(path)
					}()
				}
			}
		case protocol.FileChangeTypeDeleted:
			if s.workspaceEvents != nil {
				s.workspaceEvents.RemoveFile(path)
			} else {
				go func() {
					defer s.index.reporter.Recover("index", "a single-file index removal")
					s.RemoveFile(path)
				}()
			}
		}
	}
	return nil
}
func (s *Server) DidChangeWorkspaceFolders(ctx context.Context, params *protocol.DidChangeWorkspaceFoldersParams) error {
	return nil
}
func (s *Server) DocumentColor(ctx context.Context, params *protocol.DocumentColorParams) ([]protocol.ColorInformation, error) {
	return nil, nil
}
func (s *Server) DocumentHighlight(ctx context.Context, params *protocol.DocumentHighlightParams) ([]protocol.DocumentHighlight, error) {
	docURI := string(params.TextDocument.URI)
	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		return nil, nil
	}

	lines := strings.Split(text, "\n")
	lineNum := int(params.Position.Line)
	col := s.inCol(lines, lineNum, params.Position.Character)

	tree, src, release, hasTree := s.docs.GetTree(docURI)
	if !hasTree {
		return nil, nil
	}
	defer release()
	root := tree.RootNode()

	// Try scope-aware variable highlight first
	if occs := treesitter.FindVariableOccurrencesWithTree(root, src, uint(lineNum), uint(col)); len(occs) > 0 {
		var highlights []protocol.DocumentHighlight
		for _, occ := range occs {
			highlights = append(highlights, protocol.DocumentHighlight{
				Range: protocol.Range{
					Start: s.outPos(lines, int(occ.Line), int(occ.StartCol)),
					End:   s.outPos(lines, int(occ.Line), int(occ.EndCol)),
				},
				Kind: protocol.DocumentHighlightKindText,
			})
		}
		return highlights, nil
	}

	tf := s.docs.GetTokenizedFile(docURI)
	if tf == nil {
		tf = NewTokenizedFile(text)
	}
	curCtx := tf.ExpressionAtCursor(lineNum, col)
	if curCtx.Empty() {
		return nil, nil
	}

	token := curCtx.FunctionName
	if token == "" {
		token = moduleLastSegment(curCtx.ModuleRef)
	}
	if token == "" {
		return nil, nil
	}

	// Reuse the same parsed tree for token occurrences
	occs := treesitter.FindTokenOccurrencesWithTree(root, src, token)
	if len(occs) == 0 {
		return nil, nil
	}

	var highlights []protocol.DocumentHighlight
	for _, occ := range occs {
		highlights = append(highlights, protocol.DocumentHighlight{
			Range: protocol.Range{
				Start: s.outPos(lines, int(occ.Line), int(occ.StartCol)),
				End:   s.outPos(lines, int(occ.Line), int(occ.EndCol)),
			},
			Kind: protocol.DocumentHighlightKindText,
		})
	}
	return highlights, nil
}
func (s *Server) DocumentLink(ctx context.Context, params *protocol.DocumentLinkParams) ([]protocol.DocumentLink, error) {
	return nil, nil
}
func (s *Server) DocumentLinkResolve(ctx context.Context, params *protocol.DocumentLink) (*protocol.DocumentLink, error) {
	return nil, nil
}
func (s *Server) DocumentSymbol(ctx context.Context, params *protocol.DocumentSymbolParams) ([]interface{}, error) {
	docURI := string(params.TextDocument.URI)
	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		return nil, nil
	}

	var tokens []parser.Token
	var source []byte
	if cachedTokens, cachedSrc, ok := s.docs.GetTokens(docURI); ok {
		tokens = cachedTokens
		source = cachedSrc
	} else {
		source = []byte(text)
		tokens = parser.Tokenize(source)
	}

	lines := strings.Split(text, "\n")
	lastLine := len(lines) - 1
	n := len(tokens)

	tokText := func(t parser.Token) string { return string(source[t.Start:t.End]) }

	// tokCol returns the 0-based column of token t within its line.
	tokCol := func(t parser.Token) int {
		lineStart := t.Start
		for lineStart > 0 && source[lineStart-1] != '\n' {
			lineStart--
		}
		return t.Start - lineStart
	}

	// nextSig returns the index of the next significant (non-EOL, non-comment) token.
	nextSig := func(from int) int { return parser.NextSigToken(tokens, n, from) }

	type symbolEntry struct {
		symbol    protocol.DocumentSymbol
		module    string
		parentIdx int
	}

	type blockFrame struct {
		name     string
		depth    int
		entryIdx int
		end      int // exclusive token boundary of a function with an inline body
	}

	var entries []symbolEntry
	var moduleStack []blockFrame
	var funcStack []blockFrame
	depth := 0

	currentParentIdx := func() int {
		if len(funcStack) > 0 {
			return funcStack[len(funcStack)-1].entryIdx
		}
		if len(moduleStack) > 0 {
			return moduleStack[len(moduleStack)-1].entryIdx
		}
		return -1
	}

	currentModule := func() string {
		if len(moduleStack) > 0 {
			return moduleStack[len(moduleStack)-1].name
		}
		return ""
	}

	// lineEndChar returns the character length of the given 0-based line index.
	lineEndChar := func(lineIdx int) int {
		if lineIdx >= 0 && lineIdx < len(lines) {
			return len(lines[lineIdx])
		}
		return 0
	}

	// isLineFirstSignificant returns true if tokens[i] is the first
	// non-EOL/comment token on its line.
	isLineFirstSignificant := func(i int) bool {
		tokLine := tokens[i].Line
		for j := i - 1; j >= 0; j-- {
			k := tokens[j].Kind
			if k == parser.TokEOL || k == parser.TokEOF {
				return true
			}
			if k == parser.TokComment {
				continue
			}
			if len(moduleStack) > 0 && moduleStack[len(moduleStack)-1].end > 0 &&
				(k == parser.TokOpenParen || k == parser.TokColon || k == parser.TokOther && tokText(tokens[j]) == ";") {
				return true
			}
			if tokens[j].Line == tokLine {
				return false
			}
			return true
		}
		return true
	}

	for i := 0; i < n; i++ {
		tok := tokens[i]
		for len(moduleStack) > 0 && moduleStack[len(moduleStack)-1].end > 0 && i >= moduleStack[len(moduleStack)-1].end {
			moduleStack = moduleStack[:len(moduleStack)-1]
		}
		if len(funcStack) > 0 {
			if end := funcStack[len(funcStack)-1].end; end > 0 && i >= end {
				funcStack = funcStack[:len(funcStack)-1]
			}
		}

		switch tok.Kind {
		case parser.TokEnd:
			// An `end` after other code on its line, as in `def foo do :ok end`,
			// closes its frame too.
			lineIdx := tok.Line - 1
			endPos := s.outPos(lines, lineIdx, lineEndChar(lineIdx))

			prevDepth := depth
			parser.TrackBlockDepth(tok.Kind, &depth)

			if len(funcStack) > 0 && funcStack[len(funcStack)-1].depth == prevDepth {
				entries[funcStack[len(funcStack)-1].entryIdx].symbol.Range.End = endPos
				funcStack = funcStack[:len(funcStack)-1]
			} else if len(moduleStack) > 0 && moduleStack[len(moduleStack)-1].depth == prevDepth {
				entries[moduleStack[len(moduleStack)-1].entryIdx].symbol.Range.End = endPos
				moduleStack = moduleStack[:len(moduleStack)-1]
			}

		case parser.TokDefmodule, parser.TokDefprotocol, parser.TokDefimpl:
			if !isLineFirstSignificant(i) {
				continue
			}
			keyword := tokText(tok)
			lineIdx := tok.Line - 1
			indent := tokCol(tok)

			j := nextSig(i + 1)
			name, afterName := parser.CollectModuleName(source, tokens, n, j)
			if name == "" {
				continue
			}

			curMod := currentModule()
			fullName := name
			if keyword != "defimpl" {
				fullName, _, _ = parser.NestedModuleName(name, curMod)
			}

			kind := defKindToSymbolKind(keyword)
			if keyword == "defmodule" {
				kind = defKindToSymbolKind("module")
			}

			nameCol := strings.Index(lines[lineIdx], name)
			if nameCol < 0 {
				nameCol = indent
			}

			headEnd := parser.ScanModuleHeadEnd(source, tokens, afterName)
			hasDoBlock := headEnd < n && tokens[headEnd].Kind == parser.TokDo
			rangeEnd := protocol.Position{Line: uint32(lastLine), Character: 0}
			var start, end int
			if !hasDoBlock {
				start, end = parser.ScanDeclarationBody(source, tokens, headEnd)
				endLine := tokens[end-1].EndLine(source) - 1
				rangeEnd = s.outPos(lines, endLine, lineEndChar(endLine))
				i = end - 1
			}
			entryIdx := len(entries)
			moduleParentIdx := -1
			if len(moduleStack) > 0 {
				moduleParentIdx = moduleStack[len(moduleStack)-1].entryIdx
			}
			entries = append(entries, symbolEntry{
				symbol: protocol.DocumentSymbol{
					Name:   name,
					Detail: keyword,
					Kind:   kind,
					Range: protocol.Range{
						Start: protocol.Position{Line: uint32(lineIdx), Character: 0},
						End:   rangeEnd,
					},
					SelectionRange: protocol.Range{
						Start: s.outPos(lines, lineIdx, nameCol),
						End:   s.outPos(lines, lineIdx, nameCol+len(name)),
					},
				},
				module:    curMod,
				parentIdx: moduleParentIdx,
			})
			if hasDoBlock {
				depth++
				moduleStack = append(moduleStack, blockFrame{name: fullName, depth: depth, entryIdx: entryIdx})
				i = headEnd
			} else if start < end {
				moduleStack = append(moduleStack, blockFrame{name: fullName, depth: -1, entryIdx: entryIdx, end: end})
				i = start - 1
			}

		case parser.TokDef, parser.TokDefp, parser.TokDefmacro, parser.TokDefmacrop,
			parser.TokDefguard, parser.TokDefguardp, parser.TokDefdelegate:
			if !isLineFirstSignificant(i) {
				continue
			}
			curMod := currentModule()
			if curMod == "" {
				continue
			}
			kind := tokText(tok)
			lineIdx := tok.Line - 1

			funcName, j, ok := parser.StaticDeclarationName(source, tokens, n, i)
			if !ok {
				continue
			}
			nameCol := tokCol(tokens[j])
			arity, _, _, headFrom := parser.CollectDeclarationParams(source, tokens, n, j+1)
			nameWithArity := fmt.Sprintf("%s/%d", funcName, arity)

			headEnd := parser.ScanFunctionHeadEnd(source, tokens, headFrom)
			hasDoBlock := headEnd < n && tokens[headEnd].Kind == parser.TokDo

			rangeEnd := s.outPos(lines, lineIdx, lineEndChar(lineIdx))
			var bodyStart, bodyEnd int
			if hasDoBlock {
				rangeEnd = protocol.Position{Line: uint32(lastLine), Character: 0}
			} else {
				bodyStart, bodyEnd = parser.ScanDeclarationBody(source, tokens, headEnd)
				if bodyEnd > i {
					endLine := tokens[bodyEnd-1].EndLine(source) - 1
					rangeEnd = s.outPos(lines, endLine, lineEndChar(endLine))
				}
			}

			entryIdx := len(entries)
			entries = append(entries, symbolEntry{
				symbol: protocol.DocumentSymbol{
					Name:   nameWithArity,
					Detail: kind,
					Kind:   defKindToSymbolKind(kind),
					Range: protocol.Range{
						Start: protocol.Position{Line: uint32(lineIdx), Character: 0},
						End:   rangeEnd,
					},
					SelectionRange: protocol.Range{
						Start: s.outPos(lines, lineIdx, nameCol),
						End:   s.outPos(lines, lineIdx, nameCol+len(funcName)),
					},
				},
				module:    curMod,
				parentIdx: currentParentIdx(),
			})

			if hasDoBlock {
				depth++
				funcStack = append(funcStack, blockFrame{depth: depth, entryIdx: entryIdx})
				i = headEnd
			} else if bodyStart < bodyEnd {
				funcStack = append(funcStack, blockFrame{depth: -1, entryIdx: entryIdx, end: bodyEnd})
				i = bodyStart - 1
			}

		case parser.TokDefstruct:
			if !isLineFirstSignificant(i) {
				continue
			}
			curMod := currentModule()
			if curMod == "" {
				continue
			}
			lineIdx := tok.Line - 1
			indent := tokCol(tok)
			entries = append(entries, symbolEntry{
				symbol: protocol.DocumentSymbol{
					Name:   "defstruct",
					Detail: "defstruct",
					Kind:   defKindToSymbolKind("defstruct"),
					Range: protocol.Range{
						Start: protocol.Position{Line: uint32(lineIdx), Character: 0},
						End:   s.outPos(lines, lineIdx, lineEndChar(lineIdx)),
					},
					SelectionRange: protocol.Range{
						Start: s.outPos(lines, lineIdx, indent),
						End:   s.outPos(lines, lineIdx, indent+9),
					},
				},
				module:    curMod,
				parentIdx: currentParentIdx(),
			})

		case parser.TokDefexception:
			if !isLineFirstSignificant(i) {
				continue
			}
			curMod := currentModule()
			if curMod == "" {
				continue
			}
			lineIdx := tok.Line - 1
			indent := tokCol(tok)
			entries = append(entries, symbolEntry{
				symbol: protocol.DocumentSymbol{
					Name:   "defexception",
					Detail: "defexception",
					Kind:   defKindToSymbolKind("defexception"),
					Range: protocol.Range{
						Start: protocol.Position{Line: uint32(lineIdx), Character: 0},
						End:   s.outPos(lines, lineIdx, lineEndChar(lineIdx)),
					},
					SelectionRange: protocol.Range{
						Start: s.outPos(lines, lineIdx, indent),
						End:   s.outPos(lines, lineIdx, indent+12),
					},
				},
				module:    curMod,
				parentIdx: currentParentIdx(),
			})

		case parser.TokAttrType:
			if !isLineFirstSignificant(i) {
				continue
			}
			curMod := currentModule()
			if curMod == "" {
				continue
			}
			attrText := tokText(tok)
			var kind string
			switch attrText {
			case "@typep":
				kind = "typep"
			case "@type":
				kind = "type"
			case "@opaque":
				kind = "opaque"
			default:
				continue
			}
			lineIdx := tok.Line - 1

			name, j, ok := parser.StaticDeclarationName(source, tokens, n, i)
			if !ok {
				continue
			}
			nameCol := tokCol(tokens[j])
			j = nextSig(j + 1)
			arity, _, _, _ := parser.CollectParams(source, tokens, n, j)
			nameWithArity := fmt.Sprintf("%s/%d", name, arity)

			entries = append(entries, symbolEntry{
				symbol: protocol.DocumentSymbol{
					Name:   nameWithArity,
					Detail: "@" + kind,
					Kind:   defKindToSymbolKind(kind),
					Range: protocol.Range{
						Start: protocol.Position{Line: uint32(lineIdx), Character: 0},
						End:   s.outPos(lines, lineIdx, lineEndChar(lineIdx)),
					},
					SelectionRange: protocol.Range{
						Start: s.outPos(lines, lineIdx, nameCol),
						End:   s.outPos(lines, lineIdx, nameCol+len(name)),
					},
				},
				module:    curMod,
				parentIdx: currentParentIdx(),
			})

		case parser.TokAttrCallback:
			if !isLineFirstSignificant(i) {
				continue
			}
			curMod := currentModule()
			if curMod == "" {
				continue
			}
			attrText := tokText(tok)
			var kind string
			switch attrText {
			case "@callback":
				kind = "callback"
			case "@macrocallback":
				kind = "macrocallback"
			default:
				continue
			}
			lineIdx := tok.Line - 1

			name, j, ok := parser.StaticDeclarationName(source, tokens, n, i)
			if !ok {
				continue
			}
			nameCol := tokCol(tokens[j])
			j = nextSig(j + 1)
			arity, _, _, _ := parser.CollectParams(source, tokens, n, j)
			nameWithArity := fmt.Sprintf("%s/%d", name, arity)

			entries = append(entries, symbolEntry{
				symbol: protocol.DocumentSymbol{
					Name:   nameWithArity,
					Detail: "@" + kind,
					Kind:   defKindToSymbolKind(kind),
					Range: protocol.Range{
						Start: protocol.Position{Line: uint32(lineIdx), Character: 0},
						End:   s.outPos(lines, lineIdx, lineEndChar(lineIdx)),
					},
					SelectionRange: protocol.Range{
						Start: s.outPos(lines, lineIdx, nameCol),
						End:   s.outPos(lines, lineIdx, nameCol+len(name)),
					},
				},
				module:    curMod,
				parentIdx: currentParentIdx(),
			})

		case parser.TokIdent:
			// Bare macro calls with do blocks (describe, test, setup, etc.)
			curMod := currentModule()
			if curMod == "" {
				continue
			}
			if !isLineFirstSignificant(i) {
				continue
			}
			macroName := tokText(tok)
			if parser.IsElixirKeyword(macroName) {
				continue
			}
			// Skip keyword keys like "reduce:" — the token after the ident is TokColon
			if i+1 < n && tokens[i+1].Kind == parser.TokColon {
				continue
			}
			doIdx, nextPos, hasDoBlock := parser.ScanForwardToMacroCallBlockDo(tokens, n, i+1)
			if !hasDoBlock {
				continue
			}

			lineIdx := tok.Line - 1
			indent := tokCol(tok)

			// Extract the argument between the macro name and `do` from source bytes.
			// Collapse internal whitespace so a multi-line keyword-arg head renders
			// as a single-line outline label.
			label := macroName
			argBytes := source[tok.End:tokens[doIdx].Start]
			arg := strings.Join(strings.Fields(string(argBytes)), " ")
			if len(arg) >= 2 && arg[0] == '"' && arg[len(arg)-1] == '"' {
				arg = arg[1 : len(arg)-1]
			}
			if arg != "" {
				label = macroName + " " + arg
			}

			entryIdx := len(entries)
			entries = append(entries, symbolEntry{
				symbol: protocol.DocumentSymbol{
					Name:   label,
					Detail: macroName,
					Kind:   protocol.SymbolKindFunction,
					Range: protocol.Range{
						Start: protocol.Position{Line: uint32(lineIdx), Character: 0},
						End:   protocol.Position{Line: uint32(lastLine), Character: 0},
					},
					SelectionRange: protocol.Range{
						Start: s.outPos(lines, lineIdx, indent),
						End:   s.outPos(lines, lineIdx, indent+len(macroName)),
					},
				},
				module:    curMod,
				parentIdx: currentParentIdx(),
			})
			depth++
			funcStack = append(funcStack, blockFrame{depth: depth, entryIdx: entryIdx})
			i = nextPos - 1

		case parser.TokDo, parser.TokFn:
			parser.TrackBlockDepth(tok.Kind, &depth)
		}
	}

	// Build hierarchical tree using parentIdx references.
	type symNode struct {
		sym      protocol.DocumentSymbol
		children []int
	}
	nodes := make([]symNode, len(entries))
	for i, e := range entries {
		nodes[i] = symNode{sym: e.symbol}
	}

	var rootIndices []int
	for i, e := range entries {
		if e.parentIdx >= 0 && e.parentIdx < len(nodes) {
			nodes[e.parentIdx].children = append(nodes[e.parentIdx].children, i)
		} else {
			rootIndices = append(rootIndices, i)
		}
	}

	var buildSymbol func(idx int) protocol.DocumentSymbol
	buildSymbol = func(idx int) protocol.DocumentSymbol {
		s := nodes[idx].sym
		for _, childIdx := range nodes[idx].children {
			s.Children = append(s.Children, buildSymbol(childIdx))
		}
		return s
	}

	var result []interface{}
	for _, idx := range rootIndices {
		result = append(result, buildSymbol(idx))
	}
	return result, nil
}

func defKindToSymbolKind(kind string) protocol.SymbolKind {
	if parser.IsFunctionKind(kind) {
		return protocol.SymbolKindFunction
	}
	switch kind {
	case "module", "defimpl":
		return protocol.SymbolKindModule
	case "defprotocol":
		return protocol.SymbolKindInterface
	case "type", "typep", "opaque":
		return protocol.SymbolKindTypeParameter
	case "callback", "macrocallback":
		return protocol.SymbolKindEvent
	case "defstruct", "defexception":
		return protocol.SymbolKindStruct
	default:
		return protocol.SymbolKindVariable
	}
}
func (s *Server) ExecuteCommand(ctx context.Context, params *protocol.ExecuteCommandParams) (interface{}, error) {
	return nil, nil
}
func (s *Server) FoldingRanges(ctx context.Context, params *protocol.FoldingRangeParams) ([]protocol.FoldingRange, error) {
	docURI := string(params.TextDocument.URI)
	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		return nil, nil
	}

	// Use cached tokens if available
	var tokens []parser.Token
	var source []byte
	if cachedTokens, cachedSrc, ok := s.docs.GetTokens(docURI); ok {
		tokens = cachedTokens
		source = cachedSrc
	} else {
		source = []byte(text)
		tokens = parser.Tokenize(source)
	}
	n := len(tokens)

	var ranges []protocol.FoldingRange

	// Track do/fn..end blocks by depth
	type blockStart struct {
		line  int
		depth int
	}
	var stack []blockStart
	depth := 0

	// Track multi-line bracket pairs ({}, [], (), <<>>)
	type bracketFrame struct {
		line int
		open parser.TokenKind
	}
	var brackets []bracketFrame
	popBracket := func(open parser.TokenKind, line int) {
		if n := len(brackets); n > 0 && brackets[n-1].open == open {
			top := brackets[n-1]
			brackets = brackets[:n-1]
			if line > top.line {
				ranges = append(ranges, protocol.FoldingRange{
					StartLine: uint32(top.line - 1), // convert to 0-based
					EndLine:   uint32(line - 1),
				})
			}
		}
	}

	for i := 0; i < n; i++ {
		tok := tokens[i]

		switch tok.Kind {
		case parser.TokHeredoc, parser.TokSigil:
			var kind protocol.FoldingRangeKind
			if i > 0 {
				prev := tokens[i-1]
				// The tokenizer leaves @typedoc as a generic attribute.
				if prev.Kind == parser.TokAttrDoc || (prev.Kind == parser.TokAttr && string(source[prev.Start:prev.End]) == "@typedoc") {
					kind = protocol.CommentFoldingRange
				}
			}
			if tok.Kind == parser.TokSigil && kind == "" {
				continue
			}
			if endLine := tok.EndLine(source); endLine > tok.Line {
				ranges = append(ranges, protocol.FoldingRange{
					StartLine: uint32(tok.Line - 1),
					EndLine:   uint32(endLine - 1),
					Kind:      kind,
				})
			}

		case parser.TokDo, parser.TokFn:
			parser.TrackBlockDepth(tok.Kind, &depth)
			stack = append(stack, blockStart{line: tok.Line, depth: depth})

		case parser.TokEnd:
			prevDepth := depth
			parser.TrackBlockDepth(tok.Kind, &depth)
			if len(stack) > 0 && stack[len(stack)-1].depth == prevDepth {
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if tok.Line > top.line {
					ranges = append(ranges, protocol.FoldingRange{
						StartLine: uint32(top.line - 1), // convert to 0-based
						EndLine:   uint32(tok.Line - 1),
					})
				}
			}

		case parser.TokOpenBrace, parser.TokOpenBracket, parser.TokOpenParen, parser.TokOpenAngle:
			brackets = append(brackets, bracketFrame{line: tok.Line, open: tok.Kind})
		case parser.TokCloseBrace:
			popBracket(parser.TokOpenBrace, tok.Line)
		case parser.TokCloseBracket:
			popBracket(parser.TokOpenBracket, tok.Line)
		case parser.TokCloseParen:
			popBracket(parser.TokOpenParen, tok.Line)
		case parser.TokCloseAngle:
			popBracket(parser.TokOpenAngle, tok.Line)
		}
	}

	return ranges, nil
}

func (s *Server) Formatting(ctx context.Context, params *protocol.DocumentFormattingParams) ([]protocol.TextEdit, error) {
	s.debugf("Formatting: request received for %s", params.TextDocument.URI)
	path := uriToPath(params.TextDocument.URI)
	if path == "" || !isFormattableFile(path) || !s.isProjectFile(path) {
		return nil, nil
	}

	text, ok := s.docs.Get(string(params.TextDocument.URI))
	if !ok {
		return nil, nil
	}

	mixRoot := findMixRoot(filepath.Dir(path))
	if mixRoot == "" {
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	formatted, err := s.formatContent(ctx, mixRoot, path, text)
	if err != nil {
		var formatErr *FormatError
		if errors.As(err, &formatErr) {
			s.publishFormatDiagnostic(params.TextDocument.URI, formatErr)
		}
		return nil, nil
	}

	s.clearFormatDiagnostics(params.TextDocument.URI)

	// If the document changed while we were formatting, the edits would be
	// against stale content and corrupt the buffer.
	currentText, _ := s.docs.Get(string(params.TextDocument.URI))
	if currentText != text {
		return nil, nil
	}

	return computeMinimalEdits(text, formatted), nil
}
func (s *Server) Hover(ctx context.Context, params *protocol.HoverParams) (*protocol.Hover, error) {
	docURI := string(params.TextDocument.URI)

	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		return nil, nil
	}

	lines := strings.Split(text, "\n")
	lineNum := int(params.Position.Line)
	col := s.inCol(lines, lineNum, params.Position.Character)

	if lineNum >= len(lines) {
		return nil, nil
	}

	// Get cached tokens for efficient multi-query operations
	tf := s.docs.GetTokenizedFile(docURI)
	if tf == nil {
		tf = NewTokenizedFile(text)
	}

	exprCtx := tf.ExpressionAtCursor(lineNum, col)
	if exprCtx.Empty() {
		return nil, nil
	}

	// Erlang module atom (e.g. :lists.flatten) — fetch docs via BEAM process
	if strings.HasPrefix(exprCtx.ModuleRef, ":") {
		return s.erlangHover(ctx, uriToPath(params.TextDocument.URI), exprCtx.ModuleRef[1:], exprCtx.FunctionName)
	}

	moduleRef, functionName := exprCtx.ModuleRef, exprCtx.FunctionName

	// Inside a multi-line alias block like "alias MyModule.{ Something }",
	// prepend the parent so "Something" resolves to "MyModule.Something".
	if moduleRef != "" {
		if aliasParent, inBlock := tf.ExtractAliasBlockParent(lineNum); inBlock {
			moduleRef = aliasParent + "." + moduleRef
		}
	}

	if moduleRef == "" {
		if functionName == "" {
			return nil, nil
		}

		// A bound variable has no hover. Check it first, as Definition does, so
		// that a hover on a variable does not wait for the BEAM.
		if tree, src, release, ok := s.docs.GetTree(docURI); ok {
			occs := treesitter.FindVariableOccurrencesWithTree(tree.RootNode(), src, uint(lineNum), uint(col))
			release()
			if len(occs) > 0 {
				return nil, nil
			}
		}

		currentModule := extractEnclosingModuleFromTokens(tf.source, tf.tokens, lineNum)
		if currentModule == "" {
			currentModule = tf.FirstDefmodule()
		}
		fullModule, quoted := s.resolveBareFunctionModule(uriToPath(protocol.DocumentURI(docURI)), tf, lineNum, col, functionName)
		if len(quoted) > 0 {
			return s.hoverFromFile(functionName, quoted[0])
		}

		if fullModule != "" {
			// Current module — hover from the buffer directly. In a typespec the
			// bare name is the type, everywhere else the function.
			if fullModule == currentModule {
				find := func(name string) (int, bool) { return tf.findDefinitionInModule(name, fullModule, false) }
				if tf.InTypespecAt(lineNum, col) {
					find = func(name string) (int, bool) { return tf.findDefinitionInModule(name, fullModule, true) }
				} else if arity, ok := tf.callArityAt(lineNum, col, functionName); ok {
					// The heads of the module the call resolved to.
					find = func(name string) (int, bool) { return tf.FindFunctionDefinitionArity(name, fullModule, arity) }
				}
				if line, found := find(functionName); found {
					return s.hoverFromBuffer(tf, text, line-1)
				}
			}

			// Look up via store
			var results []store.LookupResult
			var err error
			if s.followDelegates {
				results, err = s.store.LookupFollowDelegate(fullModule, functionName)
			} else {
				results, err = s.store.LookupFunction(fullModule, functionName)
			}
			if err == nil && len(results) > 0 {
				hits := byArityAt(tf, lineNum, col, functionName, byKindForContext(tf, lineNum, col, results))
				return s.hoverFromFile(functionName, hits[0])
			}
		}

		// Generated functions have no source definition to hover: a macro emitted
		// them into the compiled module. Look in the enclosing module and in the
		// modules whose DSL macros it pulls in.
		enclosing := s.store.LookupEnclosingModule(uriToPath(protocol.DocumentURI(docURI)), lineNum+1)
		if enclosing == "" {
			enclosing = currentModule
		}
		if hover := s.hoverFromGeneratedModules(enclosing, func() []string {
			return s.enclosingBlockPath(docURI, lineNum, col)
		}, functionName); hover != nil {
			return hover, nil
		}

		// Fallback: bare identifier might be an Erlang built-in type or function
		// (e.g. pos_integer, binary, term, length, is_atom)
		if hover, _ := s.erlangHover(ctx, uriToPath(protocol.DocumentURI(docURI)), "erlang", functionName); hover != nil {
			return hover, nil
		}

		return nil, nil
	}

	fullModule := s.resolveCursorModule(tf, moduleRef, uriToPath(protocol.DocumentURI(docURI)), lineNum, col, true)
	if fullModule == "" {
		return nil, nil
	}

	if functionName != "" {
		results, err := s.store.LookupFunction(fullModule, functionName)
		if err == nil && s.followDelegates && allDelegates(results) {
			// A defdelegate with a @doc of its own shows that doc; without
			// one, the hover is the target's.
			if doc, spec, signature, ok := s.hoverParts(functionName, results[0]); ok && doc != "" {
				return hoverOf(doc, spec, signature), nil
			}
			if f := results[0]; f.DelegateTo != "" {
				target := functionName
				if f.DelegateAs != "" {
					target = f.DelegateAs
				}
				if followed, followErr := s.store.LookupFollowDelegate(f.DelegateTo, target); followErr == nil && len(followed) > 0 {
					results = followed
				}
			}
		}
		if err == nil && !tf.InTypespecAt(lineNum, col) {
			results = filterPublic(results)
			arity := tf.bareArity(lineNum, col, functionName)
			if !hasCallable(results, arity, nil) {
				if _, injected := s.lookupPublicQuotedThroughUseOf(fullModule, functionName, arity); len(injected) > 0 {
					results = injected
				}
			}
		}
		if err == nil && len(results) > 0 {
			hit := byArityAt(tf, lineNum, col, functionName, byKindForContext(tf, lineNum, col, results))[0]
			doc, spec, signature, ok := s.hoverParts(functionName, hit)
			if !ok {
				return nil, nil
			}
			if doc == "" {
				// A def that implements a callback, such as one that a
				// `use` injects with `@impl true`, has the callback's doc.
				doc = s.callbackDoc(fullModule, functionName, hit)
			}
			return hoverOf(doc, spec, signature), nil
		}
		// Nothing in the index: the function may exist only in the compiled module.
		if hover := s.hoverFromGenerated(fullModule, "", functionName); hover != nil {
			return hover, nil
		}
	}

	results, err := s.store.LookupModule(fullModule)
	if err != nil || len(results) == 0 {
		return nil, nil
	}
	return s.hoverFromFile("", results[0])
}
func (s *Server) Implementation(ctx context.Context, params *protocol.ImplementationParams) ([]protocol.Location, error) {
	docURI := string(params.TextDocument.URI)
	if s.debug {
		t0 := time.Now()
		s.debugf("Implementation request: uri=%s line=%d col=%d", docURI, params.Position.Line, params.Position.Character)
		defer func() { s.debugf("Implementation: total %s", time.Since(t0).Round(time.Microsecond)) }()
	}

	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		return nil, nil
	}

	lines := strings.Split(text, "\n")
	lineNum := int(params.Position.Line)
	col := s.inCol(lines, lineNum, params.Position.Character)

	if lineNum >= len(lines) {
		return nil, nil
	}

	tf := s.docs.GetTokenizedFile(docURI)
	if tf == nil {
		tf = NewTokenizedFile(text)
	}
	exprCtx := tf.ExpressionAtCursor(lineNum, col)
	functionName := exprCtx.FunctionName
	if functionName == "" {
		// On a protocol's name: its defimpl blocks and derives.
		if exprCtx.ModuleRef == "" {
			return nil, nil
		}
		impls, ok := s.ProtocolImplementations(s.resolveCursorModule(tf, exprCtx.ModuleRef, uriToPath(params.TextDocument.URI), lineNum, col, true))
		if !ok {
			return nil, nil
		}
		return s.protocolImplLocations(impls, nil), nil
	}

	// Find the module enclosing the cursor via the store — this correctly handles
	// files with defmodule lines inside heredocs/doc examples.
	path := uriToPath(params.TextDocument.URI)
	currentModule := s.store.LookupEnclosingModule(path, lineNum+1)
	if currentModule == "" {
		s.debugf("Implementation: no enclosing module for %s:%d", path, lineNum+1)
		return nil, nil
	}

	s.debugf("Implementation: module=%s function=%s", currentModule, functionName)

	// Only proceed if this function is a declared callback in the current
	// module, or a function of the protocol the cursor is in.
	callbacks, err := s.store.LookupCallbackDef(currentModule, functionName)
	if err != nil || len(callbacks) == 0 {
		defs, declared := s.ProtocolFunctionImpls(currentModule, functionName)
		if !declared {
			return nil, nil
		}
		impls, _ := s.ProtocolImplementations(currentModule)
		var derives []ProtocolImpl
		for _, impl := range impls {
			if impl.Kind == "derive" {
				derives = append(derives, impl)
			}
		}
		return s.protocolImplLocations(derives, defs), nil
	}
	callbackArity := callbacks[0].Arity

	// Always include the current module as a candidate — handles the common pattern
	// where @callback and def live in the same module. LookupFunctionInModules will
	// simply return nothing for it if no matching def exists.
	modules := []string{currentModule}
	implementors, err := s.store.LookupBehaviourImplementors(currentModule)
	if err == nil {
		for _, impl := range implementors {
			if impl.Module != currentModule {
				modules = append(modules, impl.Module)
			}
		}
	}

	s.debugf("Implementation: %d implementor modules, arity=%d", len(modules), callbackArity)

	results, err := s.store.LookupFunctionInModules(modules, functionName, callbackArity)
	if err != nil {
		return nil, nil
	}
	return storeResultsToLocations(results), nil
}

// protocolImplLocations renders protocol implementations as locations: the
// given definitions, then each defimpl or @derive line.
func (s *Server) protocolImplLocations(impls []ProtocolImpl, defs []store.LookupResult) []protocol.Location {
	locations := storeResultsToLocations(defs)
	for _, impl := range impls {
		if impl.Unsure {
			// A location cannot say that it is a guess, so the editor leaves
			// out a derive that Dexter cannot confirm; MCP lists it marked.
			continue
		}
		locations = append(locations, protocol.Location{
			URI:   protocol.DocumentURI(uri.File(impl.FilePath)),
			Range: lineRange(impl.Line - 1),
		})
	}
	return locations
}

func (s *Server) OnTypeFormatting(ctx context.Context, params *protocol.DocumentOnTypeFormattingParams) ([]protocol.TextEdit, error) {
	return nil, nil
}
func (s *Server) PrepareRename(ctx context.Context, params *protocol.PrepareRenameParams) (*protocol.Range, error) {
	docURI := string(params.TextDocument.URI)
	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		return nil, nil
	}

	lines := strings.Split(text, "\n")
	lineNum := int(params.Position.Line)
	col := s.inCol(lines, lineNum, params.Position.Character)
	if lineNum >= len(lines) {
		return nil, nil
	}

	tf := s.docs.GetTokenizedFile(docURI)
	if tf == nil {
		tf = NewTokenizedFile(text)
	}
	exprCtx := tf.ExpressionAtCursor(lineNum, col)
	moduleRef, functionName := exprCtx.ModuleRef, exprCtx.FunctionName
	exprStart := exprCtx.ExprStart

	// For bare identifiers (no module qualifier), check tree-sitter variables
	// first — a local variable shadows a same-named function in Elixir.
	if moduleRef == "" {
		if tree, src, release, ok := s.docs.GetTree(docURI); ok {
			defer release()
			if occs := treesitter.FindVariableOccurrencesWithTree(tree.RootNode(), src, uint(lineNum), uint(col)); len(occs) > 0 {
				for _, occ := range occs {
					if occ.Line == uint(lineNum) && uint(col) >= occ.StartCol && uint(col) < occ.EndCol {
						return &protocol.Range{
							Start: s.outPos(lines, int(occ.Line), int(occ.StartCol)),
							End:   s.outPos(lines, int(occ.Line), int(occ.EndCol)),
						}, nil
					}
				}
				return &protocol.Range{
					Start: s.outPos(lines, int(occs[0].Line), int(occs[0].StartCol)),
					End:   s.outPos(lines, int(occs[0].Line), int(occs[0].EndCol)),
				}, nil
			}
		}
	}

	// Try module/function rename via the index
	if !exprCtx.Empty() {
		// Detect `as:` aliases — these are file-local renames, not module renames.
		// An `as:` alias has a short name that differs from the last segment of
		// the resolved module (e.g. TransactionReceiptSchema → MyApp.Billing.TransactionReceipt).
		// This check runs before merging use-injected aliases because those
		// declarations live in another file's __using__ macro and must not be
		// treated as file-local renames.
		if moduleRef != "" && functionName == "" {
			if resolved, ok := tf.aliasesAt(lineNum, col)[moduleRef]; ok && moduleLastSegment(resolved) != moduleRef {
				// File-local alias rename: find all occurrences in this file
				return &protocol.Range{
					Start: s.outPos(lines, lineNum, exprStart),
					End:   s.outPos(lines, lineNum, exprStart+len(moduleRef)),
				}, nil
			}
		}

		var tokenName string
		var fullModule string
		found := false

		if functionName != "" {
			tokenName = functionName
			if moduleRef != "" {
				fullModule = s.resolveCursorModule(tf, moduleRef, uriToPath(protocol.DocumentURI(docURI)), lineNum, col, false)
			} else {
				var quoted []store.LookupResult
				fullModule, quoted = s.resolveBareFunctionModule(uriToPath(protocol.DocumentURI(docURI)), tf, lineNum, col, functionName)
				if len(quoted) > 0 {
					return nil, nil
				}
			}
			found = fullModule != ""
		} else if moduleRef != "" {
			tokenName = moduleLastSegment(moduleRef)
			fullModule = s.resolveCursorModule(tf, moduleRef, uriToPath(protocol.DocumentURI(docURI)), lineNum, col, false)
			if defResults, err := s.store.LookupModule(fullModule); err == nil && len(defResults) > 0 {
				found = true
			}
		}

		if found {
			// Reject stdlib and dependency symbols
			var defPaths []string
			if functionName != "" {
				direct, err := s.store.LookupFunction(fullModule, functionName)
				if _, qRows := s.lookupQuotedThroughUseOf(fullModule, functionName, -1); hasUnoverriddenQuotedCallable(direct, qRows) {
					return nil, nil
				}
				if err == nil {
					for _, r := range direct {
						if parser.IsFunctionKind(r.Kind) {
							defPaths = append(defPaths, r.FilePath)
						}
					}
				}
			} else {
				if results, err := s.store.LookupModule(fullModule); err == nil {
					for _, r := range results {
						defPaths = append(defPaths, r.FilePath)
					}
				}
			}
			hasFirstPartyDef := false
			for _, p := range defPaths {
				if s.isStdlibPath(p) || s.isDepsFile(p) {
					continue
				}
				hasFirstPartyDef = true
				break
			}
			if len(defPaths) > 0 && !hasFirstPartyDef {
				return nil, nil
			}

			exprInLine := lines[lineNum][exprStart:]
			tokenOffset := findTokenColumn(exprInLine, tokenName)
			if tokenOffset >= 0 {
				tokenStart := exprStart + tokenOffset
				return &protocol.Range{
					Start: s.outPos(lines, lineNum, tokenStart),
					End:   s.outPos(lines, lineNum, tokenStart+len(tokenName)),
				}, nil
			}
		}
	}

	return nil, nil
}
func (s *Server) RangeFormatting(ctx context.Context, params *protocol.DocumentRangeFormattingParams) ([]protocol.TextEdit, error) {
	return nil, nil
}
func (s *Server) References(ctx context.Context, params *protocol.ReferenceParams) ([]protocol.Location, error) {
	docURI := string(params.TextDocument.URI)
	if s.debug {
		t := time.Now()
		s.debugf("References request: uri=%s line=%d col=%d", docURI, params.Position.Line, params.Position.Character)
		defer func() { s.debugf("References: total %s", time.Since(t).Round(time.Microsecond)) }()
	}

	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		s.debugf("References: document not found in store")
		return nil, nil
	}

	lines := strings.Split(text, "\n")
	lineNum := int(params.Position.Line)
	col := s.inCol(lines, lineNum, params.Position.Character)

	if lineNum >= len(lines) {
		s.debugf("References: line %d out of range (total %d)", lineNum, len(lines))
		return nil, nil
	}

	// Get cached tokens for efficient multi-query operations
	tf := s.docs.GetTokenizedFile(docURI)
	if tf == nil {
		tf = NewTokenizedFile(text)
	}

	cursorCtx := tf.ExpressionAtCursor(lineNum, col)
	if cursorCtx.Empty() {
		s.debugf("References: no expression at cursor")
		return nil, nil
	}

	// Special case: cursor on defmacro __using__ — find all `use ModuleName` sites.
	if cursorCtx.Expr() == "__using__" {
		moduleName := tf.FirstDefmodule()
		if moduleName != "" {
			s.debugf("References: __using__ in module %s — looking up use sites", moduleName)
			allRefs, err := s.ReferenceNames(moduleName, "__using__", NameReferenceOptions{Context: ctx, ExcludeStdlib: true})
			if err != nil {
				return nil, nil
			}
			locations := nameLocationsToProtocol(allRefs)
			s.debugf("References: returning %d use sites", len(locations))
			return locations, nil
		}
		return nil, nil
	}

	moduleRef, functionName := cursorCtx.ModuleRef, cursorCtx.FunctionName
	if moduleRef != "" {
		if aliasParent, inBlock := tf.ExtractAliasBlockParent(lineNum); inBlock {
			moduleRef = aliasParent + "." + moduleRef
		}
	}

	s.debugf("References: module=%q function=%q", moduleRef, functionName)

	var fullModule string
	var quoted []store.LookupResult
	var generatedInjectors []string
	var generatedProvider string
	// Same-file occurrences of a name written in a typespec — see the note
	// below. They carry the bare type uses (`@type t :: schema | embedded`)
	// that the call-shaped scan cannot see.
	var typespecOccurrences []protocol.Location

	if moduleRef == "" {
		if functionName == "" {
			s.debugf("References: no module or function")
			return nil, nil
		}

		// Variable references via tree-sitter (scoped to the current file).
		// When a variable is defined in the enclosing scope, it shadows any
		// function with the same name, so variable references take priority.
		// Bare identifiers that aren't defined as variables fall through to
		// function reference lookup.
		//
		// A name in a typespec is the exception: `@type schema` and a later
		// `@type t :: schema | embedded` look like a variable and its use, and
		// answering with those two lines alone would hide the real references
		// to the type. There the occurrences are merged with the type's
		// references instead of replacing them — they are the only way to find
		// a bare type use in the same file, and they are the whole answer for
		// a type parameter (the `t` in `@type wrapper(t) :: t`), which has no
		// definition to look up.
		if tree, src, release, ok := s.docs.GetTree(docURI); ok {
			defer release()
			if occs := treesitter.FindVariableOccurrencesWithTree(tree.RootNode(), src, uint(lineNum), uint(col)); len(occs) > 0 {
				var locations []protocol.Location
				for _, occ := range occs {
					locations = append(locations, protocol.Location{
						URI: params.TextDocument.URI,
						Range: protocol.Range{
							Start: s.outPos(lines, int(occ.Line), int(occ.StartCol)),
							End:   s.outPos(lines, int(occ.Line), int(occ.EndCol)),
						},
					})
				}
				if !tf.InTypespecAt(lineNum, col) {
					s.debugf("References: returning %d variable occurrences", len(locations))
					return locations, nil
				}
				typespecOccurrences = locations
			}
		}

		// Bare function — resolve to its defining module
		fullModule, quoted = s.resolveBareFunctionModule(uriToPath(protocol.DocumentURI(docURI)), tf, lineNum, col, functionName)
		s.debugf("References: resolved bare %q -> %q", functionName, fullModule)
		if fullModule == "" {
			currentModule := s.store.LookupEnclosingModule(uriToPath(protocol.DocumentURI(docURI)), lineNum+1)
			if provider, _, found := s.generatedSymbolInScope(currentModule, func() []string {
				return s.enclosingBlockPath(docURI, lineNum, col)
			}, functionName); found {
				fullModule = provider.module
				generatedProvider = provider.module
				for _, useCall := range s.moduleLevelUses(tf) {
					if currentModule == "" || useCall.owner == "" || useCall.owner == currentModule {
						generatedInjectors = append(generatedInjectors, useCall.Module)
					}
				}
				s.debugf("References: generated bare %q provider=%s injectors=%v", functionName, fullModule, generatedInjectors)
			}
		}
		if fullModule == "" {
			s.debugf("References: could not resolve bare function %q", functionName)
			if typespecOccurrences != nil {
				s.debugf("References: returning %d typespec occurrences", len(typespecOccurrences))
				return typespecOccurrences, nil
			}
			return nil, nil
		}
	} else {
		docPath := uriToPath(params.TextDocument.URI)
		// When cursor is on a defmodule line, use the store's fully-qualified
		// name directly — the user is asking about the module being defined,
		// not a reference that might be shadowed by an alias with the same name.
		if _, isDefmod := IsDefmoduleLine(text, lineNum); isDefmod {
			if enclosing := s.store.LookupEnclosingModule(docPath, lineNum+1); enclosing != "" {
				fullModule = enclosing
			} else {
				fullModule = s.resolveCursorModule(tf, moduleRef, docPath, lineNum, col, false)
			}
		} else {
			fullModule = s.resolveCursorModule(tf, moduleRef, docPath, lineNum, col, true)
			if fullModule != "" && functionName != "" && !tf.InTypespecAt(lineNum, col) {
				curArity := tf.bareArity(lineNum, col, functionName)
				direct, _ := s.store.LookupFunction(fullModule, functionName)
				if !hasCallable(filterPublic(direct), curArity, nil) {
					if injMod, qRows := s.lookupPublicQuotedThroughUseOf(fullModule, functionName, curArity); len(qRows) > 0 {
						fullModule, quoted = injMod, qRows
					} else if _, privRows := s.lookupQuotedThroughUseOf(fullModule, functionName, curArity); len(privRows) > 0 {
						return nil, nil
					}
				}
			}
		}
		if fullModule == "" {
			return nil, nil
		}
		s.debugf("References: resolved module %q -> %q", moduleRef, fullModule)
	}

	s.debugf("References: looking up refs for %s.%s", fullModule, functionName)

	kind := NameKindCallable
	if functionName == "" {
		kind = NameKindAny
	} else if tf.InTypespecAt(lineNum, col) {
		kind = NameKindType
	}
	// The function at the cursor is one arity of the name (or the range of
	// a head with default arguments; aritySet adds the rest).
	arity, _, hasArity := tf.arityRangeAt(lineNum, col, functionName)
	if kind != NameKindCallable {
		hasArity = false
	}
	semantic, err := s.ReferenceNames(fullModule, functionName, NameReferenceOptions{
		Context:            ctx,
		Kind:               kind,
		FollowDelegates:    s.followDelegates,
		IncludeDeclaration: params.Context.IncludeDeclaration,
		ExcludeStdlib:      true,
		InjectorModules:    generatedInjectors,
		quoted:             quoted,
		GeneratedProvider:  generatedProvider,
		Arity:              arity,
		HasArity:           hasArity,
	})
	if err != nil {
		s.debugf("References: semantic lookup error: %v", err)
		return nil, nil
	}

	type refKey struct {
		filePath string
		line     int
	}
	seen := make(map[refKey]struct{}, len(semantic))
	var locations []protocol.Location

	// Bare uses of a type in the file being edited, which no indexed ref and
	// no call-shaped scan can report.
	if typespecOccurrences != nil {
		docPath := uriToPath(protocol.DocumentURI(docURI))
		for _, l := range typespecOccurrences {
			line := int(l.Range.Start.Line)
			if line == lineNum && !params.Context.IncludeDeclaration {
				continue
			}
			seen[refKey{docPath, line + 1}] = struct{}{}
			locations = append(locations, l)
		}
	}
	for _, r := range semantic {
		k := refKey{r.FilePath, r.Line}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		locations = append(locations, protocol.Location{
			URI:   uri.File(r.FilePath),
			Range: lineRange(r.Line - 1),
		})
	}

	s.debugf("References: returning %d locations", len(locations))
	return locations, nil
}

// Rename implements the protocol.Server interface. It exists only to satisfy
// the generated dispatcher; Serve intercepts textDocument/rename before that
// dispatcher runs so the reply can carry resource operations, which
// protocol.WorkspaceEdit cannot express.
func (s *Server) Rename(ctx context.Context, params *protocol.RenameParams) (*protocol.WorkspaceEdit, error) {
	edit, err := s.RenameEdit(ctx, params)
	return edit.toProtocol(), err
}

// RenameEdit computes the workspace edit for a textDocument/rename request.
func (s *Server) RenameEdit(ctx context.Context, params *protocol.RenameParams) (*WorkspaceEdit, error) {
	edit, err := s.renameEdit(ctx, params)
	if err != nil || edit == nil {
		return edit, err
	}
	s.useEditorURIs(edit)
	return edit, nil
}

func (s *Server) renameEdit(ctx context.Context, params *protocol.RenameParams) (*WorkspaceEdit, error) {
	docURI := string(params.TextDocument.URI)
	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		return nil, nil
	}

	lines := strings.Split(text, "\n")
	lineNum := int(params.Position.Line)
	col := s.inCol(lines, lineNum, params.Position.Character)
	if lineNum >= len(lines) {
		return nil, nil
	}

	tf := s.docs.GetTokenizedFile(docURI)
	if tf == nil {
		tf = NewTokenizedFile(text)
	}
	renameCtx := tf.ExpressionAtCursor(lineNum, col)
	moduleRef, functionName := renameCtx.ModuleRef, renameCtx.FunctionName

	// For bare identifiers, check tree-sitter variables first — a local
	// variable shadows a same-named function in Elixir.
	if moduleRef == "" {
		if tree, src, release, ok := s.docs.GetTree(docURI); ok {
			defer release()
			if occs := treesitter.FindVariableOccurrencesWithTree(tree.RootNode(), src, uint(lineNum), uint(col)); len(occs) > 0 {
				if !isValidVariableName(params.NewName) {
					return nil, fmt.Errorf("invalid variable name %q: it must start with a lowercase letter or _, and have only letters, digits, and _", params.NewName)
				}
				if treesitter.NameExistsInScopeOf(tree.RootNode(), src, uint(lineNum), uint(col), params.NewName) {
					return nil, fmt.Errorf("variable %q already exists in this scope", params.NewName)
				}
				changes := make(map[protocol.DocumentURI][]protocol.TextEdit)
				for _, occ := range occs {
					changes[protocol.DocumentURI(docURI)] = append(changes[protocol.DocumentURI(docURI)], protocol.TextEdit{
						Range: protocol.Range{
							Start: s.outPos(lines, int(occ.Line), int(occ.StartCol)),
							End:   s.outPos(lines, int(occ.Line), int(occ.EndCol)),
						},
						NewText: params.NewName,
					})
				}
				return &WorkspaceEdit{Changes: changes}, nil
			}
		}
	}

	// Try module/function rename via the index
	if !renameCtx.Empty() {
		// Detect `as:` aliases — file-local rename of the alias name, not
		// the underlying module. This check runs before merging use-injected
		// aliases because those declarations live in another file's __using__
		// macro and must not be treated as file-local renames.
		if moduleRef != "" && functionName == "" {
			if resolved, ok := tf.aliasesAt(lineNum, col)[moduleRef]; ok && moduleLastSegment(resolved) != moduleRef {
				if !isValidModuleName(params.NewName) {
					return nil, fmt.Errorf("invalid alias name %q: must start with an uppercase letter", params.NewName)
				}
				// Replace the alias's module tokens in this file, in code and
				// in #{} interpolations; not in strings, comments, or atoms
				// (`:Baz`). A token after a '.' is part of a qualified module
				// name, not the alias.
				changes := make(map[protocol.DocumentURI][]protocol.TextEdit)
				fileURI := protocol.DocumentURI(docURI)
				for _, toks := range [][]parser.Token{tf.tokens, tf.interp} {
					for i, tok := range toks {
						if tok.Kind != parser.TokModule || string(tf.source[tok.Start:tok.End]) != moduleRef {
							continue
						}
						if i > 0 && toks[i-1].Kind == parser.TokDot && toks[i-1].End == tok.Start {
							continue
						}
						line := tok.Line - 1
						col := tok.Start - tf.lineStarts[line]
						changes[fileURI] = append(changes[fileURI], protocol.TextEdit{
							Range: protocol.Range{
								Start: s.outPos(lines, line, col),
								End:   s.outPos(lines, line, col+len(moduleRef)),
							},
							NewText: params.NewName,
						})
					}
				}
				return &WorkspaceEdit{Changes: changes}, nil
			}
		}

		if functionName != "" {
			var fullModule string
			if moduleRef != "" {
				fullModule = s.resolveCursorModule(tf, moduleRef, uriToPath(protocol.DocumentURI(docURI)), lineNum, col, false)
			} else {
				var quoted []store.LookupResult
				fullModule, quoted = s.resolveBareFunctionModule(uriToPath(protocol.DocumentURI(docURI)), tf, lineNum, col, functionName)
				if len(quoted) > 0 {
					return nil, fmt.Errorf("cannot safely rename %s inside a use quote", functionName)
				}
			}
			if fullModule != "" {
				direct, _ := s.store.LookupFunction(fullModule, functionName)
				if _, qRows := s.lookupQuotedThroughUseOf(fullModule, functionName, -1); hasUnoverriddenQuotedCallable(direct, qRows) {
					return nil, fmt.Errorf("cannot safely rename %s inside a use quote", functionName)
				}
				if !isValidFunctionName(params.NewName) {
					return nil, fmt.Errorf("invalid function name %q: must match [a-z_][a-z0-9_?!]*", params.NewName)
				}
				// planFunctionRename checks that the new name is free, at the
				// renamed arities.
				return s.renameFunctionEdits(ctx, fullModule, functionName, params.NewName, requesterEditor, nil)
			}
		} else if moduleRef != "" {
			fullModule := s.resolveCursorModule(tf, moduleRef, uriToPath(protocol.DocumentURI(docURI)), lineNum, col, false)
			if defResults, err := s.store.LookupModule(fullModule); err == nil && len(defResults) > 0 {
				// PrepareRename highlights just the last segment, so the user's
				// input replaces that segment. Prepend the parent namespace.
				newModule := params.NewName
				if dot := strings.LastIndex(fullModule, "."); dot >= 0 {
					newModule = fullModule[:dot+1] + params.NewName
				}
				if !isValidModuleName(newModule) {
					return nil, fmt.Errorf("invalid module name %q: must be CamelCase segments separated by dots", params.NewName)
				}
				return s.renameModuleEdits(ctx, fullModule, newModule, requesterEditor, nil)
			}
		}
	}

	return nil, nil
}

// renameFunctionEdits builds a WorkspaceEdit renaming all occurrences of
// module.functionName to newName across the codebase.
func (s *Server) renameFunctionEdits(ctx context.Context, module, functionName, newName string, requester renameRequester, report *RenameSummary) (*WorkspaceEdit, error) {
	// See IndexCoordinator.renameSerial.
	end, err := s.beginRename(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	s.index.renameReport, s.index.renameCtx = report, ctx
	defer func() { s.index.renameReport, s.index.renameCtx = nil, nil }()
	return s.retryWithFreshIndex(ctx, func() (*WorkspaceEdit, error) {
		return s.planFunctionRename(module, functionName, newName, requester)
	})
}

// planFunctionRename is one attempt of renameFunctionEdits; see
// retryWithFreshIndex.
func (s *Server) planFunctionRename(module, functionName, newName string, requester renameRequester) (*WorkspaceEdit, error) {
	// The sites come from the collector that references use too
	// (siteCollector), so a rename changes every line that references list.
	sites := newSiteCollector(s)
	addSiteOpts := sites.add
	source := sites.source
	// The family is the function and, when it is a callback of a project
	// behaviour or implements one, the callback and every implementation;
	// see renameFamily. Every member's definitions and calls are collected.
	family, err := s.renameFamily(module, functionName)
	if err != nil {
		return nil, err
	}
	arities := family.renameArities()
	if family.behaviour != "" {
		// The behaviour must not get two callbacks of one name and arity:
		// it would lose the renamed callback without a warning.
		if cbs, err := s.store.LookupCallbackDef(family.behaviour, newName); err == nil {
			for _, cb := range cbs {
				if family.arities[cb.Arity] {
					return nil, s.renameRefusal(fmt.Sprintf("Dexter: cannot rename %s.%s: callback %s.%s/%d already exists. Choose another name.",
						family.behaviour, family.name, family.behaviour, newName, cb.Arity))
				}
			}
		}
	}
	for _, m := range family.modules {
		// In a callback family only the renamed arities can collide:
		// `def go(x)` next to the renamed go/2 is another function.
		if existing, err := s.store.LookupFunction(m, newName); err == nil {
			for _, d := range existing {
				if arities == nil || arities.forModule(m)[d.Arity] {
					return nil, fmt.Errorf("function %s.%s/%d already exists", m, newName, d.Arity)
				}
			}
		}
		if err := sites.collect(m, functionName, nil); err != nil {
			return nil, err
		}
	}
	family.addBehaviourSites(s, source, addSiteOpts)

	plan := s.planTextEdits(sites.sites, family.modules, arities, functionName, newName, requester)
	if plan.err != nil {
		return nil, plan.err
	}
	family.notifyDynamicCalls(s, source)
	family.notifyApplyCalls(s, source)

	// Update defdelegate lines that forward to this function: add or update
	// the `as:` option so the facade keeps working after the rename. The
	// facade changes join the plan before anything is written, so that a
	// facade that cannot be changed stops the whole rename instead of leaving
	// the facade pointing at a function that no longer exists.
	if s.followDelegates {
		var delegates []store.DelegateEntry
		for _, m := range family.modules {
			found, err := s.store.LookupDelegatesTo(m, functionName)
			if err != nil {
				return nil, fmt.Errorf("cannot rename %s.%s: the index query for the defdelegate functions that forward to it failed (%v). Rename again", m, functionName, err)
			}
			delegates = append(delegates, found...)
			// The facades in a __using__ quote, which the index does not
			// list: they keep their name, and their as: follows the rename.
			delegates = append(delegates, s.injectedDelegatesTo(m, functionName)...)
		}
		var facadeStale indexStaleness
		// A head with default arguments has an entry for each arity: change
		// its line once.
		type delegateLine struct {
			path string
			line int
		}
		changedDelegates := make(map[delegateLine]bool, len(delegates))
		for _, del := range delegates {
			if changedDelegates[delegateLine{del.FilePath, del.Line}] {
				continue
			}
			changedDelegates[delegateLine{del.FilePath, del.Line}] = true
			if s.isStdlibPath(del.FilePath) {
				continue
			}
			if s.isDepsFile(del.FilePath) {
				continue
			}
			var fileLines []string
			open := false
			if planned, ok := plan.diskWrites[del.FilePath]; ok {
				// The facade also holds call sites, whose edits are already
				// planned. Change the planned text, as a second write after
				// the first one would have.
				fileLines = strings.Split(planned, "\n")
			} else {
				read, ok := s.readFileForRename(del.FilePath, requester)
				if !ok {
					facadeStale.missing = append(facadeStale.missing, del.FilePath)
					continue
				}
				facadeStale.read(del.FilePath, read)
				if _, ok := plan.diskStamps[del.FilePath]; !ok {
					plan.diskStamps[del.FilePath] = read.stamp
				}
				if read.action == actionRefuse {
					plan.unsaved.add(del.FilePath)
					continue
				}
				plan.deny(del.FilePath, read.writeErr)
				if read.held {
					plan.held.add(del.FilePath)
				}
				fileLines = strings.Split(read.text, "\n")
				open = read.action == actionEdit
			}
			startLine := del.Line - 1
			if startLine >= len(fileLines) || !strings.Contains(fileLines[startLine], "defdelegate") ||
				findTokenColumn(fileLines[startLine], del.Function) < 0 {
				// The line the index has is not this facade's defdelegate
				// any more: the file changed since it was indexed.
				facadeStale.moved = append(facadeStale.moved, del.FilePath)
				continue
			}

			updatedSpan, spanStart, spanEnd := updateDelegateAs(fileLines, startLine, del.Function, newName)
			// Check if anything actually changed
			changed := len(updatedSpan) != spanEnd-spanStart
			if !changed {
				for i, line := range updatedSpan {
					if line != fileLines[spanStart+i] {
						changed = true
						break
					}
				}
			}
			if !changed {
				continue
			}

			if open {
				fileURI := pathToURI(del.FilePath)
				plan.openChanges[fileURI] = append(plan.openChanges[fileURI], protocol.TextEdit{
					Range: protocol.Range{
						Start: protocol.Position{Line: uint32(spanStart), Character: 0},
						End:   s.outPos(fileLines, spanEnd-1, len(fileLines[spanEnd-1])),
					},
					NewText: strings.Join(updatedSpan, "\n"),
				})
				continue
			}
			// Closed file: splice the updated span into the file's lines. The
			// file is written, and then indexed again, with the others.
			newFileLines := make([]string, 0, len(fileLines)-spanEnd+spanStart+len(updatedSpan))
			newFileLines = append(newFileLines, fileLines[:spanStart]...)
			newFileLines = append(newFileLines, updatedSpan...)
			newFileLines = append(newFileLines, fileLines[spanEnd:]...)
			if _, ok := plan.diskOrig[del.FilePath]; !ok {
				plan.diskOrig[del.FilePath] = strings.Join(fileLines, "\n")
			}
			plan.diskWrites[del.FilePath] = strings.Join(newFileLines, "\n")
		}
		if err := s.checkIndexCurrent(&facadeStale); err != nil {
			return nil, err
		}
	}

	return s.commitTextEdits(plan)
}

// renameModuleEdits builds a WorkspaceEdit renaming oldModule to newModule,
// including all submodules and their references.
//
// Files not currently open in the editor are written directly to disk in
// parallel goroutines. Only open buffers are included in the returned
// WorkspaceEdit, keeping the response small and avoiding editor freezes.
// Files following the naming convention are also renamed/moved: closed ones
// by the server, open ones by the client through rename operations.
func (s *Server) renameModuleEdits(ctx context.Context, oldModule, newModule string, requester renameRequester, report *RenameSummary) (*WorkspaceEdit, error) {
	// See IndexCoordinator.renameSerial.
	end, err := s.beginRename(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	s.index.renameReport, s.index.renameCtx = report, ctx
	defer func() { s.index.renameReport, s.index.renameCtx = nil, nil }()
	return s.retryWithFreshIndex(ctx, func() (*WorkspaceEdit, error) {
		return s.planModuleRename(oldModule, newModule, requester)
	})
}

// planModuleRename is one attempt of renameModuleEdits; see
// retryWithFreshIndex.
func (s *Server) planModuleRename(oldModule, newModule string, requester renameRequester) (*WorkspaceEdit, error) {
	mr := s.buildModuleRename(oldModule, newModule)
	mr.requester = requester

	// Check for collisions: verify that none of the target module names
	// (including submodules) already exist, and that no destination file
	// paths are occupied.
	if err := mr.checkCollisions(); err != nil {
		return nil, err
	}

	if err := mr.collectSites(); err != nil {
		return nil, err
	}

	fileCache, stale := mr.readFiles()
	mr.files = fileCache
	if err := mr.checkNestedDefs(); err != nil {
		return nil, err
	}
	if err := mr.collectNestedSites(); err != nil {
		return nil, err
	}
	if err := s.checkIndexCurrent(stale); err != nil {
		return nil, err
	}
	if err := s.unsavedErr(&mr.unsaved); err != nil {
		return nil, err
	}
	mr.expandMultiLineGroups(fileCache)

	diskMoves, clientRenames, err := mr.planMoves(fileCache)
	if err != nil {
		return nil, err
	}

	// Every closed file is written in place or moved. Check them all before
	// the first change.
	diskPaths := make([]string, 0, len(fileCache))
	var denied map[string]error
	for fp, fi := range fileCache {
		if !fi.open {
			diskPaths = append(diskPaths, fp)
			if fi.writeErr != nil {
				if denied == nil {
					denied = make(map[string]error)
				}
				denied[fp] = fi.writeErr
			}
		}
	}
	// A move also needs the source directory, to remove the old file, and
	// the destination directory, to make the new one.
	for oldPath, newPath := range diskMoves {
		for _, dir := range []string{filepath.Dir(oldPath), nearestExistingDir(filepath.Dir(newPath))} {
			if err := checkWritable(dir); err != nil {
				if denied == nil {
					denied = make(map[string]error)
				}
				denied[oldPath] = err
			}
		}
	}
	if err := mr.server.checkRenameWrites(diskPaths, denied); err != nil {
		return nil, err
	}

	// An edit that Dexter cannot make stops the rename before any change.
	for fp, sites := range mr.sitesByFile {
		if fi, ok := fileCache[fp]; ok {
			mr.applyEditsToLines(fp, fi.lines, sites)
		}
	}
	if mr.refuse != nil {
		return nil, mr.refuse
	}

	var txn diskTxn
	for _, oldPath := range sortedKeys(diskMoves) {
		lines := fileCache[oldPath].lines
		updated := mr.applyEditsToLines(oldPath, lines, mr.sitesByFile[oldPath])
		txn.move(oldPath, diskMoves[oldPath], mr.moveRoots[oldPath], strings.Join(lines, "\n"), fileCache[oldPath].stamp, strings.Join(updated, "\n"))
	}
	for _, fp := range sortedKeys(mr.sitesByFile) {
		fi, ok := fileCache[fp]
		if _, moves := diskMoves[fp]; !ok || fi.open || moves {
			continue
		}
		txn.write(fp, strings.Join(fi.lines, "\n"), fi.stamp, strings.Join(mr.applyEditsToLines(fp, fi.lines, mr.sitesByFile[fp]), "\n"))
	}
	res, err := s.commitDisk(&txn, mr.requester)
	if err != nil {
		return nil, err
	}
	movedFiles := make(map[string]string, len(diskMoves))
	for _, from := range res.changed {
		if to, ok := diskMoves[from]; ok {
			movedFiles[from] = to
		}
	}
	openChanges := mr.applyEdits(fileCache, movedFiles)
	indexed := mr.reindex(fileCache, movedFiles, clientRenames)
	var held heldFiles
	for fp, fi := range fileCache {
		if fi.held {
			held.add(fp)
		}
	}
	s.notifyHeldFiles(&held)

	if len(clientRenames) == 0 {
		return &WorkspaceEdit{Changes: openChanges, indexed: indexed}, nil
	}
	s.index.recordClientMoves(clientRenames)
	edit := renamesToDocumentChanges(openChanges, clientRenames)
	edit.indexed = indexed
	return edit, nil
}

// renamesToDocumentChanges folds the open buffers' text edits and the file
// moves the client must perform into a single ordered documentChanges list.
//
// Each renamed file's text edits come immediately before its rename
// operation: the client edits the buffer in place and then moves it, so the
// buffer follows the file and no stale copy is left behind to be saved back
// over the rename. Text edits and moves cannot be split across `changes` and
// `documentChanges` because a client that understands documentChanges ignores
// `changes` entirely.
func renamesToDocumentChanges(openChanges map[protocol.DocumentURI][]protocol.TextEdit, clientRenames map[string]string) *WorkspaceEdit {
	renamedPaths := make([]string, 0, len(clientRenames))
	for oldPath := range clientRenames {
		renamedPaths = append(renamedPaths, oldPath)
	}
	sort.Strings(renamedPaths)

	changes := make([]interface{}, 0, len(openChanges)+len(clientRenames))
	renamedURIs := make(map[protocol.DocumentURI]bool, len(clientRenames))
	for _, oldPath := range renamedPaths {
		oldURI := pathToURI(oldPath)
		renamedURIs[oldURI] = true
		if edits := openChanges[oldURI]; len(edits) > 0 {
			changes = append(changes, textDocumentEdit(oldURI, edits))
		}
		changes = append(changes, newRenameFile(oldPath, clientRenames[oldPath]))
	}

	otherURIs := make([]string, 0, len(openChanges))
	for fileURI := range openChanges {
		if !renamedURIs[fileURI] {
			otherURIs = append(otherURIs, string(fileURI))
		}
	}
	sort.Strings(otherURIs)
	for _, u := range otherURIs {
		fileURI := protocol.DocumentURI(u)
		changes = append(changes, textDocumentEdit(fileURI, openChanges[fileURI]))
	}

	return &WorkspaceEdit{DocumentChanges: changes}
}

// moduleRename holds the state for a module rename operation.
type moduleRename struct {
	server            *Server
	oldModule         string
	newModule         string
	moduleRenames     map[string]string // old module → new module
	tokenReplacements map[string]string // old token → new token
	allModuleDefs     []store.LookupResult
	sitesByFile       map[string][]moduleEditSite
	err               error // a failed index query; the rename must not go on
	requester         renameRequester
	unsaved           unsavedFiles // headless: files unsaved in an editor; they stop the rename

	// The files as read (readFiles), and what findModuleEdits learns from
	// them.
	files       map[string]moduleFileInfo
	tokenized   map[string]*TokenizedFile
	fileAliases map[string]*renameAliasScope        // stable alias scopes after module directives
	multiModule map[string]bool                     // a file with more than one defmodule: aliasesAt
	mentions    map[string]bool                     // file + name: keepsShort
	dropped     map[string]map[int]bool             // file: droppedAliasLines
	groupDrops  map[string]map[int]moduleEditResult // file: droppedAliasLines
	codeCols    map[string]map[[2]int]bool          // file: line and column of each module token in code; isCode
	refuse      error                               // an edit that Dexter cannot make; see refusal
	defines     map[string][]string                 // module: its files; definesModule
	moveRoots   map[string]string                   // moved file: the root of its namespace directories; see conventionalNewPath
}

type moduleEditSite struct {
	filePath string
	line     int
	token    string
	columns  []int
}

type moduleFileInfo struct {
	lines    []string
	open     bool      // the change goes into the WorkspaceEdit; see readFileForRename
	held     bool      // another editor has the file open
	writeErr error     // why the closed file cannot be written; see readFileForRename
	stamp    diskStamp // the disk state of the read
}

func (s *Server) buildModuleRename(oldModule, newModule string) *moduleRename {
	moduleRenames := map[string]string{oldModule: newModule}
	submodules, err := s.store.ListSubmodules(oldModule)
	for _, sub := range submodules {
		moduleRenames[sub] = newModule + sub[len(oldModule):]
	}

	tokenReplacements := make(map[string]string, len(moduleRenames))
	for old, newName := range moduleRenames {
		tokenReplacements[old] = newName
	}

	return &moduleRename{
		server:            s,
		oldModule:         oldModule,
		newModule:         newModule,
		moduleRenames:     moduleRenames,
		tokenReplacements: tokenReplacements,
		sitesByFile:       make(map[string][]moduleEditSite),
		err:               err,
	}
}

// checkCollisions verifies that none of the target module names (including
// submodules) already exist at unrelated file paths, and that no conventional
// destination file paths are already occupied on disk.
func (mr *moduleRename) checkCollisions() error {
	// Build the set of source file paths involved in this rename so we can
	// ignore stale index entries at those paths.
	//
	// A failed index query stops the rename. Without the query's answer there
	// is no way to know whether a destination is taken, and a move to a taken
	// path overwrites the file that is there.
	storeErr := func(err error) error {
		return fmt.Errorf("cannot rename %s: the index query failed (%v). Rename again", mr.oldModule, err)
	}
	if mr.err != nil {
		return storeErr(mr.err)
	}
	oldDefs, err := mr.server.store.LookupModulesByPrefix(mr.oldModule)
	if err != nil {
		return storeErr(err)
	}
	ignorePaths := make(map[string]bool, len(oldDefs)*2)
	for _, r := range oldDefs {
		ignorePaths[r.FilePath] = true
	}

	for oldMod, newMod := range mr.moduleRenames {
		// Module name collision: check if newMod already exists outside our rename scope
		existing, err := mr.server.store.LookupModule(newMod)
		if err != nil {
			return storeErr(err)
		}
		for _, r := range existing {
			if !ignorePaths[r.FilePath] {
				return fmt.Errorf("module %s already exists", newMod)
			}
		}

		// File path collision: if the old module follows naming convention,
		// check that the destination path isn't already taken.
		oldDefs, err := mr.server.store.LookupModule(oldMod)
		if err != nil {
			return storeErr(err)
		}
		for _, r := range oldDefs {
			if newPath, _, ok := conventionalNewPath(r.FilePath, oldMod, newMod); ok && newPath != r.FilePath {
				if _, err := os.Lstat(newPath); err == nil {
					// File exists — only a collision if it's not a source file
					// we're moving as part of this rename
					if !ignorePaths[newPath] {
						return fmt.Errorf("file %s already exists", newPath)
					}
				}
			}
		}
	}
	return nil
}

func (mr *moduleRename) isExcluded(filePath string) bool {
	return mr.server.isStdlibPath(filePath) || mr.server.isDepsFile(filePath)
}

func (mr *moduleRename) collectSites() error {
	sitePositions := make(map[string]int)
	addSite := func(filePath string, line int, token string, columns []int) {
		if mr.isExcluded(filePath) {
			return
		}
		// A site at columns is a short spelling (an injected alias) and
		// stays apart from a site of the full spelling on the same line.
		k := filePath + "\x00" + strconv.Itoa(line) + "\x00" + token + "\x00" + strconv.FormatBool(columns != nil)
		if pos, exists := sitePositions[k]; exists {
			site := &mr.sitesByFile[filePath][pos]
			if site.columns == nil || columns == nil {
				site.columns = nil
				return
			}
			for _, col := range columns {
				if !slices.Contains(site.columns, col) {
					site.columns = append(site.columns, col)
				}
			}
			return
		}
		sitePositions[k] = len(mr.sitesByFile[filePath])
		mr.sitesByFile[filePath] = append(mr.sitesByFile[filePath], moduleEditSite{filePath, line, token, columns})
	}

	// Definition sites. A failed query stops the rename: a rename that
	// changed the definitions but not the references, or the reverse, would
	// leave a project that does not compile.
	allModuleDefs, err := mr.server.store.LookupModulesByPrefix(mr.oldModule)
	if err != nil {
		return fmt.Errorf("cannot rename %s: the index query failed (%v). Rename again", mr.oldModule, err)
	}
	for _, r := range allModuleDefs {
		if _, ok := mr.moduleRenames[r.Module]; ok {
			addSite(r.FilePath, r.Line, r.Module, nil)
		}
	}
	mr.allModuleDefs = allModuleDefs

	// Reference sites
	refs, err := mr.server.store.LookupReferencesByPrefix(mr.oldModule)
	if err != nil {
		return fmt.Errorf("cannot rename %s: the index query failed (%v). Rename again", mr.oldModule, err)
	}
	for _, r := range refs {
		if _, bare := parser.ImportFilterForRef(r.Kind); bare || r.Kind == parser.RefCallUsing || r.Kind == "import_only" {
			continue
		}
		if _, ok := mr.moduleRenames[r.Module]; !ok {
			newMod := mr.newModule + r.Module[len(mr.oldModule):]
			mr.moduleRenames[r.Module] = newMod
			mr.tokenReplacements[r.Module] = newMod
		}
		addSite(r.FilePath, r.Line, r.Module, nil)
	}

	if err := mr.collectImplSites(refs, addSite); err != nil {
		return err
	}

	// Sites reached through an alias injected by a __using__ block. The
	// file holding them has no alias line of its own, so the index has
	// them under the bare short name and the query above cannot see them.
	// They are added under the resolved name, at the columns of the short
	// spelling: findModuleEdits resolves a short spelling with no alias in
	// the file as the injected alias. A site written through an `as:` name
	// needs no edit: the alias line inside the __using__ body carries the
	// rename.
	injected, _ := mr.server.injectedAliasRefs(mr.oldModule, "", refs, false)
	for _, r := range injected {
		if _, ok := mr.moduleRenames[r.Module]; !ok {
			newMod := mr.newModule + r.Module[len(mr.oldModule):]
			mr.moduleRenames[r.Module] = newMod
			mr.tokenReplacements[r.Module] = newMod
		}
		if r.written == r.Module || strings.HasSuffix(r.Module, "."+r.written) {
			addSite(r.FilePath, r.Line, r.Module, r.columns)
		}
	}
	return nil
}

func (mr *moduleRename) readFiles() (map[string]moduleFileInfo, *indexStaleness) {
	type fileResult struct {
		path  string
		lines []string
		read  renameRead
	}
	resultsCh := make(chan fileResult, len(mr.sitesByFile))
	for fp := range mr.sitesByFile {
		go func() {
			defer func() {
				if value := recover(); value != nil {
					// The file counts as unread, which stops the rename.
					mr.server.index.reporter.Panicked("request", "a rename file read", value, debug.Stack())
					resultsCh <- fileResult{fp, nil, renameRead{}}
				}
			}()
			read, ok := mr.server.readFileForRename(fp, mr.requester)
			if ok {
				resultsCh <- fileResult{fp, strings.Split(read.text, "\n"), read}
			} else {
				resultsCh <- fileResult{fp, nil, read}
			}
		}()
	}
	fileCache := make(map[string]moduleFileInfo, len(mr.sitesByFile))
	stale := &indexStaleness{}
	for range mr.sitesByFile {
		r := <-resultsCh
		if r.lines == nil {
			// The index lists the file, and it is gone or cannot be read.
			stale.missing = append(stale.missing, r.path)
			continue
		}
		stale.read(r.path, r.read)
		if r.read.action == actionRefuse {
			mr.unsaved.add(r.path)
			continue
		}
		fileCache[r.path] = moduleFileInfo{r.lines, r.read.action == actionEdit, r.read.held, r.read.writeErr, r.read.stamp}
		if r.read.action == actionEdit && !r.read.held {
			// The requesting editor's buffer: every listed line must still
			// spell the module, or the buffer moved since it was indexed.
			for _, site := range mr.sitesByFile[r.path] {
				if site.line-1 >= len(r.lines) || !strings.Contains(r.lines[site.line-1], moduleLastSegment(site.token)) {
					stale.moved = append(stale.moved, r.path)
					break
				}
			}
		}
	}
	return fileCache, stale
}

// expandMultiLineGroups adds the member lines of grouped aliases that span
// lines:
//
//	alias Ecto.Query.{
//	  QueryExpr,
//	  SelectExpr
//	}
//
// The index has the reference on the `alias` line, where the member is not
// written, so renaming a member (not the prefix) must edit the member's own
// line, up to the closing brace.
func (mr *moduleRename) expandMultiLineGroups(fileCache map[string]moduleFileInfo) {
	for fp, sites := range mr.sitesByFile {
		fi, ok := fileCache[fp]
		if !ok {
			continue
		}
		var added []moduleEditSite
		for _, site := range sites {
			dot := strings.LastIndexByte(site.token, '.')
			if dot <= 0 || site.line-1 >= len(fi.lines) {
				continue
			}
			prefix, member := site.token[:dot], site.token[dot+1:]
			newToken, ok := mr.tokenReplacements[site.token]
			if !ok {
				continue
			}
			newDot := strings.LastIndexByte(newToken, '.')
			if newDot <= 0 || newToken[:newDot] != prefix || newToken[newDot+1:] == member {
				continue // the prefix changes, on the alias line itself
			}
			line := fi.lines[site.line-1]
			col, _, _ := findGroupedAlias(line, prefix)
			if col < 0 || strings.IndexByte(line[col:], '}') >= 0 {
				continue
			}
			for k := site.line; k < len(fi.lines); k++ {
				if len(findAllTokenColumns(fi.lines[k], member)) > 0 {
					mr.tokenReplacements[member] = newToken[newDot+1:]
					added = append(added, moduleEditSite{filePath: fp, line: k + 1, token: member})
				}
				if strings.IndexByte(fi.lines[k], '}') >= 0 {
					break
				}
			}
		}
		mr.sitesByFile[fp] = append(mr.sitesByFile[fp], added...)
	}
}

// findModuleEdits finds the spellings of a module on one line and what each
// spelling becomes.
//
// A module is written in full (`Ren.Probe.Mcp1`), or through an alias of the
// module, of a module inside it, or of a namespace above it (`Mcp1`,
// `Mcp1.Child`, `Probe.Mcp1`). The first segment of a short spelling is
// resolved through the aliases in scope at the line (ExtractAliasesInScope):
//
//   - The alias names the renamed module or a module inside it. The alias
//     line spells the full name, so it changes, and the short spelling takes
//     the last segment of the new alias target. When that segment is already
//     a name in the file, the alias line gets `as:` with the old segment, and
//     the short spelling stays. Dexter uses `as:` and not the full name here:
//     `as:` changes one line, and it cannot make a name that the file already
//     uses point to a different module.
//   - The alias names a namespace above the module, which the rename does not
//     change. The short spelling stays when the new name is still in that
//     namespace. If not, the full new name replaces it, and an alias line
//     that then has no use is removed (see droppedAliasLines), because an
//     unused alias is a compiler warning.
//
// A short spelling whose first segment has no alias in the file comes from
// an alias that a __using__ block injects, or from a nested defmodule. It is
// resolved as if an alias names the module that the spelling implies.
//
// A site with columns (an injected alias; see collectSites) is a short
// spelling at those columns, also on a line that spells the name in full.
func (mr *moduleRename) findModuleEdits(fp string, line int, lineText, token string, columns []int) []moduleEditResult {
	newToken, ok := mr.tokenReplacements[token]
	if !ok {
		return nil
	}
	if columns != nil {
		return mr.findShortEdits(fp, line, lineText, token, newToken, false, columns)
	}
	_, full := mr.moduleRenames[token]
	var results []moduleEditResult
	for _, col := range findAllTokenColumns(lineText, token) {
		if col > 0 && lineText[col-1] == '.' && !strings.HasSuffix(lineText[:col], "Elixir.") {
			continue // the end of a longer name
		}
		spelled := newToken
		if full && !strings.HasSuffix(lineText[:col], "Elixir.") {
			// An alias in scope can make the first segment of the new name
			// mean another module (`alias X.Zed`, new name Zed.Bar).
			all, _ := mr.aliasesAt(fp, line, col)
			spelled = fullSpelling(newToken, all)
		}
		results = append(results, moduleEditResult{col, len(token), spelled + mr.aliasAs(fp, line, lineText, col, token, newToken)})
	}
	if !full {
		// A member line of a multi-line group (see expandMultiLineGroups).
		return results
	}
	self := mr.selfEdits(fp, line, lineText, token, newToken)
	if len(results) == 0 && len(self) == 0 {
		if grouped, found := mr.findGroupedAliasEdits(fp, line, lineText, token, newToken); found {
			return grouped
		}
	}
	// A line can spell the module in full and through an alias too
	// (`{Mod.Full.f(), Full.g()}`): both change. On such a line a short
	// spelling counts only through an alias of the file; one with no alias
	// there (an injected alias) has its own site with columns.
	spelledHere := len(results) > 0 || len(self) > 0
	return mergeEdits(results, self, mr.findShortEdits(fp, line, lineText, token, newToken, spelledHere, nil))
}

// mergeEdits joins edit lists, leaving out an edit that overlaps an earlier
// one.
func mergeEdits(lists ...[]moduleEditResult) []moduleEditResult {
	var out []moduleEditResult
	for _, l := range lists {
		for _, e := range l {
			if !overlapsClaimed(out, e) {
				out = append(out, e)
			}
		}
	}
	return out
}

// selfEdits finds `__MODULE__.Sub` spellings of token on the line, where
// __MODULE__ is the module at the line (`alias __MODULE__.Impl`,
// `__MODULE__.Bar.hi()`). The new spelling keeps `__MODULE__.` when the new
// name is still inside that module, and is the full new name otherwise. When
// the module at the line is itself renamed, __MODULE__ follows by itself.
func (mr *moduleRename) selfEdits(fp string, line int, lineText, token, newToken string) []moduleEditResult {
	const self = "__MODULE__."
	if !strings.Contains(lineText, self) {
		return nil
	}
	enclosing := mr.server.store.LookupEnclosingModule(fp, line)
	if enclosing == "" || !strings.HasPrefix(token, enclosing+".") {
		return nil
	}
	rel := token[len(enclosing)+1:]
	var out []moduleEditResult
	for from := 0; ; {
		i := strings.Index(lineText[from:], self)
		if i < 0 {
			break
		}
		col := from + i
		from = col + len(self)
		name := dottedNameAt(lineText, col+len(self))
		if name != rel && !strings.HasPrefix(name, rel+".") {
			continue
		}
		all, _ := mr.aliasesAt(fp, line, col)
		repl := fullSpelling(newToken, all)
		if strings.HasPrefix(newToken, enclosing+".") {
			repl = self + newToken[len(enclosing)+1:]
		}
		out = append(out, moduleEditResult{col, len(self) + len(rel), repl})
	}
	return out
}

// aliasAs returns the `as:` option for an alias line that spells token in
// full at col, when the alias must keep its old short name (see keepsShort).
// Otherwise it returns "".
func (mr *moduleRename) aliasAs(fp string, line int, lineText string, col int, token, newToken string) string {
	if _, full := mr.moduleRenames[token]; !full || strings.TrimSpace(lineText[:col]) != "alias" {
		return ""
	}
	if strings.Contains(lineText[col+len(token):], "as:") {
		return ""
	}
	// The options can go on over the next lines (`alias Mod,\n as: M`).
	lines := mr.files[fp].lines
	for l, text := line, lineText; strings.HasSuffix(strings.TrimRight(text, " \t"), ",") && l < len(lines); l++ {
		text = lines[l]
		if strings.Contains(text, "as:") {
			return ""
		}
	}
	short := moduleLastSegment(token)
	if !mr.keepsShort(fp, short, moduleLastSegment(newToken)) {
		return ""
	}
	return ", as: " + short
}

// findShortEdits finds the spellings of token through an alias; see
// findModuleEdits.
func (mr *moduleRename) findShortEdits(fp string, line int, lineText, token, newToken string, aliasOnly bool, columns []int) []moduleEditResult {
	segs := strings.Split(token, ".")
	var results []moduleEditResult
	for first := 1; first < len(segs); first++ {
		written := strings.Join(segs[first:], ".")
		cols := shortColumns(lineText, written)
		if len(cols) == 0 {
			continue
		}
		head := segs[first]
		target := strings.Join(segs[:first+1], ".")
		for _, col := range cols {
			if columns != nil && !slices.Contains(columns, col) {
				continue
			}
			all, local := mr.aliasesAt(fp, line, col)
			inFile := false
			if t, ok := all[head]; ok {
				if t != target {
					continue // here the segment names a different module
				}
				inFile = local[head] == target
			} else if aliasOnly {
				continue
			}
			var repl string
			if enclosing := strings.Join(segs[:first], "."); mr.multiModule[fp] && mr.definesModule(fp, enclosing) && mr.definesModule(fp, target) {
				repl = mr.nestedSpelling(enclosing, newToken, all)
			} else {
				repl = mr.shortSpelling(fp, head, target, inFile, written, newToken, all)
			}
			if repl != written {
				results = append(results, moduleEditResult{col, len(written), repl})
			}
		}
	}
	return mergeEdits(results, mr.asAliasEdits(fp, line, lineText, token, newToken, columns))
}

// asAliasEdits finds spellings of token through an `as:` alias of a namespace
// above it (`alias A.Foo, as: F` and `F.Bar`): the alias line does not
// change, so the spelling keeps the alias when the new name is still in that
// namespace, and gets the full new name otherwise.
func (mr *moduleRename) asAliasEdits(fp string, line int, lineText, token, newToken string, columns []int) []moduleEditResult {
	// An alias can be introduced and rebound between two semicolons.
	// Find the written namespace heads, not the aliases at the line's ends.
	var out []moduleEditResult
	for from := 0; from < len(lineText); {
		dot := strings.IndexByte(lineText[from:], '.')
		if dot < 0 {
			break
		}
		dot += from
		from = dot + 1
		if from == len(lineText) || lineText[from] < 'A' || lineText[from] > 'Z' {
			continue
		}
		name, _ := qualifierEndingAt(lineText, dot)
		if name == "" || strings.Contains(name, ".") {
			continue
		}
		col := dot - len(name)
		if columns != nil && !slices.Contains(columns, col) {
			continue
		}
		atCol, _ := mr.aliasesAt(fp, line, col)
		target := atCol[name]
		if target == "" || moduleLastSegment(target) == name || !strings.HasPrefix(token, target+".") || mr.renamed(target) != target {
			continue
		}
		suffix := token[len(target):]
		end := dot + len(suffix)
		if !strings.HasPrefix(lineText[dot:], suffix) || !isTokenBoundary(lineText, col, end-col) ||
			end < len(lineText) && lineText[end] == ':' && !strings.HasPrefix(lineText[end:], "::") {
			continue
		}
		repl := fullSpelling(newToken, atCol)
		if strings.HasPrefix(newToken, target+".") {
			repl = name + newToken[len(target):]
		}
		if repl != lineText[col:end] {
			out = append(out, moduleEditResult{col, end - col, repl})
		}
	}
	return out
}

// nestedSpelling is the new spelling of a module that is defined nested in
// enclosing, in the file of enclosing, where the name is written relative to
// enclosing (`defmodule Tagged`, `%Tagged{}`). The new spelling is relative
// to the new name of enclosing. A module that leaves enclosing is refused
// before (see checkNestedDefs), so the full name is only a fallback.
func (mr *moduleRename) nestedSpelling(enclosing, newToken string, aliases map[string]string) string {
	newEnclosing := mr.renamed(enclosing)
	if strings.HasPrefix(newToken, newEnclosing+".") {
		return newToken[len(newEnclosing)+1:]
	}
	return fullSpelling(newToken, aliases)
}

// renamed returns the new name of mod, or mod when the rename does not
// change it.
func (mr *moduleRename) renamed(mod string) string {
	if mod == mr.oldModule || strings.HasPrefix(mod, mr.oldModule+".") {
		return mr.newModule + mod[len(mr.oldModule):]
	}
	return mod
}

// definesModule reports whether fp holds a defmodule of mod. The files of
// each module are looked up once for the rename.
func (mr *moduleRename) definesModule(fp, mod string) bool {
	if mod == "" {
		return false
	}
	files, ok := mr.defines[mod]
	if !ok {
		if defs, err := mr.server.store.LookupModule(mod); err == nil {
			for _, d := range defs {
				files = append(files, d.FilePath)
			}
		}
		if mr.defines == nil {
			mr.defines = make(map[string][]string)
		}
		mr.defines[mod] = files
	}
	return slices.Contains(files, fp)
}

// checkNestedDefs refuses a rename that moves a module defined nested in
// another module (`defmodule Tagged` inside `defmodule Ecto.Query`) out of
// the namespace of that module. A nested defmodule always defines a module
// inside the enclosing one, so Dexter cannot write the new name there.
func (mr *moduleRename) checkNestedDefs() error {
	for _, r := range mr.allModuleDefs {
		newMod, ok := mr.moduleRenames[r.Module]
		if !ok {
			continue
		}
		fi, read := mr.files[r.FilePath]
		if !read || r.Line-1 >= len(fi.lines) || len(findAllTokenColumns(fi.lines[r.Line-1], r.Module)) > 0 {
			continue // the defmodule line spells the full name
		}
		for dot := strings.LastIndexByte(r.Module, '.'); dot > 0; dot = strings.LastIndexByte(r.Module[:dot], '.') {
			enclosing := r.Module[:dot]
			if !mr.definesModule(r.FilePath, enclosing) {
				continue
			}
			newEnclosing := mr.renamed(enclosing)
			if !strings.HasPrefix(newMod, newEnclosing+".") {
				return fmt.Errorf("cannot rename %s to %s: %s is defined inside %s (%s:%d), and a nested defmodule cannot leave the module it is in. Move it out of %s first",
					mr.oldModule, mr.newModule, r.Module, enclosing, mr.server.displayPath(r.FilePath), r.Line, enclosing)
			}
			// The new defmodule line would get a dotted name
			// (`defmodule Deep.Inner`). Elixir puts that module inside
			// the enclosing one too, but the index does not yet: it would
			// lose the module.
			if strings.Count(newMod[len(newEnclosing)+1:], ".") != strings.Count(r.Module[len(enclosing)+1:], ".") {
				return fmt.Errorf("cannot rename %s to %s: %s is defined inside %s (%s:%d), and Dexter can only change the last segment of a nested module. Move it out of %s first",
					mr.oldModule, mr.newModule, r.Module, enclosing, mr.server.displayPath(r.FilePath), r.Line, enclosing)
			}
			break
		}
	}
	return nil
}

var defimplProtocol = regexp.MustCompile(`^\s*defimpl\s+([A-Z][A-Za-z0-9_]*(?:\.[A-Z][A-Za-z0-9_]*)*|__MODULE__)`)

// collectImplSites adds the uses of the implementation modules of a renamed
// module. `defimpl Proto, for: Mod` defines the module Proto.Mod, and code can
// name it (`Queryable.Ecto.SubQuery.to_query()`). When Mod is renamed, that
// module gets the new name, so these uses change with it. The `for:`
// references (kind "impl") give the protocol from their defimpl line.
func (mr *moduleRename) collectImplSites(refs []store.ModuleReferenceResult, addSite func(filePath string, line int, token string, columns []int)) error {
	for _, r := range refs {
		if r.Kind != "impl" {
			continue
		}
		if _, ok := mr.moduleRenames[r.Module]; !ok {
			continue
		}
		text, _, found := mr.server.readFileText(r.FilePath)
		if !found {
			continue
		}
		lines := strings.Split(text, "\n")
		if r.Line-1 >= len(lines) {
			continue
		}
		m := defimplProtocol.FindStringSubmatch(lines[r.Line-1])
		// `for:` can be on a line after the defimpl (`defimpl P,\n for: Mod`).
		for back := r.Line - 2; m == nil && back >= 0 && back >= r.Line-4; back-- {
			if !strings.HasSuffix(strings.TrimRight(lines[back], " \t"), ",") {
				break
			}
			m = defimplProtocol.FindStringSubmatch(lines[back])
		}
		if m == nil {
			continue
		}
		tf := NewTokenizedFile(text)
		proto := parser.ResolveModuleRef(m[1], mr.server.aliasesAt(tf, r.Line-1, len(lines[r.Line-1])), mr.server.store.LookupEnclosingModule(r.FilePath, r.Line))
		if proto == "" {
			continue
		}
		impl := proto + "." + r.Module
		uses, err := mr.server.store.LookupReferencesByPrefix(impl)
		if err != nil {
			return fmt.Errorf("cannot rename %s: the index query failed (%v). Rename again", mr.oldModule, err)
		}
		for _, u := range uses {
			mod := u.Module
			if mod != impl && !strings.HasPrefix(mod, impl+".") {
				continue
			}
			newMod := proto + "." + mr.renamed(r.Module) + mod[len(impl):]
			mr.moduleRenames[mod] = newMod
			mr.tokenReplacements[mod] = newMod
			addSite(u.FilePath, u.Line, mod, nil)
		}
	}
	return nil
}

var defmoduleName = regexp.MustCompile(`^\s*defmodule\s+([A-Z][A-Za-z0-9_]*(?:\.[A-Z][A-Za-z0-9_]*)*)`)

// collectNestedSites adds the uses of a nested module by its short name in
// the file of the enclosing module (`Inner.i()` after `defmodule Inner`
// inside `defmodule Ren.Outer`). The parser does not resolve the alias that
// a nested defmodule makes, so the index has these references under the
// short name, and the query of collectSites cannot see them. A use on a line
// before the defmodule is not one: the alias starts at the defmodule.
func (mr *moduleRename) collectNestedSites() error {
	for _, r := range mr.allModuleDefs {
		if _, ok := mr.moduleRenames[r.Module]; !ok {
			continue
		}
		fi, read := mr.files[r.FilePath]
		if !read || r.Line-1 >= len(fi.lines) {
			continue
		}
		m := defmoduleName.FindStringSubmatch(fi.lines[r.Line-1])
		if m == nil || m[1] == r.Module || !strings.HasSuffix(r.Module, "."+m[1]) {
			continue
		}
		written := m[1]
		enclosing := r.Module[:len(r.Module)-len(written)-1]
		refs, err := mr.server.store.LookupReferencesByPrefix(written)
		if err != nil {
			return fmt.Errorf("cannot rename %s: the index query failed (%v). Rename again", mr.oldModule, err)
		}
		for _, ref := range refs {
			if ref.FilePath != r.FilePath || ref.Line <= r.Line {
				continue
			}
			// The alias that the nested defmodule makes ends with the
			// enclosing module: a sibling module can have its own Inner.
			if at := mr.server.store.LookupEnclosingModule(ref.FilePath, ref.Line); at != enclosing && !strings.HasPrefix(at, enclosing+".") {
				continue
			}
			full := r.Module + ref.Module[len(written):]
			if _, ok := mr.moduleRenames[full]; !ok {
				mr.moduleRenames[full] = mr.renamed(full)
				mr.tokenReplacements[full] = mr.renamed(full)
			}
			mr.sitesByFile[ref.FilePath] = append(mr.sitesByFile[ref.FilePath], moduleEditSite{filePath: ref.FilePath, line: ref.Line, token: full})
		}
	}
	return nil
}

// fullSpelling is the full new name, with `Elixir.` when its first segment
// is an alias in scope.
func fullSpelling(newToken string, aliases map[string]string) string {
	root := newToken
	if dot := strings.IndexByte(root, '.'); dot >= 0 {
		root = root[:dot]
	}
	if t, ok := aliases[root]; ok && t != root {
		return "Elixir." + newToken
	}
	return newToken
}

// shortSpelling is the new spelling of written, a short spelling of a
// renamed module whose first segment head is an alias of target.
func (mr *moduleRename) shortSpelling(fp, head, target string, inFile bool, written, newToken string, aliases map[string]string) string {
	rest := written[len(head):]
	if target == mr.oldModule || strings.HasPrefix(target, mr.oldModule+".") {
		short := moduleLastSegment(mr.newModule + target[len(mr.oldModule):])
		if inFile && (mr.keepsShort(fp, head, short) || mr.hasAsName(fp, head)) {
			short = head
		}
		return short + rest
	}
	// target is a namespace above the renamed module.
	if strings.HasPrefix(newToken, target+".") {
		return head + newToken[len(target):]
	}
	return fullSpelling(newToken, aliases)
}

// shortColumns returns the columns where written starts a module name on the
// line: not inside a longer name, and not a keyword key.
func shortColumns(lineText, written string) []int {
	var cols []int
	for _, col := range findAllTokenColumns(lineText, written) {
		if col > 0 && lineText[col-1] == '.' {
			continue
		}
		if end := col + len(written); end < len(lineText) && lineText[end] == ':' && (end+1 >= len(lineText) || lineText[end+1] != ':') {
			continue
		}
		cols = append(cols, col)
	}
	return cols
}

// keepsShort reports whether an alias whose short name changes from old to
// short must keep old with `as:`: the file already uses short as a name, for
// another alias or module, and a new alias with that name would change what
// those uses mean. The check is on the text, so a match in a comment or a
// string also keeps the old name; that is safe.
func (mr *moduleRename) keepsShort(fp, old, short string) bool {
	if short == old {
		return false
	}
	key := fp + "\x00" + short
	if v, ok := mr.mentions[key]; ok {
		return v
	}
	found := false
	for _, l := range mr.files[fp].lines {
		if len(shortColumns(l, short)) > 0 {
			found = true
			break
		}
	}
	if mr.mentions == nil {
		mr.mentions = make(map[string]bool)
	}
	mr.mentions[key] = found
	return found
}

// hasAsName reports whether the file has an alias with `as: name`. The alias
// line keeps that name when it changes, so the uses keep it too.
func (mr *moduleRename) hasAsName(fp, name string) bool {
	for _, l := range mr.files[fp].lines {
		for rest := l; ; {
			i := strings.Index(rest, "as:")
			if i < 0 {
				break
			}
			rest = rest[i+3:]
			if v := strings.TrimLeft(rest, " \t"); strings.HasPrefix(v, name) && (len(v) == len(name) || !isRenameIdentChar(rune(v[len(name)]))) {
				return true
			}
		}
	}
	return false
}

// In a single module, all functions after the last binding share one
// alias environment. Earlier sites still require exact cursor resolution.
type renameAliasScope struct {
	from, until int
	hasUse      bool
	all, local  map[string]string
}

func (mr *moduleRename) tf(fp string) *TokenizedFile {
	if tf, ok := mr.tokenized[fp]; ok {
		return tf
	}
	lines := mr.files[fp].lines
	tf := NewTokenizedFile(strings.Join(lines, "\n"))
	if mr.tokenized == nil {
		mr.tokenized = make(map[string]*TokenizedFile)
		mr.fileAliases = make(map[string]*renameAliasScope)
	}
	mr.tokenized[fp] = tf
	scope := &renameAliasScope{from: -1, until: len(tf.source)}
	mr.fileAliases[fp] = scope
	modules := 0
	hasBindings := false
	w := parser.NewTokenWalker(tf.source, tf.tokens)
	for ; w.More(); w.Advance() {
		switch {
		case w.IsModuleDefiningToken():
			modules++
		case w.CurrentKind() == parser.TokAlias || w.CurrentKind() == parser.TokRequire || w.CurrentKind() == parser.TokUse:
			hasBindings = true
			scope.hasUse = scope.hasUse || w.CurrentKind() == parser.TokUse
			scope.from = -1
		case w.IsFunctionDefiningToken() && scope.from < 0 && w.BlockDepth() == 1 && w.Depth() == 0:
			scope.from = w.Current().Start
		case w.CurrentKind() == parser.TokEnd && w.BlockDepth() == 1 && scope.from >= 0:
			scope.until = min(scope.until, w.Current().Start)
		}
	}
	if modules > 1 {
		if mr.multiModule == nil {
			mr.multiModule = make(map[string]bool)
		}
		mr.multiModule[fp] = true
		scope.from = -1
	} else if !hasBindings {
		scope.from, scope.until = 0, len(tf.source)
		scope.all = map[string]string{}
		scope.local = scope.all
	}
	return tf
}

// aliasesAt returns the active aliases (including use-injected aliases) and
// the file-local aliases at the 1-based line and 0-based byte column of fp.
func (mr *moduleRename) aliasesAt(fp string, line, col int) (all, local map[string]string) {
	tf := mr.tf(fp)
	scope := mr.fileAliases[fp]
	offset := parser.LineColToOffset(tf.lineStarts, line-1, col)
	stable := scope.from >= 0 && offset >= scope.from && offset < scope.until
	if stable && scope.all != nil {
		return scope.all, scope.local
	}
	local = tf.aliasesAt(line-1, col)
	all = local
	if scope.hasUse {
		all = mr.server.aliasesAt(tf, line-1, col)
	}
	if stable {
		scope.all, scope.local = all, local
	}
	return all, local
}

// isCode reports whether a module token starts at the 1-based line and
// column of fp in code (also in a #{} interpolation), not in a string, a
// charlist, a sigil, or a comment.
func (mr *moduleRename) isCode(fp string, line, col int) bool {
	cols, ok := mr.codeCols[fp]
	if !ok {
		cols = make(map[[2]int]bool)
		tf := mr.tf(fp)
		for _, toks := range [][]parser.Token{tf.tokens, tf.interp} {
			for _, t := range toks {
				if t.Kind == parser.TokModule && t.Line-1 < len(tf.lineStarts) {
					cols[[2]int{t.Line, t.Start - tf.lineStarts[t.Line-1]}] = true
				}
			}
		}
		if mr.codeCols == nil {
			mr.codeCols = make(map[string]map[[2]int]bool)
		}
		mr.codeCols[fp] = cols
	}
	return cols[[2]int{line, col}]
}

var simpleAliasLine = regexp.MustCompile(`^\s*alias\s+([A-Z][A-Za-z0-9_]*(?:\.[A-Z][A-Za-z0-9_]*)*)\s*$`)

var groupAliasLine = regexp.MustCompile(`^\s*alias\s+([A-Z][A-Za-z0-9_]*(?:\.[A-Z][A-Za-z0-9_]*)*)\.\{([^}]*)\}\s*$`)

// droppedAliasLines returns the 1-based lines of fp that hold an alias of a
// namespace above the renamed module that has no use after the rename:
// every use spells a module that moves out of that namespace, and gets the
// full new name (see findModuleEdits). The rename removes these lines,
// because an unused alias is a compiler warning. Only a line that holds the
// alias and nothing else is removed. In a one-line group (`alias A.{Foo,
// Svc}`), such a member leaves the group (see groupDrops); a group with no
// member left is removed.
func (mr *moduleRename) droppedAliasLines(fp string, lines []string) map[int]bool {
	if v, ok := mr.dropped[fp]; ok {
		return v
	}
	// unused reports whether an alias of target (head is its short name), on
	// line i, has only uses that move out of target after the rename.
	unused := func(i int, target string) bool {
		if !strings.HasPrefix(mr.oldModule, target+".") || strings.HasPrefix(mr.newModule, target+".") {
			return false
		}
		head := moduleLastSegment(target)
		moved, other := 0, 0
		for j, o := range lines {
			if j == i {
				continue
			}
			for _, col := range shortColumns(o, head) {
				if !mr.isCode(fp, j+1, col) {
					continue // a comment or a string is not a use
				}
				full := target + dottedNameAt(o, col)[len(head):]
				if full == mr.oldModule || strings.HasPrefix(full, mr.oldModule+".") {
					moved++
				} else {
					other++
				}
			}
		}
		return moved > 0 && other == 0
	}
	var drop map[int]bool
	var members map[int]moduleEditResult
	for i, l := range lines {
		if m := simpleAliasLine.FindStringSubmatch(l); m != nil {
			if unused(i, m[1]) {
				if drop == nil {
					drop = make(map[int]bool)
				}
				drop[i+1] = true
			}
			continue
		}
		m := groupAliasLine.FindStringSubmatchIndex(l)
		if m == nil {
			continue
		}
		prefix := l[m[2]:m[3]]
		var keep []string
		removed := false
		for _, member := range strings.Split(l[m[4]:m[5]], ",") {
			member = strings.TrimSpace(member)
			if member == "" {
				continue
			}
			if !strings.Contains(member, ".") && unused(i, prefix+"."+member) {
				removed = true
				continue
			}
			keep = append(keep, member)
		}
		switch {
		case !removed:
		case len(keep) == 0:
			if drop == nil {
				drop = make(map[int]bool)
			}
			drop[i+1] = true
		default:
			if members == nil {
				members = make(map[int]moduleEditResult)
			}
			members[i+1] = moduleEditResult{m[4], m[5] - m[4], strings.Join(keep, ", ")}
		}
	}
	if mr.dropped == nil {
		mr.dropped = make(map[string]map[int]bool)
		mr.groupDrops = make(map[string]map[int]moduleEditResult)
	}
	mr.dropped[fp] = drop
	mr.groupDrops[fp] = members
	return drop
}

// lineEdits returns the edits of each 1-based line of fp: those of its sites
// (in code only, with no two that overlap) and the group members that leave
// their group (see droppedAliasLines). Every edit is relative to the line
// as read.
func (mr *moduleRename) lineEdits(fp string, lines []string, sites []moduleEditSite) map[int][]moduleEditResult {
	claimed := make(map[int][]moduleEditResult)
	for _, es := range sites {
		if es.line-1 >= len(lines) {
			continue
		}
		for _, edit := range mr.editsForSite(lines[es.line-1], es) {
			if !mr.isCode(fp, es.line, edit.col) {
				continue // the name in a string or a comment stays
			}
			if !overlapsClaimed(claimed[es.line], edit) {
				claimed[es.line] = append(claimed[es.line], edit)
			}
		}
	}
	if len(sites) > 0 {
		mr.droppedAliasLines(fp, lines)
		for line, edit := range mr.groupDrops[fp] {
			if !overlapsClaimed(claimed[line], edit) {
				claimed[line] = append(claimed[line], edit)
			}
		}
	}
	return claimed
}

// dottedNameAt returns the module name that starts at col: segments that
// start with an upper-case letter, joined by dots.
func dottedNameAt(s string, col int) string {
	end := col
	for end < len(s) {
		c := s[end]
		switch {
		case c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
			end++
		case c == '.' && end+1 < len(s) && s[end+1] >= 'A' && s[end+1] <= 'Z':
			end++
		default:
			return s[col:end]
		}
	}
	return s[col:end]
}

// findGroupedAliasEdits handles `alias Prefix.{A, B}` (and the require/import
// forms), where the module name is written once as the prefix and each member
// is indexed as its own reference — so the reference's full name never appears
// on the line. A member can have more than one segment
// (`alias Prefix.{Deep.Mod, B}`). found is false when the line holds no group
// for token.
//
// Which half moves depends on the rename. When the renamed module is the
// prefix or one of its ancestors, every member moves with it, so the prefix is
// rewritten; this is also correct for a group whose members continue on the
// next lines, where the index records every member on the opening line. Sites
// for the other members on the same line find nothing once the prefix is
// rewritten, so a group is only edited once. When only the member is renamed,
// the member is rewritten inside the braces, or, when it moves to another
// namespace, it leaves the group and gets its own alias. A member whose new
// short name is already a name in the file (see keepsShort) also leaves the
// group, with `as:` and its old short name.
func (mr *moduleRename) findGroupedAliasEdits(fp string, line int, lineText, token, newToken string) (results []moduleEditResult, found bool) {
	for dot := strings.LastIndexByte(token, '.'); dot > 0; dot = strings.LastIndexByte(token[:dot], '.') {
		prefix, member := token[:dot], token[dot+1:]
		prefixCol, groupStart, groupEnd := findGroupedAlias(lineText, prefix)
		if prefixCol < 0 {
			continue
		}
		return mr.groupEdits(fp, line, lineText, prefix, member, newToken, prefixCol, groupStart, groupEnd), true
	}
	return nil, false
}

func (mr *moduleRename) groupEdits(fp string, line int, lineText, prefix, member, newToken string, prefixCol, groupStart, groupEnd int) []moduleEditResult {
	if prefix == mr.oldModule || strings.HasPrefix(prefix, mr.oldModule+".") {
		newPrefix := mr.newModule + prefix[len(mr.oldModule):]
		if newPrefix == prefix {
			return nil
		}
		return []moduleEditResult{{prefixCol, len(prefix), newPrefix}}
	}
	if !strings.Contains(newToken, ".") {
		// The member lost its namespace; a grouped alias cannot express that.
		return nil
	}
	short := moduleLastSegment(member)
	keep := strings.TrimSpace(lineText[:prefixCol]) == "alias" && mr.keepsShort(fp, short, moduleLastSegment(newToken))
	// The member stays in the group when it keeps its prefix and its number
	// of segments, as on main; otherwise it leaves the group.
	newMember := strings.TrimPrefix(newToken, prefix+".")
	stays := newMember != newToken && !keep && strings.Count(newMember, ".") == strings.Count(member, ".")
	multiLine := groupEnd >= len(lineText) || lineText[groupEnd] != '}'
	if multiLine && !stays {
		// The members go on over the next lines; Dexter cannot move one out.
		if mr.refuse == nil {
			mr.refuse = fmt.Errorf("cannot rename %s to %s: %s is in the alias group at %s:%d, which goes over several lines, and it would have to leave the group. Put the group on one line, or give %s its own alias line, first",
				mr.oldModule, mr.newModule, prefix+"."+member, mr.server.displayPath(fp), line, prefix+"."+member)
		}
		return nil
	}
	memberCols := shortColumns(lineText[groupStart:groupEnd], member)
	if len(memberCols) == 0 {
		return nil // a multi-line group: the member's own line changes
	}
	if stays {
		if newMember == member {
			return nil
		}
		results := make([]moduleEditResult, 0, len(memberCols))
		for _, col := range memberCols {
			results = append(results, moduleEditResult{groupStart + col, len(member), newMember})
		}
		return results
	}
	return mr.splitGroupedAlias(fp, lineText, prefix, prefixCol, groupStart, groupEnd)
}

// splitGroupedAlias moves the members of `Prefix.{A, B}` that the rename
// changes and that cannot stay in the group to their own alias lines after
// the group (`alias New.A`), because only they change namespace. Rewriting
// the shared prefix instead would move the other members too. Every site on
// the line gets the same edit, so a group with two moved members (`{Bar,
// Bar.Sub}`) is split once. A group with no other member gets the new names
// in place. A member whose new short name is already a name in the file
// keeps its old one with `as:` (see keepsShort).
func (mr *moduleRename) splitGroupedAlias(fp, lineText, prefix string, prefixCol, groupStart, groupEnd int) []moduleEditResult {
	alias := strings.TrimSpace(lineText[:prefixCol]) == "alias"
	var rest, moved []string
	for _, m := range strings.Split(lineText[groupStart:groupEnd], ",") {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		full := prefix + "." + m
		newFull := mr.renamed(full)
		if newMember := strings.TrimPrefix(newFull, prefix+"."); newFull == full ||
			(newMember != newFull && strings.Count(newMember, ".") == strings.Count(m, ".") && (!alias || !mr.keepsShort(fp, moduleLastSegment(m), moduleLastSegment(newFull)))) {
			// It stays, renamed in place if the rename changes it.
			if newFull != full {
				m = newMember
			}
			rest = append(rest, m)
			continue
		}
		if alias && mr.keepsShort(fp, moduleLastSegment(m), moduleLastSegment(newFull)) {
			newFull += ", as: " + moduleLastSegment(m)
		}
		moved = append(moved, newFull)
	}
	span := groupEnd + 1 - prefixCol
	// A new line repeats what comes before the prefix: the indentation and
	// the alias, require, or import keyword.
	lead := lineText[:prefixCol]
	if len(rest) == 0 {
		return []moduleEditResult{{prefixCol, span, strings.Join(moved, "\n"+lead)}}
	}
	replacement := prefix + ".{" + strings.Join(rest, ", ") + "}"
	for _, m := range moved {
		replacement += "\n" + lead + m
	}
	return []moduleEditResult{{prefixCol, span, replacement}}
}

type moduleEditResult struct {
	col      int
	length   int
	newToken string
}

func (mr *moduleRename) editsForSite(lineText string, site moduleEditSite) []moduleEditResult {
	edits := mr.findModuleEdits(site.filePath, site.line, lineText, site.token, site.columns)
	if site.columns == nil {
		return edits
	}
	filtered := edits[:0]
	for _, edit := range edits {
		if slices.Contains(site.columns, edit.col) {
			filtered = append(filtered, edit)
		}
	}
	return filtered
}

func (mr *moduleRename) applyEditsToLines(fp string, lines []string, sites []moduleEditSite) []string {
	result := make([]string, len(lines))
	copy(result, lines)
	claimed := mr.lineEdits(fp, lines, sites)
	for line, edits := range claimed {
		sort.Slice(edits, func(i, j int) bool { return edits[i].col > edits[j].col })
		lineText := result[line-1]
		for _, edit := range edits {
			lineText = lineText[:edit.col] + edit.newToken + lineText[edit.col+edit.length:]
		}
		result[line-1] = lineText
	}
	if len(sites) == 0 {
		return result
	}
	drop := mr.droppedAliasLines(fp, lines)
	if len(drop) == 0 {
		return result
	}
	kept := result[:0]
	for i, l := range result {
		if !drop[i+1] {
			kept = append(kept, l)
		}
	}
	return kept
}

// conventionalNewPath is where the file of a module that the rename changes
// goes; see conventionalNewPath. A submodule in its own file
// (lib/ren/probe/mcp1/child.ex) moves with its namespace.
func (mr *moduleRename) conventionalNewPath(r store.LookupResult) (newPath, root string, ok bool) {
	newMod, renamed := mr.moduleRenames[r.Module]
	if !renamed {
		return "", "", false
	}
	return conventionalNewPath(r.FilePath, r.Module, newMod)
}

// planMoves works out which files that follow the naming convention move,
// and who moves each one. Nothing changes on disk here.
//
// Files open in the editor are NOT moved by the server when the client can
// apply rename resource operations: the client owns the buffer, so it must
// move the file itself (see renamesToDocumentChanges). Moving it behind the
// client's back leaves the editor with a modified buffer pointing at a deleted
// path, and saving that buffer recreates the old file with the new module
// name.
//
// diskMoves are the closed files the server moves; clientRenames are the open
// files the client moves.
func (mr *moduleRename) planMoves(fileCache map[string]moduleFileInfo) (diskMoves, clientRenames map[string]string, err error) {
	diskMoves = make(map[string]string)
	clientRenames = make(map[string]string)
	var openElsewhere []string
	defer func() {
		if len(openElsewhere) > 0 {
			diskMoves, clientRenames, err = nil, nil, mr.server.openMoveErr(openElsewhere)
		}
	}()
	for _, r := range mr.allModuleDefs {
		if _, ok := mr.moduleRenames[r.Module]; !ok {
			continue
		}
		newPath, root, follows := mr.conventionalNewPath(r)
		if !follows {
			continue
		}
		fi, hasContent := fileCache[r.FilePath]
		if !hasContent {
			continue
		}

		// A rename can leave the conventional path alone: two names that
		// snake_case alike (ABTest → AbTest), or a namespace move of a file
		// whose directories do not spell the namespace. There is nothing to
		// move. Writing the file and then removing the old path would
		// remove the file just written, and handing the client a rename
		// operation from a path to itself is no better. Fall through to
		// applyEdits, which rewrites the contents where they are.
		if newPath == r.FilePath {
			continue
		}

		others := mr.server.index.openDocs.heldTexts(mr.server.docs, r.FilePath)
		if renameFileAction(mr.requester, fi.open && !fi.held, others, "", true) == actionRefuseMove {
			openElsewhere = append(openElsewhere, r.FilePath)
			continue
		}

		if fi.open {
			// Client applies rename operations: leave both paths untouched.
			// applyEdits still emits TextEdits for the old URI, and the rename
			// operation queued after them carries the edited buffer to the new
			// path.
			if mr.server.renameFileOpsSupported {
				mr.server.debugf("Rename: %s → %s (client-applied)", r.FilePath, newPath)
				clientRenames[r.FilePath] = newPath
				continue
			}
			// Client cannot move the file and we must not do it behind its
			// back: deleting a path the editor still has open leaves a buffer
			// that recreates the file on the next save. Rename the contents in
			// place and leave the file where it is.
			log.Printf("Rename: leaving %s in place — client cannot apply rename operations and the file is open", r.FilePath)
			continue
		}
		diskMoves[r.FilePath] = newPath
		if mr.moveRoots == nil {
			mr.moveRoots = make(map[string]string)
		}
		mr.moveRoots[r.FilePath] = root
	}
	return diskMoves, clientRenames, nil
}

// applyEdits builds the TextEdits for the files whose change goes into the
// WorkspaceEdit. renameModuleEdits writes the closed files.
func (mr *moduleRename) applyEdits(fileCache map[string]moduleFileInfo, movedFiles map[string]string) map[protocol.DocumentURI][]protocol.TextEdit {
	openChanges := make(map[protocol.DocumentURI][]protocol.TextEdit)

	for fp, sites := range mr.sitesByFile {
		if _, moved := movedFiles[fp]; moved {
			continue
		}
		fi, ok := fileCache[fp]
		if !ok {
			continue
		}
		if fi.open {
			fileURI := pathToURI(fp)
			// Each site is matched against the original line, so two sites can
			// resolve to the same span — `alias Old.{A, B}` is one reference
			// per member but a single edit to the shared prefix. The on-disk
			// path rewrites the line as it goes and never sees the second
			// match; TextEdits are all relative to the original text, so
			// overlapping ones have to be dropped here or the editor applies
			// the replacement twice.
			claimed := mr.lineEdits(fp, fi.lines, sites)
			for _, line := range slices.Sorted(maps.Keys(claimed)) {
				for _, e := range claimed[line] {
					openChanges[fileURI] = append(openChanges[fileURI], protocol.TextEdit{
						Range: protocol.Range{
							Start: mr.server.outPos(fi.lines, line-1, e.col),
							End:   mr.server.outPos(fi.lines, line-1, e.col+e.length),
						},
						NewText: e.newToken,
					})
				}
			}
			if len(sites) == 0 {
				continue
			}
			// An alias line with no use left goes, with its line break.
			for _, line := range slices.Sorted(maps.Keys(mr.droppedAliasLines(fp, fi.lines))) {
				var end protocol.Position
				if line < len(fi.lines) {
					end = mr.server.outPos(fi.lines, line, 0)
				} else {
					end = mr.server.outPos(fi.lines, line-1, len(fi.lines[line-1]))
				}
				openChanges[fileURI] = append(openChanges[fileURI], protocol.TextEdit{
					Range:   protocol.Range{Start: mr.server.outPos(fi.lines, line-1, 0), End: end},
					NewText: "",
				})
			}
		}
	}
	return openChanges
}

// overlapsClaimed reports whether e covers any column already taken by an
// edit on the same line.
func overlapsClaimed(claimed []moduleEditResult, e moduleEditResult) bool {
	for _, c := range claimed {
		if e.col < c.col+c.length && c.col < e.col+e.length {
			return true
		}
	}
	return false
}

// reindex re-parses all touched files asynchronously after the rename.
//
// movedFiles were moved on disk by the server, so their new paths are read
// back from disk. clientRenames have not moved yet — the client applies them
// when it receives the reply — so their new paths are indexed from the text
// the edits produce.
func (mr *moduleRename) reindex(fileCache map[string]moduleFileInfo, movedFiles, clientRenames map[string]string) <-chan struct{} {
	removePaths := make([]string, 0, len(movedFiles)+len(clientRenames))
	for oldPath := range movedFiles {
		removePaths = append(removePaths, oldPath)
	}
	// A file that the editor moves keeps its rows at the old path until the
	// watcher sees the move. A rename before that finds the old path gone
	// and reports the index as behind (checkIndexCurrent), instead of
	// planning without the file: removing the rows now would hide its
	// references from that rename.

	var reindexPaths []string
	for _, newPath := range movedFiles {
		reindexPaths = append(reindexPaths, newPath)
	}

	var openReindexes []textReindex
	for fp := range mr.sitesByFile {
		if _, moved := movedFiles[fp]; moved {
			continue
		}
		fi, ok := fileCache[fp]
		if !ok || fi.held {
			// A held file changes only when this editor saves it; see
			// readFileForRename.
			continue
		}
		updatedLines := mr.applyEditsToLines(fp, fi.lines, mr.sitesByFile[fp])
		updatedText := strings.Join(updatedLines, "\n")
		if newPath, moved := clientRenames[fp]; moved {
			// Open file the client is about to move: index at the new path
			openReindexes = append(openReindexes, textReindex{newPath, updatedText})
		} else if fi.open {
			openReindexes = append(openReindexes, textReindex{fp, updatedText})
		} else {
			reindexPaths = append(reindexPaths, fp)
		}
	}

	// Also index client-renamed files that had no edit sites (e.g. the file
	// only contained the defmodule line which is already in allModuleDefs)
	for oldPath, newPath := range clientRenames {
		if _, hasSites := mr.sitesByFile[oldPath]; hasSites {
			continue
		}
		if fi, ok := fileCache[oldPath]; ok && !fi.held {
			updatedLines := mr.applyEditsToLines(oldPath, fi.lines, nil)
			openReindexes = append(openReindexes, textReindex{newPath, strings.Join(updatedLines, "\n")})
		}
	}

	return mr.server.reindexAfterRename(removePaths, reindexPaths, openReindexes)
}

type renameSite struct {
	filePath       string
	line           int
	includeKeyword bool  // keyword keys name functions (callbacks and defoverridable)
	importCols     []int // exact columns of import keys and calls through imports
	// fromIndex is true when the index lists a reference or definition of
	// the function on this line, so the line must hold the token.
	fromIndex bool
	// bareOK is true when an unqualified call on this line resolves to the
	// renamed function: the line is inside its module, or the file imports
	// the module (directly or through a __using__ block).
	bareOK bool
	// dynamicOK is true for a call through a variable (`impl.name(...)`) in
	// a behaviour's own file; see renameFamilyInfo.
	dynamicOK bool
	// module is the family member whose collection added the site: the
	// module of an unqualified call on the line, for the arity check.
	module string
	// kind is why the line is a site (siteDefinition, siteCall, ...).
	kind string
	// localArities, when set, are the arities of the name that the module
	// at the line defines itself: an unqualified occurrence with one of
	// them, or whose arity cannot be read, is that module's own function.
	localArities map[int]bool
	// ownArities, when set, are the arities that the renamed module defines
	// or that an import admits. Leave unqualified calls of another arity
	// alone. A call whose arity cannot be read changes.
	ownArities map[int]bool
	// delegateAs, when set, is the name a defdelegate on this line forwards
	// to without `as:`: the renamed facade itself. The rename adds
	// `as: :<delegateAs>` so that it still forwards to that function.
	delegateAs string
}

type textReindex struct {
	path string
	text string
}

// textEditPlan is a text rename worked out in memory. Nothing is written
// until commitTextEdits, so every check can refuse the rename while the files
// are still untouched.
type textEditPlan struct {
	openChanges   map[protocol.DocumentURI][]protocol.TextEdit // buffers this editor has open
	openReindexes []textReindex                                // their text after the edits
	diskWrites    map[string]string                            // closed file → new content
	diskOrig      map[string]string                            // closed file → the content the plan read
	denied        map[string]error                             // closed file → why it cannot be written
	held          heldFiles                                    // open in another editor; in openChanges
	diskStamps    map[string]diskStamp                         // closed file → its disk state at the read
	err           error                                        // the plan cannot be applied; see checkIndexCurrent
	unsaved       unsavedFiles                                 // headless: unsaved in an editor; stops the rename
	requester     renameRequester
}

// deny records that path cannot be written. A nil err records nothing.
func (p *textEditPlan) deny(path string, err error) {
	if err == nil {
		return
	}
	if p.denied == nil {
		p.denied = make(map[string]error)
	}
	p.denied[path] = err
}

// planTextEdits works out a token rename over sites without changing any
// file.
func (s *Server) planTextEdits(sites []renameSite, modules []string, arities *arityFilter, oldToken, newToken string, requester renameRequester) *textEditPlan {
	// Group sites by file
	sitesByFile := make(map[string][]renameSite, len(sites))
	for _, site := range sites {
		sitesByFile[site.filePath] = append(sitesByFile[site.filePath], site)
	}

	// Read all files in parallel, tracking whether each is open in the editor
	type fileResult struct {
		path  string
		lines []string
		read  renameRead
	}
	resultsCh := make(chan fileResult, len(sitesByFile))
	for fp := range sitesByFile {
		go func() {
			defer func() {
				if value := recover(); value != nil {
					// The file counts as unread, which stops the rename.
					s.index.reporter.Panicked("request", "a rename file read", value, debug.Stack())
					resultsCh <- fileResult{fp, nil, renameRead{}}
				}
			}()
			read, ok := s.readFileForRename(fp, requester)
			if ok {
				resultsCh <- fileResult{fp, strings.Split(read.text, "\n"), read}
			} else {
				resultsCh <- fileResult{fp, nil, read}
			}
		}()
	}
	type fileInfo struct {
		lines []string
		open  bool // the change goes into the WorkspaceEdit
		held  bool // another editor has the file open
		site  *siteFile
	}
	fileCache := make(map[string]fileInfo, len(sitesByFile))
	plan := &textEditPlan{
		openChanges: make(map[protocol.DocumentURI][]protocol.TextEdit),
		diskWrites:  make(map[string]string),
		diskOrig:    make(map[string]string),
		diskStamps:  make(map[string]diskStamp),
		requester:   requester,
	}
	var stale indexStaleness
	for range sitesByFile {
		r := <-resultsCh
		if r.lines == nil {
			// The index lists the file, and it is gone or cannot be read.
			stale.missing = append(stale.missing, r.path)
			continue
		}
		stale.read(r.path, r.read)
		if r.read.action == actionRefuse {
			plan.unsaved.add(r.path)
			continue
		}
		fileCache[r.path] = fileInfo{r.lines, r.read.action == actionEdit, r.read.held, &siteFile{path: r.path, lines: r.lines, modules: modules, name: oldToken, arities: arities}}
		plan.diskStamps[r.path] = r.read.stamp
		plan.deny(r.path, r.read.writeErr)
		if r.read.held {
			plan.held.add(r.path)
		}
	}

	// A line of the requesting editor's buffer that the index lists must
	// still hold the token: else the buffer moved since the index read it,
	// and an edit there would change the wrong place.
	for fp, fileSites := range sitesByFile {
		fi, ok := fileCache[fp]
		if !ok || !fi.open || fi.held {
			continue
		}
		for _, site := range fileSites {
			if site.fromIndex && (site.line-1 >= len(fi.lines) || len(findAllTokenColumns(fi.lines[site.line-1], oldToken)) == 0) {
				stale.moved = append(stale.moved, fp)
				break
			}
		}
	}
	if err := s.checkIndexCurrent(&stale); err != nil {
		plan.err = err
		return plan
	}

	// applyTokenEdits applies right-to-left token replacements for the given
	// sites, returning the updated lines. Shared by open and closed file paths.
	applyTokenEdits := func(sf *siteFile, origLines []string, fileSites []renameSite) []string {
		lines := make([]string, len(origLines))
		copy(lines, origLines)

		for _, site := range fileSites {
			if site.line-1 >= len(lines) {
				continue
			}
			lineText := lines[site.line-1]
			cols := s.siteColumns(sf, site, lineText, oldToken)
			for i := len(cols) - 1; i >= 0; i-- {
				lineText = lineText[:cols[i]] + newToken + lineText[cols[i]+len(oldToken):]
			}
			lines[site.line-1] = lineText
		}
		for _, site := range fileSites {
			if end, ok := delegateAsLine(lines, site); ok {
				lines[end] = strings.TrimRight(lines[end], " \t\r") + ", as: :" + site.delegateAs
			}
		}
		return lines
	}

	for fp, fileSites := range sitesByFile {
		fi, ok := fileCache[fp]
		if !ok {
			continue
		}

		// Compute edits once for both TextEdits and reindexing
		updatedLines := applyTokenEdits(fi.site, fi.lines, fileSites)

		if fi.open {
			// Open buffer: build TextEdits for the editor AND capture updated
			// text for reindexing (computed once, used for both purposes).
			fileURI := pathToURI(fp)
			for _, site := range fileSites {
				if site.line-1 >= len(fi.lines) {
					continue
				}
				lineText := fi.lines[site.line-1]
				for _, col := range s.siteColumns(fi.site, site, lineText, oldToken) {
					plan.openChanges[fileURI] = append(plan.openChanges[fileURI], protocol.TextEdit{
						Range: protocol.Range{
							Start: s.outPos(fi.lines, site.line-1, col),
							End:   s.outPos(fi.lines, site.line-1, col+len(oldToken)),
						},
						NewText: newToken,
					})
				}
				if end, ok := delegateAsLine(fi.lines, site); ok {
					at := s.outPos(fi.lines, end, len(strings.TrimRight(fi.lines[end], " \t\r")))
					plan.openChanges[fileURI] = append(plan.openChanges[fileURI], protocol.TextEdit{
						Range:   protocol.Range{Start: at, End: at},
						NewText: ", as: :" + site.delegateAs,
					})
				}
			}
			// A held file is not indexed now: neither the disk nor any
			// buffer of this editor has the new text yet. The editor's
			// didChange and didSave bring it.
			if !fi.held {
				plan.openReindexes = append(plan.openReindexes, textReindex{fp, strings.Join(updatedLines, "\n")})
			}
		} else {
			plan.diskWrites[fp] = strings.Join(updatedLines, "\n")
			plan.diskOrig[fp] = strings.Join(fi.lines, "\n")
		}
	}
	return plan
}

// allDelegates reports whether results are all defdelegate rows with a
// target, as store.LookupFollowDelegate follows them.
func allDelegates(results []store.LookupResult) bool {
	for _, r := range results {
		if r.Kind != "defdelegate" || r.DelegateTo == "" {
			return false
		}
	}
	return len(results) > 0
}

// delegateAsLine returns the 0-based last line of the defdelegate at a site
// that needs `as:` (see renameSite.delegateAs).
func delegateAsLine(lines []string, site renameSite) (int, bool) {
	if site.delegateAs == "" || site.line-1 >= len(lines) || !strings.Contains(lines[site.line-1], "defdelegate") {
		return 0, false
	}
	_, end := delegateStatementSpan(lines, site.line-1)
	return end - 1, true
}

// commitTextEdits checks that every planned disk write is safe, writes the
// closed files in parallel, and indexes the changed files again. It writes
// nothing when a check fails.
func (s *Server) commitTextEdits(plan *textEditPlan) (*WorkspaceEdit, error) {
	if plan.err != nil {
		return nil, plan.err
	}
	paths := make([]string, 0, len(plan.diskWrites))
	for fp := range plan.diskWrites {
		paths = append(paths, fp)
	}
	if err := s.unsavedErr(&plan.unsaved); err != nil {
		return nil, err
	}
	if err := s.checkRenameWrites(paths, plan.denied); err != nil {
		return nil, err
	}

	var txn diskTxn
	for _, fp := range sortedKeys(plan.diskWrites) {
		txn.write(fp, plan.diskOrig[fp], plan.diskStamps[fp], plan.diskWrites[fp])
	}
	res, err := s.commitDisk(&txn, plan.requester)
	if err != nil {
		return nil, err
	}
	reindexPaths := res.changed

	indexed := s.reindexAfterRename(nil, reindexPaths, plan.openReindexes)
	s.notifyHeldFiles(&plan.held)

	return &WorkspaceEdit{Changes: plan.openChanges, indexed: indexed}, nil
}

// checkRenameWrites refuses a rename before it changes anything when a file
// that it would write, move, or remove on disk cannot be written. The reads
// that planned the rename found these files; commitDisk checks the editors'
// open files again right before the writes.
func (s *Server) checkRenameWrites(diskPaths []string, deniedWrites map[string]error) error {
	// A file that cannot be written stops the rename before any file is
	// written. A rename that fails part of the way leaves the project half
	// renamed, and that does not compile. The reads that planned the rename
	// found these files (see readFileForRename). Only the files that are
	// written count: a file that the plan does not change may be read-only.
	var denied []string
	for _, fp := range diskPaths {
		if _, ok := deniedWrites[fp]; ok {
			denied = append(denied, fp)
		}
	}
	if len(denied) > 0 {
		sort.Strings(denied)
		first := deniedWrites[denied[0]]
		shown := make([]string, len(denied))
		for i, p := range denied {
			shown[i] = s.displayPath(p)
		}
		msg := fmt.Sprintf("Dexter: cannot rename: Dexter cannot write %d of the files it must change: %s (%s). Make the file (for a move, its directory) writable, then rename again.",
			len(denied), notify.Summarize(shown), errText(first))
		s.renameNotify(notify.Error, msg)
		return errors.New(strings.TrimPrefix(msg, "Dexter: "))
	}
	return nil
}

// reindexAfterRename applies every store mutation from a rename under one read
// lock. Besides keeping each write out of a cold build, holding the lock across
// removals and inserts prevents a build from observing an empty intermediate
// state and starting its insert-only transaction in the middle of the rename.
//
// The returned channel closes when the index has the rename: after the writes,
// and after a failed write is handed to the workspace, so the index then
// shows the rename, or will.
func (s *Server) reindexAfterRename(removePaths, diskPaths []string, textPaths []textReindex) <-chan struct{} {
	done := make(chan struct{})
	// The caller holds renameSerial (see beginRename).
	s.index.lastRenameIndexed = done
	if !s.index.backgroundWork.start() {
		// The workspace is closing: the next start finds the renamed files
		// changed and indexes them.
		close(done)
		return done
	}
	go func() {
		defer s.index.backgroundWork.done()
		defer close(done)
		// Deferred after close(done), so it runs first; the locks are
		// released in writeAfterRename before it.
		defer s.index.reporter.Recover("index", "the index update after a rename", s.index.faulted("the index update after a rename"))
		failed := s.writeAfterRename(removePaths, diskPaths, textPaths)
		if len(failed) == 0 {
			return
		}
		// A failed write keeps the file's old rows. A daemon-backed session
		// gives the paths to the workspace, which reconciles them from disk
		// and schedules a retry when that fails too. An embedded server only
		// logs: its next pass writes them, from their old mtime.
		log.Printf("Rename: %d files could not be written to the index", len(failed))
		if s.workspaceEvents != nil {
			for _, path := range failed {
				s.workspaceEvents.ReconcileFile(path)
			}
		}
	}()
	return done
}

// writeAfterRename does the store writes of reindexAfterRename under the
// mutation locks and returns the paths whose write failed. The caller reports
// them after it releases the locks, because the workspace queue can wait for
// the same locks.
//
// The files on disk go through the reconciliation's fast path: they are
// parsed on every core and written in batched transactions, with the same
// failure reporting (writeChangedInBatches). A rename of thousands of files
// would otherwise take one transaction for each file. A file whose stored
// mtime is not the one it was read with afterwards failed.
func (s *Server) writeAfterRename(removePaths, diskPaths []string, textPaths []textReindex) (failed []string) {
	s.index.reindexing.Lock()
	defer s.index.reindexing.Unlock()
	s.index.writes.RLock()
	defer s.index.writes.RUnlock()
	if s.index.unavailable {
		return nil
	}

	for _, path := range removePaths {
		err := testWriteFault(path)
		if err == nil {
			err = s.store.RemoveFile(path)
		}
		if err != nil {
			log.Printf("Error removing %s from index: %v", path, err)
			failed = append(failed, path)
		}
	}

	var changed []changedFile
	addDisk := func(path string) {
		path = filepath.Clean(path)
		// The full walk skips nested worktrees and the like; so does this.
		if !s.Indexable(path) {
			return
		}
		info, err := os.Stat(path)
		if err != nil {
			return
		}
		changed = append(changed, changedFile{path: path, mtimeNano: info.ModTime().UnixNano(), refs: true})
	}
	for _, path := range diskPaths {
		addDisk(path)
	}

	// Buffer text is indexed with store.BufferMtime, not the mtime of the
	// file on disk: the editor can still throw the edit away (undo, a
	// reload, a close without saving). A row with the disk mtime would then
	// look current to every later pass and keep text that is on no disk.
	// DidClose and the next pass read such a file from disk again.
	//
	// A path that is not on disk yet (the target of a move that the editor
	// makes) is not indexed here: the editor can refuse the move, and the
	// watcher indexes the file when it appears.
	//
	// This runs after the rename returned, maybe long after when a pass holds
	// the lock. If the editor closed the buffer in that time without saving
	// it, DidClose saw the disk rows and did nothing, so the file is indexed
	// from the disk here instead; so is a buffer that the editor saved.
	buffers := 0
	for _, entry := range textPaths {
		path := filepath.Clean(entry.path)
		if !s.Indexable(path) {
			continue
		}
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if _, open := s.docs.GetIfOpen(string(uri.File(path))); !open {
			addDisk(path)
			continue
		}
		if disk, err := os.ReadFile(path); err == nil && string(disk) == entry.text {
			addDisk(path)
			continue
		}
		defs, refs, err := parser.ParseText(path, entry.text)
		if err != nil {
			continue
		}
		err = testWriteFault(path)
		if err == nil {
			err = s.store.IndexBufferWithRefs(path, defs, refs)
		}
		if err != nil {
			log.Printf("Error indexing the buffer of %s: %v", path, err)
			s.index.failures.fail(path, err)
			failed = append(failed, path)
			continue
		}
		s.index.failures.ok(path)
		buffers++
	}

	written := 0
	if len(changed) > 0 {
		written, _ = s.writeChangedInBatches(s.index.work, changed, nil)
		paths := make([]string, len(changed))
		for i, c := range changed {
			paths[i] = c.path
		}
		stored, err := s.store.FileMtimes(paths)
		for _, c := range changed {
			if m, ok := stored[c.path]; err != nil || !ok || m != c.mtimeNano {
				failed = append(failed, c.path)
			}
		}
	}
	s.index.reportFileFailures(s.projectRoot)
	if written+buffers > 0 {
		log.Printf("Rename: reindexed %d files", written+buffers) // intentionally always logged — useful for user feedback
	}
	return failed
}

// isDepsFile returns true if filePath lives under the deps/ directory of some
// Mix project root (a directory containing mix.exs). It walks up from the
// file, and for each mix.exs found checks whether the file falls under that
// directory's deps/ subdirectory. Results are cached by directory so repeated
// calls for files in the same folder are O(1).
func (s *Server) isDepsFile(filePath string) bool {
	dir := filepath.Dir(filePath)

	if result, ok := s.depsCache.get(dir); ok {
		return result
	}
	result := isDepsFileUncached(filePath)
	s.depsCache.put(dir, result)
	return result
}

func isDepsFileUncached(filePath string) bool {
	sep := string(os.PathSeparator)
	current := filepath.Dir(filePath)
	for {
		parent := filepath.Dir(current)
		if _, err := os.Stat(filepath.Join(current, "mix.exs")); err == nil {
			if strings.HasPrefix(filePath, filepath.Join(current, "deps")+sep) {
				return true
			}
		}
		if parent == current {
			return false
		}
		current = parent
	}
}

// readFileText returns the contents of filePath, preferring the in-memory
// document store for editor-owned (didOpen) buffers. The second return
// indicates whether the file is currently open in the editor — transient
// entries loaded from disk via GetOrLoad are NOT reported as open.
func (s *Server) readFileText(filePath string) (text string, open bool, ok bool) {
	uri := string(uri.File(filePath))
	if t, found := s.docs.GetIfOpen(uri); found {
		return t, true, true
	}
	if data, err := os.ReadFile(filePath); err == nil {
		return string(data), false, true
	}
	return "", false, false
}

// renameRequester is who asks for a rename, which decides what can receive
// the change of a file that an editor has open.
type renameRequester uint8

const (
	// requesterEditor is an LSP editor session. Its WorkspaceEdit can carry
	// the change of any file, and the user saves it there.
	requesterEditor renameRequester = iota
	// requesterHeadless has no editor to apply a WorkspaceEdit (an MCP tool,
	// a CLI command). Every change goes onto the disk.
	requesterHeadless
)

// renameAction is how a rename changes one file.
type renameAction uint8

const (
	actionDisk       renameAction = iota // the server writes (or moves) the file
	actionEdit                           // the change goes into the requester's WorkspaceEdit
	actionRefuse                         // unsaved in an editor: the whole rename stops
	actionRefuseMove                     // must move, open in another editor: the whole rename stops
)

// renameFileAction is the one place that decides how a rename changes a file.
// openHere is true when the requesting editor has the file open; others holds
// the buffer text of every other editor session that has it open; disk is the
// file's content on disk; moves is true when the module rename moves the file
// to a new path.
//
// Rule 1, for every requester: Dexter never writes, moves, or removes a file
// that an editor has open with unsaved changes (its buffer differs from the
// disk). That editor would keep its text and could save it back over the
// rename.
//
// Rule 2, for every requester: a file that must move and that another editor
// has open, clean or not, stops the whole rename. Whoever moves it, that
// editor's buffer keeps the old path, and its next save makes the old file
// again: the module would be defined twice, and the user's work would be in
// the wrong file.
//
//   - Editor requester: a file open in this or any other editor goes into the
//     requester's WorkspaceEdit. The user saves it there, and another editor
//     that has it open then sees an ordinary change on disk: it reloads a
//     clean buffer, or shows its own conflict warning for unsaved changes.
//     A closed file is written on disk.
//   - Headless requester: a file that is closed, or open only without unsaved
//     changes, is written on disk; the editor reloads the clean buffer. A file
//     with unsaved changes in an editor stops the whole rename.
func renameFileAction(requester renameRequester, openHere bool, others []string, disk string, moves bool) renameAction {
	if moves && len(others) > 0 {
		return actionRefuseMove
	}
	if requester == requesterEditor {
		if openHere || len(others) > 0 {
			return actionEdit
		}
		return actionDisk
	}
	for _, text := range others {
		if !sameText(text, disk) {
			return actionRefuse
		}
	}
	return actionDisk
}

// sameText reports whether an editor buffer holds the text on disk. It
// allows what editors do to a file they load without a change by the user:
// add or drop one final newline (Neovim's 'fixeol', for one), and show CRLF
// line ends as LF.
func sameText(buffer, disk string) bool {
	if buffer == disk || oneFinalNewline(buffer, disk) {
		return true
	}
	if !strings.Contains(buffer, "\r") && !strings.Contains(disk, "\r") {
		return false
	}
	buffer = strings.ReplaceAll(buffer, "\r\n", "\n")
	disk = strings.ReplaceAll(disk, "\r\n", "\n")
	return buffer == disk || oneFinalNewline(buffer, disk)
}

// oneFinalNewline reports whether a and b differ only in that one of them
// has one more final newline.
func oneFinalNewline(a, b string) bool {
	if len(a) < len(b) {
		a, b = b, a
	}
	return len(a) == len(b)+1 && a[len(a)-1] == '\n' && a[:len(b)] == b
}

// renameRead is one file as a rename reads it.
type renameRead struct {
	text     string       // the requesting editor's buffer, else the disk content
	action   renameAction // see renameFileAction
	held     bool         // the change is in the WorkspaceEdit because another editor has the file open
	writeErr error        // actionDisk: why the file cannot be written
	fromDisk bool         // text is the disk content, read when the file had stamp
	stamp    diskStamp
}

// readFileForRename reads a file that a rename may change and decides, through
// renameFileAction, how the rename changes it. ok is false when the file
// cannot be read.
//
// For an editor requester, a file that only another editor has open is read
// from the disk, because that is what the requesting editor opens to apply
// the edit. For a file the server writes, writeErr is the reason it cannot be
// written. A rename uses it to refuse the whole change before it writes the
// first file (see checkRenameWrites). The check runs in the parallel reads
// that plan the rename, so it adds no round of its own.
func (s *Server) readFileForRename(filePath string, requester renameRequester) (r renameRead, ok bool) {
	text, open := s.docs.GetIfOpen(string(uri.File(filePath)))
	if !open {
		// The stat comes first: a change during the read then shows as a
		// different stamp, never as the same one.
		info, err := os.Stat(filePath)
		if err != nil {
			return renameRead{}, false
		}
		data, err := os.ReadFile(filePath)
		if err != nil {
			return renameRead{}, false
		}
		text, r.fromDisk, r.stamp = string(data), true, stampOf(info)
	}
	r.text = text
	var others []string
	if !open {
		others = s.index.openDocs.heldTexts(s.docs, filePath)
	}
	r.action = renameFileAction(requester, open, others, text, false)
	switch r.action {
	case actionEdit:
		r.held = !open
	case actionDisk:
		r.writeErr = checkWritable(filePath)
	}
	return r, true
}

// unsavedFiles collects the files that stop a headless rename, because an
// editor has them open with unsaved changes.
type unsavedFiles struct {
	mu    sync.Mutex
	paths []string
}

func (u *unsavedFiles) add(path string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.paths = append(u.paths, path)
}

// err returns the error that stops the rename, or nil.
func (s *Server) unsavedErr(u *unsavedFiles) error {
	if len(u.paths) == 0 {
		return nil
	}
	paths := make([]string, len(u.paths))
	for i, p := range u.paths {
		paths[i] = s.displayPath(p)
	}
	sort.Strings(paths)
	verb := "has"
	if len(paths) > 1 {
		verb = "have"
	}
	// No "Dexter: " prefix: this is only an error reply, like the error of
	// renameRefusal.
	msg := fmt.Sprintf("cannot rename: %s %s unsaved changes in an editor; save or discard them there, then rename again.", notify.Summarize(paths), verb)
	log.Printf("Rename: %s", msg)
	return errors.New(msg)
}

// displayPath is path relative to the project root when it is inside it.
func (s *Server) displayPath(path string) string {
	return store.DisplayPath(s.projectRoot, path)
}

// heldFiles collects the files that a rename puts into the requesting
// editor's WorkspaceEdit because another editor has them open.
type heldFiles struct {
	mu    sync.Mutex
	paths map[string]bool
}

func (h *heldFiles) add(path string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.paths == nil {
		h.paths = make(map[string]bool)
	}
	h.paths[path] = true
}

// notify tells the requesting editor, once for the whole rename, which files
// it must save. The other editor is not told: it sees the change on disk when
// the user saves.
func (s *Server) notifyHeldFiles(h *heldFiles) {
	if len(h.paths) == 0 {
		return
	}
	paths := make([]string, 0, len(h.paths))
	for p := range h.paths {
		paths = append(paths, s.displayPath(p))
	}
	sort.Strings(paths)
	if len(paths) == 1 {
		s.renameNotify(notify.Info, fmt.Sprintf(
			"Dexter: %s is also open in another editor, so its rename is in this editor as an unsaved change; save it here.", paths[0]))
		return
	}
	s.renameNotify(notify.Info, fmt.Sprintf(
		"Dexter: %s are also open in another editor, so their rename is in this editor as unsaved changes; save them here.", notify.Summarize(paths)))
}

const maxFileLineBytes = 16 << 20

// A hierarchy request reads one line for each target. Reuse the initial
// buffer, never the larger allocations for unusually long generated lines.
var fileLineBuffers = sync.Pool{New: func() any { return new([64 * 1024]byte) }}

// getFileLine returns the text of line lineNum (1-based) from the file at
// filePath, preferring the in-memory document store for editor-owned
// buffers. Transient entries loaded via GetOrLoad fall through to the
// disk path. For closed files, only reads up to the target line instead
// of the whole file.
func (s *Server) getFileLine(filePath string, lineNum int) (string, bool) {
	// Editor-owned buffer: extract the single line from memory
	uri := string(uri.File(filePath))
	if text, ok := s.docs.GetIfOpen(uri); ok {
		line, found := nthLine(text, lineNum-1)
		if found {
			return line, true
		}
		return "", false
	}
	// Closed file: scan only up to the target line
	f, err := os.Open(filePath)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	// The default 64 KiB limit stops at a long generated line and hides
	// every line after it.
	buf := fileLineBuffers.Get().(*[64 * 1024]byte)
	defer fileLineBuffers.Put(buf)
	scanner.Buffer(buf[:0], maxFileLineBytes)
	current := 0
	for scanner.Scan() {
		current++
		if current == lineNum {
			return scanner.Text(), true
		}
	}
	return "", false
}

// findBareCallRefs scans definition files for bare intra-module calls to
// functionName (not indexed in the store) and returns them as ReferenceResults.
// withArity reads the arity of each call, for a request that filters by it.
func (s *Server) findBareCallRefs(module, functionName string, withArity bool, defResults []store.LookupResult) []store.ReferenceResult {
	defFilePaths := make(map[string]bool, len(defResults))
	own := make(map[int]bool, len(defResults))
	for _, r := range defResults {
		// A type's arity counts too: its uses in typespecs are references
		// of the type kind.
		defFilePaths[r.FilePath] = true
		own[r.Arity] = true
	}
	if len(defResults) == 0 {
		// A function that a `use` injects has its def in a quote of another
		// module; the module's own files hold its bare calls. The index
		// records them as calls of the module that the `use` names.
		_, injected := s.lookupQuotedThroughUseOf(module, functionName, -1)
		for _, r := range injected {
			own[r.Arity] = true
		}
		if len(own) == 0 {
			// A generated local can be present only in the compiled module.
			generated, _ := s.generatedSymbol(module, "", functionName)
			for _, fn := range generated {
				own[fn.Arity] = true
			}
		}
		if len(own) > 0 {
			if mods, err := s.store.LookupModule(module); err == nil {
				for _, m := range mods {
					defFilePaths[m.FilePath] = true
				}
			}
		}
	}
	var refs []store.ReferenceResult
	for filePath := range defFilePaths {
		fileText, _, ok := s.readFileText(filePath)
		if !ok || !strings.Contains(fileText, functionName) {
			continue
		}
		p := newParsedSource(fileText)
		var quotes quoteSpans
		tf := NewTokenizedFileFromCache(p.tokens, p.src, p.lineStarts, p.interp)
		tf.interpSpans = p.interpSpans
		// Filter each call at its token, before combining references on
		// the same line. An import can share the name at another arity.
		walkBareCalls(p.src, p.tokens, p.interp, p.interpSpans, functionName, true, func(tok parser.Token, a int) {
			if len(own) > 0 && a >= 0 && !own[a] {
				return
			}
			if enclosing := p.moduleAt(tok.Line); enclosing != "" && enclosing != module {
				return
			}
			if len(quotes.local(s, tf, module, tok.Start).lookup(functionName, a)) > 0 {
				return
			}
			if !withArity {
				a = -1
			}
			kind := siteCall
			if p.inTypespecAt(tok.Start) {
				kind = siteTypespec
			}
			if n := len(refs); n > 0 && refs[n-1].FilePath == filePath && refs[n-1].Line == tok.Line && refs[n-1].Arity == a && refs[n-1].Kind == kind {
				return
			}
			refs = append(refs, store.ReferenceResult{FilePath: filePath, Line: tok.Line, Kind: kind, Arity: a})
		})
	}
	return refs
}

func (s *Server) SignatureHelp(ctx context.Context, params *protocol.SignatureHelpParams) (*protocol.SignatureHelp, error) {
	docURI := string(params.TextDocument.URI)
	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		return nil, nil
	}

	lines := strings.Split(text, "\n")
	lineNum := int(params.Position.Line)
	col := s.inCol(lines, lineNum, params.Position.Character)

	// Get cached tokens for efficient multi-query operations
	tf := s.docs.GetTokenizedFile(docURI)
	if tf == nil {
		tf = NewTokenizedFile(text)
	}

	funcExpr, argIndex, tok, arity, found := tf.callContext(lineNum, col)
	if !found {
		return nil, nil
	}

	moduleRef, functionName := ExtractModuleAndFunction(funcExpr)
	if functionName == "" {
		return nil, nil
	}

	lineNum = tok.Line - 1
	col = tok.Start - tf.lineStarts[lineNum]

	// Resolve the function to a store lookup result
	var result *store.LookupResult
	var generatedModule string
	var generatedFunctions []beam.Function
	if moduleRef != "" {
		fullModule := s.resolveCursorModule(tf, moduleRef, uriToPath(protocol.DocumentURI(docURI)), lineNum, col, true)
		results, _ := s.store.LookupFunction(fullModule, functionName)
		results = filterPublicCallables(results)
		if !hasCallable(results, arity, nil) {
			if _, injected := s.lookupPublicQuotedThroughUseOf(fullModule, functionName, arity); len(injected) > 0 {
				results = injected
			} else if len(results) == 0 && arity >= 0 {
				_, results = s.lookupPublicQuotedThroughUseOf(fullModule, functionName, -1)
			}
		}
		if len(results) > 0 {
			result = &filterArity(results, NameLookupOptions{CallArity: arity, HasArity: arity >= 0})[0]
		} else if functions, found := s.generatedSymbol(fullModule, "", functionName); found {
			generatedModule, generatedFunctions = fullModule, functions
		}
	} else {
		// Bare function — check buffer, imports, use chains, Kernel
		enclosing := extractEnclosingModuleFromTokens(tf.source, tf.tokens, lineNum)
		var quotes quoteSpans
		local := quotes.local(s, tf, enclosing, tok.Start)
		localDefinition := func(arity int) (int, bool) {
			if rows := local.lookup(functionName, arity); len(rows) > 0 {
				return rows[0].Line, true
			}
			return tf.localDefinition(functionName, enclosing, arity)
		}
		if defLine, found := localDefinition(arity); found {
			// Build signature from buffer
			paramNames := extractParamNames(lines, defLine-1)
			if paramNames == nil {
				return nil, nil
			}
			sig := buildSignature(functionName, paramNames, tf, lines, defLine-1)
			return &protocol.SignatureHelp{
				Signatures:      []protocol.SignatureInformation{sig},
				ActiveSignature: 0,
				ActiveParameter: uint32(argIndex),
			}, nil
		}

		scope := s.visibleImports(tf, lineNum, tok.Start)

		// While typing an unfinished call, prefer a matching arity, then
		// offer another visible head. Never drop the import's selection.
		for {
			if match := scope.lookup(s, functionName, arity, false); len(match.rows) > 0 {
				result = &match.rows[0]
				break
			}
			if !hasKernelImport(scope.imports) {
				if rows := s.lookupImport("Kernel", functionName, parser.ImportOptions{}, arity, true); len(rows) > 0 {
					result = &rows[0]
				}
			}
			if result != nil || arity < 0 {
				break
			}
			arity = -1
			if line, ok := localDefinition(arity); ok {
				result = &store.LookupResult{FilePath: uriToPath(params.TextDocument.URI), Line: line}
				break
			}
		}

		if result == nil {
			currentModule := s.store.LookupEnclosingModule(uriToPath(protocol.DocumentURI(docURI)), lineNum+1)
			if provider, functions, found := s.generatedSymbolInScope(currentModule, func() []string {
				return s.enclosingBlockPath(docURI, lineNum, col)
			}, functionName); found {
				generatedModule, generatedFunctions = provider.module, functions
			}
		}
	}

	if len(generatedFunctions) > 0 {
		return s.generatedSignature(generatedFunctions, generatedModule, argIndex), nil
	}
	if result == nil {
		return nil, nil
	}

	// Read the definition file, preferring the in-memory doc store
	fileText, _, ok2 := s.readFileText(result.FilePath)
	if !ok2 {
		return nil, nil
	}
	fileLines := strings.Split(fileText, "\n")
	defIdx := result.Line - 1
	if defIdx < 0 || defIdx >= len(fileLines) {
		return nil, nil
	}

	paramNames := extractParamNames(fileLines, defIdx)
	if paramNames == nil {
		return nil, nil
	}

	tfDef := NewTokenizedFile(fileText)
	sig := buildSignature(functionName, paramNames, tfDef, fileLines, defIdx)
	return &protocol.SignatureHelp{
		Signatures:      []protocol.SignatureInformation{sig},
		ActiveSignature: 0,
		ActiveParameter: uint32(argIndex),
	}, nil
}

func buildSignature(functionName string, paramNames []string, tf *TokenizedFile, lines []string, defIdx int) protocol.SignatureInformation {
	label := functionName + "(" + strings.Join(paramNames, ", ") + ")"

	var params []protocol.ParameterInformation
	for _, name := range paramNames {
		params = append(params, protocol.ParameterInformation{
			Label: name,
		})
	}

	sig := protocol.SignatureInformation{
		Label:      label,
		Parameters: params,
	}

	// Add @spec and @doc as documentation if present
	doc, spec := tf.ExtractDocAbove(defIdx)
	var docParts []string
	if spec != "" {
		docParts = append(docParts, "```elixir\n"+spec+"\n```")
	}
	if doc != "" {
		docParts = append(docParts, doc)
	}
	if len(docParts) > 0 {
		sig.Documentation = protocol.MarkupContent{
			Kind:  protocol.Markdown,
			Value: strings.Join(docParts, "\n\n"),
		}
	}

	return sig
}

// workspaceSymbolLimit is how many index rows one workspace symbol answer
// holds.
const workspaceSymbolLimit = 50

func (s *Server) Symbols(ctx context.Context, params *protocol.WorkspaceSymbolParams) ([]protocol.SymbolInformation, error) {
	query := params.Query
	if query == "" {
		return nil, nil
	}

	// The same search as MCP: one row per function, and the functions that
	// `use` injects or the compiled module generates.
	found, err := s.SearchNames(query, false, workspaceSymbolLimit)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var symbols []protocol.SymbolInformation
	for _, r := range found.Results {
		if r.FilePath == "" {
			continue
		}
		name := r.Module
		containerName := ""
		if r.Function != "" {
			name = fmt.Sprintf("%s.%s/%d", r.Module, r.Function, r.Arity)
			containerName = r.Module
		}

		symbols = append(symbols, protocol.SymbolInformation{
			Name: name,
			Kind: defKindToSymbolKind(r.Kind),
			Location: protocol.Location{
				URI:   protocol.DocumentURI(uri.File(r.FilePath)),
				Range: lineRange(r.Line - 1),
			},
			ContainerName: containerName,
		})
	}
	return symbols, nil
}
func (s *Server) TypeDefinition(ctx context.Context, params *protocol.TypeDefinitionParams) ([]protocol.Location, error) {
	docURI := string(params.TextDocument.URI)
	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		return nil, nil
	}

	lines := strings.Split(text, "\n")
	lineNum := int(params.Position.Line)
	col := s.inCol(lines, lineNum, params.Position.Character)
	if lineNum >= len(lines) {
		return nil, nil
	}

	tf := s.docs.GetTokenizedFile(docURI)
	if tf == nil {
		tf = NewTokenizedFile(text)
	}
	typeCtx := tf.ExpressionAtCursor(lineNum, col)
	typeName := typeCtx.FunctionName
	if typeName == "" {
		return nil, nil
	}

	fullModule := s.resolveCursorModule(tf, typeCtx.ModuleRef, uriToPath(protocol.DocumentURI(docURI)), lineNum, col, true)

	results, err := s.store.LookupFunction(fullModule, typeName)
	if err != nil {
		return nil, nil
	}

	// Filter to only type definitions
	var locations []protocol.Location
	for _, r := range results {
		if r.Kind == "type" || r.Kind == "typep" || r.Kind == "opaque" {
			locations = append(locations, protocol.Location{
				URI:   uri.File(r.FilePath),
				Range: lineRange(r.Line - 1),
			})
		}
	}
	return locations, nil
}
func (s *Server) WillSave(ctx context.Context, params *protocol.WillSaveTextDocumentParams) error {
	return nil
}
func (s *Server) WillSaveWaitUntil(ctx context.Context, params *protocol.WillSaveTextDocumentParams) ([]protocol.TextEdit, error) {
	return nil, nil
}
func (s *Server) ShowDocument(ctx context.Context, params *protocol.ShowDocumentParams) (*protocol.ShowDocumentResult, error) {
	return nil, nil
}
func (s *Server) WillCreateFiles(ctx context.Context, params *protocol.CreateFilesParams) (*protocol.WorkspaceEdit, error) {
	return nil, nil
}
func (s *Server) DidCreateFiles(ctx context.Context, params *protocol.CreateFilesParams) error {
	return nil
}
func (s *Server) WillRenameFiles(ctx context.Context, params *protocol.RenameFilesParams) (*protocol.WorkspaceEdit, error) {
	return nil, nil
}
func (s *Server) DidRenameFiles(ctx context.Context, params *protocol.RenameFilesParams) error {
	return nil
}
func (s *Server) WillDeleteFiles(ctx context.Context, params *protocol.DeleteFilesParams) (*protocol.WorkspaceEdit, error) {
	return nil, nil
}
func (s *Server) DidDeleteFiles(ctx context.Context, params *protocol.DeleteFilesParams) error {
	return nil
}
func (s *Server) CodeLensRefresh(ctx context.Context) error { return nil }
func (s *Server) PrepareCallHierarchy(ctx context.Context, params *protocol.CallHierarchyPrepareParams) ([]protocol.CallHierarchyItem, error) {
	docURI := string(params.TextDocument.URI)
	text, ok := s.docs.GetOrLoad(docURI)
	if !ok {
		return nil, nil
	}

	lines := strings.Split(text, "\n")
	lineNum := int(params.Position.Line)
	col := s.inCol(lines, lineNum, params.Position.Character)
	if lineNum >= len(lines) {
		return nil, nil
	}

	tf := s.docs.GetTokenizedFile(docURI)
	if tf == nil {
		tf = NewTokenizedFile(text)
	}
	callCtx := tf.ExpressionAtCursor(lineNum, col)
	functionName := callCtx.FunctionName
	if functionName == "" {
		return nil, nil
	}

	var fullModule string
	var defResults []store.LookupResult
	if callCtx.ModuleRef != "" {
		fullModule = s.resolveCursorModule(tf, callCtx.ModuleRef, uriToPath(protocol.DocumentURI(docURI)), lineNum, col, true)
	} else {
		fullModule, defResults = s.resolveBareFunctionModule(uriToPath(protocol.DocumentURI(docURI)), tf, lineNum, col, functionName)
	}
	var generatedFunctions []beam.Function
	if fullModule == "" {
		currentModule := s.store.LookupEnclosingModule(uriToPath(protocol.DocumentURI(docURI)), lineNum+1)
		if provider, functions, found := s.generatedSymbolInScope(currentModule, func() []string {
			return s.enclosingBlockPath(docURI, lineNum, col)
		}, functionName); found {
			fullModule, generatedFunctions = provider.module, functions
		} else {
			return nil, nil
		}
	}

	// The function at the cursor is one arity of the name.
	arity, _, hasArity := tf.arityRangeAt(lineNum, col, functionName)

	displayModule := fullModule
	dataModule := fullModule
	quoted := len(defResults) > 0
	var err error
	if !quoted {
		defResults, err = s.store.LookupFunction(fullModule, functionName)
		if callCtx.ModuleRef == "" {
			// Bare calls and declaration heads can target local private functions.
			defResults = filterCallables(defResults)
		} else {
			defResults = filterPublicCallables(defResults)
		}
	}
	if err == nil && !quoted && !hasDirectCallable(defResults, arity, hasArity) && len(generatedFunctions) == 0 {
		if !hasArity {
			arity = -1
		}
		if injMod, qRows := s.lookupPublicQuotedThroughUseOf(fullModule, functionName, arity); len(qRows) > 0 {
			dataModule, defResults, quoted = injMod, qRows, true
		}
	}
	if err != nil || len(defResults) == 0 {
		if len(generatedFunctions) == 0 {
			generatedFunctions, _ = s.generatedSymbol(fullModule, "", functionName)
		}
		if len(generatedFunctions) == 0 {
			return nil, nil
		}
		defResults, _ = s.generatedDefinitionResultsFor(fullModule, "", generatedFunctions)
		if len(defResults) == 0 {
			return nil, nil
		}
	}
	if hasArity {
		defResults = filterArity(defResults, NameLookupOptions{CallArity: arity, HasArity: true})
	}
	r := defResults[0]
	if len(generatedFunctions) > 0 {
		r.Arity = generatedFunctions[0].Arity
		r.Kind = generatedFunctions[0].Kind
	}
	data := map[string]string{"module": dataModule, "function": functionName}
	if quoted {
		data["quoted"] = "true"
	}
	if hasArity {
		data["arity"] = strconv.Itoa(arity)
	}
	nameCol := 0
	defLine, _ := s.getFileLine(r.FilePath, r.Line)
	if col := findTokenColumn(defLine, functionName); col >= 0 {
		nameCol = col
	}

	item := protocol.CallHierarchyItem{
		Name:   fmt.Sprintf("%s.%s/%d", displayModule, functionName, r.Arity),
		Kind:   protocol.SymbolKindFunction,
		Detail: r.Kind,
		URI:    protocol.DocumentURI(uri.File(r.FilePath)),
		Range:  lineRange(r.Line - 1),
		SelectionRange: protocol.Range{
			Start: s.outPosLine(defLine, r.Line-1, nameCol),
			End:   s.outPosLine(defLine, r.Line-1, nameCol+len(functionName)),
		},
		Data: data,
	}
	return []protocol.CallHierarchyItem{item}, nil
}

// The item can come directly from PrepareCallHierarchy or back through JSON.
func hierarchyField(data any, key string) string {
	switch fields := data.(type) {
	case map[string]any:
		value, _ := fields[key].(string)
		return value
	case map[string]string:
		return fields[key]
	}
	return ""
}

func extractCallHierarchyArity(data any) (module, function string, arity int, hasArity bool) {
	module, function = hierarchyField(data, "module"), hierarchyField(data, "function")
	arity, err := strconv.Atoi(hierarchyField(data, "arity"))
	if err != nil || arity < 0 {
		return module, function, -1, false
	}
	return module, function, arity, true
}

// Both directions must distinguish unknown arity from /0. A stale quote
// must never fall back to the same-named export of the injector.
func (s *Server) hierarchyTarget(item protocol.CallHierarchyItem) (module, name string, arity int, quoted []store.LookupResult, ok bool) {
	module, name, arity, _ = extractCallHierarchyArity(item.Data)
	ok = module != "" && name != ""
	if ok && hierarchyField(item.Data, "quoted") == "true" {
		quoted = s.quotedDeclaration(module, name, uriToPath(item.URI), int(item.Range.Start.Line)+1, arity)
		ok = len(quoted) > 0
	}
	return
}

func (s *Server) IncomingCalls(ctx context.Context, params *protocol.CallHierarchyIncomingCallsParams) ([]protocol.CallHierarchyIncomingCall, error) {
	module, functionName, arity, quoted, ok := s.hierarchyTarget(params.Item)
	if !ok {
		return nil, nil
	}
	hasArity := arity >= 0

	// The same sites as find-references, the CLI, and MCP.
	var quotedCallers map[int][]Caller
	if len(quoted) > 0 {
		quotedCallers = make(map[int][]Caller)
	}
	refs, err := s.ReferenceNames(module, functionName, NameReferenceOptions{
		Context:         ctx,
		quoted:          quoted,
		quotedCallers:   quotedCallers,
		Kind:            NameKindCallable,
		FollowDelegates: s.followDelegates,
		ExcludeStdlib:   true,
		Arity:           arity,
		HasArity:        hasArity,
	})
	if err != nil {
		return nil, nil
	}

	type callerKey struct {
		filePath string
		line     int
		name     string
	}
	index := make(map[callerKey]int)
	var calls []protocol.CallHierarchyIncomingCall
	resolver := s.NewCallerResolver()
	resolver.quoted = quoted
	for _, r := range refs {
		if r.Kind == "import_only" {
			// A key of an import's only: list names the function; it is
			// not a call.
			continue
		}
		var callers []Caller
		if len(quoted) > 0 && r.FilePath == quoted[0].FilePath {
			callers = quotedCallers[r.Line]
		}
		inQuote := len(callers) > 0
		if !inQuote {
			callers = resolver.CallersOf(r.FilePath, r.Line, module, functionName, arity, hasArity)
		}
		for _, caller := range callers {
			k := callerKey{r.FilePath, caller.Line, caller.Name()}
			callRange := lineRange(r.Line - 1)
			if at, ok := index[k]; ok {
				calls[at].FromRanges = append(calls[at].FromRanges, callRange)
				continue
			}
			index[k] = len(calls)
			calls = append(calls, protocol.CallHierarchyIncomingCall{
				From:       s.callerItem(r.FilePath, caller, inQuote),
				FromRanges: []protocol.Range{callRange},
			})
		}
	}
	return calls, nil
}

// callerItem is the call hierarchy item of a caller: a function, which can be
// expanded further, or a block or module body, which cannot.
func (s *Server) callerItem(filePath string, caller Caller, quoted bool) protocol.CallHierarchyItem {
	lineText, _ := s.getFileLine(filePath, caller.Line)
	token := caller.Function
	kind := protocol.SymbolKindFunction
	data := map[string]string{"module": caller.Module, "function": caller.Function, "arity": strconv.Itoa(caller.Arity)}
	if quoted {
		data["quoted"] = "true"
	}
	if caller.Function == "" {
		kind = protocol.SymbolKindModule
		token = moduleLastSegment(caller.Module)
		if caller.Block != "" {
			// A test or describe block runs like a function body.
			kind = protocol.SymbolKindFunction
			token, _, _ = strings.Cut(caller.Block, " ")
		}
	}
	nameCol := 0
	if col := findTokenColumn(lineText, token); col >= 0 {
		nameCol = col
	}
	return protocol.CallHierarchyItem{
		Name:  caller.Name(),
		Kind:  kind,
		URI:   protocol.DocumentURI(uri.File(filePath)),
		Range: lineRange(caller.Line - 1),
		SelectionRange: protocol.Range{
			Start: s.outPosLine(lineText, caller.Line-1, nameCol),
			End:   s.outPosLine(lineText, caller.Line-1, nameCol+len(token)),
		},
		Data: data,
	}
}

func (s *Server) OutgoingCalls(ctx context.Context, params *protocol.CallHierarchyOutgoingCallsParams) ([]protocol.CallHierarchyOutgoingCall, error) {
	module, functionName, arity, quoted, ok := s.hierarchyTarget(params.Item)
	if !ok {
		return nil, nil
	}
	var callees []Callee
	var err error
	if len(quoted) > 0 {
		callees, err = s.calleesFrom(module, functionName, arity, quoted)
	} else {
		callees, err = s.calleesOf(module, functionName, arity)
	}
	if err != nil {
		return nil, nil
	}
	calls := make([]protocol.CallHierarchyOutgoingCall, 0, len(callees))
	for _, c := range callees {
		lineText, _ := s.getFileLine(c.FilePath, c.Line)
		nameCol := 0
		if col := findTokenColumn(lineText, c.Function); col >= 0 {
			nameCol = col
		}
		ranges := make([]protocol.Range, 0, len(c.Calls))
		for _, l := range c.Calls {
			ranges = append(ranges, lineRange(l-1))
		}
		data := map[string]string{"module": c.Module, "function": c.Function}
		if c.quotedBy != "" {
			data["module"], data["quoted"] = c.quotedBy, "true"
		}
		if c.Arity >= 0 {
			data["arity"] = strconv.Itoa(c.Arity)
		}
		calls = append(calls, protocol.CallHierarchyOutgoingCall{
			To: protocol.CallHierarchyItem{
				Name:  fmt.Sprintf("%s.%s", c.Module, c.Function),
				Kind:  protocol.SymbolKindFunction,
				URI:   protocol.DocumentURI(uri.File(c.FilePath)),
				Range: lineRange(c.Line - 1),
				SelectionRange: protocol.Range{
					Start: s.outPosLine(lineText, c.Line-1, nameCol),
					End:   s.outPosLine(lineText, c.Line-1, nameCol+len(c.Function)),
				},
				Data: data,
			},
			FromRanges: ranges,
		})
	}
	return calls, nil
}
func (s *Server) SemanticTokensFull(ctx context.Context, params *protocol.SemanticTokensParams) (*protocol.SemanticTokens, error) {
	return nil, nil
}
func (s *Server) SemanticTokensFullDelta(ctx context.Context, params *protocol.SemanticTokensDeltaParams) (interface{}, error) {
	return nil, nil
}
func (s *Server) SemanticTokensRange(ctx context.Context, params *protocol.SemanticTokensRangeParams) (*protocol.SemanticTokens, error) {
	return nil, nil
}
func (s *Server) SemanticTokensRefresh(ctx context.Context) error { return nil }
func (s *Server) LinkedEditingRange(ctx context.Context, params *protocol.LinkedEditingRangeParams) (*protocol.LinkedEditingRanges, error) {
	return nil, nil
}
func (s *Server) Moniker(ctx context.Context, params *protocol.MonikerParams) ([]protocol.Moniker, error) {
	return nil, nil
}
func (s *Server) Request(ctx context.Context, method string, params interface{}) (interface{}, error) {
	return nil, nil
}
