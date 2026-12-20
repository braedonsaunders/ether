package perfharness

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/textclip"
)

const (
	sweepWriteVerdict    = "write on read"
	sweepCountVerdict    = "statement count differs"
	sweepScanVerdict     = "estimated scan rows grow"
	sweepSortVerdict     = "estimated temporary sort input grows"
	maxSweepFingerprints = 25
	maxSweepSQLBytes     = 300
)

var sweepReportCredentials = regexp.MustCompile(`(?i)((?:X-Plex-Token|X-Emby-Token|api_key|apikey|access_token|token|password)=)[^&|[:space:]]+`)

// RedactSweepReportText removes credentials from request and scenario text.
func RedactSweepReportText(s string) string {
	return sweepReportCredentials.ReplaceAllString(s, "${1}REDACTED")
}

// SweepFailure is the JSON record for one failing request and cache state.
type SweepFailure struct {
	Surface           string                 `json:"surface"`
	Client            string                 `json:"client"`
	Request           string                 `json:"request"`
	Scenario          string                 `json:"scenario"`
	Cache             string                 `json:"cache"`
	Variant           string                 `json:"variant,omitempty"`
	Verdicts          []string               `json:"verdicts"`
	FingerprintDiffs  []sweepFingerprintDiff `json:"fingerprint_diffs"`
	WriteTransactions *sweepScalePair        `json:"write_transactions,omitempty"`
	Omitted           int                    `json:"omitted_fingerprints,omitempty"`
}

type sweepFingerprintDiff struct {
	Fingerprint string          `json:"fingerprint"`
	SQL         string          `json:"sql"`
	Count       *sweepScalePair `json:"count,omitempty"`
	ScanRows    *sweepScalePair `json:"scan_rows,omitempty"`
	SortRows    *sweepScalePair `json:"sort_rows,omitempty"`
	WriteCalls  *sweepScalePair `json:"write_calls,omitempty"`
}

type sweepScalePair struct {
	Small int64 `json:"small"`
	Large int64 `json:"large"`
}

var sweepSQLLine = strings.NewReplacer("\n", " ", "\r", " ", "\t", " ")

func newSweepFailure(key SweepKey, shape string, issues []string, small, large SweepSample) SweepFailure {
	failure := SweepFailure{
		Surface: key.Surface, Client: RedactSweepReportText(key.Client),
		Request: key.Method + " " + RedactSweepReportText(key.Pattern), Scenario: RedactSweepReportText(shape),
		Cache: key.Phase, Variant: RedactSweepReportText(key.Variant),
		Verdicts: make([]string, 0, len(issues)), FingerprintDiffs: make([]sweepFingerprintDiff, 0),
	}
	for _, issue := range issues {
		failure.Verdicts = append(failure.Verdicts, RedactSweepReportText(issue))
	}
	write := slices.Contains(issues, sweepWriteVerdict)
	scan := slices.Contains(issues, sweepScanVerdict)
	sort := slices.Contains(issues, sweepSortVerdict)
	if !write && !scan && !sort && !slices.Contains(issues, sweepCountVerdict) {
		return failure
	}
	if write && max(small.Trace.WriteTransactions, large.Trace.WriteTransactions) > 0 {
		failure.WriteTransactions = &sweepScalePair{small.Trace.WriteTransactions, large.Trace.WriteTransactions}
	}

	// Match by the entire normalized statement before clipping the display.
	fingerprints := make(map[string]struct{}, len(small.Work.Statements)+len(large.Work.Statements))
	for sql := range small.Work.Statements {
		fingerprints[sql] = struct{}{}
	}
	for sql := range large.Work.Statements {
		fingerprints[sql] = struct{}{}
	}
	for sql := range fingerprints {
		s, l := small.Work.Statements[sql], large.Work.Statements[sql]
		var diff sweepFingerprintDiff
		if s.Count != l.Count {
			diff.Count = &sweepScalePair{s.Count, l.Count}
		}
		if scan && l.ScanRows > s.ScanRows {
			diff.ScanRows = &sweepScalePair{s.ScanRows, l.ScanRows}
		}
		if sort && l.SortRows > s.SortRows {
			diff.SortRows = &sweepScalePair{s.SortRows, l.SortRows}
		}
		if write && (s.Write || l.Write) {
			diff.WriteCalls = &sweepScalePair{s.Count, l.Count}
		}
		if diff.Count == nil && diff.ScanRows == nil && diff.SortRows == nil && diff.WriteCalls == nil {
			continue
		}
		id := sha256.Sum256([]byte(sql))
		diff.Fingerprint = fmt.Sprintf("%x", id[:12])
		diff.SQL = RedactSweepReportText(sweepSQLLine.Replace(sql))
		if len(diff.SQL) > maxSweepSQLBytes {
			diff.SQL = textclip.Bytes(diff.SQL, maxSweepSQLBytes-3) + "…"
		}
		failure.FingerprintDiffs = append(failure.FingerprintDiffs, diff)
	}
	// Keep write and plan evidence ahead of count-only entries when capped.
	priority := func(d sweepFingerprintDiff) int {
		switch {
		case d.WriteCalls != nil:
			return 0
		case d.ScanRows != nil || d.SortRows != nil:
			return 1
		default:
			return 2
		}
	}
	slices.SortFunc(failure.FingerprintDiffs, func(a, b sweepFingerprintDiff) int {
		return cmp.Or(cmp.Compare(priority(a), priority(b)), cmp.Compare(a.SQL, b.SQL), cmp.Compare(a.Fingerprint, b.Fingerprint))
	})
	if len(failure.FingerprintDiffs) > maxSweepFingerprints {
		failure.Omitted = len(failure.FingerprintDiffs) - maxSweepFingerprints
		failure.FingerprintDiffs = failure.FingerprintDiffs[:maxSweepFingerprints]
	}
	return failure
}

func (failure SweepFailure) writeStatements(w io.Writer) {
	for _, diff := range failure.FingerprintDiffs {
		fmt.Fprintf(w, "  SQL %s", diff.Fingerprint)
		for _, metric := range []struct {
			label string
			pair  *sweepScalePair
		}{
			{"calls", diff.Count}, {"est. scan rows", diff.ScanRows},
			{"est. sort rows", diff.SortRows}, {"write calls", diff.WriteCalls},
		} {
			if metric.pair != nil {
				fmt.Fprintf(w, " | %s %d/%d", metric.label, metric.pair.Small, metric.pair.Large)
			}
		}
		fmt.Fprintf(w, " | %s\n", diff.SQL)
	}
	if failure.Omitted > 0 {
		fmt.Fprintf(w, "  +%d more fingerprints\n", failure.Omitted)
	}
	if pair := failure.WriteTransactions; pair != nil {
		fmt.Fprintf(w, "  Write transactions %d/%d\n", pair.Small, pair.Large)
	}
}
