package transcode

import (
	"os"
	"testing"
	"testing/synctest"
	"time"
)

func TestAheadGivesUpAfterRepeatedRestoreFailures(t *testing.T) {
	inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
		src := r.source("restore-fails", 2*time.Minute)
		keyframesEvery(&src, 10*time.Second)
		path := r.thumbs.previewFile(src.ReleaseID, false)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		r.arrive(0, 10)
		r.report(src, 0)
		for range aheadGiveUp {
			r.through()
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		r.arrive(20)
		r.through()
		if got := r.now().opened; got != 0 {
			t.Errorf("this play attempted %d frames after giving up on restore", got)
		}
		// A new play may try the same title again.
		r.thumbs.LeaveTrickplayAhead(src.ReleaseID)
		synctest.Wait()
		r.report(src, 0)
		r.through()
		if got := r.now().opened; got == 0 {
			t.Error("a later play did not retry")
		}
	})
}
