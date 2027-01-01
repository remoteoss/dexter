package mcp

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/remoteoss/dexter/internal/lsp"
)

type ReferencesParams struct {
	Module   string `json:"module" jsonschema:"fully-qualified module name, e.g. MyApp.Accounts (aliases are not resolved)"`
	Function string `json:"function,omitempty" jsonschema:"function name; omit to list references to the module itself (aliases, imports, uses). Calls of its functions need function"`
	Callees  bool   `json:"callees,omitempty" jsonschema:"also list what the function calls (its callees) with the lines of the calls; needs function"`
	ProjectParam
}

const maxCallees = 100

const maxReferenceLines = 100

func (h *Handler) references(ctx context.Context, args ReferencesParams) (string, error) {
	module := strings.TrimSpace(args.Module)
	if module == "" {
		return "", fmt.Errorf("module must not be empty")
	}
	function := strings.TrimSpace(args.Function)
	if args.Callees && function == "" {
		return "", fmt.Errorf("callees: true needs function. Pass function, or remove callees")
	}

	// The same reference search as find-references and `dexter references`:
	// use chains, aliases injected by __using__, bare calls in the defining
	// module, and calls through defdelegate facades.
	refs, err := h.lsp.ReferenceNames(module, function, lsp.NameReferenceOptions{
		Context:         ctx, // a tool call that is canceled stops the search
		FollowDelegates: true,
		ExcludeStdlib:   true,
	})
	if err != nil {
		return "", fmt.Errorf("finding references: %w", err)
	}
	if len(refs) == 0 && h.settled(ctx) {
		return h.references(ctx, args)
	}

	target := module
	if function != "" {
		target = module + "." + function
	}
	var b strings.Builder
	switch {
	case len(refs) > 0:
		h.writeReferences(&b, module, function, refs)
	case !h.moduleIndexed(module):
		fmt.Fprintf(&b, "%s is not in the index. Use dexter_search to find the right name.%s\n", module, h.notWatchingNote())
	case function == "":
		fmt.Fprintf(&b, "No references to %s (calls of its functions need function).%s\n", target, h.notWatchingNote())
	default:
		fmt.Fprintf(&b, "No references to %s found in the index.%s\n", target, h.notWatchingNote())
	}
	if args.Callees {
		if err := h.writeCallees(&b, module, function); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

// writeReferences lists the references grouped by file, each with the code
// that holds it: the function, or the test block or module body when the
// reference is outside every def.
func (h *Handler) writeReferences(b *strings.Builder, module, function string, refs []lsp.NameLocation) {
	target := module
	if function != "" {
		target += "." + function
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].FilePath != refs[j].FilePath {
			return refs[i].FilePath < refs[j].FilePath
		}
		return refs[i].Line < refs[j].Line
	})

	fmt.Fprintf(b, "%s to %s, each with the function or block that holds it:\n", plural(len(refs), "reference", "references"), target)
	callers := h.lsp.NewCallerResolver()

	written := 0
	var lastFile string
	truncated := 0
	for _, r := range refs {
		if written >= maxReferenceLines {
			truncated++
			continue
		}
		if r.FilePath != lastFile {
			fmt.Fprintf(b, "\n%s\n", h.relPath(r.FilePath))
			lastFile = r.FilePath
		}
		srcLine, line, label, ok := h.sourceLine(r.FilePath, r.Line)
		if !ok {
			line = r.Line
		}
		var names []string
		for _, caller := range callers.CallersOf(r.FilePath, r.Line, module, function, -1, false) {
			names = append(names, caller.Name())
		}
		fmt.Fprintf(b, "  %d: %s%s  [in %s]\n", line, strings.TrimSpace(srcLine), label, strings.Join(names, ", "))
		written++
	}
	if truncated > 0 {
		fmt.Fprintf(b, "\n... and %s not shown.", plural(truncated, "more reference", "more references"))
		if function == "" {
			b.WriteString(" Pass function to narrow the search.")
		}
		b.WriteString("\n")
	}
}

// writeCallees lists what module.function calls, through the same code as the
// editor's outgoing calls.
func (h *Handler) writeCallees(b *strings.Builder, module, function string) error {
	callees, err := h.lsp.CalleesOf(module, function)
	if err != nil {
		return fmt.Errorf("finding callees: %w", err)
	}
	fmt.Fprintf(b, "\n%s.%s calls %s (stdlib left out):\n", module, function, plural(len(callees), "function", "functions"))
	for i, c := range callees {
		if i == maxCallees {
			fmt.Fprintf(b, "  ... and %d more\n", len(callees)-maxCallees)
			break
		}
		lines := make([]string, len(c.Calls))
		for j, l := range c.Calls {
			lines[j] = strconv.Itoa(l)
		}
		fmt.Fprintf(b, "  %s.%s - defined at %s:%d; called at line %s\n", c.Module, c.Function, h.relPath(c.FilePath), c.Line, strings.Join(lines, ", "))
	}
	return nil
}

// moduleIndexed reports whether the index defines module. A failed query
// counts as defined, so the answer does not claim a module is missing.
func (h *Handler) moduleIndexed(module string) bool {
	defs, err := h.store.LookupModule(module)
	return err != nil || len(defs) > 0
}
