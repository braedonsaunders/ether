package debrid

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
)

// testTorrent is a one-file .torrent named name, and its info hash.
func testTorrent(t *testing.T, name string) ([]byte, string) {
	t.Helper()
	info := fmt.Sprintf("d6:lengthi1e4:name%d:%s12:piece lengthi16384e6:pieces20:%se", len(name), name, "01234567890123456789")
	data := []byte("d8:announce22:https://tracker.test/a4:info" + info + "e")
	meta, err := newznab.ParseTorrent(data)
	if err != nil {
		t.Fatal(err)
	}
	return data, meta.InfoHash
}

// A Keep add sends only the content it authorized: the release's magnet
// or torrent file must be the info hash the dispatch records. A release
// whose source is other content (an indexer giving one hash and another
// magnet) is refused for Keep before anything is reserved, authorized or
// sent, and the refusal is about the release.
func TestKeepSendsOnlyTheAuthorizedHash(t *testing.T) {
	data, dataHash := testTorrent(t, "kept.mkv")
	other, _ := testTorrent(t, "other.mkv")
	magnet := func(hash string) string { return "magnet:?xt=urn:btih:" + hash + "&dn=kept" }
	bare := "magnet magnet:?xt=urn:btih:" + testHash
	rebuilt := bare + "&dn=kept"
	tracked := rebuilt + "&tr=https%3A%2F%2Ftracker.test%2Fa&tr=udp%3A%2F%2Ft2.test%3A80"
	for _, kind := range []string{"realdebrid", "torbox"} {
		for _, c := range []struct {
			name   string
			hash   string
			magnet string
			data   []byte
			sent   string // what the provider receives; "" = refused, nothing sent
		}{
			{"matching magnet", testHash, magnet(testHash), nil, rebuilt},
			{"matching magnet, upper case", testHash, magnet("ABABABABABABABABABABABABABABABABABABABAB"), nil, rebuilt},
			{"matching magnet, trackers", testHash, magnet(testHash) + "&tr=https%3A%2F%2Ftracker.test%2Fa&tr=udp%3A%2F%2Ft2.test%3A80", nil, tracked},
			{"no magnet", testHash, "", nil, bare},
			{"mismatching magnet", testHash, magnet(otherHash), nil, ""},
			{"magnet naming both", testHash, magnet(testHash) + "&xt=urn:btih:" + otherHash, nil, ""},
			{"numbered topics, matching", testHash, "magnet:?xt.1=urn:btih:" + testHash + "&xt.2=urn:btih:" + testHash, nil, bare},
			{"numbered topic of other content", testHash, magnet(testHash) + "&xt.1=urn:btih:" + otherHash, nil, ""},
			{"magnet without hash", testHash, "magnet:?dn=kept&tr=https%3A%2F%2Ftracker.test%2Fa", nil, ""},
			{"encoded key naming other content", testHash, "magnet:?%78t=urn:btih:" + otherHash + "&xt=urn:btih:" + testHash + "&dn=kept", nil, ""},
			{"encoded key and a semicolon", testHash, "magnet:?%78t=urn:btih:" + otherHash + "&xt=urn:btih:" + testHash + "&dn=a;b", nil, bare},
			{"a semicolon only", testHash, magnet(testHash) + ";x", nil, bare},
			{"duplicate topic", testHash, magnet(testHash) + "&xt=urn:btih:" + testHash, nil, rebuilt},
			{"mixed-case key, matching", testHash, "magnet:?Xt=urn:btih:" + testHash + "&dn=kept", nil, rebuilt},
			{"mixed-case key naming other content", testHash, magnet(testHash) + "&XT=urn:btih:" + otherHash, nil, ""},
			{"empty topic beside the hash", testHash, "magnet:?xt=&xt=urn:btih:" + testHash + "&dn=kept", nil, rebuilt},
			{"empty topic only", testHash, "magnet:?xt=&dn=kept", nil, ""},
			{"other source fields dropped", testHash, magnet(testHash) + "&xs=https%3A%2F%2Fother.test%2Fb.torrent&as=https%3A%2F%2Fother.test%2Fc&xt=urn:btmh:1220" + strings.Repeat("ab", 32), nil, rebuilt},
			{"not a magnet", testHash, "https://indexer.test/get?xt=urn:btih:" + testHash, nil, ""},
			{"another scheme with a magnet's query", testHash, "urn:?xt=urn:btih:" + testHash, nil, ""},
			{"matching torrent file", dataHash, magnet(dataHash), data, "torrent " + string(data)},
			{"torrent file of other content", dataHash, magnet(dataHash), other, ""},
			{"not a torrent file", dataHash, magnet(dataHash), []byte("<html>"), "magnet magnet:?xt=urn:btih:" + dataHash},
		} {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				f := newLifecycle(t, kind, "ready")
				f.hash.Store(c.hash)
				s := keepAll(f.service(nil, nil))
				rel := core.Release{ID: "kept", Name: "Movie.2024.1080p.WEB-DL", Protocol: core.ProtocolTorrent, InfoHash: c.hash}
				rel.SetTorrentSource(c.magnet, c.data)
				authorized := 0
				req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: rel, Download: kind != "torbox"})
				req.Authorize = func(context.Context, KeepDispatch) error { authorized++; return nil }
				rcpt, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, req)
				if c.sent != "" {
					if errors.Is(err, core.ErrReleaseRejected) || authorized != 1 || f.adds.Load() == 0 {
						t.Fatalf("not sent: %v, authorized %d, adds %d", err, authorized, f.adds.Load())
					}
					if got, _ := f.sent.Load().(string); got != c.sent {
						t.Fatalf("sent %q, want %q", got, c.sent)
					}
					return
				}
				if !errors.Is(err, core.ErrReleaseRejected) || !errors.Is(err, ErrKeepInvalid) || rcpt.Outcome != KeepUnsent || authorized != 0 || f.requests.Load() != 0 {
					t.Fatalf("sent other content: %v, receipt %+v, authorized %d, requests %d", err, rcpt, authorized, f.requests.Load())
				}
			})
		}
	}
}
