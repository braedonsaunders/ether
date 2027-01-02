package app

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// plays are the conversions the servers have open.
func (f *convertedFilm) plays() (ids []string) {
	t := f.t
	t.Helper()
	rows, err := f.a.db.QueryContext(t.Context(), `SELECT session FROM placement_sessions WHERE retired=0`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// ended waits until the servers have closed what they converted for a play.
func (f *convertedFilm) ended(id string) {
	t := f.t
	t.Helper()
	for retired := false; !retired; time.Sleep(20 * time.Millisecond) {
		if err := f.a.db.QueryRowContext(t.Context(), `SELECT NOT EXISTS(SELECT 1 FROM placement_sessions WHERE session=? AND retired=0)`, id).Scan(&retired); err != nil {
			t.Fatal(err)
		}
	}
}

// over stops a play and waits until the converting server has closed it, so that
// the next one finds it free.
func (f *convertedFilm) over(stop func()) {
	f.t.Helper()
	left := f.plays()
	stop()
	for _, id := range left {
		f.ended(id)
	}
}

// A tab reload leaves a play without a stop, and the next press of the same film
// reads the source the old play read. The old play's end, however late, takes
// nothing from the new one.
func TestFilmLeftWithoutAStopStartsAgain(t *testing.T) {
	f := newConvertedFilm(t, pairOptions{})
	last := len(f.segments) - 1
	stopLeft := f.stop
	var stop func()
	for _, c := range []struct {
		resume time.Duration
		// closed: the left play is closed before the app asks for the first
		// piece, otherwise while it is watching.
		closed bool
	}{{0, true}, {30 * time.Second, true}, {0, false}, {30 * time.Second, false}} {
		t.Logf("resume %v, the left play closed first: %v", c.resume, c.closed)
		left := f.plays()
		if len(left) != 1 {
			t.Fatalf("plays before: %v", left)
		}
		stop = f.open("ts", c.resume)
		if c.resume > 0 {
			f.next = 7
		}
		if !c.closed {
			f.play()
		}
		f.ended(left[0])
		f.play()
		f.play()
		f.at(last - 4) // made from the source, which the new play has to have
		// The left page's stop arrives now. It names its own play.
		stopLeft()
		f.at(10)
		stopLeft = stop
	}
	// The last play is stopped by its app: nothing keeps its source.
	stop()
	for len(f.a.playback.Sessions()) > 0 {
		time.Sleep(20 * time.Millisecond)
	}
	for _, id := range f.plays() {
		f.ended(id)
	}
}

// A Plex app that is reloaded comes with a new transcode session, and the same
// shared source.
func TestPlexFilmLeftWithoutAStopStartsAgain(t *testing.T) {
	f := newConvertedFilm(t, pairOptions{})
	f.over(f.stop)
	f.app.header = plexDoorHeader()
	open := func(id string) {
		t.Helper()
		query := "?path=/library/metadata/" + f.pair.title.Key.String() + "&session=" + id + "&mediaIndex=0&partIndex=0&hasMDE=1&directPlay=0&directStream=0&protocol=hls&maxVideoBitrate=2000"
		f.app.next = 0
		f.app.call(http.MethodGet, "/video/:/transcode/universal/decision"+query, "")
		f.segments, f.next = nil, 0
		for playlist := "/video/:/transcode/universal/start.m3u8" + query; len(f.segments) == 0; {
			base, err := url.Parse(playlist)
			if err != nil {
				t.Fatal(err)
			}
			status, list := f.get(playlist)
			if status != http.StatusOK {
				t.Fatalf("playlist: %d %.100s", status, list)
			}
			for line := range strings.SplitSeq(string(list), "\n") {
				line = strings.TrimSpace(line)
				if line == "" || line[0] == '#' {
					continue
				}
				child, err := base.Parse(line)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(list), "#EXT-X-STREAM-INF") {
					playlist = child.RequestURI()
					break
				}
				f.segments = append(f.segments, child.RequestURI())
			}
		}
	}
	open("before-reload")
	f.play()
	for _, id := range []string{"after-reload", "after-another"} {
		left := f.plays()
		if len(left) != 1 {
			t.Fatalf("plays before: %v", left)
		}
		open(id)
		f.ended(left[0])
		f.play()
		f.play()
		f.at(len(f.segments) - 4)
		if node := ""; f.a.db.QueryRowContext(t.Context(), `SELECT node FROM placement_sessions WHERE retired=0`).Scan(&node) != nil || node != f.converter {
			t.Fatalf("the film is not converted on the other server: %q", node)
		}
	}
}
