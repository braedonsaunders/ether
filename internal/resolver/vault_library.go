package resolver

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func init() {
	store.RegisterAfter("resolver", "vault")
	// Resolver history retains the catalogue identity even when different
	// indexers use different show names or omit the year. Bind only records
	// whose entire recorded history names the same playable item.
	store.Register("resolver", 23, `
WITH picked AS (
 SELECT a.key, MIN(h.rating_key) AS title_key, MAX(h.title_name) AS title_name
 FROM resolver_history h JOIN vault_aliases a ON a.release_id=h.release_id
 WHERE h.rating_key>0 AND h.release_id<>'' AND h.error=''
 GROUP BY a.key HAVING MIN(h.rating_key)=MAX(h.rating_key)
)
UPDATE vault_releases SET library_catalog_key=picked.title_key,library_name=picked.title_name
FROM picked WHERE vault_releases.key=picked.key AND vault_releases.kind='torrent'
 AND vault_releases.owner_match=0 AND vault_releases.dead=0
 AND (vault_releases.library_catalog_key<>picked.title_key OR vault_releases.library_name<>picked.title_name)
 AND NOT EXISTS (SELECT 1 FROM vault_members m WHERE m.key=vault_releases.key
  AND m.episode>0 GROUP BY m.season,m.episode LIMIT 1 OFFSET 1);
`)
}

func (s *Service) recordLibraryTitle(ctx context.Context, title *core.Title, release core.Release, payload []byte) error {
	w, ok := s.vault.(interface {
		SetLibraryTitle(context.Context, vault.Key, core.RatingKey, string) error
	})
	if !ok || title == nil || title.Key == 0 || release.Protocol != core.ProtocolTorrent ||
		release.Info.FullSeason || (release.Target != nil && release.Target.PackID != "") {
		return nil
	}
	hash := release.InfoHash
	if p, err := debrid.DecodePayload(payload); err == nil && p.InfoHash != "" {
		hash = p.InfoHash
	}
	if hash == "" {
		return nil
	}
	name := title.Title
	if title.HasEpisodeNumbering() {
		name = fmt.Sprintf("%s S%02dE%02d", title.ShowTitle, title.Season, title.Episode)
	} else if title.Year > 0 {
		name = fmt.Sprintf("%s (%d)", title.Title, title.Year)
	}
	return w.SetLibraryTitle(ctx, vault.TorrentKey(strings.ToLower(hash)), title.Key, name)
}
