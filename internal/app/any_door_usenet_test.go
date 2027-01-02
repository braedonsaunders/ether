package app

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

const (
	doorUsenetEnv  = "ETHER_TEST_DOOR_USENET"
	doorIndexerEnv = "ETHER_TEST_DOOR_INDEXER"
	doorNNTPEnv    = "ETHER_TEST_DOOR_NNTP"
)

// The door-loss film on real sources, on servers that joined with a token. The
// server that takes it over has the film's record from the database and no NZB
// file of its own: the vault's copy is what it opens, so an indexer that no
// longer answers doesn't end the film.
func TestATakenOverFilmNeedsNoIndexer(t *testing.T) {
	t.Setenv(doorUsenetEnv, "silent indexer")
	TestJellyfinDoorLoss(t)
}

// The only server with a copy of the NZB is the one that died: the indexer is
// asked again, as before.
func TestATakenOverFilmWithItsNZBGoneAsksTheIndexer(t *testing.T) {
	t.Setenv(doorUsenetEnv, "lost copy")
	TestJellyfinDoorLoss(t)
}

// The servers have joined with a token. A play on one of them gives the other a
// copy of the NZB, and so does a later play when that copy was missed: the film was
// kept before the other server joined, or the copy failed.
func TestAPlayGivesItsNZBASecondServer(t *testing.T) {
	pair := newServerPairWith(t, pairOptions{usenet: true, film: "testsrc2=size=640x360:rate=24"}) // a smaller file is refused as implausible
	a, b := pair.apps[0], pair.apps[1]
	until(t, "the servers reach each other", func() bool {
		return a.deployment.getPlayback() != nil && b.deployment.getPlayback() != nil
	})
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	play := func(device string) {
		t.Helper()
		token, err := grants.Issue(t.Context(), pair.owner, nil, "vela", core.Device{ID: device})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := grants.IssueRefresh(t.Context(), "vela", token, core.Device{ID: device}); err != nil {
			t.Fatal(err)
		}
		app := &balancedApp{t: t, pair: pair, header: http.Header{"Authorization": {"Bearer " + token}, "X-Vela-Device-Id": {device}}}
		raw := app.call(http.MethodPost, "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":"start-%s","titleId":%q,"client":{"device":{"id":%q},"maxWidth":1920,"maxHeight":1080,"containers":["mp4"],"videoCodecs":["h264"],"audioCodecs":["aac"],"hls":true}}`, device, ids.RatingKeyGUID(pair.title.Key), device))
		var plan struct{ SessionID string }
		if err := json.Unmarshal(raw, &plan); err != nil || plan.SessionID == "" {
			t.Fatalf("no plan: %s", raw)
		}
		app.next = 0
		app.call(http.MethodPost, "/vela/v0/sessions/"+plan.SessionID+"/commands", fmt.Sprintf(`{"idempotencyKey":"stop-%s","kind":"stop","sourceGeneration":1,"seekGeneration":1}`, device))
	}
	second := b.cluster.Self().ID
	copied := func() bool {
		var copies int
		return b.db.QueryRowContext(t.Context(), `SELECT count(*) FROM vault_copies WHERE node=?`, second).Scan(&copies) == nil && copies > 0
	}
	play("living-room")
	until(t, "the fetched NZB is copied to the other server", copied)
	if _, err := b.db.ExecContext(t.Context(), `DELETE FROM vault_copies WHERE node=?`, second); err != nil {
		t.Fatal(err)
	}
	play("bedroom")
	until(t, "a play copies the NZB the other server is missing", copied)
}

// doorUsenet is a newznab indexer and a Usenet server in the test's process,
// which both servers reach with their own client and vault.
type doorUsenet struct {
	silent          atomic.Bool
	downloads, late atomic.Int32
	db              *sql.DB
	chosen          int
}

func startDoorUsenet(t *testing.T, film []byte) *doorUsenet {
	t.Helper()
	const name = "Pair.Fixture.2000.720p.WEB-DL.H264.AAC-GRP"
	server := nntptest.Start(t, nntptest.Options{})
	posting, err := server.Post(map[string][]byte{name + ".mp4": film}, 200_000, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d := &doorUsenet{}
	var indexer *httptest.Server
	indexer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d.silent.Load() {
			d.late.Add(1)
			panic(http.ErrAbortHandler) // the connection closes without an answer
		}
		switch q := r.URL.Query(); {
		case q.Get("t") == "caps":
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><movie-search available="yes" supportedParams="q"/></searching></caps>`)
		case r.URL.Path == "/nzb" || q.Get("t") == "get":
			d.downloads.Add(1)
			_, _ = w.Write(posting.NZB)
		default:
			link := indexer.URL + "/nzb?id=g1"
			fmt.Fprintf(w, `<rss xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel><item><title>%s</title><guid>g1</guid><link>%s</link>
<pubDate>Mon, 01 Jan 2024 00:00:00 +0000</pubDate><enclosure url="%s" length="%d" type="application/x-nzb"/><newznab:attr name="category" value="2040"/></item></channel></rss>`, name, link, link, len(film))
		}
	}))
	t.Cleanup(indexer.Close)
	t.Setenv(doorIndexerEnv, indexer.URL)
	t.Setenv(doorNNTPEnv, strconv.Itoa(server.Port()))
	return d
}

// doorSources is read by both processes.
func doorSources(t *testing.T) func(*config.Config) {
	t.Helper()
	port, err := strconv.Atoi(os.Getenv(doorNNTPEnv))
	if err != nil {
		t.Fatal(err)
	}
	indexer := os.Getenv(doorIndexerEnv)
	return func(c *config.Config) {
		c.Usenet.Providers = []config.UsenetProvider{{ID: "p", Name: "p", Host: "127.0.0.1", Port: port, Connections: 8, Enabled: true}}
		c.Indexers = []config.Indexer{{ID: "news", Name: "News", URL: indexer, APIKey: "test-key", Enabled: true}}
	}
}

// beforeLoss waits until the surviving server holds a copy of the film's NZB,
// then silences the indexer or takes that copy away.
func (d *doorUsenet) beforeLoss(t *testing.T, survivor *App) {
	t.Helper()
	self := survivor.cluster.Self().ID
	until(t, "the NZB is copied to the other server", func() bool {
		var copies int
		return survivor.db.QueryRowContext(t.Context(), `SELECT count(*) FROM vault_copies WHERE node=?`, self).Scan(&copies) == nil && copies > 0
	})
	if d.downloads.Load() == 0 {
		t.Fatal("the film did not come from the indexer")
	}
	d.downloads.Store(0)
	d.db = survivor.db
	d.chosen = d.sourceChoices(t)
	if os.Getenv(doorUsenetEnv) == "silent indexer" {
		d.silent.Store(true)
		return
	}
	if _, err := survivor.db.ExecContext(t.Context(), `DELETE FROM vault_copies WHERE node=?`, self); err != nil {
		t.Fatal(err)
	}
}

// sourceChoices counts the times a server has chosen a source for the film.
func (d *doorUsenet) sourceChoices(t *testing.T) (n int) {
	t.Helper()
	if err := d.db.QueryRowContext(t.Context(), `SELECT count(*) FROM resolver_history WHERE trace LIKE '%"stage":"resolve"%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (d *doorUsenet) afterLoss(t *testing.T) {
	t.Helper()
	if os.Getenv(doorUsenetEnv) == "silent indexer" {
		if late := d.late.Load(); late != 0 {
			t.Errorf("the surviving server asked the indexer %d times", late)
		}
		if n := d.sourceChoices(t); n != d.chosen {
			t.Errorf("the surviving server chose a source again (%d choices, %d before the loss)", n, d.chosen)
		}
		return
	}
	if d.downloads.Load() == 0 {
		t.Error("the film went on without the indexer although no living server had the NZB")
	}
}
