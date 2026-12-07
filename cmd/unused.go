package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/remoteoss/dexter/internal/daemon"
	"github.com/remoteoss/dexter/internal/lsp"
	"github.com/remoteoss/dexter/internal/store"
	"github.com/spf13/cobra"
)

type unusedOptions struct {
	queryOptions
	ignore []string
	only   string
	path   string
}

func newUnusedCmd(allowNonProject *bool) *cobra.Command {
	var opts unusedOptions
	cmd := &cobra.Command{
		Use:   "unused [path]",
		Short: "List public functions that only tests call, and those that nothing calls",
		Long: "List the public functions of the project that no code outside tests calls.\n\n" +
			"The index does not see every call: a call through a module held in a variable, apply/3 with a\n" +
			"computed name, or code that a macro generates. Dexter checks the common forms of these, but the\n" +
			"list is a starting point: check each function before you delete it.\n\n" +
			"With a path, list only the functions defined in that file or directory.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch opts.only {
			case "", "tests", "none":
			default:
				return fmt.Errorf("--only must be tests or none, not %q", opts.only)
			}
			projectRoot, err := os.Getwd()
			if err != nil {
				return err
			}
			if len(args) == 1 {
				opts.path, err = filepath.Abs(args[0])
				if err != nil {
					return err
				}
			}
			cmdUnused(projectRoot, opts, *allowNonProject)
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&opts.ignore, "ignore", nil, "Do not list functions that match this Module.function pattern (repeatable; * matches any text, e.g. 'MyApp.Scripts.*' or '*.run')")
	cmd.Flags().StringVar(&opts.only, "only", "", "List only one group: tests (only tests call them) or none (nothing calls them)")
	cmd.Flags().DurationVar(&opts.wait, "wait", 0, "Wait up to this long for the first index build before answering (0 answers immediately)")
	cmd.Flags().BoolVarP(&opts.quiet, "quiet", "q", false, "Hide notes and warnings (errors still print)")
	cmd.Flags().BoolVarP(allowNonProject, "yes", "y", false, "Query even though this directory is not an Elixir project")
	return cmd
}

func cmdUnused(projectRoot string, opts unusedOptions, allowNonProject bool) {
	projectRoot = findProjectRoot(projectRoot, false)
	requireProjectRoot(projectRoot, allowNonProject, opts.quiet)
	client, err := daemon.Ensure(context.Background(), projectRoot)
	if err != nil {
		fatal(err)
	}
	defer func() { _ = client.Close() }()
	var result daemon.UnusedResult
	callCtx, cancel := context.WithTimeout(context.Background(), controlCallTimeout)
	defer cancel()
	if err := client.Call(callCtx, daemon.MethodUnused, daemon.UnusedParams{
		Ignore: opts.ignore, Path: opts.path, WaitReadyMs: opts.waitReadyMs(),
	}, &result); err != nil {
		if strings.Contains(err.Error(), "unknown daemon method") {
			fatal(fmt.Errorf("the Dexter daemon of this project is older than this command. Run `dexter stop`, then try again"))
		}
		fatal(err)
	}
	printIndexNotes(result.Notes, opts.queryOptions)
	warnIfIndexBuilding(result.Ready, result.Notes, opts.queryOptions)
	writeUnusedReport(os.Stdout, projectRoot, &result.Report, opts.only)
	if !opts.quiet {
		fmt.Fprintln(os.Stderr, "Dexter cannot see every call (a module in a variable, apply/3, generated code): check each function before you delete it.")
	}
}

func writeUnusedReport(w io.Writer, projectRoot string, r *lsp.UnusedReport, only string) {
	wrote := false
	if only != "none" {
		writeUnusedGroup(w, projectRoot, "Only tests call", r.TestOnly, true)
		wrote = true
	}
	if only != "tests" {
		if wrote {
			_, _ = fmt.Fprintln(w)
		}
		writeUnusedGroup(w, projectRoot, "Nothing calls", r.Unreferenced, false)
	}
	if r.Ignored > 0 {
		_, _ = fmt.Fprintf(w, "\n%d more matched --ignore.\n", r.Ignored)
	}
}

func writeUnusedGroup(w io.Writer, projectRoot, title string, fns []lsp.UnusedFunction, tests bool) {
	if len(fns) == 0 {
		_, _ = fmt.Fprintf(w, "%s: no functions.\n", title)
		return
	}
	noun := "functions"
	if len(fns) == 1 {
		noun = "function"
	}
	_, _ = fmt.Fprintf(w, "%s %d %s:\n", title, len(fns), noun)
	lastFile := ""
	for _, fn := range fns {
		if fn.FilePath != lastFile {
			_, _ = fmt.Fprintf(w, "\n%s\n", store.DisplayPath(projectRoot, fn.FilePath))
			lastFile = fn.FilePath
		}
		line := fmt.Sprintf("  %d: %s.%s/%s", fn.Line, fn.Module, fn.Function, joinArities(fn.Arities))
		if tests {
			n := len(fn.TestFiles)
			if n == 1 {
				line += "  (1 test file)"
			} else {
				line += fmt.Sprintf("  (%d test files)", n)
			}
		}
		_, _ = fmt.Fprintln(w, line)
	}
}

func joinArities(arities []int) string {
	parts := make([]string, len(arities))
	for i, a := range arities {
		parts[i] = strconv.Itoa(a)
	}
	return strings.Join(parts, ",")
}
