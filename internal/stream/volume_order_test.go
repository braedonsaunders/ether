package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/vault"
)

// tailGate decides about the background reads of the articles that say which
// volume a file is. Everything else is answered at once.
type tailGate struct {
	*fakeFetcher
	tails  map[string]bool
	answer func(context.Context) error // nil: held until the reader gives up

	once  sync.Once
	asked chan struct{} // closed when the first of them is asked for
}

func (g *tailGate) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	if prio != core.PriorityPrefetch || !g.tails[id] {
		return g.fakeFetcher.BodyPart(ctx, id, groups, prio)
	}
	g.once.Do(func() { close(g.asked) })
	if g.answer != nil {
		return nil, core.ArticlePart{}, g.answer(ctx)
	}
	<-ctx.Done()
	return nil, core.ArticlePart{}, ctx.Err()
}

// numbered are names that count the volumes in a way nobody takes for one set.
const (
	numbered    = "numbered"
	misnumbered = "numbered wrongly"
)

// shuffledVolumes posts a film in RAR4 volumes under names that say nothing, in
// an order that is not theirs. Only the last article of each says which one it is.
func shuffledVolumes(t *testing.T, ext string, order []int) (gate *tailGate, doc, film []byte) {
	t.Helper()
	const part = 50_000
	film = mkvBytes(33, 1_200_000)
	volumes := buildRAR(t, []archivetest.RARFile{{Name: "Real.Name.mkv", Data: film}}, archivetest.RAROptions{Version: 4, VolumeSize: 200_000})
	if len(volumes) != 7 {
		t.Fatalf("%d volumes", len(volumes))
	}
	gate = &tailGate{fakeFetcher: newFakeFetcher(), tails: map[string]bool{}, asked: make(chan struct{})}
	var files []postFile
	for _, i := range order {
		name := fmt.Sprintf("%x%s", randBytes(uint64(i+1), 12), ext)
		if ext == numbered {
			name = fmt.Sprintf("film.%03d.rar", i+1)
		}
		if ext == misnumbered {
			name = fmt.Sprintf("film.%03d.rar", []int{1, 2, 5, 4, 3, 6, 7}[i])
		}
		articles := (len(volumes[i]) + part - 1) / part
		files = append(files, postFile{name: name, data: volumes[i], subject: fmt.Sprintf(`"%s" yEnc (1/%d)`, name, articles)})
		if articles > 1 { // else its number is read with its head
			gate.tails[postID(name, articles)] = true
		}
	}
	return gate, post(t, gate.fakeFetcher, part, files...), film
}

// Volumes that were posted in another order are put right by a number in their
// last article. When the background read that looks for it ends early, or can't
// read it now, nothing may be left of the order it had so far: the next Play
// would join the film wrongly and nobody would be told.
func TestUnreadVolumeNumbersLeaveNoOrderBehind(t *testing.T) {
	// With the last volume in its place a wrong order looks right to a reader of
	// the archive. With another one there it looks like a volume that is missing.
	for _, order := range [][]int{{0, 1, 4, 3, 2, 5, 6}, {0, 5, 2, 6, 1, 4, 3}} {
		for _, ext := range []string{"", ".rar"} {
			for _, how := range []string{"a viewer takes over", "the caller ends it", "the server fails for a moment"} {
				for _, probe := range []bool{true, false} {
					t.Run(fmt.Sprintf("%v%s, %s, probe %t", order, ext, how, probe), func(t *testing.T) {
						gate, doc, film := shuffledVolumes(t, ext, order)
						if how == "the server fails for a moment" {
							gate.answer = func(context.Context) error { return errors.New("nntp: 400 try again later") }
						}
						e := newTestEngine(t, gate, nil, Options{})
						// Something else keeps the posting in memory between the two.
						held, err := e.acquire(doc, "copy")
						if err != nil {
							t.Fatal(err)
						}
						defer e.release(held)
						background, end := context.WithCancel(t.Context())
						defer end()
						done := make(chan error, 1)
						go func() {
							if probe {
								src, err := e.OpenForProbe(background, "copy", doc)
								if err == nil {
									err = src.Close()
								}
								done <- err
								return
							}
							_, err := held.ensurePlan(background, core.PriorityPrefetch, "copy")
							done <- err
						}()
						<-gate.asked
						switch how {
						case "the caller ends it":
							end()
							if err := <-done; err == nil {
								t.Fatal("a read that was ended has an answer")
							}
						case "the server fails for a moment":
							if err := <-done; err == nil {
								t.Fatal("volumes nobody could number have an order")
							}
						}
						src, err := e.Open(t.Context(), "copy", doc)
						if err != nil {
							t.Fatal(err)
						}
						defer src.Close()
						data := make([]byte, len(film))
						if n, err := src.ReadAt(data, 0); n != len(film) || !bytes.Equal(data, film) {
							t.Fatalf("%d bytes (%v), and they are not the film", n, err)
						}
						if how == "a viewer takes over" {
							if err := <-done; err != nil {
								t.Fatalf("the background job lost its answer: %v", err)
							}
						}
					})
				}
			}
		}
	}
}

// The files of a posting can be named while a Play plans it. When one of the two
// is ended, what the other has found stays.
func TestEndedReaderTakesBackOnlyItsOwnNames(t *testing.T) {
	for _, naming := range []bool{true, false} {
		t.Run(fmt.Sprintf("naming ended %t", naming), func(t *testing.T) {
			gate, xml, _ := shuffledVolumes(t, "", []int{0, 1, 4, 3, 2, 5, 6})
			e := newTestEngine(t, gate, nil, Options{})
			rel, err := e.acquire(xml, "copy")
			if err != nil {
				t.Fatal(err)
			}
			defer e.release(rel)
			ctx, end := context.WithCancel(t.Context())
			defer end()
			done := make(chan error, 1)
			ended := &builder{e: e, rel: rel, prio: core.PriorityPrefetch, fo: fetchOpts{cacheID: "copy"}}
			go func() {
				if naming {
					_, _, err := ended.probeObfuscated(ctx, ended.namableFiles(maxNamedFiles), nil, nil)
					ended.takeBack()
					done <- err
					return
				}
				_, err := rel.runBuild(ctx, ended)
				done <- err
			}()
			<-gate.asked
			if naming {
				_, err = rel.ensurePlan(t.Context(), core.PriorityLive, "copy")
			} else {
				_, err = e.NameFiles(t.Context(), "copy", xml)
			}
			if err != nil {
				t.Fatal(err)
			}
			found := snapshotArchiveOrder(rel).orig
			end()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("ended: %v", err)
			}
			for f, is := range snapshotArchiveOrder(rel).orig {
				if is != found[f] {
					t.Errorf("file %d is no longer what was found: %+v, was %+v", f.Index, is, found[f])
				}
			}
		})
	}
}

// An order that was guessed may have been saved with the copy. It opens
// without an error, so it has to be read again, once, and saved in its place.
func TestSavedVolumeOrderThatWasGuessedIsReadAgain(t *testing.T) {
	order := []int{0, 1, 4, 3, 2, 5, 6}
	for _, ext := range []string{"", ".rar"} {
		t.Run("names"+ext, func(t *testing.T) {
			gate, xml, film := shuffledVolumes(t, ext, order)
			gate.answer = nil
			doc, err := nzb.Parse(xml)
			if err != nil {
				t.Fatal(err)
			}
			learned := make(chan vault.Layout, 1)
			open := func(l *vault.Layout) core.MediaSource {
				t.Helper()
				e := newTestEngine(t, gate.fakeFetcher, nil, Options{OnLayout: func(_ string, l vault.Layout) { learned <- l }})
				src, err := e.OpenRecord(t.Context(), "copy", &vault.Record{NZB: doc, Layout: l})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { src.Close() })
				data := make([]byte, len(film))
				if n, err := src.ReadAt(data, 0); n != len(film) || !bytes.Equal(data, film) {
					t.Fatalf("%d bytes (%v), and they are not the film", n, err)
				}
				return src
			}
			open(nil)
			good := <-learned

			// What an older version saved when it had guessed: the volumes as
			// they were posted.
			guessed := good
			guessed.OrderRead = false
			guessed.Members = []vault.Member{good.Members[0]}
			m := &guessed.Members[0]
			m.Extents = append([]vault.Extent(nil), m.Extents...)
			m.Extents[2], m.Extents[4] = m.Extents[4], m.Extents[2]
			open(&guessed)
			again := <-learned
			if !again.OrderRead {
				t.Fatal("the order that was read again is not marked as read")
			}
			if src := open(&again); !src.(*source).plan.restored {
				t.Fatal("an order that was read is read again")
			}
		})
	}
}

// Names that count the volumes are an order nobody guessed: a copy saved by an
// older version opens as fast as before.
func TestSavedVolumeOrderThatIsNamedIsKept(t *testing.T) {
	film := mkvBytes(34, 1_200_000)
	for _, version := range []int{4, 5} {
		for _, named := range []bool{true, false} {
			if version == 4 && !named {
				continue // the test above
			}
			t.Run(fmt.Sprintf("RAR%d, named %t", version, named), func(t *testing.T) {
				f := newFakeFetcher()
				var files []postFile
				for i, volume := range buildRAR(t, []archivetest.RARFile{{Name: "Real.Name.mkv", Data: film}}, archivetest.RAROptions{Version: version, VolumeSize: 200_000}) {
					name := fmt.Sprintf("film.part%02d.rar", i+1)
					if !named {
						name = fmt.Sprintf("%x", randBytes(uint64(i+1), 12))
					}
					files = append(files, postFile{name: name, data: volume})
				}
				doc, err := nzb.Parse(post(t, f, 50_000, files...))
				if err != nil {
					t.Fatal(err)
				}
				learned := make(chan vault.Layout, 1)
				src, err := newTestEngine(t, f, nil, Options{OnLayout: func(_ string, l vault.Layout) { learned <- l }}).OpenRecord(t.Context(), "copy", &vault.Record{NZB: doc})
				if err != nil {
					t.Fatal(err)
				}
				defer src.Close()
				l := <-learned
				l.OrderRead = false
				again, err := newTestEngine(t, f, nil, Options{}).OpenRecord(t.Context(), "copy", &vault.Record{NZB: doc, Layout: &l})
				if err != nil {
					t.Fatal(err)
				}
				defer again.Close()
				if !again.(*source).plan.restored {
					t.Fatal("the saved order is read again")
				}
			})
		}
	}
}

// The last article of a volume can be lost for good. With one such volume its
// place is the one that is left. With more of them the order of the posting is
// kept only as long as no volume that still has its number speaks against it.
func TestLostVolumeNumbers(t *testing.T) {
	for _, c := range []struct {
		order []int
		lost  []int // places in the posting
		plays bool
	}{
		{[]int{0, 1, 4, 3, 2, 5, 6}, []int{2}, true},
		{[]int{0, 1, 4, 3, 2, 5, 6}, []int{2, 3}, false},
		{[]int{0, 1, 2, 3, 4, 5, 6}, []int{2, 3}, true},
	} {
		for _, ext := range []string{"", ".rar"} {
			t.Run(fmt.Sprintf("%v%s without %v", c.order, ext, c.lost), func(t *testing.T) {
				gate, xml, film := shuffledVolumes(t, ext, c.order)
				doc, err := nzb.Parse(xml)
				if err != nil {
					t.Fatal(err)
				}
				gone := map[string]bool{}
				for _, i := range c.lost {
					segments := doc.Files[i].Segments
					gone[segments[len(segments)-1].MessageID] = true
				}
				gate.tails, gate.answer = gone, func(context.Context) error { return core.ErrArticleMissing }
				e := newTestEngine(t, gate, nil, Options{})
				rel, err := e.acquire(xml, "copy")
				if err != nil {
					t.Fatal(err)
				}
				defer e.release(rel)
				p, err := rel.ensurePlan(t.Context(), core.PriorityPrefetch, "copy")
				if !c.plays {
					if !errors.Is(err, ErrIncomplete) {
						t.Fatalf("an order that must be wrong: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				data := make([]byte, len(film))
				if n, err := readPlan(t.Context(), e, rel, p, data, 0, core.PriorityLive, fetchOpts{cacheID: "copy"}); n != len(film) || !bytes.Equal(data, film) {
					t.Fatalf("%d bytes (%v), and they are not the film", n, err)
				}
				if l, err := p.vaultLayout(t.Context(), "copy"); l != nil || !errors.Is(err, ErrIncomplete) {
					t.Fatal("an order that was not read is saved")
				}
			})
		}
	}
}

// With a number in every name the order is known: nothing that can't be read for
// a moment keeps such a copy from playing.
func TestNumbersInNamesNeedNoOther(t *testing.T) {
	later := errors.New("nntp: 400 try again later")
	gate, xml, film := shuffledVolumes(t, numbered, []int{0, 1, 4, 3, 2, 5, 6})
	gate.answer = func(context.Context) error { return later }
	e := newTestEngine(t, gate, nil, Options{})
	rel, err := e.acquire(xml, "copy")
	if err != nil {
		t.Fatal(err)
	}
	defer e.release(rel)
	p, err := rel.ensurePlan(t.Context(), core.PriorityPrefetch, "copy")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.asked:
	default:
		t.Fatal("no volume was asked for its number")
	}
	data := make([]byte, len(film))
	if n, err := readPlan(t.Context(), e, rel, p, data, 0, core.PriorityLive, fetchOpts{cacheID: "copy"}); n != len(film) || !bytes.Equal(data, film) {
		t.Fatalf("%d bytes (%v), and they are not the film", n, err)
	}
}

// Numbers in the names can be wrong. When a volume says so and others can't be
// read now, that is asked again: it is no verdict on the copy.
func TestNumbersInNamesAgainstAVolume(t *testing.T) {
	later := errors.New("nntp: 400 try again later")
	gate, xml, film := shuffledVolumes(t, misnumbered, []int{0, 1, 2, 3, 4, 5, 6})
	doc, err := nzb.Parse(xml)
	if err != nil {
		t.Fatal(err)
	}
	clear(gate.tails)
	for _, i := range []int{1, 5} { // the place of only one would be the one left
		segments := doc.Files[i].Segments
		gate.tails[segments[len(segments)-1].MessageID] = true
	}
	gate.answer = func(context.Context) error { return later }
	e := newTestEngine(t, gate, nil, Options{})
	rel, err := e.acquire(xml, "copy")
	if err != nil {
		t.Fatal(err)
	}
	defer e.release(rel)
	if _, err := rel.ensurePlan(t.Context(), core.PriorityPrefetch, "copy"); !errors.Is(err, later) {
		t.Fatalf("a volume that can't be read now: %v", err)
	}
	clear(gate.tails)
	p, err := rel.ensurePlan(t.Context(), core.PriorityPrefetch, "copy")
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, len(film))
	if n, err := readPlan(t.Context(), e, rel, p, data, 0, core.PriorityLive, fetchOpts{cacheID: "copy"}); n != len(film) || !bytes.Equal(data, film) {
		t.Fatalf("%d bytes (%v), and they are not the film", n, err)
	}
}

// Two readers can name a file one after the other. Each takes back its own name,
// whoever ends first.
func TestNamesAreTakenBackInAnyOrder(t *testing.T) {
	for _, firstEndsFirst := range []bool{true, false} {
		gate, xml, _ := shuffledVolumes(t, "", []int{0, 1, 2, 3, 4, 5, 6})
		e := newTestEngine(t, gate, nil, Options{})
		rel, err := e.acquire(xml, "copy")
		if err != nil {
			t.Fatal(err)
		}
		pf := rel.files[3]
		was := identityOf(pf.file)
		first, second := &builder{e: e, rel: rel}, &builder{e: e, rel: rel}
		first.identifyFile(pf, "first.rar", nzb.Classify("first.rar"), false)
		second.identifyFile(pf, "second.rar", nzb.Classify("second.rar"), false)
		if firstEndsFirst {
			first.takeBack()
			if name := pf.Name(); name != "second.rar" {
				t.Errorf("the name of the second is gone: %s", name)
			}
			second.takeBack()
			if identityOf(pf.file) != was {
				t.Errorf("a name stays that both have taken back: %s %+v", pf.Name(), pf.file.Info)
			}
		} else {
			second.takeBack()
			if name := pf.Name(); name != "first.rar" {
				t.Errorf("the name of the first is gone: %s", name)
			}
			first.takeBack()
			if identityOf(pf.file) != was {
				t.Errorf("a name stays that both have taken back: %+v", pf.file.Info)
			}
		}
		e.release(rel)
	}
}

func TestNumbersContradictOrder(t *testing.T) {
	for _, c := range []struct {
		numbers []int
		want    bool
	}{
		{[]int{0, 1, -1, -1, 4}, false},
		{[]int{0, 1, -1, -1, 9}, false}, // others may still be found
		{[]int{0, 1, -1, -1, 2}, true},
		{[]int{0, 3, -1, 2, -1}, true},
		{[]int{0, 1, -1, -1, 1}, true},
		{[]int{-1, -1}, false},
	} {
		if got := numbersContradictOrder(c.numbers); got != c.want {
			t.Errorf("%v: %t", c.numbers, got)
		}
	}
}
