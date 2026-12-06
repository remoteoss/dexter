package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remoteoss/dexter/internal/store"
	"github.com/remoteoss/dexter/internal/version"
)

const (
	// defaultStartTimeout bounds waiting for a spawned daemon to accept
	// connections. The daemon binds before it opens the workspace, so this only
	// has to cover process start plus stdlib detection. It is deliberately not
	// generous: a daemon that cannot bind should fail its frontend promptly
	// instead of leaving an editor staring at a silent startup.
	defaultStartTimeout = 30 * time.Second

	// clientHandshakeTimeout bounds waiting for a daemon to answer the
	// handshake. The socket may already be listening while the workspace is
	// still being opened, so this is generous; it exists so a wedged daemon
	// surfaces an error instead of hanging an editor or a CLI call forever.
	clientHandshakeTimeout = 30 * time.Second

	// ownerBindGrace is how long Ensure waits for a live workspace owner to serve
	// its socket before concluding that no daemon is coming. The daemon binds
	// before it opens the workspace, so the window this covers is the few
	// instructions between taking the ownership lock and listening; a second or
	// two would only pause a frontend that cannot be served anyway.
	ownerBindGrace = 500 * time.Millisecond

	// maxDaemonLogBytes bounds the per-workspace daemon log. It is append-only
	// across runs, and debug logging in a long-lived workspace would otherwise
	// grow it without limit, so a new daemon starts with a clean file once the
	// old one passes a size a human would still read.
	maxDaemonLogBytes = 4 << 20
)

// Client is a multiplexed control connection to one workspace daemon. Calls may
// run concurrently, and the daemon may push notifications between responses.
type Client struct {
	conn    net.Conn
	reader  *bufio.Reader
	writeMu sync.Mutex
	nextID  atomic.Uint64

	pendingMu sync.Mutex
	pending   map[uint64]chan response

	notifyMu  sync.RWMutex
	handlers  map[string]map[uint64]func(json.RawMessage)
	notifySeq atomic.Uint64

	readLoopDone chan struct{}
	readLoopErr  atomic.Value // error
	closeOnce    sync.Once
	closeErr     error
}

// Dial connects to an already-running daemon.
func Dial(ctx context.Context, root string) (*Client, error) {
	conn, reader, _, err := dialKind(ctx, root, kindControl, "")
	if err != nil {
		return nil, err
	}
	return newClient(conn, reader), nil
}

// newClient wires the multiplexed reader onto an already handshaken connection.
// reader must be the one the handshake used, since it can hold bytes read
// alongside the handshake response.
func newClient(conn net.Conn, reader *bufio.Reader) *Client {
	c := &Client{
		conn:         conn,
		reader:       reader,
		pending:      make(map[uint64]chan response),
		handlers:     make(map[string]map[uint64]func(json.RawMessage)),
		readLoopDone: make(chan struct{}),
	}
	go c.readLoop()
	return c
}

// Ensure connects to the workspace daemon, starting it when necessary.
func Ensure(ctx context.Context, root string) (*Client, error) {
	client, err := Dial(ctx, root)
	if err == nil {
		return client, nil
	}
	waitForOwner := false
	// A daemon built by another version owns this workspace and cannot be
	// replaced by starting a second one; report it now instead of waiting out
	// the start timeout for a daemon that will never appear.
	var incompatible *IncompatibleDaemonError
	if errors.As(err, &incompatible) {
		if !incompatible.ClientNewer {
			// The daemon is newer than this frontend, so replacing it would be a
			// downgrade; the fix is restarting this client from the current
			// binary. Report it without waiting for a daemon that will not appear.
			return nil, incompatible
		}
		// An upgrade left a daemon from an older build owning the workspace. It
		// may already be stepping aside under the restart contract, or have to be
		// signaled because it predates it; either way, wait for its lock before
		// starting the current build. Editors attached to the old process have to
		// restart either way, because their proxy is the old binary too.
		log.Printf("Replacing older workspace daemon (pid %d): %s; restart editors to reconnect", incompatible.DaemonPID, incompatible.Reason)
		if replaceErr := ReplaceIncompatible(ctx, root, incompatible); replaceErr != nil {
			return nil, errors.Join(incompatible, replaceErr)
		}
		if client, err := Dial(ctx, root); err == nil {
			return client, nil
		}
	} else if mismatch := new(RootMismatchError); errors.As(err, &mismatch) {
		return nil, mismatch
	} else if ownership, _, ownErr := acquireOwnershipPatiently(root); errors.Is(ownErr, ErrWorkspaceOwned) {
		client, dialErr := dialWithin(ctx, root, ownerBindGrace)
		if client != nil {
			return client, nil
		}
		var mismatch *RootMismatchError
		if errors.As(dialErr, &mismatch) {
			return nil, mismatch
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !socketExists(root) {
			pid, found := daemonProcessFor(root)
			if !found {
				return nil, &ProjectHeldError{Err: dialErr}
			}
			// A daemon whose socket file was removed stops when it next
			// checks the socket. Wait for its lock, then start a new one.
			log.Printf("The workspace daemon (pid %d) lost its socket file; waiting for it to stop", pid)
			waitForOwner = true
		}
		// The socket is there but not answering yet. A spawned daemon will lose
		// the ownership race, but the retry loop below still rides out a slow
		// startup and reports the log if the daemon never answers.
	} else if ownErr == nil {
		if err := ownership.Release(); err != nil {
			return nil, err
		}
	}

	// lockHeld is true while the spawned daemon has exited because the
	// workspace was owned, and the owner does not serve: a daemon that stops
	// holds its lock while it drains, after it closed its socket.
	lockHeld := waitForOwner
	var exited <-chan error
	if !waitForOwner {
		if exited, err = spawnDaemon(root); err != nil {
			return nil, err
		}
	}

	deadline := time.Now().Add(defaultStartTimeout)
	backoff := 5 * time.Millisecond
	respawns := 0
	var lastErr error
	for time.Now().Before(deadline) {
		client, err := Dial(ctx, root)
		if err == nil {
			return client, nil
		}
		if lockHeld && respawns < maxRespawns {
			if ownership, _, ownErr := AcquireOwnership(root); ownErr == nil {
				_ = ownership.Release()
				lockHeld = false
				respawns++
				if exited, err = spawnDaemon(root); err != nil {
					return nil, err
				}
			}
		}
		var mismatch *RootMismatchError
		if errors.As(err, &mismatch) {
			return nil, mismatch
		}
		// A newer build took the workspace while this one started; waiting
		// cannot make this build compatible with it.
		var newer *IncompatibleDaemonError
		if errors.As(err, &newer) && !newer.ClientNewer {
			return nil, newer
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		case exitErr := <-exited:
			// The spawned process ended, so polling longer cannot help;
			// only another daemon that won the start can answer now.
			exited = nil
			if client, err := Dial(ctx, root); err == nil {
				return client, nil
			}
			if exitErr != nil {
				return nil, &DaemonExitError{Err: exitErr}
			}
			// Status 0 at start means it found the workspace owned. When the
			// lock is free again, the owner held it only for a moment (a
			// cleanup, or `dexter stop` that checked for a daemon), or it
			// was a daemon that finished stopping, so start one again. The
			// polls go on checking the lock while the owner may still start
			// serving or stop.
			lockHeld = true
		}
		if backoff < 250*time.Millisecond {
			backoff *= 2
		}
	}
	hint := ""
	if endpoint, err := ResolveEndpoint(root); err == nil {
		hint = fmt.Sprintf(" (daemon log: %s)", endpoint.Log)
	}
	return nil, fmt.Errorf("daemon did not become ready%s: %w", hint, lastErr)
}

// maxRespawns bounds how often Ensure starts a daemon again after one exited
// because it found the workspace owned while nobody served it.
const maxRespawns = 2

// DaemonExitError is a daemon process that exited with a failure while it
// started. The end of the daemon log says why; ExplainStartupFailure adds it.
type DaemonExitError struct {
	Err error
}

func (e *DaemonExitError) Error() string {
	return fmt.Sprintf("the project's daemon exited while it started (%v); run `dexter log` to find its log", e.Err)
}

func (e *DaemonExitError) Unwrap() error { return e.Err }

// ProjectHeldError is a project whose ownership lock another dexter process
// holds, while no daemon process for it exists: usually `dexter init`, which
// builds the index without a daemon. `dexter stop --force` cannot stop it,
// because it finds daemons by their command line.
type ProjectHeldError struct {
	Err error
}

func (e *ProjectHeldError) Error() string {
	return "another dexter process, probably `dexter init`, holds this project; wait until it finishes, then run the command again"
}

func (e *ProjectHeldError) Unwrap() error { return e.Err }

// dialWithin polls for a daemon connection for up to grace. A nil client with a
// nil error is impossible: the last dial error is returned when the grace runs
// out.
func dialWithin(ctx context.Context, root string, grace time.Duration) (*Client, error) {
	deadline := time.Now().Add(grace)
	var lastErr error
	for {
		client, err := Dial(ctx, root)
		if err == nil {
			return client, nil
		}
		lastErr = err
		if !time.Now().Before(deadline) {
			return nil, lastErr
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// socketExists reports whether the workspace socket path is present. It is a
// hint, not a verdict: a socket may appear right after the check, so it decides
// how to report a slow owner, never whether the workspace is usable.
func socketExists(root string) bool {
	endpoint, err := ResolveEndpoint(root)
	if err != nil {
		return false
	}
	_, err = os.Stat(endpoint.Socket)
	return err == nil
}

// AcquireMaintenance obtains exclusive workspace ownership for an offline
// operation such as `dexter init`. An idle daemon is asked to exit; a daemon
// with another attached client refuses the request.
func AcquireMaintenance(ctx context.Context, root string) (*Ownership, Endpoint, error) {
	ownership, endpoint, err := AcquireOwnership(root)
	if err == nil || !errors.Is(err, ErrWorkspaceOwned) {
		return ownership, endpoint, err
	}
	client, dialErr := Dial(ctx, root)
	if dialErr != nil {
		var incompatible *IncompatibleDaemonError
		if errors.As(dialErr, &incompatible) && incompatible.ClientNewer {
			if err := ReplaceIncompatible(ctx, root, incompatible); err != nil {
				return nil, endpoint, err
			}
			return AcquireMaintenance(ctx, root)
		}
		// A daemon that answered with a refusal (another spelling of the
		// root, or a newer build) is not one that "does not answer".
		var mismatch *RootMismatchError
		if errors.As(dialErr, &mismatch) || errors.As(dialErr, &incompatible) {
			return nil, endpoint, dialErr
		}
		if pid, found := daemonProcessFor(root); found {
			return nil, endpoint, fmt.Errorf("the project's daemon (pid %d) does not answer (%v); run `dexter stop --force`, then run the command again", pid, dialErr)
		}
		return nil, endpoint, &ProjectHeldError{Err: dialErr}
	}
	// The daemon refuses a shutdown while other clients use it. Its errors
	// are text only, so the client count comes from its status first: only
	// that case is ErrWorkspaceOwned, and any other failure keeps its cause.
	if status, statusErr := client.DaemonStatus(ctx); statusErr == nil {
		if others := status.Clients - 1; others > 0 {
			_ = client.Close()
			return nil, endpoint, fmt.Errorf("%w: %s", ErrWorkspaceOwned, otherClientsMessage(others))
		}
	}
	callErr := client.Call(ctx, MethodShutdown, ShutdownParams{}, nil)
	_ = client.Close()
	if callErr != nil {
		return nil, endpoint, callErr
	}

	backoff := 5 * time.Millisecond
	for {
		ownership, endpoint, err = AcquireOwnership(root)
		if err == nil || !errors.Is(err, ErrWorkspaceOwned) {
			return ownership, endpoint, err
		}
		select {
		case <-ctx.Done():
			return nil, endpoint, ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 100*time.Millisecond {
			backoff *= 2
		}
	}
}

// readLoop demultiplexes the connection: notifications go to handlers, responses
// go to the caller waiting on their id. It is the only reader.
func (c *Client) readLoop() {
	defer close(c.readLoopDone)
	for {
		var env envelope
		if err := readJSONLine(c.reader, &env); err != nil {
			c.readLoopErr.Store(err)
			c.failPending(err)
			return
		}
		if env.Method != "" && env.ID == 0 {
			c.dispatch(env.Method, env.Params)
			continue
		}
		c.pendingMu.Lock()
		ch, ok := c.pending[env.ID]
		if ok {
			delete(c.pending, env.ID)
		}
		c.pendingMu.Unlock()
		if ok {
			ch <- response{ID: env.ID, Result: env.Result, Error: env.Error}
		}
	}
}

func (c *Client) failPending(err error) {
	c.pendingMu.Lock()
	pending := c.pending
	c.pending = make(map[uint64]chan response)
	c.pendingMu.Unlock()
	for _, ch := range pending {
		ch <- response{Error: err.Error()}
	}
}

func (c *Client) dispatch(method string, params json.RawMessage) {
	c.notifyMu.RLock()
	registered := c.handlers[method]
	handlers := make([]func(json.RawMessage), 0, len(registered))
	for _, h := range registered {
		handlers = append(handlers, h)
	}
	c.notifyMu.RUnlock()
	for _, h := range handlers {
		h(params)
	}
}

// OnNotify registers a handler for one server-initiated method and returns a
// func that removes it. Handlers run on the reader goroutine, so they must not
// block; copy what they need and hand it to another goroutine. Several handlers
// may share one method; their relative order is unspecified.
func (c *Client) OnNotify(method string, h func(json.RawMessage)) func() {
	id := c.notifySeq.Add(1)
	c.notifyMu.Lock()
	if c.handlers[method] == nil {
		c.handlers[method] = make(map[uint64]func(json.RawMessage))
	}
	c.handlers[method][id] = h
	c.notifyMu.Unlock()
	return func() {
		c.notifyMu.Lock()
		defer c.notifyMu.Unlock()
		delete(c.handlers[method], id)
	}
}

// Call invokes one versioned daemon control method. Concurrent calls are
// supported; each waits only on its own response.
func (c *Client) Call(ctx context.Context, method string, params, result any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	id := c.nextID.Add(1)
	ch := make(chan response, 1)
	c.pendingMu.Lock()
	if c.pending == nil {
		c.pendingMu.Unlock()
		return errors.New("daemon connection is closed")
	}
	c.pending[id] = ch
	c.pendingMu.Unlock()

	c.writeMu.Lock()
	writeErr := writeJSONLine(c.conn, request{ID: id, Method: method, Params: raw})
	c.writeMu.Unlock()
	if writeErr != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return writeErr
	}

	select {
	case res := <-ch:
		if res.Error != "" {
			return errors.New(res.Error)
		}
		if result == nil || len(res.Result) == 0 {
			return nil
		}
		return json.Unmarshal(res.Result, result)
	case <-c.readLoopDone:
		return c.readError()
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		// Tell the daemon, so the request stops waiting and frees its slot.
		// Best effort: a connection that cannot take it is ending anyway.
		if cancelParams, err := json.Marshal(CancelParams{ID: id}); err == nil {
			c.writeMu.Lock()
			_ = writeJSONLine(c.conn, request{Method: MethodCancel, Params: cancelParams})
			c.writeMu.Unlock()
		}
		return ctx.Err()
	}
}

func (c *Client) readError() error {
	if v := c.readLoopErr.Load(); v != nil {
		if err, ok := v.(error); ok && !errors.Is(err, io.EOF) {
			return fmt.Errorf("daemon connection closed: %w", err)
		}
	}
	return errors.New("daemon connection closed")
}

// Watch subscribes to coalesced index mutations over the control connection and
// reports them to onChange until the returned cancel runs or the connection
// ends. Frontends use this instead of watching the workspace themselves.
func (c *Client) Watch(ctx context.Context, buffer int, onChange func(Changed)) (func(), error) {
	var subMu sync.Mutex
	subscription := ""
	remove := c.OnNotify(NotificationChanged, func(raw json.RawMessage) {
		var change Changed
		if err := json.Unmarshal(raw, &change); err != nil {
			return
		}
		subMu.Lock()
		want := subscription
		subMu.Unlock()
		if want != "" && change.Subscription != want {
			return
		}
		onChange(change)
	})

	var res Subscription
	if err := c.Call(ctx, MethodWatch, WatchParams{Buffer: buffer}, &res); err != nil {
		remove()
		return nil, err
	}
	subMu.Lock()
	subscription = res.ID
	subMu.Unlock()

	return func() {
		remove()
		// Detach even if the caller's context is already done; the daemon
		// cleans up on disconnect anyway, so this is best effort and short.
		detachCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = c.Call(detachCtx, MethodUnwatch, res, nil)
	}, nil
}

// DaemonStatus reports the daemon's own state.
func (c *Client) DaemonStatus(ctx context.Context) (Status, error) {
	var status Status
	err := c.Call(ctx, MethodStatus, struct{}{}, &status)
	return status, err
}

// WorkspaceStatus reports readiness and index size, optionally waiting up to
// waitReadyMs for the initial reconciliation.
func (c *Client) WorkspaceStatus(ctx context.Context, waitReadyMs int) (WorkspaceStatus, error) {
	var status WorkspaceStatus
	err := c.Call(ctx, MethodWorkspaceStatus, StatusParams{WaitReadyMs: waitReadyMs}, &status)
	return status, err
}

// Done is closed when the connection ends, for example because the daemon
// exited. A long-lived frontend uses it to know that it must connect again.
func (c *Client) Done() <-chan struct{} { return c.readLoopDone }

// Close closes the control connection.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		c.closeErr = c.conn.Close()
	})
	<-c.readLoopDone
	return c.closeErr
}

// OpenLSP opens a raw LSP stream after the daemon handshake. The returned
// session id identifies this editor session to the daemon; pass it to another
// frontend that should see these unsaved buffers.
func OpenLSP(ctx context.Context, root string) (conn net.Conn, reader *bufio.Reader, sessionID string, err error) {
	conn, reader, hello, err := dialKind(ctx, root, kindLSP, "")
	return conn, reader, hello.Session, err
}

// IncompatibleDaemonError reports a daemon this build cannot share a workspace
// with, because the contract version differs. The direction matters:
// when this build is newer the daemon has to step aside (it may already be
// doing so under the restart contract, or its pid can be signaled when it
// predates the contract); when the daemon is newer, the frontend is the one
// that needs upgrading.
type IncompatibleDaemonError struct {
	Reason         string
	DaemonContract int
	DaemonPID      int
	// ClientNewer is true when this build is newer than the daemon.
	ClientNewer bool
	// Exiting is true when the daemon understood the restart contract and is
	// shutting itself down, so the frontend only has to wait for its lock.
	Exiting bool
}

// RootMismatchError reports that one physical workspace is already indexed
// through another path spelling. Mixing spellings would corrupt path-keyed LSP
// answers, so the frontend must use the daemon root or stop it first.
type RootMismatchError struct {
	Requested string
	Daemon    string
}

func (e *RootMismatchError) Error() string {
	return fmt.Sprintf("this project is served as %s, not %s; pass --root %s, or run `dexter stop --root %s`", e.Daemon, e.Requested, e.Daemon, e.Daemon)
}

// Error does not use Reason: the daemon wrote it, and an older daemon writes
// contract numbers that do not help the user.
func (e *IncompatibleDaemonError) Error() string {
	pid := ""
	if e.DaemonPID > 0 {
		pid = fmt.Sprintf(" (pid %d)", e.DaemonPID)
	}
	if !e.ClientNewer {
		return fmt.Sprintf("a newer Dexter daemon%s serves this project; this dexter (%s) is older. Use the newer binary (check `which dexter`)", pid, version.Version)
	}
	if e.Exiting {
		return fmt.Sprintf("an older Dexter daemon%s is stopping to make room for this dexter (%s)", pid, version.Version)
	}
	return fmt.Sprintf("an older Dexter daemon%s serves this project; run `dexter stop --force` to replace it", pid)
}

// incompatibleDaemonError builds the typed mismatch and its direction.
func incompatibleDaemonError(res helloResponse) *IncompatibleDaemonError {
	return &IncompatibleDaemonError{
		Reason:         res.Error,
		DaemonContract: res.Contract,
		DaemonPID:      res.PID,
		ClientNewer:    ContractVersion > res.Contract,
		Exiting:        res.Exiting,
	}
}

func dialKind(ctx context.Context, root, kind, session string) (net.Conn, *bufio.Reader, helloResponse, error) {
	return dialKindTimeout(ctx, root, kind, session, clientHandshakeTimeout)
}

// dialKindTimeout is dialKind with a caller-chosen handshake deadline, for
// callers that must not stall on a wedged socket.
func dialKindTimeout(ctx context.Context, root, kind, session string, timeout time.Duration) (net.Conn, *bufio.Reader, helloResponse, error) {
	var none helloResponse
	ep, err := ResolveEndpoint(root)
	if err != nil {
		return nil, nil, none, err
	}
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "unix", ep.Socket)
	if err != nil {
		return nil, nil, none, err
	}
	reader := bufio.NewReader(conn)
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stopCancel()
	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		_ = conn.Close()
		return nil, nil, none, err
	}
	if err := writeJSONLine(conn, hello{Contract: ContractVersion, Kind: kind, Root: ep.Root, Identity: ep.Identity, Session: session}); err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, nil, none, ctx.Err()
		}
		return nil, nil, none, err
	}
	var res helloResponse
	if err := readJSONLine(reader, &res); err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, nil, none, ctx.Err()
		}
		return nil, nil, none, err
	}
	if !stopCancel() || ctx.Err() != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, nil, none, ctx.Err()
		}
		return nil, nil, none, context.Canceled
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, nil, none, err
	}
	if !res.OK {
		_ = conn.Close()
		if res.Root != "" && res.Root != ep.Root {
			return nil, nil, none, &RootMismatchError{Requested: ep.Root, Daemon: res.Root}
		}
		if res.Incompatible || res.Contract != ContractVersion {
			return nil, nil, none, incompatibleDaemonError(res)
		}
		return nil, nil, none, errors.New(res.Error)
	}
	if res.Contract != ContractVersion {
		// A daemon that predates the version checks answered anyway; it is
		// still a build this one cannot share a workspace with.
		_ = conn.Close()
		return nil, nil, none, incompatibleDaemonError(res)
	}
	return conn, reader, res, nil
}

// parseDaemonPids finds the workspace daemons in `ps -A -o uid=,pid=,args=`
// output. A daemon's command line ends with "daemon <root>", which is specific
// enough to locate a process whose handshake could not carry a pid; a lookup or
// lsp invocation never ends that way. Only this user's processes are eligible,
// so a shared machine cannot make dexter signal someone else's daemon. More
// than one can match: a daemon whose lock file was removed keeps running next to
// the one that took the new lock until it notices.
func parseDaemonPids(psOutput, root string) []int {
	suffix := "daemon " + root
	uid := strconv.Itoa(os.Getuid())
	var pids []int
	for _, line := range strings.Split(psOutput, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasSuffix(line, suffix) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != uid {
			continue
		}
		pid, err := strconv.Atoi(fields[1])
		if err != nil || pid == os.Getpid() {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

// daemonProcessFor is findDaemonProcess; a test replaces it.
var daemonProcessFor = findDaemonProcess

// findDaemonProcess reports the first daemon process for root.
func findDaemonProcess(root string) (int, bool) {
	pids := findDaemonProcesses(root)
	if len(pids) == 0 {
		return 0, false
	}
	return pids[0], true
}

// FindDaemonProcess reports the pid of the daemon serving root, located by
// command line. It is diagnostic; StopForced is the action.
func FindDaemonProcess(root string) (int, bool) { return findDaemonProcess(root) }

// ProcessAlive reports whether pid still names a live process. CLI shutdown
// waits use it because the daemon closes its socket before it finishes draining.
func ProcessAlive(pid int) bool { return processAlive(pid) }

// StopForced terminates every workspace daemon process for root without a
// protocol handshake. It is the recovery path for a wedged daemon, for two
// daemons that serve one root after its lock file was removed, and the only
// path that works when a daemon from another build predates every
// pid-carrying refusal. It reports whether a matching process was found.
func StopForced(ctx context.Context, root string) (bool, error) {
	pids, err := StopForcedPIDs(ctx, root)
	return len(pids) > 0, err
}

// StopForcedPIDs is StopForced, and returns the pids of the processes it
// stopped.
func StopForcedPIDs(ctx context.Context, root string) ([]int, error) {
	pids := findDaemonProcesses(root)
	if len(pids) == 0 {
		return nil, nil
	}
	errs := make([]error, len(pids))
	var wg sync.WaitGroup
	for i, pid := range pids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = stopPid(ctx, root, pid, signalGrace)
		}()
	}
	wg.Wait()
	return pids, errors.Join(errs...)
}

// signalGrace is how long an explicitly forced stop waits for a daemon to exit
// before killing it. A variable so tests can shrink it.
var signalGrace = 5 * time.Second

// replacementGrace is the same wait for the automatic replacement path, where
// the older daemon may be draining a long index pass it started. It is much
// longer than an explicit force: an automatic swap must never cost a healthy
// daemon work it was legitimately finishing, while `dexter stop --force` is the
// user saying they want it gone now.
var replacementGrace = 30 * time.Second

func stopPid(ctx context.Context, root string, pid int, grace time.Duration) error {
	if !processAlive(pid) {
		return nil
	}
	if err := terminatePlatformProcess(pid); err != nil {
		return fmt.Errorf("stop daemon pid %d: %w", pid, err)
	}
	if err := waitForProcessExit(ctx, pid, grace); err == nil {
		return nil
	}
	log.Printf("Daemon pid %d did not exit after SIGTERM; killing it", pid)
	if err := killPlatformProcess(pid); err != nil {
		return fmt.Errorf("kill daemon pid %d: %w", pid, err)
	}
	if err := waitForProcessExit(ctx, pid, grace); err == nil {
		return nil
	}
	// A zombie whose parent is not reaping reports as alive but cannot hold the
	// workspace lock, which the kernel releases at process exit.
	if ownership, _, ownErr := AcquireOwnership(root); ownErr == nil {
		return ownership.Release()
	}
	return fmt.Errorf("daemon pid %d did not exit; it may be wedged", pid)
}

// waitForProcessExit polls until the process itself is gone. The workspace lock
// is not a substitute: a process that never held it (or whose lock file was
// removed) would make a lock-based wait report success while the process lives.
func waitForProcessExit(ctx context.Context, pid int, grace time.Duration) error {
	deadline := time.Now().Add(grace)
	for {
		if !processAlive(pid) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("process %d is still running", pid)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// waitForWorkspaceFree waits until a compatible daemon serves the workspace or
// the ownership lock is released, so a caller can start the current build.
func waitForWorkspaceFree(ctx context.Context, root string, grace time.Duration) error {
	deadline := time.Now().Add(grace)
	for {
		if client, err := Dial(ctx, root); err == nil {
			_ = client.Close()
			return nil // a compatible daemon is already serving
		}
		ownership, _, ownErr := AcquireOwnership(root)
		if ownErr == nil {
			return ownership.Release() // the workspace lock is free
		}
		if !errors.Is(ownErr, ErrWorkspaceOwned) {
			return fmt.Errorf("waiting for workspace %s to be free: %w", root, ownErr)
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("workspace %s is still owned; its daemon may be wedged", root)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// ReplaceIncompatible clears a daemon this build cannot share the workspace
// with. A daemon that understands the restart contract is already shutting
// itself down and only has to be waited out; one that predates the contract is
// signaled by the pid its refusal carried, or located by command line when the
// refusal predates the pid too. Either way it returns once the workspace
// ownership lock is free, so the caller can start the current build.
func ReplaceIncompatible(ctx context.Context, root string, e *IncompatibleDaemonError) error {
	if e == nil {
		return errors.New("no daemon to replace")
	}
	if !e.Exiting {
		pid := e.DaemonPID
		if pid <= 0 {
			found, ok := findDaemonProcess(root)
			if !ok {
				return fmt.Errorf("no daemon from another build reports a pid or matches `dexter daemon %s`; it will be replaced on its next idle exit", root)
			}
			pid = found
		}
		// Last-moment check: a compatible daemon answering now means the one we
		// were about to signal is gone or superseded, and killing on stale
		// information is the one way this path could hurt a healthy workspace.
		// A short deadline keeps a wedged socket from stalling the replacement.
		if conn, _, _, err := dialKindTimeout(ctx, root, kindControl, "", 2*time.Second); err == nil {
			_ = conn.Close()
			return nil
		}
		return stopPid(ctx, root, pid, replacementGrace)
	}
	if e.DaemonPID > 0 {
		if err := waitForWorkspaceFree(ctx, root, replacementGrace); err == nil {
			return nil
		}
		// The contract said it was exiting; it is not. Escalate.
		log.Printf("Daemon pid %d did not finish exiting; killing it", e.DaemonPID)
		if err := killPlatformProcess(e.DaemonPID); err != nil {
			return fmt.Errorf("kill daemon pid %d: %w", e.DaemonPID, err)
		}
	}
	return waitForWorkspaceFree(ctx, root, replacementGrace)
}

// spawnDaemon starts the detached workspace daemon. The channel receives the
// result of the process when it exits; a nil channel never does. It is a
// variable so tests can exercise Ensure's replacement decision without
// launching a process.
var spawnDaemon = spawn

func spawn(root string) (<-chan error, error) {
	ep, err := ResolveEndpoint(root)
	if err != nil {
		return nil, err
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// The log is append-only across daemon runs; a debug-heavy editor can make
	// it grow for as long as the workspace lives, so truncate it when it gets
	// past a size a human would still read. The current run starts clean.
	if info, statErr := os.Stat(ep.Log); statErr == nil && info.Size() > maxDaemonLogBytes {
		_ = os.Truncate(ep.Log, 0)
	}
	logFile, err := os.OpenFile(ep.Log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open daemon log: %w", err)
	}
	cmd := exec.Command(executable, "daemon", ep.Root)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	// Run from the workspace, not from whatever directory the frontend happened
	// to be in: version-manager and stdlib detection resolve the active Elixir
	// from the project, and an editor often spawns us from /.
	cmd.Dir = ep.Root
	configureDetachedProcess(&cmd.SysProcAttr)
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("start workspace daemon: %w", err)
	}
	_ = logFile.Close()
	// Reap the child if it exits while this frontend is still alive — the loser
	// of a startup race does exactly that, and an editor can live for hours.
	// The daemon normally outlives this process and is reparented when it exits.
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	return exited, nil
}

// ProxyLSP connects stdio to a daemon-hosted LSP session. When the session
// cannot start, the editor must not see only a process that exits: ProxyLSP
// answers its initialize request with the explanation and returns an
// *LSPStartupError. When the daemon stops during the session, ProxyLSP
// reaches a daemon again, starting one when necessary, and rebuilds the
// session there; when it cannot, it tells the editor why and returns an
// *LSPConnectionLostError.
//
// Each file goes to the daemon of its own project, so a session that starts
// above several clones and worktrees is served from the right checkout. A
// root that only holds other projects (store.IsProjectContainer) gets no
// daemon of its own: ProxyLSP answers initialize itself and starts the
// daemon of each project when a file of it comes.
func ProxyLSP(ctx context.Context, root string, in io.Reader, out io.Writer) error {
	dial := func(ctx context.Context, root string) (net.Conn, *bufio.Reader, error) {
		return connectFrontend(ctx, root, kindLSP, "")
	}
	if store.IsProjectContainer(root) {
		log.Printf("LSP proxy: %s only holds other projects; each file goes to the workspace daemon of its own project", root)
		return newLSPProxy(ctx, root, true, in, out, dial).run(nil, nil)
	}
	conn, reader, err := connectFrontend(ctx, root, kindLSP, "")
	if err != nil {
		return failLSPStartup(ctx, root, err, in, out)
	}
	return newLSPProxy(ctx, root, false, in, out, dial).run(conn, reader)
}

// ProxyFrontend connects stdio to a daemon-hosted protocol adapter without
// decoding or re-encoding messages after the handshake, so the daemon hop costs
// a copy rather than a parse. session names an editor session the adapter should
// share overlays with; empty means headless.
func ProxyFrontend(ctx context.Context, root, kind, session string, in io.Reader, out io.Writer) error {
	conn, reader, err := connectFrontend(ctx, root, kind, session)
	if err != nil {
		return err
	}
	return pipeFrontend(conn, reader, in, out)
}

// connectFrontend starts the daemon when necessary and opens one frontend
// stream to it.
func connectFrontend(ctx context.Context, root, kind, session string) (net.Conn, *bufio.Reader, error) {
	// A control connection starts the daemon and verifies it is accepting.
	// Closing it before opening the frontend stream is safe because the
	// daemon's idle timeout is not zero.
	client, err := Ensure(ctx, root)
	if err != nil {
		return nil, nil, err
	}
	_ = client.Close()

	conn, reader, _, err := dialKind(ctx, root, kind, session)
	if err != nil {
		return nil, nil, err
	}
	return conn, reader, nil
}

// pipeFrontend copies bytes both ways until the daemon side ends, and closes
// the connection.
func pipeFrontend(conn net.Conn, reader *bufio.Reader, in io.Reader, out io.Writer) error {
	defer func() { _ = conn.Close() }()

	type closeWriter interface{ CloseWrite() error }
	writeDone := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(conn, in)
		if cw, ok := conn.(closeWriter); ok {
			_ = cw.CloseWrite()
		}
		writeDone <- copyErr
	}()
	_, readErr := io.Copy(out, reader)
	if readErr != nil {
		return readErr
	}
	select {
	case err := <-writeDone:
		return err
	default:
		return nil
	}
}
