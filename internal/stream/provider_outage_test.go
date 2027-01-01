package stream

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/par2/par2test"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
)

func outageEngine(t *testing.T, a, b *nntptest.Server, block bool) *Engine {
	t.Helper()
	backup := b.Provider("backup", 4)
	backup.Priority, backup.Metered = 1, block
	f := usenet.New([]config.UsenetProvider{a.Provider("primary", 4), backup}, usenet.Options{
		MinIdle: -1, KeepAlive: -1, Retries: -1, DialContext: nntptest.Dialer(a, b),
	})
	t.Cleanup(func() { f.Close() })
	return newTestEngine(t, f, nil, Options{HealthSamples: 5})
}

func TestObfuscatedVolumesWithBackupDown(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{Pipe: true})
	b := nntptest.Start(t, nntptest.Options{Pipe: true})
	video := mkvBytes(577, 450_000)
	vols := buildRAR(t, []archivetest.RARFile{{Name: "film.mkv", Data: video}},
		archivetest.RAROptions{Version: 5, VolumeSize: 300_000, NewNumbering: true})
	files := map[string][]byte{}
	for i, vol := range vols {
		files[fmt.Sprintf("film.part%02d.rar", i+1)] = vol
	}
	post, err := a.Post(files, 100_000, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// The posted total is wrong but the part covers the right bytes.
	id := post.Files[0].Segments[1].MessageID
	if _, err := a.AddYenc(id, vols[0][100_000:200_000], yenc.EncodeOptions{
		Name: "random.bin", Part: 2, Total: 829, Begin: 100_001, FileSize: 300_000,
	}); err != nil {
		t.Fatal(err)
	}
	b.SetFault(func(cmd, _ string) nntptest.Fault { return nntptest.Fault{Drop: cmd == "BODY"} })
	e := outageEngine(t, a, b, false)
	if ok, err := e.Check(t.Context(), post.NZB); !ok || err != nil {
		t.Fatalf("header recheck: %v, %v", ok, err)
	}
	if b.Stats().Commands["BODY"] == 0 || a.BodyRequests(id) < 2 {
		t.Fatalf("BODY requests: primary %d, backup %d", a.BodyRequests(id), b.Stats().Commands["BODY"])
	}
}

func TestDamageDuringCacheFillAndZIPOpen(t *testing.T) {
	for _, tc := range []struct {
		name  string
		zip   bool
		fault nntptest.Fault
	}{
		{"metered backup", false, nntptest.Fault{}},
		{"ZIP drop", true, nntptest.Fault{Drop: true}},
		{"ZIP short read", true, nntptest.Fault{Truncate: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := nntptest.Start(t, nntptest.Options{Pipe: true})
			b := nntptest.Start(t, nntptest.Options{Pipe: true})
			film := mkvBytes(12, 500_000)
			name, data := "film.mkv", film
			if tc.zip {
				name = "film.zip"
				data = buildZipArchive(t, zip.Store, []struct {
					name string
					data []byte
				}{{"film.mkv", film}})
			}
			files := map[string][]byte{name: data}
			post, err := a.Post(files, 128<<10, nntptest.PostOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := b.Post(files, 128<<10, nntptest.PostOptions{}); err != nil {
				t.Fatal(err)
			}
			segs := post.Files[0].Segments
			id := segs[len(segs)-1].MessageID
			if !tc.zip {
				id = segs[0].MessageID
			}
			if err := a.Corrupt(id); err != nil {
				t.Fatal(err)
			}
			e := outageEngine(t, a, b, !tc.zip)
			if !tc.zip {
				err = e.Prefetch(t.Context(), name, post.NZB, 0, int64(len(film)))
				if !errors.Is(err, core.ErrArticleCorrupt) || b.BodyRequests(id) != 0 {
					t.Fatalf("cache fill: %v, backup requests %d", err, b.BodyRequests(id))
				}
			} else {
				b.SetFault(func(cmd, arg string) nntptest.Fault {
					if cmd == "BODY" && arg == id {
						return tc.fault
					}
					return nntptest.Fault{}
				})
				_, err = e.Open(t.Context(), name, post.NZB)
				if !errors.Is(err, core.ErrReleaseRejected) || errors.Is(err, core.ErrArticleCorrupt) ||
					errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("ZIP directory: %v", err)
				}
				b.SetFault(nil)
			}
			if core.ConclusiveDamage(err) {
				t.Errorf("conclusive: %v", err)
			}
			src := openSource(t, e, name, post.NZB)
			if !bytes.Equal(readAll(t, src, 32<<10), film) {
				t.Fatal("wrong bytes on the next play")
			}
		})
	}
}

func TestDamagedRepostWithBackupDown(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{Pipe: true})
	b := nntptest.Start(t, nntptest.Options{Pipe: true})
	film := mkvBytes(45, 200_000)
	files := map[string][]byte{"film.mkv": film}
	post, err := a.Post(files, 50_000, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Post(files, 50_000, nntptest.PostOptions{}); err != nil {
		t.Fatal(err)
	}
	// The first copy of part 2 is absent. The existing article is its repost.
	id := post.Files[0].Segments[1].MessageID
	doc := bytes.Replace(post.NZB, []byte(">"+id+"</segment>"),
		[]byte(`>gone@x</segment><segment bytes="50000" number="2">`+id+"</segment>"), 1)
	if err := a.Corrupt(id); err != nil {
		t.Fatal(err)
	}
	b.SetFault(func(cmd, arg string) nntptest.Fault {
		return nntptest.Fault{Drop: cmd == "BODY" && arg == id}
	})
	e := outageEngine(t, a, b, false)
	src := openSource(t, e, "repost", doc)
	buf := make([]byte, 100)
	if _, err := src.ReadAt(buf, 60_000); !errors.Is(err, core.ErrArticleMissing) || core.ConclusiveDamage(err) || !repairErasure(err) || e.Stats().Missing != 0 {
		t.Fatalf("repost with an unanswered provider: %v", err)
	}
	b.SetFault(nil)
	if _, err := src.ReadAt(buf, 60_000); err != nil || !bytes.Equal(buf, film[60_000:60_100]) {
		t.Fatalf("repost after recovery: %v", err)
	}
}

// A repair that can't read its own files says nothing of the release: an
// article that every provider lacks stays confirmed.
func TestRepairReadsLeaveTheVerdict(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{Pipe: true})
	b := nntptest.Start(t, nntptest.Options{Pipe: true})
	film := mkvBytes(31, 300_000)
	files := map[string][]byte{"film.mkv": film}
	files["film.par2"], _ = par2test.Index(64<<10, []par2test.File{{Name: "film.mkv", Data: film}})
	post, err := a.Post(files, 50_000, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Post(files, 50_000, nntptest.PostOptions{}); err != nil {
		t.Fatal(err)
	}
	e := outageEngine(t, a, b, false)
	e.UpdateRepair(config.Repair{Enabled: true})
	rel, err := e.acquire(post.NZB)
	if err != nil {
		t.Fatal(err)
	}
	defer e.release(rel)
	at := slices.IndexFunc(rel.files, func(f *postedFile) bool { return f.Name() == "film.mkv" })
	if at < 0 {
		t.Fatal("no film")
	}
	var gone, parity string
	for _, f := range post.Files {
		if f.Name == "film.mkv" {
			gone = f.Segments[2].MessageID
		} else {
			parity = f.Segments[0].MessageID
		}
	}
	// The line is cut for every article but the one that both lack.
	var repairs atomic.Int32
	drop := func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" && arg == parity {
			repairs.Add(1)
		}
		return nntptest.Fault{Drop: cmd == "BODY" && arg != gone}
	}
	for _, s := range []*nntptest.Server{a, b} {
		s.SetMissing(true, gone)
		s.SetFault(drop)
	}
	read := func(slot int) bool {
		var unanswered atomic.Bool
		ctx := context.WithValue(t.Context(), buildReadsKey{}, &unanswered)
		if _, err := e.segment(ctx, rel, rel.files[at], slot, core.PriorityLive, fetchOpts{}); err == nil {
			t.Fatalf("part %d was read", slot+1)
		}
		return unanswered.Load()
	}
	if read(2) {
		t.Error("the repair's own reads leave a confirmed gap undecided")
	}
	if repairs.Load() == 0 {
		t.Error("no repair was tried")
	}
	if !read(1) {
		t.Error("a part that no provider answered for counts as decided")
	}
}
