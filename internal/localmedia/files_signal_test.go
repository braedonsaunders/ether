package localmedia_test

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
)

// Whatever is kept about a title goes once one of its files goes, comes back,
// moves or is replaced, and stays while a scan finds everything as it was.
func TestEveryChangeOfATitlesFileIsAnnounced(t *testing.T) {
	signals := 0
	_, svc := openSvcDB(t, localmedia.Options{OnMembershipChanged: func(core.LibraryID) { signals++ }})
	ctx := t.Context()
	root, err := svc.CreateRoot(ctx, 1, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	day := time.Unix(1700000000, 0)
	entry := func(name string, size int64) localmedia.Entry {
		return localmedia.Entry{RelPath: name, Size: size, ModTime: day, Kind: localmedia.KindVideo}
	}
	apply := func(ch localmedia.Change) {
		t.Helper()
		if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{ch}); err != nil {
			t.Fatal(err)
		}
	}
	const name, moved = "Film (2000) 2160p.mkv", "Film (2000)/Film 2160p.mkv"
	apply(localmedia.Change{Op: localmedia.OpAdded, Entry: entry(name, 10)})
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{RelPath: name, Kind: "movie", Confidence: 1, Source: "parse+search",
		Candidates: []localmedia.Candidate{{TMDB: 9, Title: "Film", Year: 2000, Kind: "movie", Score: 1}}}}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		what string
		ch   localmedia.Change
		want bool
	}{
		{"as it was", localmedia.Change{Op: localmedia.OpModified, Entry: entry(name, 10)}, false},
		{"gone", localmedia.Change{Op: localmedia.OpMissing, Entry: entry(name, 10)}, true},
		{"still gone", localmedia.Change{Op: localmedia.OpMissing, Entry: entry(name, 10)}, false},
		{"back", localmedia.Change{Op: localmedia.OpAdded, Entry: entry(name, 10)}, true},
		{"moved", localmedia.Change{Op: localmedia.OpMoved, Entry: entry(moved, 10), FromRelPath: name}, true},
		{"replaced", localmedia.Change{Op: localmedia.OpModified, Entry: entry(moved, 20)}, true},
		{"a stranger", localmedia.Change{Op: localmedia.OpAdded, Entry: entry("Other.mkv", 10)}, false},
	} {
		signals = 0
		if apply(step.ch); (signals != 0) != step.want {
			t.Errorf("%s: %d signals", step.what, signals)
		}
	}
}
