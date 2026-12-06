package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/remoteoss/dexter/internal/daemon"
	"github.com/remoteoss/dexter/internal/indexer"
	"github.com/remoteoss/dexter/internal/lsp"
	dexter_mcp "github.com/remoteoss/dexter/internal/mcp"
	"github.com/remoteoss/dexter/internal/stdlib"
	"github.com/remoteoss/dexter/internal/store"
	"github.com/remoteoss/dexter/internal/version"
	"github.com/spf13/cobra"
)

func main() {
	var rootDir string
	// started is set once flags and arguments were accepted, so that an error
	// before it is a usage error and gets the usage hint.
	started := false
	rootCmd := &cobra.Command{
		Use:          "dexter",
		Short:        "A lightning-fast Elixir LSP ⚡",
		SilenceUsage: true,
		// main prints the error, in the style of every other CLI message.
		SilenceErrors: true,
		// --root applies to every subcommand, so a frontend can name the
		// workspace it means instead of depending on where it happens to run.
		// That is what lets a lookup or an editor attach to a project from
		// anywhere, including from a different checkout's subdirectory.
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			started = true
			return chdirToRoot(rootDir)
		},
	}
	rootCmd.PersistentFlags().StringVarP(&rootDir, "root", "C", "",
		"Run as if dexter was started in this directory (default: current directory)")

	var force bool
	var allowNonProject bool
	var profile bool
	initCmd := &cobra.Command{
		Use:   "init [path]",
		Short: "Build the index of an Elixir project",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			projectRoot, err := resolvePath(args, 0)
			if err != nil {
				return err
			}
			cmdInit(projectRoot, force, allowNonProject, profile)
			return nil
		},
	}
	initCmd.Flags().BoolVar(&force, "force", false, "Delete and rebuild index from scratch")
	initCmd.Flags().BoolVarP(&allowNonProject, "yes", "y", false, "Index even though this directory is not an Elixir project")
	initCmd.Flags().BoolVar(&profile, "profile", false, "Print timing breakdown for each phase")

	reindexCmd := &cobra.Command{
		Use:   "reindex [file|path]",
		Short: "Re-index a single file or check all files for changes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target, err := resolvePath(args, 0)
			if err != nil {
				return err
			}
			cmdReindex(target, allowNonProject)
			return nil
		},
	}
	reindexCmd.Flags().BoolVarP(&allowNonProject, "yes", "y", false, "Operate even though this directory is not an Elixir project")

	var strict bool
	var noFollowDelegates bool
	var lookupOpts queryOptions
	lookupCmd := &cobra.Command{
		Use:   "lookup <module> [func]",
		Short: "Look up where a module/function is defined",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			module := args[0]
			function := ""
			if len(args) == 2 {
				function = args[1]
			}
			projectRoot, err := os.Getwd()
			if err != nil {
				return err
			}
			cmdLookup(projectRoot, module, function, strict, !noFollowDelegates, lookupOpts, allowNonProject)
			return nil
		},
	}
	lookupCmd.Flags().BoolVar(&strict, "strict", false, "Exit 1 if exact match not found (no fallback)")
	lookupCmd.Flags().BoolVar(&noFollowDelegates, "no-follow-delegates", false, "Don't follow defdelegate to the target module")
	lookupCmd.Flags().DurationVar(&lookupOpts.wait, "wait", 0, "Wait up to this long for the first index build before answering (0 answers immediately)")
	lookupCmd.Flags().BoolVarP(&lookupOpts.quiet, "quiet", "q", false, "Hide notes and warnings (errors still print)")
	lookupCmd.Flags().BoolVarP(&allowNonProject, "yes", "y", false, "Query even though this directory is not an Elixir project")

	var referencesOpts queryOptions
	referencesCmd := &cobra.Command{
		Use:   "references <module> [func]",
		Short: "Find references to a module/function",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			module := args[0]
			function := ""
			if len(args) == 2 {
				function = args[1]
			}
			projectRoot, err := os.Getwd()
			if err != nil {
				return err
			}
			cmdReferences(projectRoot, module, function, referencesOpts, allowNonProject)
			return nil
		},
	}
	referencesCmd.Flags().DurationVar(&referencesOpts.wait, "wait", 0, "Wait up to this long for the first index build before answering (0 answers immediately)")
	referencesCmd.Flags().BoolVarP(&referencesOpts.quiet, "quiet", "q", false, "Hide notes and warnings (errors still print)")
	referencesCmd.Flags().BoolVarP(&allowNonProject, "yes", "y", false, "Query even though this directory is not an Elixir project")

	var forceStop bool
	stopCmd := &cobra.Command{
		Use:   "stop [path]",
		Short: "Stop the workspace daemon",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target, err := resolvePath(args, 0)
			if err != nil {
				return err
			}
			cmdStop(target, forceStop)
			return nil
		},
	}
	stopCmd.Flags().BoolVar(&forceStop, "force", false, "Stop even while editor or CLI clients are attached")

	logCmd := &cobra.Command{
		Use:   "log [path]",
		Short: "Print the path of the daemon log of a project",
		Long: "Print the path of the workspace daemon's log for the project of the path (default: the current directory), " +
			"for example `tail -F \"$(dexter log)\"`. Every editor, CLI command, and MCP session of a project share one daemon and one log. " +
			"For a folder of repositories, print the log of each project in it that has one.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target, err := resolvePath(args, 0)
			if err != nil {
				return err
			}
			if err := cmdLog(target, os.Stdout, os.Stderr); err != nil {
				fatal(err)
			}
			return nil
		},
	}

	var pruneDelete bool
	pruneCmd := &cobra.Command{
		Use:   "prune [path]",
		Short: "List, or delete, old Dexter indexes that no session uses",
		Long: "List the Dexter indexes that no session uses: those in the directories above the project, " +
			"and the index of a folder that only holds other projects. Earlier versions of Dexter made them, " +
			"and they can be very large. With --delete, delete each one that no Dexter daemon uses. " +
			"Only Dexter's own files are deleted; a .dexter directory that holds other files stays.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target, err := resolvePath(args, 0)
			if err != nil {
				return err
			}
			if err := cmdPrune(target, pruneDelete, os.Stdout, os.Stderr); err != nil {
				fatal(err)
			}
			return nil
		},
	}
	pruneCmd.Flags().BoolVar(&pruneDelete, "delete", false, "Delete the indexes that no daemon uses")

	lspCmd := &cobra.Command{
		Use:   "lsp [path]",
		Short: "Start the LSP server (stdio)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			projectRoot, err := resolvePath(args, 0)
			if err != nil {
				return err
			}
			cmdLSP(projectRoot)
			return nil
		},
	}

	var mcpListen string
	var mcpListenUnsafe bool
	var mcpInstructions bool
	mcpCmd := &cobra.Command{
		Use:   "mcp [path]",
		Short: "Start the MCP server (stdio, or HTTP with --listen)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if mcpInstructions {
				fmt.Print(dexter_mcp.Instructions)
				return nil
			}
			projectRoot, err := resolvePath(args, 0)
			if err != nil {
				return err
			}
			cmdMCP(projectRoot, mcpListen, mcpListenUnsafe, len(args) > 0 || rootDir != "")
			return nil
		},
	}
	mcpCmd.Flags().StringVar(&mcpListen, "listen", "", "Serve MCP over streamable HTTP on this loopback address instead of stdio")
	mcpCmd.Flags().BoolVar(&mcpListenUnsafe, "listen-unsafe", false, "Allow --listen on an address that other machines can reach (the server has no authentication)")
	mcpCmd.Flags().BoolVar(&mcpInstructions, "instructions", false, "Print the MCP instructions file and exit")

	var daemonIdleTimeout time.Duration
	daemonCmd := &cobra.Command{
		Use:    "daemon <path>",
		Short:  "Run the internal per-workspace daemon",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			projectRoot, err := filepath.Abs(args[0])
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			log.SetOutput(os.Stderr)
			err = daemon.Run(ctx, projectRoot, daemonIdleTimeout)
			if errors.Is(err, daemon.ErrWorkspaceOwned) {
				return nil
			}
			return err
		},
	}
	daemonCmd.Flags().DurationVar(&daemonIdleTimeout, "idle-timeout", defaultIdleTimeout(), "Exit after this long without clients (0 never exits)")

	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Println(version.Version)
		},
	}

	rootCmd.AddCommand(initCmd, reindexCmd, lookupCmd, referencesCmd, stopCmd, pruneCmd, logCmd, lspCmd, mcpCmd, daemonCmd, versionCmd)

	if cmd, err := rootCmd.ExecuteC(); err != nil {
		if !started {
			err = fmt.Errorf("%w\nhint: run `%s --help` for usage", err, cmd.CommandPath())
		}
		fatal(err)
	}
}

// chdirToRoot applies the --root flag: the command runs as if it had been
// started in that directory, so relative paths resolve from there and the
// workspace keeps the caller's spelling. $PWD is updated as well, because
// os.Getwd prefers it when it points at the process's directory; the spelled
// path is what the daemon indexes, and stored paths have to match the URIs an
// editor sends for the same workspace.
func chdirToRoot(root string) error {
	if root == "" {
		return nil
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("--root %s: %w", root, err)
	}
	if err := os.Chdir(abs); err != nil {
		return fmt.Errorf("--root %s: %w", root, err)
	}
	if err := os.Setenv("PWD", abs); err != nil {
		return fmt.Errorf("--root %s: %w", root, err)
	}
	return nil
}

// resolvePath returns the absolute path for args[index], or the current working
// directory if args doesn't have an entry at that index.
func resolvePath(args []string, index int) (string, error) {
	if index < len(args) {
		return filepath.Abs(args[index])
	}
	return os.Getwd()
}

// findProjectRoot is projectRootFor for the CLI: it exits on an error.
func findProjectRoot(path string, allowMissing bool) string {
	root, err := projectRootFor(path, allowMissing)
	if err != nil {
		fatal(err)
	}
	return root
}

// projectRootFor returns the workspace of path (store.FindProjectRoot), a
// file or a directory. With allowMissing, a target that was deleted is
// looked up from the nearest folder above it that still exists: the missing
// path itself can hold no marker, and returning it as the root would name a
// workspace that is not there.
func projectRootFor(path string, allowMissing bool) (string, error) {
	_, err := os.Stat(path)
	for allowMissing && os.IsNotExist(err) {
		parent := filepath.Dir(path)
		if parent == path {
			break
		}
		path = parent
		_, err = os.Stat(path)
	}
	if err != nil {
		return "", err
	}
	return store.FindProjectRoot(path), nil
}

// requireProjectRoot refuses to treat a directory that shows no sign of being
// an Elixir project, or that only holds other projects, as a workspace. A
// mistyped directory is far more likely than the intent to index one: a
// `dexter lookup` in the home directory would otherwise spend minutes of CPU
// building a database over every file the user owns, and would do it
// silently. -y/--yes is the way through, for that command only: Dexter
// records nothing, so a later command there needs -y again.
//
// It also notes old indexes above the workspace, which no session uses;
// quiet (--quiet, DEXTER_QUIET) hides that note.
func requireProjectRoot(dir string, allowNonProject bool, quiet bool) {
	if !quiet && !envFlag("DEXTER_QUIET") {
		if note := strayIndexNote(store.StrayIndexesAbove(dir)); note != "" {
			fmt.Fprintln(os.Stderr, note)
		}
	}
	if allowNonProject {
		return
	}
	if err := projectRootRefusal(dir); err != nil {
		fatal(err)
	}
}

// projectRootRefusal is requireProjectRoot's refusal with its hint, or nil.
// -y is offered only for a directory with no mix.exs or .git: for the home
// directory and for a folder of repositories it is the very harm that the
// check prevents.
func projectRootRefusal(dir string) error {
	var notProject *store.NotProjectError
	if err := store.NonProjectRootError(dir); errors.As(err, &notProject) {
		if notProject.Home {
			return fmt.Errorf("%w\nhint: run in a project, or pass --root <project>", err)
		}
		return fmt.Errorf("%w\nhint: run in a project, pass --root <project>, or pass -y/--yes to index this directory anyway", err)
	} else if err != nil {
		return err
	}
	var container *store.ContainerError
	if err := store.ContainerRootError(dir); errors.As(err, &container) {
		return fmt.Errorf("%w\nhint: run in one of them, for example --root %s", err, filepath.Join(dir, container.Example()))
	} else if err != nil {
		return err
	}
	return nil
}

// strayIndexNote is the CLI's one-line note about old indexes above the
// project, or "".
func strayIndexNote(stray []store.StrayIndex) string {
	switch len(stray) {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("note: an old Dexter index at %s (%s) is unused; `dexter prune --delete` frees it", store.DBDir(stray[0].Dir), store.FormatBytes(stray[0].Bytes))
	}
	var total int64
	for _, s := range stray {
		total += s.Bytes
	}
	return fmt.Sprintf("note: %d old Dexter indexes above this project (%s) are unused; `dexter prune --delete` frees them", len(stray), store.FormatBytes(total))
}

// defaultIdleTimeout resolves the daemon idle timeout. DEXTER_DAEMON_IDLE_TIMEOUT
// overrides the built-in default for every daemon this machine spawns, including
// ones an editor starts, so it can be set once in a shell profile.
func defaultIdleTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("DEXTER_DAEMON_IDLE_TIMEOUT"))
	if raw == "" {
		return daemon.DefaultIdleTimeout
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		fmt.Fprintf(os.Stderr, "warning: ignoring invalid DEXTER_DAEMON_IDLE_TIMEOUT %q\n", raw)
		return daemon.DefaultIdleTimeout
	}
	return d
}

// envFlag reports whether a boolean environment variable holds a truthy value.
func envFlag(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func cmdInit(projectRoot string, force bool, allowNonProject bool, profile bool) {
	requireProjectRoot(projectRoot, allowNonProject, false)
	dbPath := store.DBPath(projectRoot)
	if _, err := os.Stat(dbPath); err == nil && !force {
		fatal(indexExistsError(projectRoot))
	}
	maintenanceCtx, cancelMaintenance := context.WithTimeout(context.Background(), controlCallTimeout)
	defer cancelMaintenance()
	ownership, _, err := daemon.AcquireMaintenance(maintenanceCtx, projectRoot)
	if err != nil {
		if errors.Is(err, daemon.ErrWorkspaceOwned) {
			fatal(errInitOwned)
		}
		fatal(err)
	}
	defer func() {
		if err := ownership.Release(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to release the project's lock: %v\n", err)
		}
	}()

	if _, err := os.Stat(dbPath); err == nil {
		if !force {
			fatal(indexExistsError(projectRoot))
		}
		for _, f := range []string{dbPath, dbPath + "-shm", dbPath + "-wal"} {
			_ = os.Remove(f) // files may not exist
		}
	}

	s, err := store.Open(projectRoot)
	if err != nil {
		fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to close the index: %v\n", err)
		}
	}()

	var stdlibRoot string
	if root, ok := stdlib.Resolve(s, "", projectRoot); ok {
		stdlibRoot = root
	}

	stats, err := indexer.FullBuild(s, projectRoot, indexer.Options{
		StdlibRoot: stdlibRoot,
		Warn: func(format string, args ...interface{}) {
			fmt.Fprintf(os.Stderr, "warning: "+format+"\n", args...)
		},
	})
	if err != nil {
		fatal(err)
	}

	if profile {
		fmt.Fprintf(os.Stderr, "  walk: %s (%s files)\n", stats.Walk.Round(time.Millisecond), formatInt(stats.Files))
		fmt.Fprintf(os.Stderr, "  parse+write: parse %s across %d workers, write %s\n",
			stats.Parse.Round(time.Millisecond), stats.Workers, stats.Write.Round(time.Millisecond))
		fmt.Fprintf(os.Stderr, "  create indices: %s (in the bulk transaction)\n", stats.CreateIndexes.Round(time.Millisecond))
		fmt.Fprintf(os.Stderr, "  commit: %s\n", stats.Commit.Round(time.Millisecond))
	}

	fmt.Fprintf(os.Stderr, "Indexed %s files (%s definitions, %s references) in %s\n",
		formatInt(stats.Files), formatInt(stats.Definitions), formatInt(stats.References),
		stats.Total.Round(time.Millisecond))
}

// errInitOwned is init's refusal while the project's daemon has other clients.
var errInitOwned = errors.New("another client (an editor, MCP session, or CLI command) uses this project's daemon\n" +
	"hint: close it and run init again, or run `dexter reindex` to update the index in place")

// indexExistsError is init's refusal of an existing index.
func indexExistsError(projectRoot string) error {
	return fmt.Errorf("an index already exists at %s\nhint: run `dexter reindex` to update it, or `dexter init --force` to rebuild it", relToRoot(projectRoot, store.DBPath(projectRoot)))
}

// relToRoot spells path relative to the project root when it is below it.
func relToRoot(root, path string) string {
	if rel, err := filepath.Rel(root, path); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return path
}

// formatElapsed prints a duration with the precision that fits its size: a
// single-file reindex can take less than a millisecond, and "412µs" says more
// than "0s" or "<1ms".
func formatElapsed(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return d.Round(time.Microsecond).String()
	case d < time.Second:
		return d.Round(100 * time.Microsecond).String()
	}
	return d.Round(time.Millisecond).String()
}

func cmdReindex(target string, allowNonProject bool) {
	projectRoot := findProjectRoot(target, true)
	requireProjectRoot(projectRoot, allowNonProject, false)
	client, err := daemon.Ensure(context.Background(), projectRoot)
	if err != nil {
		fatal(err)
	}
	defer func() { _ = client.Close() }()
	var result daemon.ReindexResult
	callCtx, cancel := context.WithTimeout(context.Background(), controlCallTimeout)
	defer cancel()
	if err := client.Call(callCtx, daemon.MethodReindex, daemon.ReindexParams{Target: target}, &result); err != nil {
		fatal(err)
	}
	printIndexNotes(result.Notes, queryOptions{})
	switch {
	case result.Missing:
		fmt.Fprintf(os.Stderr, "Nothing to reindex at %s: it does not exist and nothing is indexed there\n", relToRoot(projectRoot, target))
	case target == projectRoot:
		fmt.Fprintf(os.Stderr, "Reindexed the project (%s)\n", formatElapsed(result.Elapsed))
	default:
		fmt.Fprintf(os.Stderr, "Reindexed %s (%s)\n", relToRoot(projectRoot, target), formatElapsed(result.Elapsed))
	}
}

func cmdLookup(projectRoot string, module string, function string, strict bool, followDelegates bool, opts queryOptions, allowNonProject bool) {
	projectRoot = findProjectRoot(projectRoot, false)
	requireProjectRoot(projectRoot, allowNonProject, opts.quiet)
	client, err := daemon.Ensure(context.Background(), projectRoot)
	if err != nil {
		fatal(err)
	}
	defer func() { _ = client.Close() }()
	var result daemon.LookupResult
	callCtx, cancel := context.WithTimeout(context.Background(), controlCallTimeout)
	defer cancel()
	if err := client.Call(callCtx, daemon.MethodLookup, daemon.LookupParams{
		Module: module, Function: function, FollowDelegates: followDelegates, Strict: strict,
		WaitReadyMs: opts.waitReadyMs(),
	}, &result); err != nil {
		fatal(err)
	}
	printIndexNotes(result.Notes, opts)
	if len(result.Locations) == 0 {
		warnIfIndexBuilding(result.Ready, result.Notes, opts)
		if strict {
			os.Exit(1)
		}
	}
	for _, r := range result.Locations {
		fmt.Printf("%s:%d\n", r.FilePath, r.Line)
	}
}

func cmdReferences(projectRoot string, module string, function string, opts queryOptions, allowNonProject bool) {
	projectRoot = findProjectRoot(projectRoot, false)
	requireProjectRoot(projectRoot, allowNonProject, opts.quiet)
	client, err := daemon.Ensure(context.Background(), projectRoot)
	if err != nil {
		fatal(err)
	}
	defer func() { _ = client.Close() }()
	var result daemon.ReferencesResult
	callCtx, cancel := context.WithTimeout(context.Background(), controlCallTimeout)
	defer cancel()
	if err := client.Call(callCtx, daemon.MethodReferences, daemon.ReferencesParams{
		Module: module, Function: function, WaitReadyMs: opts.waitReadyMs(),
	}, &result); err != nil {
		fatal(err)
	}
	printIndexNotes(result.Notes, opts)
	if len(result.Locations) == 0 {
		warnIfIndexBuilding(result.Ready, result.Notes, opts)
		fmt.Fprintf(os.Stderr, "No references found for %s", module)
		if function != "" {
			fmt.Fprintf(os.Stderr, ".%s", function)
		}
		fmt.Fprintln(os.Stderr)
		os.Exit(1)
	}
	for _, r := range result.Locations {
		fmt.Printf("%s:%d\n", r.FilePath, r.Line)
	}
}

// cmdStop asks the workspace daemon to exit. The workspace is shared, so an
// editor or CLI client normally holds it alive; --force is the manual escape
// hatch for a daemon that is stuck, misbehaving, or simply in the way. It is
// deliberately idempotent: stopping a workspace with no daemon is success so a
// script can call it without first checking.
func cmdStop(projectRoot string, force bool) {
	projectRoot = findProjectRoot(projectRoot, false)
	ctx := context.Background()

	// --force is the manual escape hatch: terminate by process, with no
	// handshake, so it also works for a wedged daemon or one built by another
	// version. Without it, the control protocol asks politely and refuses while
	// other clients are attached.
	if force {
		if pids, err := daemon.StopForcedPIDs(ctx, projectRoot); len(pids) > 0 {
			if err != nil {
				fatal(err)
			}
			fmt.Fprintln(os.Stderr, stoppedMessage(pids))
			return
		}
	}

	client, err := daemon.Dial(ctx, projectRoot)
	if err != nil {
		var incompatible *daemon.IncompatibleDaemonError
		if errors.As(err, &incompatible) {
			cmdStopIncompatible(ctx, projectRoot, incompatible, force)
			return
		}
		var mismatch *daemon.RootMismatchError
		if errors.As(err, &mismatch) {
			if force {
				pids, stopErr := daemon.StopForcedPIDs(ctx, mismatch.Daemon)
				if stopErr != nil {
					fatal(stopErr)
				}
				if len(pids) > 0 {
					fmt.Fprintln(os.Stderr, stoppedMessage(pids))
					return
				}
			}
			fatal(mismatch)
		}
		if pid, ok := daemon.FindDaemonProcess(projectRoot); ok {
			fatal(fmt.Errorf("the project's daemon (pid %d) does not answer\nhint: `dexter stop --force` stops it", pid))
		}
		if store.IsProjectContainer(projectRoot) {
			fmt.Fprint(os.Stderr, containerStopMessage(projectRoot))
			return
		}
		fmt.Fprintf(os.Stderr, "No workspace daemon is running for %s\n", projectRoot)
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, controlCallTimeout)
	defer cancel()
	status, err := client.DaemonStatus(callCtx)
	if err != nil {
		_ = client.Close()
		fatal(err)
	}
	pid := status.PID

	callErr := client.Call(callCtx, daemon.MethodShutdown, daemon.ShutdownParams{Force: force}, nil)
	_ = client.Close()
	if callErr != nil && !force {
		fatal(fmt.Errorf("%w\nhint: `dexter stop --force` stops it anyway; attached editors reconnect to a new daemon", callErr))
	}
	if callErr != nil {
		fatal(callErr)
	}

	// Shutdown is asynchronous: it answers first, then drains and exits. Wait
	// for the process to go away. A replacement daemon another frontend started
	// in the meantime has a different pid and counts as stopped.
	waitCtx, cancelWait := context.WithTimeout(ctx, stopWait)
	defer cancelWait()
	replacementPID, waitErr := waitForDaemonStop(waitCtx, pid, func(probeCtx context.Context) stopProbeResult {
		probe, dialErr := daemon.Dial(probeCtx, projectRoot)
		if dialErr != nil {
			return stopProbeResult{running: daemon.ProcessAlive(pid) && workspaceOwned(projectRoot), pid: pid}
		}
		next, statusErr := probe.DaemonStatus(probeCtx)
		_ = probe.Close()
		if statusErr != nil {
			return stopProbeResult{running: true, pid: pid}
		}
		return stopProbeResult{running: true, pid: next.PID}
	})
	if waitErr != nil {
		fatal(waitErr)
	}
	if replacementPID != 0 {
		fmt.Fprintf(os.Stderr, "Stopped workspace daemon (pid %d); a new one (pid %d) is already serving\n", pid, replacementPID)
		return
	}
	fmt.Fprintf(os.Stderr, "Stopped workspace daemon (pid %d)\n", pid)
}

// stoppedMessage confirms a forced stop with the pids it stopped.
func stoppedMessage(pids []int) string {
	if len(pids) == 1 {
		return fmt.Sprintf("Stopped workspace daemon (pid %d)", pids[0])
	}
	list := make([]string, len(pids))
	for i, pid := range pids {
		list[i] = fmt.Sprint(pid)
	}
	return fmt.Sprintf("Stopped %d workspace daemons (pids %s)", len(pids), strings.Join(list, ", "))
}

// containerStopMessage is what `dexter stop` says in a folder of
// repositories: it has no daemon, but each of its projects can have one. A
// project's daemon runs when its socket is there.
func containerStopMessage(dir string) string {
	projects, _ := store.ContainerProjects(dir)
	var running []string
	for _, p := range projects {
		endpoint, err := daemon.ResolveEndpoint(p)
		if err != nil {
			continue
		}
		if _, err := os.Stat(endpoint.Socket); err == nil {
			running = append(running, p)
		}
	}
	if len(running) == 0 {
		return fmt.Sprintf("%s is a folder of repositories; no daemon runs for its projects\n", dir)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s is a folder of repositories; daemons run for these projects in it:\n", dir)
	for _, p := range running {
		fmt.Fprintf(&b, "  %s\n", relToRoot(dir, p))
	}
	fmt.Fprintf(&b, "hint: stop one with `dexter stop --root %s`\n", running[0])
	return b.String()
}

// stopWait bounds the wait for a daemon that agreed to stop. Its shutdown
// drains the mutation queue and checkpoints the index, which takes more than a
// few seconds on a large workspace or a loaded machine.
const stopWait = 30 * time.Second

// workspaceOwned reports whether a process holds the workspace lock. A daemon
// that exited but was not reaped yet (a zombie, as under a container init that
// reaps late) still looks alive to a signal check, but holds no lock.
func workspaceOwned(root string) bool {
	ownership, _, err := daemon.AcquireOwnership(root)
	if err != nil {
		return errors.Is(err, daemon.ErrWorkspaceOwned)
	}
	_ = ownership.Release()
	return false
}

type stopProbeResult struct {
	running bool
	pid     int
}

func waitForDaemonStop(ctx context.Context, pid int, probe func(context.Context) stopProbeResult) (int, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, fmt.Errorf("daemon (pid %d) did not stop; use `dexter stop --force` to terminate it", pid)
		}
		result := probe(ctx)
		if err := ctx.Err(); err != nil {
			return 0, fmt.Errorf("daemon (pid %d) did not stop; use `dexter stop --force` to terminate it", pid)
		}
		if !result.running {
			return 0, nil
		}
		if result.pid != pid {
			return result.pid, nil
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("daemon (pid %d) did not stop; use `dexter stop --force` to terminate it", pid)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// cmdStopIncompatible stops a daemon this build cannot speak to: a binary from
// another version owns the workspace, and starting a replacement is impossible
// while its lock is held. The control protocol has no way to ask it to exit, so
// --force terminates it by pid; without --force the user is told what that
// would cost.
func cmdStopIncompatible(ctx context.Context, root string, e *daemon.IncompatibleDaemonError, force bool) {
	if !force {
		// The error already says what to do, in both directions.
		fatal(e)
	}
	if err := daemon.ReplaceIncompatible(ctx, root, e); err != nil {
		fatal(err)
	}
	fmt.Fprintf(os.Stderr, "Stopped workspace daemon (pid %d)\n", e.DaemonPID)
}

// cmdLSP serves one editor as a thin stdio proxy onto the workspace daemon, so
// the index, watchers, and language caches are shared with every other
// frontend. The daemon starts on demand: it belongs to the workspace, not to
// this editor, the CLI, or any other frontend that happens to reach it first.
//
// The daemon checks the root and tells the editor when it does not look like a
// project. When the proxy cannot attach at all, ProxyLSP has already told the
// editor why, as the answer to its initialize request; fatal only repeats it on
// stderr for the editor's log.
func cmdLSP(projectRoot string) {
	projectRoot = findProjectRoot(projectRoot, false)
	log.SetOutput(os.Stderr)
	if store.IsProjectContainer(projectRoot) {
		log.Printf("Dexter %s for %s: a folder of repositories; each project in it has its own daemon log, which this log names when Dexter connects to it", version.Version, projectRoot)
	} else {
		log.Printf("Dexter %s for %s (log: %s)", version.Version, projectRoot, daemonLogPath(projectRoot))
	}
	if err := daemon.ProxyLSP(context.Background(), projectRoot, os.Stdin, os.Stdout); err != nil {
		fatal(err)
	}
}

// daemonLogPath is where the daemon writes its own log, including the debug
// output of a session that enabled it. A daemon-backed session cannot write to
// the editor's stderr, so the proxy's log line has to say where to look.
func daemonLogPath(root string) string {
	endpoint, err := daemon.ResolveEndpoint(root)
	if err != nil {
		return "unknown"
	}
	return endpoint.Log
}

// controlCallTimeout bounds one CLI call to the daemon. A daemon whose store is
// stuck on an unavailable filesystem must not hang a shell forever; this is
// generous enough for an incremental reindex of a large workspace.
const controlCallTimeout = 2 * time.Minute

// queryOptions carries the flags the read-only commands share.
type queryOptions struct {
	// wait blocks the request until the workspace finishes its initial index
	// build, up to this long. Zero — the default — answers immediately from
	// whatever is indexed, so a cold call stays as fast as a warm one.
	wait time.Duration
	// quiet suppresses the human-readable note on stderr.
	quiet bool
}

func (o queryOptions) waitReadyMs() int {
	if o.wait <= 0 {
		return 0
	}
	return int(o.wait.Milliseconds())
}

// warnIfIndexBuilding keeps an empty result from being read as "no matches" when
// the workspace has not finished its first reconciliation. It is a convenience
// for a human on stderr, so --quiet and DEXTER_QUIET suppress it. Callers on the
// control protocol never see it: every response carries `ready`, which is the
// programmatic way to make the same decision, and the daemon logs any request
// that actually blocked on the build.
func warnIfIndexBuilding(ready bool, notes []daemon.Note, opts queryOptions) {
	if ready || opts.quiet || envFlag("DEXTER_QUIET") {
		return
	}
	for _, note := range notes {
		switch note.Key {
		case lsp.CondIndexRebuild, lsp.CondIndexUnavailable, lsp.CondIndexFallback:
			return // printIndexNotes already said why the index is incomplete
		}
	}
	fmt.Fprintln(os.Stderr, "note: the index is still building, so results can be incomplete; run again shortly, or pass --wait 30s")
}

// printIndexNotes states on stderr that the index is being rebuilt or cannot
// be used, the same conditions an editor shows, so that an incomplete answer is
// not taken as complete. An error is printed even with --quiet: the answer is
// wrong without it. Info notes are left out; warnIfIndexBuilding covers a
// first build.
func printIndexNotes(notes []daemon.Note, opts queryOptions) {
	quiet := opts.quiet || envFlag("DEXTER_QUIET")
	for _, note := range notes {
		message := strings.TrimPrefix(note.Message, "Dexter: ")
		switch {
		case note.Severity == "error":
			fmt.Fprintf(os.Stderr, "error: %s\n", message)
		case note.Severity == "warning" && !quiet:
			fmt.Fprintf(os.Stderr, "note: %s\n", message)
		}
	}
}

func formatInt(n int) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var result []byte
	for i, ch := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			result = append(result, ',')
		}
		result = append(result, byte(ch))
	}
	return string(result)
}

// fatal prints err as `error: ...` on stderr and exits with status 1. The
// lines after the first, such as a `hint:` line, print as they are.
func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error: "+err.Error())
	os.Exit(1)
}

// mcpConfig resolves the MCP frontend's workspace roots. The fallback root and
// the roots that clients give go through the same project-root search as the
// CLI, so every frontend reaches the same daemon for one directory.
func mcpConfig(launchDir string, explicitRoot bool) (dexter_mcp.Config, error) {
	root, err := projectRootFor(launchDir, false)
	if err != nil {
		return dexter_mcp.Config{}, err
	}
	cfg := dexter_mcp.Config{Root: root, Fixed: explicitRoot, ResolveRoot: mcpClientRoot}
	if !explicitRoot {
		// The launch directory is only a guess at the workspace. Starting a
		// daemon on a directory that is not a project would index all of it.
		if err := store.NonProjectRootError(root); err != nil {
			cfg.FallbackErr = fmt.Errorf("%w. The MCP client gave no workspace root; configure the server with the project path (`dexter mcp <path>`) or start it in the project", err)
		}
	}
	return cfg, nil
}

// mcpClientRoot resolves a directory that an MCP client gives as a root, with
// the same refusal as the launch directory: a client root that is not a
// project, or that is the home directory, would start a daemon that indexes
// all of it. The MCP frontend treats a refused root as unusable.
func mcpClientRoot(dir string) (string, error) {
	root, err := projectRootFor(dir, false)
	if err != nil {
		return "", err
	}
	if err := store.NonProjectRootError(root); err != nil {
		return "", err
	}
	return root, nil
}

// cmdMCP serves MCP to an agent. Like `dexter lsp`, it is a frontend of the
// shared workspace daemon: it opens no index and starts no watcher, and every
// tool call is answered by the daemon of the session's workspace, which it
// starts when necessary. Logs go to stderr; stdout belongs to the MCP stdio
// transport.
//
// With an explicit path (or --root) every session uses that workspace.
// Without one, each session's root is negotiated through MCP roots and
// resolved like the CLI resolves its own, with the launch directory as the
// fallback for clients that give no root.
func cmdMCP(projectRoot string, listen string, listenUnsafe bool, explicitRoot bool) {
	log.SetOutput(os.Stderr)
	if listen != "" {
		if err := dexter_mcp.CheckListenAddr(listen, listenUnsafe); err != nil {
			fatal(err)
		}
	} else if listenUnsafe {
		fatal(fmt.Errorf("--listen-unsafe needs --listen"))
	}
	cfg, err := mcpConfig(projectRoot, explicitRoot)
	if err != nil {
		fatal(err)
	}
	root := cfg.Root
	frontend := dexter_mcp.NewFrontend(cfg)
	defer frontend.Close()
	if explicitRoot {
		log.Printf("Dexter %s MCP for %s (log: %s)", version.Version, root, daemonLogPath(root))
	} else {
		log.Printf("Dexter %s MCP (each session's workspace comes from the client; fallback: %s)", version.Version, root)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if listen != "" {
		ln, err := net.Listen("tcp", listen)
		if err != nil {
			fatal(err)
		}
		log.Printf("MCP server listening on %s", ln.Addr())
		if err := dexter_mcp.CheckListenAddr(listen, false); err != nil {
			log.Printf("WARNING: --listen-unsafe: the MCP server on %s has no authentication; anyone who can reach it can read this code and rename symbols", ln.Addr())
		}
		httpSrv := &http.Server{Handler: dexter_mcp.HTTPHandler(frontend), ReadHeaderTimeout: 10 * time.Second}
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = httpSrv.Shutdown(shutdownCtx)
		}()
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			fatal(err)
		}
		return
	}

	if err := dexter_mcp.RunStdio(ctx, frontend); err != nil && ctx.Err() == nil {
		fatal(err)
	}
}
