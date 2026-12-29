package livetv

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// heldPicker counts who had a personal channel planned, and can hold a plan up.
type heldPicker struct {
	mu     sync.Mutex
	picks  map[int64]int
	hold   chan struct{}
	rating string
}

func (p *heldPicker) Picks(ctx context.Context, u *core.User, w map[string]float64, n int) ([]core.PersonalPick, error) {
	p.mu.Lock()
	p.picks[u.ID]++
	hold := p.hold
	p.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	picks, err := personalTestPicker{}.Picks(ctx, u, w, n)
	for _, pick := range picks {
		pick.Title.ContentRating = p.rating
	}
	return picks, err
}

func (p *heldPicker) counts() map[int64]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[int64]int{}
	for id, n := range p.picks {
		out[id] = n
	}
	return out
}

// A personal channel is planned for a viewer who opens the guide or the channel, and
// for nobody else: not for eighty accounts at every start and every ten minutes, and
// not because one of them looks.
func TestAPersonalChannelIsPlannedOnlyForWhoLooks(t *testing.T) {
	users := make(consoleUsers, 80)
	for i := range users {
		users[i] = core.User{ID: int64(i + 1), Title: fmt.Sprintf("Viewer %d", i+1)}
		if i == 1 {
			users[i].MaxContentRating = "PG"
		}
	}
	clock := &testClock{now: time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)}
	picker := &heldPicker{picks: map[int64]int{}, hold: make(chan struct{})}
	s := testService(t, Options{Picker: picker, Users: users, Now: clock.Now})
	ctx := t.Context()
	c := testChannel()
	c.Items = nil
	c.Personal = &PersonalRecipe{NameFormat: "{viewer} TV", Ingredients: []PersonalIngredient{{Kind: "picked", Share: 100, Enabled: true}}}
	if _, err := s.SaveChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	c, err := s.Channel(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	settle := func() {
		t.Helper()
		if err := s.refreshVirtualGuide(ctx); err != nil {
			t.Fatal(err)
		}
		s.waitVirtualGuideInflight()
	}
	// An hour in which everybody's Home shows what is on, and nobody opens Live TV.
	for range 6 {
		for i := range users[:5] {
			if _, err := s.AllowedChannels(ctx, &users[i]); err != nil {
				t.Fatal(err)
			}
			cs, ps, err := s.OnNowSample(ctx, &users[i], clock.Now(), 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(cs) != 1 || cs[0].Name != users[i].Title+" TV" || len(ps) != 0 {
				t.Fatalf("Home's card without a plan: %+v, %+v", cs, ps)
			}
		}
		s.wakePersonalLoop()
		settle()
		clock.Set(clock.Now().Add(10 * time.Minute))
	}
	if got := picker.counts(); len(got) != 0 {
		t.Fatalf("planned for %d viewers who never looked", len(got))
	}
	// One opens the guide. It answers while the plan is still being made.
	now, u := clock.Now(), &users[6]
	ps, err := s.Guide(ctx, u, now, now.Add(time.Hour))
	if err != nil || len(ps) != 1 || ps[0].Item.Title != "Viewer 7 TV" || ps[0].Item.Key != 0 {
		t.Fatalf("guide while the plan is made: %+v, %v", ps, err)
	}
	close(picker.hold)
	settle()
	ps, err = s.Guide(ctx, u, now, now.Add(time.Hour))
	if err != nil || len(ps) != 1 || ps[0].Item.Title != "Viewer 7 pick" {
		t.Fatalf("guide with the plan: %+v, %v", ps, err)
	}
	settle()
	if got := picker.counts(); len(got) != 1 || got[7] != 1 {
		t.Fatalf("plans made: %v, want one for viewer 7", got)
	}
	// Someone who tunes without a guide waits for the plan, and gets it.
	if _, err := s.AllowedChannel(ctx, &users[8], c.ID); err != nil {
		t.Fatal(err)
	}
	if p, ok, err := s.programmeAt(ctx, s.personalChannel(ctx, c, &users[8]), now); err != nil || !ok || p.Item.Title != "Viewer 9 pick" {
		t.Fatalf("tuned without a guide: %+v, %t, %v", p, ok, err)
	}
	// A day later nothing was done for either, and the plan still covers the evening.
	clock.Set(now.Add(20 * time.Hour))
	s.wakePersonalLoop()
	settle()
	if got := picker.counts(); len(got) != 2 || got[7] != 1 || got[9] != 1 {
		t.Fatalf("plans made after a day without a look: %v", got)
	}
	if p, ok, err := s.programmeAt(ctx, s.personalChannel(ctx, c, u), clock.Now()); err != nil || !ok || p.Item.Title != "Viewer 7 pick" {
		t.Fatalf("the next evening: %+v, %t, %v", p, ok, err)
	}
	// Whoever comes back days later has an old plan with nothing left in it. A tune waits
	// for the next one, and a guide says that it is being made.
	clock.Set(now.Add(100 * time.Hour))
	settle()
	if _, err := s.AllowedChannel(ctx, u, c.ID); err != nil {
		t.Fatal(err)
	}
	if p, ok, err := s.programmeAt(ctx, s.personalChannel(ctx, c, u), clock.Now()); err != nil || !ok || p.Item.Title != "Viewer 7 pick" {
		t.Fatalf("tuned days later: %+v, %t, %v", p, ok, err)
	}
	picker.mu.Lock()
	picker.hold = make(chan struct{})
	picker.mu.Unlock()
	now, u = clock.Now(), &users[8]
	ps, err = s.Guide(ctx, u, now, now.Add(time.Hour))
	if err != nil || len(ps) != 1 || ps[0].Item.Title != "Viewer 9 TV" || ps[0].Item.Key != 0 {
		t.Fatalf("guide days later while the plan is made: %+v, %v", ps, err)
	}
	close(picker.hold)
	settle()
	ps, err = s.Guide(ctx, u, now, now.Add(time.Hour))
	if err != nil || len(ps) == 0 || ps[len(ps)-1].Item.Title != "Viewer 9 pick" {
		t.Fatalf("guide days later with the plan: %+v, %v", ps, err)
	}
}

// After a start the server has no guide of its own channels yet. Whoever opens a guide
// or their personal channel then has a plan begun all the same, whichever way the app asks.
func TestAPersonalPlanBeginsWithEveryWayIn(t *testing.T) {
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	for name, open := range map[string]func(*Service, *core.User, Channel) ([]Programme, error){
		"a guide in time": func(s *Service, u *core.User, c Channel) ([]Programme, error) {
			return s.Guide(core.WithGuideInTime(t.Context()), u, now, now.Add(2*time.Hour))
		},
		"a guide by the page": func(s *Service, u *core.User, c Channel) (ps []Programme, err error) {
			permitted, err := s.AllowedChannels(t.Context(), u)
			if err != nil {
				return nil, err
			}
			s.OpenPersonalGuide(t.Context(), u, permitted, now, now.Add(2*time.Hour))
			return ps, s.ScanGuide(t.Context(), u, permitted, now, now.Add(2*time.Hour), time.Time{}, false, func(p Programme) error {
				ps = append(ps, p)
				return nil
			})
		},
		"a window": func(s *Service, u *core.User, c Channel) ([]Programme, error) {
			_, err := s.GuideWindowForChannels(t.Context(), u, now, now.Add(2*time.Hour), []string{c.ID})
			return nil, err
		},
		"the channel": func(s *Service, u *core.User, c Channel) ([]Programme, error) {
			return nil, s.AllowedChannelCached(t.Context(), u, c.ID, anyFilm)
		},
	} {
		for _, limit := range []string{"", "PG"} {
			t.Run(name+" "+limit, func(t *testing.T) {
				u := core.User{ID: 7, Title: "Viewer 7", MaxContentRating: limit}
				db := store.OpenTest(t)
				c := testChannel()
				c.Items, c.Personal = nil, &PersonalRecipe{NameFormat: "{viewer} TV", Ingredients: []PersonalIngredient{{Kind: "picked", Share: 100, Enabled: true}}}
				if _, err := testService(t, Options{DB: db}).SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				picker := &heldPicker{picks: map[int64]int{}, hold: make(chan struct{}), rating: limit}
				s, err := New(Options{DB: db, Picker: picker, Users: consoleUsers{u}, Now: func() time.Time { return now }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				if name == "the channel" {
					time.AfterFunc(50*time.Millisecond, func() { close(picker.hold) })
					if _, err := open(s, &u, c); err != nil {
						t.Fatalf("the channel can't be opened: %v", err)
					}
					return
				}
				ps, err := open(s, &u, c)
				if err != nil {
					t.Fatal(err)
				}
				if name != "a window" && (len(ps) != 1 || ps[0].Item.Title != "Viewer 7 TV") {
					t.Errorf("while the plan is made: %+v", ps)
				}
				close(picker.hold)
				if missing := s.awaitPersonal(t.Context(), &u, []Channel{c}, 0); len(missing) > 0 {
					t.Fatal("no plan was made")
				}
				if ps, err = open(s, &u, c); err != nil || name != "a window" && (len(ps) == 0 || ps[0].Item.Title != "Viewer 7 pick") {
					t.Errorf("with the plan: %+v, %v", ps, err)
				}
				if n := picker.counts()[7]; n != 1 {
					t.Errorf("%d plans were made", n)
				}
			})
		}
	}
}

// anyFilm is a catalogue that has every film.
func anyFilm(_ context.Context, key core.RatingKey) (*core.Title, error) {
	return &core.Title{Key: key, Type: core.TypeMovie, Title: "Film", ContentRating: "PG"}, nil
}

// slowPicker has two titles at once, and the viewer's recommendations only once it is let.
type slowPicker struct{ hold chan struct{} }

func (p slowPicker) Picks(ctx context.Context, u *core.User, _ map[string]float64, _ int) ([]core.PersonalPick, error) {
	films := func(from, n int) (out []core.PersonalPick) {
		for i := range n {
			out = append(out, core.PersonalPick{Title: &core.Title{Key: core.MovieKey(int64(from + i)), Type: core.TypeMovie, Title: fmt.Sprint("Film ", from+i), Runtime: 20 * time.Minute}, Kind: "picked", Score: 1})
		}
		return out
	}
	if first := core.FirstPicks(ctx); first != nil {
		first(films(1, 2))
	}
	select {
	case <-p.hold:
		return films(100, 50), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Whoever opens their personal channel for the first time doesn't wait for their
// recommendations. It plays what can be chosen at once, and when the whole plan is there
// it goes on after the first half hour.
func TestAPersonalChannelPlaysBeforeItsWholePlan(t *testing.T) {
	for _, pause := range []bool{false, true} {
		clock := &testClock{now: time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)}
		picker, u := slowPicker{make(chan struct{})}, &core.User{ID: 7, Title: "Viewer 7"}
		s := testService(t, Options{Picker: picker, Now: clock.Now})
		c := testChannel()
		c.Items, c.Personal = nil, &PersonalRecipe{PauseWhenAway: pause, Ingredients: []PersonalIngredient{{Kind: "picked", Share: 100, Enabled: true}}}
		if _, err := s.SaveChannel(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		if err := s.AllowedChannelCached(t.Context(), u, c.ID, anyFilm); err != nil {
			t.Fatalf("opened before the recommendations are there: %v", err)
		}
		mine := s.personalChannel(t.Context(), c, u)
		plan := func() []Programme {
			t.Helper()
			ps, err := s.programmes(t.Context(), mine, clock.Now(), clock.Now().Add(6*time.Hour))
			if err != nil || len(ps) < 10 {
				t.Fatalf("%d programmes, %v", len(ps), err)
			}
			return ps
		}
		before := plan()
		clock.Set(clock.Now().Add(3 * time.Second))
		close(picker.hold)
		s.personalMu.Lock()
		making := s.personalPlans[personalKey{u.ID, c.ID}]
		s.personalMu.Unlock()
		if making != nil {
			<-making.done
		}
		after := plan()
		for i, p := range before[:2] {
			if q := after[i]; q.Item.Key != p.Item.Key || q.ID != p.ID && !pause {
				t.Errorf("paused %t: number %d was %s at %v and is %s at %v", pause, i, p.Item.Title, p.Start, q.Item.Title, q.Start)
			}
		}
		if last := after[len(after)-1]; last.Item.Key.TMDB() < 100 {
			t.Errorf("paused %t: the whole plan is not there: %s", pause, last.Item.Title)
		}
	}
}

type unreadablePicker struct{ tries int }

func (p *unreadablePicker) Picks(ctx context.Context, u *core.User, w map[string]float64, n int) ([]core.PersonalPick, error) {
	if p.tries++; !core.PartialPicks(ctx) {
		return nil, core.ErrNotAvailable
	}
	return personalTestPicker{}.Picks(ctx, u, w, n)
}

// A plan fails while many series can't be read. When that never ends, the viewer gets
// what there is after ten tries.
func TestAPersonalPlanTakesWhatThereIsInTheEnd(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)}
	picker := &unreadablePicker{}
	s := testService(t, Options{Picker: picker, Now: clock.Now})
	c := testChannel()
	c.Items = nil
	c.Personal = &PersonalRecipe{Ingredients: []PersonalIngredient{{Kind: "picked", Share: 100, Enabled: true}}}
	c, err := s.SaveChannel(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	u := &core.User{ID: 7, Title: "Alice"}
	for try := 1; try <= personalTries+1; try++ {
		<-s.planPersonal(c, u, true).done
		<-s.planPersonal(c, u, true).done // rests a minute
		missing := s.personalMissing(t.Context(), u, []Channel{c})[c.ID]
		if picker.tries != try || missing != (try <= personalTries) {
			t.Fatalf("after %d looks: %d tries, no plan %t", try, picker.tries, missing)
		}
		clock.Set(clock.Now().Add(personalCheck))
	}
	if len(s.personalFailed) != 0 {
		t.Fatalf("still counted: %v", s.personalFailed)
	}
	// Whoever has a plan keeps it, however often the next one fails.
	clock.Set(clock.Now().Add(time.Hour))
	before, err := s.readPersonal(t.Context(), personalKey{u.ID, c.ID})
	if err != nil {
		t.Fatal(err)
	}
	for range personalTries + 2 {
		<-s.planPersonal(c, u, true).done
		clock.Set(clock.Now().Add(personalCheck))
	}
	after, err := s.readPersonal(t.Context(), personalKey{u.ID, c.ID})
	if err != nil || !after.built.Equal(before.built) || s.personalFailed[personalKey{u.ID, c.ID}] != personalTries+2 {
		t.Fatalf("a good plan was replaced: %v, %v, failed %v", after.built, err, s.personalFailed)
	}
}
