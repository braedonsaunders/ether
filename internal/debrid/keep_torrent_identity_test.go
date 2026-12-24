package debrid

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A torrent file Keep sends has one content identity: it is one canonical
// bencoded dictionary. A file that is not (a second info dictionary, data
// after the end, keys out of order, a non-canonical number) is not sent:
// a public release goes as the bare magnet of its hash.
func TestKeepTorrentOneIdentity(t *testing.T) {
	info := func(name string) string {
		return fmt.Sprintf("d6:lengthi1e4:name%d:%s12:piece lengthi16384e6:pieces20:%se", len(name), name, "01234567890123456789")
	}
	good, hash := testTorrent(t, "kept.mkv")
	bare := "magnet magnet:?xt=urn:btih:" + hash
	for _, c := range []struct {
		name string
		data string
		sent string
	}{
		{"canonical", string(good), "torrent " + string(good)},
		{"two info dictionaries, other content first", "d8:announce22:https://tracker.test/a4:info" + info("other.mkv") + "4:info" + info("kept.mkv") + "e", bare},
		{"trailing data", string(good) + "d4:info" + info("other.mkv") + "e", bare},
		{"keys out of order", "d4:info" + info("kept.mkv") + "8:announce22:https://tracker.test/ae", bare},
		{"an integer with a leading zero", "d8:announce22:https://tracker.test/a4:info" + info("kept.mkv") + "1:xi01ee", bare},
	} {
		for _, kind := range []string{"realdebrid", "torbox"} {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				f := newLifecycle(t, kind, "ready")
				f.hash.Store(hash)
				s := keepAll(f.service(nil, nil))
				rel := core.Release{ID: "kept", Name: "Movie.2024.1080p.WEB-DL", Protocol: core.ProtocolTorrent, InfoHash: hash}
				rel.SetTorrentSource("magnet:?xt=urn:btih:"+hash, []byte(c.data))
				req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: rel, Download: kind != "torbox"})
				req.Authorize = func(context.Context, KeepDispatch) error { return nil }
				_, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, req)
				if got, _ := f.sent.Load().(string); got != c.sent {
					t.Fatalf("sent %q, want %q (err %v)", got, c.sent, err)
				}
			})
		}
	}
}

func TestKeepCanonicalTorrent(t *testing.T) {
	for in, want := range map[string]bool{
		"de": true, "d1:ai0ee": true, "d1:ai-3ee": true, "d1:a0:e": true, "d1:ali1ei2eee": true, "d1:a1:x1:bdee": true,
		"": false, "le": false, "d1:ai0eex": false, "d1:b0:1:a0:e": false, "d1:a0:1:a0:e": false,
		"d1:ai-0ee": false, "d1:ai00ee": false, "d1:ai-01ee": false, "d1:aiee": false, "d01:a0:e": false,
		"d1:a5:xe": false, "di1e0:e": false, "d1:a": false, "d1:ali1e": false, "d1:ai1": false,
		"d1:a99999999999999999999:e":  false,
		"d1:a18446744073709551617:xe": false, // a length that wraps to 1
		"d5:ae":                       false, "d1:ai": false, "d1:ai-": false, "d1:a0:": false, "d1:al": false,
		"d1:ai1-2ee": false, "d1:ai1xe": false,
		"d1:a" + strings.Repeat("l", 100) + strings.Repeat("e", 100) + "e": false, // nesting past the limit
		"d1:a" + strings.Repeat("l", 60) + strings.Repeat("e", 60) + "e":   true,
	} {
		b := []byte(in)
		if got := keepCanonicalTorrent(b[:len(b):len(b)]); got != want { // no spare capacity to read past the end
			t.Errorf("%q: %v, want %v", in, got, want)
		}
	}
}
