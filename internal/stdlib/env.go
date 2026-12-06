package stdlib

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// findMise locates mise. A variable so tests can hide the real one.
var findMise = func() (string, bool) { return FindExecutable("mise") }

// findErl locates erl when the tool environment has none on its PATH. A
// variable so tests can hide the real one.
var findErl = func() (string, bool) {
	if erl, ok := FindExecutable("erl"); ok {
		return erl, true
	}
	return FindViaLoginShell("erl")
}

// ToolEnv returns the environment in which to run the Elixir tools of dir:
// mix, elixir and the BEAM.
//
// The daemon keeps the environment of the frontend that started it, often an
// editor that was opened in another directory, so its PATH can lack the
// project's Erlang even when Dexter found the project's Elixir. mise gives the
// project's own environment: its tools and its [env] section, such as Erlang
// flags. elixirBinDir, the directory of the mix that Dexter found, goes on the
// PATH because mix starts with `#!/usr/bin/env elixir`. When erl is still not
// on the PATH, it is searched for as mix is.
func ToolEnv(dir, elixirBinDir string) []string {
	env := os.Environ()
	if vars, ok := miseEnv(dir); ok {
		for name, value := range vars {
			env = setEnv(env, name, value)
		}
	}
	path := envValue(env, "PATH")
	if elixirBinDir != "" {
		path = prependPath(path, elixirBinDir)
	}
	if !onPath("erl", path) {
		if erl, ok := findErl(); ok {
			path = prependPath(path, filepath.Dir(erl))
		}
	}
	return setEnv(env, "PATH", path)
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

func envValue(env []string, name string) string {
	value := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			value = v
		}
	}
	return value
}

func setEnv(env []string, name, value string) []string {
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, name+"=") })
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

// onPath reports whether path holds an executable file named name.
func onPath(name, path string) bool {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return true
		}
	}
	return false
}
