package playback

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// maxPageWeighs bounds the title pages whose copy is weighed at one time, and the
// answers that are remembered.
const maxPageWeighs = 128

// searchWatcher tells when the search for a title that runs at this moment has ended.
type searchWatcher interface {
	SearchEnd(*core.Title) <-chan struct{}
}

// pageWeigh is the question whether Auto still takes the copy that a title page
// shows, which is the one played last.
type pageWeigh struct {
	first, done chan struct{} // answered from what is stored; and after the page's search
	told, final bool          // mu; a page waits for the first answer, for the last one
	kept        string        // mu; the release that Auto keeps
	renew       bool          // mu; the page showed another one than kept
}

// keeps notes the first answer.
func (m *Manager) keeps(w *pageWeigh, release, before string, showsAnother bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if isDone(w.first) {
		return
	}
	w.kept = release
	w.renew = release != "" && showsAnother && before != release
	close(w.first)
}

// WeighPlayed asks in the background whether Auto still takes the copy the viewer
// played last, for an opened title page that shows it. It compares what is stored
// and asks nobody. Only if Auto takes another copy is that one opened and measured,
// as for a title opened for the first time, and the Play that follows uses it. The
// page is told by ObserveDetailProbe.
func (m *Manager) WeighPlayed(user *core.User, caps core.ClientCaps, key core.RatingKey, page core.PlayedPage) bool {
	return m.weighPage(user, caps, key, page.ShowsAnother, func(*core.Title) <-chan struct{} { return page.Refilled })
}

// weighPage is WeighPlayed. searched returns the end of the search that the page has
// started for its versions, if it runs.
func (m *Manager) weighPage(user *core.User, caps core.ClientCaps, key core.RatingKey, showsAnother bool, searched func(*core.Title) <-chan struct{}) bool {
	cfg := m.config().Cache
	if _, ok := m.deps.Resolver.(preparedLeader); !ok || user == nil || caps.ClientID == "" || key.IsPluginKey() ||
		cfg.DisableSpeculation || cfg.Mode == "off" || cfg.SpeculativeWarming == "off" || cfg.DetailWarmup == "off" ||
		m.DetailBurst(user.ID, caps.ClientID, key) {
		return false
	}
	id := identity{userID: user.ID, clientID: caps.ClientID, key: key, surface: m.playbackSurface(string(caps.Protocol))}
	m.mu.Lock()
	defer m.mu.Unlock()
	last := m.pageWeighs[id]
	if m.closed || m.byIdent[id] != nil {
		return false
	}
	if last != nil && !isDone(last.done) {
		return true
	}
	if last == nil && len(m.pageWeighs) >= maxPageWeighs {
		for other, w := range m.pageWeighs {
			if isDone(w.done) {
				delete(m.pageWeighs, other)
				break
			}
		}
		if len(m.pageWeighs) >= maxPageWeighs {
			return false
		}
	}
	w := &pageWeigh{first: make(chan struct{}), done: make(chan struct{})}
	before := ""
	if last != nil {
		before = last.kept
	}
	if m.pageWeighs == nil {
		m.pageWeighs = map[identity]*pageWeigh{}
	}
	m.pageWeighs[id] = w
	viewer := *user
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer close(w.done)
		ctx, cancel := context.WithTimeout(m.ctx, 45*time.Second)
		defer cancel()
		kept := m.weighPlayed(ctx, id, &viewer, caps, searched, func(release string) { m.keeps(w, release, before, showsAnother) })
		m.keeps(w, "", "", false)
		m.mu.Lock()
		w.kept = kept
		m.mu.Unlock()
	}()
	return true
}

func isDone(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// weighPlayed returns the release played last if Auto keeps it.
func (m *Manager) weighPlayed(ctx context.Context, id identity, user *core.User, caps core.ClientCaps, searched func(*core.Title) <-chan struct{}, first func(string)) string {
	if !m.PlayReweighs(ctx, user, id.key) {
		return ""
	}
	title, err := m.deps.Catalog.Get(ctx, id.key)
	if err != nil || title == nil {
		return ""
	}
	profile := m.selectProfile(caps, user, id.key)
	viewer := m.effectiveResolveUser(ctx, *user)
	s := newSession(randomID(16), id, &viewer, caps, title, profileKey(profile), m.now())
	defer s.stopCancel()
	defer s.sources.seal()
	leader := m.deps.Resolver.(preparedLeader)
	weigh := func() (res *core.Resolution, leads bool) {
		res = m.resumeResolution(ctx, user, id.key, profile, caps, strings.TrimSpace(title.Language))
		if res == nil || m.ownerChoiceCovers(s, res.Release.ID) {
			return nil, true
		}
		req := core.ResolveRequest{Title: title, Client: caps, User: &viewer}
		return res, leader.PreparedLeads(core.WithIndexerPurpose(core.WithLocalResponse(ctx), core.IndexerPurposePlayback), req, res, true)
	}
	res, leads := weigh()
	stays := func() string {
		m.recordAuto(ctx, core.ResolveRequest{Title: title, Client: caps, User: &viewer}, res)
		first(res.Release.ID)
		return res.Release.ID
	}
	if leads && res != nil {
		stays()
		// The page's own search may name a better copy. Without one to wait for, another
		// search may be running, or has ended since the comparison.
		end := searched(title)
		if running, ok := m.deps.Resolver.(searchWatcher); ok && end == nil {
			end = running.SearchEnd(title)
		}
		if end != nil {
			select {
			case <-end:
			case <-ctx.Done():
				return res.Release.ID
			}
		}
		res, leads = weigh()
	}
	if res == nil || ctx.Err() != nil {
		return ""
	}
	if leads {
		return res.Release.ID
	}
	answer := make(chan bool, 1)
	for {
		// The page may be preparing the copy played last at this moment.
		m.mu.Lock()
		preparing := m.warm[id]
		m.mu.Unlock()
		if preparing != nil && preparing.finished != nil {
			select {
			case <-preparing.finished:
			case <-ctx.Done():
				return ""
			}
		}
		if m.prewarm(m.ctx, user, id.key, caps, core.PrewarmOptions{Reason: core.PrewarmDetail, PlayIntent: true, MetadataOnly: true,
			Reweigh: func(kept bool) { answer <- kept }}, true, false, nil) == core.PrewarmScheduled {
			break
		}
		m.mu.Lock()
		begun := m.warm[id]
		m.mu.Unlock()
		if begun == nil || begun == preparing {
			return ""
		}
	}
	select {
	case kept := <-answer:
		if !kept {
			return ""
		}
		// What stayed is what the page had prepared, which may be another copy
		// than the one played last.
		var held *core.Resolution
		m.mu.Lock()
		if e := m.warm[id]; e != nil && isDone(e.done) {
			held = e.res
		}
		m.mu.Unlock()
		if held != nil && held.Release.ID != res.Release.ID {
			m.recordAuto(ctx, core.ResolveRequest{Title: title, Client: caps, User: &viewer}, held)
			return ""
		}
		return stays()
	case <-ctx.Done():
	}
	return ""
}

// recordAuto tells the resolver which copy Auto takes, for the version menu.
func (m *Manager) recordAuto(ctx context.Context, req core.ResolveRequest, res *core.Resolution) {
	if note := m.autoNote(ctx, req, res); note != nil {
		note()
	}
}

// autoNote looks up what recordAuto writes, and returns the write, which only
// touches memory.
func (m *Manager) autoNote(ctx context.Context, req core.ResolveRequest, res *core.Resolution) func() {
	if observer, ok := m.deps.Resolver.(interface {
		PrepareDeliveredAutoNote(context.Context, core.ResolveRequest, *core.Resolution) func()
	}); ok {
		return observer.PrepareDeliveredAutoNote(ctx, req, res)
	}
	return nil
}

// autoMovedOn reports that Auto was weighed for an opened page after played was
// last played, and takes another copy, whose tracks are known.
func (m *Manager) autoMovedOn(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, played *ResumePoint) bool {
	if !core.IsAutoVersionSelector(played.VersionSelector) {
		return false
	}
	m.dropReplacedWarm(ctx, user, key)
	var profile string
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, e := range m.warm {
		if id.userID != user.ID || id.key != key || !now.Before(e.expires) || !e.hasExactProbe() || !e.reweighed || e.detailOnly ||
			e.res == nil || e.res.Release.ID == played.Release.ID || !played.UpdatedAt.Before(e.resolvedAt) {
			continue
		}
		if id.clientID == caps.ClientID || id.clientID == frontend.PlaybackClientID(caps.Protocol, caps.ClientID) {
			return true
		}
		if caps.Protocol == "plex" || m.deps.SelectProfile == nil {
			continue
		}
		if profile == "" {
			profile = profileKey(m.selectReadProfile(ctx, caps, user, key))
		}
		if e.profileKey == profile {
			return true
		}
	}
	return false
}
