package lsp

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remoteoss/dexter/internal/notify"

	"github.com/remoteoss/dexter/internal/store"
)

// Condition keys. A key names one state; setting it again does not send a new
// message, and clearing it tells the user that the state stopped. Keys that
// start with "index." describe the index, and the CLI shows them too.
const (
	// CondIndexBuild is the first build of an empty index.
	CondIndexBuild = "index.build"
	// CondIndexRebuild is a rebuild of an index that Dexter had to delete: it
	// was written by another build, or it could not be opened.
	CondIndexRebuild = "index.rebuild"
	// CondIndexUnavailable is an index that Dexter cannot use at all.
	CondIndexUnavailable = "index.unavailable"
	// CondIndexFallback is a fast full build that failed, so the files are
	// indexed one by one.
	CondIndexFallback = "index.fallback"
	// CondIndexFiles is a set of files that could not be indexed.
	CondIndexFiles = "index.files"
	// CondIndexStale is a pass that could not walk or prune: the project
	// root cannot be read for now, or the index could not be read or
	// changed. A retry comes, and a complete pass clears it.
	CondIndexStale = "index.stale"
	// CondRootGone is a project root that was moved or deleted. The
	// workspace stops, so nothing clears it.
	CondRootGone = "root.gone"

	condStdlib    = "stdlib"
	condFormatter = "formatter"
	condOTP       = "formatter.otp"
	condBeamStart = "formatter.beam"
)

// IndexConditionPrefix starts the key of every condition that describes the
// index.
const IndexConditionPrefix = "index."

// reconcileProgressThreshold is how many changed files an incremental pass
// updates before it shows progress. A save or a small branch switch stays
// silent; a large one, which can take minutes, does not. Tests lower it.
var reconcileProgressThreshold = 1000

// Reporter returns the reporter that every session of this workspace shares.
func (c *IndexCoordinator) Reporter() *notify.Reporter { return c.reporter }

// fileFailures is the set of files that could not be indexed. Each file is
// told to the user only as a part of one aggregate message.
type fileFailures struct {
	count   atomic.Int32 // len(paths), read without the lock on the hot path
	changed atomic.Bool  // the set changed since the last report
	mu      sync.Mutex
	paths   map[string]string // path → error text
}

// fail records a file that could not be read, parsed, or written. A file that
// went away in the middle of the work is not a failure.
func (f *fileFailures) fail(path string, err error) {
	if errors.Is(err, fs.ErrNotExist) {
		f.ok(path)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paths == nil {
		f.paths = make(map[string]string)
	}
	if _, ok := f.paths[path]; !ok {
		f.changed.Store(true)
	}
	f.paths[path] = pathlessError(path, err)
	f.count.Store(int32(len(f.paths)))
}

// ok records a file that was indexed or removed. It costs one atomic load when
// no file has failed, which is the usual case.
func (f *fileFailures) ok(path string) {
	if f.count.Load() == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, found := f.paths[path]; found {
		delete(f.paths, path)
		f.changed.Store(true)
		f.count.Store(int32(len(f.paths)))
	}
}

// removed drops the failures at path and below it. A file that failed was
// never stored, so removing a directory from the index does not list it; the
// prefix finds it anyway.
func (f *fileFailures) removed(path string) {
	if f.count.Load() == 0 {
		return
	}
	prefix := strings.TrimSuffix(path, string(filepath.Separator)) + string(filepath.Separator)
	f.mu.Lock()
	defer f.mu.Unlock()
	for failed := range f.paths {
		if failed == path || strings.HasPrefix(failed, prefix) {
			delete(f.paths, failed)
			f.changed.Store(true)
		}
	}
	f.count.Store(int32(len(f.paths)))
}

// replace makes the set equal to the failures of a full build, which saw
// every file: a file that was indexed, or that is gone, is no longer a failure.
func (f *fileFailures) replace(paths map[string]string) {
	if f.count.Load() == 0 && len(paths) == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(paths) != len(f.paths) {
		f.changed.Store(true)
	} else {
		for path := range paths {
			if _, ok := f.paths[path]; !ok {
				f.changed.Store(true)
				break
			}
		}
	}
	f.paths = paths
	f.count.Store(int32(len(paths)))
}

// buildFailures collects the files that a full build could not read or parse.
// The parse workers call add concurrently.
type buildFailures struct {
	mu    sync.Mutex
	paths map[string]string
}

func (b *buildFailures) add(path string, err error) {
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.paths == nil {
		b.paths = make(map[string]string)
	}
	b.paths[path] = pathlessError(path, err)
}

// pathlessError is the text of err without path, which the message names
// already: "permission denied", not "open /p/lib/a.ex: permission denied".
func pathlessError(path string, err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	text := strings.ReplaceAll(err.Error(), path+": ", "")
	return strings.ReplaceAll(text, path, filepath.Base(path))
}

// relPaths returns paths relative to root when they are below it.
func relPaths(root string, paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = relPath(root, p)
	}
	return out
}

// relPath is path relative to root when it is below root.
func relPath(root, path string) string {
	return store.DisplayPath(root, path)
}

// retain drops failures for files that a full walk did not see: they are gone
// or no longer belong to the workspace.
func (f *fileFailures) retain(seen map[string]struct{}) {
	if f.count.Load() == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for path := range f.paths {
		if _, ok := seen[path]; !ok {
			delete(f.paths, path)
			f.changed.Store(true)
		}
	}
	f.count.Store(int32(len(f.paths)))
}

// reportFileFailures tells the user when the set of failed files changed since
// the last report. When it did not change, which is the usual case, it costs
// one atomic load.
func (c *IndexCoordinator) reportFileFailures(root string) {
	f := &c.failures
	if !f.changed.Load() {
		return
	}
	f.mu.Lock()
	if !f.changed.Swap(false) {
		f.mu.Unlock()
		return
	}
	paths := make([]string, 0, len(f.paths))
	for path := range f.paths {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	firstErr := ""
	if len(paths) > 0 {
		firstErr = f.paths[paths[0]]
	}
	f.mu.Unlock()

	if len(paths) == 0 {
		c.reporter.Clear(CondIndexFiles, "Dexter: the files that could not be indexed are indexed now.")
		return
	}
	their, they := "their", "they change"
	if len(paths) == 1 {
		their, they = "its", "it changes"
	}
	c.reporter.Set(CondIndexFiles, notify.Warning, fmt.Sprintf(
		"Dexter: %s cannot be indexed (%s: %s). Navigation does not find %s definitions. Dexter tries again when %s; run `dexter log` for details.",
		notify.Count(len(paths), "file", "files"), notify.Summarize(relPaths(root, paths)), firstErr, their, they))
}

// beginIndexBuild tells the user that an empty index is being built. A rebuild
// already has its own condition, which says why; a first build gets an Info
// message, as before. A workspace with no Elixir files stays empty, so every
// full pass over it starts as a cold build: it is told only once for each
// workspace, and later passes return a nil task, which reports nothing.
func (s *Server) beginIndexBuild() *notify.Task {
	r := s.index.reporter
	first := s.index.firstBuildReported.CompareAndSwap(false, true)
	if r.Active(CondIndexRebuild) {
		return r.Begin(CondIndexBuild, "Dexter: building the index", "parsing every Elixir file in the project", false)
	}
	if !first {
		return nil
	}
	// The progress shows the build in an editor that supports it; the
	// condition, and its clear, are for the others and for the CLI. The task
	// begins first, so that an editor that refuses progress is known as one
	// without it when the condition reaches it.
	task := r.Begin(CondIndexBuild, "Dexter: building the index", "parsing every Elixir file in the project", false)
	r.SetWith(CondIndexBuild, notify.Info, "Dexter: building the index for the first time; go-to-definition will be available shortly.",
		notify.SetOptions{ProgressFallback: true})
	return task
}

// indexBuildFailedUnindexed tells the user that the bulk build left an index
// that Dexter cannot use.
func (s *Server) indexBuildFailedUnindexed(task *notify.Task, err error) {
	r := s.index.reporter
	task.End("Dexter: the index could not be completed")
	r.Clear(CondIndexBuild, "")
	r.Clear(CondIndexRebuild, "")
	r.Set(CondIndexUnavailable, notify.Error, fmt.Sprintf(
		"Dexter: the index could not be completed (%v), so navigation, references, and completion do not work. Close your editors, run `dexter init --force` in the project, and open them again. If it happens again, please report it.", err))
}

// indexBuildFellBack tells the user that the fast build failed and the slow
// path is used.
func (s *Server) indexBuildFellBack(err error) {
	s.index.reporter.Set(CondIndexFallback, notify.Warning, fmt.Sprintf(
		"Dexter: the fast index build failed (%v), so Dexter indexes the files one by one, which is slower. Navigation is limited until it ends; run `dexter log` for details.", err))
}

// finishReindex ends the reports of one full-or-incremental pass. The clear
// messages say that the index works fully again, unless some files failed to
// write: then the rebuild clear is neutral, and the CondIndexFiles report
// that follows names the files.
func (s *Server) finishReindex(task *notify.Task, files, failed int, elapsed time.Duration) {
	r := s.index.reporter
	count := notify.Count(files, "file", "files")
	built := fmt.Sprintf("Dexter: index built (%s in %s).", count, elapsed)
	rebuilt := fmt.Sprintf("Dexter: the index rebuild is complete (%s in %s); navigation works fully again.", count, elapsed)
	if failed > 0 {
		notWritten := notify.Count(failed, "file", "files")
		built = fmt.Sprintf("Dexter: index built (%s in %s); %s could not be written.", count, elapsed, notWritten)
		rebuilt = fmt.Sprintf("Dexter: the index rebuild is complete (%s in %s), but %s could not be written; Dexter tries again.", count, elapsed, notWritten)
	}
	task.End(built)
	r.Clear(CondIndexFallback, "")
	if r.Clear(CondIndexRebuild, rebuilt) {
		r.Clear(CondIndexBuild, "")
	} else {
		r.Clear(CondIndexBuild, built)
	}
	s.index.reportFileFailures(s.projectRoot)
}

// reportStale tells the user that a pass could not walk or prune, and why.
//
// One failure alone is not shown: a flaky mount can fail one stat now and
// then, and a warning and an "up to date again" for each would only be noise.
// The second failure in a row shows it.
func (s *Server) reportStale(err error) {
	if s.index.staleFailures.Add(1) < 2 {
		log.Printf("Warning: the index cannot be brought up to date (%v); Dexter tries again later", err)
		return
	}
	s.index.reporter.Set(CondIndexStale, notify.Warning, fmt.Sprintf(
		"Dexter: the index cannot be brought up to date (%v). Dexter tries again later; until then, answers can be out of date.", err))
}

// ReportStale is reportStale for the workspace runtime, which holds back a
// batch of changes when the project root cannot be read.
func (s *Server) ReportStale(err error) { s.reportStale(err) }

// clearStale ends CondIndexStale after a pass that walked and pruned.
//
// A failure that was never shown is forgotten without a message.
func (s *Server) clearStale() {
	s.index.staleFailures.Store(0)
	s.index.reporter.Clear(CondIndexStale, "Dexter: the index is up to date again.")
}

// reconcileProgress shows progress for an incremental pass that turns out to
// be large. It starts only after reconcileProgressThreshold changed files, so
// the usual pass costs one comparison per changed file.
type reconcileProgress struct {
	reporter *notify.Reporter
	task     *notify.Task
	files    int
	last     time.Time
}

func (p *reconcileProgress) file() {
	p.files++
	if p.files < reconcileProgressThreshold {
		return
	}
	if p.task == nil {
		p.task = p.reporter.Begin("index.reconcile", "Dexter: updating the index",
			notify.Count(p.files, "changed file", "changed files")+" so far", true)
		p.last = time.Now()
		return
	}
	if p.files%100 == 0 && time.Since(p.last) >= time.Second {
		p.last = time.Now()
		p.task.Report(notify.Count(p.files, "changed file", "changed files")+" so far", -1)
	}
}

func (p *reconcileProgress) end(elapsed time.Duration) {
	if p.task != nil {
		p.task.End(fmt.Sprintf("Dexter: index updated (%s in %s).", notify.Count(p.files, "changed file", "changed files"), elapsed))
	}
}

// ReportStdlib tells the user whether the workspace has an Elixir standard
// library. It reads the root that every session shares, not what one session
// found: one editor can pass stdlibPath while another has no way to find it,
// and the second must not report a library that the workspace already has.
func (s *Server) ReportStdlib() {
	r := s.index.reporter
	if root := s.StdlibRoot(); root != "" {
		r.Clear(condStdlib, fmt.Sprintf("Dexter: found the Elixir standard library at %s; navigation into it works now.", root))
		return
	}
	r.Set(condStdlib, notify.Warning, "Dexter: cannot find the Elixir standard library, so Enum, String, and other stdlib modules do not resolve. Install the project's Elixir (`mise install`) or set the stdlibPath option. Then "+restartSteps)
}

// mixMissingMessage tells one editor that its session has no mix binary. Each
// session finds mix for itself and uses it for its own formatting, so the
// report goes to that editor only.
const mixMissingMessage = "Dexter: cannot find `mix`, so formatting does not work in this editor. Install the project's Elixir (`mise install`). Then " + restartSteps

// restartSteps restart the workspace daemon, which keeps the environment and
// the standard library that it started with. A plain `dexter stop` refuses
// while an editor is attached, so the editors close first.
const restartSteps = "close your editors, run `dexter stop` in the project, and open them again."

// otpMismatchRetry is how long a build root whose BEAM failed with an OTP
// mismatch uses mix format before Dexter tries the BEAM again, when nothing
// that can fix the mismatch changed first. A variable so tests can shrink it.
var otpMismatchRetry = 10 * time.Minute

// beamStartRetry is the first wait after a BEAM failed to start for another
// cause than an OTP mismatch, and beamStartRetryMax the longest: the wait
// doubles after each failure that nothing fixed. The cause can be one that
// the stamp does not see (a file that a plugin reads, a network share), so the
// longest wait is short. Variables so tests can shrink them.
var (
	beamStartRetry    = 15 * time.Second
	beamStartRetryMax = time.Minute
)

// beamFailure remembers a BEAM that failed to start, so that the requests
// that need it (format, Erlang hover and completion, the prewarm when a
// document opens) fall back at once instead of starting a VM that fails the
// same way each time.
type beamFailure struct {
	at       time.Time
	stamp    string // beamStamp when it failed
	otp      bool   // an OTP mismatch; reportBeamOTP reports it
	failures int    // consecutive failures with the same stamp
	proc     *beamProcess
	// checkedAt is when the stamp was last found unchanged. Guarded by
	// beamFailures.mu.
	checkedAt time.Time
}

// beamStampInterval is how long a stamp that was found unchanged is trusted
// without a new check. A stamp reads a directory entry for each compiled
// application, which costs more than 1 ms in a large umbrella, and requests
// that need the BEAM come often. A fix is seen at most this late. A variable
// so tests can change it.
var beamStampInterval = time.Second

// retryAfter is how long the failure holds when nothing that can fix it
// changes.
func (f *beamFailure) retryAfter() time.Duration {
	if f.otp {
		return otpMismatchRetry
	}
	delay := beamStartRetry
	for i := 1; i < f.failures && delay < beamStartRetryMax; i++ {
		delay *= 2
	}
	return min(delay, beamStartRetryMax)
}

// beamFailureKey identifies one BEAM: a build root started with one Elixir
// install. Sessions can find different mix binaries, and the failure of one
// says nothing about the other.
type beamFailureKey struct {
	buildRoot string
	mixBin    string
}

// beamFailures are the BEAMs that failed to start. They are shared by every
// session of the workspace, like the reporter: a failure seen by one editor
// holds for the others with the same Elixir install. mu is taken after
// Server.beamMu and is not held while the reporter or otpOutcomes are used.
type beamFailures struct {
	mu   sync.Mutex
	keys map[beamFailureKey]*beamFailure
	// forgotAt is the time of the last forget. A process that started before
	// it is not recorded: its failure can be the one that a fix ended, and
	// its record can come late, from the goroutine that waits for its exit.
	forgotAt time.Time
}

// forget drops every remembered failure, so that the next request tries the
// BEAM again. It runs when something that can fix a failure changes and no
// stamp sees it reliably (mix.exs, mix.lock, a compile), and when an editor
// connects, which is what a user does after a fix.
func (f *beamFailures) forget() {
	f.mu.Lock()
	f.keys = nil
	f.forgotAt = time.Now()
	f.mu.Unlock()
}

// otpApplyHook runs between the decision of reportBeamOTP and its Set or Clear.
// Tests use it to force an order of concurrent formats.
var otpApplyHook func()

func (s *Server) beamFailureKey(buildRoot string) beamFailureKey {
	return beamFailureKey{buildRoot: buildRoot, mixBin: s.mixBin}
}

// beamStartKey is the condition of a BEAM that cannot start for another cause
// than an OTP mismatch.
func beamStartKey(k beamFailureKey) string {
	return condBeamStart + ":" + k.buildRoot + " mix=" + k.mixBin
}

// beamStamp identifies what can fix a BEAM that cannot start for a build root:
// the Elixir and mix binaries, the erl that the elixir script runs, the
// _build directory, and the compiled applications in it (the mtime of each
// ebin directory moves when a compile writes a BEAM). It reads a few
// directories and stats one entry for each application, only while a failure
// is remembered.
func (s *Server) beamStamp(buildRoot string) string {
	var b strings.Builder
	elixir := filepath.Join(filepath.Dir(s.mixBin), "elixir")
	fmt.Fprint(&b, s.mixBin, statFileStamp(elixir), statFileStamp(s.mixBin))
	if erl, err := exec.LookPath("erl"); err == nil {
		if resolved, err := filepath.EvalSymlinks(erl); err == nil {
			erl = resolved
		}
		fmt.Fprint(&b, "|", erl, statFileStamp(erl))
	}
	build := filepath.Join(buildRoot, "_build")
	fmt.Fprint(&b, "|", statFileStamp(build))
	h := fnv.New64a()
	envs, _ := os.ReadDir(build)
	for _, env := range envs {
		lib := filepath.Join(build, env.Name(), "lib")
		_, _ = fmt.Fprint(h, env.Name(), statFileStamp(lib))
		apps, _ := os.ReadDir(lib)
		for _, app := range apps {
			_, _ = fmt.Fprint(h, app.Name(), statFileStamp(filepath.Join(lib, app.Name(), "ebin")))
		}
	}
	fmt.Fprintf(&b, "|%x", h.Sum64())
	return b.String()
}

// errOTPMismatch marks a mix format that failed with an OTP mismatch.
var errOTPMismatch = errors.New("Elixir/OTP version mismatch")

// rememberBeamFailure records that bp, the BEAM of buildRoot, failed to start,
// so that it is not started again on each request. The same process is
// recorded once, however many callers see it fail. A failure other than an
// OTP mismatch is reported once, as a Warning for the build root and the
// Elixir install; a repeated failure only updates its text. A failure with
// another cause than the last one ends the report of the last one, so that no
// report keeps a cause that is gone.
func (s *Server) rememberBeamFailure(buildRoot string, bp *beamProcess, otp bool, reason string) {
	key := s.beamFailureKey(buildRoot)
	stamp := s.beamStamp(buildRoot)
	f := &s.index.beamFailures
	f.mu.Lock()
	if f.keys == nil {
		f.keys = make(map[beamFailureKey]*beamFailure)
	}
	if bp != nil && !bp.startedAt.After(f.forgotAt) {
		f.mu.Unlock()
		return
	}
	previous := f.keys[key]
	if previous != nil && previous.proc == bp && previous.otp == otp && (bp != nil || time.Since(previous.at) < previous.retryAfter()) {
		f.mu.Unlock()
		return
	}
	failure := &beamFailure{at: time.Now(), stamp: stamp, otp: otp, failures: 1, proc: bp, checkedAt: time.Now()}
	if previous != nil && previous.stamp == stamp && previous.otp == otp {
		failure.failures = previous.failures + 1
	}
	f.keys[key] = failure
	causeChanged := previous != nil && previous.otp != otp
	f.mu.Unlock()

	if reason == "" {
		reason = "no reason given"
	}
	log.Printf("BEAM: the process for %s (mix %s) failed to start (%s); Dexter tries again when the Elixir or Erlang install, mix.exs, mix.lock, or the compiled files in _build change, when an editor connects, or after %s", buildRoot, s.mixBin, reason, failure.retryAfter())
	r := s.index.reporter
	if otp {
		if causeChanged {
			r.Clear(beamStartKey(key), "")
		}
		return
	}
	if causeChanged {
		o := &s.index.otp
		o.mu.Lock()
		delete(o.fallbackWorks, buildRoot)
		r.Clear(condOTP+":"+buildRoot, "")
		o.mu.Unlock()
	}
	r.Set(beamStartKey(key), notify.Warning, fmt.Sprintf(
		"Dexter: the fast formatter cannot start in %s (%s). Dexter uses the slower `mix format`; hover and completion for Erlang and generated functions are limited. Run `dexter log` for details. Dexter tries again after a compile, or within %s.",
		s.rootWords(buildRoot), reason, notify.Duration(beamStartRetryMax)))
}

// beamFailureHolds reports whether the BEAM of buildRoot, with the mix of this
// session, failed to start, and nothing that can fix it changed since, and it
// has not been long enough to try again.
func (s *Server) beamFailureHolds(buildRoot string, otpOnly bool) bool {
	f := &s.index.beamFailures
	f.mu.Lock()
	failure := f.keys[s.beamFailureKey(buildRoot)]
	if failure == nil || (otpOnly && !failure.otp) || time.Since(failure.at) >= failure.retryAfter() {
		f.mu.Unlock()
		return false
	}
	if time.Since(failure.checkedAt) < beamStampInterval {
		f.mu.Unlock()
		return true
	}
	stamp := failure.stamp
	f.mu.Unlock()
	if stamp != s.beamStamp(buildRoot) {
		return false
	}
	f.mu.Lock()
	failure.checkedAt = time.Now()
	f.mu.Unlock()
	return true
}

// beamStarted ends a startup failure of buildRoot, with the mix of this
// session, after a BEAM became ready.
func (s *Server) beamStarted(buildRoot string) {
	key := s.beamFailureKey(buildRoot)
	f := &s.index.beamFailures
	f.mu.Lock()
	if failure := f.keys[key]; failure != nil && !failure.otp {
		delete(f.keys, key)
	}
	f.mu.Unlock()
	s.index.reporter.Clear(beamStartKey(key), fmt.Sprintf("Dexter: the fast formatter starts again in %s.", s.rootWords(buildRoot)))
}

// otpOutcomes is the last mix format fallback outcome of each Mix project on a
// build root whose BEAM failed with an OTP mismatch: true when it formatted,
// false when it failed with the same mismatch. It is shared by every session,
// like the reporter, and mu orders each update with the Set or Clear that it
// decides, so an older decision cannot apply after a newer one. mu is taken
// before the reporter's lock, which is a leaf: the reporter only queues.
// Memory is bounded by the build roots and Mix projects of the workspace; a
// build root's outcomes go when its BEAM formats.
type otpOutcomes struct {
	mu            sync.Mutex
	fallbackWorks map[string]map[string]bool // build root → Mix project → works
}

// reportBeamOTP tells the user about an OTP mismatch of the BEAM of buildRoot
// after the mix format fallback of mixRoot ran with result err.
//
// The Warning that formatting is only slower belongs to the build root, which
// the Mix projects of an umbrella share, so it depends on all of them. It is
// active while at least one project's last fallback worked. It is cleared,
// without a message, only when no project's fallback works: each of those
// projects then has its own Error from reportFormatFailure, and the Warning
// would contradict them. A fallback failure for another cause, such as a
// syntax error, changes nothing. Setting an active Warning sends nothing, so
// saves in any order do not repeat it.
func (s *Server) reportBeamOTP(buildRoot, mixRoot string, err error) {
	if !s.beamFailureHolds(buildRoot, true) {
		return
	}
	fix := otpFix()

	o := &s.index.otp
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fallbackWorks == nil {
		o.fallbackWorks = make(map[string]map[string]bool)
	}
	outcomes := o.fallbackWorks[buildRoot]
	if outcomes == nil {
		outcomes = make(map[string]bool)
		o.fallbackWorks[buildRoot] = outcomes
	}
	switch {
	case err == nil:
		outcomes[mixRoot] = true
	case errors.Is(err, errOTPMismatch):
		outcomes[mixRoot] = false
	}
	anyWorks, known := false, len(outcomes) > 0
	for _, works := range outcomes {
		anyWorks = anyWorks || works
	}
	if otpApplyHook != nil {
		otpApplyHook()
	}

	key := condOTP + ":" + buildRoot
	switch {
	case anyWorks:
		s.index.reporter.Set(key, notify.Warning, fmt.Sprintf(
			"Dexter: Elixir in %s needs a newer Erlang/OTP, so the fast formatter cannot start; formatting uses the slower `mix format`. %s",
			s.rootWords(buildRoot), fix))
	case known:
		s.index.reporter.Clear(key, "")
	}
}

// reportBeamFormatWorks clears the formatter conditions after the persistent
// BEAM formatted a file. Only this ends an OTP mismatch of the build root: a
// mix format fallback works around the mismatch and does not fix it.
//
// Conditions are kept for each project: in an umbrella or a monorepo, one
// project can fail to format while another works, and a success in one must
// not clear, or set again, the report of the other.
func (s *Server) reportBeamFormatWorks(mixRoot, buildRoot string) {
	r := s.index.reporter
	formatter := r.Clear(condFormatter+":"+mixRoot, "")
	o := &s.index.otp
	o.mu.Lock()
	delete(o.fallbackWorks, buildRoot)
	otpCleared := r.Clear(condOTP+":"+buildRoot, "")
	o.mu.Unlock()
	if otpCleared {
		r.Notify(notify.Info, fmt.Sprintf("Dexter: the fast formatter works again in %s.", s.rootWords(buildRoot)))
		return
	}
	if formatter {
		r.Notify(notify.Info, fmt.Sprintf("Dexter: formatting works again in %s.", s.rootWords(mixRoot)))
	}
}

// reportMixFormatWorks clears the report that formatting does not work in
// mixRoot after a mix format succeeded there.
func (s *Server) reportMixFormatWorks(mixRoot string) {
	s.index.reporter.Clear(condFormatter+":"+mixRoot, fmt.Sprintf("Dexter: formatting works again in %s.", s.rootWords(mixRoot)))
}

// reportFormatFailure tells the user that formatting cannot run in one Mix
// project. A syntax error in the user's code is not a failure of Dexter: it
// already shows as a diagnostic, or mix reports it.
func (s *Server) reportFormatFailure(mixRoot string, err error, stderr string) {
	if isUserCodeFormatError(stderr) {
		return
	}
	if isOTPMismatch(stderr) {
		s.index.reporter.Set(condFormatter+":"+mixRoot, notify.Error, fmt.Sprintf(
			"Dexter: formatting does not work in %s: its Elixir needs a newer Erlang/OTP. %s", s.rootWords(mixRoot), otpFix()))
		return
	}
	detail := err.Error()
	if line := firstErrorLine(stderr); line != "" {
		detail = line
	}
	s.index.reporter.Set(condFormatter+":"+mixRoot, notify.Warning, fmt.Sprintf(
		"Dexter: formatting does not work in %s: `mix format` failed (%s). Make sure that the project compiles and its formatter plugins are installed (`mix deps.get`); run `dexter log` for details.", s.rootWords(mixRoot), detail))
}

// isUserCodeFormatError reports whether mix format failed because of the code
// it had to format.
func isUserCodeFormatError(stderr string) bool {
	for _, marker := range []string{"SyntaxError", "TokenMissingError", "MismatchedDelimiterError"} {
		if strings.Contains(stderr, marker) {
			return true
		}
	}
	return false
}

func firstErrorLine(stderr string) string {
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			if len(line) > 200 {
				line = line[:200] + "..."
			}
			return line
		}
	}
	return ""
}

// renameFailures collects the files that one rename could not change. Writes
// run in parallel, so it is safe for concurrent use.
type renameFailures struct {
	mu      sync.Mutex
	paths   []string
	first   string
	changed int      // files the rename did change on disk
	notes   []string // more that the user must know
}

func (f *renameFailures) add(path string, err error) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.paths) == 0 {
		f.first = errText(err)
	}
	f.paths = append(f.paths, path)
}

func (f *renameFailures) note(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notes = append(f.notes, text)
}

// message is the report of f, or "" when every file changed.
func (f *renameFailures) message() string {
	f.mu.Lock()
	paths := append([]string(nil), f.paths...)
	first := f.first
	changed := f.changed
	notes := append([]string(nil), f.notes...)
	f.mu.Unlock()
	if len(paths) == 0 {
		return ""
	}
	sort.Strings(paths)
	they, use, them := "They", "use", "them"
	if len(paths) == 1 {
		they, use, them = "It", "uses", "it"
	}
	msg := fmt.Sprintf(
		"Dexter: the rename could not change %s: %s (%s). %s still %s the old name",
		notify.Count(len(paths), "file", "files"), notify.Summarize(paths), first, they, use)
	switch {
	case changed == 1:
		msg += "; the other file has the new name"
	case changed > 1:
		msg += fmt.Sprintf("; the other %d files have the new name", changed)
	}
	msg += fmt.Sprintf(". Fix %s by hand or undo the rename; run `dexter log` for details.", them)
	for _, n := range notes {
		msg += " " + n + "."
	}
	return msg
}

// rootWords names a project directory for the user: "this project" for the
// project root, else its path relative to the root ("apps/web").
func (s *Server) rootWords(dir string) string {
	if s.projectRoot != "" && filepath.Clean(dir) == filepath.Clean(s.projectRoot) {
		return "this project"
	}
	return relPath(s.projectRoot, dir)
}

// otpFix is the advice for an Elixir install that needs a newer Erlang/OTP
// than the one that runs. The error does not name the OTP, and starting erl
// to ask would cost a BEAM start, so the mise hint keeps a placeholder.
func otpFix() string {
	return "Update Erlang, or use an Elixir build for your OTP (mise: `elixir@<version>-otp-<your OTP>`)."
}
