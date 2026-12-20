package perfharness

import (
	"fmt"
	"strings"
	"testing"
)

func TestRouteSweepFingerprintEvidence(t *testing.T) {
	small := SweepSample{Work: SweepWork{Statements: map[string]SweepStatementWork{
		"select bounded": {Count: 1},
		"select grew":    {Count: 1, ScanRows: 100, SortRows: 100},
		"select removed": {Count: 1},
	}}}
	large := SweepSample{Work: SweepWork{Statements: map[string]SweepStatementWork{
		"select bounded":             {Count: 1},
		"select grew":                {Count: 1, ScanRows: 1000, SortRows: 1000},
		"update items set title = ?": {Count: 1, Write: true},
	}}}
	large.Trace.WriteTransactions = 1
	for i := range 30 {
		large.Work.Statements[fmt.Sprintf("select item_%02d", i)] = SweepStatementWork{Count: 2}
	}
	issues := []string{sweepCountVerdict, sweepScanVerdict, sweepSortVerdict, sweepWriteVerdict}
	failure := newSweepFailure(SweepKey{}, "sample", issues, small, large)
	if len(failure.FingerprintDiffs) != 25 || failure.Omitted != 8 {
		t.Fatalf("got %d displayed and %d omitted fingerprints", len(failure.FingerprintDiffs), failure.Omitted)
	}
	var report strings.Builder
	failure.writeStatements(&report)
	for _, want := range []string{
		"calls 0/1 | write calls 0/1 | update items set title = ?",
		"est. scan rows 100/1000 | est. sort rows 100/1000 | select grew",
		"+8 more fingerprints",
		"Write transactions 0/1",
	} {
		if !strings.Contains(report.String(), want) {
			t.Errorf("report did not contain %q:\n%s", want, report.String())
		}
	}
	if strings.Contains(report.String(), "select bounded") {
		t.Error("report included unchanged bounded SQL")
	}

	// An absent fingerprint is reported with zero calls at that scale.
	delete(large.Work.Statements, "update items set title = ?")
	for i := range 30 {
		delete(large.Work.Statements, fmt.Sprintf("select item_%02d", i))
	}
	failure = newSweepFailure(SweepKey{}, "sample", []string{sweepCountVerdict}, small, large)
	if len(failure.FingerprintDiffs) != 1 {
		t.Fatalf("got %d count differences, want 1", len(failure.FingerprintDiffs))
	}
	if diff := failure.FingerprintDiffs[0]; diff.SQL != "select removed" || diff.Count == nil || *diff.Count != (sweepScalePair{Small: 1}) {
		t.Errorf("wrong count difference: %+v", diff)
	}
}
