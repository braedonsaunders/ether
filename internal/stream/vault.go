package stream

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// OpenRecord uses the parsed posting and an optional previously learned mapping.
func (e *Engine) OpenRecord(ctx context.Context, releaseID string, rec *vault.Record) (core.MediaSource, error) {
	return e.openRecord(ctx, releaseID, releaseID, rec, nil)
}

// OpenRecordAlias uses the same cache ID and slot ordering as playback and preload.
// A narrowed payload is needed only when the resolver selected a subset of the posting.
func (e *Engine) OpenRecordAlias(ctx context.Context, releaseID, feedbackID string, rec *vault.Record, target []byte) (core.MediaSource, error) {
	return e.openRecord(ctx, releaseID, feedbackID, rec, target)
}

func (e *Engine) openRecord(ctx context.Context, releaseID, feedbackID string, rec *vault.Record, target []byte) (core.MediaSource, error) {
	if e.ctx.Err() != nil {
		return nil, ErrClosed
	}
	if rec == nil || rec.NZB == nil {
		return nil, ErrNoPlayableFile
	}
	if rec.NZB.HasExecutablePayload() {
		return nil, core.ErrNotMediaFile
	}
	doc := *rec.NZB
	if rec.Password != "" {
		doc.Meta = maps.Clone(doc.Meta)
		if doc.Meta == nil {
			doc.Meta = map[string][]string{}
		}
		doc.Meta["password"] = []string{rec.Password}
	}
	key := rec.Key
	if key == "" {
		for _, f := range doc.Files {
			if f == nil {
				return nil, ErrCorrupt
			}
		}
		key = vault.ContentKey(&doc)
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s", key, doc.MetaValue(nzb.MetaEpisode), doc.MetaValue(nzb.MetaMovie), doc.MetaValue(nzb.MetaNonVideo), doc.Password())))
	id := fmt.Sprintf("vault-%x/%s/%x", digest, feedbackID, sha256.Sum256(target))
	if rel := e.cachedRelease(id, releaseID, feedbackID); rel != nil {
		return e.openRelease(ctx, releaseID, feedbackID, rel)
	}
	rel, err := e.recordRelease(rec, &doc, id, feedbackID, target)
	if err != nil {
		return nil, err
	}
	rel = e.retainRelease(rel, releaseID, feedbackID)
	return e.openRelease(ctx, releaseID, feedbackID, rel)
}

// recordRelease is the release state id of a record whose posting is doc, with
// the record's own files, narrowed to target when that is given.
func (e *Engine) recordRelease(rec *vault.Record, doc *nzb.NZB, id, feedbackID string, target []byte) (*release, error) {
	doc.Files = make([]*nzb.File, len(rec.NZB.Files))
	for i, f := range rec.NZB.Files {
		if f == nil {
			return nil, ErrCorrupt
		}
		copyFile := *f
		doc.Files[i] = &copyFile
	}
	// Older vault records may have been parsed before every layout had a
	// representative. Rebuild their fallbacks while holding private File values.
	nzb.MergeReposts(doc.Files, nzb.RepostRepresentatives(doc.Files))
	rel := newRelease(e, id, doc)
	rel.saved = rec.Layout
	rel.feedbackID = feedbackID
	for _, pf := range rel.files {
		pf.record = rel
	}
	if len(target) > 0 {
		view, err := e.acquire(target)
		if err != nil {
			return nil, err
		}
		rel.doc.Meta = maps.Clone(rel.doc.Meta)
		for _, typ := range []string{nzb.MetaRuntimeExcluded, nzb.MetaNonVideo, nzb.MetaMember} {
			if value := view.doc.MetaValue(typ); value != "" {
				if rel.doc.Meta == nil {
					rel.doc.Meta = make(map[string][]string)
				}
				rel.doc.Meta[typ] = []string{value}
			}
		}
		if _, named := rel.doc.MemberHint(); named {
			// The choice is made. The hints for one say what the title is called now,
			// which the file need not be.
			delete(rel.doc.Meta, nzb.MetaEpisode)
			delete(rel.doc.Meta, nzb.MetaMovie)
		}
		err = rel.useTargetSlots(view)
		e.release(view)
		if err != nil {
			return nil, err
		}
	}
	return rel, nil
}

// LearnLayout reads from the providers what playback learns when it opens the
// record, and returns it without a player: the layout, its first member being
// the file that would play. target is that of OpenRecordAlias. It is
// background work: nothing is repaired, cached or reported, and it has a
// release state of its own. No playback waits for an article it asked for,
// and once playing reports true it asks for none and ends with
// core.ErrPlaybackFirst. A posting that
// playback serves in another way than from a member as it is (encrypted, a
// disc, an archive in an archive) is ErrNoSavedLayout. The engine's Close
// waits for it.
func (e *Engine) LearnLayout(ctx context.Context, rec *vault.Record, target []byte, playing func() bool) (*vault.Layout, error) {
	ctx, leave, err := e.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	if rec == nil || rec.NZB == nil {
		return nil, ErrNoPlayableFile
	}
	if rec.NZB.HasExecutablePayload() {
		return nil, core.ErrNotMediaFile
	}
	if !core.IsBackgroundCheck(ctx) {
		ctx = core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })
	}
	ctx = context.WithValue(context.WithValue(ctx, healthWorkKey{}, true), probeOpenKey{}, true)
	doc := *rec.NZB
	id := "layout/" + rand.Text()
	rel, err := e.recordRelease(rec, &doc, id, id, target)
	if err != nil {
		return nil, err
	}
	rel.saved, rel.yield = nil, playing // read it anew
	rel.refs = 1
	defer func() {
		e.mu.Lock()
		rel.refs, rel.trimmed = 0, true
		e.mu.Unlock()
		e.hot.dropRelease(id)
	}()
	p, err := rel.ensurePlan(core.WithStreamKey(ctx, rel), core.PriorityPrefetch, "")
	if err != nil {
		return nil, err
	}
	return p.vaultLayout(ctx, "")
}

// enter lets work outside playback run until leave: it is refused once the
// engine is closed, and ends with it.
func (e *Engine) enter(ctx context.Context) (_ context.Context, leave func(), _ error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, nil, ErrClosed
	}
	e.wg.Add(1)
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(e.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
		e.wg.Done()
	}, nil
}

// Keep full-record file indexes for the vault layout, but use the resolver's
// ordinal slots for cache reads, writes, repaired spans and presence checks.
func (r *release) useTargetSlots(view *release) error {
	view.infoMu.RLock()
	defer view.infoMu.RUnlock()
	files := make(map[string]*postedFile, len(r.files))
	for _, pf := range r.files {
		if len(pf.file.Segments) == 0 {
			return ErrInvalidNZB
		}
		id := pf.file.Segments[0].MessageID
		if files[id] != nil {
			return ErrInvalidNZB
		}
		files[id] = pf
	}
	selected := make(map[*postedFile]bool, len(view.files))
	base := 0
	for _, v := range view.files {
		f := v.file
		if len(f.Segments) == 0 {
			return ErrInvalidNZB
		}
		pf := files[f.Segments[0].MessageID]
		if pf == nil || selected[pf] || f.SegmentCount() != pf.file.SegmentCount() || len(f.Segments) != len(pf.file.Segments) {
			return ErrInvalidNZB
		}
		for i, s := range f.Segments {
			q := pf.file.Segments[i]
			if s.Number != q.Number || s.MessageID != q.MessageID {
				return ErrInvalidNZB
			}
		}
		selected[pf] = true
		pf.file.RepairOnly = f.RepairOnly
		if pf.file.Obfuscated && !f.Obfuscated && f.Info.Kind != nzb.KindUnknown {
			pf.file.Name, pf.file.Info, pf.file.Obfuscated = f.Name, f.Info, false
			r.archives.Store(nil)
			pf.setName(f.Name)
		}
		pf.segBase = v.segBase
		base = v.segBase + f.SegmentCount() + 1
	}
	_, episode := r.doc.EpisodeHint()
	hint, _ := r.doc.NonVideoHint()
	if episode || hint.ExplicitFile {
		r.targetFiles = selected
	}
	r.targetMember()
	base = max(base, initialSegmentBase(r.doc))
	for _, pf := range r.files {
		if !selected[pf] {
			pf.segBase = base
			base += pf.file.SegmentCount() + 1
		}
	}
	return nil
}

// vaultLayout is the layout to save of p and its siblings; ErrNoSavedLayout
// when p is not a member as it is, ErrIncomplete when what is lost would make it a guess.
func (p *plan) vaultLayout(ctx context.Context, cacheID string) (*vault.Layout, error) {
	if p.disc != nil || p.shiftedOffsets || p.encrypted != nil || p.rawNonVideo || p.kind == kindArchiveRaw || len(p.clips)+len(p.spans)+len(p.sub) > 0 {
		return nil, ErrNoSavedLayout
	}
	if p.kind == kindRAR && p.rel.unreadOrder.Load() {
		return nil, fmt.Errorf("%w: the order of the volumes is a guess", ErrIncomplete) // a later opening may find what is lost now
	}
	l := &vault.Layout{Container: string(p.kind), OrderRead: p.kind == kindRAR, FirstArticles: map[int][]byte{}}
	if p.kind == kindPlain {
		l.Container = "raw"
	}
	b := builder{e: p.rel.e, rel: p.rel, prio: core.PriorityPrefetch, fo: fetchOpts{cacheID: cacheID, layoutProbe: true}}
	plans := append([]*plan{p}, p.siblings...)
	if p.kind == kindPlain {
		for _, c := range b.candidates(p.rel.files) {
			if c.kind != nzb.KindVideo || c.files[0] == p.vols[0] {
				continue
			}
			if q, err := b.planPlain(ctx, c.files[0]); err == nil {
				plans = append(plans, q)
			}
		}
	}
	// The store retains at most 2 MiB of complete articles per posting.
	remaining := 2 << 20
	seen := map[int]bool{}
	for _, q := range plans {
		q.mu.Lock()
		snapshot := q.lay
		infos := append([]volInfo(nil), q.info...)
		flags := append([]bool(nil), q.verified...)
		q.mu.Unlock()
		if snapshot == nil {
			return nil, ErrNoSavedLayout
		}
		for i, pf := range q.vols {
			if seen[pf.idx] {
				continue
			}
			seen[pf.idx] = true
			v := vault.VolumeLayout{File: pf.idx, Size: infos[i].size, Verified: flags[i]}
			if remaining > 0 {
				if seg, err := b.e.segment(ctx, b.rel, pf, 0, b.prio, b.fo); err == nil && seg.begin == 0 && !seg.repairedSpan && len(seg.data) <= remaining {
					remaining -= len(seg.data)
					v.HeadSize = len(seg.data)
					l.FirstArticles[pf.idx] = seg.data
				}
			}
			l.Volumes = append(l.Volumes, v)
		}

		name := q.memberName()
		m := vault.Member{Name: name, Size: q.size, Stored: true}
		var prefix [256]byte
		want := int(min(q.size, int64(len(prefix))))
		n, err := readPlan(ctx, b.e, b.rel, q, prefix[:want], 0, b.prio, b.fo)
		if err != nil {
			return nil, err
		}
		if n == want {
			m.PrefixHash = fmt.Sprintf("%x", sha256.Sum256(prefix[:n]))
		}
		_, episodes := releaseparse.ParseEpisodeMember(name)
		if len(episodes) > 0 {
			m.Season, m.Episode = episodes[0].Season, episodes[0].Episode
		}
		for _, x := range snapshot.ext {
			m.Extents = append(m.Extents, vault.Extent{File: q.vols[x.vol].idx, Offset: x.off, Size: x.size})
		}
		l.Members = append(l.Members, m)
	}
	return l, nil
}

// targetMember restricts r to the files of its member hint.
func (r *release) targetMember() {
	h, ok := r.doc.MemberHint()
	if !ok || len(r.files) != len(r.doc.Files) {
		return
	}
	r.targetFiles = make(map[*postedFile]bool, len(h.Files))
	for _, i := range h.Files {
		r.targetFiles[r.files[i]] = true
	}
}

// memberName is the name of p in a layout.
func (p *plan) memberName() string { return cmp.Or(p.member, p.name) }

// orderIsNamed reports whether the names in the posting, its file counters or
// the volumes' own first headers give the volumes of m the order it has.
func (b *builder) orderIsNamed(l *vault.Layout, m *vault.Member) bool {
	if len(m.Extents) < 2 || archive.Detect(l.FirstArticles[m.Extents[0].File]) == archive.FormatRAR5 {
		return true
	}
	b.rel.infoMu.RLock()
	defer b.rel.infoMu.RUnlock()
	counted, last := true, 0
	files := make([]*postedFile, len(m.Extents))
	for i, x := range m.Extents {
		if x.File < 0 || x.File >= len(b.rel.files) {
			return false
		}
		files[i] = b.rel.files[x.File]
		counted = counted && files[i].file.SubjectIndex > last
		last = files[i].file.SubjectIndex
	}
	if counted {
		return true
	}
	set := b.rel.playbackArchivePlanLocked().byFile[files[0]]
	if set == nil {
		return false
	}
	at := -1
	for _, pf := range files {
		next := slices.Index(set.files, pf)
		if next <= at {
			return false
		}
		at = next
	}
	return true
}

// restore checks the selected member against real bytes before installing cached
// heads. A truncated header can confirm a prefix but cannot fill an article slot.
func (b *builder) restore(ctx context.Context, l *vault.Layout) (*plan, error) {
	if _, ok := b.rel.doc.NonVideoHint(); ok {
		return nil, nil
	}
	if len(l.Members) == 0 {
		return nil, nil
	}
	m := &l.Members[0]
	if _, ok := b.rel.doc.EpisodeHint(); ok {
		m = nil
	}
	if _, ok := b.rel.doc.MovieHint(); ok {
		m = nil
	}
	if want, ok := b.rel.doc.MemberHint(); ok {
		i := slices.IndexFunc(l.Members, func(v vault.Member) bool { return v.Name == want.Name })
		if i < 0 {
			return nil, nil
		}
		m = &l.Members[i]
	}
	if m == nil {
		var candidates []archive.Member
		for _, v := range l.Members {
			candidates = append(candidates, archive.Member{Name: v.Name, Size: v.Size, Stored: v.Stored})
		}
		chosen := b.chooseMember(candidates)
		if chosen == nil {
			return nil, nil
		}
		for i := range l.Members {
			if l.Members[i].Name == chosen.Name {
				m = &l.Members[i]
				break
			}
		}
	}
	if m == nil || !m.Stored || len(m.Extents) == 0 || m.Size <= 0 {
		return nil, nil
	}
	if b.rel.targetFiles != nil {
		for _, x := range m.Extents {
			if x.File < 0 || x.File >= len(b.rel.files) || !b.rel.targetFiles[b.rel.files[x.File]] {
				return nil, nil
			}
		}
	}
	kind := planKind(l.Container)
	switch kind {
	case "raw":
		kind = kindPlain
	case kindRAR, kind7z, kindZIP, kindSplit:
	default:
		return nil, nil
	}
	if kind == kindRAR && !l.OrderRead && !b.orderIsNamed(l, m) {
		return nil, nil
	}
	var vols []*postedFile
	var info []volInfo
	var verified []bool
	indices := map[int]int{}
	for _, v := range l.Volumes {
		if kind == kindPlain && v.File != m.Extents[0].File {
			continue
		}
		if v.File < 0 || v.File >= len(b.rel.files) || v.Size <= 0 {
			return nil, nil
		}
		if _, dup := indices[v.File]; dup {
			return nil, nil
		}
		indices[v.File] = len(vols)
		vols = append(vols, b.rel.files[v.File])
		info = append(info, volInfo{size: v.Size})
		verified = append(verified, v.Verified)
	}
	lay := &layout{version: 1}
	for _, x := range m.Extents {
		if x.File < 0 || x.File >= len(b.rel.files) || x.Offset < 0 || x.Size <= 0 || x.Size > m.Size-lay.size || x.Offset > math.MaxInt64-x.Size {
			return nil, nil
		}
		k, ok := indices[x.File]
		if !ok {
			if len(l.Volumes) > 0 {
				return nil, nil
			}
			k = len(vols)
			indices[x.File] = k
			vols = append(vols, b.rel.files[x.File])
			info = append(info, volInfo{size: x.Offset + x.Size})
			verified = append(verified, true)
		}
		if len(l.Volumes) > 0 && x.Offset+x.Size > info[k].size {
			return nil, nil
		}
		info[k].dataOff = x.Offset
		info[k].dataSize = x.Size
		lay.ext = append(lay.ext, extent{inner: lay.size, size: x.Size, vol: k, off: x.Offset})
		lay.size += x.Size
	}
	if lay.size != m.Size {
		return nil, nil
	}
	p := newPlan(b.rel, kind, path.Base(m.Name), m.Size, vols, info, verified)
	if kind == kind7z || kind == kindZIP {
		starts := make([]int64, len(info))
		var sum int64
		for i := range info {
			starts[i] = sum
			if info[i].size > math.MaxInt64-sum {
				return nil, nil
			}
			sum += info[i].size
			info[i].dataOff = 0
			info[i].dataSize = 0
		}
		for _, x := range lay.ext {
			off := starts[x.vol] + x.off
			n := len(p.concatExt)
			if n > 0 && p.concatExt[n-1].Offset+p.concatExt[n-1].Size == off {
				p.concatExt[n-1].Size += x.size
			} else {
				p.concatExt = append(p.concatExt, archive.Extent{Offset: off, Size: x.size})
			}
		}
	}
	p.member = m.Name
	p.lay = lay
	p.restored = true
	if kind == kindRAR && slices.Contains(verified, false) {
		p.uniformRAR = true
		p.rarTail = len(verified)
		p.extendRARAnchors()
	}
	first := m.Extents[0]
	pf := b.rel.files[first.File]
	seg, err := b.e.segment(ctx, b.rel, pf, 0, b.prio, b.fo)
	if err != nil {
		return nil, err
	}
	if seg.begin != 0 || (seg.fileSize > 0 && len(l.Volumes) > 0 && seg.fileSize != info[indices[first.File]].size) || !bytes.HasPrefix(seg.data, l.FirstArticles[first.File]) {
		return nil, nil
	}
	var probe [256]byte
	n, err := readPlan(ctx, b.e, b.rel, p, probe[:min(int64(len(probe)), m.Size)], 0, b.prio, b.fo)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	matches := looksLikeVideo(probe[:n])
	if m.PrefixHash != "" {
		matches = fmt.Sprintf("%x", sha256.Sum256(probe[:n])) == m.PrefixHash
	}
	if err != nil || !matches {
		return nil, nil
	}
	for _, v := range l.Volumes {
		if _, ok := indices[v.File]; !ok {
			continue
		}
		pf := b.rel.files[v.File]
		pf.setAssumed(v.Size)
		head := l.FirstArticles[v.File]
		if v.Verified && v.File != first.File && len(head) > 0 && len(head) == v.HeadSize && int64(len(head)) <= v.Size {
			b.e.putHot(b.rel, segKey{b.rel.digest, pf.segBase}, &segData{data: head, fileSize: v.Size})
		}
	}
	if err := b.rel.verifyPar2(ctx, p, b.prio, b.fo, false); err != nil {
		return nil, err
	}
	return p, nil
}
