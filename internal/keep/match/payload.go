package match

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Choose from the actual list before testing selection. Filtering first
// could turn a pack into a misleading single-file match or shift an index.
func choose(t *core.Title, r core.Release, files []debrid.KeepFile) (debrid.File, keep.Selection, bool) {
	var selection keep.Selection
	var list []debrid.File
	var target core.ReleaseTarget
	if r.Target != nil {
		target = *r.Target
	}
	if t.Type == core.TypeEpisode && target.Episode == 0 {
		target.Season, target.Episode = t.Season, t.Episode
	}
	seen := map[string]bool{}
	for _, f := range files {
		if f.Path == "" || strings.Contains(f.Path, "://") || seen[f.Path] {
			return debrid.File{}, selection, false
		}
		seen[f.Path] = true
		list = append(list, debrid.File{Path: f.Path, Size: f.Size})
		if f.Selected {
			selection.Paths = append(selection.Paths, f.Path)
		}
	}
	chosen, err := debrid.ChooseFile(list, &target)
	if err != nil || chosen.Size <= 0 || !selection.Covers(chosen.Path) {
		return chosen, selection, false
	}
	if t.Type == core.TypeEpisode {
		if !episodeFile(chosen.Path, t, target) {
			return chosen, selection, false
		}
		// Do not guess between several playable copies of this episode.
		if target.ExactFile == "" && target.FileIndex == nil && target.FileSelector == nil {
			for _, f := range list {
				if f.Path == chosen.Path || !episodeFile(f.Path, t, target) {
					continue
				}
				if _, err := debrid.ChooseFile([]debrid.File{f}, &target); err == nil {
					return chosen, selection, false
				}
			}
		}
	}
	return chosen, selection, true
}

func episodeFile(name string, t *core.Title, target core.ReleaseTarget) bool {
	info := releaseparse.Parse(path.Base(name))
	matches := func(season, episode int) bool {
		if episode <= 0 {
			return false
		}
		if len(info.Episodes) == 0 {
			return releaseparse.ClassicPackEpisodeMatches(name, season, episode)
		}
		if len(info.Seasons) == 0 {
			seasons := releaseparse.FolderSeasons(name)
			if len(seasons) != 1 || seasons[0] != season {
				return false
			}
		}
		return releaseparse.EpisodeMatches(info, season, episode)
	}
	return matches(target.Season, target.Episode) || matches(t.Season, t.Episode)
}

func covers(rec *vault.Record, key vault.Key, b keep.Binding) bool {
	return rec != nil && rec.Kind == vault.KindTorrent && rec.Torrent != nil && vault.TorrentKey(rec.Torrent.InfoHash) == key && slices.ContainsFunc(rec.Torrent.Files, func(f vault.TorrentFile) bool { return f.Path == b.FilePath && f.Size == b.FileSize })
}

// A missing payload is recoverable from the item itself. Preserve richer
// metadata whenever the existing record already describes the chosen file.
func (p *pass) descriptor(ctx context.Context, r core.Release, files []debrid.KeepFile, b keep.Binding) (vault.Key, error) {
	key := vault.TorrentKey(r.InfoHash)
	old, err := p.Vault.Get(ctx, key)
	if err == nil && covers(old, key, b) {
		return key, nil
	}
	if err != nil && !errors.Is(err, vault.ErrNotFound) && !errors.Is(err, vault.ErrPayloadMissing) {
		return "", err
	}
	var vs []vault.TorrentFile
	known := map[string]int{}
	if old != nil && old.Torrent != nil {
		if old.Torrent.InfoHash != r.InfoHash {
			return "", vault.ErrPayloadMissing
		}
		vs = slices.Clone(old.Torrent.Files)
		for i, f := range vs {
			known[f.Path] = i
		}
	}
	for _, f := range files {
		if i, ok := known[f.Path]; ok {
			if vs[i].Size > 0 && vs[i].Size != f.Size {
				return "", vault.ErrPayloadMissing
			}
			vs[i].Size = f.Size
			continue
		}
		vs = append(vs, vault.TorrentFile{Path: f.Path, Size: f.Size})
	}
	r.MagnetURL = ""
	req := vault.TorrentRecord(r, vs, nil)
	if old != nil && old.Torrent != nil {
		req.Torrent.Magnet = old.Torrent.Magnet
	}
	stored, err := p.Vault.Put(ctx, req)
	if err != nil {
		return "", err
	}
	rec, err := p.Vault.Get(ctx, key)
	if err != nil || stored != key || !covers(rec, key, b) {
		return "", vault.ErrPayloadMissing
	}
	return key, nil
}

// Match the resolver vault freshness window, but require member evidence.
const memberFreshness = time.Hour

func (p *pass) usenet(ctx context.Context, t *core.Title, r core.Release, now time.Time) (decision, string, error) {
	key := vault.KeyOf(r)
	if key == "" && strings.HasPrefix(r.ContentID, "nzb:") {
		key = vault.Key(r.ContentID)
	}
	if key == "" {
		id := r.ID
		if r.Target != nil && r.Target.PackID != "" {
			id = r.Target.PackID
		}
		source := r.IndexerID
		if source == "" {
			source = vault.LegacyAliasIndexer
		}
		k, ok, err := p.Vault.ByAlias(ctx, source, id)
		if err != nil {
			return decision{}, "missing", nil
		}
		if !ok {
			return decision{}, "not-held", nil
		}
		key = k
	}
	entry, err := p.Vault.Entry(ctx, key)
	if errors.Is(err, vault.ErrNotFound) {
		return decision{}, "not-held", nil
	}
	if err != nil || entry.Kind != vault.KindUsenet || entry.Private || entry.Health == vault.HealthDead {
		return decision{}, "missing", nil
	}
	rec, err := p.Vault.Get(ctx, key)
	if err != nil || rec == nil || rec.NZB == nil || vault.ContentKey(rec.NZB) != key || rec.Layout == nil {
		return decision{}, "missing", nil
	}
	var files []debrid.KeepFile
	for _, m := range rec.Layout.Members {
		files = append(files, debrid.KeepFile{Path: m.Name, Size: m.Size, Selected: true})
	}
	f, _, ok := choose(t, r, files)
	if !ok {
		return decision{}, "wrong-file", nil
	}
	idx := slices.IndexFunc(rec.Layout.Members, func(m vault.Member) bool { return m.Name == f.Path })
	member := rec.Layout.Members[idx]
	if t.Type == core.TypeEpisode && member.Episode != 0 && (member.Season != t.Season || member.Episode != t.Episode) {
		return decision{}, "wrong-file", nil
	}
	if p.MemberHealth == nil || p.UsenetFingerprint == "" {
		return decision{}, "health-unverified", nil
	}
	health, at := p.MemberHealth(ctx, key, member)
	if health != vault.HealthOK || at.After(now) || now.Sub(at) >= memberFreshness {
		return decision{}, "health-unverified", nil
	}
	return decision{
		hold:    keep.Hold{ContentKey: string(key), VaultKey: string(key), ReleaseID: r.ID, Name: r.Name, Size: r.Size, VerifiedAt: at},
		binding: keep.Binding{FilePath: f.Path, FileSize: f.Size, BoundBy: keep.BoundByMatch},
		routes:  []keep.Route{{ProviderID: "usenet", AccountFP: p.UsenetFingerprint, Origin: keep.OriginServed, Status: keep.RoutePresent, Selection: keep.Selection{Paths: []string{f.Path}}, SeenAt: at}},
	}, "matched", nil
}
