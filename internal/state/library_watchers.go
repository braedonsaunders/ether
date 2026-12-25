package state

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// PluginLibraryWatchers lists the viewers with at least one play of an item
// in a plugin library (watch rows keyed PluginKeyOffset + seq).
func (s *State) PluginLibraryWatchers(ctx context.Context, library core.LibraryID) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT w.user_id FROM state_watch w
		JOIN plugin_items i ON i.seq = w.rating_key - ?
		WHERE w.rating_key > ? AND w.rating_key < ? AND (w.view_count > 0 OR w.last_viewed_at > 0) AND i.library_id = ?`,
		core.PluginKeyOffset, core.PluginKeyOffset, core.PluginKeyOffset+core.PluginKeyMaxSeq, int64(library))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var viewers []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id > 0 {
			viewers = append(viewers, id)
		}
	}
	return viewers, rows.Err()
}
