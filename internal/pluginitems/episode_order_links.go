package pluginitems

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

func (s *Service) notifyEpisodeOrderLinks(ctx context.Context, kind KindRecord, chunk []preparedItem, changed []bool) {
	if s.onEpisodeOrderLinks == nil {
		return
	}
	var hasLink bool
	for _, field := range kind.Decl.Fields {
		if field.Key == "tmdb" || field.Key == "tvdb" || field.Key == "imdb" {
			hasLink = true
			break
		}
	}
	if !hasLink {
		return
	}
	var refs []any
	for i, item := range chunk {
		if changed[i] {
			refs = append(refs, item.validated.Item.Ref.String())
		}
	}
	if len(refs) == 0 {
		return
	}
	// Follow only the committed plugin hierarchy. An opaque plugin ID
	// or a season/episode index is never an external catalogue identity.
	rows, err := s.db.QueryContext(ctx, `WITH RECURSIVE changed(item_ref,parent_ref,level,fields) AS (
 SELECT item_ref,parent_ref,level,fields FROM plugin_items WHERE item_ref IN (`+
		strings.TrimSuffix(strings.Repeat("?,", len(refs)), ",")+`)
 UNION
 SELECT p.item_ref,p.parent_ref,p.level,p.fields FROM plugin_items p JOIN changed c ON c.parent_ref=p.item_ref
) SELECT level,fields FROM changed WHERE parent_ref=''`, refs...)
	if err != nil {
		s.log.WarnContext(ctx, "could not read committed plugin show links", "err", err)
		return
	}
	var links []core.IDs
	for rows.Next() {
		var level, fields string
		if err = rows.Scan(&level, &fields); err != nil {
			break
		}
		if projectMediaType(level, kind.Decl, kind.Decl.Present) != core.TypeShow {
			continue
		}
		var values map[string]json.RawMessage
		if json.Unmarshal([]byte(fields), &values) != nil {
			continue
		}
		integer := func(name string) int64 {
			raw := string(values[name])
			if raw != "" && raw[0] == '"' {
				_ = json.Unmarshal(values[name], &raw)
			}
			n, _ := strconv.ParseInt(raw, 10, 64)
			return max(n, 0)
		}
		ids := core.IDs{TMDB: integer("tmdb"), TVDB: integer("tvdb")}
		_ = json.Unmarshal(values["imdb"], &ids.IMDB)
		if ids.TMDB > 0 || ids.TVDB > 0 || ids.IMDB != "" {
			links = append(links, ids)
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		s.log.WarnContext(ctx, "could not read committed plugin show links", "err", err)
		return
	}
	if len(links) != 0 {
		s.onEpisodeOrderLinks(ctx, links)
	}
}
