package playstate_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"testing"
	"time"

	_ "github.com/braedonsaunders/ether/internal/cluster"
	_ "github.com/braedonsaunders/ether/internal/clusterplayback"
	"github.com/braedonsaunders/ether/internal/clusterplayback/playstate"
	_ "github.com/braedonsaunders/ether/internal/sessions" // Stop closes the Plex session too
	"github.com/braedonsaunders/ether/internal/store"
)

type plain struct{}

func (plain) Seal(_ string, raw []byte) (string, error)      { return string(raw), nil }
func (plain) Unseal(_ string, sealed string) ([]byte, error) { return []byte(sealed), nil }

// held is a store that owns one row of each kind, on a fresh schema.
func held(t *testing.T, kinds ...string) (*playstate.PlayStore, *sql.DB, []playstate.PlayRecord) {
	t.Helper()
	url := os.Getenv(store.TestPostgresEnv)
	if url == "" {
		t.Skip("set " + store.TestPostgresEnv + " to run PostgreSQL tests")
	}
	db, err := store.OpenTestPostgres(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	plays := playstate.New(db, plain{}, "node", "boot")
	t.Cleanup(plays.Close)
	var records []playstate.PlayRecord
	for _, kind := range kinds {
		p := playstate.PlayRecord{ID: "play-" + kind, Kind: kind, Alias: "1.first", Viewer: 1, Device: "tv", Node: "node", Boot: "boot", Epoch: 1, Version: 1, Payload: json.RawMessage(`{}`)}
		later := time.Now().Add(time.Hour).UnixMilli()
		if _, err := db.ExecContext(t.Context(), "INSERT INTO clusterplayback_plays (kind,session,alias,viewer,device,node,boot,epoch,version,expires,binding,deadline) VALUES (?,?,?,1,'tv','node','boot',1,1,?,'{}',?)", p.Kind, p.ID, p.Alias, later, later); err != nil {
			t.Fatal(err)
		}
		plays.Hold(p)
		records = append(records, p)
	}
	return plays, db, records
}

// A renewal that writes a save before its own write is not a denial, then or later.
func TestSaveOvertakenByRenewal(t *testing.T) {
	plays, db, records := held(t, "vela")
	plays.RenewalBeforeEveryWrite()
	// The caller keeps its old copy, so its version is behind from the second save.
	p := records[0]
	for i := range 3 {
		saved, err := plays.Save(t.Context(), p)
		if err != nil || saved.Version != int64(i+2) {
			t.Fatalf("save %d: version %d, %v", i, saved.Version, err)
		}
	}
	var version int64
	if err := db.QueryRowContext(t.Context(), "SELECT version FROM clusterplayback_plays WHERE session=?", p.ID).Scan(&version); err != nil || version != 4 {
		t.Fatalf("row version %d, %v", version, err)
	}
}

// The viewer's Stop on the owner holds while the row's Plex alias is behind.
func TestPlexStopAheadOfTheRow(t *testing.T) {
	plays, db, records := held(t, "plex")
	plays.Behind()
	p := records[0]
	p.Alias = "2.second"
	p, err := plays.Save(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	if err := plays.Stop(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	var stopped int
	if err := db.QueryRowContext(t.Context(), "SELECT stopped FROM clusterplayback_plays WHERE session=?", p.ID).Scan(&stopped); err != nil || stopped != 1 {
		t.Fatalf("stopped %d, %v", stopped, err)
	}
}

// Without an answer a film's owner goes on. A channel's door does so only for a
// while, unless no other server could take the channel.
func TestReadableWithoutAnAnswer(t *testing.T) {
	plays, db, records := held(t, "vela", "live")
	film, live := records[0], records[1]
	plays.SetEnabled(true)
	db.Close()
	for !plays.Slow() {
		time.Sleep(20 * time.Millisecond)
	}
	for _, p := range records {
		plays.Unanswered(p.Kind, p.ID, 3*time.Second)
		if !plays.Readable(t.Context(), p) {
			t.Fatalf("%s: cut after 3 s", p.Kind)
		}
		plays.Unanswered(p.Kind, p.ID, 7*time.Second)
	}
	if !plays.Readable(t.Context(), film) || plays.Readable(t.Context(), live) {
		t.Fatal("after 7 s: the film must go on and the channel stop")
	}
	plays.SetEnabled(false)
	if !plays.Readable(t.Context(), live) {
		t.Fatal("cut a channel nobody can take")
	}
}
