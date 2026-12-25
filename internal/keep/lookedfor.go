package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Which titles may still want a torrent (open) is asked the other way round: all that are
// kept or are about to be, but for those that are settled. What nobody thought of is open.

// settled reports a title that looks for nothing: its copy is ready, or it left its list
// and nothing wants it any more. Any other state is not, also one that comes to StateOf
// later.
func settled(s State) bool {
	return s == State{Kind: Ready} || s == State{Kind: NotHeld, Detail: LeftList}
}

// copiesSQL has what the state of a title that is ready goes by, with a row for each route.
// It decides nothing: that is StateOf's. The rows of a title follow each other.
const copiesSQL = `SELECT b.keep_id,b.title_key,b.hold_id IS NOT NULL,b.file_path,CASE WHEN ` + currentRenumbered + ` THEN 1 ELSE 0 END,
 COALESCE(r.provider_id,''),COALESCE(r.account_fp,''),COALESCE(r.status,''),COALESCE(r.selection,''),
 p.rating_key IS NOT NULL OR r.first_miss_at IS NOT NULL,
 v.key IS NOT NULL AND (h.protocol<>'usenet' AND v.crc=b.payload_crc OR h.protocol='usenet' AND EXISTS(SELECT 1 FROM vault_members m WHERE m.key=v.key AND m.file_sum=b.payload_crc))
 FROM keep_bindings b LEFT JOIN keep_holds h ON h.id=b.hold_id LEFT JOIN keep_routes r ON r.hold_id=b.hold_id
 LEFT JOIN vault_releases v ON v.key=h.vault_key AND v.kind=h.protocol AND v.dead=0 AND (h.protocol='usenet' OR v.health<>?) AND h.vault_key=CASE h.protocol WHEN 'torrent' THEN 'bt:'||h.content_key ELSE h.content_key END
 LEFT JOIN resolver_pins p ON p.rating_key=b.title_key AND p.fallback=0
 ORDER BY b.keep_id,b.title_key`

// beginsSQL has the titles that are open whatever is held of them, by what is not settled:
// one with a job at work, unless that looks for a better copy and has chosen none; a show
// that was not listed yet or is about to be looked at (its look is put off by ShowRetry
// when it fails); a title without its row; and what a list wants, unless it is known that
// nothing is begun for it now, or that it is kept.
var beginsSQL = `SELECT title_key FROM keep_jobs j WHERE status NOT IN ('done','failed','cancelled')
  AND (kind<>'` + string(JobUpgrade) + `' OR resume_release<>'' OR EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.keep_id=j.keep_id AND d.title_key=j.title_key))
 UNION SELECT title_key FROM keep_titles k WHERE scope='show' AND (order_by='' OR look_at IS NULL OR look_at<=?) AND NOT ` + restsSQL("k.id") + `
 UNION SELECT title_key FROM keep_titles k WHERE scope<>'show' AND NOT EXISTS(SELECT 1 FROM keep_bindings b WHERE b.keep_id=k.id)
 UNION SELECT title_key FROM keep_list_titles WHERE state NOT IN ('` + strings.Join([]string{string(ListBeyond), string(ListKept), string(ListLeaving), string(ListLeft), string(ListStopped), string(ListBefore)}, `','`) + `')`

// openTitles adds the films and the shows of the titles that are not settled to out.
// configured is Evidence.Configured.
func (s *Store) openTitles(ctx context.Context, configured map[string]string, out map[core.RatingKey]bool) error {
	e := Evidence{Configured: configured}
	accounts, err := s.accountsNow(ctx, e, ``)
	if err != nil {
		return err
	}
	rests := map[int64]bool{}
	if left, err := s.readIDs(ctx, `SELECT DISTINCT keep_id FROM keep_reasons WHERE reason='`+ReasonLeft+`' AND `+restsSQL("keep_reasons.keep_id")); err != nil {
		return err
	} else {
		for _, id := range left {
			rests[id] = true
		}
	}
	var keep, doubt int64
	var key core.RatingKey
	var in Input
	var ask []int64
	decide := func() {
		if key == 0 {
			return
		}
		switch ok := settled(StateOf(in)); {
		case !ok:
			out[rootOf(key)] = true
		case doubt != 0:
			ask = append(ask, keep)
		}
	}
	err = s.each(ctx, copiesSQL, func(rows *sql.Rows) error {
		var id, renumbered int64
		var title core.RatingKey
		var bound, unsure, payload bool
		var file, selection, provider, account, status string
		if err := rows.Scan(&id, &title, &bound, &file, &renumbered, &provider, &account, &status, &selection, &unsure, &payload); err != nil {
			return err
		}
		if id != keep || title != key {
			decide()
			keep, key, doubt = id, title, 0
			in = Input{Bound: bound, Payload: payload, Renumbered: renumbered != 0, Rests: rests[id]}
		}
		if unsure {
			doubt = id // a strict pin, or an article that was missing: more is read of it below
		}
		if !(Route{ProviderID: provider, AccountFP: account}).onAccount(accounts) {
			return nil
		}
		covers := selection == `{"all":true}` && file != ""
		if !covers {
			var of Selection
			if err := json.Unmarshal([]byte(selection), &of); err != nil {
				return fmt.Errorf("keep: a selection of files is unreadable: %w", err)
			}
			covers = of.Covers(file)
		}
		in.Routes = append(in.Routes, FileRoute{Status: RouteStatus(status), Covers: covers})
		return nil
	}, vault.HealthDead)
	if err != nil {
		return err
	}
	decide()
	for part := range slices.Chunk(slices.Compact(ask), 200) {
		rows, _, err := s.readRows(ctx, e, ` WHERE b.keep_id IN (`+marks(len(part))+`)`, anys(part)...)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if !settled(row.State) {
				out[rootOf(row.TitleKey)] = true
			}
		}
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	return s.each(ctx, beginsSQL, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		out[rootOf(key)] = true
		return err
	}, ms(now.Add(ShowRetry)))
}

// lookedForAnew is how long the names of the titles serve a question about many items.
// One about a single item, as the last before a delete, takes those of the one before it
// and reads only what is new: to read all can take seconds.
const lookedForAnew = 10 * time.Minute

// LookedFor tells by an item's name whether it may be of a title that is not settled, or
// is being imported. What Keep wrote down of torrents can lack one that such a title would
// take: an account did not answer, a note gave way to another, an older server wrote less.
// An account clean-up leaves what may be of such a title alone
// (releaseparse.TitleNames).
type LookedFor struct {
	Store *Store
	// Configured is Evidence.Configured, as it is now.
	Configured func() map[string]string
	// Titles are the names of the titles, each under the key that was asked for. One that
	// is left out is not known, and has none.
	Titles func(context.Context, []core.RatingKey) ([]core.Title, error)
	// Anime and Load are those of Feeds, but Anime can go by names that are out of date.
	Anime func(*core.Title) ([]string, bool)
	Load  func(*core.Title)
	// NameKey is what the names of one torrent agree in: debrid.KeepNameKey.
	NameKey func(string) string

	mu      sync.Mutex
	at      time.Time // when the names were read first
	names   releaseparse.TitleNames
	titles  map[core.RatingKey][]string // what is in names
	imports map[int64]*anImport         // by the row
}

// anImport is what a row of an import names. It is kept as numbers: a server's files can
// be hundreds of thousands. Two that share one by chance keep an item.
type anImport struct {
	stamp    string   // of the row: its record is written anew only with another
	title    string   // the other server's name of the title
	names    []uint64 // NameKey of what the torrents of its copies can be called
	torrents []uint64
}

var importSeed = maphash.MakeSeed()

// LookedForItems is what LookedFor says of some items.
type LookedForItems struct {
	Looking  []bool // by the name
	Imported []bool // an import names the torrent
	// Unread: the names of an anime among the titles are not known, so that any item can
	// be of it. They are being loaded.
	Unread bool
}

// Of answers for items by their torrents and names, in the same order.
func (l *LookedFor) Of(ctx context.Context, torrents, items []string) (out LookedForItems, err error) {
	out = LookedForItems{Looking: make([]bool, len(items)), Imported: make([]bool, len(items))}
	l.mu.Lock()
	defer l.mu.Unlock()
	now, many := time.Now(), len(items) != 1
	if l.titles == nil || many && now.Sub(l.at) >= lookedForAnew {
		l.at, l.names, l.titles, l.imports = now, releaseparse.TitleNames{}, map[core.RatingKey][]string{}, nil
	}
	open := map[core.RatingKey]bool{}
	fewer, err := l.imported(ctx, open, torrents, items, &out)
	if err != nil {
		return out, err
	}
	// After that: an import that is done with a title leaves it kept.
	if err := l.Store.openTitles(ctx, l.Configured(), open); err != nil {
		return out, err
	}
	for key := range l.titles {
		fewer = fewer || !open[key]
	}
	if fewer && many { // a single item can go by the names of a title too many
		l.names = releaseparse.TitleNames{}
		for key, names := range l.titles {
			if open[key] {
				l.names.Add(names...)
			} else {
				delete(l.titles, key)
			}
		}
		for _, i := range l.imports {
			l.names.Add(i.title)
		}
	}
	var ask []core.RatingKey
	for _, key := range sortedKeys(open) {
		if _, have := l.titles[key]; !have && key != 0 { // 0: an import that does not know which title it is
			ask = append(ask, key)
		}
	}
	if len(ask) > 0 {
		titles, err := l.Titles(ctx, ask)
		if err != nil {
			return out, err
		}
		for _, key := range ask {
			l.titles[key] = nil
		}
		feeds := &Feeds{Anime: l.Anime}
		for _, t := range titles {
			names, known := feeds.names(&t)
			l.names.Add(names...)
			if l.titles[t.Key] = names; !known {
				out.Unread = true
				delete(l.titles, t.Key) // it is asked for again
				l.Load(&t)
			}
		}
	}
	for i, name := range items {
		out.Looking[i] = out.Looking[i] || len(open) > 0 && (releaseparse.SaysNoTitle(name) || l.names.MayName(name))
	}
	return out, ctx.Err()
}

func sortedKeys[V any](of map[core.RatingKey]V) []core.RatingKey {
	keys := make([]core.RatingKey, 0, len(of))
	for key := range of {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// imported adds the titles that an import has not done with to open, and says which of the
// items an import names, by the torrents and files of its copies. What an import still reads or
// looks for by name is not among them: there is no clean-up meanwhile (Importing). A record
// is read once. fewer: one that was there is not any more, or says something else.
func (l *LookedFor) imported(ctx context.Context, open map[core.RatingKey]bool, torrents, items []string, out *LookedForItems) (fewer bool, err error) {
	var unread []int64
	have, same := map[int64]*anImport{}, 0
	if err = l.Store.each(ctx, `SELECT id,title_key,step,tries,after_at FROM keep_imports ORDER BY id`, func(rows *sql.Rows) error {
		var id, step, tries, after int64
		var key core.RatingKey
		if err := rows.Scan(&id, &key, &step, &tries, &after); err != nil {
			return err
		}
		if step == ImportMissing {
			open[rootOf(key)] = true
		}
		stamp := fmt.Sprint(step, tries, after)
		if have[id] = l.imports[id]; have[id] == nil || have[id].stamp != stamp {
			have[id], unread = &anImport{stamp: stamp}, append(unread, id)
		} else {
			same++
		}
		return nil
	}); err != nil {
		return false, err
	}
	for part := range slices.Chunk(unread, 200) {
		if err := l.Store.each(ctx, `SELECT id,step,detail FROM keep_imports WHERE id IN (`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var id, step int64
			var detail sql.RawBytes
			if err := rows.Scan(&id, &step, &detail); err != nil {
				return err
			}
			return have[id].read(detail, step == ImportMissing, l.NameKey)
		}, anys(part)...); err != nil {
			return false, err
		}
		for _, id := range part {
			l.names.Add(have[id].title)
		}
	}
	fewer, l.imports = same < len(l.imports), have
	if len(have) == 0 {
		return fewer, nil
	}
	asked := map[uint64][]int{}
	for i := range items {
		if name := l.NameKey(items[i]); name != "" {
			at := maphash.String(importSeed, "n"+name)
			asked[at] = append(asked[at], i)
		}
		if torrent := strings.ToLower(torrents[i]); torrent != "" {
			at := maphash.String(importSeed, "t"+torrent)
			asked[at] = append(asked[at], i)
		}
	}
	for _, i := range have {
		for _, name := range i.names {
			for _, at := range asked[name] {
				out.Looking[at] = true
			}
		}
		for _, torrent := range i.torrents {
			for _, at := range asked[torrent] {
				out.Imported[at] = true
			}
		}
	}
	return fewer, nil
}

// read takes in the record of an import's row. The names of one that nothing was found of
// count (named); of any other the torrents do.
func (i *anImport) read(detail []byte, named bool, nameKey func(string) string) error {
	for _, torrent := range reTorrent.FindAllString(string(detail), -1) {
		i.torrents = append(i.torrents, maphash.String(importSeed, "t"+strings.ToLower(torrent)))
	}
	if !named {
		return nil
	}
	var t struct {
		Name   string       `json:"name"`
		Copies []ImportCopy `json:"copies"`
	}
	if err := json.Unmarshal(detail, &t); err != nil {
		return fmt.Errorf("keep: the record of an import is unreadable: %w", err)
	}
	i.title = t.Name
	for _, c := range t.Copies {
		for _, name := range append([]string{c.Name}, c.names()...) {
			if name = nameKey(name); name != "" {
				i.names = append(i.names, maphash.String(importSeed, "n"+name))
			}
		}
	}
	return nil
}

// names are what a torrent with the copy's file can be called: the file, and its own
// folder. What is above that is of the server.
func (c ImportCopy) names() (out []string) {
	for _, from := range c.From {
		for n, name := range PathNames(from) {
			if out = append(out, name); n > 0 && !partFolder(name) {
				break
			}
		}
	}
	return out
}

// partFolder reports a folder inside a release: a season's, a disc's or one without a name.
func partFolder(name string) bool {
	switch strings.ToLower(name) {
	case "bdmv", "stream", "video_ts", "extras", "featurettes", "specials", "subs":
		return true
	}
	return len(name) < 24 && releaseparse.SaysNoTitle(name) // to read a release's name takes long
}

// PathNames are what a torrent can be called whose file is at p: the file itself, or any
// folder above it.
func PathNames(p string) (out []string) {
	for _, name := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if name = strings.TrimSpace(name); name != "" && !strings.HasSuffix(name, ":") {
			out = append(out, name)
		}
	}
	slices.Reverse(out)
	return out
}
