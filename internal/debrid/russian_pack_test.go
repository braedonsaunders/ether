package debrid

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestRussianPackStoredSelection(t *testing.T) {
	h := newHarness(t, 1<<20, config.DebridRealDebrid)
	h.cacheEverywhere(testHash)
	const old = "Show.S01-S03/05 - Start.mkv"
	const wanted = "Show.S01-S03/70 - End.mkv"
	h.provs["realdebrid-0"].files = []File{
		{ID: "1", Path: old, Size: 1 << 20},
		{ID: "2", Path: wanted, Size: 1 << 20},
	}
	x := NewIndexer(&fakeInner{}, h.svc)
	r := torrentRelease("pack")
	r.Name = "Сериал / Show [S01-03]"
	r.Info = releaseparse.Parse(r.Name)
	fetch := func(want string) {
		t.Helper()
		data, err := x.FetchNZB(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		p, err := DecodePayload(data)
		if err != nil || p.Path != want {
			t.Fatalf("fetched %q, want %q, error %v", p.Path, want, err)
		}
	}
	r.Target = &core.ReleaseTarget{Season: 2, Episode: 5}
	fetch(old)
	if p, ok := h.svc.reusablePayload(t.Context(), r); !ok || p.Path != old {
		t.Fatal("original selection was not reusable")
	}
	r.Target = &core.ReleaseTarget{Season: 2, Episode: 5, ThroughNumbered: true, AbsoluteEpisode: 70}
	fetch(wanted)
	if p, ok := h.svc.reusablePayload(t.Context(), r); !ok || p.Path != wanted {
		t.Fatal("corrected selection was not reusable")
	}
}
