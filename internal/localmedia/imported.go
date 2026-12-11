package localmedia

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Imported matches are folder-level overrides carried over from the
// retired Local folders plugin: everything under one top folder of
// a root belongs to one title, the way the plugin's manual matches
// worked. They are applied as manual matches (so they stick to the
// file across moves) after each scan's own matching, and they stay
// in place so a file added to the folder later inherits the title.

// ImportedMatch is one folder-level override.
type ImportedMatch struct {
	RootID int64  `json:"rootId"`
	Dir    string `json:"dir"` // top folder (or file) name relative to the root
	TMDB   int64  `json:"tmdb"`
	Kind   string `json:"kind"` // "movie" or "episode"
}

// ImportMatch stores one folder-level override for a root.
func (s *Service) ImportMatch(ctx context.Context, m ImportedMatch) error {
	if m.RootID <= 0 || m.TMDB <= 0 || (m.Kind != "movie" && m.Kind != "episode") {
		return fmt.Errorf("%w: an imported match needs a root, a TMDB id and a kind", ErrInvalid)
	}
	dir, err := NormalizeRelPath(m.Dir)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO local_imported_matches(root_id, dir, tmdb, kind) VALUES(?,?,?,?)
		ON CONFLICT(root_id, dir) DO UPDATE SET tmdb=excluded.tmdb, kind=excluded.kind`,
		m.RootID, dir, m.TMDB, m.Kind)
	return err
}

// ImportedMatches lists a root's folder-level overrides.
func (s *Service) ImportedMatches(ctx context.Context, rootID int64) ([]ImportedMatch, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT root_id, dir, tmdb, kind FROM local_imported_matches WHERE root_id=? ORDER BY dir`, rootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ImportedMatch
	for rows.Next() {
		var m ImportedMatch
		if err := rows.Scan(&m.RootID, &m.Dir, &m.TMDB, &m.Kind); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ImportDone reports whether a named one-time import has run.
func (s *Service) ImportDone(ctx context.Context, name string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM local_import_state WHERE name=?`, name).Scan(&one)
	return err == nil && one == 1, nil
}

// MarkImportDone records a one-time import as finished.
func (s *Service) MarkImportDone(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO local_import_state(name, done_at) VALUES(?,?) ON CONFLICT(name) DO NOTHING`,
		name, s.now().Unix())
	return err
}

var importedEpisodeTag = regexp.MustCompile(`(?i)s(\d{1,2})e(\d{1,3})`)

// ApplyImportedMatches turns a root's folder-level overrides into
// manual matches on the files under each folder. It runs after a
// scan's own matching (so episode numbers the identifier read are
// reused), never overrides a match the owner already made by hand,
// and leaves a file whose season and episode cannot be read for
// Needs a look. It returns how many files it matched.
func (s *Service) ApplyImportedMatches(ctx context.Context, rootID int64) (int, error) {
	_, applied, err := s.applyImportedMatches(ctx, rootID)
	return applied, err
}

func (s *Service) applyImportedMatches(ctx context.Context, rootID int64) ([]MatchedTitle, int, error) {
	matches, err := s.ImportedMatches(ctx, rootID)
	if err != nil || len(matches) == 0 {
		return nil, 0, err
	}
	applied := 0
	seen := map[MatchedTitle]bool{}
	var titles []MatchedTitle
	for _, m := range matches {
		prefix := m.Dir + "/"
		// Use SQL length(?) rather than Go's UTF-8 byte len(prefix):
		// both SQLite and PostgreSQL count Unicode characters in substr()
		// and length(), so non-ASCII folder names match accurately.
		rows, err := s.db.QueryContext(ctx, `SELECT id FROM local_files
			WHERE root_id=? AND manual=0 AND missing_since=0 AND kind IN (?,?,?)
			AND (relpath=? OR substr(relpath,1,length(?))=?) ORDER BY relpath`,
			rootID, int(KindVideo), int(KindDisc), int(KindStrm), m.Dir, prefix, prefix)
		if err != nil {
			return titles, applied, err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return titles, applied, err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return titles, applied, err
		}
		_ = rows.Close()
		for _, id := range ids {
			mt, done, err := s.applyImportedMatch(ctx, m, id)
			if err != nil {
				return titles, applied, err
			}
			if done {
				applied++
				if !seen[mt] {
					seen[mt] = true
					titles = append(titles, mt)
				}
			}
		}
	}
	return titles, applied, nil
}

func (s *Service) applyImportedMatch(ctx context.Context, m ImportedMatch, fileID int64) (MatchedTitle, bool, error) {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return MatchedTitle{}, false, err
	}
	if f.Manual {
		return MatchedTitle{}, false, nil
	}
	cand := Candidate{TMDB: m.TMDB, Kind: m.Kind}
	manual := ManualMatch{Candidate: &cand, Kind: m.Kind, Season: -1}
	if m.Kind == "episode" {
		season, episodes := importedEpisodes(f)
		if len(episodes) == 0 {
			return MatchedTitle{}, false, nil
		}
		manual.Season, manual.Episodes = season, episodes
	}
	if err := s.ResolveNeedsLook(ctx, fileID, manual); err != nil {
		return MatchedTitle{}, false, err
	}
	return MatchedTitle{TMDB: m.TMDB, Kind: m.Kind, Season: manual.Season}, true, nil
}

// importedEpisodes reads a file's season and episodes from what the
// identifier already stored, falling back to the SxxEyy tag in the
// name (the same fallback the retired plugin used).
func importedEpisodes(f File) (int, []int) {
	if len(f.Episodes) > 0 {
		season := f.Episodes[0].Season
		var eps []int
		for _, e := range f.Episodes {
			if e.Season == season && e.Episode > 0 {
				eps = append(eps, e.Episode)
			}
		}
		if len(eps) > 0 {
			return season, eps
		}
	}
	tag := importedEpisodeTag.FindStringSubmatch(f.RelPath)
	if tag == nil {
		if slash := strings.LastIndex(f.RelPath, "/"); slash >= 0 {
			tag = importedEpisodeTag.FindStringSubmatch(f.RelPath[slash+1:])
		}
	}
	if tag == nil {
		return -1, nil
	}
	season, _ := strconv.Atoi(tag[1])
	episode, _ := strconv.Atoi(tag[2])
	if episode <= 0 {
		return -1, nil
	}
	return season, []int{episode}
}
