package keep

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// LibraryTitles are the films or the shows of a household that a library of kept
// titles shows.
type LibraryTitles struct {
	// Kept is what somebody or a list wants kept, here or not. What a list let go
	// and only holds on to is not.
	Kept []core.RatingKey
	// Here is what there is a copy of, in any of its versions, whoever wants it still.
	Here []core.RatingKey
}

// libraryRowsSQL reads the listed keeps, with their rows of the list where they have
// one. The further versions of a title are not read, which have no reasons of their own, nor
// the episodes that only a show keeps: the title's row speaks for the ones, the show's for the others.
var libraryRowsSQL = `SELECT k.title_key,k.scope,CASE WHEN ` + titleRestsSQL("k.id") + ` THEN 0 ELSE 1 END,COALESCE(l.status,0),COALESCE(l.state,''),COALESCE(c.show_key,0)
 FROM keep_titles k LEFT JOIN keep_list l ON l.keep_id=k.id LEFT JOIN catalog_titles c ON c.key=k.title_key
 WHERE k.id IN (SELECT keep_id FROM keep_reasons WHERE reason<>'monitor')`

// LibraryTitles are the films and the shows for libraries, by media type: the one
// rule for what is in them. A film is as its keep is. A show is in for itself, or
// for any single episode that is kept, and is here with one episode. In however many
// versions a title is kept it is in once, and is here with a copy of any.
//
// What is here is asked of the kept list's index, so nothing but what changes a row of
// the page changes a library: an account that does not answer takes no title away, and
// neither do other Usenet providers, until the copy was looked for on them. While the
// index is being built, after an upgrade or a restore, it is ErrPending.
func (s *Store) LibraryTitles(ctx context.Context) (map[core.MediaType]LibraryTitles, error) {
	type in struct{ kept, here bool }
	found := map[core.RatingKey]in{}
	err := s.snapshot(ctx, func(st *Store) error {
		ok, err := st.applied(ctx, "keep", SchemaStep)
		if ok {
			var done int64
			_, done, err = st.listReads(ctx)
			ok = done > 0
		}
		if err != nil {
			return err
		}
		if !ok {
			return ErrPending
		}
		return st.each(ctx, libraryRowsSQL, func(rows *sql.Rows) error {
			var key, show core.RatingKey
			var scope Scope
			var state string
			var wanted int
			var status ListStatus
			if err := rows.Scan(&key, &scope, &wanted, &status, &state, &show); err != nil {
				return err
			}
			if scope != ScopeShow && key.Kind() != core.KindMovie {
				if show == 0 && !key.Allocated() {
					show = core.ShowKey(key.TMDB())
				}
				key = show
			}
			if key == 0 {
				return nil // an episode the catalogue does not know: its show is not known either
			}
			was := found[key]
			found[key] = in{was.kept || wanted != 0, was.here || listedHere(scope, status, state)}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	out := map[core.MediaType]LibraryTitles{core.TypeMovie: {}, core.TypeShow: {}}
	for key, is := range found {
		typ := core.TypeShow
		if key.Kind() == core.KindMovie {
			typ = core.TypeMovie
		}
		of := out[typ]
		if is.kept {
			of.Kept = append(of.Kept, key)
		}
		if is.here {
			of.Here = append(of.Here, key)
		}
		out[typ] = of
	}
	return out, nil
}

// liveReasonSQL reads the keeps that somebody or a list wants, here or not.
const liveReasonSQL = ` JOIN keep_reasons r ON r.keep_id=k.id AND r.reason<>'monitor' `

// TitleKeptSQL is whether the film or show of catalog_titles AS alias is kept,
// for itself or for one of its episodes: the catalogue hides no such title.
func TitleKeptSQL(alias string) string {
	return "(EXISTS (SELECT 1 FROM keep_titles k" + liveReasonSQL + "WHERE k.title_key=" + alias + ".key)" +
		" OR EXISTS (SELECT 1 FROM catalog_titles e JOIN keep_titles k ON k.title_key=e.key" + liveReasonSQL + "WHERE e.show_key=" + alias + ".key))"
}

// listedHere is whether a row of the list says that there is a copy (TitleRow.Plays), for
// a show one of any episode.
func listedHere(scope Scope, status ListStatus, state string) bool {
	if strings.HasSuffix(state, stateHere) {
		return true
	}
	if scope != ScopeShow {
		return status == StatusReady
	}
	var held int
	_, err := fmt.Sscanf(state, showStateHeld, &held)
	return err == nil && held > 0
}
