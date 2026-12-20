package app

import (
	"cmp"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/perfharness"
)

type routeSweepShard struct {
	index int
	total int
}

func readRouteSweepShard(t *testing.T) routeSweepShard {
	t.Helper()
	raw := os.Getenv("ETHER_ROUTE_SWEEP_SHARD")
	if raw == "" {
		return routeSweepShard{total: 1}
	}
	index, total, ok := strings.Cut(raw, "/")
	i, indexErr := strconv.Atoi(index)
	n, totalErr := strconv.Atoi(total)
	if !ok || indexErr != nil || totalErr != nil || n < 1 || i < 0 || i >= n {
		t.Fatalf("ETHER_ROUTE_SWEEP_SHARD must be a zero-based index and shard count, for example 0/12")
	}
	return routeSweepShard{index: i, total: n}
}

func routeSweepWorkerCount(t *testing.T, shard routeSweepShard) int {
	t.Helper()
	raw := os.Getenv("ETHER_ROUTE_SWEEP_WORKERS")
	if raw == "" {
		// The standalone SQLite sweep can use more cores without sharing a
		// PostgreSQL service. Both scales run alongside each other.
		if shard.total == 1 && os.Getenv(PerfGatePGEnv) == "" {
			return min(4, max(2, runtime.GOMAXPROCS(0)/2))
		}
		return 2
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 16 {
		t.Fatal("ETHER_ROUTE_SWEEP_WORKERS must be between 1 and 16 per scale")
	}
	return n
}

// Split request shapes across runners, keeping cold and warm on the same
// worker and the same shape on the same shard at both scales.
func (shard routeSweepShard) includes(key perfharness.SweepKey) bool {
	if shard.total == 1 {
		return true
	}
	hash := fnv.New64a()
	fmt.Fprintln(hash, key.Surface, key.Method, perfharness.RedactSweepReportText(key.Pattern), key.Client, key.Variant)
	return hash.Sum64()%uint64(shard.total) == uint64(shard.index)
}

type routeSweepShardRow struct {
	Key    perfharness.SweepKey
	Sample perfharness.SweepSample
}

type routeSweepShardReport struct {
	Index, Total  int
	FixtureDigest string
	Small, Large  []routeSweepShardRow
}

func routeSweepFixtureDigest() string {
	if digest := os.Getenv(routeSweepSQLiteFixtureDigestEnv); digest != "" {
		return digest
	}
	return os.Getenv(routeSweepPGFixtureDigestEnv)
}

func writeRouteSweepShard(t *testing.T, path string, shard routeSweepShard, small, large perfharness.SweepResults) {
	t.Helper()
	entries := func(results perfharness.SweepResults) []routeSweepShardRow {
		rows := make([]routeSweepShardRow, 0, len(results))
		for key, sample := range results {
			key.Pattern = perfharness.RedactSweepReportText(key.Pattern)
			sample.Shape = perfharness.RedactSweepReportText(sample.Shape)
			sample.Issue = perfharness.RedactSweepReportText(strings.Join(strings.Fields(sample.Issue), " "))
			// The comparison only needs to know whether a trace was recorded.
			if sample.Trace.Tag != "" {
				sample.Trace.Tag = "measured"
			}
			sample.Trace.Registration = ""
			rows = append(rows, routeSweepShardRow{Key: key, Sample: sample})
		}
		slices.SortFunc(rows, func(a, b routeSweepShardRow) int {
			return cmp.Or(
				cmp.Compare(a.Key.Surface, b.Key.Surface),
				cmp.Compare(a.Key.Method, b.Key.Method),
				cmp.Compare(a.Key.Pattern, b.Key.Pattern),
				cmp.Compare(a.Key.Client, b.Key.Client),
				cmp.Compare(a.Key.Variant, b.Key.Variant),
				cmp.Compare(a.Key.Phase, b.Key.Phase),
			)
		})
		return rows
	}
	report := routeSweepShardReport{
		Index: shard.index, Total: shard.total,
		FixtureDigest: routeSweepFixtureDigest(),
		Small:         entries(small), Large: entries(large),
	}
	data, err := json.Marshal(report)
	if err == nil {
		err = finishRouteSweepReport(path+".json", data)
	}
	if err != nil {
		t.Errorf("writing route sweep shard %d: %v", shard.index, err)
	}
}

func mergeRouteSweepShards(t *testing.T, dir string, total int) (perfharness.SweepResults, perfharness.SweepResults) {
	t.Helper()
	path := os.Getenv("ETHER_ROUTE_SWEEP_REPORT")
	if path == "" {
		t.Fatal("ETHER_ROUTE_SWEEP_REPORT is required when merging route sweep shards")
	}
	expectedDigest := routeSweepFixtureDigest()
	small, large := perfharness.SweepResults{}, perfharness.SweepResults{}
	for index := range total {
		file := filepath.Join(dir, fmt.Sprintf("shard-%d", index), filepath.Base(path)+".json")
		data, err := os.ReadFile(file)
		var report routeSweepShardReport
		if err == nil {
			err = json.Unmarshal(data, &report)
		}
		if err != nil {
			t.Errorf("missing or invalid route sweep shard %d: %v", index, err)
			continue
		}
		if report.Index != index || report.Total != total {
			t.Errorf("route sweep shard %d has the wrong index or shard count", index)
			continue
		}
		if report.FixtureDigest != expectedDigest {
			t.Errorf("route sweep shard %d fixture digest mismatch: got %q, expected %q", index, report.FixtureDigest, expectedDigest)
			continue
		}
		for _, scale := range []struct {
			name string
			rows []routeSweepShardRow
			dst  perfharness.SweepResults
		}{
			{"small", report.Small, small},
			{"large", report.Large, large},
		} {
			if len(scale.rows) == 0 {
				t.Errorf("route sweep shard %d has no %s rows", index, scale.name)
			}
			shard := routeSweepShard{index: index, total: total}
			for _, row := range scale.rows {
				if !shard.includes(row.Key) {
					t.Errorf("route sweep shard %d has a %s row assigned to another shard", index, scale.name)
					continue
				}
				if _, exists := scale.dst[row.Key]; exists {
					t.Errorf("route sweep shard %d repeats a %s row", index, scale.name)
					continue
				}
				scale.dst[row.Key] = row.Sample
			}
		}
	}
	return small, large
}
