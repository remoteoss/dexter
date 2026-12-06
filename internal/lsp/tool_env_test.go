package lsp

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeMiseProject makes a fake Elixir install whose elixir binary runs erl from
// the PATH, as the real one does, a fake Erlang install that is not on the
// PATH, and a fake mise that gives the Erlang install and ERL_ZFLAGS for the
// project only. The PATH is that of an editor that was opened in a directory
// whose mise config has no Erlang. It returns the file where erl writes the
// ERL_ZFLAGS that it got.
func fakeMiseProject(t *testing.T, server *Server) string {
	t.Helper()
	elixirBin := t.TempDir()
	erlBin := t.TempDir()
	miseBin := t.TempDir()
	seen := filepath.Join(t.TempDir(), "erl-flags")
	scripts := map[string]string{
		filepath.Join(elixirBin, "elixir"): "#!/bin/sh\nexec erl \"$@\"\n",
		filepath.Join(elixirBin, "mix"):    "#!/bin/sh\n",
		filepath.Join(erlBin, "erl"):       "#!/bin/sh\necho \"$ERL_ZFLAGS\" > " + seen + "\nexit 1\n",
		filepath.Join(miseBin, "mise"): "#!/bin/sh\n" +
			"[ \"$1 $2 $3 $4\" = \"env -C " + server.projectRoot + " --json\" ] || exit 1\n" +
			"printf '{\"PATH\": \"" + erlBin + ":/usr/bin:/bin\", \"ERL_ZFLAGS\": \"+zmml 200000\"}'\n",
	}
	for path, script := range scripts {
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", miseBin+":/usr/bin:/bin")
	server.mixBin = filepath.Join(elixirBin, "mix")
	writeTestFile(t, server.projectRoot, "mix.exs", "defmodule MyApp.MixProject do\nend\n")
	return seen
}

// The daemon keeps the environment of the frontend that started it. When an
// editor that was opened outside the project started it, the BEAM's elixir
// found no erl on that PATH and every start failed with "erl: not found". The
// BEAM starts with the project's mise environment, which also carries the
// project's Erlang flags.
func TestBeamStartsWithTheProjectMiseEnvironment(t *testing.T) {
	checkStampEachTime(t)
	server, cleanup := setupTestServer(t)
	t.Cleanup(cleanup)
	seen := fakeMiseProject(t, server)

	requestBeam(t, server)

	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("the BEAM did not run erl from the project's mise environment: %v", err)
	}
	if strings.TrimSpace(string(got)) != "+zmml 200000" {
		t.Errorf("erl got ERL_ZFLAGS %q, want the project's %q", strings.TrimSpace(string(got)), "+zmml 200000")
	}
}

// mix format runs `#!/usr/bin/env elixir`, so it needs the same environment.
func TestMixCommandUsesTheProjectMiseEnvironment(t *testing.T) {
	server, cleanup := setupTestServer(t)
	t.Cleanup(cleanup)
	fakeMiseProject(t, server)

	cmd := server.mixCommand(context.Background(), server.projectRoot, "format", "-")

	if !slices.Contains(cmd.Env, "ERL_ZFLAGS=+zmml 200000") {
		t.Errorf("mix does not get the project's ERL_ZFLAGS: %v", cmd.Env)
	}
	path := ""
	for _, kv := range cmd.Env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
		}
	}
	if !slices.Contains(filepath.SplitList(path), filepath.Dir(server.mixBin)) {
		t.Errorf("mix's PATH %q does not hold its own Elixir install, which `env elixir` needs", path)
	}
}
