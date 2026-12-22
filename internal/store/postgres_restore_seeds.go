package store

import (
	"context"
	"slices"
	"strconv"
)

type postgresRestoreSeeds struct {
	maxRows int
	rows    []string
}

// postgresRestoreSeedRows records rows installed by the full PostgreSQL
// migration registry. The earlier 0.4.1 and beta.9 layouts let setup accept
// targets prepared by those releases. A fresh target test checks this list
// against the production migrations.
var postgresRestoreSeedRows = map[string]postgresRestoreSeeds{
	"artwork_owner_write_gate": {1, []string{
		`[{"id": 1, "seq": 0}]`,
	}},
	"auth_language_fallback": {1, []string{
		`[{"id": 1, "languages": "[\"en\"]"}]`,
	}},
	"auth_membership_epoch": {1, []string{
		`[{"id": 1, "epoch": 0}]`,
	}},
	"auth_plex_epoch": {1, []string{
		`[{"id": 1, "epoch": 0}]`,
	}},
	"backup_settings": {1, []string{
		`[{"id": 1, "retain": 7, "last_run": 0, "shared_dir": "", "skip_vault": 0, "interval_hours": 24, "skip_onair_media": 0}]`,
	}},
	"catalog_alias_repair": {1, []string{
		`[{"id": 1, "last_key": 0}]`,
	}},
	"catalog_meta": {2, []string{
		`[{"k": "rank_building", "v": ""}, {"k": "rank_side", "v": "a"}]`,
	}},
	"catalog_search_lexicon_progress": {1, []string{
		`[{"id": 1, "pending": 1, "last_key": 0}]`,
	}},
	"catalog_section_hub_revision": {2, []string{
		`[{"media": "movie", "generation": 0, "visibility": 0}, {"media": "show", "generation": 0, "visibility": 0}]`,
	}},
	"catalog_show_added_cursor": {1, []string{
		`[{"id": 1, "episode_key": 9223372036854775807}]`,
	}},
	"collections_meta": {2, []string{
		`[{"k": "tab_order", "v": "existing", "schedule_revision": 0}, {"k": "tab_revision", "v": "0", "schedule_revision": 0}]`,
		`[{"k": "tab_order", "v": "existing"}, {"k": "tab_revision", "v": "0"}]`,
	}},
	"frontend_compact_id_counters": {5, []string{
		`[{"kind": "channel", "last_id": 0, "surface": "xtream"}, {"kind": "device", "last_id": 0, "surface": "emby"}, {"kind": "facet-named", "last_id": 0, "surface": "emby"}, {"kind": "item", "last_id": 0, "surface": "xtream"}, {"kind": "live-group", "last_id": 0, "surface": "xtream"}]`,
		`[{"kind": "channel", "last_id": 0, "surface": "xtream"}, {"kind": "item", "last_id": 0, "surface": "xtream"}, {"kind": "live-group", "last_id": 0, "surface": "xtream"}]`,
	}},
	"home_publish_revision": {1, []string{
		`[{"id": 1, "revision": 0, "library_revision": 0}]`,
	}},
	"livetv_channel_epoch": {1, []string{
		`[{"id": 1, "generation": 1}]`,
	}},
	"livetv_dvr_totals": {1, []string{
		`[{"bytes": 0, "count": 0, "user_id": 0}]`,
	}},
	"local_seq": {3, []string{
		`[{"id": 1, "next": 1}, {"id": 2, "next": 1}, {"id": 3, "next": 1}]`,
	}},
	"mdblist_post_pacing": {1, []string{
		`[{"id": 1, "next_post": 0}]`,
	}},
	"media_server_index": {1, []string{
		`[{"id": 1, "revision": 0}]`,
	}},
	"onair_settings": {1, []string{
		`[{"k": "reel_bytes", "v": "0"}]`,
	}},
	"personalize_ranker_outcomes": {1, []string{
		`[{"id": 1, "labels": 0, "revision": 0}]`,
	}},
	"placement_ledger": {1, []string{
		`[{"id": 1, "retained": 0, "retained_at": 0, "generation_floor": 0}]`,
	}},
	"plex_counters": {2, []string{
		`[{"name": "playqueue_item", "value": 0}, {"name": "session_key", "value": 0}]`,
	}},
	"plexwatch_pms_export_clock": {1, []string{
		`[{"id": 1, "seq": 0}]`,
	}},
	"plugin_items_seq": {1, []string{
		`[{"id": 1, "next": 1}]`,
	}},
	"problem_counts": {1, []string{
		`[{"id": 1, "open_count": 0, "resolved_count": 0}]`,
	}},
	"sessions_lazy_capacity": {1, []string{
		`[{"id": 1, "used": 0}]`,
	}},
	"simkl_post_pacing": {1, []string{
		`[{"id": 1, "next_post": 0}]`,
	}},
	"stats_device_registry": {1, []string{
		`[{"id": 1, "name": "", "platform": "", "last_seen": 0, "created_at": 0, "app_version": "", "latest_play_id": "", "client_identifier": ""}]`,
		`[{"id": 1, "name": "", "platform": "", "last_seen": 0, "created_at": 0, "latest_play_id": "", "client_identifier": ""}]`,
	}},
	"stats_device_registry_counter": {1, []string{
		`[{"id": 1, "next_id": 2}]`,
	}},
	"stats_newsletter_settings": {1, []string{
		`[{"id": 1, "hour": 9, "enabled": 0, "user_id": 0, "weekday": 1, "next_due": 0}]`,
	}},
	"support_client_admission": {1, []string{
		`[{"id": 1}]`,
	}},
	"vela_download_admission": {1, []string{
		`[{"id": 1}]`,
	}},
	"viewer_policy_epoch": {1, []string{
		`[{"id": 1, "generation": 1}]`,
	}},
	"viewer_policy_inputs": {10, []string{
		`[{"field": "country", "value": "*", "source": "seed"}, {"field": "genre", "value": "*", "source": "seed"}, {"field": "keyword", "value": "*", "source": "seed"}, {"field": "language", "value": "*", "source": "seed"}, {"field": "popularity", "value": "*", "source": "seed"}, {"field": "rating", "value": "*", "source": "seed"}, {"field": "runtime", "value": "*", "source": "seed"}, {"field": "studio", "value": "*", "source": "seed"}, {"field": "votes", "value": "*", "source": "seed"}, {"field": "year", "value": "*", "source": "seed"}]`,
	}},
}

// postgresRestoreContents checks the rows a restore or live copy can replace.
// Compare all seeded rows, including their values. Ordinary tables and
// unknown future seeds must be empty. Read at most one row more than the
// largest shipped seed set, even if the destination contains a full library.
func postgresRestoreContents(ctx context.Context, q queryer, table string) (occupied, pristine bool, err error) {
	seed, seeded := postgresRestoreSeedRows[table]
	if !seeded {
		err = q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+quoteIdent(table)+`)`).Scan(&occupied)
		return occupied, !occupied, err
	}
	row := "to_jsonb(r)"
	if table == "catalog_show_added_cursor" {
		// The migration seeds this derived cursor from its wall clock.
		row += " - 'ts'"
	}
	var actual string
	err = q.QueryRowContext(ctx, `SELECT COALESCE(jsonb_agg(j ORDER BY j::text COLLATE "C"),'[]')::text
        FROM (SELECT `+row+` AS j FROM `+quoteIdent(table)+` r LIMIT `+strconv.Itoa(seed.maxRows+1)+`) seed`).Scan(&actual)
	return actual != "[]", slices.Contains(seed.rows, actual), err
}
