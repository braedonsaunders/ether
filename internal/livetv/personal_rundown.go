package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("livetv", 7, `CREATE TABLE livetv_personal(viewer_id INTEGER NOT NULL,channel_id TEXT NOT NULL,day TEXT NOT NULL,rundown TEXT NOT NULL,cursor_ms BIGINT NOT NULL,built_at BIGINT NOT NULL,away_ms BIGINT NOT NULL DEFAULT 0,PRIMARY KEY(viewer_id,channel_id,day));`)
	store.RegisterViewerTable("livetv", "livetv_personal", "viewer_id", store.ViewerMergeMove, "channel_id", "day")
	store.RegisterViewerTable("livetv", "livetv_search_virtual", "viewer_id", store.ViewerMergeDrop)
}

type personalKey struct {
	viewer  int64
	channel string
}
type personalClock struct {
	cursor                     int64
	at, timeAway, welcomeUntil time.Time
	active                     bool
	// saved is when advancePersonal last stored cursor_ms.
	saved time.Time
}

// personalClockSave spaces advancePersonal's writes of a running clock. A
// crash loses at most this much channel time; endPersonal saves the exact
// cursor when the viewer leaves.
const personalClockSave = 15 * time.Second

type personalRow struct {
	programmes []Programme
	cursor     int64
	built      time.Time
}

func (s *Service) wakePersonalLoop() {
	if s.personalWake != nil {
		select {
		case s.personalWake <- struct{}{}:
		default:
		}
	}
}

func (s *Service) readPersonal(ctx context.Context, k personalKey) (personalRow, error) {
	var r personalRow
	var b []byte
	var built int64
	err := s.o.DB.QueryRowContext(ctx, `SELECT rundown,cursor_ms,built_at FROM livetv_personal WHERE viewer_id=? AND channel_id=? ORDER BY built_at DESC LIMIT 1`, k.viewer, k.channel).Scan(&b, &r.cursor, &built)
	if err == nil {
		err = json.Unmarshal(b, &r.programmes)
		r.built = time.UnixMilli(built)
	}
	return r, err
}

// immutablePersonal keeps the frozen part of a rundown: programmes starting
// by now+30 min, back to since. Before since a programme is history no guide
// shows and no repeat rule reads; keeping it made every rebuild carry the
// channel's whole past.
func immutablePersonal(old []Programme, now, since time.Time) ([]Programme, time.Time) {
	var keep []Programme
	end := now
	for _, p := range old {
		if !p.Start.After(now.Add(30*time.Minute)) && p.End.After(since) {
			keep = append(keep, p)
			if p.End.After(end) {
				end = p.End
			}
		}
	}
	return keep, end
}

// composePersonal preserves all programmes whose start falls in the frozen
// window, including a programme that straddles its boundary.
func composePersonal(c Channel, old []Programme, picks []core.PersonalPick, now time.Time) []Programme {
	out, at := immutablePersonal(old, now, now.Add(-personalHistory(c)))
	until := now.Add(48 * time.Hour)
	last := map[core.RatingKey]time.Time{}
	showTime := map[string]int64{}
	kindTime := map[string]float64{}
	pickTime := map[core.RatingKey]float64{}
	for _, p := range out {
		last[p.Item.Key] = p.Start
		if p.Item.ShowKey != 0 {
			showTime[p.Start.Format("2006-01-02")+p.Item.ShowKey.String()] += p.End.Sub(p.Start).Milliseconds()
		}
	}
	weights := map[string]float64{}
	for _, i := range c.Personal.Ingredients {
		if i.Enabled && i.Share > 0 {
			if i.Kind == "collections" {
				for _, key := range i.Collections {
					weights["collection:"+key.String()] = i.Share / math.Max(1, float64(len(i.Collections)))
				}
			} else {
				weights[i.Kind] = i.Share
			}
		}
	}
	for at.Before(until) {
		best := -1
		merit := math.Inf(-1)
		lens := ""
		var block *Block
		local := at.In(zoneOf(c.Timezone))
		minute := local.Hour()*60 + local.Minute()
		for i := range c.Blocks {
			b := &c.Blocks[i]
			day := len(b.Days) == 0
			for _, d := range b.Days {
				day = day || d == int(local.Weekday())
			}
			if day && minute >= b.Start && minute < b.End {
				block = b
				lens = b.Name
				break
			}
		}
		for i, p := range picks {
			if p.Title == nil || p.Title.Runtime <= 0 {
				continue
			}
			t := p.Title
			duration := t.Runtime.Milliseconds()
			if prev, ok := last[t.Key]; ok && at.Sub(prev) < time.Duration(c.Personal.RepeatHours)*time.Hour {
				continue
			}
			if c.Personal.NightMaxMinutes > 0 && (local.Hour() >= 22 || local.Hour() < 6) && t.Runtime > time.Duration(c.Personal.NightMaxMinutes)*time.Minute {
				continue
			}
			dayShow := local.Format("2006-01-02") + t.ShowKey.String()
			if t.ShowKey != 0 && c.Personal.MaxShowShare > 0 && showTime[dayShow]+duration > int64(c.Personal.MaxShowShare)*864000 {
				continue
			}
			if block != nil && block.Filter != nil {
				f := block.Filter
				if len(f.Genres) > 0 {
					match := false
					for _, a := range f.Genres {
						for _, g := range t.Genres {
							match = match || a == g
						}
					}
					if !match {
						continue
					}
				}
			}
			weight := weights[p.Kind]
			if weight <= 0 {
				continue
			}
			score := -kindTime[p.Kind]/weight + math.Min(p.Score, 1) - pickTime[t.Key]
			if score > merit {
				best = i
				merit = score
			}
		}
		if best < 0 {
			end := at.Add(5 * time.Minute)
			out = append(out, Programme{ID: fmt.Sprintf("%s-%d", c.ID, at.UnixMilli()), ChannelID: c.ID, Start: at, End: end, Item: Item{Slate: offAirSlate, Title: c.Name, DurationMS: end.Sub(at).Milliseconds()}})
			at = end
			continue
		}
		pick := picks[best]
		it := personalItem(*pick.Title)
		end := at.Add(time.Duration(it.DurationMS) * time.Millisecond)
		out = append(out, Programme{ID: fmt.Sprintf("%s-%d", c.ID, at.UnixMilli()), ChannelID: c.ID, Start: at, End: end, Item: it, Reason: pick.Reason, Lens: lens})
		last[it.Key] = at
		pickTime[it.Key] += 1
		if it.ShowKey != 0 {
			showTime[local.Format("2006-01-02")+it.ShowKey.String()] += it.DurationMS
		}
		kindTime[pick.Kind] += float64(it.DurationMS)
		at = end
	}
	return out
}

// personalHistory is how far back of the channel clock a rundown keeps
// programmes: the guide's lookback, or the repeat window when that is
// longer, since composing reads past starts to avoid repeats. The index
// only needs the guide's lookback (personalIndexed).
func personalHistory(c Channel) time.Duration {
	h := guideLookback
	if c.Personal != nil {
		h = max(h, time.Duration(c.Personal.RepeatHours)*time.Hour)
	}
	return h
}

// personalIndexed drops programmes the guide can no longer ask for from the
// rows indexed for reads.
func personalIndexed(ps []Programme, cursor time.Time) []Programme {
	since := cursor.Add(-guideLookback)
	out := make([]Programme, 0, len(ps))
	for _, p := range ps {
		if p.End.After(since) {
			out = append(out, p)
		}
	}
	return out
}

// personalSeen is how long a personal channel's plan is kept current after its viewer
// last looked at it. A plan reaches 48 hours ahead, so it needs nobody's work until
// they look again. personalCheck spaces the looks at one plan.
const (
	personalSeen  = virtualGuideIdleWindow
	personalCheck = time.Minute
	// personalTries is how often a plan fails before it takes what there is, for a viewer
	// who has nothing left to air: some of their series may never be readable again.
	personalTries = 10
	// personalPicks is enough for the 48 hours of a plan beside a week without repeats.
	personalPicks = 300
	// personalGuideWait is how long a guide waits for a viewer's first plan before it
	// shows the channel without one.
	personalGuideWait = 600 * time.Millisecond
	// personalTuneWait is how long a page that is about to open the channel waits.
	personalTuneWait = 5 * time.Second
)

// personalPlan is one viewer's plan of one personal channel being made.
// personalPlan is a plan being made. first closes when there is something to air, while the
// rest is still being chosen, and at the latest with done.
type personalPlan struct{ first, done chan struct{} }

var closedChan = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// planPersonal has a viewer's plan made or brought up to date, once however many ask.
// Only somebody who opens the guide or the channel gets one: with the picks for a whole
// Home behind each, plans for every account kept a server with eighty of them busy all
// day for people who never look. look is false for the loop that keeps a plan current.
func (s *Service) planPersonal(c Channel, u *core.User, look bool) *personalPlan {
	k := personalKey{u.ID, c.ID}
	now := s.o.Now()
	lifetime := s.serviceContext()
	s.personalMu.Lock()
	defer s.personalMu.Unlock()
	if s.personalSeen == nil {
		s.personalSeen, s.personalChecked, s.personalPlans = map[personalKey]time.Time{}, map[personalKey]time.Time{}, map[personalKey]*personalPlan{}
	}
	if look {
		s.personalSeen[k] = now
	}
	if p := s.personalPlans[k]; p != nil {
		return p
	}
	if at, ok := s.personalChecked[k]; ok && now.Sub(at) < personalCheck || lifetime == nil || lifetime.Err() != nil {
		return &personalPlan{first: closedChan, done: closedChan}
	}
	p := &personalPlan{first: make(chan struct{}), done: make(chan struct{})}
	airs := sync.OnceFunc(func() { close(p.first) })
	s.personalPlans[k] = p
	viewer := *u
	enough := s.personalFailed[k] >= personalTries
	go func() {
		ctx, cancel := context.WithTimeout(lifetime, virtualGuideRefreshLimit)
		defer cancel()
		if enough && s.personalMissing(ctx, &viewer, []Channel{c})[c.ID] {
			ctx = core.WithPartialPicks(ctx)
		}
		release, err := s.acquirePrepSlot(ctx, closedChan)
		if err == nil {
			err = s.backfillPersonalIndex(ctx)
			if err == nil {
				err = s.buildPersonal(ctx, s.personalChannel(ctx, c, &viewer), &viewer, airs)
			}
			release()
		}
		s.personalMu.Lock()
		switch {
		case lifetime.Err() != nil:
		case err != nil:
			if s.personalFailed == nil {
				s.personalFailed = map[personalKey]int{}
			}
			// Said once until it works again: it is tried every minute while somebody looks.
			if s.personalFailed[k]++; s.personalFailed[k] == 1 {
				s.o.Logger.Warn("personal channel could not be planned", "viewer", viewer.ID, "channel", c.ID, "error", err)
			}
		case s.personalFailed[k] > 0:
			delete(s.personalFailed, k)
			s.o.Logger.Info("personal channel planned again", "viewer", viewer.ID, "channel", c.ID)
		}
		delete(s.personalPlans, k)
		s.personalChecked[k] = s.o.Now()
		s.personalMu.Unlock()
		airs()
		close(p.done)
	}()
	return p
}

// wantPersonal is called when a viewer opens a guide or one of its channels. It returns
// the plans being made for them.
func (s *Service) wantPersonal(ctx context.Context, u *core.User, cs []Channel) []*personalPlan {
	if u == nil || u.ID <= 0 || s.o.Picker == nil {
		return nil
	}
	var plans []*personalPlan
	for _, c := range cs {
		if c.Personal != nil && c.Enabled && s.audienceAllowed(ctx, u, c) {
			plans = append(plans, s.planPersonal(c, u, true))
		}
	}
	return plans
}

// awaitPersonal waits for a viewer's first plans until enough, or until ctx ends if
// enough is 0, and returns the channels still without one. Who has a plan already
// doesn't wait: that one is shown while the next is made.
func (s *Service) awaitPersonal(ctx context.Context, u *core.User, cs []Channel, enough time.Duration) map[string]bool {
	plans := s.wantPersonal(ctx, u, cs)
	if len(plans) == 0 {
		return nil
	}
	missing := s.personalMissing(ctx, u, cs)
	if len(missing) == 0 {
		return nil
	}
	wait := ctx
	if enough > 0 {
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(ctx, enough)
		defer cancel()
	}
	finish := perftrace.StartIntentionalWait(ctx)
	for _, p := range plans {
		select {
		case <-p.first:
		case <-wait.Done():
		}
	}
	finish()
	return s.personalMissing(ctx, u, cs)
}

// OpenPersonalGuide has the plans made of the personal channels in a guide that a viewer
// opens, and waits a moment for the first ones. A guide that is scanned (ScanGuide) shows
// what is still being made.
func (s *Service) OpenPersonalGuide(ctx context.Context, u *core.User, cs []Channel, from, until time.Time) {
	if now := s.o.Now(); until.After(now) && until.Sub(from) > time.Second {
		s.awaitPersonal(ctx, u, cs, personalGuideWait)
	}
}

// personalBeingPlanned reports a plan that is being made for a viewer who has none for now.
func (s *Service) personalBeingPlanned(ctx context.Context, c Channel, u *core.User) bool {
	if u == nil {
		return false
	}
	s.personalMu.Lock()
	making := s.personalPlans[personalKey{u.ID, c.ID}] != nil
	s.personalMu.Unlock()
	return making && s.personalMissing(ctx, u, []Channel{c})[c.ID]
}

// personalMissing are the channels whose plan for the viewer has nothing left to air:
// there is none yet, or they last looked days ago.
func (s *Service) personalMissing(ctx context.Context, u *core.User, cs []Channel) map[string]bool {
	var missing map[string]bool
	for _, c := range cs {
		if c.Personal == nil || !c.Enabled {
			continue
		}
		var day string
		var cursor, end int64
		err := s.o.DB.QueryRowContext(ctx, `SELECT day,cursor_ms FROM livetv_personal WHERE viewer_id=? AND channel_id=? ORDER BY built_at DESC LIMIT 1`, u.ID, c.ID).Scan(&day, &cursor)
		if err == nil {
			err = s.o.DB.QueryRowContext(ctx, `SELECT end_ms FROM livetv_personal_programmes WHERE viewer_id=? AND channel_id=? AND day=? ORDER BY start_ms DESC LIMIT 1`, u.ID, c.ID, day).Scan(&end)
		}
		over := err == nil && end <= s.o.Now().Add(-s.personalGuideShift(c, u, cursor)).UnixMilli()
		if errors.Is(err, sql.ErrNoRows) || over {
			if missing == nil {
				missing = map[string]bool{}
			}
			missing[c.ID] = true
		}
	}
	return missing
}

// personalPreparing stands in a guide for a plan that is still being made, after what is
// left of the one before.
func personalPreparing(c Channel, now time.Time, old []Programme) Programme {
	start := now.Truncate(30 * time.Minute)
	if len(old) > 0 {
		start = maxTime(start, old[len(old)-1].End)
	}
	end := start.Add(time.Hour)
	return Programme{ID: fmt.Sprintf("%s-%d", c.ID, start.UnixMilli()), ChannelID: c.ID, Start: start, End: end,
		Item: Item{Slate: offAirSlate, Title: c.Name, DurationMS: end.Sub(start).Milliseconds()}}
}

// personalWanted are the viewers whose plan of a channel is kept current: those who
// looked lately, and those who watch it.
func (s *Service) personalWanted(now time.Time) map[personalKey]bool {
	out := map[personalKey]bool{}
	s.mu.Lock()
	for _, ss := range s.sessions {
		if ss.info.Channel.Personal != nil {
			out[personalKey{ss.info.UserID, ss.info.Channel.ID}] = true
		}
	}
	s.mu.Unlock()
	s.personalMu.Lock()
	defer s.personalMu.Unlock()
	for k, at := range s.personalSeen {
		if now.Sub(at) < personalSeen {
			out[k] = true
		} else if s.personalPlans[k] == nil {
			delete(s.personalSeen, k)
			delete(s.personalChecked, k)
		}
	}
	return out
}

// buildPersonal makes a viewer's plan. Who has nothing to air gets a first one from what can
// be chosen at once, and airs is called; the whole one then keeps its first half hour.
func (s *Service) buildPersonal(ctx context.Context, c Channel, u *core.User, airs func()) error {
	k := personalKey{u.ID, c.ID}
	old, err := s.readPersonal(ctx, k)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	now := s.o.Now()
	if !old.built.IsZero() && now.Sub(old.built) < 10*time.Minute {
		return nil
	}
	s.personalMu.Lock()
	revision := s.personalDirty[u.ID]
	prior := s.personalRecipes[k]
	s.personalMu.Unlock()
	var generation uint64
	if s.o.Watchlist != nil {
		generation = s.o.Watchlist.Generation()
	}
	pol, _ := s.Policy(ctx, u.ID)
	fingerprint, _ := json.Marshal(struct {
		Recipe              *PersonalRecipe
		Blocks              []Block
		Viewer              *core.User
		Policy              Policy
		Revision, Watchlist uint64
	}{c.Personal, c.Blocks, u, pol, revision, generation})
	if prior == string(fingerprint) && now.Sub(old.built) < time.Hour {
		return nil
	}
	weights := map[string]float64{}
	for _, i := range c.Personal.Ingredients {
		if i.Enabled && i.Share > 0 {
			if i.Kind == "collections" {
				for _, key := range i.Collections {
					weights["collection:"+key.String()] = i.Share
				}
			} else {
				weights[i.Kind] = i.Share
			}
		}
	}
	pickCtx := ctx
	if s.personalMissing(ctx, u, []Channel{c})[c.ID] {
		pickCtx = core.WithFirstPicks(ctx, func(picks []core.PersonalPick) {
			if stored, err := s.storePersonal(ctx, c, u, old, picks, false, now); err != nil {
				s.o.Logger.Debug("first plan of a personal channel not stored", "viewer", u.ID, "channel", c.ID, "error", err)
			} else if stored {
				airs()
			}
		})
	}
	picks, err := s.o.Picker.Picks(pickCtx, u, weights, personalPicks)
	if err != nil {
		return err
	}
	if old, err = s.readPersonal(ctx, k); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if stored, err := s.storePersonal(ctx, c, u, old, picks, true, now); err != nil || !stored {
		return err
	}
	s.personalMu.Lock()
	if s.personalRecipes == nil {
		s.personalRecipes = map[personalKey]string{}
	}
	s.personalRecipes[k] = string(fingerprint)
	s.personalMu.Unlock()
	return nil
}

// storePersonal composes a plan from picks and stores it in the place of old. It reports
// false when there is another one by now, or nothing to air.
func (s *Service) storePersonal(ctx context.Context, c Channel, u *core.User, old personalRow, picks []core.PersonalPick, whole bool, now time.Time) (bool, error) {
	lengths := s.pickLengths(ctx, picks)
	safe := picks[:0]
	for _, p := range picks {
		if p.Title != nil && lengths[p.Title.Key] > 0 {
			title := *p.Title
			title.Runtime = lengths[title.Key]
			p.Title = &title
		}
		if p.Title != nil && s.allowed(ctx, u, c, &Programme{Item: itemFromTitle(*p.Title)}) {
			safe = append(safe, p)
		}
	}
	if len(safe) == 0 && !whole {
		return false, nil
	}
	// Picking may wait for the home model. Freeze against the clock after
	// that wait, so the next thirty minutes cannot move during a slow build.
	cursor := s.o.Now().UnixMilli()
	if c.Personal.PauseWhenAway {
		from := old.cursor
		if from == 0 {
			from = now.UnixMilli()
		}
		cursor = s.personalCursor(personalKey{u.ID, c.ID}, from, s.o.Now())
	}
	ps := composePersonal(c, old.programmes, safe, time.UnixMilli(cursor))
	b, err := json.Marshal(ps)
	if err != nil {
		return false, err
	}
	records := s.personalIndexRecords(ctx, personalIndexed(ps, time.UnixMilli(cursor)))
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	day := time.UnixMilli(cursor).In(zoneOf(c.Timezone)).Format("2006-01-02")
	result, err := tx.ExecContext(ctx, `INSERT INTO livetv_personal(viewer_id,channel_id,day,rundown,cursor_ms,built_at) VALUES(?,?,?,?,?,?) ON CONFLICT(viewer_id,channel_id,day) DO UPDATE SET rundown=excluded.rundown,built_at=excluded.built_at WHERE livetv_personal.built_at=?`, u.ID, c.ID, time.UnixMilli(cursor).In(zoneOf(c.Timezone)).Format("2006-01-02"), b, cursor, now.UnixMilli(), old.built.UnixMilli())
	if err == nil {
		if n, _ := result.RowsAffected(); n == 0 {
			return false, nil
		}
	}
	if err != nil {
		return false, err
	}
	if err = s.indexPersonal(ctx, tx, u.ID, c.ID, day, records); err != nil {
		return false, err
	}
	// Readers take the newest day; earlier days' rundowns are dead copies.
	if _, err = tx.ExecContext(ctx, `DELETE FROM livetv_personal WHERE viewer_id=? AND channel_id=? AND day<>?`, u.ID, c.ID, day); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	if err := s.prunePersonalIndex(ctx, u.ID, c.ID, day); err != nil {
		s.o.Logger.Debug("personal index prune failed", "viewer", u.ID, "channel", c.ID, "error", err)
	}
	s.personalPlanned(u.ID, now)
	return true, nil
}

// pickLengths are the real lengths of what a personal channel can air, as far as
// they are known. The channel is built without them if they can't be read.
func (s *Service) pickLengths(ctx context.Context, picks []core.PersonalPick) map[core.RatingKey]time.Duration {
	known, err := s.titleFacts(ctx)
	if err != nil {
		s.o.Logger.Debug("title lengths not read for a personal channel", "error", err)
		return nil
	}
	items, out := map[core.RatingKey]Item{}, map[core.RatingKey]time.Duration{}
	for _, p := range picks {
		if p.Title != nil && p.Title.Runtime > 0 {
			items[p.Title.Key] = itemFromTitle(*p.Title)
			out[p.Title.Key] = known[p.Title.Key].length
		}
	}
	if s.o.FileLengths == nil {
		return out
	}
	files, _, err := s.o.FileLengths(ctx, slices.Sorted(maps.Keys(items)), time.Time{})
	if err != nil {
		s.o.Logger.Debug("file lengths not read for a personal channel", "error", err)
	}
	for key, copies := range files {
		if length, ok := lengthOf(items[key], copies); ok && !known[key].played {
			out[key] = length
		}
	}
	return out
}

// personalPlanned tells a viewer's apps that the plan of a personal channel changed.
func (s *Service) personalPlanned(viewer int64, now time.Time) {
	s.personalMu.Lock()
	if s.personalLineup == nil {
		s.personalLineup = map[int64]time.Time{}
	}
	if !now.After(s.personalLineup[viewer]) {
		now = s.personalLineup[viewer].Add(time.Second)
	}
	s.personalLineup[viewer] = now
	s.personalMu.Unlock()
	s.noteGuideWarmed("")
	if s.o.PersonalChanged != nil {
		s.o.PersonalChanged(viewer)
	}
}

// movePersonal gives a title that is on air or about to start on a personal
// channel its real length. What was planned behind it follows.
func (s *Service) movePersonal(ctx context.Context, c Channel, airing Programme, length time.Duration) error {
	u := c.personalViewer
	k := personalKey{u.ID, c.ID}
	old, err := s.readPersonal(ctx, k)
	if err != nil {
		return err
	}
	start := airing.Start.Add(-s.personalGuideShift(c, u, old.cursor))
	at := slices.IndexFunc(old.programmes, func(p Programme) bool {
		return p.Item.Key == airing.Item.Key && sameLength(p.Start.Sub(start), 0, time.Second)
	})
	if at < 0 {
		return nil
	}
	ps := slices.Clone(old.programmes)
	end := ps[at].Start.Add(length)
	ps[at].End, ps[at].Item.DurationMS = end, length.Milliseconds()
	for i := at + 1; i < len(ps); i++ {
		runs := ps[i].End.Sub(ps[i].Start)
		ps[i].Start, ps[i].End, ps[i].ID = end, end.Add(runs), fmt.Sprintf("%s-%d", c.ID, end.UnixMilli())
		end = ps[i].End
	}
	data, err := json.Marshal(ps)
	if err != nil {
		return err
	}
	records := s.personalIndexRecords(ctx, personalIndexed(ps, time.UnixMilli(old.cursor)))
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var day string
	err = tx.QueryRowContext(ctx, `UPDATE livetv_personal SET rundown=? WHERE viewer_id=? AND channel_id=? AND built_at=? RETURNING day`, data, u.ID, c.ID, old.built.UnixMilli()).Scan(&day)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // planned anew meanwhile
	}
	if err != nil {
		return err
	}
	if err := s.indexPersonal(ctx, tx, u.ID, c.ID, day, records); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.personalPlanned(u.ID, s.o.Now())
	return nil
}

func (s *Service) personalProgrammes(ctx context.Context, c Channel, u *core.User, from, until time.Time) ([]Programme, error) {
	s.demandPersonalReadiness(c, u)
	ps, err := s.personalProgrammesLimit(ctx, c, u, from, until, 0)
	return s.readyProgrammes(c, ps), err
}
func (s *Service) personalProgrammesLimit(ctx context.Context, c Channel, u *core.User, from, until time.Time, limit int) ([]Programme, error) {
	out := []Programme{}
	if u == nil || u.ID <= 0 || s.o.Picker == nil {
		return out, nil
	}
	if guide, ok := ctx.Value(exportPersonalGuideKey{}).(exportPersonalGuide); ok && guide.viewerID == u.ID {
		rows := guide.channels[c.ID]
		first := sort.Search(len(rows), func(i int) bool { return rows[i].Start.After(from) })
		if first > 0 {
			first--
		}
		for _, p := range rows[first:] {
			if !p.Start.Before(until) || (limit > 0 && len(out) >= limit) {
				break
			}
			if p.End.After(from) {
				out = append(out, p)
			}
		}
		return out, nil
	}
	var cursorMS int64
	var day string
	err := s.o.DB.QueryRowContext(ctx, `SELECT day,cursor_ms FROM livetv_personal WHERE viewer_id=? AND channel_id=? ORDER BY built_at DESC LIMIT 1`, u.ID, c.ID).Scan(&day, &cursorMS)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errVirtualGuidePreparing
	}
	if err != nil {
		return nil, err
	}
	shift := s.personalGuideShift(c, u, cursorMS)

	// Seek the latest start at/before the requested window, then scan only
	// overlapping/future rows. The primary key bounds work by returned output.
	query := `SELECT data FROM livetv_personal_programmes WHERE viewer_id=? AND channel_id=? AND day=? AND start_ms>=COALESCE((SELECT MAX(start_ms) FROM livetv_personal_programmes WHERE viewer_id=? AND channel_id=? AND day=? AND start_ms<=?),?) AND start_ms<? AND end_ms>? ORDER BY start_ms`
	args := []any{u.ID, c.ID, day, u.ID, c.ID, day, from.Add(-shift).UnixMilli(), from.Add(-shift).UnixMilli(), until.Add(-shift).UnixMilli(), from.Add(-shift).UnixMilli()}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.o.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		if err = rows.Scan(&b); err != nil {
			return nil, err
		}
		p, err := decodePersonalProgramme(b, c.ID, u.ID, shift)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

func (s *Service) enabledPersonalChannels(ctx context.Context) ([]Channel, error) {
	// The lineup knows which channels are personal. Reading all own channels to
	// find that none is took seconds on a server with many.
	all, err := s.channelSummaries(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, c := range all {
		if c.Kind == "virtual" && c.personal && c.Enabled {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	full, err := s.channelsWithGuides(ctx, ids, s.ownChannels)
	if err != nil {
		return nil, err
	}
	var out []Channel
	for _, id := range ids {
		if c, ok := full[id]; ok && c.Personal != nil && c.Enabled {
			out = append(out, c)
		}
	}
	return out, nil
}

func (s *Service) personalLoop() {
	defer s.wg.Done()

	if source, ok := s.o.State.(interface {
		Subscribe(func(state.Event)) func()
	}); ok {
		unsub := source.Subscribe(func(e state.Event) { s.PersonalChanged(e.UserID) })
		defer unsub()
	}
	timer := time.NewTimer(time.Second)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()
	next := time.Time{}
	for {
		now := s.o.Now()
		clockActive := s.advancePersonal(now)
		personal, err := s.enabledPersonalChannels(s.serviceContext())
		personal = s.demandedVirtualChannels(personal, now, false)
		hasPersonal := err == nil && len(personal) > 0
		wanted := s.personalWanted(now)
		if hasPersonal && len(wanted) > 0 && !now.Before(next) {
			next = now.Add(time.Minute)
			users, err := s.o.Users.Users(s.serviceContext())
			if err == nil {
				for _, u := range users {
					for _, c := range personal {
						if !wanted[personalKey{u.ID, c.ID}] {
							continue
						}
						c = s.personalChannel(s.serviceContext(), c, &u)
						if !s.allowed(s.serviceContext(), &u, c, nil) {
							continue
						}
						select {
						case <-s.planPersonal(c, &u, false).done:
						case <-s.serviceContext().Done():
							return
						}
						if c.Look != nil && s.o.Graphics != nil && len(s.recentlyWatched()) > 0 {
							r, err := s.readPersonal(s.serviceContext(), personalKey{u.ID, c.ID})
							if err == nil {
								for _, p := range r.programmes {
									if p.Start.UnixMilli() <= r.cursor && p.End.UnixMilli() > r.cursor {
										minutes := (r.cursor - p.Start.UnixMilli()) / 60000
										p.Item.Slate = "welcome"
										p.Item.Summary = strconv.FormatInt(minutes, 10)
										s.o.Graphics.Ensure(s.serviceContext(), s.clipRequest(c, p))
										break
									}
								}
							}
						}
					}
				}
			}
		}
		var wait time.Duration
		switch {
		case clockActive:
			wait = time.Second
		case hasPersonal && (s.virtualGuideActive(s.o.Now()) || len(s.recentlyWatched()) > 0):
			wait = max(time.Second, next.Sub(s.o.Now()))
		}
		if wait <= 0 {
			select {
			case <-s.serviceContext().Done():
				return
			case <-s.personalWake:
				next = time.Time{}
				continue
			}
		}
		timer.Reset(wait)
		select {
		case <-s.serviceContext().Done():
			return
		case <-timer.C:
		case <-s.personalWake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			next = time.Time{}
		}
	}
}

func (s *Service) advancePersonal(now time.Time) bool {
	active := map[personalKey]bool{}
	s.mu.Lock()
	for _, ss := range s.sessions {
		if ss.info.Channel.Personal != nil && ss.info.Channel.Personal.PauseWhenAway {
			active[personalKey{ss.info.UserID, ss.info.Channel.ID}] = true
		}
	}
	s.mu.Unlock()
	s.personalMu.Lock()
	defer s.personalMu.Unlock()
	if len(active) == 0 && len(s.personalClocks) == 0 {
		return false
	}
	if s.personalClocks == nil {
		s.personalClocks = map[personalKey]*personalClock{}
	}
	for k := range active {
		if s.personalClocks[k] == nil {
			r, err := s.readPersonal(s.serviceContext(), k)
			if err == nil {
				s.personalClocks[k] = &personalClock{cursor: r.cursor, at: now, timeAway: now}
			}
		}
	}
	anyActive := false
	for k, clock := range s.personalClocks {
		if !clock.active {
			continue
		}
		if clock.active && now.After(clock.welcomeUntil) {
			start := clock.at
			if clock.welcomeUntil.After(start) {
				start = clock.welcomeUntil
			}
			clock.cursor += now.UnixMilli() - start.UnixMilli()
		}
		left := clock.active && !active[k]
		if left {
			clock.timeAway = now
		}
		clock.active = active[k]
		if clock.active {
			anyActive = true
		}
		clock.at = now
		if left || now.Sub(clock.saved) >= personalClockSave {
			clock.saved = now
			_, _ = s.o.DB.ExecContext(s.serviceContext(), `UPDATE livetv_personal SET cursor_ms=?,away_ms=? WHERE viewer_id=? AND channel_id=?`, clock.cursor, now.UnixMilli(), k.viewer, k.channel)
		}
	}
	return anyActive
}

func (s *Service) beginPersonal(c Channel, u *core.User) {
	if c.Personal == nil || !c.Personal.PauseWhenAway || u == nil {
		return
	}
	k := personalKey{u.ID, c.ID}
	now := s.o.Now()
	r, err := s.readPersonalClock(s.serviceContext(), k)
	if err != nil {
		return
	}
	s.personalMu.Lock()
	if s.personalClocks == nil {
		s.personalClocks = map[personalKey]*personalClock{}
	}
	clock := s.personalClocks[k]
	if clock == nil {
		var away int64
		_ = s.o.DB.QueryRowContext(s.serviceContext(), `SELECT away_ms FROM livetv_personal WHERE viewer_id=? AND channel_id=?`, u.ID, c.ID).Scan(&away)
		clock = &personalClock{cursor: r.cursor}
		if away > 0 {
			clock.timeAway = time.UnixMilli(away)
		}
		s.personalClocks[k] = clock
	}
	if clock.active {
		s.personalMu.Unlock()
		return
	}
	clock.at = now
	clock.active = true
	if !clock.timeAway.IsZero() && now.Sub(clock.timeAway) > 10*time.Minute && c.Look != nil && s.o.Graphics != nil {
		if d, ok := s.o.Graphics.Duration(c.Look.LookID, "welcome"); ok && d > 0 {
			clock.welcomeUntil = now.Add(d)
		}
	}
	s.personalMu.Unlock()
	s.wakePersonalLoop()
}
func (s *Service) endPersonal(c Channel, viewer int64) {
	if c.Personal == nil || !c.Personal.PauseWhenAway {
		return
	}
	// Another session for the same viewer keeps their clock running.
	s.mu.Lock()
	active := false
	for _, ss := range s.sessions {
		if ss.info.UserID == viewer && ss.info.Channel.ID == c.ID {
			ss.mu.Lock()
			active = active || !ss.closed
			ss.mu.Unlock()
		}
	}
	s.mu.Unlock()
	if active {
		return
	}
	now := s.o.Now()
	k := personalKey{viewer, c.ID}
	s.personalMu.Lock()
	defer s.personalMu.Unlock()
	clock := s.personalClocks[k]
	if clock == nil || !clock.active {
		return
	}
	if now.After(clock.welcomeUntil) {
		start := clock.at
		if clock.welcomeUntil.After(start) {
			start = clock.welcomeUntil
		}
		clock.cursor += now.UnixMilli() - start.UnixMilli()
	}
	clock.active = false
	clock.timeAway = now
	clock.at = now
	_, _ = s.o.DB.ExecContext(s.serviceContext(), `UPDATE livetv_personal SET cursor_ms=?,away_ms=? WHERE viewer_id=? AND channel_id=?`, clock.cursor, now.UnixMilli(), viewer, c.ID)
}
func (s *Service) personalWelcome(c Channel, now time.Time) (Programme, bool) {
	if c.Personal == nil || c.personalViewer == nil {
		return Programme{}, false
	}
	k := personalKey{c.personalViewer.ID, c.ID}
	s.personalMu.Lock()
	clock := s.personalClocks[k]
	if clock == nil || !clock.active || !now.Before(clock.welcomeUntil) {
		s.personalMu.Unlock()
		return Programme{}, false
	}
	end, cursor := clock.welcomeUntil, clock.cursor
	s.personalMu.Unlock()
	r, err := s.readPersonal(s.serviceContext(), k)
	if err != nil {
		return Programme{}, false
	}
	for _, p := range r.programmes {
		if p.Start.UnixMilli() <= cursor && p.End.UnixMilli() > cursor {
			resumeMinutes := (cursor - p.Start.UnixMilli()) / 60000
			p.ID = "welcome-" + c.ID + "-" + strconv.FormatInt(end.UnixMilli(), 10)
			p.Start = now
			if c.Look != nil {
				if d, ok := s.o.Graphics.Duration(c.Look.LookID, "welcome"); ok {
					p.Start = end.Add(-d)
				}
			}
			p.End = end
			p.Item.Slate = "welcome"
			p.Item.Summary = strconv.FormatInt(resumeMinutes, 10)
			p.Item.Key = 0
			return p, true
		}
	}
	return Programme{}, false
}

// PersonalChanged invalidates only this viewer; recomposition remains throttled.
func (s *Service) PersonalChanged(viewer int64) {
	s.personalMu.Lock()
	if s.personalDirty == nil {
		s.personalDirty = map[int64]uint64{}
	}
	s.personalDirty[viewer]++
	s.personalMu.Unlock()
	s.wakePersonalLoop()
}

func personalItem(t core.Title) Item {
	it := itemFromTitle(t)
	it.MediaType = string(t.Type)
	it.Genres = t.Genres
	it.Art = t.BackdropPath
	it.ShowTitle = t.ShowTitle
	if t.Type == core.TypeEpisode {
		it.EpisodeTitle = t.Title
	}
	return it
}

func (s *Service) personalCursor(k personalKey, cursor int64, now time.Time) int64 {
	s.personalMu.Lock()
	defer s.personalMu.Unlock()
	if clock := s.personalClocks[k]; clock != nil {
		cursor = clock.cursor
		if clock.active && now.After(clock.welcomeUntil) {
			start := clock.at
			if clock.welcomeUntil.After(start) {
				start = clock.welcomeUntil
			}
			cursor += now.UnixMilli() - start.UnixMilli()
		}
	}
	return cursor
}

func (s *Service) personalGuideShift(c Channel, u *core.User, cursorMS int64) time.Duration {
	shift := time.Duration(0)
	if c.Personal.PauseWhenAway {
		now := s.o.Now()
		k := personalKey{u.ID, c.ID}
		s.personalMu.Lock()
		if clock := s.personalClocks[k]; clock != nil && clock.active && now.Before(clock.welcomeUntil) {
			// The programme begins after welcome, not at each planner refresh.
			now = clock.welcomeUntil
		}
		s.personalMu.Unlock()
		cursor := s.personalCursor(k, cursorMS, now)
		shift = time.Duration(now.UnixMilli()-cursor) * time.Millisecond
	}

	return shift
}

func decodePersonalProgramme(data []byte, channelID string, viewerID int64, shift time.Duration) (Programme, error) {
	var record personalProgrammeRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return Programme{}, err
	}
	p := record.Programme
	p.readinessViewer = viewerID
	p.policyTag = &broadcastPolicyTag{programme: p, title: record.Title, catalog: record.Catalog}
	p.Start = p.Start.Add(shift)
	p.End = p.End.Add(shift)
	p.ID = fmt.Sprintf("%s-%d", channelID, p.Start.UnixMilli())
	return p, nil
}
