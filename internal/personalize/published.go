package personalize

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/homepublish"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func (e *Engine) publishRecommendationModel(ctx context.Context, id int64, m, previous *userModel) (uint64, error) {
	if m.degraded && !slices.ContainsFunc(m.rows, func(row *candRow) bool { return !candRowEmpty(row) }) {
		return 0, core.ErrNotAvailable
	}
	if previous != nil && m.degraded &&
		previous.catalogRulesRevision == m.catalogRulesRevision &&
		previous.preferenceSignature == m.preferenceSignature {
		m.rows = mergeDegradedModelRows(m.rows, previous.rows)
	}
	ts := m.taste
	encodeEvidence := func(v *Evidence) *outputEvidence { return mapOutputPointer(v, encodeOutputEvidence) }
	detail := outputTasteDetail{
		People:        mapOutputValues(ts.People, encodeOutputPerson),
		Evidence:      mapOutput(ts.Evidence, encodeOutputEvidence),
		Overrides:     mapOutput(ts.Overrides, encodeOutputTasteOverride),
		PlaybackByKey: mapOutputValues(ts.playbackByKey, encodeEvidence),
		EvidenceByKey: mapOutputValues(ts.evidenceByKey, encodeEvidence),
	}
	scope := modelOutputScope(id)
	artifacts := []homepublish.Artifact{
		{Kind: modelOutputKind, Scope: scope, Value: encodeOutputModel(m), ViewerID: max(0, id)},
		{Kind: tasteDetailOutputKind, Scope: scope, Value: detail, ViewerID: max(0, id)},
	}
	var version uint64
	err := store.RetryWrite(ctx, e.opts.BuildTimeout, func(attempt context.Context) error {
		var err error
		version, err = homepublish.PublishAll(attempt, e.opts.DB, m.publishedInputAt, artifacts...)
		return err
	})
	return version, err
}

const modelOutputKind = "recommendations-v1"

func modelOutputScope(id int64) string { return strconv.FormatInt(id, 10) }

func (e *Engine) loadPublishedModel(ctx context.Context, id int64) (*userModel, error) {
	if e.opts.DB == nil {
		return nil, nil
	}
	e.mu.Lock()
	previous := e.models[id]
	e.mu.Unlock()
	var known uint64
	if previous != nil {
		known = previous.version
	}
	var output outputModel
	stamp, err := homepublish.Read(ctx, e.opts.DB, modelOutputKind, modelOutputScope(id), known, &output)
	if err != nil {
		return previous, err
	}
	invalid := stamp.Invalid || stamp.Revision != known && stamp.Revision != 0 && output.Taste.Affinities == nil
	if (stamp.Revision == 0 || invalid) && previous != nil && !previous.publishedInputAt.IsZero() {
		e.mu.Lock()
		if e.models[id] == previous {
			delete(e.models, id)
			delete(e.pageModels, id)
		}
		replacement := e.models[id]
		e.mu.Unlock()
		return replacement, nil
	}
	if stamp.Revision == known || stamp.Revision == 0 || invalid {
		return previous, nil
	}
	model := decodeOutputModel(&output)
	model.version, model.publishedInputAt = stamp.Revision, stamp.At
	model.user.ID = id
	model.librarySource = e.libraryCandidateSource()
	e.mu.Lock()
	if current := e.models[id]; current == nil || current.version < model.version {
		e.models[id] = model
		delete(e.pageModels, id)
		if id == genericID {
			clear(e.pageModels)
		}
	} else {
		model = current
	}
	e.mu.Unlock()
	return model, nil
}

func (e *Engine) readPublishedModel(ctx context.Context, id int64) {
	_, err := reqmemo.Do(ctx, fmt.Sprintf("personalize:published:%p:%d", e, id), func() (*userModel, error) {
		return e.loadPublishedModel(ctx, id)
	})
	if err != nil && ctx.Err() == nil {
		e.log.Debug("personalize: read published recommendations", "viewer", id, "err", err)
	}
}

func (e *Engine) loadPageModels(ctx context.Context, id int64) {
	if id > 0 {
		e.readPublishedModel(ctx, id)
	}
	e.readPublishedModel(ctx, genericID)
	revision, err := e.libraryInput(ctx)
	if err != nil {
		return
	}
	e.mu.Lock()
	viewer, shared := e.models[id], e.models[genericID]
	e.mu.Unlock()
	if viewer != nil && (viewer.libraryRevision < revision || e.watchMembershipChanged(ctx, id, viewer.watchMembership)) {
		e.ensureModel(id)
	}
	if shared != nil && shared.libraryRevision < revision {
		e.ensureModel(genericID)
	}
}

// Detect a committed watch change whose notification was missed, including
// a restart between a watch write and its debounced build. Progress samples
// that leave membership unchanged do not trigger builds on their own.
func (e *Engine) watchMembershipChanged(ctx context.Context, id int64, published uint64) bool {
	if id <= 0 || e.opts.DB == nil {
		return false
	}
	membership, err := reqmemo.Do(ctx, fmt.Sprintf("personalize:watch-input:%p:%d", e, id), func() (uint64, error) {
		var revision uint64
		err := e.opts.DB.QueryRowContext(ctx, `
SELECT COALESCE((SELECT membership FROM state_watch_listing WHERE user_id = ?), 0)`, id).Scan(&revision)
		return revision, err
	})
	return err == nil && membership != published
}

const statsOutputKind = "ranking-stats-v1"
const statsTTL = 10 * time.Minute

type outputArm struct{ Shows, Reward float64 }

func (e *Engine) statsFor(ctx context.Context, viewerID int64) *statsSnapshot {
	snapshot, _ := reqmemo.Do(ctx, fmt.Sprintf("personalize:ranking-stats:%p:%d", e, viewerID), func() (*statsSnapshot, error) {
		var global, viewer map[string]outputArm
		stamp, err := homepublish.ReadWithScope(ctx, e.opts.DB, statsOutputKind, modelOutputScope(viewerID), &global, &viewer)
		if err != nil {
			return nil, err
		}
		if stamp.Invalid {
			e.invalidateStats()
			return nil, nil
		}
		decode := func(v outputArm) arm { return arm{shows: v.Shows, reward: v.Reward} }
		return &statsSnapshot{revision: stamp.Revision, at: stamp.At, global: mapOutputValues(global, decode),
			users: map[int64]map[string]arm{viewerID: mapOutputValues(viewer, decode)}}, nil
	})
	if snapshot != nil && e.now().Sub(snapshot.at) < statsTTL {
		return snapshot
	}
	e.statsMu.Lock()
	if !e.statsLoading && !time.Now().Before(e.statsRefreshAt) {
		e.mu.Lock()
		if !e.closed {
			e.statsLoading = true
			e.work.Add()
			e.wg.Go(func() {
				defer e.work.Done()
				ctx, cancel := context.WithTimeout(store.WithBackgroundDB(e.ctx), e.opts.BuildTimeout)
				defer cancel()
				e.refreshPublishedStats(ctx)
				e.statsMu.Lock()
				e.statsLoading = false
				e.statsRefreshAt = time.Now().Add(modelRetryDelay)
				e.statsMu.Unlock()
			})
		}
		e.mu.Unlock()
	}
	e.statsMu.Unlock()
	if snapshot != nil {
		return snapshot
	}
	return &statsSnapshot{}
}

func (e *Engine) refreshPublishedStats(ctx context.Context) {
	if !e.statsBuildMu.TryLock() {
		return
	}
	defer e.statsBuildMu.Unlock()
	unlock, acquired, err := store.TrySessionLock(ctx, e.opts.DB, "home-ranking-stats")
	if err != nil || !acquired {
		return
	}
	if unlock != nil {
		defer unlock()
	}
	var previous map[string]outputArm
	stamp, err := homepublish.Read(ctx, e.opts.DB, statsOutputKind, "", 0, &previous)
	e.statsMu.Lock()
	forced := e.statsInvalidated
	e.statsMu.Unlock()
	if err != nil || stamp.Revision != 0 && e.now().Sub(stamp.At) < statsTTL && forced.IsZero() {
		return
	}
	snapshot, err := e.computeStats(ctx)
	if err != nil {
		e.log.Debug("personalize: row stats failed", "err", err)
		return
	}
	encode := func(v arm) outputArm { return outputArm{Shows: v.shows, Reward: v.reward} }
	artifacts := make([]homepublish.Artifact, 0, len(snapshot.users)+1)
	artifacts = append(artifacts, homepublish.Artifact{Kind: statsOutputKind, Value: mapOutputValues(snapshot.global, encode)})
	for id, stats := range snapshot.users {
		artifacts = append(artifacts, homepublish.Artifact{Kind: statsOutputKind, Scope: modelOutputScope(id),
			Value: mapOutputValues(stats, encode), ViewerID: id})
	}
	snapshot.revision, err = homepublish.ReplaceKind(ctx, e.opts.DB, statsOutputKind, snapshot.at, artifacts...)
	if err != nil {
		e.log.Debug("personalize: publish row stats", "err", err)
		return
	}
	e.statsMu.Lock()
	if e.statsInvalidated == forced {
		e.statsInvalidated = time.Time{}
	}
	e.statsMu.Unlock()
}

const ownerOutputKind = "owner-rows-v1"

type outputOwnerRows struct {
	Day       string
	NextRetry time.Time
	Partial   bool
	Rows      []outputCollectionRow
}

func (e *Engine) readPublishedOwner(ctx context.Context, key string, known uint64) (outputOwnerRows, homepublish.Stamp, error) {
	var output outputOwnerRows
	stamp, err := homepublish.Read(ctx, e.opts.DB, ownerOutputKind, key, known, &output)
	return output, stamp, err
}

// Caller holds e.mu.
func (e *Engine) installPublishedOwner(ent *ownerEntry, output outputOwnerRows, stamp homepublish.Stamp, goodPrefix string, placed []string, scopes map[string]core.CollectionRowScopes) {
	ent.published, ent.at, ent.rows, ent.partial = stamp.Revision, stamp.At, mapOutput(output.Rows, decodeOutputCollectionRow), output.Partial
	ent.nextRetry = output.NextRetry
	for _, id := range placed {
		key := ownerRowSourceKey(goodPrefix+id, scopes[id].CacheKey)
		e.ownerGood[key] = ownerGoodEntry{gone: true, day: output.Day, nextRetry: ent.nextRetry}
	}
	for _, row := range ent.rows {
		key := ownerRowSourceKey(goodPrefix+row.CollectionID, scopes[row.CollectionID].CacheKey)
		e.ownerGood[key] = ownerGoodEntry{row: row, at: stamp.At, day: output.Day, nextRetry: ent.nextRetry, outcome: core.RowRefreshComplete}
	}
	e.ownerVer++
}

func (e *Engine) refreshOwnerPublication(key, durableKey, goodPrefix string, user *core.User, hc core.HubContext, ent *ownerEntry, placed []string, scopes map[string]core.CollectionRowScopes) {
	defer func() {
		e.mu.Lock()
		ent.loading = false
		if ent.nextRetry.IsZero() || !e.now().Before(ent.nextRetry) {
			ent.nextRetry = e.now().Add(ownerRowsRetryTTL)
		}
		close(ent.done)
		e.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(store.WithBackgroundDB(e.ctx), e.opts.BuildTimeout)
	defer cancel()
	unlock, acquired, err := store.TrySessionLock(ctx, e.opts.DB, "home-owner:"+durableKey)
	if err != nil || !acquired {
		return
	}
	if unlock != nil {
		defer unlock()
	}
	e.mu.Lock()
	known := ent.published
	e.mu.Unlock()
	latest, stamp, err := e.readPublishedOwner(ctx, durableKey, known)
	if err != nil {
		return
	}
	e.mu.Lock()
	if e.owner[key] != ent {
		e.mu.Unlock()
		return
	}
	if stamp.Revision > ent.published && stamp.Revision != known {
		e.installPublishedOwner(ent, latest, stamp, goodPrefix, placed, scopes)
	}
	if stamp.Invalid {
		for _, id := range placed {
			sourceKey := ownerRowSourceKey(goodPrefix+id, scopes[id].CacheKey)
			source := e.ownerGood[sourceKey]
			source.nextRetry = time.Time{}
			e.ownerGood[sourceKey] = source
		}
	}
	fresh := !stamp.Invalid && !ent.at.IsZero() && e.now().Before(ent.nextRetry)
	e.mu.Unlock()
	if fresh {
		return
	}

	e.fetchOwnerRows(key, goodPrefix, user, hc, ent, placed, scopes)
	e.mu.Lock()
	at, retry, partial, usable := ent.at, ent.nextRetry, ent.partial, e.owner[key] == ent
	var rows []core.CollectionRow
	for _, id := range placed {
		source := e.ownerGood[ownerRowSourceKey(goodPrefix+id, scopes[id].CacheKey)]
		if !source.gone && !source.at.IsZero() {
			rows = append(rows, source.row)
		}
	}
	e.mu.Unlock()
	if !usable || partial && len(rows) == 0 {
		return
	}
	output := outputOwnerRows{Day: hc.Now.Format("2006-01-02"), NextRetry: retry, Partial: partial,
		Rows: mapOutput(rows, encodeOutputCollectionRow)}
	revision, err := homepublish.PublishAll(ctx, e.opts.DB, at, homepublish.Artifact{Kind: ownerOutputKind, Scope: durableKey, Value: output, ViewerID: user.ID})
	if err == nil {
		e.mu.Lock()
		ent.published = max(ent.published, revision)
		e.mu.Unlock()
	}
	if err != nil && ctx.Err() == nil {
		e.log.Debug("personalize: publish owner rows", "err", err)
	}
}

func (e *Engine) libraryInput(ctx context.Context) (uint64, error) {
	if e.opts.DB == nil {
		return 0, nil
	}
	return reqmemo.Do(ctx, fmt.Sprintf("personalize:library-input:%p", e), func() (uint64, error) {
		return homepublish.LibraryRevision(ctx, e.opts.DB)
	})
}

// LibraryChanged is called after library writes. It schedules only locally
// used viewers; other viewers keep their last output until their next use.
func (e *Engine) LibraryChanged() {
	ctx, cancel := context.WithTimeout(store.WithBackgroundDB(e.ctx), e.opts.BuildTimeout)
	defer cancel()
	if err := homepublish.LibraryChanged(ctx, e.opts.DB); err != nil {
		if ctx.Err() == nil {
			e.log.Warn("personalize: record library change", "err", err)
		}
		return
	}
	e.mu.Lock()
	ids := make([]int64, 0, len(e.users))
	for id := range e.users {
		if id > 0 {
			ids = append(ids, id)
		}
	}
	sharedUsed := e.models[genericID] != nil || e.flights[genericID] != nil
	e.mu.Unlock()
	for _, id := range ids {
		// The worker checks the committed library revision before building.
		e.queueModel(id, false, true, false, time.Time{})
	}
	if sharedUsed {
		e.queueModel(genericID, false, true, false, time.Time{})
	}
}
