// Command navperf compares the working tree with a local commit without
// switching branches or touching the index. Run with go run ./cmd/navperf HEAD.
package main

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	benchmarkFile = "internal/lsp/navigation_perf_test.go"
	iterations    = 20
	sampleCount   = 5
)

func main() {
	asJSON := flag.Bool("json", false, "print the comparison as JSON")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: go run ./cmd/navperf [-json] <base-ref>")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 || flag.Arg(0) == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(flag.Arg(0), *asJSON); err != nil {
		fmt.Fprintln(os.Stderr, "navperf:", err)
		os.Exit(1)
	}
}

func run(ref string, asJSON bool) (err error) {
	root, err := git("rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	base, err := git("rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "navperf-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()

	baseline := filepath.Join(tmp, "base")
	if err := snapshot(root, base, baseline); err != nil {
		return fmt.Errorf("preparing %s: %w", base, err)
	}
	before, err := benchmark(baseline, filepath.Join(tmp, "base.json"))
	if err != nil {
		return fmt.Errorf("base: %w", err)
	}
	after, err := benchmark(root, filepath.Join(tmp, "current.json"))
	if err != nil {
		return fmt.Errorf("working tree: %w", err)
	}
	report := compare(base, before, after)
	if asJSON {
		err = json.NewEncoder(os.Stdout).Encode(report)
	} else {
		err = report.print(os.Stdout)
	}
	if err != nil {
		return err
	}
	if len(report.Regressions) > 0 {
		return fmt.Errorf("regressions:\n%s", strings.Join(report.Regressions, "\n"))
	}
	return nil
}

func git(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}

func snapshot(root, commit, dir string) error {
	archive := dir + ".zip"
	if _, err := git("-C", root, "archive", "--format=zip", "-0", "--output="+archive, commit); err != nil {
		return err
	}
	z, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	copyErr := os.CopyFS(dir, z)
	if err := errors.Join(copyErr, z.Close()); err != nil {
		return err
	}
	// Both sides must run the same workload and correctness assertions,
	// including when the benchmark itself is uncommitted or new to this PR.
	src, err := os.ReadFile(filepath.Join(root, benchmarkFile))
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, benchmarkFile), src, 0644)
}

func benchmark(dir, output string) (results, error) {
	cmd := exec.Command("go", "test", "-buildvcs=false", "-mod=readonly", "./internal/lsp",
		"-run=^TestNavigationPerfJSON$", "-cpu=1", "-count=1", fmt.Sprintf("-benchtime=%dx", iterations),
		"-args", "-navperf.output="+output, fmt.Sprintf("-navperf.samples=%d", sampleCount))
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GOWORK=off")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go test: %w\n%s", err, out)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		return nil, err
	}
	return parseResults(data)
}
