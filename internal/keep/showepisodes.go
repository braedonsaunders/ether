package keep

import (
	"cmp"
	"context"
	"database/sql"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// What a person said of an episode of a kept show, and what is kept of it,
// belongs to the episode. The catalogue's key is only where it is today. So
// today's list (keep_members) says nothing of a person, and what was said is
// written down beside it, by who the episode is (keep_show_episodes).
// showEpisodes brings the two together. It is the one answer to which episode
// a keep is about and to whether the show wants it, for a pass (planShow) as
// for everything that is about to work for one (wanted).

const (
	choiceOn  = "on"
	choiceOff = "off"
)

// memberRow is a row of keep_members, an episode of today's list. One that the
// catalogue does not have any more has none.
type memberRow struct {
	key        core.RatingKey
	id         string
	season     int
	episode    int
	airsAt     int64
	dated, out bool
}

// about is who the episode is (Story).
func (r memberRow) about() Story { return parseStory(r.id, "") }

// member is the episode as a policy sees it, with a person's choice.
func (r memberRow) member(choice string) Member {
	m := Member{Season: r.season, AirsAt: fromMS(r.airsAt), Out: r.out}
	if choice != "" {
		on := choice == choiceOn
		m.Choice = &on
	}
	return m
}

// knownEpisode is a row of keep_show_episodes: an episode a person switched on
// or off, or one that is kept under an id another provider gave it.
//
// A provider's id tells who it is, whatever its number. One that was never
// numbered by the provider of today's list is the one at its key, and learns
// that id: so it is still told apart when the numbers change later.
type knownEpisode struct {
	key        core.RatingKey // where it was last; 0 once it is known to have left there
	tmdb, tvdb int64          // its ids; 0 for one that is not known
	choice     string
}

func (k *knownEpisode) id(by core.MetadataSourceID) *int64 {
	switch by {
	case core.MetadataTMDB:
		return &k.tmdb
	case core.MetadataTVDB:
		return &k.tvdb
	}
	return nil
}

// as is the episode in a provider's words; it may be Known by none.
func (k knownEpisode) as(by core.MetadataSourceID) Story {
	if id := k.id(by); id != nil && *id != 0 {
		return Story{By: by, ID: *id}
	}
	return Story{}
}

func (k knownEpisode) is(s Story) bool { return s.Known() && k.as(s.By) == s }

func (k *knownEpisode) learn(s Story) {
	if id := k.id(s.By); id != nil && *id == 0 {
		*id = s.ID
	}
}

// showEpisodes is a show's list with what is known beside it.
type showEpisodes struct {
	by      core.MetadataSourceID // whose ids the list has; empty if it has none
	members map[core.RatingKey]memberRow
	first   map[Story]core.RatingKey // where an episode is; the first place, if it is in the list twice
	known   []knownEpisode
}

func newShowEpisodes(members map[core.RatingKey]memberRow, known []knownEpisode) *showEpisodes {
	e := &showEpisodes{members: members, first: map[Story]core.RatingKey{}, known: known}
	for key, r := range members {
		who := r.about()
		if !who.Known() {
			continue
		}
		e.by = who.By
		if at, twice := e.first[who]; !twice || before(r, members[at]) {
			e.first[who] = key
		}
	}
	return e
}

// before is the order of the places of one episode: specials come last.
func before(a, b memberRow) bool {
	special := func(r memberRow) int { return store.BoolInt(r.season == 0) }
	return cmp.Or(cmp.Compare(special(a), special(b)), cmp.Compare(a.season, b.season), cmp.Compare(a.episode, b.episode), cmp.Compare(a.key, b.key)) < 0
}

// find is where in the list the episode is that a title at key is kept for;
// false if it is not there. By the key alone only if nothing else can tell.
func (e *showEpisodes) find(about Story, key core.RatingKey) (memberRow, bool) {
	r, there := e.members[key]
	who := e.as(about)
	if !who.Known() || there && r.about() == who {
		return r, there
	}
	if at, ok := e.first[who]; ok {
		return e.members[at], true
	}
	if there && !r.about().Known() {
		return r, true
	}
	return memberRow{}, false
}

// as is the episode in the words of the list's provider; not Known if they are
// not.
func (e *showEpisodes) as(who Story) Story {
	if who.By == e.by {
		return who
	}
	if i := e.knows(who); i >= 0 {
		return e.known[i].as(e.by)
	}
	return Story{}
}

// knows is the row of a known episode; -1 without one.
func (e *showEpisodes) knows(who Story) int {
	return slices.IndexFunc(e.known, func(k knownEpisode) bool { return k.is(who) })
}

// said is the row of what is known of an episode of the list; -1 without one.
func (e *showEpisodes) said(r memberRow) int {
	who := r.about()
	if i := e.knows(who); i >= 0 {
		return i
	}
	return slices.IndexFunc(e.known, func(k knownEpisode) bool {
		return k.key == r.key && (!who.Known() || !k.as(who.By).Known())
	})
}

func (e *showEpisodes) choice(r memberRow) string {
	if i := e.said(r); i >= 0 {
		return e.known[i].choice
	}
	return ""
}

func (e *showEpisodes) wants(p Policy, r memberRow) bool {
	yes, _ := Monitored(p, r.member(e.choice(r)))
	return yes
}

// works reports whether there is work for the title at key: for a marked one
// the episode at its key now (About), unless another title is kept for that
// one, for any other its own. One that is still under a key which is another
// episode's, and that no comparison will move, gets none: whoever works for it
// would look for the other.
func (e *showEpisodes) works(p Policy, about Story, key core.RatingKey, marked bool, elsewhere func(Story) (bool, error)) (bool, error) {
	if marked {
		r, there := e.members[key]
		if !there || !e.wants(p, r) {
			return false, nil
		}
		kept, err := elsewhere(r.about())
		return err == nil && !kept, err
	}
	r, there := e.find(about, key)
	return there && e.wants(p, r) && (r.key == key || about.By == e.by), nil
}

// learn brings what is known up to today's list: each row to where its episode
// is, with the id the list's provider has for it, and a row for each keep with
// an id of another provider. A row without a choice goes unless it links the ids
// of an episode that is kept.
func (e *showEpisodes) learn(keeps []showKeep) []knownEpisode {
	out := slices.Clone(e.known)
	free := func(who Story) bool {
		return who.Known() && !slices.ContainsFunc(out, func(k knownEpisode) bool { return k.is(who) })
	}
	for i := range out {
		k := &out[i]
		r, there := e.members[k.key]
		switch who := k.as(e.by); {
		case !who.Known():
			if there && free(r.about()) {
				k.learn(r.about())
			}
		case there && (r.about() == who || !r.about().Known()):
		default:
			k.key = e.first[who] // or nowhere
		}
	}
	needed := make([]bool, len(out))
	for _, k := range keeps {
		if !k.about.Known() {
			continue
		}
		i := slices.IndexFunc(out, func(o knownEpisode) bool { return o.is(k.about) })
		if r, there := e.members[k.key]; i < 0 && k.about.By != e.by && !k.marked && there && r.about().Known() {
			if i = slices.IndexFunc(out, func(o knownEpisode) bool { return o.is(r.about()) }); i < 0 {
				i, out, needed = len(out), append(out, knownEpisode{key: r.key}), append(needed, false)
				out[i].learn(r.about())
			}
			out[i].learn(k.about)
		}
		if i >= 0 {
			needed[i] = true
		}
	}
	n := 0
	for i, k := range out {
		if k.choice != "" || needed[i] && k.tmdb != 0 && k.tvdb != 0 {
			out[n] = k
			n++
		}
	}
	out = out[:n]
	sortKnown(out)
	return out
}

func sortKnown(known []knownEpisode) {
	slices.SortFunc(known, func(a, b knownEpisode) int {
		return cmp.Or(cmp.Compare(a.key, b.key), cmp.Compare(a.tmdb, b.tmdb), cmp.Compare(a.tvdb, b.tvdb))
	})
}

const memberColumns = `title_key,external_id,season,episode,airs_at,dated,out`

func (s *Store) readMembers(ctx context.Context, show int64) (map[core.RatingKey]memberRow, error) {
	out := map[core.RatingKey]memberRow{}
	return out, s.each(ctx, `SELECT `+memberColumns+` FROM keep_members WHERE show_id=?`, func(rows *sql.Rows) error {
		var r memberRow
		var dated, isOut int
		err := rows.Scan(&r.key, &r.id, &r.season, &r.episode, &r.airsAt, &dated, &isOut)
		r.dated, r.out = dated != 0, isOut != 0
		out[r.key] = r
		return err
	}, show)
}

func (s *Store) readKnown(ctx context.Context, show int64) (out []knownEpisode, err error) {
	return out, s.each(ctx, `SELECT title_key,tmdb_id,tvdb_id,choice FROM keep_show_episodes WHERE show_id=? ORDER BY n`, func(rows *sql.Rows) error {
		var k knownEpisode
		err := rows.Scan(&k.key, &k.tmdb, &k.tvdb, &k.choice)
		out = append(out, k)
		return err
	}, show)
}

// readEpisodes reads a show's episodes as the last pass left them and people
// have spoken since.
func (s *Store) readEpisodes(ctx context.Context, show int64) (*showEpisodes, error) {
	members, err := s.readMembers(ctx, show)
	if err != nil {
		return nil, err
	}
	known, err := s.readKnown(ctx, show)
	return newShowEpisodes(members, known), err
}

func (s *Store) writeMembers(ctx context.Context, sh showRow, rows []memberRow) error {
	args := make([]any, 0, 8*len(rows))
	for _, r := range rows {
		args = append(args, sh.id, r.key, r.id, r.season, r.episode, r.airsAt, store.BoolInt(r.dated), store.BoolInt(r.out))
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO keep_members(show_id,`+memberColumns+`) VALUES `+values(len(rows), 8)+`
 ON CONFLICT(show_id,title_key) DO UPDATE SET external_id=excluded.external_id,season=excluded.season,episode=excluded.episode,
 airs_at=excluded.airs_at,dated=excluded.dated,out=excluded.out`, args...)
	return err
}

func (s *Store) dropMembers(ctx context.Context, sh showRow, keys []core.RatingKey) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM keep_members WHERE show_id=? AND title_key IN (`+marks(len(keys))+`)`, append([]any{sh.id}, anys(keys)...)...)
	return err
}

// writeKnown puts known in the place of what was, all in one transaction: they
// are few.
func (s *Store) writeKnown(ctx context.Context, show int64, known []knownEpisode) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_show_episodes WHERE show_id=?`, show); err != nil {
		return err
	}
	n := 0
	for part := range slices.Chunk(known, membersPage) {
		args := make([]any, 0, 6*len(part))
		for _, k := range part {
			args = append(args, show, n, k.key, k.tmdb, k.tvdb, k.choice)
			n++
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_show_episodes(show_id,n,title_key,tmdb_id,tvdb_id,choice) VALUES `+values(len(part), 6), args...); err != nil {
			return err
		}
	}
	return nil
}

// keptUnder reads, for episodes of a show, the keys in it under which titles in
// the slot are kept for them. What another show or slot keeps is not asked.
func (s *Store) keptUnder(ctx context.Context, sh showRow, members map[core.RatingKey]memberRow, episodes []Story) (map[Story][]core.RatingKey, error) {
	out := map[Story][]core.RatingKey{}
	for part := range slices.Chunk(slices.DeleteFunc(slices.Clone(episodes), func(e Story) bool { return !e.Known() }), membersPage) {
		args := []any{sh.slot}
		for _, e := range part {
			args = append(args, e.id())
		}
		if err := s.each(ctx, `SELECT b.title_key,b.story FROM keep_bindings b JOIN keep_titles k ON k.id=b.keep_id
 WHERE k.scope='title' AND k.slot=? AND b.story<>'' AND b.story IN (`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var key core.RatingKey
			var id string
			err := rows.Scan(&key, &id)
			if _, own := members[key]; own || !key.Allocated() && key.Parent().Parent() == sh.key {
				who := parseStory(id, "")
				out[who] = append(out[who], key)
			}
			return err
		}, args...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// wanted is the one question before anything is done for a title that costs
// something or lasts: when a job is claimed, renewed or finished, before a
// search, an add and a file selection, and at every bind. A title a person
// keeps is. One only shows keep is as long as one of them is kept and has work
// for it (showEpisodes.works), by its policy as it is now, not as the last pass
// left it: a stop and an edit take effect at once. A show that was kept again
// after its end has none before the pass that sees to that end, so nothing
// goes on that was begun for the one before. The shows are read without a
// lock, for they come before their episodes in the lock order.
func (s *Store) wanted(ctx context.Context, id int64) (bool, error) {
	not, err := s.unwanted(ctx, []int64{id})
	return err == nil && len(not) == 0, err
}

// unwanted are those of ids that are not wanted, in order.
func (s *Store) unwanted(ctx context.Context, ids []int64) (not []int64, err error) {
	if ok, err := s.applied(ctx, "keep", renumberStep, showPassStep); err != nil || !ok || len(ids) == 0 {
		return nil, err
	}
	type title struct {
		id     int64
		key    core.RatingKey
		about  Story
		marked bool
		show   int64
	}
	var titles []title
	for part := range slices.Chunk(ids, membersPage) {
		if err := s.each(ctx, `SELECT k.id,k.title_key,r.source,COALESCE((SELECT b.story FROM keep_bindings b WHERE b.keep_id=k.id AND b.title_key=k.title_key),''),
 EXISTS(SELECT 1 FROM keep_bindings b WHERE b.keep_id=k.id AND b.title_key=k.title_key AND `+currentRenumbered+`)
 FROM keep_reasons r JOIN keep_titles k ON k.id=r.keep_id WHERE r.keep_id IN (`+marks(len(part))+`) AND `+showOnlySQL, func(rows *sql.Rows) error {
			var t title
			var source, story string
			err := rows.Scan(&t.id, &t.key, &source, &story, &t.marked)
			t.about, t.show = parseStory(story, ""), ShowOf([]Reason{{ReasonMonitor, source}})
			titles = append(titles, t)
			return err
		}, anys(part)...); err != nil {
			return nil, err
		}
	}
	type kept struct {
		showRow
		*showEpisodes
	}
	shows, works := map[int64]kept{}, map[int64]bool{}
	for _, t := range titles {
		sh, read := shows[t.show]
		if !read {
			if sh.showRow, err = s.readShow(ctx, t.show); err != nil {
				return nil, err
			}
			if sh.kept && !sh.anew {
				if sh.showEpisodes, err = s.readEpisodes(ctx, t.show); err != nil {
					return nil, err
				}
			}
			shows[t.show] = sh
		}
		yes := false
		if sh.showEpisodes != nil {
			if yes, err = sh.works(sh.policy.Policy, t.about, t.key, t.marked, func(who Story) (bool, error) {
				under, err := s.keptUnder(ctx, sh.showRow, sh.members, []Story{who})
				return slices.ContainsFunc(under[who], func(key core.RatingKey) bool { return key != t.key }), err
			}); err != nil {
				return nil, err
			}
		}
		works[t.id] = works[t.id] || yes
	}
	for id, yes := range works {
		if !yes {
			not = append(not, id)
		}
	}
	slices.Sort(not)
	return not, nil
}

// eligible refuses a person's action on a title nothing may be done for.
func (s *Store) eligible(ctx context.Context, id int64) error {
	ok, err := s.wanted(ctx, id)
	if err == nil && !ok {
		err = ErrNotEligible
	}
	return err
}

// choose writes down what a person says of an episode: the one at key, or with
// about that one, wherever it is, also one that is not in the list any more and
// that the show still keeps. It reports the key and whether that is new;
// ErrNotFound for one the show does not know.
func (s *Store) choose(ctx context.Context, show int64, key core.RatingKey, about Story, choice string) (core.RatingKey, bool, error) {
	e, err := s.readEpisodes(ctx, show)
	if err != nil {
		return 0, false, err
	}
	r, there := e.members[key]
	i := -1
	if about.Known() && (!there || r.about() != about) {
		at, elsewhere := e.first[about]
		if r, there = e.members[at]; !elsewhere {
			keeps, err := s.readShowKeeps(ctx, show)
			if err != nil {
				return 0, false, err
			}
			n := slices.IndexFunc(keeps, func(k showKeep) bool { return k.about == about })
			if n < 0 {
				return 0, false, ErrNotFound
			}
			key, i = keeps[n].key, e.knows(about)
			if i < 0 {
				i, e.known = len(e.known), append(e.known, knownEpisode{})
				e.known[i].learn(about)
			}
		}
	}
	if i < 0 {
		if !there {
			return 0, false, ErrNotFound
		}
		key = r.key
		if i = e.said(r); i < 0 {
			i, e.known = len(e.known), append(e.known, knownEpisode{key: r.key})
			e.known[i].learn(r.about())
		}
	}
	if e.known[i].choice == choice {
		return key, false, nil
	}
	e.known[i].choice = choice
	sortKnown(e.known)
	return key, true, s.writeKnown(ctx, show, e.known)
}
