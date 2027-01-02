package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/liveevents"
	"github.com/braedonsaunders/ether/internal/perfharness"
)

const (
	routeSweepKeptStride   = 100       // one film in so many is kept, the same share at each size
	routeSweepKeptPart     = 50        // which of them: none of the pinned probes
	routeSweepKeptID       = 1_000_000 // first id of what is stored in bulk, above what the service stores itself
	routeSweepKeptAskers   = 6
	routeSweepKeptRequests = 60 // half of them answered, more than a page of either
	routeSweepKeptListed   = 60 // titles of the kept collection, at each size
	routeSweepKeptProfile  = "HD"
)

// seedRouteSweepKept keeps what a household that uses Keep has: films in every state, a
// show with one of its episodes kept by itself and searched for, a film with its reviewed
// releases, a collection that is kept as a list, and what people asked for, open and
// answered. It returns the request of each registered read, and those the console makes
// beside them. All goes the way a person's press does, but for the films, which are many.
func seedRouteSweepKept(ctx context.Context, a *App, viewers []perfharness.Viewer) (map[perfharness.MatrixRouteKey]perfharness.Step, []perfharness.Step, error) {
	service := a.keptService()
	if service == nil {
		return nil, nil, errors.New("Keep is not built")
	}
	svc, owner := *service, keep.Principal{ID: viewers[0].ID, Owner: true}
	svc.ProfileFor = func(context.Context, int64, core.RatingKey) (string, error) { return routeSweepKeptProfile, nil }
	svc.KnownProfile, svc.RequestsKnown = nil, nil
	svc.CatalogTitle = a.catalog.CachedTitle
	svc.MaySee = func(context.Context, int64, core.RatingKey) (bool, error) { return true, nil }
	svc.ListNeeds = func(context.Context) ([]keep.ListNeed, error) { return nil, nil }
	svc.HeldOn = func(context.Context) (map[string][]keep.Place, bool) { return nil, true }
	found := func(name string) core.KeepReview {
		release := func(n int, quality string) core.Release {
			return core.Release{ID: fmt.Sprintf("sweep-%d", n), IndexerID: "sweep", Indexer: "Sweep sources", Name: name + quality,
				Size: int64(n+1) << 30, PubDate: perfGateNow().Add(-time.Duration(n) * time.Hour), Protocol: core.ProtocolTorrent,
				InfoHash: fmt.Sprintf("%040x", n+1), Info: core.ReleaseInfo{Height: 1080, Source: "web", VideoCodec: "h264", Languages: []string{"en"}}}
		}
		out := core.KeepReview{IndexerRows: 40, Ranked: true}
		for n := range 20 {
			out.Eligible = append(out.Eligible, release(n, ".1080p.WEB.H264-GRP"+strconv.Itoa(n)))
			out.Steps = append(out.Steps, 20-n)
			out.RuledOut = append(out.RuledOut, core.KeepRuledOut{Release: release(20+n, ".480p.WEB.H264-GRP"+strconv.Itoa(n)), Reason: core.KeepResolutionBelow})
		}
		return out
	}
	svc.Review = func(context.Context, *core.Title, string) (core.KeepReview, error) {
		return found("Aaa.Sweep.Feature.2020"), nil
	}
	svc.ReviewSeason = func(_ context.Context, episodes []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
		for range episodes {
			if err := use(core.KeepSeasonReview{KeepReview: found("Sweep.Series.S01")}); err != nil {
				return err
			}
		}
		return nil
	}

	film, show, episode := core.MovieKey(perfharness.SweepAnchorMovie), core.ShowKey(routeSweepUnwatchedShow), core.EpisodeKey(routeSweepUnwatchedShow, 1, 1)
	if _, err := svc.Keep(ctx, owner, film); err != nil {
		return nil, nil, fmt.Errorf("keeping the anchor film: %w", err)
	}
	if _, err := svc.SearchCandidates(ctx, owner, film); err != nil {
		return nil, nil, fmt.Errorf("reviewing the anchor film: %w", err)
	}
	pressed, err := svc.PressShow(ctx, owner, show, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("keeping a show: %w", err)
	}
	for passes := 0; ; passes++ {
		_, done, err := svc.Store.ReconcileShow(ctx, pressed.ID, a.catalog.StoredEpisodeList, 100)
		if err != nil || passes == 100 {
			return nil, nil, fmt.Errorf("passing over the kept show: %w", cmp.Or(err, errors.New("it does not end")))
		}
		if done {
			break
		}
	}
	if _, err := svc.Keep(ctx, owner, episode); err != nil {
		return nil, nil, fmt.Errorf("keeping an episode: %w", err)
	}
	if _, err := svc.SearchSeason(ctx, owner, episode); err != nil {
		return nil, nil, fmt.Errorf("searching the season: %w", err)
	}
	if err := seedRouteSweepRequests(ctx, a, svc, owner, viewers[1].ID); err != nil {
		return nil, nil, err
	}
	if err := seedRouteSweepKeptFilms(ctx, a); err != nil {
		return nil, nil, err
	}
	for cursor, done := "", false; !done; {
		if cursor, done, err = svc.Store.CheckNeeds(ctx, cursor); err != nil {
			return nil, nil, fmt.Errorf("reading which kept films need somebody: %w", err)
		}
	}
	source, list, err := seedRouteSweepKeptList(ctx, a, svc, owner)
	if err != nil {
		return nil, nil, err
	}
	if err := indexRouteSweepKept(ctx, a); err != nil {
		return nil, nil, err
	}

	// has accepts an answer whose list of that name has something in it.
	has := func(names ...string) func([]byte) bool {
		return func(body []byte) bool {
			var answer map[string]json.RawMessage
			if json.Unmarshal(body, &answer) != nil {
				return false
			}
			for _, name := range names {
				var rows []json.RawMessage
				if json.Unmarshal(answer[name], &rows) != nil || len(rows) == 0 {
					return false
				}
			}
			return true
		}
	}
	read := func(path string, accept func([]byte) bool) perfharness.Step {
		return perfharness.Step{Path: path, Class: "static", ExpectedStatus: http.StatusOK, Accept: accept}
	}
	reads := map[perfharness.MatrixRouteKey]perfharness.Step{}
	for pattern, step := range map[string]perfharness.Step{
		"/kept":                         read("/kept?page=1&limit=50", has("keeps")),
		"/kept/{key}":                   read("/kept/"+film.String()+"?details=1", has("keeps", "history")),
		"/kept/{key}/preview":           read("/kept/"+show.String()+"/preview?limit=50", has("seasons", "episodes")),
		"/kept/{key}/candidates":        read("/kept/"+film.String()+"/candidates", has("eligible", "ruledOut")),
		"/kept/{key}/season-candidates": read("/kept/"+episode.String()+"/season-candidates", has("eligible", "ruledOut")),
		"/kept/profiles":                read("/kept/profiles", has("profiles")),
		"/kept-lists":                   read("/kept-lists", has("lists")),
		"/kept-lists/{id}/titles":       read("/kept-lists/"+list+"/titles?state=kept&limit=50", has("titles")),
		"/kept-requests":                read("/kept-requests?state=open&limit=24", has("requests")),
		"/me/requests":                  read("/me/requests", has("requests")),
	} {
		reads[perfharness.MatrixRouteKey{Surface: "console", Method: http.MethodGet, Pattern: "/ether/api" + pattern}] = step
	}
	var others []perfharness.Step
	for _, r := range []struct{ path, has string }{
		{"/kept/" + show.String() + "?details=1", "keeps"},
		{"/kept/" + episode.String(), "keeps"},
		{"/kept?limit=50", "keeps"},
		{"/kept?attention=1&limit=50", "keeps"},
		{"/kept?page=3&limit=50&details=1", "keeps"},
		{"/kept?page=1&q=sweep&sort=title", "keeps"},
		{"/kept?page=1&status=problem&sort=quality&dir=desc", "keeps"},
		{"/kept?page=1&sort=account", "keeps"},
		{"/kept-lists?source=" + source, "lists"},
		{"/kept-lists/" + list + "/titles?state=waiting&limit=50", "titles"},
		{"/kept-requests?state=answered&limit=24", "requests"},
	} {
		step := read(r.path, has(r.has))
		step.Name = strings.ReplaceAll(r.path, source, "{collection}")
		others = append(others, step)
	}
	return reads, others, nil
}

// seedRouteSweepRequests has people ask for films. The last of them are answered, some
// with yes. One of them is portal, whose own page is measured.
func seedRouteSweepRequests(ctx context.Context, a *App, svc keep.Service, owner keep.Principal, portal int64) error {
	household, err := a.users.Users(ctx)
	if err != nil {
		return err
	}
	people := []int64{portal}
	for _, u := range household {
		if len(people) < routeSweepKeptAskers && u.ID != portal {
			people = append(people, u.ID)
		}
	}
	if len(people) < routeSweepKeptAskers {
		return fmt.Errorf("the sweep has %d people, too few to ask for what is kept", len(people))
	}
	first := int64(perfharness.SweepAnchorMovie + 200)
	for n := range int64(routeSweepKeptRequests) {
		// Half are answered before the others are asked for: a person has only so many open.
		who, open := people[n%routeSweepKeptAskers], n >= routeSweepKeptRequests/2
		key := core.MovieKey(first + n*3)
		if err := svc.Ask(ctx, who, key, keep.Asked{Via: "sweep"}); err != nil {
			return fmt.Errorf("asking for %s: %w", key, err)
		}
		if open {
			continue
		}
		var id, revision int64
		if err := a.db.QueryRowContext(ctx, `SELECT id,revision FROM keep_requests WHERE title_key=?`, int64(key)).Scan(&id, &revision); err != nil {
			return err
		}
		answer := keep.RequestAnswer{Revision: revision, Yes: n%5 == 0}
		if !answer.Yes {
			answer.Word = "Not this one"
		}
		if err := svc.AnswerRequest(ctx, owner, id, answer); err != nil {
			return fmt.Errorf("answering for %s: %w", key, err)
		}
	}
	return nil
}

// seedRouteSweepKeptFilms keeps one film in routeSweepKeptStride straight into the tables.
// Of ten, six have their copy, two a job that waits, one has lost it and one a job that failed.
func seedRouteSweepKeptFilms(ctx context.Context, a *App) error {
	films := fmt.Sprintf(`WITH n(i,k) AS (SELECT %d+ROW_NUMBER() OVER (ORDER BY key),key FROM catalog_titles
 WHERE type='movie' AND tmdb_id%%%d=%d AND NOT EXISTS(SELECT 1 FROM keep_titles t WHERE t.title_key=catalog_titles.key)) `,
		routeSweepKeptID, routeSweepKeptStride, routeSweepKeptPart)
	kept := fmt.Sprintf(`WITH n(i,k) AS (SELECT id,title_key FROM keep_titles WHERE id>=%d) `, routeSweepKeptID)
	hash := `'0123456789abcdef0123456789abcdef'||CAST(10000000+i AS TEXT)`
	name := `'Film.'||CAST(i AS TEXT)||CASE i%3 WHEN 0 THEN '.2020.1080p.WEB-DL.H264-GRP' WHEN 1 THEN '.2020.2160p.BluRay.HDR10.H265-GRP' ELSE '.2020.720p.HDTV.H264-GRP' END`
	job := `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,batch,kind,status,outcome,created_at,updated_at) SELECT i,k,1,1,`
	for _, query := range []string{
		films + `INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) SELECT i,k,'` + routeSweepKeptProfile + `',i%977,0 FROM n`,
		kept + `INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT i,'owner','1',0 FROM n`,
		kept + `INSERT INTO keep_holds(id,release_id,size,selections,protocol,content_key,vault_key,name,created_at) SELECT i,'rel',4000000000+i*7919%100003,'[{"paths":["film.mkv"]}]','torrent',` + hash + `,'bt:'||` + hash + `,` + name + `,0 FROM n`,
		kept + `INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info) SELECT 'bt:'||` + hash + `,'torrent','n','t',0,0,0,0,0,0,'',0,0,7,'','',0,0,0,'','{}' FROM n`,
		kept + `INSERT INTO keep_bindings(keep_id,title_key,hold_id,file_path,file_size,bound_by,release_id,payload_crc) SELECT i,k,i,'film.mkv',4000000000,'match','rel',7 FROM n`,
		kept + `INSERT INTO keep_routes(hold_id,provider_id,account_fp,selection,item_id,origin,status,updated_at) SELECT i,'sweep','sweep','{"paths":["film.mkv"]}','item'||CAST(i AS TEXT),'added',CASE WHEN i%10 IN (6,7,8,9) THEN 'gone' ELSE 'present' END,0 FROM n`,
		kept + job + `'old','add','done','',0,0 FROM n,(SELECT 1 AS j UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5) old`,
		kept + job + `'now','add','waiting','waiting',0,0 FROM n WHERE i%10 IN (6,7)`,
		kept + job + `'now','add','failed','exhausted',0,0 FROM n WHERE i%10=8`,
	} {
		if _, err := a.db.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("keeping films: %w: %.120s", err, query[strings.Index(query, "INSERT"):])
		}
	}
	return nil
}

// seedRouteSweepKeptList keeps a collection of films as a list. Half of them are kept
// already, the others wait.
func seedRouteSweepKeptList(ctx context.Context, a *App, svc keep.Service, owner keep.Principal) (source, id string, err error) {
	keys := func(query string) (out []string, err error) {
		rows, err := a.db.QueryContext(ctx, query, routeSweepKeptListed/2)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var key core.RatingKey
			if err := rows.Scan(&key); err != nil {
				return nil, err
			}
			out = append(out, key.String())
		}
		return out, rows.Err()
	}
	kept, err := keys(fmt.Sprintf(`SELECT title_key FROM keep_titles WHERE id>=%d ORDER BY title_key LIMIT ?`, routeSweepKeptID))
	if err != nil {
		return "", "", err
	}
	waiting, err := keys(fmt.Sprintf(`SELECT key FROM catalog_titles WHERE type='movie' AND tmdb_id%%%d=%d ORDER BY key LIMIT ?`, routeSweepKeptStride, routeSweepKeptPart+1))
	if err != nil {
		return "", "", err
	}
	made, err := a.collections.CreateSpec(ctx, core.CollectionSpec{Name: "Sweep kept films", MediaType: "movie", Match: "all", Sort: "source", Refresh: "daily",
		Sources: []core.CollectionSource{{Kind: "titles", Keys: slices.Concat(kept, waiting)}}})
	if err != nil {
		return "", "", fmt.Errorf("making the kept collection: %w", err)
	}
	source = keptCollection + made.ID
	l, err := svc.SwitchOnList(ctx, owner, keep.ListChoice{Source: source})
	if err != nil {
		return "", "", fmt.Errorf("keeping a collection: %w", err)
	}
	for _, query := range []string{
		`UPDATE keep_list_titles SET state='kept' WHERE list_id=? AND title_key IN (SELECT title_key FROM keep_titles)`,
		`INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT k.id,'list',CAST(t.list_id AS TEXT),0 FROM keep_list_titles t JOIN keep_titles k ON k.title_key=t.title_key WHERE t.list_id=? AND t.state='kept' ON CONFLICT DO NOTHING`,
	} {
		if _, err := a.db.ExecContext(ctx, query, l.ID); err != nil {
			return "", "", err
		}
	}
	return source, strconv.FormatInt(l.ID, 10), nil
}

// indexRouteSweepKept runs the server's own reader until it has written the index that
// the kept list is searched and sorted by.
func indexRouteSweepKept(ctx context.Context, a *App) error {
	if _, err := a.db.ExecContext(ctx, `UPDATE keep_list_reads SET asked=asked+1`); err != nil {
		return err
	}
	run := a.keptRecord()
	if run == nil {
		return errors.New("the kept list has no reader")
	}
	reading, stop := context.WithTimeout(ctx, routeSweepHangTimeout)
	ended := make(chan struct{})
	go func() { defer close(ended); run(reading) }()
	defer func() { stop(); <-ended }()
	for {
		var asked, done int64
		if err := a.db.QueryRowContext(reading, `SELECT asked,done FROM keep_list_reads WHERE id=1`).Scan(&asked, &done); err != nil {
			return fmt.Errorf("indexing what is kept: %w", err)
		}
		if done >= asked {
			return nil
		}
		select {
		case <-reading.Done():
			return fmt.Errorf("indexing what is kept: %w", reading.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// routeSweepEvent is the sports fixture's event that is still to come.
const routeSweepEvent = "community.example.matrixsports:sports:coming"

func routeSweepEventReads() map[perfharness.MatrixRouteKey]perfharness.Step {
	return map[perfharness.MatrixRouteKey]perfharness.Step{
		{Surface: "plex", Method: http.MethodGet, Pattern: "/library/events/art/{key}/{stamp}"}: {
			Path: "/library/events/art/" + frontend.UpcomingEventKey(routeSweepEvent) + "/1", Class: "static", ExpectedStatus: http.StatusOK,
			Accept: func(body []byte) bool { return strings.HasPrefix(http.DetectContentType(body), "image/") },
		},
	}
}

// readRouteSweepSchedule reads the coming events, as a server that has shown them has.
// A picture of one is served from what is stored alone.
func readRouteSweepSchedule(ctx context.Context, hub *liveevents.Hub) error {
	for {
		if _, pending := hub.Schedule(ctx, 1); !pending {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("reading the fixture's coming events: %w", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	if _, listed := hub.ScheduledEvent(ctx, routeSweepEvent); !listed {
		return errors.New("the fixture's coming event is not on the schedule")
	}
	return nil
}
