package keep

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Whoever asked hears once that a film is there, that something of a show is, or that the
// answer was no; not that somebody said yes, and nothing twice, also when it failed.
func TestAskersAreToldOnce(t *testing.T) {
	w := newAsksWorld(t)
	ctx := t.Context()
	var fails error
	var told []string
	hears := func(what string, want ...string) {
		t.Helper()
		told = nil
		if err := w.s.TellAskers(ctx, func(_ context.Context, viewer int64, q OwnRequest) error {
			told = append(told, fmt.Sprintf("%d: %d %s %v %s", viewer, q.Title.TMDB(), q.State, q.Here, q.Word))
			return fails
		}); !errors.Is(err, fails) {
			t.Errorf("%s: %v", what, err)
		}
		if !slices.Equal(told, want) {
			t.Errorf("%s: told %q, want %q", what, told, want)
		}
	}
	ready := func(key core.RatingKey) {
		t.Helper()
		k := must(w.s.Find(ctx, key, ScopeTitle, AutoSlot))
		must(w.db.ExecContext(ctx, `INSERT INTO keep_list(keep_id,status) VALUES(?,?) ON CONFLICT(keep_id) DO UPDATE SET status=excluded.status`, k.ID, int(StatusReady)))
	}
	no := core.MovieKey(502)
	w.ask(film, child, parent)
	w.ask(series, child)
	w.ask(no, parent)
	hears("nobody answered")
	check(t, w.answer(film, RequestAnswer{Yes: true}))
	check(t, w.answer(series, RequestAnswer{Yes: true}))
	hears("approved, and not there yet")
	check(t, w.answer(no, RequestAnswer{Word: "too long"}))
	fails = errors.New("no way there")
	hears("a no that does not get there", "12: 502 declined false too long")
	fails = nil
	hears("and is over")
	ready(film)
	hears("the film", "11: 501 approved true ", "12: 501 approved true ")
	show := must(w.s.Find(ctx, series, ScopeShow, AutoSlot))
	must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 1), Profile: "HD"}, showReason(show.ID)))
	hears("an episode that is looked for")
	ready(sxe(1, 1))
	hears("the first episode", "11: 9 approved true ")
	hears("all told")

	var own []string
	for _, q := range must(w.s.OwnRequests(ctx, child, 10)) {
		own = append(own, fmt.Sprint(q.Title.TMDB(), " ", q.State, " ", q.Here))
	}
	if want := []string{"9 approved true", "501 approved true"}; !slices.Equal(own, want) {
		t.Errorf("their own %q, want %q", own, want)
	}
	if got := must(w.s.OwnRequests(ctx, parent, 1)); len(got) != 1 || got[0].Title != no || got[0].Word != "too long" {
		t.Errorf("another's %+v", got)
	}
	// Asked again after a no that was taken back, the next answer is told too.
	for _, q := range w.answered() {
		if q.Title == no {
			check(t, w.svc.AllowRequest(ctx, keeper, q.ID))
		}
	}
	w.ask(no, parent)
	check(t, w.answer(no, RequestAnswer{}))
	hears("another no", "12: 502 declined false ")
}
