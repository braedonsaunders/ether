package livetv

import (
	"context"
	"database/sql"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A running channel plays on from the plan it read last while the database gives no
// answer. The waiting picture is for a channel that has no plan.
func TestAPersonalChannelKeepsItsTitleWithoutAnAnswer(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{Picker: personalTestPicker{}})
	c := testChannel()
	c.Items = nil
	c.Personal = &PersonalRecipe{NameFormat: "{viewer} TV", Ingredients: []PersonalIngredient{{Kind: "picked", Share: 100, Enabled: true}}}
	if _, err := s.SaveChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	u := core.User{ID: 1, Title: "Alice"}
	if err := s.buildPersonal(ctx, c, &u, func() {}); err != nil {
		t.Fatal(err)
	}
	p := &scheduleBroadcastPlanner{s: s, channel: c, user: u, format: transcode.RawFormat{Width: 320, Height: 180, FPSNum: 25, FPSDen: 1}}
	p.startPlanner(ctx)
	defer p.closePlanner()
	asked := func() {
		// The third is taken only when the worker is done with the first two.
		for range 3 {
			p.requests <- s.o.Now()
		}
	}
	playing := func() string { plan, _ := p.plans(s.o.Now()); return plan.id }
	asked()
	title := playing()
	if title == "screen-"+c.ID {
		t.Fatal("the channel has no title to begin with")
	}
	rename := func(from, to string) {
		t.Helper()
		if _, err := s.o.DB.ExecContext(ctx, "ALTER TABLE "+from+" RENAME TO "+to); err != nil {
			t.Fatal(err)
		}
	}
	rename("livetv_personal", "gone")
	asked()
	if got := playing(); got != title {
		t.Fatalf("without an answer %q is on instead of %q", got, title)
	}
	rename("gone", "livetv_personal")
	if _, err := s.o.DB.ExecContext(ctx, "DELETE FROM livetv_personal"); err != nil {
		t.Fatal(err)
	}
	asked()
	if got := playing(); got == title {
		t.Fatal("the title goes on although the answer is that there is no plan")
	}
}

func TestAProviderChannelGoesOnWithoutAnAnswer(t *testing.T) {
	now := time.Now()
	on := &broadcastPolicyTag{programme: Programme{Item: Item{Title: "The match"}}}
	p := &providerBroadcastPlanner{channel: Channel{ID: "c"}}
	if plan, _ := p.plans(now); plan.programme {
		t.Fatal("the picture is on before anybody knows what it is")
	}
	p.guideFrom, p.guide = now, []Programme{{Start: now.Add(-time.Hour), End: now.Add(time.Hour), policyTag: on}}
	for after, want := range map[time.Duration]*broadcastPolicyTag{time.Minute: on, 10 * time.Minute: on, 2 * time.Hour: nil} {
		plan, _ := p.plans(now.Add(after))
		if !plan.programme || plan.policy != want {
			t.Errorf("%v after the last answer: the picture %v, judged by %v, want %v", after, plan.programme, plan.policy, want)
		}
	}
}

type answeringCatalog struct {
	core.Catalog
	err error
}

func (c answeringCatalog) Get(context.Context, core.RatingKey) (*core.Title, error) {
	return nil, c.err
}

// busyDatabase is what SQLite says while another writer holds the file.
func busyDatabase(t *testing.T) error {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "busy.db")+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var writers [2]*sql.Conn
	for i := range writers {
		if writers[i], err = db.Conn(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer writers[i].Close()
	}
	if _, err := writers[0].ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	if _, err = writers[1].ExecContext(t.Context(), "BEGIN IMMEDIATE"); err == nil {
		t.Fatal("two writers at once")
	}
	return err
}

type countingPlanner struct {
	broadcastFakePlanner
	started *int
}

func (p countingPlanner) startPlanner(context.Context) { *p.started++ }
func (p countingPlanner) closePlanner()                {}

// What a channel asks while the database is away does not grow with its viewers: all of
// them share one output, and only its planner asks.
func TestOnePlannerAsksForAllViewers(t *testing.T) {
	registry := &broadcastRegistry{}
	defer registry.close()
	runner, started := &broadcastFakeRunner{}, 0
	for range 5 {
		viewer, err := registry.acquire(t.Context(), broadcastKey{channelID: "one"}, "main", core.Decision{MaxHeight: 720}, func() (*broadcast, error) {
			return newBroadcast(context.Background(), runner, countingPlanner{broadcastFakePlanner{plan: broadcastPlan{id: "screen"}}, &started}, smallBroadcastFormat())
		})
		if err != nil {
			t.Fatal(err)
		}
		defer viewer.close()
	}
	if started != 1 {
		t.Fatalf("%d planners ask for five viewers of one channel", started)
	}
}

// Nobody may see a title that is not there. One that could not be asked for is not that.
func TestATitleThatCouldNotBeAskedForIsNotMissing(t *testing.T) {
	for _, tc := range []struct {
		err  error
		says bool
	}{{core.ErrNotFound, true}, {syscall.ECONNREFUSED, false}, {busyDatabase(t), false}} {
		s := testService(t, Options{Catalog: answeringCatalog{err: tc.err}})
		ps := []Programme{{Item: Item{Key: core.MovieKey(1)}}}
		if err := s.tagProgrammes(t.Context(), ps); (err == nil) != tc.says || (ps[0].policyTag != nil) != tc.says {
			t.Errorf("%v: tagged %v, %v", tc.err, ps[0].policyTag != nil, err)
		}
	}
}

// The guide holds a mark for every title, too, and it is not asked for again when the
// title is on. A guide is not made from titles that could not be asked for.
func TestAGuideIsNotMadeWithoutAnAnswer(t *testing.T) {
	for _, tc := range []struct {
		err  error
		made bool
	}{{core.ErrNotFound, true}, {syscall.ECONNREFUSED, false}, {busyDatabase(t), false}} {
		s := testService(t, Options{Catalog: answeringCatalog{err: tc.err}})
		c := testChannel()
		entry, err := s.buildVirtualGuideSnapshot(t.Context(), c, time.Now(), 1, nil)
		if (err == nil) != tc.made || (entry != nil) != tc.made {
			t.Errorf("%v: a guide was made %v, %v", tc.err, entry != nil, err)
		}
	}
}

type storingCatalog struct {
	answeringCatalog
	stored    *core.Title
	storedErr error
}

func (c storingCatalog) CachedGet(context.Context, core.RatingKey) (*core.Title, error) {
	return c.stored, c.storedErr
}

// A metadata provider that is away concerns the title it was asked for, not the channel.
func TestAMetadataProviderThatIsAwayHoldsNoPlan(t *testing.T) {
	kept := &core.Title{Key: core.MovieKey(1)}
	for _, tc := range []struct {
		name   string
		stored *core.Title
		err    error
		says   bool
	}{
		{"a title that is not stored", nil, core.ErrNotFound, true},
		{"a stored title", kept, nil, true},
		{"a database that is away, too", nil, syscall.ECONNREFUSED, false},
	} {
		s := testService(t, Options{Catalog: storingCatalog{answeringCatalog{err: context.DeadlineExceeded}, tc.stored, tc.err}})
		ps := []Programme{{Item: Item{Key: core.MovieKey(1)}}}
		err := s.tagProgrammes(t.Context(), ps)
		if (err == nil) != tc.says || (ps[0].policyTag != nil) != tc.says {
			t.Fatalf("%s: tagged %v, %v", tc.name, ps[0].policyTag != nil, err)
		}
		if tc.says && (ps[0].policyTag.title != nil) != (tc.stored != nil) {
			t.Errorf("%s: judged by %v", tc.name, ps[0].policyTag.title)
		}
	}
}
