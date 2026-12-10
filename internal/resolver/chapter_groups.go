package resolver

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

// A release name never says whether the file has chapters; a probe does.
// Ether remembers, per release group, which probed files had chapter marks,
// and the built-in "Likely has chapters" format (core.FormatChapters)
// credits a group that usually ships them. Ranking reads only the in-memory
// set (groupShipsChapters): it never probes, fetches or waits.
const (
	// chapterGroupMinFiles is how many distinct probed files a group needs
	// before it can count.
	chapterGroupMinFiles = 3
	// chapterGroupMinPercent of those files must have had chapters.
	chapterGroupMinPercent = 70
	// maxChapterFiles bounds the remembered files (memory and load).
	maxChapterFiles = 50000
)

func init() {
	store.Register("resolver_chapter_files", 1, `
CREATE TABLE resolver_chapter_files (
  file_key TEXT PRIMARY KEY,
  release_group TEXT NOT NULL,
  has_chapters INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX resolver_chapter_files_updated ON resolver_chapter_files(updated_at);`)
}

// chapterFile is one probed file's verdict.
type chapterFile struct {
	group       string
	hasChapters bool
}

// chapterTally counts a group's distinct probed files.
type chapterTally struct{ with, without int }

func (t chapterTally) shipsChapters() bool {
	total := t.with + t.without
	return total >= chapterGroupMinFiles && t.with*100 >= chapterGroupMinPercent*total
}

// chapterLearning is the Service's per-group chapter memory.
type chapterLearning struct {
	mu     sync.Mutex
	files  map[string]chapterFile // file key → verdict
	groups map[string]chapterTally
	// ships is the immutable set of groups that count, swapped on change,
	// so ranking reads it without a lock.
	ships atomic.Pointer[map[string]bool]
}

// normalizeChapterGroup folds a release group for counting: case-insensitive,
// with empty and placeholder groups ignored ("").
func normalizeChapterGroup(raw string) string {
	g := strings.ToLower(strings.Trim(strings.TrimSpace(raw), "[]()"))
	switch g {
	case "", "unknown", "nogrp", "nogroup", "no group", "noname", "none", "?", "-":
		return ""
	}
	return g
}

// chapterFileKey identifies a file across indexers by its release name.
func chapterFileKey(rel core.Release) string {
	if name := strings.ToLower(strings.TrimSpace(rel.Name)); name != "" {
		return name
	}
	return rel.ID
}

// chapterGroupOf is a release's normalized group, parsed from its name when
// the release carries no parsed info.
func chapterGroupOf(rel core.Release) string {
	group := rel.Info.Group
	if group == "" && rel.Name != "" {
		group = releaseparse.Parse(rel.Name).Group
	}
	return normalizeChapterGroup(group)
}

// groupShipsChapters reports whether Ether has seen group ship chapters in
// at least chapterGroupMinPercent of chapterGroupMinFiles or more files. A
// map lookup: safe on every ranking.
func (s *Service) groupShipsChapters(group string) bool {
	if s == nil {
		return false
	}
	ships := s.chapters.ships.Load()
	if ships == nil {
		return false
	}
	g := normalizeChapterGroup(group)
	return g != "" && (*ships)[g]
}

// RecordChapterProbe remembers whether a probed file of rel had chapters.
// Playback calls it when a probe reads the file's chapter facts; repeat
// probes of one file count once. It updates memory at once and persists in
// the background.
func (s *Service) RecordChapterProbe(rel core.Release, hasChapters bool) {
	if s == nil {
		return
	}
	group := chapterGroupOf(rel)
	key := chapterFileKey(rel)
	if group == "" || key == "" {
		return
	}
	if !s.learnChapterFile(key, chapterFile{group: group, hasChapters: hasChapters}, true) || s.db == nil {
		return
	}
	ctx := context.WithValue(context.Background(), requestBookkeepingKey{}, true)
	s.persistBookkeeping(ctx, func(ctx context.Context) {
		_, err := s.db.ExecContext(ctx,
			`INSERT INTO resolver_chapter_files(file_key, release_group, has_chapters, updated_at) VALUES (?,?,?,?)
			 ON CONFLICT(file_key) DO UPDATE SET release_group=excluded.release_group, has_chapters=excluded.has_chapters, updated_at=excluded.updated_at`,
			key, group, store.BoolInt(hasChapters), s.now().Unix())
		if err != nil {
			s.log.Debug("resolver chapter file not saved", "err", err)
		}
	})
}

// learnChapterFile applies one file's verdict and reports whether it
// changed anything. replace lets a newer probe overwrite a remembered
// verdict; a load from the store never overwrites memory.
func (s *Service) learnChapterFile(key string, f chapterFile, replace bool) bool {
	c := &s.chapters
	c.mu.Lock()
	defer c.mu.Unlock()
	prev, seen := c.files[key]
	if seen && (!replace || prev == f) {
		return false
	}
	if !seen && len(c.files) >= maxChapterFiles {
		return false
	}
	if c.files == nil {
		c.files = map[string]chapterFile{}
		c.groups = map[string]chapterTally{}
	}
	if seen {
		c.groups[prev.group] = c.groups[prev.group].add(prev.hasChapters, -1)
		if c.groups[prev.group] == (chapterTally{}) {
			delete(c.groups, prev.group)
		}
	}
	c.files[key] = f
	c.groups[f.group] = c.groups[f.group].add(f.hasChapters, 1)
	if c.groups[f.group].shipsChapters() != s.groupShipsChapters(f.group) || (seen && c.groups[prev.group].shipsChapters() != s.groupShipsChapters(prev.group)) {
		c.publishLocked()
	}
	return true
}

func (t chapterTally) add(hasChapters bool, n int) chapterTally {
	if hasChapters {
		t.with += n
	} else {
		t.without += n
	}
	return t
}

// publishLocked rebuilds the lock-free set of groups that count.
func (c *chapterLearning) publishLocked() {
	ships := map[string]bool{}
	for g, t := range c.groups {
		if t.shipsChapters() {
			ships[g] = true
		}
	}
	c.ships.Store(&ships)
}

// loadChapterFiles reads the remembered files, newest first, into memory
// in the background, so startup does not wait for it. Until it lands,
// ranking simply credits no learned group.
func (s *Service) loadChapterFiles() {
	if s.db == nil {
		return
	}
	s.bgMu.Lock()
	if s.bgClosed {
		s.bgMu.Unlock()
		return
	}
	s.bgWG.Add(1)
	s.bgMu.Unlock()
	go func() {
		defer s.bgWG.Done()
		s.loadChapterFilesNow(s.bgCtx)
	}()
}

func (s *Service) loadChapterFilesNow(ctx context.Context) {
	if s.db == nil {
		return
	}
	rows, err := s.db.QueryContext(ctx, `SELECT file_key, release_group, has_chapters FROM resolver_chapter_files ORDER BY updated_at DESC LIMIT ?`, maxChapterFiles)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var key, group string
		var has int
		if rows.Scan(&key, &group, &has) != nil {
			continue
		}
		if group = normalizeChapterGroup(group); group != "" && key != "" {
			s.learnChapterFile(key, chapterFile{group: group, hasChapters: has == 1}, false)
		}
	}
}
