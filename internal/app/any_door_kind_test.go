package app

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
)

// A film from the viewer's own folders is not in the catalogue, and comes back
// on another server all the same.
func TestOwnFolderFilmComesBackOnAnotherServer(t *testing.T) {
	pair := newServerPair(t)
	a, b := pair.apps[0], pair.apps[1]
	ctx := t.Context()
	until(t, "capable peer", func() bool { _, _ = a.cluster.Nodes(ctx); return a.plays.Enabled() })
	key := addOwnFolderFilm(t, pair)
	second := pair.urls[1]
	pair.urls[1] = pair.urls[0]
	client, id, playlist := openDoorItem(t, pair, key)
	var pieces []string
	for depth := 0; depth < 3 && len(pieces) == 0; depth++ {
		base, err := url.Parse(playlist)
		if err != nil {
			t.Fatal(err)
		}
		list := string(client.call("GET", playlist, ""))
		for line := range strings.SplitSeq(list, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || line[0] == '#' {
				continue
			}
			u, err := base.Parse(line)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(list, "#EXT-X-STREAM-INF") {
				playlist = u.RequestURI()
				break
			}
			pieces = append(pieces, u.RequestURI())
		}
	}
	if len(pieces) < 3 || len(client.call("GET", pieces[0], "")) < 188 {
		t.Fatalf("first server: %d pieces, %v", len(pieces), client.failed)
	}
	p, err := a.plays.Lookup(ctx, "jellyfin", id)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.plays.Yield(ctx, p); err != nil {
		t.Fatal(err)
	}
	pair.urls = [2]string{second, second}
	if data := client.call("GET", pieces[1], ""); len(data) < 188 {
		t.Fatalf("second server: %d bytes: %v", len(data), client.failed)
	}
	// The first server still runs here and can answer a request passed
	// back to it, and a failed restore leaves its claim on the row: only
	// the second server's own session says that the film came back.
	if !b.frontends.broker.HasBinding(id) {
		t.Fatal("the film did not come back on the second server")
	}
	if q, err := b.plays.Lookup(ctx, "jellyfin", id); err != nil || !b.plays.Owns(q) {
		t.Fatalf("the play did not move: %v", err)
	}
}

// addOwnFolderFilm puts the pair's film in a folder of the owner's and scans it.
func addOwnFolderFilm(t *testing.T, pair *serverPair) core.RatingKey {
	t.Helper()
	ctx := t.Context()
	a, b := pair.apps[0], pair.apps[1]
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	check(os.MkdirAll(filepath.Join(dir, "Trips"), 0o700))
	file := filepath.Join(dir, "Trips", "Roadtrip.mp4")
	check(os.WriteFile(file, pair.media, 0o600))
	old := time.Now().Add(-time.Hour)
	check(os.Chtimes(file, old, old))
	svc := a.localMediaService()
	lib, err := a.libraries.CreateLocalFolders(ctx, "Home Media", core.Presentations{})
	check(err)
	root, err := svc.CreateRoot(ctx, lib.ID, dir)
	check(err)
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		Searcher: localClientsSearcher{}, Materialize: a.materializeLocalTitles, SettleAge: time.Millisecond,
		ProbeFile: func(context.Context, string) (localmedia.Probe, error) {
			return localmedia.NewProbe(core.MediaInfo{Container: "mp4", Duration: 65 * time.Second, Size: int64(len(pair.media)), FileSize: int64(len(pair.media)), BitrateKbps: 500, Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 320, Height: 240, Default: true},
				{Index: 1, Type: "audio", Codec: "aac", Channels: 1, Default: true},
			}}), nil
		},
	})
	_, err = runner.ScanRoot(ctx, strconv.FormatInt(root.ID, 10))
	check(err)
	files, err := svc.ListFilesInDir(ctx, root.ID, "Trips")
	check(err)
	if len(files) != 1 {
		t.Fatalf("files: %+v", files)
	}
	until(t, "library on the second server", func() bool { _, err := b.libraries.Get(ctx, lib.ID); return err == nil })
	return core.LocalKey(files[0].ID)
}
