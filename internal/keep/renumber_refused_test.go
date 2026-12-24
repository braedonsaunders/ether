package keep

import "testing"

// A job that waits out a refusal its history had no room for keeps its time
// when its title moves: the refused release would be asked for again.
func TestRefusedReleaseWaitsThroughAMove(t *testing.T) {
	w := newTellWorld(t)
	ctx := t.Context()
	k := must(w.s.Add(ctx, Keep{TitleKey: ep(1), Profile: "4K"}, owner))
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:10'`))
	soon := testEpoch.Add(SecondLook)
	j := must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobParked, Outcome: JobWaiting, WaitUntil: soon}))
	must(w.db.ExecContext(ctx, `UPDATE keep_jobs SET found=1`))
	w.season(1, 2, 99, 10)
	w.check()
	if now := must(w.s.Job(ctx, j.ID)); now.TitleKey != ep(2) || !now.WaitUntil.Equal(soon) {
		t.Errorf("%+v", now)
	}
}
