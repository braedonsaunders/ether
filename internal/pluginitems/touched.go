package pluginitems

import (
	"context"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// What a viewer has done with an item that a plugin's tidying up must not take away. A
// play is not among it: the plugin hears of those itself (viewer.watch.*).
var touchedSQL = []struct{ table, query string }{
	{"state_watch", `SELECT rating_key FROM state_watch WHERE (user_rating>0 OR view_offset_ns>0 OR reading_locator<>'' AND reading_fraction>0 AND reading_fraction<0.98) AND rating_key IN `},
	{"state_playlist_items", `SELECT rating_key FROM state_playlist_items WHERE rating_key IN `},
	{"favorites_items", `SELECT subject_id FROM favorites_items WHERE kind='title' AND subject_id IN `},
}

// keepTouched marks the targets that stay: those any viewer has a favourite, a rating, a
// playlist entry or a resume position on, themselves or one of their parts, with all that
// is in them and all that they are in.
func (s *Service) keepTouched(ctx context.Context, targets map[core.ItemRef]deleteTarget) error {
	owner := make(map[int64]core.ItemRef, len(targets)) // by key, of an item or a part
	refs := make([]any, 0, len(targets))
	for ref, t := range targets {
		refs = append(refs, string(ref))
		owner[int64(core.PluginKey(t.seq))] = ref
	}
	for chunk := range slices.Chunk(refs, 250) {
		rows, err := s.db.QueryContext(ctx, `SELECT item_ref,seq FROM plugin_item_parts WHERE item_ref IN (`+store.Placeholders(len(chunk))+`)`, chunk...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var ref string
			var seq int64
			if err := rows.Scan(&ref, &seq); err != nil {
				rows.Close()
				return err
			}
			owner[int64(core.PluginKey(seq))] = core.ItemRef(ref)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	keys := make([]int64, 0, len(owner))
	for key := range owner {
		keys = append(keys, key)
	}
	touched := map[core.ItemRef]bool{}
	for _, q := range touchedSQL {
		if !s.hasTableDB(ctx, q.table) {
			continue // a store of its own, in a test
		}
		for chunk := range slices.Chunk(keys, 250) {
			args := make([]any, len(chunk))
			for i, key := range chunk {
				if args[i] = key; q.table == "favorites_items" {
					args[i] = strconv.FormatInt(key, 10)
				}
			}
			rows, err := s.db.QueryContext(ctx, q.query+`(`+store.Placeholders(len(args))+`)`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var key int64
				if err := rows.Scan(&key); err != nil {
					rows.Close()
					return err
				}
				touched[owner[key]] = true
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
	}
	if len(touched) == 0 {
		return nil
	}
	keep := func(ref core.ItemRef) {
		t := targets[ref]
		t.kept = true
		targets[ref] = t
	}
	for ref := range targets {
		var way []core.ItemRef // from the item up
		stays := false         // it is a touched one, or in one
		for at, depth := ref, 0; depth < 8; depth++ {
			t, ok := targets[at]
			if !ok {
				break
			}
			way, stays = append(way, at), stays || touched[at]
			at = t.parentRef
		}
		if stays { // with what it is in
			for _, at := range way {
				keep(at)
			}
		}
	}
	return nil
}
