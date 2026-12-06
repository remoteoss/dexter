package mcp

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/remoteoss/dexter/internal/daemon"
	"github.com/remoteoss/dexter/internal/lsp"
	"github.com/remoteoss/dexter/internal/notify"
)

// The texts in this file are for an agent, not for an editor user: the
// condition messages of internal/workspace, internal/lsp, and the daemon tell
// the user to restart an editor or to read its log, which an agent cannot do.
// Each known condition key gets a short text with the next step; an unknown
// key falls back to the editor's message.

// Condition keys that internal/lsp and internal/workspace do not export.
const (
	condStdlib        = "stdlib"
	condRoot          = "root"
	condWatch         = "watcher"
	condWatchCoverage = "watcher.coverage"
	condWatchFallback = "watcher.fallback"
)

// indexBuilding reports whether a condition says that the index is being
// built (first build, rebuild, or the file-by-file fallback), and the words
// for it.
func indexBuilding(c notify.Condition) (string, bool) {
	switch c.Key {
	case lsp.CondIndexBuild:
		return "being built", true
	case lsp.CondIndexRebuild:
		return "being rebuilt", true
	case lsp.CondIndexFallback:
		return "being built file by file (the fast build failed)", true
	}
	return "", false
}

// conditionNote is the agent's text for one condition, as a "Note:" line.
func (h *Handler) conditionNote(c notify.Condition) string {
	if state, ok := indexBuilding(c); ok {
		return fmt.Sprintf("Note: the index is %s; answers can be incomplete. Retry in a minute.", state)
	}
	switch c.Key {
	case lsp.CondIndexUnavailable:
		return "Note: the index cannot be used, so answers can be empty or incomplete. Run `dexter log` for the cause."
	case lsp.CondIndexStale:
		return "Note: the index cannot be brought up to date for now, so answers can be out of date. Dexter retries by itself; run `dexter log` for the cause."
	case daemon.CondIndexReplaced:
		if c.Severity == notify.Error {
			return "Note: another process keeps replacing the index file, so answers can be out of date. Ask the user to stop the other Dexter process (for example an editor that runs Dexter 0.7.x), then run `dexter stop --force` in the project."
		}
		return "Note: another process replaced the index file, so Dexter restarted the index; answers can be incomplete. Retry in a minute."
	case condRoot:
		return "Note: the project root is not an Elixir project (no mix.exs or .git, or the home directory), so the index covers every file below it."
	case condWatch:
		return "Note: file watching does not work now, so changes made outside an editor are not indexed. Call dexter_reindex after changing files; Dexter retries watching by itself."
	case condWatchCoverage:
		return "Note: some directories cannot be watched (often the system's file watch limit); call dexter_reindex after changing files there. Run `dexter log` for the cause."
	case condWatchFallback:
		return "Note: the native file watcher is not available, so Dexter watches each directory on its own; in a very large project some directories can stay unwatched."
	}
	return fmt.Sprintf("Note (%s): %s", c.Severity, strings.TrimPrefix(c.Message, "Dexter: "))
}

// plural renders n with the singular or plural noun.
func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}
