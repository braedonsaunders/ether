package sessions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// Whoever turns the subtitles off watches on without them at once, also while an index that is
// built holds the database's only writer. No automatic ones come in the meantime, and the
// choice is stored in the end.
func TestASubtitleChoiceDoesNotWaitForTheWriter(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir()) // others read beside the writer
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	b := &Broker{deps: BrokerDeps{DB: db}, deliveryWrites: store.NewOutbox(store.OutboxOptions[string, func(context.Context) error]{
		MinBackoff: 10 * time.Millisecond, MaxBackoff: 10 * time.Millisecond,
		Apply: func(ctx context.Context, _ string, write func(context.Context) error) error { return write(ctx) },
	})}
	defer b.deliveryWrites.Close(context.Background())
	film, intents := core.MovieKey(1), NewSubtitleIntents(db)
	before, err := intents.Snapshot(ctx, 1, film)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `CREATE TABLE built(x)`); err != nil {
		t.Fatal(err)
	}
	for _, manual := range []bool{false, true} {
		if err := b.RecordAuthorizedSubtitleIntent(ctx, 1, film, manual); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.WithSubtitlePublication(1, film, func() error { return nil }); !errors.Is(err, core.ErrSourceChanged) {
		t.Errorf("automatic subtitles go over the choice that waits: %v", err)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if idle := b.deliveryWrites.Idle(); idle != nil {
		<-idle
	}
	after, err := intents.Snapshot(ctx, 1, film)
	if err != nil || !after.Manual || after.Revision <= before.Revision {
		t.Errorf("stored %+v after %+v, %v", after, before, err)
	}
}

// With the writer free, whoever changes the subtitles is told that the database refuses the
// choice. The film keeps the ones it had, and the next report tries again.
func TestARefusedSubtitleChoiceIsTold(t *testing.T) {
	ctx := t.Context()
	b, fp, access, id := subtitleObservationBroker(t, nil)
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	b.deps.DB = db // only the choice is written: nothing else takes the writer
	b.deliveryWrites = store.NewOutbox(store.OutboxOptions[string, func(context.Context) error]{
		Apply: func(ctx context.Context, _ string, write func(context.Context) error) error { return write(ctx) },
	})
	session := func() *brokerSession {
		b.mu.Lock()
		defer b.mu.Unlock()
		s := *b.sessions[id]
		return &s
	}
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER refuse BEFORE INSERT ON sessions_subtitle_intent BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	chosen, before := 2, session().opts.SubtitleStream
	report := func() error {
		return b.observeSubtitleSelection(ctx, session(), frontend.Timeline{State: "playing", SubtitleStreamIndex: &chosen})
	}
	if err := report(); err == nil {
		t.Error("nobody is told that the choice was refused")
	}
	if s := session(); s.opts.SubtitleStream != before || s.manualSubtitle {
		t.Errorf("the refused choice counts: %d, %t", s.opts.SubtitleStream, s.manualSubtitle)
	}
	if _, err := db.ExecContext(ctx, `DROP TRIGGER refuse`); err != nil {
		t.Fatal(err)
	}
	if err := report(); err != nil {
		t.Fatal(err)
	}
	stored, err := NewSubtitleIntents(db).Snapshot(ctx, access.Viewer.ID, core.MovieKey(42))
	if s := session(); err != nil || !stored.Manual || s.opts.SubtitleStream != chosen || fp.fenceCalls != 2 {
		t.Errorf("stored %+v, %v; the film has %d after %d reports", stored, err, s.opts.SubtitleStream, fp.fenceCalls)
	}
}
