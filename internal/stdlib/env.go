package stdlib

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// envNamesFold is whether environment names ignore case, as on Windows. A
// variable so tests can turn it on.
var envNamesFold = runtime.GOOS == "windows"

// findMise locates mise. A variable so tests can hide the real one.
var findMise = func() (string, bool) { return FindExecutable("mise") }

// homebrewPrefixes are Homebrew's default prefixes: Apple silicon, then
// Intel. A variable so tests can replace them.
var homebrewPrefixes = []string{"/opt/homebrew", "/usr/local"}

// homebrewBinDirs are where Homebrew links its tools: $HOMEBREW_PREFIX/bin
// first, for a custom prefix, then the default prefixes. An editor-launched
// process often lacks HOMEBREW_PREFIX, which `brew shellenv` sets in the
// shell, so the defaults stay.
func homebrewBinDirs() []string {
	var dirs []string
	if prefix := os.Getenv("HOMEBREW_PREFIX"); prefix != "" {
		dirs = append(dirs, filepath.Join(prefix, "bin"))
	}
	for _, prefix := range homebrewPrefixes {
		if dir := filepath.Join(prefix, "bin"); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// findAsdf locates the asdf command, which asdf shims can call from the PATH.
// A variable so tests can hide the real one.
var findAsdf = func() (string, bool) { return FindExecutable("asdf") }

// findErlViaLoginShell is the last place to look for erl. A variable so tests
// can hide the real one.
var findErlViaLoginShell = func() (string, bool) { return FindViaLoginShell("erl") }

// ToolEnv returns the environment in which to run the Elixir tools of dir:
// mix, elixir and the BEAM.
//
// The daemon keeps the environment of the frontend that started it, often an
// editor that was opened in another directory, so its PATH can lack the
// project's Erlang even when Dexter found the project's Elixir. elixirBinDir,
// the directory of the mix that Dexter found, goes on the PATH because mix
// starts with `#!/usr/bin/env elixir`. Erlang comes from the first of:
//
//  1. mise: the project's `mise env`, which also carries the [env] section of
//     its mise.toml, such as Erlang flags.
//  2. asdf: its erl shim, which picks the Erlang of the project's
//     .tool-versions when it runs in dir. Found on disk, so the asdf command
//     need not be on the PATH.
//  3. The erl already on the PATH, which the user chose.
//  4. Homebrew, which has one Erlang for the machine.
//  5. The login shell.
func ToolEnv(dir, elixirBinDir string) []string {
	env := os.Environ()
	before := envValue(env, "PATH")
	vars, miseOK := miseEnv(dir)
	for name, value := range vars {
		env = setEnv(env, name, value)
	}
	path := envValue(env, "PATH")
	if !miseOK || !miseGaveErl(dir, before, path) {
		path = withProjectErl(path)
	}
	// Last, so that no Erlang directory (the asdf shims, Homebrew, mise's
	// PATH) puts another elixir before it.
	if elixirBinDir != "" {
		path = putFirst(path, elixirBinDir)
	}
	env = setEnv(env, "PATH", path)
	if runtime.GOOS != "windows" {
		// exec.Cmd sets PWD to Dir only when Env is nil.
		env = setEnv(env, "PWD", dir)
	}
	return env
}

// miseGaveErl reports whether the erl on path, the PATH that mise env gave,
// is the project's Erlang from mise. mise env keeps the daemon's PATH
// (before) after its own directories, so an erl there does not count. mise
// gave it when mise manages Erlang for dir (`mise where erlang`; mise reads
// .tool-versions too), or when a directory that mise added holds erl, such as
// a path in the [env] section of mise.toml.
func miseGaveErl(dir, before, path string) bool {
	if !onPath("erl", path) {
		return false
	}
	if _, ok := miseWhere("erlang", dir); ok {
		return true
	}
	kept := filepath.SplitList(before)
	for _, d := range filepath.SplitList(path) {
		if !slices.Contains(kept, d) && onPath("erl", d) {
			return true
		}
	}
	return false
}

// withProjectErl puts the Erlang that steps 2 to 5 of ToolEnv choose on path.
func withProjectErl(path string) string {
	if shims := asdfShimsDir(); onPath("erl", shims) {
		if asdf, ok := findAsdf(); ok {
			path = putFirst(path, filepath.Dir(asdf))
		}
		return putFirst(path, shims)
	}
	if onPath("erl", path) {
		return path
	}
	for _, d := range homebrewBinDirs() {
		if onPath("erl", d) {
			return prependPath(path, d)
		}
	}
	if erl, ok := findErlViaLoginShell(); ok {
		return prependPath(path, filepath.Dir(erl))
	}
	return path
}

// asdfShimsDir is where asdf keeps its shims: $ASDF_DATA_DIR/shims, else
// ~/.asdf/shims. It is "" when the home directory is unknown.
func asdfShimsDir() string {
	if d := os.Getenv("ASDF_DATA_DIR"); d != "" {
		return filepath.Join(d, "shims")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".asdf", "shims")
}

// miseEnv asks mise for the environment of dir.
func miseEnv(dir string) (map[string]string, bool) {
	mise, ok := findMise()
	if !ok {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), detectionTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, mise, "env", "-C", dir, "--json").Output()
	if err != nil {
		return nil, false
	}
	var vars map[string]string
	if err := json.Unmarshal(out, &vars); err != nil {
		return nil, false
	}
	return vars, true
}

// envName reports whether kv sets the variable name: on Windows in any case,
// where PATH is usually "Path".
func envName(kv, name string) (string, bool) {
	k, v, ok := strings.Cut(kv, "=")
	if !ok {
		return "", false
	}
	if envNamesFold {
		return v, strings.EqualFold(k, name)
	}
	return v, k == name
}

func envValue(env []string, name string) string {
	value := ""
	for _, kv := range env {
		if v, ok := envName(kv, name); ok {
			value = v
		}
	}
	return value
}

func setEnv(env []string, name, value string) []string {
	env = slices.DeleteFunc(env, func(kv string) bool {
		_, ok := envName(kv, name)
		return ok
	})
	return append(env, name+"="+value)
}

// prependPath puts dir first on path unless path already holds it.
func prependPath(path, dir string) string {
	if slices.Contains(filepath.SplitList(path), dir) {
		return path
	}
	if path == "" {
		return dir
	}
	return dir + string(filepath.ListSeparator) + path
}

// putFirst puts dir first on path, and takes it from where it was.
func putFirst(path, dir string) string {
	rest := slices.DeleteFunc(filepath.SplitList(path), func(d string) bool { return d == dir })
	return strings.Join(append([]string{dir}, rest...), string(filepath.ListSeparator))
}

// onPath reports whether path holds an executable file named name: on
// Windows name.exe, name.cmd or name.bat, which have no execute bits.
func onPath(name, path string) bool {
	names, needExec := []string{name}, true
	if runtime.GOOS == "windows" {
		names, needExec = []string{name + ".exe", name + ".cmd", name + ".bat"}, false
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		for _, n := range names {
			info, err := os.Stat(filepath.Join(dir, n))
			if err == nil && !info.IsDir() && (!needExec || info.Mode()&0o111 != 0) {
				return true
			}
		}
	}
	return false
}
