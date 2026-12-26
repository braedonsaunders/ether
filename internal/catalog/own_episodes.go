package catalog

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const ownEpisodeFile = `lf.match_state='matched' AND lf.title_key<>0 AND lf.missing_since=0 AND lf.unreadable=0 AND lf.extra_type=''`

// OwnEpisodesAfter returns the episodes listed after a time that lie in a folder of
// one of these libraries.
func (c *Catalog) OwnEpisodesAfter(ctx context.Context, libraries []core.LibraryID, after time.Time) ([]core.RatingKey, error) {
	if len(libraries) == 0 {
		return nil, nil
	}
	return c.ownEpisodes(ctx, `SELECT e.key FROM catalog_titles e`+c.indexedBy("catalog_titles_episode_recent")+`
 WHERE e.type='episode' AND e.release_known=1 AND e.released_ts>? AND e.adult=0 AND EXISTS (
 SELECT 1 FROM local_files lf JOIN local_file_episodes lfe ON lfe.file_id=lf.id JOIN local_roots lr ON lr.id=lf.root_id
 WHERE lf.title_key=e.show_key AND lfe.season=e.season AND lfe.episode=e.episode AND `+ownEpisodeFile+`
 AND lr.library_id IN (`+placeholders(len(libraries))+`) LIMIT 1 OFFSET 0)`, append([]any{after.Unix()}, libraryArgs(libraries)...)...)
}

func libraryArgs(libraries []core.LibraryID) []any {
	args := make([]any, len(libraries))
	for i, id := range libraries {
		args[i] = int64(id)
	}
	return args
}

// OwnUndatedEpisodes returns the episodes in those folders that nobody dates.
func (c *Catalog) OwnUndatedEpisodes(ctx context.Context, libraries []core.LibraryID) ([]core.RatingKey, error) {
	if len(libraries) == 0 {
		return nil, nil
	}
	return c.ownEpisodes(ctx, `SELECT DISTINCT e.key FROM local_roots lr CROSS JOIN local_files lf
 CROSS JOIN local_file_episodes lfe CROSS JOIN catalog_titles e
 WHERE lr.library_id IN (`+placeholders(len(libraries))+`) AND lf.root_id=lr.id AND lfe.file_id=lf.id AND `+ownEpisodeFile+`
 AND e.show_key=lf.title_key AND e.type='episode' AND e.season=lfe.season AND e.episode=lfe.episode AND e.release_known=0 AND e.adult=0`, libraryArgs(libraries)...)
}

func (c *Catalog) ownEpisodes(ctx context.Context, query string, args ...any) ([]core.RatingKey, error) {
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out = append(out, key)
	}
	return out, rows.Err()
}
