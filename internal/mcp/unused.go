package mcp

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/remoteoss/dexter/internal/lsp"
)

type UnusedParams struct {
	Only   string   `json:"only,omitempty" jsonschema:"tests: only the functions that only tests call; none: only the functions that nothing calls; omit for both"`
	Path   string   `json:"path,omitempty" jsonschema:"limit the report to the functions defined in this file or directory (absolute, or relative to the project root)"`
	Ignore []string `json:"ignore,omitempty" jsonschema:"Module.function patterns to leave out; * matches any text, e.g. MyApp.Scripts.* or *.run"`
	ProjectParam
}

// maxUnusedLines bounds each group of the answer.
const maxUnusedLines = 150

func (h *Handler) unused(ctx context.Context, args UnusedParams) (string, error) {
	only := strings.TrimSpace(args.Only)
	switch only {
	case "", "tests", "none":
	default:
		return "", fmt.Errorf("only must be tests or none, not %q", args.Only)
	}
	opts := lsp.UnusedOptions{Context: ctx, Ignore: args.Ignore}
	if path := strings.TrimSpace(args.Path); path != "" {
		if !filepath.IsAbs(path) {
			path = filepath.Join(h.projectRoot, path)
		}
		opts.Path = filepath.Clean(path)
	}
	report, err := h.lsp.UnusedFunctions(opts)
	if err != nil {
		return "", fmt.Errorf("finding unused functions: %w", err)
	}

	var b strings.Builder
	if only != "none" {
		h.writeUnusedGroup(&b, "Only tests call", report.TestOnly, true)
	}
	if only != "tests" {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		h.writeUnusedGroup(&b, "Nothing calls", report.Unreferenced, false)
	}
	if report.Ignored > 0 {
		fmt.Fprintf(&b, "\n%s matched ignore.\n", plural(report.Ignored, "more function", "more functions"))
	}
	b.WriteString("\nThe index cannot see every call (a module held in a variable, apply/3 with a computed name, generated code). Before you remove a function, confirm it with dexter_references and a text search for its name.\n")
	return b.String(), nil
}

func (h *Handler) writeUnusedGroup(b *strings.Builder, title string, fns []lsp.UnusedFunction, tests bool) {
	if len(fns) == 0 {
		fmt.Fprintf(b, "%s: no functions.\n", title)
		return
	}
	fmt.Fprintf(b, "%s %s:\n", title, plural(len(fns), "function", "functions"))
	lastFile := ""
	for i, fn := range fns {
		if i == maxUnusedLines {
			fmt.Fprintf(b, "\n... and %s not shown. Pass path to narrow the report.\n", plural(len(fns)-i, "more", "more"))
			return
		}
		if fn.FilePath != lastFile {
			fmt.Fprintf(b, "\n%s\n", h.relPath(fn.FilePath))
			lastFile = fn.FilePath
		}
		arities := make([]string, len(fn.Arities))
		for j, a := range fn.Arities {
			arities[j] = fmt.Sprint(a)
		}
		fmt.Fprintf(b, "  %d: %s.%s/%s", fn.Line, fn.Module, fn.Function, strings.Join(arities, ","))
		if tests {
			files := make([]string, 0, 2)
			for j, f := range fn.TestFiles {
				if j == 2 {
					break
				}
				files = append(files, h.relPath(f))
			}
			more := ""
			if len(fn.TestFiles) > 2 {
				more = fmt.Sprintf(" and %d more", len(fn.TestFiles)-2)
			}
			fmt.Fprintf(b, "  [tests: %s%s]", strings.Join(files, ", "), more)
		}
		b.WriteString("\n")
	}
}
