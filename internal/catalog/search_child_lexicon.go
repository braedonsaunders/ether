package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
)

type childSearchLexicon struct {
	titles []childSearchTitle
	grams  map[string][]uint32
}

type childSearchTitle struct {
	key                      core.RatingKey
	kind                     core.MediaType
	title, original, english string
	aliases                  []string
	year, votes              int
	popularity               float64
}

// loadChildSearchLexicon keeps only the fields read by child relevance. Its
// batches release the catalogue reader between key ranges.
func (c *Catalog) loadChildSearchLexicon(ctx context.Context) (*childSearchLexicon, error) {
	ix := &childSearchLexicon{grams: make(map[string][]uint32)}
	last := core.SeasonKey(0, 0) - 1
	for {
		var end core.RatingKey
		err := c.db.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE key>?
			ORDER BY key LIMIT 1 OFFSET ?`, last, mirrorSnapshotChunk-1).Scan(&end)
		done := errors.Is(err, sql.ErrNoRows)
		if done {
			end = core.RatingKey(1<<53 - 1)
		} else if err != nil {
			return nil, err
		}

		err = c.readChildSearchLexiconBatch(ctx, ix, last, end)
		if err != nil || done {
			return ix, err
		}
		last = end
		if !schedule.Wait(ctx, time.Now, 5*time.Millisecond) {
			return nil, ctx.Err()
		}
	}
}

func (c *Catalog) readChildSearchLexiconBatch(ctx context.Context, ix *childSearchLexicon, last, end core.RatingKey) error {
	rows, err := store.QueryRead(ctx, c.db, `
		SELECT t.key,t.type,t.title,t.original_title,t.english_title,t.year,t.popularity,t.vote_count,COALESCE(a.title,'')
		FROM catalog_titles t LEFT JOIN catalog_alt_titles a ON a.key=t.key
		WHERE t.key>? AND t.key<=? AND t.type IN ('season','episode') AND t.adult=0 AND `+searchWithoutAlias("t.key")+`
		ORDER BY t.key`, last, end)
	if err != nil {
		return err
	}
	defer rows.Close()

	first := len(ix.titles)
	for rows.Next() {
		var title childSearchTitle
		var alias string
		if err := rows.Scan(&title.key, &title.kind, &title.title, &title.original, &title.english,
			&title.year, &title.popularity, &title.votes, &alias); err != nil {
			return err
		}
		n := len(ix.titles)
		if n == first || ix.titles[n-1].key != title.key {
			ix.titles = append(ix.titles, title)
			n++
		}
		if alias != "" {
			ix.titles[n-1].aliases = append(ix.titles[n-1].aliases, alias)
		}
	}
	for i := first; i < len(ix.titles); i++ {
		t := &ix.titles[i]
		names := append([]string{t.title, t.original, t.english}, t.aliases...)
		for _, name := range names {
			lower := strings.ToLower(name)
			for j := 0; j+3 <= len(lower); j++ {
				gram := lower[j : j+3]
				post := ix.grams[gram]
				if len(post) == 0 {
					ix.grams[strings.Clone(gram)] = []uint32{uint32(i)}
				} else if post[len(post)-1] != uint32(i) {
					ix.grams[gram] = append(post, uint32(i))
				}
			}
		}
	}
	return rows.Err()
}

func (ix *childSearchLexicon) search(query string, types []core.MediaType, namedRoot bool, head []core.RatingKey, bounded bool) []core.TitleSearchKey {
	sq := parseSearchQuery(query)
	matchName := TitleNameMatcher(query)
	seen := make(map[core.RatingKey]bool)
	var out []core.TitleSearchKey
	named := namedRoot
	add := func(needle string, namesOnly bool) {
		needle = strings.ToLower(needle)
		var post []uint32
		if bounded {
			post = make([]uint32, 0, len(head))
			for _, key := range head {
				if at, ok := slices.BinarySearchFunc(ix.titles, key, func(title childSearchTitle, key core.RatingKey) int {
					return cmp.Compare(title.key, key)
				}); ok {
					post = append(post, uint32(at))
				}
			}
		} else {
			if len(needle) < 3 {
				return
			}
			post = ix.grams[needle[:3]]
			for i := 1; i+3 <= len(needle); i++ {
				if other := ix.grams[needle[i:i+3]]; len(other) < len(post) {
					post = other
				}
			}
		}
		for _, at := range post {
			t := &ix.titles[at]
			if seen[t.key] || !slices.Contains(types, t.kind) {
				continue
			}
			contains := func(name string) bool {
				return strings.Contains(strings.ToLower(name), needle)
			}
			if !contains(t.title) && !contains(t.original) && !contains(t.english) && !slices.ContainsFunc(t.aliases, contains) {
				continue
			}
			lexeme := core.Title{
				Title: t.title, OriginalTitle: t.original, EnglishTitle: t.english, AlternativeTitles: t.aliases,
				Year: t.year, VoteCount: t.votes, Popularity: t.popularity,
			}
			rank := matchName(lexeme)
			if namesOnly && rank == UnmatchedTitleName {
				continue
			}
			named = named || rank != UnmatchedTitleName
			score := scoreSearchText(sq, &lexeme)
			if rank == UnmatchedTitleName {
				score *= searchChildDiscount
			}
			out = append(out, core.TitleSearchKey{Key: t.key, Score: score, NameRank: rank})
			seen[t.key] = true
		}
	}
	add(query, false)
	if !named && !bounded {
		for _, anchor := range childSearchAnchors(sq.words) {
			add(anchor, true)
		}
	}
	return out
}

// WarmChildSearch publishes a separate lexicon for protocols that search for
// episodes globally. Its build does not delay the movie/show snapshot.
func (c *Catalog) WarmChildSearch() {
	c.requestChildSearch()
}

func (c *Catalog) requestChildSearch() <-chan struct{} {
	st := &c.searchIx
	now, gen := c.now(), c.writeGen.Load()
	st.mu.Lock()
	defer st.mu.Unlock()
	stale := st.children.Load() == nil || gen != st.childrenGen && now.Sub(st.childrenAt) >= searchIndexRefresh
	if !stale || st.childrenBuild != nil || now.Before(st.childrenNext) || !c.beginBackground() {
		return st.childrenBuild
	}
	done := make(chan struct{})
	st.childrenBuild = done
	go func() {
		defer c.background.Done()
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), searchIndexBuildTimeout)
		defer cancel()
		ix, err := c.loadChildSearchLexicon(ctx)
		st.mu.Lock()
		defer st.mu.Unlock()
		st.childrenBuild = nil
		if err != nil {
			st.childrenNext = c.now().Add(searchIndexRetry)
			c.log.Warn("catalog: build child search index", "err", err)
			return
		}
		st.children.Store(ix)
		st.childrenGen, st.childrenAt = gen, c.now()
	}()
	return done
}
