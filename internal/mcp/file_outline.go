package mcp

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/remoteoss/dexter/internal/parser"
)

type FileOutlineParams struct {
	File string `json:"file" jsonschema:"path to a .ex/.exs file, absolute or relative to the project root (in a folder of repositories: relative to that folder)"`
	ProjectParam
}

func (h *Handler) fileOutline(ctx context.Context, args FileOutlineParams) (string, error) {
	if strings.TrimSpace(args.File) == "" {
		return "", fmt.Errorf("file must not be empty")
	}
	path, err := h.userPath(args.File)
	if errors.Is(err, errNotFound) {
		return h.fileNotFound(path), nil
	}
	if err != nil {
		return "", err
	}
	text, err := h.readSource(path)
	if errors.Is(err, errNotFound) {
		return h.fileNotFound(path), nil
	}
	if err != nil {
		return "", err
	}

	// Parse fresh source so the outline is correct when either the index is
	// stale or an attached editor has unsaved changes.
	defs, _, err := parser.ParseText(path, []byte(text))
	if err != nil {
		return "", fmt.Errorf("parsing %s: %w", h.relPath(path), err)
	}
	if len(defs) == 0 {
		return fmt.Sprintf("%s defines no modules or functions.", h.relPath(path)), nil
	}

	// Split into module declarations (in line order) and their members.
	type moduleEntry struct {
		def     parser.Definition
		members []parser.Definition
	}
	var modules []*moduleEntry
	byName := make(map[string]*moduleEntry)
	var orphans []parser.Definition

	sorted := make([]parser.Definition, len(defs))
	copy(sorted, defs)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Line < sorted[j].Line })

	for _, d := range sorted {
		if d.Function == "" {
			e := &moduleEntry{def: d}
			modules = append(modules, e)
			byName[d.Module] = e
		}
	}
	for _, d := range sorted {
		if d.Function == "" {
			continue
		}
		if e, ok := byName[d.Module]; ok {
			e.members = append(e.members, d)
		} else {
			orphans = append(orphans, d)
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s\n", h.relPath(path))
	for _, e := range modules {
		fmt.Fprintf(&b, "\n%s %s (line %d)\n", moduleKindLabel(e.def.Kind), e.def.Module, e.def.Line)
		for _, m := range e.members {
			b.WriteString("  " + memberLine(m) + "\n")
		}
	}
	for _, m := range orphans {
		b.WriteString(memberLine(m) + "\n")
	}
	return b.String(), nil
}

// fileNotFound is the answer for a file that is not there.
func (h *Handler) fileNotFound(path string) string {
	return fmt.Sprintf("File not found: %s. A relative path starts at the project root (%s). To find the file of a module, use dexter_search or dexter_definition.", h.relPath(path), h.projectRoot)
}

func moduleKindLabel(kind string) string {
	switch kind {
	case "module":
		return "defmodule"
	default: // defprotocol, defimpl
		return kind
	}
}

func memberLine(d parser.Definition) string {
	label := d.Kind
	switch d.Kind {
	case "type", "opaque", "callback", "macrocallback":
		label = "@" + d.Kind
	}
	line := fmt.Sprintf("%4d: %s %s/%d", d.Line, label, d.Function, d.Arity)
	if d.Params != "" {
		line += fmt.Sprintf(" (%s)", d.Params)
	}
	if d.DelegateTo != "" {
		target := d.DelegateTo
		if d.DelegateAs != "" {
			target += "." + d.DelegateAs
		}
		line += " → " + target
	}
	return line
}

// containerPath is the file: in a session whose root holds several projects,
// an absolute file, or a relative one below that root, tells which project
// holds it. In any other session the file is in the session's project (or in
// the project argument's), and a relative file starts at its root.
func (p FileOutlineParams) containerPath() string { return strings.TrimSpace(p.File) }

// withFile is the arguments with the file as an absolute path.
func (p FileOutlineParams) withFile(abs string) any {
	p.File = abs
	return p
}
