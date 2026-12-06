// Package notify is the one path by which Dexter tells the user that it does
// not work, that it works with less, or that it does long work.
//
// A Reporter writes each report to the log, as before, and also sends it to
// every attached editor: failures and degraded states as window/showMessage,
// long work as LSP work-done progress. The workspace daemon serves several
// editors, so the Reporter keeps the conditions that are active now and the
// work that is in progress, and it replays them to an editor that attaches
// later.
//
// Reports are made only when a state changes. Nothing here is on a request
// path, and delivery never blocks the caller: each editor has its own queue
// and its own goroutine.
package notify

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"go.lsp.dev/protocol"
)

// Severity is how bad a condition is for the user.
type Severity int

const (
	// Info is a normal state change, for example "the index is built".
	Info Severity = iota + 1
	// Warning is a degraded state: Dexter works, but with less.
	Warning
	// Error is a state in which Dexter does not work.
	Error
)

func (s Severity) String() string {
	switch s {
	case Error:
		return "error"
	case Warning:
		return "warning"
	default:
		return "info"
	}
}

func (s Severity) messageType() protocol.MessageType {
	switch s {
	case Error:
		return protocol.MessageTypeError
	case Warning:
		return protocol.MessageTypeWarning
	default:
		return protocol.MessageTypeInfo
	}
}

func (s Severity) logPrefix() string {
	switch s {
	case Error:
		return "Error: "
	case Warning:
		return "Warning: "
	default:
		return ""
	}
}

// Condition is one active state that the user must know about.
type Condition struct {
	Key      string
	Severity Severity
	Message  string
}

// deliveryTimeout bounds one request to an editor, such as
// window/workDoneProgress/create. An editor that does not answer must not stop
// the queue for ever.
const deliveryTimeout = 5 * time.Second

// maxQueue is the number of undelivered reports one editor can have. Reports
// are made only on state changes, so a full queue means that the editor does
// not read; progress reports are then dropped first.
const maxQueue = 256

// Reporter holds the active conditions and the work in progress for one
// workspace, and the editors attached to it. A nil Reporter discards reports,
// so code that has none needs no checks.
type Reporter struct {
	// tag makes the progress tokens of this reporter differ from those of
	// another daemon: an editor that a proxy moved to a new daemon may still
	// show a token of the old one.
	tag   string
	mu    sync.Mutex
	logf  func(format string, args ...any)
	seq   uint64
	conds map[string]*entry
	tasks map[string]*Task
	sinks map[*sink]struct{}
}

type entry struct {
	Condition
	opts SetOptions
	seq  uint64
	// shown holds the editors that saw a NoReplay condition, so that a
	// repeat (a second request panic) reaches each editor that attached
	// after the first one, once.
	shown map[*sink]bool
}

// SetOptions changes who sees a condition. The zero value shows it to every
// attached editor and to each editor that attaches later.
type SetOptions struct {
	// ProgressFallback shows the condition, and its Clear message, only to
	// editors without work-done progress. Use it for the start and the end of
	// long work that a Task already shows to the other editors.
	ProgressFallback bool
	// NoReplay shows the condition only to the editors that are attached
	// now: an editor that attaches later does not get it. It is still active,
	// so a status request lists it.
	NoReplay bool
}

// New returns a Reporter that logs through the standard logger.
func New() *Reporter {
	return &Reporter{
		tag:   newTag(),
		logf:  log.Printf,
		conds: make(map[string]*entry),
		tasks: make(map[string]*Task),
		sinks: make(map[*sink]struct{}),
	}
}

func newTag() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(b[:])
}

// SetLogf replaces the log function. Tests use it to keep their output quiet or
// to record what is logged.
func (r *Reporter) SetLogf(logf func(format string, args ...any)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.logf = logf
	r.mu.Unlock()
}

func (r *Reporter) log(sev Severity, message string) {
	r.logLine("%s%s", sev.logPrefix(), strings.TrimPrefix(message, "Dexter: "))
}

func (r *Reporter) logLine(format string, args ...any) {
	if r.logf != nil {
		r.logf(format, args...)
	}
}

// Set makes a condition active, logs it, and shows it in every attached editor.
// A condition that is already active with the same severity only takes the new
// message, which later editors see: this keeps a count that changes from
// sending a message each time.
func (r *Reporter) Set(key string, sev Severity, message string) {
	r.SetWith(key, sev, message, SetOptions{})
}

// SetWith is Set with options that change who sees the condition.
func (r *Reporter) SetWith(key string, sev Severity, message string, opts SetOptions) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.conds[key]; ok && existing.Severity == sev {
		existing.Message = message
		if existing.opts.NoReplay {
			for s := range r.sinks {
				if !existing.shown[s] {
					existing.shown[s] = true
					s.enqueue(op{kind: opShow, sev: sev, message: message, fallbackOnly: existing.opts.ProgressFallback})
				}
			}
		}
		return
	}
	r.seq++
	e := &entry{Condition: Condition{Key: key, Severity: sev, Message: message}, opts: opts, seq: r.seq}
	if opts.NoReplay {
		e.shown = make(map[*sink]bool, len(r.sinks))
		for s := range r.sinks {
			e.shown[s] = true
		}
	}
	r.conds[key] = e
	r.log(sev, message)
	r.broadcast(op{kind: opShow, sev: sev, message: message, fallbackOnly: opts.ProgressFallback})
}

// Clear ends an active condition. A message that is not empty tells the user
// that the condition stopped; it is logged and shown as Info. Clear reports
// whether the condition was active.
func (r *Reporter) Clear(key, message string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.conds[key]
	if !ok {
		return false
	}
	delete(r.conds, key)
	if message != "" {
		r.log(Info, message)
		r.broadcast(op{kind: opShow, sev: Info, message: message, fallbackOnly: e.opts.ProgressFallback})
	}
	return true
}

// Active reports whether a condition is active.
func (r *Reporter) Active(key string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.conds[key]
	return ok
}

// Notify logs one event and shows it in every attached editor. It is not kept,
// so an editor that attaches later does not see it. Use Set for a state that
// continues.
func (r *Reporter) Notify(sev Severity, message string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log(sev, message)
	r.broadcast(op{kind: opShow, sev: sev, message: message})
}

// Conditions returns the active conditions, oldest first.
func (r *Reporter) Conditions() []Condition {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entries := make([]*entry, 0, len(r.conds))
	for _, e := range r.conds {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].seq < entries[j].seq })
	out := make([]Condition, len(entries))
	for i, e := range entries {
		out[i] = e.Condition
	}
	return out
}

// Task is one piece of long work, shown as LSP work-done progress.
type Task struct {
	r        *Reporter
	key      string
	token    string
	title    string
	message  string
	percent  int
	fallback bool
	ended    bool
	seq      uint64
}

// Begin starts long work and shows it in every attached editor that supports
// work-done progress. When fallback is true, an editor without that support
// gets a window/showMessage at the start and at the end instead; pass false when
// a condition already tells the user about the same work. A second Begin with a
// key that is in progress returns the task that is in progress. Progress is not
// logged: the caller logs the outcome, or a condition does.
func (r *Reporter) Begin(key, title, message string, fallback bool) *Task {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if t, ok := r.tasks[key]; ok {
		return t
	}
	r.seq++
	t := &Task{
		r:        r,
		key:      key,
		token:    fmt.Sprintf("dexter/%s/%s/%d", r.tag, key, r.seq),
		title:    title,
		message:  message,
		percent:  -1,
		fallback: fallback,
		seq:      r.seq,
	}
	r.tasks[key] = t
	r.broadcast(t.beginOp())
	return t
}

func (t *Task) beginOp() op {
	return op{kind: opBegin, token: t.token, title: t.title, message: t.message, percent: t.percent, fallback: t.fallback}
}

// Report updates the message and, when percent is 0 to 100, the percentage of
// the work. Callers report at most a few times a second.
func (t *Task) Report(message string, percent int) {
	if t == nil {
		return
	}
	r := t.r
	r.mu.Lock()
	defer r.mu.Unlock()
	if t.ended || (message == t.message && percent == t.percent) {
		return
	}
	t.message = message
	t.percent = percent
	r.broadcast(op{kind: opReport, token: t.token, message: message, percent: percent})
}

// End finishes the work. The message tells the outcome.
func (t *Task) End(message string) {
	if t == nil {
		return
	}
	r := t.r
	r.mu.Lock()
	defer r.mu.Unlock()
	if t.ended {
		return
	}
	t.ended = true
	delete(r.tasks, t.key)
	r.broadcast(op{kind: opEnd, token: t.token, message: message, fallback: t.fallback})
}

// Flush waits until every attached editor got the reports made so far, or
// until timeout. A process that is about to close its connections calls it,
// so that its last report is not lost.
func (r *Reporter) Flush(timeout time.Duration) {
	if r == nil {
		return
	}
	deadline := time.Now().Add(timeout)
	for {
		r.mu.Lock()
		busy := false
		for s := range r.sinks {
			s.mu.Lock()
			busy = busy || s.pending > 0
			s.mu.Unlock()
		}
		r.mu.Unlock()
		if !busy || !time.Now().Before(deadline) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// broadcast queues one op on every sink. The caller holds r.mu, which keeps the
// order of ops the same in every editor and keeps a replay in step with them.
func (r *Reporter) broadcast(o op) {
	for s := range r.sinks {
		s.enqueue(o)
	}
}

// Attach sends the active conditions and the work in progress to client, then
// sends every later report to it until detach is called. progress tells
// whether the client supports work-done progress (the window.workDoneProgress
// client capability). Call Attach only after the client sent `initialized`.
func (r *Reporter) Attach(client protocol.Client, progress bool) (detach func()) {
	if r == nil || client == nil {
		return func() {}
	}
	s := &sink{
		client:   client,
		progress: progress,
		wake:     make(chan struct{}, 1),
		stop:     make(chan struct{}),
		created:  make(map[string]bool),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	r.mu.Lock()
	entries := make([]*entry, 0, len(r.conds))
	for _, e := range r.conds {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].seq < entries[j].seq })
	for _, e := range entries {
		if e.opts.NoReplay {
			continue
		}
		s.enqueue(op{kind: opShow, sev: e.Severity, message: e.Message, fallbackOnly: e.opts.ProgressFallback})
	}
	tasks := make([]*Task, 0, len(r.tasks))
	for _, t := range r.tasks {
		tasks = append(tasks, t)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].seq < tasks[j].seq })
	for _, t := range tasks {
		s.enqueue(t.beginOp())
	}
	r.sinks[s] = struct{}{}
	r.mu.Unlock()

	go s.run()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.sinks, s)
			for _, e := range r.conds {
				delete(e.shown, s)
			}
			r.mu.Unlock()
			close(s.stop)
			s.cancel()
		})
	}
}

type opKind uint8

const (
	opShow opKind = iota
	opBegin
	opReport
	opEnd
)

type op struct {
	kind     opKind
	sev      Severity
	message  string
	token    string
	title    string
	percent  int
	fallback bool
	// fallbackOnly is a message for editors without work-done progress.
	fallbackOnly bool
}

// sink delivers reports to one editor in order.
type sink struct {
	client   protocol.Client
	progress bool

	mu      sync.Mutex
	queue   []op
	pending int // ops queued or being delivered; guarded by mu
	wake    chan struct{}
	stop    chan struct{}
	// ctx ends when the editor detaches, and with it a request that the
	// editor did not answer.
	ctx    context.Context
	cancel context.CancelFunc

	created map[string]bool // tokens the editor accepted; only run uses it
}

func (s *sink) enqueue(o op) {
	s.mu.Lock()
	if len(s.queue) >= maxQueue && o.kind == opReport {
		s.mu.Unlock()
		return
	}
	s.queue = append(s.queue, o)
	s.pending++
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *sink) run() {
	// A sink has no reporter of its own to tell; a panic here would stop the
	// daemon, so it ends this editor's reports instead.
	defer func() {
		if value := recover(); value != nil {
			log.Printf("Error: panic while sending reports to an editor: %v\n%s", value, debug.Stack())
		}
	}()
	for {
		select {
		case <-s.stop:
			return
		case <-s.wake:
		}
		for {
			s.mu.Lock()
			if len(s.queue) == 0 {
				s.mu.Unlock()
				break
			}
			batch := s.queue
			s.queue = nil
			s.mu.Unlock()
			for _, o := range batch {
				select {
				case <-s.stop:
					return
				default:
				}
				s.deliver(o)
				s.mu.Lock()
				s.pending--
				s.mu.Unlock()
			}
		}
	}
}

func (s *sink) deliver(o op) {
	// The request ends when the editor answers, after deliveryTimeout, or when
	// the editor detaches: a session that closed must not keep this goroutine
	// waiting for an answer that cannot come.
	ctx, cancel := context.WithTimeout(s.ctx, deliveryTimeout)
	defer cancel()
	switch o.kind {
	case opShow:
		if o.fallbackOnly && s.progress {
			return
		}
		Show(ctx, s.client, o.sev, o.message)
	case opBegin:
		if s.progress {
			token := protocol.NewProgressToken(o.token)
			if err := s.client.WorkDoneProgressCreate(ctx, &protocol.WorkDoneProgressCreateParams{Token: *token}); err == nil {
				s.created[o.token] = true
				begin := protocol.WorkDoneProgressBegin{Kind: protocol.WorkDoneProgressKindBegin, Title: o.title, Message: o.message}
				if o.percent >= 0 {
					begin.Percentage = uint32(o.percent)
				}
				_ = s.client.Progress(ctx, &protocol.ProgressParams{Token: *token, Value: begin})
				return
			}
			// The editor declared progress but refused it: from now on it
			// gets the messages that editors without progress get.
			s.progress = false
		}
		if o.fallback {
			text := o.title
			if o.message != "" {
				text += ": " + o.message
			}
			Show(ctx, s.client, Info, text)
		}
	case opReport:
		if !s.created[o.token] {
			return
		}
		report := protocol.WorkDoneProgressReport{Kind: protocol.WorkDoneProgressKindReport, Message: o.message}
		if o.percent >= 0 {
			report.Percentage = uint32(o.percent)
		}
		_ = s.client.Progress(ctx, &protocol.ProgressParams{Token: *protocol.NewProgressToken(o.token), Value: report})
	case opEnd:
		if s.created[o.token] {
			delete(s.created, o.token)
			_ = s.client.Progress(ctx, &protocol.ProgressParams{
				Token: *protocol.NewProgressToken(o.token),
				Value: protocol.WorkDoneProgressEnd{Kind: protocol.WorkDoneProgressKindEnd, Message: o.message},
			})
			return
		}
		if o.fallback && o.message != "" {
			Show(ctx, s.client, Info, o.message)
		}
	}
}

// Show sends one window/showMessage to one client. Use it only for a report
// that concerns that one editor, for example the result of its own request;
// workspace states go through a Reporter.
func Show(ctx context.Context, client protocol.Client, sev Severity, message string) {
	if client == nil {
		return
	}
	if err := client.ShowMessage(ctx, &protocol.ShowMessageParams{Type: sev.messageType(), Message: message}); err != nil {
		log.Printf("ShowMessage: %v", err)
	}
}

// InternalPrefix starts the key of each condition that reports an internal
// error, one per kind of work.
const InternalPrefix = "internal."

// Recover stops a panic in the goroutine that defers it, so that one bug cannot
// stop a daemon that serves every editor of a workspace. It must be deferred
// directly: `defer reporter.Recover("index", "the background index pass")`.
// The panic and its stack go to the log, and the condition "internal.<kind>"
// tells the attached editors, once per kind (see Panicked). then runs after a
// panic, for example to put the work in a known state again. A nil Reporter
// only logs.
func (r *Reporter) Recover(kind, what string, then ...func(value any)) {
	value := recover()
	if value == nil {
		return
	}
	r.Panicked(kind, what, value, debug.Stack())
	for _, fn := range then {
		fn(value)
	}
}

// RequestKind is the kind of a panic in the work of one request. The request
// fails, but nothing stays wrong after it.
const RequestKind = "request"

// reportPanic is the end of each internal error message.
const reportPanic = " Please report it with the output of `dexter log`: https://github.com/remoteoss/dexter/issues"

// Panicked reports a panic that the caller recovered itself. what names the
// work in words for the user ("hover", "the background index pass").
//
// A panic in background work sets "internal.<kind>", which stays until the
// daemon restarts, because that work can be incomplete after it. A panic in a
// request (RequestKind) ends with the request: the editors that are attached
// now see it once, and an editor that attaches later does not.
func (r *Reporter) Panicked(kind, what string, value any, stack []byte) {
	log.Printf("Error: panic in %s: %v\n%s", what, value, stack)
	if r == nil {
		return
	}
	if kind == RequestKind {
		r.SetWith(InternalPrefix+kind, Error, fmt.Sprintf(
			"Dexter: internal error in %s (%v). Dexter continues.%s", what, value, reportPanic),
			SetOptions{NoReplay: true})
		return
	}
	r.Set(InternalPrefix+kind, Error, fmt.Sprintf(
		"Dexter: internal error in %s (%v). Dexter continues, but this part can stay incomplete until Dexter restarts.%s",
		what, value, reportPanic))
}

// Count writes n with the singular or the plural noun: "1 file", "3 files".
func Count(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", n, plural)
}

// Duration writes d for the user: "30 seconds", "1 minute", "10 minutes". A
// duration that is not a whole number of seconds keeps Go's form.
func Duration(d time.Duration) string {
	switch {
	case d >= time.Minute && d%time.Minute == 0:
		return Count(int(d/time.Minute), "minute", "minutes")
	case d >= time.Second && d%time.Second == 0:
		return Count(int(d/time.Second), "second", "seconds")
	default:
		return d.String()
	}
}

// Summarize writes a list of paths the way a message to the user needs it:
// the first path and how many more there are.
func Summarize(paths []string) string {
	switch len(paths) {
	case 0:
		return ""
	case 1:
		return paths[0]
	default:
		return fmt.Sprintf("%s and %d more", paths[0], len(paths)-1)
	}
}
