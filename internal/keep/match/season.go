package match

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/vault"
)

// PackEpisodes says from a torrent's stored file list which of titles it has,
// without a request. rows are the torrent as it was ranked for each of them. An
// episode counts when Keep's file choice takes a file for that ranking's target
// and that file's own name proves the target's number, the two rules a held
// pack is bound by. known is false while this server stores no file list.
func PackEpisodes(v vault.Store) func(ctx context.Context, rows []core.Release, titles []*core.Title) (has []bool, known bool, err error) {
	return func(ctx context.Context, rows []core.Release, titles []*core.Title) ([]bool, bool, error) {
		if len(rows) == 0 || len(rows) != len(titles) || rows[0].TorrentInfoHash() == "" {
			return nil, false, nil
		}
		rec, _, err := vault.ReadTorrentFrame(ctx, v, vault.TorrentKey(rows[0].TorrentInfoHash()))
		if errors.Is(err, vault.ErrNotFound) || errors.Is(err, vault.ErrPayloadMissing) {
			return nil, false, nil
		}
		if err != nil || len(rec.Torrent.Files) == 0 {
			return nil, false, err
		}
		files := make([]debrid.File, 0, len(rec.Torrent.Files))
		for _, f := range rec.Torrent.Files {
			files = append(files, debrid.File{Path: f.Path, Size: f.Size})
		}
		has := make([]bool, len(titles))
		for i, r := range rows {
			if r.Target == nil {
				continue
			}
			chosen, err := debrid.KeepChoose(files, r, titles[i])
			has[i] = err == nil && namesEpisode(chosen.Path, r.Name, r.Target.Season, r.Target.Episode)
		}
		return has, true, nil
	}
}
