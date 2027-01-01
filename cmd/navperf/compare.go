package main

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"testing"
)

// A workload skipped on both sides must still fail the gate.
var workloads = [...]string{"Stable", "Changed", "Rebound", "References", "UseReferences", "Rename"}

const (
	small = "/16"
	large = "/128"
)

type measurement struct {
	Ns     int64 `json:"nsPerOp"`
	Bytes  int64 `json:"bytesPerOp"`
	Allocs int64 `json:"allocsPerOp"`
}

type results map[string]measurement

func parseResults(data []byte) (results, error) {
	var raw map[string][]testing.BenchmarkResult
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	out := make(results, len(raw))
	for _, workload := range workloads {
		for _, size := range []string{small, large} {
			name := workload + size
			samples := raw[name]
			if len(samples) != sampleCount {
				return nil, fmt.Errorf("%s: got %d samples, want %d", name, len(samples), sampleCount)
			}
			var ns, bytes, allocs [sampleCount]int64
			for i, s := range samples {
				ns[i], bytes[i], allocs[i] = s.NsPerOp(), s.AllocedBytesPerOp(), s.AllocsPerOp()
				if s.N != iterations || ns[i] <= 0 || bytes[i] <= 0 || allocs[i] <= 0 {
					return nil, fmt.Errorf("%s: invalid sample %d: %+v", name, i+1, s)
				}
			}
			slices.Sort(ns[:])
			slices.Sort(bytes[:])
			slices.Sort(allocs[:])
			const mid = sampleCount / 2
			out[name] = measurement{ns[mid], bytes[mid], allocs[mid]}
			delete(raw, name)
		}
	}
	for name := range raw {
		return nil, fmt.Errorf("unexpected benchmark %q", name)
	}
	return out, nil
}

type comparison struct {
	Base        string   `json:"base"`
	Before      results  `json:"before"`
	After       results  `json:"after"`
	Regressions []string `json:"regressions"`
}

func compare(base string, before, after results) comparison {
	report := comparison{base, before, after, []string{}}
	fail := func(format string, args ...any) {
		report.Regressions = append(report.Regressions, fmt.Sprintf(format, args...))
	}
	// Wall time is diagnostic. Allow 20% headroom plus a fixed margin
	// so small changes on tiny inputs don't block a PR.
	for _, workload := range workloads {
		for _, size := range []string{small, large} {
			name := workload + size
			a, b := before[name], after[name]
			if float64(b.Allocs) > 1.2*float64(a.Allocs)+16 {
				fail("%s: allocs/op regressed", name)
			}
			if float64(b.Bytes) > 1.2*float64(a.Bytes)+4096 {
				fail("%s: B/op regressed", name)
			}
		}
		// Repeating a bare call should grow result slices, not allocate
		// per call, even if the target branch predates binding reuse.
		old := before[workload+large].Allocs - before[workload+small].Allocs
		now := after[workload+large].Allocs - after[workload+small].Allocs
		bindings := workload == "Stable" || workload == "Changed"
		if float64(now) > 1.2*float64(old)+16 || bindings && now > 32 {
			fail("%s: allocation growth regressed (%d -> %d)", workload, old, now)
		}
	}
	return report
}

func (r comparison) print(w io.Writer) error {
	if _, err := fmt.Fprintf(w, "Navigation medians: %s -> working tree\n%-18s %20s %20s %20s\n",
		r.Base, "workload", "ns/op", "B/op", "allocs/op"); err != nil {
		return err
	}
	for _, workload := range workloads {
		for _, size := range []string{small, large} {
			name := workload + size
			a, b := r.Before[name], r.After[name]
			if _, err := fmt.Fprintf(w, "%-18s %9d -> %7d %9d -> %7d %9d -> %7d\n",
				name, a.Ns, b.Ns, a.Bytes, b.Bytes, a.Allocs, b.Allocs); err != nil {
				return err
			}
		}
	}
	return nil
}
