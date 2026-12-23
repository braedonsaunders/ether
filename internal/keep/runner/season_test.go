package runner

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// What a verdict makes of a season's job: its release cannot be had, and it is
// over, or something has to be waited for. It is never a wait for another search.
func TestSeasonJobVerdicts(t *testing.T) {
	now := time.Unix(100000, 0)
	hash := fmt.Sprintf("%040x", 1)
	release := keep.Pick{Version: 1, Source: "ix", Release: "pack", Content: hash}
	note := func(outcome, account string) []keep.Attempt {
		return []keep.Attempt{{ReleaseID: "pack", Content: hash, Outcome: outcome, Account: account}}
	}
	for _, tc := range []struct {
		name        string
		result      Result
		had         []keep.Attempt
		downloading bool
		want        string
	}{
		{name: "matched", result: Result{Verdict: Matched}, want: "done "},
		{name: "downloading", result: Result{Verdict: Downloading}, want: "waiting downloading"},
		{name: "does not fit", result: Result{Verdict: NoRelease, Attempts: note(keep.AttemptUnfit, "")}, want: "failed no-release"},
		{name: "refused", result: Result{Verdict: Refused, Attempts: note("refused", "")}, want: "failed no-release"},
		{name: "every way tried", result: Result{Verdict: Exhausted}, want: "failed no-release"},
		{name: "nobody to add it", result: Result{Verdict: AwaitingAdd}, want: "failed no-release"},
		{name: "not out", result: Result{Verdict: Unreleased}, want: "failed no-release"},
		{name: "not out, but downloading", result: Result{Verdict: Unreleased}, downloading: true, want: "waiting unreleased"},
		{name: "renumbered", result: Result{Verdict: Renumbered}, want: "failed no-release"},
		{name: "renumbered, but downloading", result: Result{Verdict: Renumbered}, downloading: true, want: "waiting waiting"},
		{name: "never to be answered", result: Result{Err: Permanent(errors.New("no title"))}, want: "failed no-release"},
		{name: "no answer", result: Result{Err: core.ErrSourceUnavailable}, want: "waiting waiting"},
		{name: "adds off", result: Result{Verdict: AddsOff}, want: "waiting adds-off"},
		{name: "account unreadable", result: Result{Verdict: AccountUnreadable}, want: "waiting waiting"},
		{name: "a file selection stopped", result: Result{Verdict: Unverified, SelectionStop: keep.StopTrial, StopUntil: now.Add(time.Hour)}, want: "waiting selection-stopped"},
		{name: "after a failed add", result: Result{}, had: note("failed", ""), want: "failed no-release"},
		{name: "after one that failed on one account", result: Result{}, had: note("failed", "acct"), want: "waiting waiting"},
		{name: "after one passed over", result: Result{}, had: []keep.Attempt{keep.HeldNote("pack", hash, now.Add(time.Hour))}, want: "failed no-release"},
		{name: "after one passed over long ago", result: Result{}, had: []keep.Attempt{keep.HeldNote("pack", hash, now.Add(-time.Hour))}, want: "waiting waiting"},
		{name: "after one that never arrived", result: Result{}, had: note("unconfirmed-miss", ""), want: "waiting waiting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := keep.Job{ID: 1, Kind: keep.JobSeason, Status: keep.JobRunning, OwnerNode: "a", LeaseUntil: now.Add(time.Minute), ResumeRelease: release.Encode(), Attempts: tc.had}
			if tc.downloading {
				j.Outcome, j.WaitingSince = keep.JobDownloading, now.Add(-time.Hour)
			}
			got, ok := transition(j, event{action: finish, node: "a", now: now, current: true, result: tc.result})
			if s := fmt.Sprint(got.Status, " ", got.Outcome); !ok || s != tc.want {
				t.Fatalf("%q, want %q: %+v", s, tc.want, got)
			}
			if !keep.SamePick(got.ResumeRelease, release.Encode()) || got.OwnerNode != "" {
				t.Errorf("%+v", got)
			}
			if got.Status == keep.JobFailed && (got.Park != "" || !got.WaitUntil.IsZero() || !got.RetryAt.IsZero() || got.Reason != "" || got.SelectionStop != "" || got.WaitAccountFP != "") {
				t.Errorf("it is over and waits: %+v", got)
			}
		})
	}
}
