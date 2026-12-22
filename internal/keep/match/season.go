package match

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/vault"
)

// PackEpisodes says from the stored file list of the torrent r which of
// titles it has, without a request. An episode counts when Keep's file choice
// takes a file for it and that file's own name proves the episode, the two
// rules a held pack is bound by. known is false while no file list is stored.
func PackEpisodes(v vault.Store) func(ctx context.Context, r core.Release, titles []*core.Title) (has []bool, known bool, err error) {
	return func(ctx context.Context, r core.Release, titles []*core.Title) ([]bool, bool, error) {
		hash := r.TorrentInfoHash()
		if hash == "" {
			return nil, false, nil
		}
		rec, err := v.Get(ctx, vault.TorrentKey(hash))
		if errors.Is(err, vault.ErrNotFound) || errors.Is(err, vault.ErrPayloadMissing) {
			return nil, false, nil
		}
		if err != nil || rec == nil || rec.Torrent == nil || len(rec.Torrent.Files) == 0 {
			return nil, false, err
		}
		files := make([]debrid.File, 0, len(rec.Torrent.Files))
		for _, f := range rec.Torrent.Files {
			files = append(files, debrid.File{Path: f.Path, Size: f.Size})
		}
		has := make([]bool, len(titles))
		for i, t := range titles {
			chosen, err := debrid.KeepChoose(files, core.Release{Name: r.Name}, t)
			has[i] = err == nil && namesEpisode(chosen.Path, r.Name, t.Season, t.Episode)
		}
		return has, true, nil
	}
}
