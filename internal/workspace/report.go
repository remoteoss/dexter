package workspace

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"github.com/remoteoss/dexter/internal/notify"
	"github.com/remoteoss/dexter/internal/store"
)

// Condition keys of the workspace runtime. The index keys are in package lsp,
// which also clears them.
const (
	condRoot          = "root"
	condWatch         = "watcher"
	condWatchCoverage = "watcher.coverage"
	condWatchFallback = "watcher.fallback"
	condStrayIndex    = "root.stray-index"
)

// reportRoot warns when the workspace root does not look like a project, and
// about old indexes above it that no session uses (they can be very large). An
// editor decides what it opens, so Dexter serves the directory anyway; the
// warning is shown in every editor that attaches, because each of them pays for
// the index.
func reportRoot(root string, reporter *notify.Reporter) {
	if msg := store.StrayIndexMessage(store.StrayIndexesAbove(root)); msg != "" {
		reporter.Set(condStrayIndex, notify.Warning, msg)
	}
	var notProject *store.NotProjectError
	if !errors.As(store.NonProjectRootError(root), &notProject) {
		return
	}
	if notProject.Home {
		reporter.Set(condRoot, notify.Warning,
			"Dexter: the editor opened your home directory, not a project. Dexter indexes it anyway, which can take a long time. Open the project directory instead, or "+rootFlagHint)
		return
	}
	reporter.Set(condRoot, notify.Warning, fmt.Sprintf(
		"Dexter: %s has no mix.exs or .git, so it is probably not an Elixir project. Dexter indexes every file below it, which can be slow. Open the project directory instead, or %s", filepath.Base(root), rootFlagHint))
}

// rootFlagHint is the other way to give Dexter the project.
const rootFlagHint = "add --root <path> to the editor's dexter command."

// relError is the text of err with the paths below root relative to it.
func relError(root string, err error) string {
	return strings.ReplaceAll(err.Error(), root+string(filepath.Separator), "")
}

// indexPath is the index file relative to the project root.
var indexPath = filepath.Join(".dexter", "dexter.db")

// damagedIndexMessage explains an index that was damaged and was deleted for
// a rebuild.
func damagedIndexMessage(root string, err error) string {
	return fmt.Sprintf(
		"Dexter: the index (%s) is damaged (%s), so Dexter deleted it and is rebuilding it now. Navigation is limited until the rebuild ends.",
		indexPath, relError(root, err))
}

// lockedIndexMessage explains an index that another process kept locked. The
// SQLite error is in the log. `dexter stop --force` stops every daemon of the
// project, also one of another Dexter build.
func lockedIndexMessage() string {
	return fmt.Sprintf(
		"Dexter: another process locks the index (%s). If `dexter init` runs, wait for it to finish. If not, run `dexter stop --force` in the project, then restart the editor.",
		indexPath)
}

// otherOpenFailureMessage explains an index that could not be opened for a
// cause that a rebuild does not fix, such as permissions or a full disk.
func otherOpenFailureMessage(root string, err error) string {
	return fmt.Sprintf(
		"Dexter: cannot open the index (%s: %s), and Dexter did not delete it. Fix the cause (for example the permissions of .dexter, free disk space, or the open-file limit), then restart the editor. To start with an empty index, delete .dexter.",
		indexPath, relError(root, err))
}

// versionMismatchMessage explains an index that was written by another index
// version and must be rebuilt. again is set when this build upgraded the index
// before, so an older build rebuilt it since.
func versionMismatchMessage(stored, current int, again bool) string {
	switch {
	case again:
		return "Dexter: an older dexter rebuilt this project's index, so Dexter rebuilds it again now. An editor or terminal still runs the older dexter: upgrade it (`mise upgrade aqua:remoteoss/dexter` or `brew upgrade dexter-lsp`) and restart that editor."
	case stored == 0:
		return "Dexter: the last index build did not finish, so Dexter rebuilds the index now. Navigation is limited until it ends."
	case stored > current:
		return "Dexter: the index was written by a newer Dexter build; rebuilding it for this one. Use the same dexter in every editor and terminal for this project."
	default:
		return "Dexter: the index is from an older Dexter; rebuilding it now (once after an upgrade). Navigation is limited until it ends. If an editor was open before the upgrade, restart it."
	}
}

// reportWatchUnavailable tells the user that native file watching does not
// work. The runtime retries; a retry that fails again sends nothing new.
func (r *Runtime) reportWatchUnavailable(err error) {
	r.Reporter().Set(condWatch, notify.Warning, fmt.Sprintf(
		"Dexter: cannot watch the project's files (%s). Changes made outside the editor (git checkout, generators, other editors) are not indexed; Dexter tries again every %s. Files that you save in the editor are still indexed.",
		relError(r.root, err), notify.Duration(watchRetryInterval)))
}

// reportWatcherStarted ends an unavailable-watcher condition and reports what
// the new watcher cannot do.
func (r *Runtime) reportWatcherStarted(w *Watcher) {
	reporter := r.Reporter()
	reporter.Clear(condWatch, "Dexter: file watching works again; Dexter is checking the files that changed in the meantime.")
	if err := w.Fallback(); err != nil {
		// Nothing for the user to do: the coverage condition tells when a
		// directory cannot be watched. The cause is in the log.
		log.Printf("Watcher: %s; watching each directory instead", relError(r.root, err))
		reporter.SetWith(condWatchFallback, notify.Info,
			"Dexter: macOS file events are not available; Dexter watches each directory instead.",
			notify.SetOptions{NoReplay: true})
	}
	r.reportCoverage()
}

// reportCoverage tells the user when directories cannot be watched, and when
// the watcher covers the whole project again. It reads the state of the
// watcher itself, under coverageMu, and does not trust a value that a caller
// read before: the watcher can restore its last directory between that read
// and the report, and its own report could then come first and leave a warning
// that never ends. Each call reports the state at that time, so the last call
// is always right.
func (r *Runtime) reportCoverage() {
	r.coverageMu.Lock()
	defer r.coverageMu.Unlock()
	r.watcherMu.RLock()
	w := r.watcher
	r.watcherMu.RUnlock()
	if w == nil {
		return // reportWatcherStarted reports when the watcher is in place
	}
	reporter := r.Reporter()
	if !w.Degraded() {
		reporter.Clear(condWatchCoverage, "Dexter: all directories of the project can be watched again; Dexter is checking the files that changed in the meantime.")
		return
	}
	failed := w.FailedDirectories()
	shown := make([]string, len(failed))
	for i, dir := range failed {
		shown[i] = relError(r.root, errors.New(dir))
	}
	what, them := "some directories cannot", "them"
	if len(failed) == 1 {
		what, them = fmt.Sprintf("1 directory (%s) cannot", shown[0]), "it"
	} else if len(failed) > 1 {
		what = fmt.Sprintf("%d directories (%s) cannot", len(failed), notify.Summarize(shown))
	}
	reporter.Set(condWatchCoverage, notify.Warning, fmt.Sprintf(
		"Dexter: %s be watched, often because of the system's file watch limit. Changes made in %s outside the editor are not indexed; Dexter tries again every %s. Run `dexter log` for details.",
		what, them, notify.Duration(watchRetryInterval)))
}
