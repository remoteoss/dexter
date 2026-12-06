package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/remoteoss/dexter/internal/daemon"
	"github.com/remoteoss/dexter/internal/store"
)

// cmdPrune lists the old Dexter indexes that no session uses: those in the
// directories above the project of start, and the own index of a folder that
// only holds other projects. With del, it deletes each one that no daemon
// owns (store.RemoveIndex). It returns an error when an index could not be
// deleted. The list and what was deleted go to out; an index it could not
// delete goes to warn, as a warning.
func cmdPrune(start string, del bool, out, warn io.Writer) error {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format, args...) }
	warning := func(format string, args ...any) { _, _ = fmt.Fprintf(warn, "warning: "+format+"\n", args...) }
	root := store.ResolveRoot(start)
	var stray []store.StrayIndex
	if root.Kind == store.Container {
		if s, ok := store.StrayIndexAt(root.Dir); ok {
			stray = append(stray, s)
		}
	}
	stray = append(stray, store.StrayIndexesAbove(root.Dir)...)
	if len(stray) == 0 {
		say("No old Dexter indexes for %s.\n", root.Dir)
		return nil
	}
	var total int64
	say("Old Dexter indexes that no session uses:\n")
	for _, s := range stray {
		say("  %s (%s)\n", store.DBDir(s.Dir), store.FormatBytes(s.Bytes))
		total += s.Bytes
	}
	if !del {
		say("Run `dexter prune --delete` to delete them (%s).\n", store.FormatBytes(total))
		return nil
	}

	failed := 0
	var freed int64
	for _, s := range stray {
		// The workspace lock: a daemon that serves that directory (started
		// with --root, or by an editor there) keeps its index, and no daemon
		// can open the index while it goes.
		ownership, _, err := daemon.AcquireOwnership(s.Dir)
		if errors.Is(err, daemon.ErrWorkspaceOwned) {
			warning("skipped %s: a Dexter daemon uses it; close the editors that have %s open, run `dexter stop --root %s`, then run prune again", store.DBDir(s.Dir), s.Dir, s.Dir)
			failed++
			continue
		}
		if err != nil {
			warning("skipped %s: %v", store.DBDir(s.Dir), err)
			failed++
			continue
		}
		err = store.RemoveIndex(s.Dir)
		_ = ownership.Release()
		var other *store.OtherFilesError
		if errors.As(err, &other) {
			freed += s.Bytes
			say("Deleted the index in %s (%s). The directory stays: it also holds %s.\n", store.DBDir(s.Dir), store.FormatBytes(s.Bytes), strings.Join(other.Names, ", "))
			continue
		}
		if err != nil {
			warning("could not delete %s: %v", store.DBDir(s.Dir), err)
			failed++
			continue
		}
		freed += s.Bytes
		say("Deleted %s (%s)\n", store.DBDir(s.Dir), store.FormatBytes(s.Bytes))
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d old indexes were not deleted", failed, len(stray))
	}
	say("Freed %s.\n", store.FormatBytes(freed))
	return nil
}
