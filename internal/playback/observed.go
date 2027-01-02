package playback

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// ResumedTracks is the probe a detail page may show for the release Prepare
// would still open. The key is the viewer plus the profile selection key
// ResumeFor already stores, not a client id and not a clock.
//
// A hit requires all of: this viewer's resume row, the same profile
// selection key, the source preference still allowing that protocol, the
// release not blocked, and a probe row for that same release whose NZB
// hash and file size still match. Saving a different release deletes the
// previous probe, so track ids from the old file cannot be served.
// Another viewer's row is never read. External subtitle URLs are stripped
// on save. There is no separate TTL; when the resume row stops being the
// next Prepare, the tracks stop too.
func (m *Manager) ResumedTracks(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps) (core.MediaInfo, string, bool) {
	info, rel, _, ok := m.ResumedVersion(ctx, user, key, caps)
	if !ok {
		return core.MediaInfo{}, "", false
	}
	return info, rel.ID, true
}

// ResumedVersion returns the persisted probe, release record, and version
// selector ("" for Auto, non-empty for an explicit non-Auto version slot) of
// the viewer's stored resume row for key.
func (m *Manager) ResumedVersion(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps) (core.MediaInfo, core.Release, string, bool) {
	return m.resumedVersion(ctx, user, key, nil, caps)
}

// ResumedVersionForTitle is ResumedVersion when the caller already holds the
// projected title, avoiding per-item catalogue lookups on list and tile renders.
func (m *Manager) ResumedVersionForTitle(ctx context.Context, user *core.User, title *core.Title, caps core.ClientCaps) (core.MediaInfo, core.Release, string, bool) {
	if title == nil {
		return core.MediaInfo{}, core.Release{}, "", false
	}
	return m.resumedVersion(ctx, user, title.Key, title, caps)
}

func (m *Manager) resumedVersion(ctx context.Context, user *core.User, key core.RatingKey, known *core.Title, caps core.ClientCaps) (core.MediaInfo, core.Release, string, bool) {
	rp := m.resumedPoint(ctx, user, key, known, caps)
	if rp == nil {
		return core.MediaInfo{}, core.Release{}, "", false
	}
	info, described, _ := m.resumedFacts(ctx, user.ID, key, rp, caps)
	if !described || m.ownFileSince(ctx, user, key, known, caps, rp) {
		return core.MediaInfo{}, core.Release{}, "", false
	}
	return info, rp.Release, rp.VersionSelector, true
}

// AddResume names in req the copy played last where Play goes on with it, and returns
// what is known of its tracks. A half watched title keeps its copy also when that is
// nothing.
func (m *Manager) AddResume(ctx context.Context, req *core.ResolveRequest) core.MediaInfo {
	if req.User == nil || req.Title == nil {
		return core.MediaInfo{}
	}
	key := req.Title.Key
	rp := m.resumedPoint(ctx, req.User, key, req.Title, req.Client)
	if rp == nil {
		return core.MediaInfo{}
	}
	info, described, goesOn := m.resumedFacts(ctx, req.User.ID, key, rp, req.Client)
	halfWatched := goesOn && m.ResumeInProgress(ctx, req.User.ID, key)
	if !described && !halfWatched || m.ownFileSince(ctx, req.User, key, req.Title, req.Client, rp) {
		return core.MediaInfo{}
	}
	played := rp.Release
	req.PlayedRelease, req.PlayedSelector, req.PlayedReleaseRecord, req.ResumePlayback = played.ID, rp.VersionSelector, &played, halfWatched
	return info
}

// resumedPoint is the copy played last when a new Play may still open it.
func (m *Manager) resumedPoint(ctx context.Context, user *core.User, key core.RatingKey, known *core.Title, caps core.ClientCaps) *ResumePoint {
	if user == nil || user.ID <= 0 {
		return nil
	}
	// A list often has no resume at all for most of its cards. Only
	// resolve the current library profile after finding a remembered release.
	point, err := m.resumePointForTitle(ctx, user, key, known, false)
	if err != nil || point == nil {
		return nil
	}
	profile := m.selectReadProfile(ctx, caps, user, key)
	rp, err := m.resumeForProfile(ctx, user, key, known, caps, point, profile)
	if rp == nil && err == nil && !caps.Remote && m.deps.SelectProfile != nil {
		// A client behind a Docker bridge or LAN subnet may send location=wan
		// on /decision while /library/metadata carries no location query param.
		rcaps := caps
		rcaps.Remote = true
		limit := m.config().Transcode.RemoteMaxBitrateKbps
		if limit > 0 && (rcaps.MaxBitrateKbps == 0 || limit < rcaps.MaxBitrateKbps) {
			rcaps.MaxBitrateKbps = limit
		}
		if remote := m.selectReadProfile(ctx, rcaps, user, key); profileKey(remote) != profileKey(profile) {
			rp, err = m.resumeForProfile(ctx, user, key, known, rcaps, point, remote)
		}
	}
	if err != nil || rp == nil || rp.Release.ID == "" || rp.payloadHash() == "" || m.releaseNeedsStallVerification(key, rp.Release.ID) ||
		m.autoMovedOn(ctx, user, key, caps, rp) {
		return nil
	}
	return rp
}

// resumedFacts is what is known of the tracks of rp. usable is false when they show
// that this device can no longer play it.
func (m *Manager) resumedFacts(ctx context.Context, userID int64, key core.RatingKey, rp *ResumePoint, caps core.ClientCaps) (info core.MediaInfo, described, usable bool) {
	facts := m.persistedProbeInfoHash(ctx, userID, key, rp.Release.ID, rp.payloadHash())
	if facts != nil && facts.releaseID == rp.Release.ID && !facts.info.Estimated && facts.info.HasPlayableMedia() && len(facts.info.Streams) != 0 {
		described = rememberedInfoCodecCurrent(facts.info, caps)
		info = facts.info
		info.Keyframes, info.KeyframesSource = nil, ""
		return info, described, described
	}
	// Check active/prepared sessions for this viewer + title + release as well.
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if s == nil || s.closed || s.ident.userID != userID || s.ident.key != key {
			continue
		}
		if g := s.current(); g != nil && g.releaseID() == rp.Release.ID {
			if sanitized, ok := persistedProbeFacts(g.infoSnapshot()); ok && rememberedInfoCodecCurrent(sanitized, caps) {
				sanitized.Keyframes, sanitized.KeyframesSource = nil, ""
				return sanitized, true, true
			}
		}
	}
	return core.MediaInfo{}, false, true
}

type preloadedBlocksKey struct{}

func withPreloadedBlocks(ctx context.Context, blocks map[string]bool) context.Context {
	if len(blocks) == 0 {
		return ctx
	}
	if prev, ok := ctx.Value(preloadedBlocksKey{}).(map[string]bool); ok {
		merged := make(map[string]bool, len(prev)+len(blocks))
		for k, v := range prev {
			merged[k] = v
		}
		for k, v := range blocks {
			merged[k] = v
		}
		return context.WithValue(ctx, preloadedBlocksKey{}, merged)
	}
	return context.WithValue(ctx, preloadedBlocksKey{}, blocks)
}

func preloadedReleaseBlocked(ctx context.Context, id string) (bool, bool) {
	if id == "" {
		return false, false
	}
	blocks, ok := ctx.Value(preloadedBlocksKey{}).(map[string]bool)
	if !ok {
		return false, false
	}
	blocked, found := blocks[id]
	return blocked, found
}

// PreloadResumes batches playback_resume, playback_probe, and resolver_bad
// reads for a rendered page of playable titles so ResumedTracks performs
// bounded batch queries instead of per-item lookups. It returns the enriched
// context and the keys that currently have a live or persisted resume point.
func (m *Manager) PreloadResumes(ctx context.Context, user *core.User, keys []core.RatingKey) (context.Context, []core.RatingKey) {
	if user == nil || user.ID <= 0 || len(keys) == 0 {
		return ctx, nil
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	if m.resume == nil {
		return ctx, nil
	}
	seen := make(map[core.RatingKey]bool, len(keys))
	uniqueKeys := make([]core.RatingKey, 0, len(keys))
	for _, k := range keys {
		if k > 0 && !seen[k] {
			seen[k] = true
			uniqueKeys = append(uniqueKeys, k)
		}
	}
	if len(uniqueKeys) == 0 {
		return ctx, nil
	}

	records := make(map[core.RatingKey]resumeRecord)
	if m.resume.db != nil {
		queryOK := true
		ids := make([]int64, len(uniqueKeys))
		for i, key := range uniqueKeys {
			ids[i] = int64(key)
		}
		encoded, _ := json.Marshal(ids)
		keyRows := "SELECT value FROM json_each(?)"
		if store.DialectOf(m.resume.db) == store.Postgres {
			keyRows = "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))"
		}
		rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, m.resume.db), `SELECT `+resumeColumns+` FROM playback_resume WHERE user_id=? AND rating_key IN (`+keyRows+`)`, user.ID, string(encoded))
		if err != nil {
			queryOK = false
		} else {
			for rows.Next() {
				rec, err := scanResume(rows)
				if err != nil {
					queryOK = false
					break
				}
				records[rec.key] = rec
			}
			queryOK = queryOK && rows.Err() == nil
			rows.Close()
		}
		if !queryOK && reqmemo.PageSnapshot(ctx) {
			// The page still has live resume state. Avoid a point read for
			// every card after the bounded storage read failed.
			clear(records)
		}
		if queryOK || reqmemo.PageSnapshot(ctx) {
			for _, k := range uniqueKeys {
				if rec, ok := records[k]; ok {
					cp := rec
					_, _ = reqmemo.Do(ctx, resumeMemoKey(user.ID, k), func() (*resumeRecord, error) {
						return &cp, nil
					})
				} else {
					_, _ = reqmemo.Do(ctx, resumeMemoKey(user.ID, k), func() (*resumeRecord, error) {
						return nil, nil
					})
				}
			}
		}
	}

	type resumeCandidate struct {
		key       core.RatingKey
		releaseID string
		hash      string
		file      string // the GUID of a file of the owner's Local folders
	}
	var (
		candidates  []resumeCandidate
		matchedKeys []core.RatingKey
		releaseIDs  []string
		seenRel     = map[string]bool{}
	)
	addReleaseID := func(id string) {
		if id != "" && !seenRel[id] {
			seenRel[id] = true
			releaseIDs = append(releaseIDs, id)
		}
	}
	for _, k := range uniqueKeys {
		if live := m.resume.livePoint(user.ID, k); live != nil {
			candidates = append(candidates, resumeCandidate{
				key:       k,
				releaseID: live.Release.ID,
				hash:      live.payloadHash(),
				file:      ownFileGUID(live.Release),
			})
			matchedKeys = append(matchedKeys, k)
			addReleaseID(live.Release.ID)
			continue
		}
		if rec, ok := records[k]; ok {
			candidates = append(candidates, resumeCandidate{
				key:       k,
				releaseID: rec.releaseID,
				hash:      rec.nzbHash,
				file:      ownFileGUID(rec.release),
			})
			matchedKeys = append(matchedKeys, k)
			addReleaseID(rec.releaseID)
		}
	}
	if m.deps.ClosedFiles.Limits(ctx, user) {
		var files []string
		for _, c := range candidates {
			if c.file != "" {
				files = append(files, c.file)
			}
		}
		if len(files) > 0 {
			// Judged here for the whole page; each title's read finds the answer.
			closed := m.deps.ClosedFiles(ctx, user, files)
			candidates = slices.DeleteFunc(candidates, func(c resumeCandidate) bool { return closed[c.file] })
			matchedKeys = matchedKeys[:0]
			for _, c := range candidates {
				matchedKeys = append(matchedKeys, c.key)
			}
		}
	}
	if len(candidates) == 0 {
		return ctx, nil
	}

	if batcher, ok := m.deps.Resolver.(core.ReleaseBatchBlockChecker); ok && len(releaseIDs) > 0 {
		blocked, err := batcher.ReleasesBlocked(ctx, releaseIDs)
		if err == nil {
			ctx = withPreloadedBlocks(ctx, blocked)
		} else if reqmemo.PageSnapshot(ctx) {
			// Point checks already treat an unreadable blocklist as blocked.
			blocked = make(map[string]bool, len(releaseIDs))
			for _, id := range releaseIDs {
				blocked[id] = true
			}
			ctx = withPreloadedBlocks(ctx, blocked)
			return ctx, nil
		}
	}

	if m.resume.db != nil {
		// candidates already contains at most one selection per rating key.
		// Drive exact primary-key lookups from that page. A user/key IN list
		// can walk the viewer's history and read JSON for unrelated releases.
		var wanted []resumeCandidate
		for _, c := range candidates {
			if c.releaseID != "" && c.hash != "" && m.resume.liveProbeHash(user.ID, c.key, c.releaseID, c.hash) == nil {
				wanted = append(wanted, c)
			}
		}
		if len(wanted) > 0 {
			probes := map[string]*probeCache{}
			probeOK := true
			type probeKey struct {
				Key  int64  `json:"k"`
				Rel  string `json:"r"`
				Hash string `json:"h"`
			}
			keys := make([]probeKey, len(wanted))
			for i, c := range wanted {
				keys[i] = probeKey{int64(c.key), c.releaseID, c.hash}
			}
			encoded, _ := json.Marshal(keys)
			keyRows := `SELECT json_extract(value,'$.k'), json_extract(value,'$.r'), json_extract(value,'$.h') FROM json_each(?)`
			if store.DialectOf(m.resume.db) == store.Postgres {
				keyRows = `SELECT k,r,h FROM json_to_recordset(CAST(? AS JSON)) AS item(k BIGINT,r TEXT,h TEXT)`
			}
			rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, m.resume.db), `WITH wanted(k,rel,h) AS (`+keyRows+`)
				SELECT p.rating_key, p.release_id, p.nzb_hash, p.size, p.info_json
				FROM wanted w CROSS JOIN playback_probe p
				WHERE p.user_id=? AND p.rating_key=w.k AND p.release_id=w.rel AND p.nzb_hash=w.h`, string(encoded), user.ID)
			if err != nil {
				probeOK = false
			} else {
				for rows.Next() {
					var rk, size int64
					var relID, hash, raw string
					if err := rows.Scan(&rk, &relID, &hash, &size, &raw); err != nil {
						probeOK = false
						break
					}
					if pc := decodeStoredProbeRow(relID, hash, size, raw); pc != nil {
						probes[probeInfoMemoKey(user.ID, core.RatingKey(rk), relID, hash)] = pc
					}
				}
				probeOK = probeOK && rows.Err() == nil
				rows.Close()
			}
			if !probeOK && reqmemo.PageSnapshot(ctx) {
				clear(probes)
			}
			if probeOK || reqmemo.PageSnapshot(ctx) {
				for _, c := range candidates {
					if c.releaseID == "" || c.hash == "" || m.resume.liveProbeHash(user.ID, c.key, c.releaseID, c.hash) != nil {
						continue
					}
					memoKey := probeInfoMemoKey(user.ID, c.key, c.releaseID, c.hash)
					val := probes[memoKey]
					_, _ = reqmemo.Do(ctx, memoKey, func() (*probeCache, error) {
						return val, nil
					})
				}
			}
		}
	}

	return ctx, matchedKeys
}

// ObservedMedia is historical evidence, not a promise about the next selected release.
// No provider, probe, source opening or keyframe loading is performed by this lookup.
type ObservedMedia struct {
	Info core.MediaInfo
	At   time.Time

	releaseJSON string // the stored release, for facts read from the database
}

// release is the copy the facts were read from; it is read only where a viewer
// may not have every library.
func (o *ObservedMedia) release() core.Release {
	var r core.Release
	_ = json.Unmarshal([]byte(o.releaseJSON), &r)
	return r
}

// ownFileGUID names the file of a copy from the owner's Local folders.
func ownFileGUID(r core.Release) string {
	if !r.OwnLocalFile() {
		return ""
	}
	return r.GUID
}

// ObservedMediaInfo returns this viewer's most recent exact probe only while it
// still matches their current resume release, payload hash and media size. Facts
// expire after 30 days and never cross viewer boundaries.
func (m *Manager) ObservedMediaInfo(ctx context.Context, user *core.User, key core.RatingKey) (*ObservedMedia, error) {
	if user == nil || user.ID <= 0 {
		return nil, nil
	}
	userID := user.ID
	// Avoid allocating/sorting full public session snapshots for every poster.
	m.mu.Lock()
	var matching []*session
	for _, session := range m.sessions {
		if session.ident.userID == userID && session.ident.key == key {
			matching = append(matching, session)
		}
	}
	m.mu.Unlock()
	var latest *ObservedMedia
	for _, session := range matching {
		session.mu.Lock()
		g, closed, started := session.cur, session.closed, session.startedAt
		session.mu.Unlock()
		if g == nil || closed {
			continue
		}
		info, ok := persistedProbeFacts(g.infoSnapshot())
		if ok && (latest == nil || started.After(latest.At)) && (g.res == nil || m.deps.ClosedFiles.Usable(ctx, user, g.res.Release)) {
			info.Chapters = nil
			latest = &ObservedMedia{Info: info, At: started}
		}
	}
	if latest != nil {
		return latest, nil
	}
	if m.resume == nil {
		return nil, nil
	}
	observed, err := m.resume.observedMedia(ctx, userID, key, m.now())
	if err != nil || observed == nil || !m.deps.ClosedFiles.Limits(ctx, user) {
		return observed, err
	}
	if !m.deps.ClosedFiles.Usable(ctx, user, observed.release()) {
		return nil, nil
	}
	return observed, nil
}

// ObservedMediaInfoMany batches ObservedMediaInfo across a page of titles so
// quality overlay badges scan active sessions once and query playback_probe +
// playback_resume once per page.
func (m *Manager) ObservedMediaInfoMany(ctx context.Context, user *core.User, keys []core.RatingKey) (map[core.RatingKey]*ObservedMedia, error) {
	out := make(map[core.RatingKey]*ObservedMedia, len(keys))
	if user == nil || user.ID <= 0 || len(keys) == 0 {
		return out, nil
	}
	userID := user.ID
	wanted := make(map[core.RatingKey]bool, len(keys))
	unique := make([]core.RatingKey, 0, len(keys))
	for _, k := range keys {
		if k > 0 && !wanted[k] {
			wanted[k] = true
			unique = append(unique, k)
		}
	}
	if len(unique) == 0 {
		return out, nil
	}

	var byKey map[core.RatingKey][]*session
	m.mu.Lock()
	for _, sess := range m.sessions {
		if sess != nil && sess.ident.userID == userID && wanted[sess.ident.key] {
			if byKey == nil {
				byKey = map[core.RatingKey][]*session{}
			}
			byKey[sess.ident.key] = append(byKey[sess.ident.key], sess)
		}
	}
	m.mu.Unlock()

	for k, sessions := range byKey {
		var latest *ObservedMedia
		for _, sess := range sessions {
			sess.mu.Lock()
			g, closed, started := sess.cur, sess.closed, sess.startedAt
			sess.mu.Unlock()
			if g == nil || closed {
				continue
			}
			info, ok := persistedProbeFacts(g.infoSnapshot())
			if ok && (latest == nil || started.After(latest.At)) && (g.res == nil || m.deps.ClosedFiles.Usable(ctx, user, g.res.Release)) {
				info.Chapters = nil
				latest = &ObservedMedia{Info: info, At: started}
			}
		}
		if latest != nil {
			out[k] = latest
		}
	}

	if m.resume == nil {
		return out, nil
	}
	missing := make([]core.RatingKey, 0, len(unique)-len(out))
	for _, k := range unique {
		if _, have := out[k]; !have {
			missing = append(missing, k)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	persisted, err := m.resume.observedMediaMany(ctx, userID, missing, m.now())
	if err != nil {
		return nil, err
	}
	var closed map[string]bool
	files := map[core.RatingKey]string{}
	if m.deps.ClosedFiles.Limits(ctx, user) {
		var guids []string
		for k, obs := range persisted {
			if guid := ownFileGUID(obs.release()); guid != "" {
				files[k] = guid
				guids = append(guids, guid)
			}
		}
		if len(guids) > 0 {
			closed = m.deps.ClosedFiles(ctx, user, guids)
		}
	}
	for k, obs := range persisted {
		if !closed[files[k]] {
			out[k] = obs
		}
	}
	return out, nil
}

func decodeObservedMediaRow(raw string, size, updated int64) *ObservedMedia {
	if len(raw) > maxPersistedProbeBytes {
		return nil
	}
	info, ok := decodePersistedProbe(raw)
	if !ok {
		return nil
	}
	facts, ok := persistedProbeFacts(info)
	if !ok || facts.Size != size {
		return nil
	}
	// Artwork consumers only need stream facts, never chapters or external paths.
	facts.Chapters = nil
	return &ObservedMedia{Info: facts, At: time.UnixMilli(updated)}
}

func (s *resumeStore) observedMedia(ctx context.Context, userID int64, key core.RatingKey, now time.Time) (*ObservedMedia, error) {
	var raw, release string
	var size, updated int64
	err := s.db.QueryRowContext(ctx, `SELECT p.info_json,p.size,p.updated_at,r.release_json FROM playback_probe p
 JOIN playback_resume r ON r.user_id=p.user_id AND r.rating_key=p.rating_key
 AND r.release_id=p.release_id AND r.nzb_hash=p.nzb_hash AND r.size=p.size
 WHERE p.user_id=? AND p.rating_key=? AND p.nzb_hash<>'' AND p.updated_at BETWEEN ? AND ?`,
		userID, key, now.Add(-30*24*time.Hour).UnixMilli(), now.UnixMilli()).Scan(&raw, &size, &updated, &release)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	observed := decodeObservedMediaRow(raw, size, updated)
	if observed != nil {
		observed.releaseJSON = release
	}
	return observed, nil
}

func (s *resumeStore) observedMediaMany(ctx context.Context, userID int64, keys []core.RatingKey, now time.Time) (map[core.RatingKey]*ObservedMedia, error) {
	out := make(map[core.RatingKey]*ObservedMedia)
	if s == nil || s.db == nil || len(keys) == 0 {
		return out, nil
	}
	lo := now.Add(-30 * 24 * time.Hour).UnixMilli()
	hi := now.UnixMilli()
	source, arg := store.IntegerKeyRows(store.DialectOf(s.db), keys)
	rows, err := s.db.QueryContext(ctx, `SELECT p.rating_key,p.info_json,p.size,p.updated_at,r.release_json FROM playback_probe p
 JOIN playback_resume r ON r.user_id=p.user_id AND r.rating_key=p.rating_key
 AND r.release_id=p.release_id AND r.nzb_hash=p.nzb_hash AND r.size=p.size
 WHERE p.user_id=? AND p.nzb_hash<>'' AND p.updated_at BETWEEN ? AND ? AND p.rating_key IN (`+source+`)`, userID, lo, hi, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var rk, size, updated int64
		var raw, release string
		if err := rows.Scan(&rk, &raw, &size, &updated, &release); err != nil {
			return nil, err
		}
		if obs := decodeObservedMediaRow(raw, size, updated); obs != nil {
			obs.releaseJSON = release
			k := core.RatingKey(rk)
			if prev := out[k]; prev == nil || obs.At.After(prev.At) {
				out[k] = obs
			}
		}
	}
	return out, rows.Err()
}
