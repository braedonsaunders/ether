package wasm

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepHotFacts(t *testing.T) {
	for _, mode := range []string{"rank", "condition"} {
		t.Run(mode, func(t *testing.T) {
			p, err := testEngine(t).LoadJS("test.keep", "1", hotJS, nil, Limits{PoolSize: 1})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			keep, play := core.WithKeptBackground(t.Context()), core.WithExplicitPlay(t.Context())
			a := Candidate{ReleaseID: "same", Facts: json.RawMessage(`{"resolution":720,"group":"A"}`)}
			b := Candidate{ReleaseID: "same", Facts: json.RawMessage(`{"resolution":2160,"group":"B"}`)}
			switch mode {
			case "rank":
				_, _, err = p.RankBatch(keep, []Candidate{a}, nil)
				_, out, e := p.RankBatch(play, []Candidate{b}, nil)
				if err != nil || e != nil || out.MemoHits != 0 {
					t.Fatal("shared score", err, e, out)
				}
			case "condition":
				_, _, err = p.CondMatch(keep, a, "is", json.RawMessage(`"B"`))
				ok, out, e := p.CondMatch(play, b, "is", json.RawMessage(`"B"`))
				if err != nil || e != nil || out.MemoHits != 0 || !ok {
					t.Fatal("shared match", err, e, out)
				}
			}
		})
	}
}

func TestKeepHotLease(t *testing.T) {
	p, err := testEngine(t).LoadJS("test.keep", "1", hotJS, nil, Limits{PoolSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx := core.WithKeptBackground(t.Context())
	in, id, err := p.hotInstance(ctx, "rank_key", time.Minute)
	if err == nil {
		defer p.hotFor(ctx).putLease(in, id, true)
	}
	if err != nil || p.hot.snapshot().InUse != 0 {
		t.Fatal("Keep holds playback instance", err)
	}
}
