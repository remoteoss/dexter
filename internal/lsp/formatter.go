package lsp

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.lsp.dev/protocol"

	"github.com/remoteoss/dexter/internal/notify"
)

//go:embed beam_server.exs
var beamServerScript string

const (
	// How long to wait for the persistent BEAM to become ready before
	// falling back to mix format on a given request.
	beamWaitTimeout = 5 * time.Second
	// How long a not-ready BEAM process is allowed to live before being
	// killed and restarted. Also used as the hard cap inside the startup
	// goroutine to prevent leaked goroutines.
	beamStuckTimeout = 30 * time.Second

	// Service tags for the BEAM server protocol
	serviceFormatter byte = 0x00
	serviceCodeIntel byte = 0x01

	// Frame types for the multiplexed BEAM protocol
	frameRequest      byte = 0x00
	frameResponse     byte = 0x01
	frameNotification byte = 0x02
	frameReady        byte = 0x03

	formatterOpFormat byte = 0x00

	codeIntelOpErlangSource   byte = 0x00
	codeIntelOpErlangDocs     byte = 0x01
	codeIntelOpWarmOTPModules byte = 0x02
	codeIntelOpErlangExports  byte = 0x03
	codeIntelOpRuntimeInfo    byte = 0x04

	beamNotificationOTPModulesReady  byte = 0x00
	beamNotificationOTPModulesFailed byte = 0x01
)

type beamProcess struct {
	cmd                   *commandHandle
	stdin                 io.WriteCloser
	stdout                io.ReadCloser
	stderr                *stderrCapture // rolling stderr capture for crash diagnostics
	writeMu               sync.Mutex
	pendingMu             sync.Mutex
	pending               map[uint32]chan beamResponse
	nextReqID             uint32
	formatterConfigMu     sync.Mutex
	formatterConfigStamps map[string]fileStamp
	startedAt             time.Time     // when the process was launched
	ready                 chan struct{} // closed when the BEAM has sent the ready signal
	startErr              error         // non-nil if startup failed; set before ready is closed
	startOnce             sync.Once
	closed                chan struct{} // closed by Close(); makes alive() return false immediately
	notify                func(beamNotification)
}

type beamResponse struct {
	status  byte
	payload []byte
	err     error
}

type beamNotification struct {
	op      byte
	payload []byte
}

type stderrCapture struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newStderrCapture() *stderrCapture {
	return &stderrCapture{max: 4096}
}

func (c *stderrCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.buf = append(c.buf, p...)
	if len(c.buf) > c.max {
		c.buf = append([]byte(nil), c.buf[len(c.buf)-c.max:]...)
	}
	return len(p), nil
}

func (c *stderrCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(append([]byte(nil), c.buf...))
}

func (c *stderrCapture) Tail(n int) string {
	c.mu.Lock()
	defer c.mu.Unlock()

	b := c.buf
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(append([]byte(nil), b...))
}

type fileStamp struct {
	exists bool
	mtime  int64
	size   int64
}

func statFileStamp(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{exists: true, mtime: info.ModTime().UnixNano(), size: info.Size()}
}

// commandHandle wraps the process so we can check liveness.
type commandHandle struct {
	process *os.Process
	done    chan struct{}
}

func (bp *beamProcess) alive() bool {
	select {
	case <-bp.cmd.done:
		return false
	case <-bp.closed:
		return false
	default:
		return true
	}
}

// recentStderr returns the tail of the captured stderr buffer (up to 512 bytes)
// for inclusion in error messages when the BEAM process crashes.
func (bp *beamProcess) recentStderr() string {
	if bp.stderr == nil {
		return ""
	}
	return strings.TrimSpace(bp.stderr.Tail(512))
}

// wrapError annotates a read/write error with recent stderr output if the
// BEAM process has died, making crash diagnostics visible in log messages.
func (bp *beamProcess) wrapError(err error) error {
	if err == nil {
		return nil
	}
	if !bp.alive() {
		if stderr := bp.recentStderr(); stderr != "" {
			return fmt.Errorf("%w\nBEAM stderr:\n%s", err, stderr)
		}
	}
	return err
}

func (bp *beamProcess) formatterConfigChanged(formatterExs string) bool {
	stamp := statFileStamp(formatterExs)

	bp.formatterConfigMu.Lock()
	defer bp.formatterConfigMu.Unlock()

	if bp.formatterConfigStamps == nil {
		bp.formatterConfigStamps = make(map[string]fileStamp)
	}
	prev, ok := bp.formatterConfigStamps[formatterExs]
	if ok && prev != stamp {
		return true
	}
	bp.formatterConfigStamps[formatterExs] = stamp
	return false
}

// Ready blocks until the process has finished startup. Returns startErr if
// the BEAM failed to initialize, or ctx.Err() if the caller gives up first.
func (bp *beamProcess) Ready(ctx context.Context) error {
	select {
	case <-bp.ready:
		return bp.startErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (bp *beamProcess) finishStartup(err error) {
	bp.startOnce.Do(func() {
		bp.startErr = err
		close(bp.ready)
	})
}

func (bp *beamProcess) addPending() (uint32, chan beamResponse) {
	bp.pendingMu.Lock()
	defer bp.pendingMu.Unlock()

	bp.nextReqID++
	reqID := bp.nextReqID
	respCh := make(chan beamResponse, 1)
	if bp.pending == nil {
		bp.pending = make(map[uint32]chan beamResponse)
	}
	bp.pending[reqID] = respCh
	return reqID, respCh
}

func (bp *beamProcess) removePending(reqID uint32) chan beamResponse {
	bp.pendingMu.Lock()
	defer bp.pendingMu.Unlock()

	respCh := bp.pending[reqID]
	delete(bp.pending, reqID)
	return respCh
}

func (bp *beamProcess) failPending(err error) {
	err = bp.wrapError(err)

	bp.pendingMu.Lock()
	pending := bp.pending
	bp.pending = make(map[uint32]chan beamResponse)
	bp.pendingMu.Unlock()

	for _, respCh := range pending {
		respCh <- beamResponse{err: err}
	}
}

func readByte(r io.Reader) (byte, error) {
	var value [1]byte
	if _, err := io.ReadFull(r, value[:]); err != nil {
		return 0, err
	}
	return value[0], nil
}

func readUint32(r io.Reader) (uint32, error) {
	var value uint32
	if err := binary.Read(r, binary.BigEndian, &value); err != nil {
		return 0, err
	}
	return value, nil
}

func readPayload(r io.Reader, size uint32) ([]byte, error) {
	buf := make([]byte, size)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func readStatusPayload(r io.Reader) (byte, []byte, error) {
	status, err := readByte(r)
	if err != nil {
		return 0, nil, err
	}
	size, err := readUint32(r)
	if err != nil {
		return 0, nil, err
	}
	payload, err := readPayload(r, size)
	if err != nil {
		return 0, nil, err
	}
	return status, payload, nil
}

func (bp *beamProcess) readLoop() {
	// A panic here would stop the daemon. The BEAM process is a helper:
	// failing its startup and its open requests leaves a formatter that is
	// started again on the next request.
	defer func() {
		if value := recover(); value != nil {
			log.Printf("Error: panic in the BEAM read loop: %v\n%s", value, debug.Stack())
			err := fmt.Errorf("BEAM read loop: internal error: %v", value)
			bp.finishStartup(err)
			bp.failPending(err)
			if bp.cmd != nil && bp.cmd.process != nil {
				_ = bp.cmd.process.Kill()
			}
		}
	}()
	for {
		frameType, err := readByte(bp.stdout)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) {
				err = fmt.Errorf("read frame type: %w", err)
			}
			bp.finishStartup(fmt.Errorf("BEAM read loop: %w", err))
			bp.failPending(err)
			return
		}

		switch frameType {
		case frameReady:
			status, payload, err := readStatusPayload(bp.stdout)
			if err != nil {
				startErr := fmt.Errorf("read ready frame: %w", err)
				bp.finishStartup(startErr)
				bp.failPending(startErr)
				return
			}
			if status != 0 {
				msg := "BEAM failed to initialize"
				if len(payload) > 0 {
					msg = fmt.Sprintf("%s: %s", msg, strings.TrimSpace(string(payload)))
				}
				startErr := errors.New(msg)
				bp.finishStartup(startErr)
				bp.failPending(startErr)
				return
			}
			log.Printf("BEAM: started persistent process (pid %d)", bp.cmd.process.Pid)
			bp.finishStartup(nil)

		case frameResponse:
			reqID, err := readUint32(bp.stdout)
			if err != nil {
				respErr := fmt.Errorf("read response request id: %w", err)
				bp.finishStartup(respErr)
				bp.failPending(respErr)
				return
			}
			status, payload, err := readStatusPayload(bp.stdout)
			if err != nil {
				respErr := fmt.Errorf("read response payload: %w", err)
				bp.finishStartup(respErr)
				bp.failPending(respErr)
				return
			}
			if respCh := bp.removePending(reqID); respCh != nil {
				respCh <- beamResponse{status: status, payload: payload}
			}

		case frameNotification:
			op, err := readByte(bp.stdout)
			if err != nil {
				notifErr := fmt.Errorf("read notification op: %w", err)
				bp.finishStartup(notifErr)
				bp.failPending(notifErr)
				return
			}
			size, err := readUint32(bp.stdout)
			if err != nil {
				notifErr := fmt.Errorf("read notification payload length: %w", err)
				bp.finishStartup(notifErr)
				bp.failPending(notifErr)
				return
			}
			payload, err := readPayload(bp.stdout, size)
			if err != nil {
				notifErr := fmt.Errorf("read notification payload: %w", err)
				bp.finishStartup(notifErr)
				bp.failPending(notifErr)
				return
			}
			if bp.notify != nil {
				bp.notify(beamNotification{op: op, payload: payload})
			}

		default:
			protocolErr := fmt.Errorf("unexpected BEAM frame type: %d", frameType)
			bp.finishStartup(protocolErr)
			bp.failPending(protocolErr)
			return
		}
	}
}

// doRequest sends a framed request to the BEAM and waits for the matching
// response. The permanent read loop demultiplexes responses by request ID and
// routes notifications to the cache layer.
func (bp *beamProcess) doRequest(ctx context.Context, service, op byte, payload []byte, handleResp func(status byte, payload []byte) error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	reqID, respCh := bp.addPending()

	bp.writeMu.Lock()
	if ctx.Err() != nil {
		bp.writeMu.Unlock()
		bp.removePending(reqID)
		return ctx.Err()
	}
	if !bp.alive() {
		bp.writeMu.Unlock()
		bp.removePending(reqID)
		return bp.wrapError(fmt.Errorf("BEAM process is not alive"))
	}

	var frame bytes.Buffer
	frame.WriteByte(frameRequest)
	_ = binary.Write(&frame, binary.BigEndian, reqID)
	frame.WriteByte(service)
	frame.WriteByte(op)
	_ = binary.Write(&frame, binary.BigEndian, uint32(len(payload)))
	frame.Write(payload)

	_, err := bp.stdin.Write(frame.Bytes())
	bp.writeMu.Unlock()
	if err != nil {
		bp.removePending(reqID)
		return bp.wrapError(fmt.Errorf("write request: %w", err))
	}

	select {
	case resp := <-respCh:
		if resp.err != nil {
			return resp.err
		}
		return handleResp(resp.status, resp.payload)
	case <-ctx.Done():
		bp.removePending(reqID)
		return ctx.Err()
	case <-bp.closed:
		bp.removePending(reqID)
		return bp.wrapError(fmt.Errorf("BEAM process closed"))
	}
}

// Format sends a format request to the BEAM process. The formatterExs path
// tells the BEAM which .formatter.exs config to use (starting a new formatter
// child if needed).
func (bp *beamProcess) Format(ctx context.Context, content, filename, formatterExs string) (string, error) {
	var result string
	configPathBytes := []byte(formatterExs)
	filenameBytes := []byte(filename)
	contentBytes := []byte(content)
	var payload bytes.Buffer
	_ = binary.Write(&payload, binary.BigEndian, uint16(len(configPathBytes)))
	payload.Write(configPathBytes)
	_ = binary.Write(&payload, binary.BigEndian, uint16(len(filenameBytes)))
	payload.Write(filenameBytes)
	_ = binary.Write(&payload, binary.BigEndian, uint32(len(contentBytes)))
	payload.Write(contentBytes)

	err := bp.doRequest(ctx, serviceFormatter, formatterOpFormat, payload.Bytes(), func(status byte, payload []byte) error {
		if status != 0 {
			return &FormatError{Message: string(payload)}
		}
		result = string(payload)
		return nil
	})
	return result, err
}

// ErlangSourceResult holds the resolved source location for an Erlang function.
type ErlangSourceResult struct {
	File string
	Line int
}

// ErlangSource asks the BEAM's CodeIntel service to resolve an Erlang module/function
// to its source file and line number.
func (bp *beamProcess) ErlangSource(ctx context.Context, module, function string, arity int) (*ErlangSourceResult, error) {
	var result *ErlangSourceResult
	arityByte := byte(255)
	if arity >= 0 && arity < 255 {
		arityByte = byte(arity)
	}

	var payload bytes.Buffer
	_ = binary.Write(&payload, binary.BigEndian, uint16(len(module)))
	payload.WriteString(module)
	_ = binary.Write(&payload, binary.BigEndian, uint16(len(function)))
	payload.WriteString(function)
	payload.WriteByte(arityByte)

	err := bp.doRequest(ctx, serviceCodeIntel, codeIntelOpErlangSource, payload.Bytes(), func(status byte, payload []byte) error {
		reader := bytes.NewReader(payload)
		var fileLen uint16
		if err := binary.Read(reader, binary.BigEndian, &fileLen); err != nil {
			return fmt.Errorf("read file length: %w", err)
		}
		fileBuf := make([]byte, fileLen)
		if _, err := io.ReadFull(reader, fileBuf); err != nil {
			return fmt.Errorf("read file: %w", err)
		}
		var line uint32
		if err := binary.Read(reader, binary.BigEndian, &line); err != nil {
			return fmt.Errorf("read line: %w", err)
		}
		if status != 0 {
			return fmt.Errorf("erlang source not found")
		}
		result = &ErlangSourceResult{File: string(fileBuf), Line: int(line)}
		return nil
	})
	return result, err
}

// ErlangDocs asks the BEAM's CodeIntel service for the documentation of an
// Erlang module or function. Returns pre-formatted markdown, or empty string
// if no docs are available (e.g. OTP < 24 or undocumented function).
func (bp *beamProcess) ErlangDocs(ctx context.Context, module, function string, arity int) (string, error) {
	var doc string
	arityByte := byte(255)
	if arity >= 0 && arity < 255 {
		arityByte = byte(arity)
	}

	var payload bytes.Buffer
	_ = binary.Write(&payload, binary.BigEndian, uint16(len(module)))
	payload.WriteString(module)
	_ = binary.Write(&payload, binary.BigEndian, uint16(len(function)))
	payload.WriteString(function)
	payload.WriteByte(arityByte)

	err := bp.doRequest(ctx, serviceCodeIntel, codeIntelOpErlangDocs, payload.Bytes(), func(status byte, payload []byte) error {
		reader := bytes.NewReader(payload)
		var docLen uint32
		if err := binary.Read(reader, binary.BigEndian, &docLen); err != nil {
			return fmt.Errorf("read doc length: %w", err)
		}
		docBuf := make([]byte, docLen)
		if _, err := io.ReadFull(reader, docBuf); err != nil {
			return fmt.Errorf("read doc: %w", err)
		}
		if status == 0 {
			doc = string(docBuf)
		}
		return nil
	})
	return doc, err
}

// ErlangExport represents a single exported function from an Erlang module.
type ErlangExport struct {
	Function string
	Arity    int
	Params   string
}

// ErlangRuntimeInfo identifies the BEAM runtime backing a process.
type ErlangRuntimeInfo struct {
	OTPRelease  string
	CodeRootDir string
}

// ErlangRuntimeInfo asks the BEAM's CodeIntel service for a stable runtime
// fingerprint. This lets the LSP share OTP completion caches across build
// roots that resolve to the same OTP install.
func (bp *beamProcess) ErlangRuntimeInfo(ctx context.Context) (*ErlangRuntimeInfo, error) {
	var info *ErlangRuntimeInfo
	err := bp.doRequest(ctx, serviceCodeIntel, codeIntelOpRuntimeInfo, nil, func(status byte, payload []byte) error {
		if status != 0 {
			if len(payload) > 0 {
				return fmt.Errorf("runtime info failed: %s", strings.TrimSpace(string(payload)))
			}
			return fmt.Errorf("runtime info failed")
		}

		reader := bytes.NewReader(payload)
		var releaseLen uint16
		if err := binary.Read(reader, binary.BigEndian, &releaseLen); err != nil {
			return fmt.Errorf("read otp release length: %w", err)
		}
		releaseBuf := make([]byte, releaseLen)
		if _, err := io.ReadFull(reader, releaseBuf); err != nil {
			return fmt.Errorf("read otp release: %w", err)
		}

		var rootLen uint16
		if err := binary.Read(reader, binary.BigEndian, &rootLen); err != nil {
			return fmt.Errorf("read code root length: %w", err)
		}
		rootBuf := make([]byte, rootLen)
		if _, err := io.ReadFull(reader, rootBuf); err != nil {
			return fmt.Errorf("read code root: %w", err)
		}

		info = &ErlangRuntimeInfo{
			OTPRelease:  string(releaseBuf),
			CodeRootDir: string(rootBuf),
		}
		return nil
	})
	return info, err
}

// WarmOTPModuleNames asks the BEAM's CodeIntel service to ensure OTP Erlang
// modules are loaded. Completion data is pushed back asynchronously via a
// notification frame once the background warmup finishes.
func (bp *beamProcess) WarmOTPModuleNames(ctx context.Context) error {
	return bp.doRequest(ctx, serviceCodeIntel, codeIntelOpWarmOTPModules, nil, func(status byte, payload []byte) error {
		if status != 0 {
			if len(payload) > 0 {
				return fmt.Errorf("warm OTP modules: %s", strings.TrimSpace(string(payload)))
			}
			return fmt.Errorf("warm OTP modules failed")
		}
		return nil
	})
}

// ErlangExports asks the BEAM's CodeIntel service for the exported functions
// of a single Erlang module.
func (bp *beamProcess) ErlangExports(ctx context.Context, module string) ([]ErlangExport, error) {
	var exports []ErlangExport
	var payload bytes.Buffer
	_ = binary.Write(&payload, binary.BigEndian, uint16(len(module)))
	payload.WriteString(module)

	err := bp.doRequest(ctx, serviceCodeIntel, codeIntelOpErlangExports, payload.Bytes(), func(status byte, payload []byte) error {
		if status != 0 {
			if len(payload) > 0 {
				return fmt.Errorf("erlang exports failed: %s", strings.TrimSpace(string(payload)))
			}
			return fmt.Errorf("erlang exports failed")
		}

		reader := bytes.NewReader(payload)
		var exportCount uint16
		if err := binary.Read(reader, binary.BigEndian, &exportCount); err != nil {
			return fmt.Errorf("read export count: %w", err)
		}
		exports = make([]ErlangExport, 0, exportCount)
		for i := 0; i < int(exportCount); i++ {
			var funcLen uint16
			if err := binary.Read(reader, binary.BigEndian, &funcLen); err != nil {
				return fmt.Errorf("read func name length: %w", err)
			}
			funcBuf := make([]byte, funcLen)
			if _, err := io.ReadFull(reader, funcBuf); err != nil {
				return fmt.Errorf("read func name: %w", err)
			}
			var arity uint8
			if err := binary.Read(reader, binary.BigEndian, &arity); err != nil {
				return fmt.Errorf("read arity: %w", err)
			}
			var paramsLen uint16
			if err := binary.Read(reader, binary.BigEndian, &paramsLen); err != nil {
				return fmt.Errorf("read params length: %w", err)
			}
			paramsBuf := make([]byte, paramsLen)
			if _, err := io.ReadFull(reader, paramsBuf); err != nil {
				return fmt.Errorf("read params: %w", err)
			}
			exports = append(exports, ErlangExport{
				Function: string(funcBuf),
				Arity:    int(arity),
				Params:   string(paramsBuf),
			})
		}
		return nil
	})
	return exports, err
}

// FormatError represents a formatting failure (e.g. syntax error in the source).
// The persistent process is still alive — this is not a protocol/crash error.
type FormatError struct {
	Message string
}

func (e *FormatError) Error() string {
	return e.Message
}

func (bp *beamProcess) Close() {
	bp.closeWithReason("caller did not provide a reason")
}

func (bp *beamProcess) closeWithReason(reason string) {
	if reason == "" {
		reason = "no reason provided"
	}

	bp.writeMu.Lock()
	defer bp.writeMu.Unlock()

	select {
	case <-bp.closed:
		return // already closed
	default:
		close(bp.closed)
	}
	bp.finishStartup(errBeamClosed)
	log.Printf("BEAM: closing process (pid %d): %s", bp.cmd.process.Pid, reason)
	_ = bp.stdin.Close()
	_ = bp.cmd.process.Kill()
}

// condFormatterScript is the condition of a formatter script that no
// directory can hold.
const condFormatterScript = "formatter.script"

// startBeam starts the persistent BEAM for a build root. A variable so tests
// can start a fake one.
var startBeam = (*Server).startBeamProcess

// startBeamProcess launches a BEAM process for the given build root and returns
// immediately. The returned process may not be ready yet — callers must check
// bp.Ready() before sending requests.
func (s *Server) startBeamProcess(buildRoot string) (*beamProcess, error) {
	scriptPath, err := installScriptAnywhere(scriptDirCandidates(), "beam_server", ".exs", beamServerScript)
	if err != nil {
		s.index.reporter.Set(condFormatterScript, notify.Warning, fmt.Sprintf(
			"Dexter: no directory for its formatter script can be used (%v). Formatting uses `mix format`, which is slower. Remove the directory that another user created, or give it to this user, then restart the editor.", err))
		return nil, fmt.Errorf("write beam server script: %w", err)
	}
	s.index.reporter.Clear(condFormatterScript, "Dexter: the formatter script can be written again; the fast formatter works.")

	elixirBin := filepath.Join(filepath.Dir(s.mixBin), "elixir")
	cmd := exec.Command(elixirBin, scriptPath, buildRoot)
	cmd.Dir = buildRoot
	cmd.Env = s.index.toolEnv(buildRoot, s.mixBin)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderrBuf := newStderrCapture()
	cmd.Stderr = io.MultiWriter(os.Stderr, stderrBuf)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start BEAM: %w", err)
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	handle := &commandHandle{process: cmd.Process, done: done}

	bp := &beamProcess{
		cmd:       handle,
		stdin:     stdin,
		stdout:    stdout,
		stderr:    stderrBuf,
		pending:   make(map[uint32]chan beamResponse),
		startedAt: time.Now(),
		ready:     make(chan struct{}),
		closed:    make(chan struct{}),
		notify: func(notification beamNotification) {
			s.handleBeamNotification(buildRoot, notification)
		},
	}

	go func() {
		select {
		case <-bp.ready:
			if bp.startErr == nil {
				s.beamStarted(buildRoot)
				return
			}
			_ = cmd.Process.Kill()
			<-done
			s.noteStartFailure(bp, buildRoot)
		case <-time.After(beamStuckTimeout):
			bp.finishStartup(errBeamStartTimeout)
			_ = cmd.Process.Kill()
			<-done
			s.noteStartFailure(bp, buildRoot)
		}
	}()

	go bp.readLoop()

	return bp, nil
}

// findBuildRoot walks up from dir looking for a _build directory, bounded by
// projectRoot. Returns the directory containing _build, or projectRoot if none
// is found.
func (s *Server) findBuildRoot(dir string) string {
	for {
		if _, err := os.Stat(filepath.Join(dir, "_build")); err == nil {
			return dir
		}
		if dir == s.projectRoot {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return s.projectRoot
}

// getBeamProcess returns a BEAM process for the given build root, starting one
// if needed. Files sharing the same _build share the same BEAM process.
func (s *Server) getBeamProcess(ctx context.Context, buildRoot string) *beamProcess {
	s.beamMu.Lock()
	defer s.beamMu.Unlock()
	// closeBeams has run, or is about to: a BEAM started now would live as a
	// child of the daemon until the daemon stops. closeBeams sets this under
	// beamMu, so no start can slip in after it.
	if s.beamsClosed || s.sessionClosed.Load() {
		return nil
	}

	if bp, ok := s.beams[buildRoot]; ok {
		if bp.alive() {
			return bp
		}
		// A process that died before it was ready failed to start. The
		// goroutine of startBeamProcess records that too, but a request can
		// come first, also before the read loop saw the end of the output.
		select {
		case <-bp.cmd.done:
			bp.finishStartup(errors.New("BEAM exited before it was ready"))
		default:
		}
		if bp.startFailed() {
			s.noteStartFailure(bp, buildRoot)
		} else {
			log.Printf("BEAM: process for %s is dead, restarting", buildRoot)
		}
		delete(s.beams, buildRoot)
	}

	if s.mixBin == "" {
		return nil
	}
	if s.beamFailureHolds(buildRoot, false) {
		// The BEAM fails the same way until the Elixir install or the build
		// changes, or the retry delay passes. Starting it on each request is
		// a slow, failed spawn; the caller falls back (mix format for a
		// format, the index alone for the rest).
		return nil
	}

	bp, err := startBeam(s, buildRoot)
	if err != nil {
		log.Printf("BEAM: failed to start for %s: %v", buildRoot, err)
		return nil
	}
	if s.beams == nil {
		s.beams = make(map[string]*beamProcess)
	}
	s.beams[buildRoot] = bp
	return bp
}

// findFormatterConfig walks from the file's directory up to the project root,
// returning the path to the nearest .formatter.exs. This handles subdirectory
// configs (e.g. config/.formatter.exs with different rules than the root) and
// umbrella projects where .formatter.exs lives at the umbrella root above the
// app's mix root.
func findFormatterConfig(filePath, projectRoot string) string {
	dir := filepath.Dir(filePath)
	for {
		candidate := filepath.Join(dir, ".formatter.exs")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		if dir == projectRoot {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return filepath.Join(projectRoot, ".formatter.exs")
}

// formatContent tries the persistent BEAM process, falling back to mix format.
//
// Startup-age policy:
//   - <5s old: wait for the process to become ready, then use it
//   - 5s–30s old: don't wait, fall back to mix format immediately
//   - >30s old and still not ready: kill and restart the stuck process
func (s *Server) formatContent(ctx context.Context, mixRoot, path, content string) (string, error) {
	formatterExs := findFormatterConfig(path, s.projectRoot)
	buildRoot := s.findBuildRoot(filepath.Dir(path))
	bp := s.getBeamProcess(ctx, buildRoot)
	if bp == nil {
		log.Printf("Formatting: BEAM process unavailable, falling back to mix format")
		return s.formatFallback(ctx, mixRoot, buildRoot, path, content)
	}
	if bp.formatterConfigChanged(formatterExs) {
		s.evictBeam(bp, fmt.Sprintf("formatter config changed: %s", formatterExs))
		bp = s.getBeamProcess(ctx, buildRoot)
		if bp == nil {
			log.Printf("Formatting: BEAM process unavailable after formatter config change, falling back to mix format")
			return s.formatFallback(ctx, mixRoot, buildRoot, path, content)
		}
		_ = bp.formatterConfigChanged(formatterExs)
	}

	// Check if already ready (non-blocking)
	select {
	case <-bp.ready:
		if bp.startErr != nil {
			s.evictBeam(bp, fmt.Sprintf("formatContent: startup finished with error: %v", bp.startErr))
			s.noteBeamStartFailure(bp, buildRoot)
			log.Printf("Formatting: BEAM process failed to start, falling back to mix format: %v", bp.startErr)
			return s.formatFallback(ctx, mixRoot, buildRoot, path, content)
		}
	default:
		// Not ready yet — decide based on how long it's been starting
		age := time.Since(bp.startedAt)
		switch {
		case age > beamStuckTimeout:
			log.Printf("Formatting: BEAM process stuck (started %s ago), restarting", age.Truncate(time.Second))
			// A startup that timed out is a failure: it is recorded before
			// the eviction, whose close would otherwise be its only cause.
			bp.finishStartup(errBeamStartTimeout)
			s.evictBeam(bp, fmt.Sprintf("formatContent: startup exceeded %s without becoming ready", beamStuckTimeout))
			s.noteStartFailure(bp, buildRoot)
			return s.formatFallback(ctx, mixRoot, buildRoot, path, content)

		case age > beamWaitTimeout:
			log.Printf("Formatting: BEAM process not ready after %s, falling back to mix format", age.Truncate(time.Millisecond))
			return s.formatFallback(ctx, mixRoot, buildRoot, path, content)

		default:
			if err := bp.Ready(ctx); err != nil {
				if ctx.Err() != nil {
					if errors.Is(ctx.Err(), context.DeadlineExceeded) {
						log.Printf("Formatting: %s did not finish within the time limit; the formatter process is still starting", path)
					}
					return "", err
				}
				s.evictBeam(bp, fmt.Sprintf("formatContent: Ready failed: %v", err))
				s.noteBeamStartFailure(bp, buildRoot)
				log.Printf("Formatting: BEAM process failed to start, falling back to mix format: %v", err)
				return s.formatFallback(ctx, mixRoot, buildRoot, path, content)
			}
		}
	}

	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	start := time.Now()
	result, err := bp.Format(ctx, content, path, formatterExs)
	if err != nil {
		var formatErr *FormatError
		if errors.As(err, &formatErr) {
			log.Printf("Formatting: %s failed: %s", path, formatErr.Message)
		} else if ctx.Err() != nil {
			// Context cancelled — the BEAM is fine, the editor just moved on,
			// or the request reached its time limit.
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				log.Printf("Formatting: %s did not finish within the time limit; the formatter is still busy (the first format of a project loads its formatter configuration)", path)
			}
		} else {
			s.evictBeam(bp, fmt.Sprintf("formatContent: Format request failed: %v", err))
			log.Printf("Formatting: BEAM process crashed: %v", err)
		}
		return "", err
	}

	log.Printf("Formatting: %s (%s, persistent)", path, time.Since(start))
	s.reportBeamFormatWorks(mixRoot, buildRoot)
	return result, nil
}

func (s *Server) evictBeam(bp *beamProcess, reason string) {
	if reason == "" {
		reason = "no reason provided"
	}

	buildRoot := ""
	s.beamMu.Lock()
	for key, b := range s.beams {
		if b == bp {
			delete(s.beams, key)
			buildRoot = key
			break
		}
	}
	s.beamMu.Unlock()

	if buildRoot != "" {
		log.Printf("BEAM: evicting process for %s (pid %d): %s", buildRoot, bp.cmd.process.Pid, reason)
	} else {
		log.Printf("BEAM: evicting untracked process (pid %d): %s", bp.cmd.process.Pid, reason)
	}

	bp.closeWithReason("evicted: " + reason)
}

// formatFallback formats with mix format when the persistent BEAM cannot, and
// then decides what an OTP mismatch of the BEAM means for the user. That is
// known only now: when mix format works, formatting is only slower; when mix
// format fails with the same mismatch, formatting does not work, and
// reportFormatFailure already says so.
func (s *Server) formatFallback(ctx context.Context, mixRoot, buildRoot, path, content string) (string, error) {
	out, err := s.formatWithMixFormat(ctx, mixRoot, path, content)
	if ctx.Err() == nil {
		s.reportBeamOTP(buildRoot, mixRoot, err)
	}
	return out, err
}

// noteBeamStartFailure records a BEAM that failed to start, before the
// fallback runs, so that the fallback can report an OTP mismatch. The process
// was just killed; its stderr is complete when it has exited.
func (s *Server) noteBeamStartFailure(bp *beamProcess, buildRoot string) {
	select {
	case <-bp.cmd.done:
	case <-time.After(2 * time.Second):
	}
	s.noteStartFailure(bp, buildRoot)
}

// errBeamStartTimeout is the startup error of a BEAM that did not become ready
// within beamStuckTimeout.
var errBeamStartTimeout = fmt.Errorf("BEAM startup timed out after %s", beamStuckTimeout)

// errBeamClosed is the startup error of a BEAM that Dexter closed itself, for
// example because the formatter config changed. It is not a failure.
var errBeamClosed = errors.New("BEAM closed")

// startFailed reports whether bp ended its startup with an error that was not
// a close by Dexter.
func (bp *beamProcess) startFailed() bool {
	select {
	case <-bp.ready:
		return bp.startErr != nil && !errors.Is(bp.startErr, errBeamClosed)
	default:
		return false
	}
}

// noteStartFailure remembers that bp failed to start, with the cause that its
// output gives. Its caller knows that bp has exited, or that it does not
// matter: the stderr that is there decides.
func (s *Server) noteStartFailure(bp *beamProcess, buildRoot string) {
	if !bp.startFailed() {
		return
	}
	stderr := ""
	if bp.stderr != nil {
		stderr = bp.stderr.String()
	}
	reason := firstErrorLine(stderr)
	if reason == "" {
		reason = bp.startErr.Error()
	}
	s.rememberBeamFailure(buildRoot, bp, isOTPMismatch(stderr), reason)
}

// formatWithMixFormat runs `mix format` in mixRoot. It is the fallback when the
// persistent BEAM cannot serve, so its success says nothing about the BEAM: it
// clears only the report that formatting does not work in mixRoot.
func (s *Server) formatWithMixFormat(ctx context.Context, mixRoot, path, content string) (string, error) {
	if s.mixBin == "" {
		return "", fmt.Errorf("mix binary not found")
	}
	start := time.Now()
	cmd := s.mixCommand(ctx, mixRoot, "format", "--stdin-filename", path, "-")
	cmd.Stdin = strings.NewReader(content)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		log.Printf("Formatting: mix format failed for %s (%s): %v\n%s", path, time.Since(start), err, stderr.String())
		if ctx.Err() == nil {
			s.reportFormatFailure(mixRoot, err, stderr.String())
		}
		if isOTPMismatch(stderr.String()) {
			return "", fmt.Errorf("%w: %v", errOTPMismatch, err)
		}
		return "", err
	}
	log.Printf("Formatting: %s (%s, mix format)", path, time.Since(start))
	s.reportMixFormatWorks(mixRoot)
	return stdout.String(), nil
}

// parseFormatError extracts line, column, and a clean message from an Elixir
// formatter error. Example input:
//
//	token missing on lib/foo.ex:246:4:\n     error: missing terminator: end
var formatErrorLineCol = regexp.MustCompile(`:(\d+):(\d+)`)
var formatErrorHintLine = regexp.MustCompile(`on line (\d+)`)

type formatErrorInfo struct {
	line, col uint32
	message   string
	hintLine  uint32 // 0 if no hint
	hint      string
}

func parseFormatError(msg string) formatErrorInfo {
	var info formatErrorInfo

	if m := formatErrorLineCol.FindStringSubmatch(msg); m != nil {
		if l, err := strconv.ParseUint(m[1], 10, 32); err == nil {
			info.line = uint32(l)
		}
		if c, err := strconv.ParseUint(m[2], 10, 32); err == nil {
			info.col = uint32(c)
		}
	}

	for _, part := range strings.Split(msg, "\n") {
		trimmed := strings.TrimSpace(part)
		if strings.HasPrefix(trimmed, "error:") && info.message == "" {
			info.message = trimmed
		}
		if strings.HasPrefix(trimmed, "hint:") {
			info.hint = trimmed
			if m := formatErrorHintLine.FindStringSubmatch(trimmed); m != nil {
				if l, err := strconv.ParseUint(m[1], 10, 32); err == nil {
					info.hintLine = uint32(l)
				}
			}
		}
	}

	if info.message == "" {
		if i := strings.IndexByte(msg, '\n'); i > 0 {
			info.message = msg[:i]
		} else {
			info.message = msg
		}
	}
	return info
}

func (s *Server) publishFormatDiagnostic(uri protocol.DocumentURI, formatErr *FormatError) {
	if s.client == nil {
		return
	}
	info := parseFormatError(formatErr.Message)

	// LSP lines/cols are 0-based, Elixir's are 1-based
	line := info.line
	col := info.col
	if line > 0 {
		line--
	}
	if col > 0 {
		col--
	}

	// Elixir reports the column as a 1-based count of characters, not bytes,
	// so it has to become a byte offset before it can be re-encoded for the
	// client. Counting code points is exactly what utf-32 means here.
	diagCol := col
	if text, ok := s.docs.GetOrLoad(string(uri)); ok {
		lineText := lineAt(strings.Split(text, "\n"), int(line))
		byteCol := WireToByteCol(lineText, int(col), EncodingUTF32)
		diagCol = uint32(ByteToWireCol(lineText, byteCol, s.positionEncoding))
	}

	diagnostics := []protocol.Diagnostic{
		{
			Range: protocol.Range{
				Start: protocol.Position{Line: line, Character: diagCol}, // position-encoding: converted
				End:   protocol.Position{Line: line, Character: diagCol}, // position-encoding: converted
			},
			Severity: protocol.DiagnosticSeverityError,
			Source:   "dexter",
			Message:  info.message,
		},
	}

	if info.hintLine > 0 {
		hintLine := info.hintLine - 1
		diagnostics = append(diagnostics, protocol.Diagnostic{
			Range: protocol.Range{
				Start: protocol.Position{Line: hintLine, Character: 0},
				End:   protocol.Position{Line: hintLine, Character: 0},
			},
			Severity: protocol.DiagnosticSeverityWarning,
			Source:   "dexter",
			Message:  info.hint,
		})
	}

	_ = s.client.PublishDiagnostics(context.Background(), &protocol.PublishDiagnosticsParams{
		URI:         uri,
		Diagnostics: diagnostics,
	})
}

func (s *Server) clearFormatDiagnostics(uri protocol.DocumentURI) {
	if s.client == nil {
		return
	}
	_ = s.client.PublishDiagnostics(context.Background(), &protocol.PublishDiagnosticsParams{
		URI:         uri,
		Diagnostics: []protocol.Diagnostic{},
	})
}

// computeMinimalEdits returns a minimal set of TextEdits to transform original
// into formatted. Instead of replacing the whole document (which causes the
// cursor to jump to the end of the file), this trims the common prefix and
// suffix lines and returns a single edit covering only the changed region.
func computeMinimalEdits(original, formatted string) []protocol.TextEdit {
	if original == formatted {
		return nil
	}

	oldLines := strings.SplitAfter(original, "\n")
	newLines := strings.SplitAfter(formatted, "\n")

	// Common prefix lines
	prefixLen := 0
	for prefixLen < len(oldLines) && prefixLen < len(newLines) && oldLines[prefixLen] == newLines[prefixLen] {
		prefixLen++
	}

	// Common suffix lines (not overlapping with prefix)
	suffixLen := 0
	for suffixLen < len(oldLines)-prefixLen && suffixLen < len(newLines)-prefixLen &&
		oldLines[len(oldLines)-1-suffixLen] == newLines[len(newLines)-1-suffixLen] {
		suffixLen++
	}

	startLine := prefixLen
	endLine := len(oldLines) - suffixLen

	var newText strings.Builder
	for i := prefixLen; i < len(newLines)-suffixLen; i++ {
		newText.WriteString(newLines[i])
	}

	return []protocol.TextEdit{
		{
			Range: protocol.Range{
				Start: protocol.Position{Line: uint32(startLine), Character: 0},
				End:   protocol.Position{Line: uint32(endLine), Character: 0},
			},
			NewText: newText.String(),
		},
	}
}

func (s *Server) closeBeams() {
	s.beamMu.Lock()
	defer s.beamMu.Unlock()
	s.beamsClosed = true
	for _, bp := range s.beams {
		bp.closeWithReason("server shutdown")
	}
	s.beams = nil
}
