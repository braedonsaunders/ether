package keypause

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestRefusalBackoffAndServerWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p Pauses
		k := For("key")
		ctx := t.Context()
		auth, limit := errors.New("refused"), errors.New("wait")
		sent := time.Now()
		time.Sleep(time.Second)
		p.Refused(k, sent, auth)
		time.Sleep(time.Second)
		for _, minutes := range []time.Duration{5, 10, 20, 30, 30} {
			p.Refused(k, time.Now(), auth)
			p.Accepted(k, sent)
			time.Sleep(minutes*time.Minute - time.Second)
			if err := p.Check(ctx, k); err != auth {
				t.Fatalf("before %d minutes: %v", minutes, err)
			}
			time.Sleep(time.Second)
			if err := p.Check(ctx, k); err != nil {
				t.Fatalf("after %d minutes: %v", minutes, err)
			}
		}
		p.Refused(k, time.Now(), auth)
		time.Sleep(time.Second)
		if err := p.Check(Testing(ctx), k); err != nil {
			t.Fatal(err)
		}
		sent = time.Now()
		p.Wait(k, time.Hour, limit)
		p.Wait(k, time.Minute, limit)
		p.Accepted(k, sent)
		time.Sleep(59 * time.Minute)
		if err := p.Check(Testing(ctx), k); err != limit {
			t.Fatalf("test skipped active wait: %v", err)
		}
		time.Sleep(time.Minute)
		if err := p.Check(ctx, k); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPauseRequiresTwoSuccessiveRefusals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p Pauses
		k := For("key")
		ctx := t.Context()
		auth := errors.New("refused")
		sent := time.Now()
		time.Sleep(time.Second)
		for i := range 10 {
			p.Refused(k, sent, auth)
			if err := p.Check(ctx, k); err != nil {
				t.Fatalf("answer %d from one burst paused lookups: %v", i+1, err)
			}
			time.Sleep(time.Second)
		}
		p.Accepted(k, sent)
		p.Refused(k, time.Now(), auth)
		if err := p.Check(ctx, k); err != auth {
			t.Fatalf("second consecutive refusal: %v", err)
		}
		time.Sleep(time.Second)
		p.Accepted(k, time.Now())
		if err := p.Check(ctx, k); err != nil {
			t.Fatal(err)
		}
		p.Refused(k, time.Now(), auth)
		time.Sleep(time.Second)
		p.Accepted(k, time.Now())
		time.Sleep(time.Second)
		p.Refused(k, time.Now(), auth)
		if err := p.Check(ctx, k); err != nil {
			t.Fatalf("success between refusals did not reset the count: %v", err)
		}
	})
}

// On a coarse clock, a new request can start in the tick that the
// preceding response arrived. No time passes inside this test.
func TestRefusalAndSuccessInSameTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p Pauses
		k := For("key")
		auth := errors.New("refused")
		p.Refused(k, time.Now(), auth)
		p.Refused(k, time.Now(), auth)
		if err := p.Check(t.Context(), k); err != auth {
			t.Fatalf("second refusal did not pause: %v", err)
		}
		p.Accepted(k, time.Now())
		if err := p.Check(t.Context(), k); err != nil {
			t.Fatalf("success did not clear pause: %v", err)
		}
	})
}
