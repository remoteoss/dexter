package stdlib

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func stubToolFinders(t *testing.T, mise, erl string) {
	t.Helper()
	prevMise, prevErl := findMise, findErl
	t.Cleanup(func() { findMise, findErl = prevMise, prevErl })
	findMise = func() (string, bool) { return mise, mise != "" }
	findErl = func() (string, bool) { return erl, erl != "" }
}

func pathOf(env []string) []string {
	return filepath.SplitList(envValue(env, "PATH"))
}

// Without mise (asdf, Homebrew, a hand-built Erlang), the erl that Dexter can
// find goes on the PATH next to the Elixir install of mix.
func TestToolEnvFindsErlWithoutMise(t *testing.T) {
	elixirBin, erlBin := t.TempDir(), t.TempDir()
	stubToolFinders(t, "", filepath.Join(erlBin, "erl"))
	t.Setenv("PATH", "/usr/bin:/bin")

	path := pathOf(ToolEnv(t.TempDir(), elixirBin))

	if !slices.Contains(path, elixirBin) || !slices.Contains(path, erlBin) {
		t.Errorf("PATH %v lacks the Elixir install %s or the Erlang install %s", path, elixirBin, erlBin)
	}
}

// An erl that is on the PATH already is kept: no search, no second Erlang.
func TestToolEnvKeepsTheErlOnThePath(t *testing.T) {
	erlBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(erlBin, "erl"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stubToolFinders(t, "", "/elsewhere/erl")
	t.Setenv("PATH", erlBin+":/usr/bin:/bin")

	path := pathOf(ToolEnv(t.TempDir(), ""))

	if slices.Contains(path, "/elsewhere") {
		t.Errorf("PATH %v got a second Erlang although one was on it", path)
	}
}

// A mise that fails (an untrusted config, a broken install) leaves the
// environment as it was rather than an empty one.
func TestToolEnvSurvivesAFailingMise(t *testing.T) {
	mise := filepath.Join(t.TempDir(), "mise")
	if err := os.WriteFile(mise, []byte("#!/bin/sh\necho 'not trusted' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stubToolFinders(t, mise, "")
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("DEXTER_TEST_MARKER", "kept")

	env := ToolEnv(t.TempDir(), "")

	if envValue(env, "DEXTER_TEST_MARKER") != "kept" || envValue(env, "PATH") != "/usr/bin:/bin" {
		t.Errorf("a failing mise changed the environment: PATH=%q", envValue(env, "PATH"))
	}
}
