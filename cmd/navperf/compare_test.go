package main

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"
)

func TestBenchmarkMedians(t *testing.T) {
	// Different samples supply the median in each column. Each value is
	// a total, not a per-op metric, in testing.BenchmarkResult.
	raw := map[string][]testing.BenchmarkResult{}
	for _, name := range []string{
		"Stable/16", "Stable/128", "Changed/16", "Changed/128", "Rebound/16", "Rebound/128",
		"References/16", "References/128", "UseReferences/16", "UseReferences/128", "Rename/16", "Rename/128",
	} {
		for i, ns := range []int{10, 999, 40, 20, 30} {
			raw[name] = append(raw[name], testing.BenchmarkResult{
				N: 20, T: time.Duration(ns * 20), MemBytes: uint64(2000 + i*20),
				MemAllocs: []uint64{100, 60, 20, 80, 40}[i],
			})
		}
	}
	parse := func() (results, error) {
		data, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		return parseResults(data)
	}
	got, err := parse()
	if err != nil || got["Rename/128"] != (measurement{Ns: 30, Bytes: 102, Allocs: 3}) {
		t.Fatalf("medians: %+v, %v", got, err)
	}
	const name = "Changed/128"
	samples := raw[name]
	for _, n := range []int{0, 4, 6} {
		raw[name] = append(samples, samples[0])[:n]
		if _, err := parse(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%d samples: %v", n, err)
		}
	}
	raw[name] = samples
	for _, invalid := range []testing.BenchmarkResult{
		{N: 1, T: 1234, MemBytes: 3000, MemAllocs: 100},
		{N: 20, T: 1234, MemBytes: 3000},
	} {
		raw[name][0] = invalid
		if _, err := parse(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("bad sample %+v: %v", invalid, err)
		}
	}
	delete(raw, name)
	if _, err := parse(); err == nil || !strings.Contains(err.Error(), name) {
		t.Errorf("missing workload: %v", err)
	}
}

func TestRegressionLimits(t *testing.T) {
	base := results{}
	for _, workload := range workloads {
		base[workload+small] = measurement{Ns: 100, Bytes: 1000, Allocs: 100}
		base[workload+large] = measurement{Ns: 150, Bytes: 2000, Allocs: 120}
	}
	for _, tc := range []struct {
		name, workload string
		small, large   int64
		bytes          int64
		want           string
	}{
		{"at limits, slower clock", "Rename", 136, 160, 5296, ""},
		{"absolute allocations", "Rename", 137, 160, 5296, "allocs/op"},
		{"absolute memory", "References", 100, 120, 5297, "B/op"},
		{"relative growth at limit", "References", 100, 140, 1000, ""},
		{"relative growth only", "References", 100, 141, 1000, "growth"},
		{"binding growth at limit", "Stable", 100, 132, 1000, ""},
		{"stable binding growth only", "Stable", 100, 133, 1000, "growth"},
		{"changed binding growth only", "Changed", 100, 133, 1000, "growth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			after := maps.Clone(base)
			after[tc.workload+small] = measurement{Ns: 5000, Bytes: tc.bytes, Allocs: tc.small}
			after[tc.workload+large] = measurement{Ns: 6000, Bytes: 2000, Allocs: tc.large}
			got := compare("base", base, after).Regressions
			if tc.want == "" {
				if len(got) > 0 {
					t.Errorf("unexpected regression: %v", got)
				}
			} else if len(got) != 1 || !strings.Contains(got[0], tc.workload) || !strings.Contains(got[0], tc.want) {
				t.Errorf("got %v, want %s regression in %s", got, tc.want, tc.workload)
			}
		})
	}
}
