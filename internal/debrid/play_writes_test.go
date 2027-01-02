package debrid

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// While an index that is built holds the database's only writer, a Play goes on with what it
// has learned about a copy: that it is sound, what the account answered, and that an item is
// gone. All of it counts at once and is stored in the end, and what was learned last wins.
func TestPlayDoesNotWaitToStoreWhatItLearned(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir()) // others read beside the writer
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(config.Debrid{}, Options{DB: db})
	defer s.Close()
	s.SetVault(v)
	const sound, broken = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	for _, hash := range []string{sound, broken} {
		if _, err := v.Put(ctx, vault.TorrentRecord(core.Release{Name: "Film 2020 1080p", InfoHash: hash, IndexerID: "indexer"}, []vault.TorrentFile{{Path: "film.mkv", Size: 1 << 30}}, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, torrentVerdictInsert+`('rd',?,'item',1,1)`, sound); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	pace := &accountPacer{identity: "account", now: time.Now, answers: s.opts.ProviderOptions.paces.answers}
	pace.writeAnswer(ctx, answerKey{hash: sound}, learnedAnswer{verdict: answerCold}, now)

	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `CREATE TABLE built(x)`); err != nil {
		t.Fatal(err)
	}
	s.recordVaultCheck(ctx, Payload{InfoHash: sound}, true, nil)
	s.recordVaultCheck(ctx, Payload{InfoHash: broken}, true, nil)
	s.recordVaultCheck(ctx, Payload{InfoHash: broken}, false, io.ErrUnexpectedEOF)
	pace.writeAnswer(ctx, answerKey{hash: sound}, learnedAnswer{verdict: answerCached, torrentID: "item"}, now)
	s.forgetTorrentID(ctx, "rd", sound, "item")
	if a := pace.answer(ctx, answerKey{hash: sound}, now); a.verdict != answerCached {
		t.Errorf("the account's answer is %q for the next Play", a.verdict)
	}
	if a := pace.hashAnswers(ctx, []string{sound}, now)[sound]; a.verdict != answerCached {
		t.Errorf("the account's answer is %q for a list", a.verdict)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	s.verdictWriter.wait(ctx)

	for hash, want := range map[string]vault.Health{sound: vault.HealthOK, broken: vault.HealthIncomplete} {
		if entry, err := v.Entry(ctx, vault.TorrentKey(hash)); err != nil || entry.Health != want {
			t.Errorf("health of %s stored as %d, %v, want %d", hash[:1], entry.Health, err, want)
		}
	}
	var verdict, item string
	if err := db.QueryRowContext(ctx, `SELECT (SELECT verdict FROM debrid_answers),(SELECT torrent_id FROM debrid_torrents)`).Scan(&verdict, &item); err != nil || verdict != string(answerCached) || item != "" {
		t.Errorf("stored answer %q and item %q, %v", verdict, item, err)
	}
}

// slowVault stores a verdict only when the test lets it, and finds the writer busy before.
type slowVault struct {
	vault.Store
	busy           atomic.Bool
	hold           sync.Once
	storing, going chan struct{}
}

func (v *slowVault) MarkHealth(ctx context.Context, key vault.Key, health vault.Health) error {
	if v.busy.Load() {
		return store.ErrWriteGateBusy
	}
	v.hold.Do(func() {
		close(v.storing)
		<-v.going
	})
	return v.Store.MarkHealth(ctx, key, health)
}

// A copy that turns out to be broken while "sound" is being stored about it stays broken: the
// older check of ours is no play that came in between. What somebody else has stored since the
// check stays as well.
func TestTheLastWordAboutACopyCounts(t *testing.T) {
	const hash = "1111111111111111111111111111111111111111"
	for name, tc := range map[string]struct {
		meanwhile func(*Service, *slowVault)
		want      vault.Health
	}{
		"a newer check": {func(s *Service, v *slowVault) {
			v.busy.Store(false)
			<-v.storing
			s.recordVaultCheck(context.Background(), Payload{InfoHash: hash}, false, io.ErrUnexpectedEOF)
			close(v.going)
		}, vault.HealthIncomplete},
		"a play": {func(_ *Service, v *slowVault) {
			if err := v.Store.MarkHealth(context.Background(), vault.TorrentKey(hash), vault.HealthFailed); err != nil {
				t.Error(err)
			}
			close(v.going)
			v.busy.Store(false)
		}, vault.HealthFailed},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, err := store.Open(ctx, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := v.Put(ctx, vault.TorrentRecord(core.Release{Name: "Film 2020 1080p", InfoHash: hash, IndexerID: "indexer"}, []vault.TorrentFile{{Path: "film.mkv", Size: 1 << 30}}, nil)); err != nil {
				t.Fatal(err)
			}
			slow := &slowVault{Store: v, storing: make(chan struct{}), going: make(chan struct{})}
			slow.busy.Store(true)
			s := NewService(config.Debrid{}, Options{DB: db})
			defer s.Close()
			s.SetVault(slow)
			s.recordVaultCheck(ctx, Payload{InfoHash: hash}, true, nil)
			tc.meanwhile(s, slow)
			s.verdictWriter.wait(ctx)
			if entry, err := v.Entry(ctx, vault.TorrentKey(hash)); err != nil || entry.Health != tc.want {
				t.Errorf("health stored as %d, %v, want %d", entry.Health, err, tc.want)
			}
		})
	}
}

func (w *verdictWriter) wait(ctx context.Context) {
	w.mu.Lock()
	done, running := w.done, w.running
	w.mu.Unlock()
	if running {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
}
