package stdlib

import (
	"os"
	"path/filepath"
	"strings"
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
	prevMise, prevAsdf, prevShell, prevBrew := findMise, findAsdf, findErlViaLoginShell, homebrewPrefixes
	t.Cleanup(func() {
		findMise, findAsdf, findErlViaLoginShell, homebrewPrefixes = prevMise, prevAsdf, prevShell, prevBrew
	})
	findMise = func() (string, bool) { return "", false }
	findAsdf = func() (string, bool) { return "", false }
	findErlViaLoginShell = func() (string, bool) { return "", false }
	homebrewPrefixes = nil
	t.Setenv("HOMEBREW_PREFIX", "")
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

// mise installs a fake mise. Its environment puts erlBin first on the
// daemon's PATH, which it keeps, as mise does. `mise where erlang` answers
// erlangInstall, or fails when it is "" (mise does not manage Erlang).
func (w *toolEnvWorld) mise(erlBin, erlangInstall string) {
	w.t.Helper()
	mise := filepath.Join(w.t.TempDir(), "mise")
	where := "exit 1"
	if erlangInstall != "" {
		where = "echo " + erlangInstall
	}
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = where ]; then " + where + "; fi\n" +
		"printf '{\"PATH\": \"%s\"}' \"" + erlBin + ":$PATH\"\n"
	if err := os.WriteFile(mise, []byte(script), 0o755); err != nil {
		w.t.Fatal(err)
	}
	findMise = func() (string, bool) { return mise, true }
}

// tool makes a directory that holds the named executables.
func (w *toolEnvWorld) tool(names ...string) string {
	w.t.Helper()
	dir := w.t.TempDir()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\n"), 0o755); err != nil {
			w.t.Fatal(err)
		}
	}
	return dir
}

// firstIn is the directory of the named tool that a shell with env would run.
func firstIn(env []string, name string) string {
	for _, d := range filepath.SplitList(envValue(env, "PATH")) {
		if onPath(name, d) {
			return d
		}
	}
	return ""
}

// firstErl is the directory of the erl that a shell with env would run.
func firstErl(env []string) string { return firstIn(env, "erl") }

func TestToolEnvPrefersMiseErlOverAsdf(t *testing.T) {
	w := newToolEnvWorld(t)
	miseErl := w.erlDir()
	w.mise(miseErl, "")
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
	brew := t.TempDir()
	w.erlIn(filepath.Join(brew, "bin"))
	homebrewPrefixes = []string{brew}

	if got := firstErl(ToolEnv(t.TempDir(), "")); got != chosen {
		t.Errorf("erl comes from %q, want the one on the PATH %q", got, chosen)
	}
}

func TestToolEnvFallsBackToHomebrew(t *testing.T) {
	w := newToolEnvWorld(t)
	prefix := t.TempDir()
	brew := w.erlIn(filepath.Join(prefix, "bin"))
	homebrewPrefixes = []string{t.TempDir(), prefix}
	elixirBin := t.TempDir()

	env := ToolEnv(t.TempDir(), elixirBin)

	if got := firstErl(env); got != brew {
		t.Errorf("erl comes from %q, want Homebrew's %q", got, brew)
	}
	if path := filepath.SplitList(envValue(env, "PATH")); path[0] != elixirBin {
		t.Errorf("PATH %v does not start with the Elixir install of mix", path)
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

// mise env keeps the daemon's PATH after its own directories, so an erl there
// is not the project's Erlang: when mise does not manage Erlang, the asdf shim
// still wins over it.
func TestToolEnvPrefersAsdfOverAnErlThatMiseOnlyKept(t *testing.T) {
	w := newToolEnvWorld(t)
	t.Setenv("PATH", w.erlDir()+":/usr/bin:/bin")
	w.mise(w.tool("node"), "")
	shims := w.asdfShims()

	if got := firstErl(ToolEnv(t.TempDir(), "")); got != shims {
		t.Errorf("erl comes from %q, want the asdf shims %q", got, shims)
	}
}

// In a shell where mise is active, mise's Erlang is on the daemon's PATH
// before mise env runs. It is still mise's, so it wins over the asdf shim.
func TestToolEnvPrefersMiseErlInAShellWhereMiseIsActive(t *testing.T) {
	w := newToolEnvWorld(t)
	miseErl := w.erlDir()
	t.Setenv("PATH", miseErl+":/usr/bin:/bin")
	w.mise(miseErl, filepath.Dir(miseErl))
	w.asdfShims()

	if got := firstErl(ToolEnv(t.TempDir(), "")); got != miseErl {
		t.Errorf("erl comes from %q, want mise's %q", got, miseErl)
	}
}

// mix runs `#!/usr/bin/env elixir`. The asdf shims, Homebrew and mise's PATH
// can each hold another elixir, so the Elixir install of mix goes first.
func TestToolEnvPutsTheElixirOfMixFirst(t *testing.T) {
	t.Run("asdf", func(t *testing.T) {
		w := newToolEnvWorld(t)
		shims := w.asdfShims()
		if err := os.WriteFile(filepath.Join(shims, "elixir"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		elixirBin := w.tool("elixir", "mix")

		env := ToolEnv(t.TempDir(), elixirBin)

		if got := firstIn(env, "elixir"); got != elixirBin {
			t.Errorf("elixir comes from %q, want mix's %q", got, elixirBin)
		}
		if got := firstErl(env); got != shims {
			t.Errorf("erl comes from %q, want the asdf shims %q", got, shims)
		}
	})
	t.Run("mise", func(t *testing.T) {
		w := newToolEnvWorld(t)
		miseTools := w.tool("erl", "elixir")
		w.mise(miseTools, "")
		elixirBin := w.tool("elixir", "mix")

		env := ToolEnv(t.TempDir(), elixirBin)

		if got := firstIn(env, "elixir"); got != elixirBin {
			t.Errorf("elixir comes from %q, want mix's %q", got, elixirBin)
		}
		if got := firstErl(env); got != miseTools {
			t.Errorf("erl comes from %q, want mise's %q", got, miseTools)
		}
	})
}

// Windows names are not case-sensitive and its PATH is usually "Path": it is
// read and replaced, not shadowed by a second variable that holds only the
// added directories.
func TestToolEnvReadsAPathOfAnyCase(t *testing.T) {
	newToolEnvWorld(t)
	prev := envNamesFold
	t.Cleanup(func() { envNamesFold = prev })
	envNamesFold = true
	if err := os.Unsetenv("PATH"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("Path", "/system/bin")
	elixirBin := t.TempDir()

	var paths []string
	for _, kv := range ToolEnv(t.TempDir(), elixirBin) {
		if name, value, _ := strings.Cut(kv, "="); strings.EqualFold(name, "PATH") {
			paths = append(paths, value)
		}
	}

	want := elixirBin + string(filepath.ListSeparator) + "/system/bin"
	if len(paths) != 1 || paths[0] != want {
		t.Errorf("path variables %q, want one with %q", paths, want)
	}
}

// A custom Homebrew prefix, from HOMEBREW_PREFIX, goes before the defaults.
func TestToolEnvPrefersHOMEBREW_PREFIX(t *testing.T) {
	w := newToolEnvWorld(t)
	custom := t.TempDir()
	customBin := w.erlIn(filepath.Join(custom, "bin"))
	t.Setenv("HOMEBREW_PREFIX", custom)
	defaults := t.TempDir()
	w.erlIn(filepath.Join(defaults, "bin"))
	homebrewPrefixes = []string{defaults}

	if got := firstErl(ToolEnv(t.TempDir(), "")); got != customBin {
		t.Errorf("erl comes from %q, want the one in HOMEBREW_PREFIX %q", got, customBin)
	}
}

// FindExecutable searches the same Homebrew directories as ToolEnv.
func TestFindExecutableSearchesHOMEBREW_PREFIX(t *testing.T) {
	newToolEnvWorld(t)
	custom := t.TempDir()
	mix := filepath.Join(custom, "bin", "mix")
	if err := os.MkdirAll(filepath.Dir(mix), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mix, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOMEBREW_PREFIX", custom)

	if got, ok := FindExecutable("mix"); !ok || got != mix {
		t.Errorf("FindExecutable(mix) = %q, %v; want %q", got, ok, mix)
	}
}
