package lsp

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/remoteoss/dexter/internal/parser"
	"github.com/remoteoss/dexter/internal/store"
)

// The gate copies this file to the target commit. Use the common navigation
// APIs, not test helpers that only started accepting testing.B on this branch.
func navigationBenchmarks(run func(string, func(*testing.B))) {
	for _, n := range []int{16, 128} {
		run(fmt.Sprintf("Stable/%d", n), func(b *testing.B) { benchmarkBindings(b, n, false) })
		run(fmt.Sprintf("Changed/%d", n), func(b *testing.B) { benchmarkBindings(b, n, true) })
		run(fmt.Sprintf("Rebound/%d", n), func(b *testing.B) { benchmarkAliasChanges(b, n) })
		run(fmt.Sprintf("References/%d", n), func(b *testing.B) { benchmarkQualifiedReferences(b, n, false) })
		run(fmt.Sprintf("UseReferences/%d", n), func(b *testing.B) { benchmarkQualifiedReferences(b, n, true) })
		run(fmt.Sprintf("Rename/%d", n), func(b *testing.B) { benchmarkAliasRename(b, n) })
	}
}

func BenchmarkNavigationPerf(b *testing.B) {
	navigationBenchmarks(func(name string, bench func(*testing.B)) {
		b.Run(name, bench)
	})
}

var (
	navperfOutput  = flag.String("navperf.output", "", "write navigation benchmark results to this JSON file")
	navperfSamples = flag.Int("navperf.samples", 1, "measurements per navigation benchmark")
)

// go test -json wraps benchmark numbers in text. Give cmd/navperf the actual
// BenchmarkResults instead. Benchmark each leaf, not the aggregate parent.
func TestNavigationPerfJSON(t *testing.T) {
	if *navperfOutput == "" {
		t.Skip("run via go run ./cmd/navperf <base-ref>")
	}
	results := make(map[string][]testing.BenchmarkResult)
	navigationBenchmarks(func(name string, bench func(*testing.B)) {
		for range *navperfSamples {
			r := testing.Benchmark(bench)
			if r.N == 0 {
				t.Fatalf("%s failed or skipped; rerun with -bench=BenchmarkNavigationPerf/%s for details", name, name)
			}
			results[name] = append(results[name], r)
		}
	})
	data, err := json.Marshal(results)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(*navperfOutput, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func navigationPerfProject(b *testing.B, worker string) (*Server, string) {
	root := b.TempDir()
	st, err := store.Open(root)
	if err != nil {
		b.Fatal(err)
	}
	s := NewServer(st, root)
	b.Cleanup(func() {
		s.index.backgroundWork.Wait()
		if err := st.Close(); err != nil {
			b.Fatal(err)
		}
	})
	index := func(name, text string) string {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(text), 0644); err != nil {
			b.Fatal(err)
		}
		defs, refs, err := parser.ParseFile(path)
		if err != nil {
			b.Fatal(err)
		}
		if err := st.IndexFileWithRefs(path, defs, refs); err != nil {
			b.Fatal(err)
		}
		return path
	}
	index("providers.ex", `defmodule SharedLib.Tools do
  def decorate(x), do: x
end
defmodule SharedLib.More do
  def tag(x), do: {:tag, x}
end
defmodule MyApp.Other do
  def decorate(x), do: {:other, x}
end
`)
	return s, index("worker.ex", worker)
}

// Move the second import into the middle of the clause. The same bare call
// occurs on both sides of the change; a second name uses the new binding.
func benchmarkBindings(b *testing.B, n int, changed bool) {
	outer, inner, first := "  import SharedLib.More\n", "", 5
	if changed {
		outer, inner, first = "", "    import SharedLib.More\n", 4
	}
	calls := strings.Repeat("    decorate(x)\n", n)
	worker := "defmodule MyApp.Worker do\n  import SharedLib.Tools\n" + outer +
		"  def run(x) do\n" + calls + inner + "    tag(x)\n" + calls + "  end\nend\n"
	s, _ := navigationPerfProject(b, worker)
	providers := filepath.Join(s.projectRoot, "providers.ex")
	want := make([]int, 2*n)
	for i := range n {
		want[i], want[n+i] = first+i, n+6+i
	}
	b.ReportAllocs()
	for b.Loop() {
		out, err := s.CalleesOf("MyApp.Worker", "run")
		if err != nil || len(out) != 2 || out[0].Module != "SharedLib.Tools" || out[0].Function != "decorate" ||
			out[0].FilePath != providers || out[0].Line != 2 || !slices.Equal(out[0].Calls, want) ||
			out[1].Module != "SharedLib.More" || out[1].Function != "tag" || out[1].FilePath != providers ||
			out[1].Line != 5 || !slices.Equal(out[1].Calls, []int{n + 5}) {
			b.Fatalf("wrong callees: %+v, %v", out, err)
		}
	}
}

func qualifiedWorker(module string, n int) string {
	return "defmodule MyApp.Worker do\n  alias SharedLib." + module + "\n  def run(x) do\n" +
		strings.Repeat("    "+module+".decorate(x)\n    MyApp.Other.decorate(x)\n", n) + "  end\nend\n"
}

const aliasProvider = `defmodule SharedLib.Names do
  defmacro __using__(_) do
    quote do
      alias SharedLib.More
    end
  end
end
`

// Unlike Changed, the number of bindings scales with the number of calls.
func benchmarkAliasChanges(b *testing.B, n int) {
	const start = aliasProvider + "defmodule MyApp.Worker do\n  use SharedLib.Names\n  def run(x) do\n"
	var src strings.Builder
	src.WriteString(start)
	first := strings.Count(start, "\n") + 2
	want := make([]int, n)
	for i := range n {
		fmt.Fprintf(&src, "    alias SharedLib.Tools, as: T%d\n    T%d.decorate(x)\n", i, i)
		want[i] = first + 2*i
	}
	src.WriteString("  end\nend\n")
	s, _ := navigationPerfProject(b, src.String())
	providers := filepath.Join(s.projectRoot, "providers.ex")
	b.ReportAllocs()
	for b.Loop() {
		out, err := s.CalleesOf("MyApp.Worker", "run")
		if err != nil || len(out) != 1 || out[0].Module != "SharedLib.Tools" || out[0].Function != "decorate" ||
			out[0].FilePath != providers || out[0].Line != 2 || !slices.Equal(out[0].Calls, want) {
			b.Fatalf("wrong callees: %+v, %v", out, err)
		}
	}
}

func benchmarkQualifiedReferences(b *testing.B, n int, use bool) {
	var worker string
	first, step := 4, 2
	if use {
		// An unrelated injected alias must not cause a prefix scan per call.
		const start = aliasProvider + "defmodule MyApp.Worker do\n  use SharedLib.Names\n  def run(x) do\n"
		worker = start + strings.Repeat("    SharedLib.Tools.decorate(x)\n", n) + "  end\nend\n"
		first, step = strings.Count(start, "\n")+1, 1
	} else {
		worker = qualifiedWorker("Tools", n)
	}
	s, path := navigationPerfProject(b, worker)
	opts := NameReferenceOptions{Kind: NameKindCallable, ExcludeStdlib: true, HasArity: true, Arity: 1}
	b.ReportAllocs()
	for b.Loop() {
		refs, err := s.ReferenceNames("SharedLib.Tools", "decorate", opts)
		if err != nil || len(refs) != n {
			b.Fatalf("wrong references: %+v, %v", refs, err)
		}
		for i, ref := range refs {
			if ref.FilePath != path || ref.Line != first+step*i || ref.Kind != "call" || ref.IsDeclaration {
				b.Fatalf("wrong reference %d: %+v", i, ref)
			}
		}
	}
}

func benchmarkAliasRename(b *testing.B, n int) {
	s, path := navigationPerfProject(b, qualifiedWorker("Tools", n))
	plan := s.buildModuleRename("SharedLib.Tools", "SharedLib.Helpers")
	if err := plan.collectSites(); err != nil {
		b.Fatal(err)
	}
	plan.files, _ = plan.readFiles()
	want := strings.Split(qualifiedWorker("Helpers", n), "\n")
	b.ReportAllocs()
	for b.Loop() {
		// Reuse only the indexed sites and file contents, not the per-rename
		// alias and token caches. No writes or reindexing in the hot path.
		mr := moduleRename{
			server: s, oldModule: plan.oldModule, newModule: plan.newModule,
			moduleRenames: plan.moduleRenames, tokenReplacements: plan.tokenReplacements,
			allModuleDefs: plan.allModuleDefs, files: plan.files,
		}
		got := mr.applyEditsToLines(path, mr.files[path].lines, plan.sitesByFile[path])
		if mr.refuse != nil || !slices.Equal(got, want) {
			b.Fatalf("wrong rename: %v, %v", got, mr.refuse)
		}
	}
}
