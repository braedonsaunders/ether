package pluginitems

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
)

// ActivityMedia names what played: the media class of each plugin item, and
// the name of each installed app. An item that is gone has no class. It reads
// through db, so that a history page sees one snapshot.
func ActivityMedia(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, items []core.RatingKey, apps []string) (map[core.RatingKey]core.MediaClass, map[string]string, error) {
	classes, names := map[core.RatingKey]core.MediaClass{}, map[string]string{}
	// Chapters and numbered parts carry their item's number. A stored part
	// has a number of its own, from the sequence of the items.
	bySeq := map[int64][]core.RatingKey{}
	var seqs []any
	for _, key := range items {
		item := key
		if parent, _, ok := key.PluginChapter(); ok {
			item = parent
		} else if parent, _, ok := key.PluginPart(); ok {
			item = parent
		}
		seq := item.PluginSeq()
		if seq <= 0 {
			continue
		}
		if bySeq[seq] == nil {
			seqs = append(seqs, seq)
		}
		bySeq[seq] = append(bySeq[seq], key)
	}
	read := func(query string, args []any, accept func(*sql.Rows) error) error {
		if len(args) == 0 {
			return nil
		}
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := accept(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	marks := func(n int) string { return "(?" + strings.Repeat(",?", max(n-1, 0)) + ")" }
	const kind = ` LEFT JOIN plugin_kinds k ON k.plugin_id=i.plugin_id AND k.kind_key=i.kind_key`
	err := read(`SELECT i.seq,i.level,COALESCE(k.decl,'') FROM plugin_items i`+kind+` WHERE i.seq IN `+marks(len(seqs))+`
		UNION ALL
		SELECT p.seq,i.level,COALESCE(k.decl,'') FROM plugin_item_parts p JOIN plugin_items i ON i.item_ref=p.item_ref`+kind+` WHERE p.seq IN `+marks(len(seqs)),
		slices.Concat(seqs, seqs), func(rows *sql.Rows) error {
			var seq int64
			var level, decl string
			if err := rows.Scan(&seq, &level, &decl); err != nil {
				return err
			}
			for _, key := range bySeq[seq] {
				classes[key] = libraries.StoredLevelClass(level, decl)
			}
			return nil
		})
	if err != nil {
		return nil, nil, err
	}
	var ids []any
	for _, app := range slices.Compact(slices.Sorted(slices.Values(apps))) {
		ids = append(ids, app)
	}
	err = read(`SELECT id,name FROM plugins_installed WHERE id IN `+marks(len(ids)), ids, func(rows *sql.Rows) error {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return err
		}
		names[id] = name
		return nil
	})
	return classes, names, err
}
