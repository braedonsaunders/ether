package catalog

import "github.com/braedonsaunders/ether/internal/core"

// titleIDMatch narrows a library list to the title a typed provider ID or
// link names, in the forms search accepts (parseSearchTitleID). ok is false
// when query is ordinary text. It reads stored titles only: a list shows what
// the library holds, so an ID never fetches anything here.
func (c *Catalog) titleIDMatch(alias, query string) (cond string, args []any, ok bool) {
	id := parseSearchTitleID(query)
	if id.personTMDB != 0 {
		return alias + "key IN (SELECT key FROM catalog_credits WHERE person_tmdb=?)", []any{id.personTMDB}, true
	}
	if id.personIMDB != "" {
		return alias + `key IN (SELECT cr.key FROM catalog_people p JOIN catalog_credits cr ON cr.person_tmdb=p.person_tmdb
			WHERE p.imdb=? AND p.imdb<>'')`, []any{id.personIMDB}, true
	}
	if id.animeID != 0 {
		// An unknown or ambiguous anime ID matches nothing, as in search.
		const none = "1=0"
		lookup := c.animeTitleIDs.Load()
		if lookup == nil {
			return none, nil, true
		}
		ids, typ, found := (*lookup)(id.anime, id.animeID)
		if !found {
			return none, nil, true
		}
		id = searchTitleID{imdb: ids.IMDB, tmdb: ids.TMDB, tvdb: ids.TVDB, typ: typ}
		if !id.valid() {
			return none, nil, true
		}
	}
	switch {
	case id.imdb != "":
		cond, args = alias+"imdb=?", []any{id.imdb}
	case id.tmdb != 0:
		cond, args = alias+"tmdb_id=?", []any{id.tmdb}
	case id.tvdb != 0:
		cond, args = alias+"tvdb=?", []any{id.tvdb}
	default:
		return "", nil, false
	}
	// Seasons and episodes carry provider numbers of their own.
	switch id.typ {
	case core.TypeMovie, core.TypeShow:
		cond += " AND " + alias + "type='" + string(id.typ) + "'"
	default:
		cond += " AND " + alias + "type IN ('movie','show')"
	}
	return "(" + cond + ")", args, true
}
