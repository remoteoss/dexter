package stdlib

import (
	"os"
	"path/filepath"
	"testing"
)

// toolEnvWorld hides every real tool: no mise, no asdf command, no Homebrew,
// no login shell, and a home directory with no asdf shims. Each test adds what
// it needs.
type toolEnvWorld struct {
	t    *testing.T
	home string
}

func newToolEnvWorld(t *testing.T) *toolEnvWorld {
	t.Helper()
	prevMise, prevAsdf, prevShell, prevBrew := findMise, findAsdf, findErlViaLoginShell, homebrewBinDirs
	t.Cleanup(func() {
		findMise, findAsdf, findErlViaLoginShell, homebrewBinDirs = prevMise, prevAsdf, prevShell, prevBrew
	})
	findMise = func() (string, bool) { return "", false }
	findAsdf = func() (string, bool) { return "", false }
	findErlViaLoginShell = func() (string, bool) { return "", false }
	homebrewBinDirs = nil
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ASDF_DATA_DIR", "")
	t.Setenv("PATH", "/usr/bin:/bin")
	return &toolEnvWorld{t: t, home: home}
}

// erlDir makes a directory that holds an erl.
func (w *toolEnvWorld) erlDir() string {
	w.t.Helper()
	return w.erlIn(w.t.TempDir())
}

func (w *toolEnvWorld) erlIn(dir string) string {
	w.t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "erl"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		w.t.Fatal(err)
	}
	return dir
}

// asdfShims installs an asdf erl shim in the home directory.
func (w *toolEnvWorld) asdfShims() string {
	w.t.Helper()
	return w.erlIn(filepath.Join(w.home, ".asdf", "shims"))
}

// mise installs a fake mise whose environment puts erlBin first on the PATH.
func (w *toolEnvWorld) mise(erlBin string) {
	w.t.Helper()
	mise := filepath.Join(w.t.TempDir(), "mise")
	script := "#!/bin/sh\nprintf '{\"PATH\": \"" + erlBin + ":/usr/bin:/bin\"}'\n"
	if err := os.WriteFile(mise, []byte(script), 0o755); err != nil {
		w.t.Fatal(err)
	}
	findMise = func() (string, bool) { return mise, true }
}

// firstErl is the directory of the erl that a shell with env would run.
func firstErl(env []string) string {
	for _, d := range filepath.SplitList(envValue(env, "PATH")) {
		if onPath("erl", d) {
			return d
		}
	}
	return ""
}

func TestToolEnvPrefersMiseErlOverAsdf(t *testing.T) {
	w := newToolEnvWorld(t)
	miseErl := w.erlDir()
	w.mise(miseErl)
	w.asdfShims()

	if got := firstErl(ToolEnv(t.TempDir(), "")); got != miseErl {
		t.Errorf("erl comes from %q, want mise's %q", got, miseErl)
	}
}

// Without mise, the asdf shim picks the project's Erlang from .tool-versions,
// so it goes before an erl that the daemon's PATH happens to have. The asdf
// command goes on the PATH too, for shims that call it from there.
func TestToolEnvPrefersAsdfShimOverThePathErl(t *testing.T) {
	w := newToolEnvWorld(t)
	other := w.erlDir()
	t.Setenv("PATH", other+":/usr/bin:/bin")
	shims := w.asdfShims()
	asdfBin := t.TempDir()
	findAsdf = func() (string, bool) { return filepath.Join(asdfBin, "asdf"), true }

	env := ToolEnv(t.TempDir(), "")

	if got := firstErl(env); got != shims {
		t.Errorf("erl comes from %q, want the asdf shims %q", got, shims)
	}
	if path := filepath.SplitList(envValue(env, "PATH")); len(path) < 2 || path[1] != asdfBin {
		t.Errorf("PATH %v does not hold the asdf command after the shims", path)
	}
}

func TestToolEnvUsesASDF_DATA_DIR(t *testing.T) {
	w := newToolEnvWorld(t)
	data := t.TempDir()
	t.Setenv("ASDF_DATA_DIR", data)
	shims := w.erlIn(filepath.Join(data, "shims"))

	if got := firstErl(ToolEnv(t.TempDir(), "")); got != shims {
		t.Errorf("erl comes from %q, want the shims in ASDF_DATA_DIR %q", got, shims)
	}
}

// Homebrew has one Erlang for the machine: an erl that the user put on the
// PATH wins over it.
func TestToolEnvKeepsThePathErlOverHomebrew(t *testing.T) {
	w := newToolEnvWorld(t)
	chosen := w.erlDir()
	t.Setenv("PATH", chosen+":/usr/bin:/bin")
	homebrewBinDirs = []string{w.erlDir()}

	if got := firstErl(ToolEnv(t.TempDir(), "")); got != chosen {
		t.Errorf("erl comes from %q, want the one on the PATH %q", got, chosen)
	}
}

func TestToolEnvFallsBackToHomebrew(t *testing.T) {
	w := newToolEnvWorld(t)
	brew := w.erlDir()
	homebrewBinDirs = []string{t.TempDir(), brew}
	elixirBin := t.TempDir()

	env := ToolEnv(t.TempDir(), elixirBin)

	if got := firstErl(env); got != brew {
		t.Errorf("erl comes from %q, want Homebrew's %q", got, brew)
	}
	if path := filepath.SplitList(envValue(env, "PATH")); path[1] != elixirBin {
		t.Errorf("PATH %v does not hold the Elixir install of mix", path)
	}
}

func TestToolEnvFallsBackToTheLoginShell(t *testing.T) {
	w := newToolEnvWorld(t)
	shellErl := w.erlDir()
	findErlViaLoginShell = func() (string, bool) { return filepath.Join(shellErl, "erl"), true }

	if got := firstErl(ToolEnv(t.TempDir(), "")); got != shellErl {
		t.Errorf("erl comes from %q, want the login shell's %q", got, shellErl)
	}
}

// A mise that fails (an untrusted config, a broken install) leaves the
// environment as it was rather than an empty one.
func TestToolEnvSurvivesAFailingMise(t *testing.T) {
	newToolEnvWorld(t)
	mise := filepath.Join(t.TempDir(), "mise")
	if err := os.WriteFile(mise, []byte("#!/bin/sh\necho 'not trusted' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	findMise = func() (string, bool) { return mise, true }
	t.Setenv("DEXTER_TEST_MARKER", "kept")

	env := ToolEnv(t.TempDir(), "")

	if envValue(env, "DEXTER_TEST_MARKER") != "kept" || envValue(env, "PATH") != "/usr/bin:/bin" {
		t.Errorf("a failing mise changed the environment: PATH=%q", envValue(env, "PATH"))
	}
}

// exec.Cmd sets PWD to its Dir only when Env is nil, so the tools would see
// the daemon's directory.
func TestToolEnvSetsPWDToTheToolDirectory(t *testing.T) {
	newToolEnvWorld(t)
	t.Setenv("PWD", "/somewhere/else")
	dir := t.TempDir()

	if got := envValue(ToolEnv(dir, ""), "PWD"); got != dir {
		t.Errorf("PWD = %q, want the tool directory %q", got, dir)
	}
}
