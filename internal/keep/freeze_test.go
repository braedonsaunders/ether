package keep

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// ConfirmAccountLoss confirms by the account and the time of its freeze, for
// tests without a configured provider.
func (s Service) ConfirmAccountLoss(ctx context.Context, p Principal, account string, at time.Time) error {
	f := freeze{account: account, at: ms(at)}
	set, err := s.Store.frozenSet(ctx, f)
	if err != nil {
		return err
	}
	return s.confirmLoss(ctx, p, set, func(*Store) (freeze, error) { return f, nil })
}

// The owner confirms what was shown and nothing else: when a copy came back,
// another is missing, the freeze is another one or the provider is not on a
// frozen account any more, nothing changes.
func TestConfirmLoss(t *testing.T) {
	const total = 6
	for _, tc := range []struct {
		name     string
		change   func(w *lossWorld)
		provider string
		by       Principal
		want     error
	}{
		{"as shown", func(*lossWorld) {}, "p", Principal{Owner: true}, nil},
		{"read again, the same missing", func(w *lossWorld) { w.read(3) }, "p", Principal{Owner: true}, nil},
		{"the same account under another entry", func(w *lossWorld) { w.use("q", "other", "a") }, "q", Principal{Owner: true}, nil},
		{"not the owner", func(*lossWorld) {}, "p", Principal{ID: 2}, ErrForbidden},
		{"a copy is back", func(w *lossWorld) {
			r := must(w.s.AllRoutes(w.t.Context(), w.holds[0].ID))[0]
			r.SeenAt = w.clock.db
			check(w.t, w.s.PutRoute(w.t.Context(), r))
		}, "p", Principal{Owner: true}, ErrStale},
		{"one more is missing", func(w *lossWorld) { w.read(4) }, "p", Principal{Owner: true}, ErrStale},
		{"frozen again since", func(w *lossWorld) { w.read(0); w.read(3) }, "p", Principal{Owner: true}, ErrStale},
		{"over", func(w *lossWorld) { w.read(0) }, "p", Principal{Owner: true}, ErrStale},
		{"an unknown provider", func(*lossWorld) {}, "q", Principal{Owner: true}, ErrStale},
		{"provider switched off", func(w *lossWorld) { delete(w.configured, "p") }, "p", Principal{Owner: true}, ErrStale},
		{"another key", func(w *lossWorld) { w.configured["p"] = "new" }, "p", Principal{Owner: true}, ErrStale},
		{"another account", func(w *lossWorld) { w.use("p", "new", "b") }, "p", Principal{Owner: true}, ErrStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLossWorld(t, total)
			w.read(3)
			set := w.shown()
			tc.change(w)
			gone, frozen := w.stored()
			svc := Service{Store: w.s, Configured: func() map[string]string { return w.configured }}
			err := svc.ConfirmLoss(t.Context(), tc.by, tc.provider, set)
			if !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
			if tc.want == nil {
				gone, frozen = 3, 0
			}
			if g, f := w.stored(); g != gone || f != frozen {
				t.Errorf("%d gone and %d frozen, want %d and %d", g, f, gone, frozen)
			}
			if tc.want == nil && !errors.Is(svc.ConfirmLoss(t.Context(), tc.by, tc.provider, set), ErrStale) {
				t.Error("confirmed twice")
			}
		})
	}
}

// lossWorld is one account with kept copies.
type lossWorld struct {
	t          *testing.T
	s          *Store
	clock      *testClock
	configured map[string]string
	holds      []Hold
}

func newLossWorld(t *testing.T, total int) *lossWorld {
	s, _, clock := newTestStore(t)
	w := &lossWorld{t: t, s: s, clock: clock, configured: map[string]string{}}
	w.use("p", "first", "a")
	for i := 1; i <= total; i++ {
		_, h := trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
		w.holds = append(w.holds, h)
	}
	return w
}

func (w *lossWorld) use(provider, credential, account string) {
	w.t.Helper()
	w.configured[provider] = credential
	check(w.t, w.s.RememberAccount(w.t.Context(), provider, credential, account, func() bool { return true }))
}

// read reads the account without its first missing copies.
func (w *lossWorld) read(missing int) {
	w.t.Helper()
	w.clock.db = w.clock.db.Add(accountInterval)
	l := observed(nil)
	for i, h := range w.holds {
		if i >= missing {
			l.Items[fmt.Sprint(i+1)] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
		}
	}
	check(w.t, w.s.CompleteRead(w.t.Context(), must(w.s.StartRead(w.t.Context(), "p", "a")), l))
}

func (w *lossWorld) shown() string {
	w.t.Helper()
	frozen := must(w.s.freezes(w.t.Context(), w.configured))
	if len(frozen) != 1 {
		w.t.Fatalf("%d frozen accounts", len(frozen))
	}
	return must(w.s.frozenSet(w.t.Context(), frozen[0]))
}

func (w *lossWorld) stored() (gone, frozen int) {
	w.t.Helper()
	check(w.t, w.s.db.QueryRowContext(w.t.Context(), `SELECT (SELECT COUNT(*) FROM keep_routes WHERE status='gone'),(SELECT COUNT(*) FROM keep_account_freezes)`).Scan(&gone, &frozen))
	return gone, frozen
}

// A freeze warns while a configured provider uses the account, by the key it
// has now. It outlives the provider's removal, and warns again when the
// account comes back.
func TestAttentionForAccountsInUse(t *testing.T) {
	ctx := t.Context()
	s, db, clock := newTestStore(t)
	use := func(provider, credential, account string) {
		t.Helper()
		check(t, s.RememberAccount(ctx, provider, credential, account, func() bool { return true }))
	}
	use("p", "first", "a")
	for i := 1; i <= 3; i++ {
		trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
	}
	clock.db = clock.db.Add(accountInterval)
	check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), observed(nil)))
	for _, step := range []struct {
		name       string
		change     func()
		configured map[string]string
		frozen     bool
	}{
		{"in use", func() {}, map[string]string{"p": "first"}, true},
		{"provider removed", func() {}, map[string]string{"q": "other"}, false},
		{"no provider left", func() {}, map[string]string{}, false},
		{"credentials not known", func() {}, nil, true},
		{"new key, account not read yet", func() {}, map[string]string{"p": "second"}, false},
		{"new key of the same account", func() { use("p", "second", "a") }, map[string]string{"p": "second"}, true},
		{"another account", func() { use("p", "third", "b") }, map[string]string{"p": "third"}, false},
		{"another account, credentials not known", func() {}, nil, false},
		{"a second provider on the account", func() { use("q", "fourth", "a") }, map[string]string{"p": "third", "q": "fourth"}, true},
		{"back on the account", func() { use("p", "first", "a") }, map[string]string{"p": "first"}, true},
	} {
		step.change()
		if _, frozen, err := s.AttentionFor(ctx, step.configured); err != nil || frozen != step.frozen {
			t.Errorf("%s: frozen %t, want %t, %v", step.name, frozen, step.frozen, err)
		}
	}
	var stored int
	check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_account_freezes`).Scan(&stored))
	if stored != 1 {
		t.Errorf("%d freezes stored, want 1", stored)
	}
}
