package adapters

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "plugin_candidate_plex_parts"
	store.RegisterAfter(component, "pluginitems", "plex_release_parts")
	store.Register(component, 1, "SELECT 1;")
	store.RegisterApply(component, 1, backfillPluginCandidateParts)
}

func backfillPluginCandidateParts(ctx context.Context, tx *sql.Tx) error {
	var after string
	for {
		rows, err := tx.QueryContext(ctx, `SELECT item_ref,candidates FROM plugin_resolutions
			WHERE item_ref>? AND negative=0 AND candidates<>'' ORDER BY item_ref LIMIT 200`, after)
		if err != nil {
			return err
		}
		type savedList struct{ ref, sources string }
		var batch []savedList
		for rows.Next() {
			var item savedList
			if err := rows.Scan(&item.ref, &item.sources); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil || len(batch) == 0 {
			return err
		}
		for _, saved := range batch {
			if err := publishSavedCandidateParts(ctx, tx, saved.ref, saved.sources); err != nil {
				return err
			}
		}
		after = batch[len(batch)-1].ref
	}
}

func publishSavedCandidateParts(ctx context.Context, tx *sql.Tx, ref, raw string) error {
	var part *int
	if at := strings.LastIndex(ref, "#part:"); at >= 0 {
		if index, err := strconv.Atoi(ref[at+len("#part:"):]); err == nil && index >= 0 {
			part = &index
			ref = ref[:at]
		}
	}
	var sources []core.PlayableSource
	if err := json.Unmarshal([]byte(raw), &sources); err != nil || len(sources) == 0 {
		return nil // Older invalid cache rows cannot supply a version menu.
	}
	var item core.KindItem
	var seq int64
	var hints, fields string
	err := tx.QueryRowContext(ctx, `SELECT seq,title,hints,fields FROM plugin_items WHERE item_ref=?`, ref).
		Scan(&seq, &item.Title, &hints, &fields)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	item.Key = core.PluginKey(seq)
	item.Hints = json.RawMessage(hints)
	_ = json.Unmarshal([]byte(fields), &item.Fields)
	for _, p := range candidateParts(item, part, sources) {
		if err := partids.Publish(ctx, tx, p.Item, p.Releases); err != nil {
			return err
		}
	}
	return nil
}
