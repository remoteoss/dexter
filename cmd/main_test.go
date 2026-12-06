package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/remoteoss/dexter/internal/daemon"
	"github.com/remoteoss/dexter/internal/store"
)

func TestWaitForDaemonStopBoundsProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	replacementPID, err := waitForDaemonStop(ctx, 42, func(probeCtx context.Context) stopProbeResult {
		if _, ok := probeCtx.Deadline(); !ok {
			t.Error("post-shutdown probe has no deadline")
		}
		<-probeCtx.Done()
		return stopProbeResult{running: true, pid: 42}
	})
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("waitForDaemonStop took %v, want a bounded wait", elapsed)
	}
	if replacementPID != 0 {
		t.Fatalf("replacement pid = %d, want 0", replacementPID)
	}
	if err == nil || !strings.Contains(err.Error(), "dexter stop --force") {
		t.Fatalf("error = %v, want a force-stop recommendation", err)
	}
}

// A deleted target resolves its workspace from the nearest ancestor that still
// exists, never from the missing path itself.
func TestFindProjectRootWithMissingStartsFromExistingAncestor(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "mix.exs"), []byte("defmodule P.MixProject do\nend\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, missing := range []string{
		filepath.Join(root, "lib", "gone.ex"),
		filepath.Join(root, "lib", "deleted", "tree", "gone.ex"),
		filepath.Join(root, "gone"),
	} {
		if got := findProjectRoot(missing, true); got != root {
			t.Errorf("root for %s = %s, want %s", missing, got, root)
		}
	}

	// With no project around it, the root is what the ancestor resolves to on
	// its own, which is an existing directory rather than the deleted file.
	elsewhere := t.TempDir()
	if got, want := findProjectRoot(filepath.Join(elsewhere, "a", "gone.ex"), true), findProjectRoot(elsewhere, false); got != want {
		t.Errorf("root outside a project = %s, want %s", got, want)
	}
}

// captureStderr runs fn with os.Stderr sent to a pipe and returns what it
// wrote.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = saved }()
	fn()
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// A rebuilding or unusable index is stated on the CLI, so that an answer from
// it is not taken as complete. --quiet hides the warning, never the error.
func TestIndexNotesAreStatedOnStderr(t *testing.T) {
	t.Setenv("DEXTER_QUIET", "")
	notes := []daemon.Note{
		{Key: "index.build", Severity: "info", Message: "Dexter: building the index for the first time"},
		{Key: "index.rebuild", Severity: "warning", Message: "Dexter: the index was written by a newer Dexter build. Rebuilding it now."},
		{Key: "index.unavailable", Severity: "error", Message: "Dexter: the index could not be completed."},
	}
	got := captureStderr(t, func() {
		printIndexNotes(notes, queryOptions{})
		warnIfIndexBuilding(false, notes, queryOptions{})
	})
	want := "note: the index was written by a newer Dexter build. Rebuilding it now.\nerror: the index could not be completed.\n"
	if got != want {
		t.Errorf("stderr =\n%q\nwant\n%q", got, want)
	}
	quiet := captureStderr(t, func() { printIndexNotes(notes, queryOptions{quiet: true}) })
	if quiet != "error: the index could not be completed.\n" {
		t.Errorf("quiet stderr = %q", quiet)
	}
	building := captureStderr(t, func() { warnIfIndexBuilding(false, notes[:1], queryOptions{}) })
	if !strings.Contains(building, "still building") {
		t.Errorf("a first build is not stated: %q", building)
	}
}

// A file that could not be indexed during the first build does not say that
// the build is still running, so it must not hide the note that does.
func TestFileFailureDoesNotHideTheBuildingNote(t *testing.T) {
	t.Setenv("DEXTER_QUIET", "")
	notes := []daemon.Note{
		{Key: "index.build", Severity: "info", Message: "Dexter: building the index for the first time"},
		{Key: "index.files", Severity: "warning", Message: "Dexter: 1 file could not be indexed: /p/lib/a.ex"},
	}
	got := captureStderr(t, func() { warnIfIndexBuilding(false, notes, queryOptions{}) })
	if !strings.Contains(got, "still building") {
		t.Errorf("the building note is hidden: %q", got)
	}
}

// Regression: the MCP fallback root and the roots that MCP clients give were
// resolved by two different searches (one treated mix.exs as a marker, one did
// not), so a session with roots and a session without them could start two
// daemons for one directory. Both now use the CLI's search.
func TestMCPRootsResolveLikeCLI(t *testing.T) {
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "mix.exs"), []byte("defmodule App.MixProject do\nend\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(project, "lib")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg, err := mcpConfig(sub, false)
	if err != nil {
		t.Fatal(err)
	}
	want := findProjectRoot(sub, false)
	if cfg.Root != want {
		t.Errorf("fallback root = %q, want the CLI root %q", cfg.Root, want)
	}
	negotiated, err := cfg.ResolveRoot(sub)
	if err != nil {
		t.Fatal(err)
	}
	if negotiated != want {
		t.Errorf("negotiated root = %q, want the CLI root %q", negotiated, want)
	}
	if cfg.FallbackErr != nil {
		t.Errorf("a Mix project was refused as the fallback root: %v", cfg.FallbackErr)
	}
}

// A launch directory that is not a project is not indexed when the MCP client
// gives no root.
func TestMCPFallbackRefusesNonProject(t *testing.T) {
	cfg, err := mcpConfig(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FallbackErr == nil || !strings.Contains(cfg.FallbackErr.Error(), "does not look like an Elixir project") {
		t.Errorf("FallbackErr = %v, want a refusal", cfg.FallbackErr)
	}
	explicit, err := mcpConfig(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	if explicit.FallbackErr != nil {
		t.Errorf("an explicit root was refused: %v", explicit.FallbackErr)
	}
}

// Regression: a client root that was not a project (or was the home
// directory) started a daemon that indexed all of it. It is refused like the
// launch directory, so the frontend skips it as unusable.
func TestMCPClientRootRefusesNonProject(t *testing.T) {
	cfg, err := mcpConfig(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	plain := t.TempDir()
	if _, err := cfg.ResolveRoot(plain); err == nil || !strings.Contains(err.Error(), "does not look like an Elixir project") {
		t.Errorf("ResolveRoot(%s) error = %v, want a refusal", plain, err)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	if _, err := cfg.ResolveRoot(home); err == nil || !strings.Contains(err.Error(), "home directory") {
		t.Errorf("ResolveRoot(home) error = %v, want a refusal", err)
	}
}

// Regression: --quiet and DEXTER_QUIET did not hide the note about old indexes
// above the project, though quiet hides every warning.
func TestQuietHidesStrayIndexNote(t *testing.T) {
	_, _, shop := pruneTree(t)
	t.Setenv("DEXTER_QUIET", "")
	loud := captureStderr(t, func() { requireProjectRoot(shop, false, false) })
	if !strings.HasPrefix(loud, "note: 2 old Dexter indexes above this project (4 MB) are unused; `dexter prune --delete` frees them") {
		t.Errorf("stray note = %q", loud)
	}
	if quiet := captureStderr(t, func() { requireProjectRoot(shop, false, true) }); quiet != "" {
		t.Errorf("--quiet printed %q", quiet)
	}
	t.Setenv("DEXTER_QUIET", "1")
	if quiet := captureStderr(t, func() { requireProjectRoot(shop, false, false) }); quiet != "" {
		t.Errorf("DEXTER_QUIET printed %q", quiet)
	}
}

func TestStrayIndexNoteForOneIndex(t *testing.T) {
	got := strayIndexNote([]store.StrayIndex{{Dir: "/home/u/code", Bytes: 1 << 20}})
	want := "note: an old Dexter index at " + store.DBDir("/home/u/code") + " (1 MB) is unused; `dexter prune --delete` frees it"
	if got != want {
		t.Errorf("note = %q, want %q", got, want)
	}
}

// -y is the harm that the check prevents for the home directory and for a
// folder of repositories, so only the plain refusal offers it.
func TestProjectRootRefusalHints(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := projectRootRefusal(home); err == nil || strings.Contains(err.Error(), "--yes") || !strings.Contains(err.Error(), "hint: run in a project, or pass --root <project>") {
		t.Errorf("home refusal = %v", err)
	}

	plain := t.TempDir()
	if err := projectRootRefusal(plain); err == nil || !strings.Contains(err.Error(), "-y/--yes") {
		t.Errorf("plain refusal = %v", err)
	}

	ws := t.TempDir()
	for _, d := range []string{".git", "a/.git", "b/.git"} {
		if err := os.MkdirAll(filepath.Join(ws, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"a/mix.exs", "b/mix.exs"} {
		if err := os.WriteFile(filepath.Join(ws, f), []byte("defmodule P.MixProject do\nend\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := ws + " holds 2 projects, not one\nhint: run in one of them, for example --root " + filepath.Join(ws, "a")
	if err := projectRootRefusal(ws); err == nil || err.Error() != want {
		t.Errorf("container refusal = %v, want %q", err, want)
	}

	project := filepath.Join(ws, "a")
	if err := projectRootRefusal(project); err != nil {
		t.Errorf("a project is refused: %v", err)
	}
}

func TestFormatElapsed(t *testing.T) {
	for d, want := range map[time.Duration]string{0: "0s", 412 * time.Microsecond: "412µs", 41234 * time.Microsecond: "41.2ms", 688123 * time.Microsecond: "688ms", 1500 * time.Millisecond: "1.5s", 16747 * time.Millisecond: "16.747s"} {
		if got := formatElapsed(d); got != want {
			t.Errorf("formatElapsed(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestStoppedMessageNamesPids(t *testing.T) {
	if got := stoppedMessage([]int{42}); got != "Stopped workspace daemon (pid 42)" {
		t.Errorf("one = %q", got)
	}
	if got := stoppedMessage([]int{42, 43}); got != "Stopped 2 workspace daemons (pids 42, 43)" {
		t.Errorf("two = %q", got)
	}
}
