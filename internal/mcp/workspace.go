package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/remoteoss/dexter/internal/lsp"
	"github.com/remoteoss/dexter/internal/notify"
	"github.com/remoteoss/dexter/internal/version"
)

type WorkspaceParams struct {
	ProjectParam
}

func (h *Handler) workspace(ctx context.Context, args WorkspaceParams) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "Dexter %s\n", version.Version)
	fmt.Fprintf(&b, "Project root: %s\n", h.projectRoot)

	if projects := findMixProjects(h.projectRoot); len(projects) > 0 {
		fmt.Fprintf(&b, "\nMix projects:\n")
		for _, p := range projects {
			fmt.Fprintf(&b, "  %s\n", p)
		}
	} else {
		fmt.Fprintf(&b, "\nNo mix.exs found at the project root. The index may cover a plain directory of Elixir files.\n")
	}

	st, err := h.rt.IndexStatus()
	if err != nil {
		return "", fmt.Errorf("reading index status: %w", err)
	}
	if st.StdlibRoot != "" {
		fmt.Fprintf(&b, "\nElixir stdlib: %s (indexed; stdlib symbols resolve in lookups)\n", st.StdlibRoot)
	} else {
		fmt.Fprintf(&b, "\nElixir stdlib: not found, so stdlib modules (Enum, String, ...) do not resolve. Ask the user to install the project's Elixir version (for example `mise install`) or to set DEXTER_ELIXIR_LIB_ROOT.\n")
	}

	files := plural(st.Files, "file", "files")
	if st.StdlibRoot != "" {
		if stdlib, ok := h.stdlibFiles(st.StdlibRoot); ok && stdlib > 0 {
			files = fmt.Sprintf("%s (%d stdlib)", plural(st.Files-stdlib, "project file", "project files"), stdlib)
		}
	}
	fmt.Fprintf(&b, "\nIndex: %s, %s, %s\n", files, plural(st.Definitions, "definition", "definitions"), plural(st.References, "reference", "references"))
	conditions := h.rt.Reporter().Conditions()
	fmt.Fprintf(&b, "%s\n", indexState(st.Ready, conditions))
	if st.IndexVersion != st.ExpectedIndexVersion && st.Ready {
		fmt.Fprintf(&b, "WARNING: the running Dexter daemon uses an index format that this dexter does not. Ask the user to run `dexter stop --force` in the project; the next call starts a current daemon.\n")
	}
	if st.Watching {
		fmt.Fprintf(&b, "\nThe index follows file changes and git branch switches.\n")
	} else {
		fmt.Fprintf(&b, "\nFile watching is not active, so the index updates only on git branch switches, editor saves, and dexter_reindex. Call dexter_reindex after changing files.\n")
	}

	var listed []string
	for _, c := range conditions {
		if c.Key == condStdlib && st.StdlibRoot == "" {
			// The stdlib line says it.
			continue
		}
		if n := h.conditionNote(c); strings.HasPrefix(n, "Note: ") {
			listed = append(listed, strings.TrimPrefix(n, "Note: "))
		} else {
			listed = append(listed, fmt.Sprintf("%s: %s", c.Severity, strings.TrimPrefix(c.Message, "Dexter: ")))
		}
	}
	if len(listed) > 0 {
		fmt.Fprintf(&b, "\nWorkspace conditions:\n")
		for _, l := range listed {
			fmt.Fprintf(&b, "  %s\n", l)
		}
	}
	return b.String(), nil
}

// indexState is the line that tells whether the index is complete. The rename
// refusal names its ready form (readyState).
func indexState(ready bool, conditions []notify.Condition) string {
	for _, c := range conditions {
		if !strings.HasPrefix(c.Key, lsp.IndexConditionPrefix) {
			continue
		}
		if state, ok := indexBuilding(c); ok {
			return "Index state: " + state + "; answers can be incomplete until it is ready"
		}
		if c.Key == lsp.CondIndexUnavailable {
			return "Index state: cannot be used; run `dexter log` for the cause"
		}
	}
	if !ready {
		return "Index state: still building; answers can be incomplete until it is ready"
	}
	return readyState
}

// stdlibFiles counts the indexed files below the stdlib root.
func (h *Handler) stdlibFiles(stdlibRoot string) (int, bool) {
	n, err := h.store.CountFilesUnder(stdlibRoot)
	return n, err == nil
}

// findMixProjects lists mix.exs locations relative to root: the root itself,
// umbrella apps under apps/, and direct children with their own mix.exs.
// The scan is deliberately shallow; no full tree walk.
func findMixProjects(root string) []string {
	var projects []string
	if _, err := os.Stat(filepath.Join(root, "mix.exs")); err == nil {
		projects = append(projects, "mix.exs")
	}
	for _, pattern := range []string{"apps/*/mix.exs", "*/mix.exs"} {
		matches, _ := filepath.Glob(filepath.Join(root, pattern))
		for _, m := range matches {
			if rel, err := filepath.Rel(root, m); err == nil && rel != "mix.exs" {
				projects = append(projects, rel)
			}
		}
	}
	sort.Strings(projects)
	return dedupeStrings(projects)
}

func dedupeStrings(in []string) []string {
	out := in[:0]
	var prev string
	for i, s := range in {
		if i == 0 || s != prev {
			out = append(out, s)
		}
		prev = s
	}
	return out
}
