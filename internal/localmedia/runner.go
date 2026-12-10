package localmedia

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
)

// This file wires the wave-1 scan engine and identifier into the store:
//
//	scan.Scanner --State--> Service.ScanState* reads (per directory)
//	scan.Scanner --Sink-->  Service.ApplyChanges / UpsertDirs / ApplyRootStatus
//	Runner, after each scan: filesNeedingIdentify
//	  -> identify.Identify -> Service.ApplyProposals -> Materialize
//
// Scans run when a root is added, on filesystem events (local disks),
// on a five-minute poll (network roots and watch fallbacks), when the
// app starts (to catch changes made while it was down), and on the
// owner's Rescan. Nothing here runs on a client request path.

// MatchedTitle is one catalogue title a scan just matched files to.
// Season is -1 for movies; for episodes it names the season the files
// carry, so the materialiser can fetch that season's episodes too.
type MatchedTitle struct {
	TMDB   int64
	Kind   string // "movie" or "episode"
	Season int
}

// RunnerOptions carries the app-level pieces the wiring needs. Every
// field may be nil; a nil Searcher simply sends parse-only files to
// Needs a look, and a nil ArrForRoot means every file takes the full
// matching path.
type RunnerOptions struct {
	Searcher       identify.Searcher
	EpisodeChecker identify.EpisodeChecker
	AbsoluteMapper func(ids identify.IDs, absolute int) (season, episode int, ok bool)
	// ArrForRoot returns Arr-asserted identities keyed by path
	// relative to the root, for the files an Arr manages. Best
	// effort: an error is logged and matching falls back to Ether.
	ArrForRoot func(ctx context.Context, root Root) (map[string]identify.ArrInfo, error)
	// ResolveNFO supplies a catalogue ID for a match whose NFO only
	// supplied external provider IDs.
	ResolveNFO func(ctx context.Context, ids identify.IDs, kind string) int64
	// Materialize fetches and stores newly matched titles so browse
	// can show them. It runs inside the scan job, never on a client
	// path, and its failures must not fail the scan.
	Materialize func(ctx context.Context, titles []MatchedTitle)
	// ExpectedRuntime returns a catalogue runtime for the proposed movie or
	// combined episode set. Zero leaves the match unchanged.
	ExpectedRuntime func(context.Context, Proposal) time.Duration
	// Gate pauses scanning while a device is busy (playback).
	Gate scan.Gate
	// ProbeFile does the one cheap import read of a file (ffprobe)
	// and returns the probe to store. Nil keeps file-name facts.
	// It runs in the scan job under a per-device concurrency bound,
	// never on a client path. .strm files are never passed to it.
	ProbeFile func(ctx context.Context, absPath string) (Probe, error)
	// ProbeLimit bounds concurrent probes per device (default: 1
	// for network roots, 2 otherwise). Probing also waits behind
	// the Gate, like scanning.
	ProbeLimit func(root Root) int
	// AfterProbe runs in the scan job right after a probe is stored
	// (sidecar sync, for example). Errors are the caller's to log.
	AfterProbe func(ctx context.Context, root Root, file File, probe Probe)
	// OnScanFinished runs in the scan job after an online scan finishes
	// (for example, completing one-time arr-file release migrations once
	// the new local files are stored). Never runs on a client path.
	OnScanFinished func(ctx context.Context, root Root)
	// OnPlayed runs off the play path when a local file is actually
	// played (marker warming in the app). Lazy-analysis only: it
	// must not sweep the library.
	OnPlayed func(ctx context.Context, file File)
	Logger   *slog.Logger
	// PollInterval is the network-root check cadence (default 5m).
	PollInterval time.Duration
	// SettleAge overrides the scanner's still-copying quiet period.
	SettleAge time.Duration
}

const (
	defaultPollInterval = 5 * time.Minute
	maxNFOBytes         = 1 << 20
	identifyBatch       = 500
)

// Runner is the local-files scan and match engine. It implements the
// Scanner and Identifier interfaces the owner API takes.
type Runner struct {
	svc     *Service
	opts    RunnerOptions
	log     *slog.Logger
	scanner *scan.Scanner

	mu      sync.Mutex
	roots   map[int64]RootRef
	locks   map[int64]*sync.Mutex
	runs    map[int64]*scanRunState
	probeMu sync.Mutex
	probeCh map[string]chan struct{} // per-device probe bounds
	baseCtx context.Context
	cancel  context.CancelFunc
	watcher *scan.Watcher
	started bool
	wg      sync.WaitGroup
}

var (
	_ Scanner    = (*Runner)(nil)
	_ Identifier = (*Runner)(nil)
)

type scanRunState struct {
	ctx         context.Context
	rootID      int64
	dirs        []DirFingerprint
	changedDirs map[string]bool
}

func NewRunner(svc *Service, opts RunnerOptions) *Runner {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	r := &Runner{
		svc: svc, opts: opts, log: log.With("component", "localmedia-runner"),
		roots: map[int64]RootRef{}, locks: map[int64]*sync.Mutex{},
		runs: map[int64]*scanRunState{}, baseCtx: context.Background(),
	}
	r.scanner = &scan.Scanner{
		State: scanStateAdapter{r: r}, Sink: scanSinkAdapter{r: r},
		Gate: opts.Gate, SettleAge: opts.SettleAge,
	}
	return r
}

// --- type bridges (field-for-field by design) ---

func scanEntryToLocal(e scan.Entry) Entry {
	return Entry{
		RootID: e.RootID, RelPath: e.RelPath, Size: e.Size, ModTime: e.ModTime,
		Key: FileKey{Volume: e.Key.Volume, Index: e.Key.Index}, Kind: Kind(e.Kind),
		DiskRelPath: e.DiskRelPath,
	}
}

func localEntryToScan(e Entry) scan.Entry {
	return scan.Entry{
		RootID: e.RootID, RelPath: e.RelPath, Size: e.Size, ModTime: e.ModTime,
		Key: scan.FileKey{Volume: e.Key.Volume, Index: e.Key.Index}, Kind: scan.Kind(e.Kind),
		DiskRelPath: e.DiskRelPath,
	}
}

func localEntryToIdentify(e Entry) identify.Entry {
	return identify.Entry{RelPath: e.RelPath, Size: e.Size, Kind: identify.Kind(e.Kind), ModTime: e.ModTime}
}

func identifyProposalToLocal(p identify.Proposal) Proposal {
	out := Proposal{
		RelPath: p.RelPath, Kind: p.Kind, Confidence: p.Confidence, Source: p.Source,
		Season: p.Season, Episodes: p.Episodes, Absolute: p.Absolute, AirDate: p.AirDate,
		Edition: p.Edition, VersionGroup: p.VersionGroup,
		ExtraType: p.ExtraType, ExtraOf: p.ExtraOf, Parts: p.Parts, PersonalPath: p.PersonalPath,
		NeedsLook: p.NeedsLook,
	}
	for _, c := range p.Candidates {
		kind := c.Kind
		if kind == "tv" {
			kind = "episode"
		}
		out.Candidates = append(out.Candidates, Candidate{
			TMDB: c.IDs.TMDB, IMDB: c.IDs.IMDB, TVDB: c.IDs.TVDB, AniDB: c.IDs.AniDB,
			Title: c.Title, Year: c.Year, Kind: kind, Score: c.Score,
		})
	}
	for _, sc := range p.Sidecars {
		out.Sidecars = append(out.Sidecars, Sidecar{RelPath: sc.RelPath, Language: sc.Language,
			Forced: sc.Forced, SDH: sc.SDH, Default: sc.Default})
	}
	return out
}

func scanStatusToLocal(st scan.RootStatus) RootStatus {
	return RootStatus{
		RootID: st.RootID, Online: st.Online, Reason: st.Reason, Device: st.Device,
		Network: st.Network, DirTimesUnreliable: st.DirTimesUnreliable,
		Watching: st.Watching, Polling: st.Polling,
	}
}

// --- scanner State, backed by the Service ---

type scanStateAdapter struct{ r *Runner }

func (a scanStateAdapter) ctx(rootID string) (context.Context, int64, error) {
	return a.r.runCtx(rootID)
}

func (a scanStateAdapter) Dir(rootID, rel string) (scan.DirFingerprint, bool, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return scan.DirFingerprint{}, false, err
	}
	fp, ok, err := a.r.svc.ScanStateDir(ctx, id, rel)
	if err != nil || !ok {
		return scan.DirFingerprint{}, ok, err
	}
	return scan.DirFingerprint{ModTime: fp.ModTime, EntryCount: int(fp.EntryCount)}, true, nil
}

func (a scanStateAdapter) Files(rootID, dirRel string) ([]scan.Entry, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return nil, err
	}
	files, err := a.r.svc.ScanStateFiles(ctx, id, dirRel)
	if err != nil {
		return nil, err
	}
	out := make([]scan.Entry, len(files))
	for i, f := range files {
		out[i] = localEntryToScan(f)
	}
	return out, nil
}

func (a scanStateAdapter) Dirs(rootID, parentRel string) ([]string, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return nil, err
	}
	return a.r.svc.ScanStateDirs(ctx, id, parentRel)
}

func (a scanStateAdapter) RootRecord(rootID string) (scan.RootRecord, bool, error) {
	ctx, id, err := a.ctx(rootID)
	if err != nil {
		return scan.RootRecord{}, false, err
	}
	rec, ok, err := a.r.svc.ScanStateRootRecord(ctx, id)
	if err != nil || !ok {
		return scan.RootRecord{}, ok, err
	}
	return scan.RootRecord{Device: rec.Device, FileCount: rec.FileCount,
		DirTimesUnreliable: rec.DirTimesUnreliable}, true, nil
}

// --- scanner Sink, writing through the Service ---

type scanSinkAdapter struct{ r *Runner }

func (a scanSinkAdapter) Changes(ctx context.Context, batch []scan.Change) error {
	byRoot := map[int64][]Change{}
	var order []int64
	for _, c := range batch {
		id, err := parseRootID(c.Entry.RootID)
		if err != nil {
			return err
		}
		if _, seen := byRoot[id]; !seen {
			order = append(order, id)
		}
		byRoot[id] = append(byRoot[id], Change{
			Op: Op(c.Op), Entry: scanEntryToLocal(c.Entry), FromRelPath: c.FromRelPath,
		})
		a.r.noteChange(id, c)
	}
	for _, id := range order {
		if err := a.r.svc.ApplyChanges(ctx, id, byRoot[id]); err != nil {
			return err
		}
		// Fingerprints go down after the changes they describe, so a
		// crash between the two re-walks the directory instead of
		// skipping files that were never stored.
		if err := a.r.flushDirs(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (a scanSinkAdapter) DirSeen(rootID, rel string, fp scan.DirFingerprint) error {
	id, err := parseRootID(rootID)
	if err != nil {
		return err
	}
	a.r.mu.Lock()
	defer a.r.mu.Unlock()
	if rs, ok := a.r.runs[id]; ok {
		rs.dirs = append(rs.dirs, DirFingerprint{RelPath: rel, ModTime: fp.ModTime, EntryCount: int64(fp.EntryCount)})
	}
	return nil
}

func (a scanSinkAdapter) RootStatus(st scan.RootStatus) error {
	ctx, _, err := a.r.runCtx(st.RootID)
	if err != nil {
		return err
	}
	return a.r.svc.ApplyRootStatus(ctx, scanStatusToLocal(st))
}

// --- run bookkeeping ---

func (r *Runner) runCtx(rootID string) (context.Context, int64, error) {
	id, err := parseRootID(rootID)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: bad root id %q", ErrInvalid, rootID)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if rs, ok := r.runs[id]; ok {
		return rs.ctx, id, nil
	}
	return r.baseCtx, id, nil
}

func (r *Runner) noteChange(id int64, c scan.Change) {
	if c.Op == scan.Missing {
		return // a vanished file needs no matching
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	rs, ok := r.runs[id]
	if !ok || rs.changedDirs == nil {
		return
	}
	rs.changedDirs[dirOf(c.Entry.RelPath)] = true
	if c.FromRelPath != "" {
		rs.changedDirs[dirOf(c.FromRelPath)] = true
	}
}

func (r *Runner) flushDirs(ctx context.Context, id int64) error {
	r.mu.Lock()
	rs, ok := r.runs[id]
	if !ok || len(rs.dirs) == 0 {
		r.mu.Unlock()
		return nil
	}
	dirs := rs.dirs
	rs.dirs = nil
	r.mu.Unlock()
	return r.svc.UpsertDirs(ctx, id, dirs)
}

func (r *Runner) rootLock(id int64) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.locks[id]
	if !ok {
		m = &sync.Mutex{}
		r.locks[id] = m
	}
	return m
}

// register makes the scanner aware of a root, replacing a stale path.
// It reports whether the watcher needs restarting to cover a change.
func (r *Runner) register(ref RootRef) bool {
	id, err := parseRootID(ref.ID)
	if err != nil {
		return false
	}
	r.mu.Lock()
	prev, existed := r.roots[id]
	changed := !existed || prev.Path != ref.Path
	r.roots[id] = ref
	r.mu.Unlock()
	if changed {
		r.scanner.SetRoot(scan.Root{ID: ref.ID, Path: ref.Path})
	}
	return changed
}

func (r *Runner) ensureRegistered(ctx context.Context, rootID string) (Root, error) {
	id, err := parseRootID(rootID)
	if err != nil {
		return Root{}, fmt.Errorf("%w: bad root id %q", ErrInvalid, rootID)
	}
	root, err := r.svc.GetRoot(ctx, id)
	if err != nil {
		return Root{}, err
	}
	if r.register(RootRef{ID: rootID, Path: root.Path}) {
		r.restartWatcher()
	}
	return root, nil
}

// AddRoot registers a root with the scanner (Scanner interface). The
// owner API calls it when a root is added; ScanRoot also registers
// lazily from the store, so a missed call costs nothing.
func (r *Runner) AddRoot(ref RootRef) {
	if r.register(ref) {
		r.restartWatcher()
	}
}

// KickDir rescans one directory of a root in the background: the
// Arr webhook entry point, where an import names the folder that
// changed and nothing else may be walked.
func (r *Runner) KickDir(rootID, dirRel string) {
	ctx := r.baseCtx
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		if _, err := r.Rescan(ctx, rootID, dirRel); err != nil && ctx.Err() == nil {
			r.log.Warn("local folders targeted rescan failed", "root", rootID, "dir", dirRel, "err", err)
		}
	}()
}

// Kick scans a root in the background, outside any request path. It is
// the "a root was added" and Rescan-button entry point.
func (r *Runner) Kick(rootID string) {
	r.mu.Lock()
	ctx := r.baseCtx
	r.mu.Unlock()
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		if _, err := r.ScanRoot(ctx, rootID); err != nil && ctx.Err() == nil {
			r.log.Warn("local folders scan failed", "root", rootID, "err", err)
		}
	}()
}

type scanMode uint8

const (
	modeFull scanMode = iota
	modePoll
	modeTargeted
)

// ScanRoot runs a full (incremental) scan of one root, then matching
// for changed directories and unresolved files, then confirms removals.
func (r *Runner) ScanRoot(ctx context.Context, rootID string) (ScanSummary, error) {
	return r.run(ctx, rootID, "", modeFull)
}

// Rescan rescans one directory of a root (watch events), confirms
// removals in that directory only, and matches what changed there.
func (r *Runner) Rescan(ctx context.Context, rootID, dirRel string) (ScanSummary, error) {
	return r.run(ctx, rootID, dirRel, modeTargeted)
}

// PollOnce is one cheap check of a network root.
func (r *Runner) PollOnce(ctx context.Context, rootID string) (ScanSummary, error) {
	return r.run(ctx, rootID, "", modePoll)
}

func (r *Runner) run(ctx context.Context, rootID, dirRel string, mode scanMode) (ScanSummary, error) {
	root, err := r.ensureRegistered(ctx, rootID)
	if err != nil {
		return ScanSummary{}, err
	}
	lock := r.rootLock(root.ID)
	lock.Lock()
	defer lock.Unlock()

	if err := r.svc.MarkScanStarted(ctx, root.ID); err != nil {
		return ScanSummary{}, err
	}
	rs := &scanRunState{ctx: ctx, rootID: root.ID, changedDirs: map[string]bool{}}
	r.mu.Lock()
	r.runs[root.ID] = rs
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.runs, root.ID)
		r.mu.Unlock()
	}()

	var sum scan.Summary
	switch mode {
	case modeTargeted:
		sum, err = r.scanner.Rescan(ctx, rootID, dirRel)
	case modePoll:
		sum, err = r.scanner.PollOnce(ctx, rootID)
	default:
		sum, err = r.scanner.ScanRoot(ctx, rootID)
	}
	out := ScanSummary{Status: scanStatusToLocal(sum.Status), FilesSeen: sum.FilesSeen, Changes: sum.Changes}
	if ferr := r.flushDirs(ctx, root.ID); ferr != nil && err == nil {
		err = ferr
	}
	if err != nil {
		return out, err
	}
	if !sum.Status.Online {
		// Offline: the scanner emitted nothing and the store keeps
		// everything. No finish, no confirmation, no matching.
		return out, nil
	}

	r.mu.Lock()
	changedDirs := rs.changedDirs
	rs.changedDirs = nil
	r.mu.Unlock()
	if ierr := r.identifyChanged(ctx, root, changedDirs, mode == modeFull); ierr != nil && ctx.Err() == nil {
		// Matching failing (TMDB down, say) must not strand the
		// scan lifecycle: files stay unmatched for the next scan.
		r.log.Warn("local folders matching failed", "root", rootID, "err", ierr)
	}
	if titles, applied, ierr := r.svc.applyImportedMatches(ctx, root.ID); ierr != nil && ctx.Err() == nil {
		r.log.Warn("local folders imported matches failed", "root", rootID, "err", ierr)
	} else if applied > 0 && len(titles) > 0 && r.opts.Materialize != nil {
		r.opts.Materialize(ctx, titles)
	}
	if perr := r.probeChanged(ctx, root); perr != nil && ctx.Err() == nil {
		// A failed probe (corrupt file, ffprobe missing) leaves
		// file-name facts in place; the next scan retries only
		// files still missing a probe.
		r.log.Debug("local folders probing incomplete", "root", rootID, "err", perr)
	}

	if mode == modeFull && r.opts.ExpectedRuntime != nil {
		if err := r.reviewStoredMatches(ctx, root); err != nil {
			return out, err
		}
	}

	switch mode {
	case modeTargeted:
		if _, err := r.svc.ConfirmMissing(ctx, root.ID, dirRel); err != nil {
			return out, err
		}
	default:
		if err := r.svc.MarkScanFinished(ctx, root.ID); err != nil {
			return out, err
		}
	}
	if r.opts.OnScanFinished != nil && ctx.Err() == nil {
		r.opts.OnScanFinished(ctx, root)
	}
	r.recheckPending(rootID, sum.Pending)
	return out, nil
}

// recheckPending schedules one targeted rescan for files that were
// still being copied, once they have had time to settle.
func (r *Runner) recheckPending(rootID string, pending []scan.Entry) {
	if len(pending) == 0 {
		return
	}
	dirs := map[string]bool{}
	for _, e := range pending {
		dirs[dirOf(e.RelPath)] = true
	}
	delay := r.opts.SettleAge + 5*time.Second
	if r.opts.SettleAge <= 0 {
		delay = 35 * time.Second
	}
	ctx := r.baseCtx
	time.AfterFunc(delay, func() {
		if ctx.Err() != nil {
			return
		}
		for dir := range dirs {
			if _, err := r.Rescan(ctx, rootID, dir); err != nil && ctx.Err() == nil {
				r.log.Debug("settle recheck failed", "root", rootID, "dir", dir, "err", err)
			}
		}
	})
}

// --- matching ---

// identifyWindow bounds one Identify call's entries, so matching a
// first scan of a million files costs the same memory as matching a
// hundred: directories accumulate until the window fills, then the
// batch is identified and stored before the next window starts.
const identifyWindow = 2000

// materializeWindow bounds the de-duplication set for titles handed
// to the catalogue materialiser; when it fills, the titles so far are
// handed over and the set starts again.
const materializeWindow = 8192

// identifyChanged matches unresolved files in the given directories
// and their two nearest ancestors, where title-level NFOs may live.
// A full scan also rechecks stored unresolved files and applies newly
// available Arr IDs. Directories are processed in sorted, bounded windows: a
// window never splits a directory from its descendants (a Subs folder
// stays with its videos), and NFO entries from an ancestor directory
// are carried into the next window as context, so results match one
// whole-tree call without holding the whole tree in memory.
func (r *Runner) identifyChanged(ctx context.Context, root Root, changedDirs map[string]bool, retryStored bool) error {
	if len(changedDirs) == 0 && !retryStored {
		return nil
	}
	base := r.identifyOptions(ctx, root)
	hasArr := func(rel string) bool {
		_, ok := base.Arr[rel]
		return ok
	}
	if retryStored {
		if err := r.svc.dirsNeedingIdentify(ctx, root.ID, base.Arr, changedDirs); err != nil {
			return err
		}
	}
	dirs := make([]string, 0, len(changedDirs))
	for d := range changedDirs {
		dirs = append(dirs, d)
	}
	// Iterate only the original paths so newly added ancestors don't
	// themselves expand the two-level matching window.
	for _, d := range dirs {
		for depth := 0; d != "" && depth < 2; depth++ {
			d = dirOf(d)
			changedDirs[d] = true
		}
	}
	// A retry of a video still needs subtitle entries in its unchanged
	// Subs directory and any nested per-video directories.
	parents := dirs[:0]
	for d := range changedDirs {
		parents = append(parents, d)
	}
	subs, err := r.svc.scanStateChildren(ctx, root.ID, parents, func(rel string) bool {
		return identify.IsSubtitleFolder(path.Base(rel))
	})
	if err != nil {
		return err
	}
	nested, err := r.svc.scanStateChildren(ctx, root.ID, subs, nil)
	if err != nil {
		return err
	}
	for _, dir := range subs {
		changedDirs[dir] = true
	}
	for _, dir := range nested {
		changedDirs[dir] = true
	}
	dirs = parents[:0]
	for d := range changedDirs {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)

	searches := &boundedSearchCache{inner: base.Searcher, cache: map[searchCacheKey][]identify.Candidate{}}
	materializer := &materializeAcc{seen: map[MatchedTitle]bool{}}

	var batch []identify.Entry
	var files map[string]identifyFile
	lastDir := ""
	flush := func(nextDir string) error {
		if len(batch) == 0 {
			return nil
		}
		if err := r.identifyBatch(ctx, root, base, searches, batch, files, materializer); err != nil {
			return err
		}
		// Carry ancestor NFO entries into the next window: a
		// tvshow.nfo in the title folder is context for the
		// season folders below it.
		carry := batch[:0]
		for _, e := range batch {
			if e.Kind == identify.KindNFO && nextDir != "" {
				if d := dirOf(e.RelPath); d == nextDir || strings.HasPrefix(nextDir, d+"/") {
					carry = append(carry, e)
				}
			}
		}
		clear(batch[len(carry):])
		batch = carry
		clear(files)
		return materializer.flush(ctx, r, false)
	}
	for _, dir := range dirs {
		if len(batch) >= identifyWindow && lastDir != "" && !strings.HasPrefix(dir, lastDir+"/") {
			if err := flush(dir); err != nil {
				return err
			}
		}
		need, err := r.svc.filesNeedingIdentify(ctx, root.ID, dir, hasArr)
		if err != nil {
			return err
		}
		for _, f := range need {
			batch = append(batch, identify.Entry{RelPath: f.relPath, Size: f.size, Kind: identify.Kind(f.kind), ModTime: nanoOrZero(f.mtime)})
			if f.partContext || (r.opts.ExpectedRuntime != nil && f.kind == KindVideo) {
				if files == nil {
					files = make(map[string]identifyFile)
				}
				files[f.relPath] = f
			}
		}
		lastDir = dir
	}
	if err := flush(""); err != nil {
		return err
	}
	return materializer.flush(ctx, r, true)
}

// identifyBatch identifies one window of entries and stores the
// proposals. The Arr map is cut down to this window's files first:
// Identify copies and normalises it per call, and a whole-root map
// would make every window pay for every Arr file.
func (r *Runner) identifyBatch(ctx context.Context, root Root, base identify.Options, searches *boundedSearchCache, entries []identify.Entry, files map[string]identifyFile, materializer *materializeAcc) error {
	hasItem := false
	for _, e := range entries {
		if e.Kind == identify.KindVideo || e.Kind == identify.KindDisc || e.Kind == identify.KindStrm {
			hasItem = true
			break
		}
	}
	if !hasItem {
		return nil
	}
	opts := base
	if base.Searcher != nil {
		opts.Searcher = searches
	}
	if len(base.Arr) > 0 {
		opts.Arr = make(map[string]identify.ArrInfo, min(len(base.Arr), len(entries)))
		for _, e := range entries {
			if info, ok := base.Arr[e.RelPath]; ok {
				opts.Arr[e.RelPath] = info
			}
		}
	}
	props, err := identify.Identify(ctx, entries, opts)
	if err != nil {
		return err
	}
	local := make([]Proposal, 0, len(props))
	for _, p := range props {
		f, ok := files[p.RelPath]
		if f.partContext {
			continue // secondary parts are context, not independent matches
		}
		if p.Source == "nfo" && len(p.Candidates) > 0 && p.Candidates[0].IDs.TMDB == 0 && r.opts.ResolveNFO != nil {
			p.Candidates[0].IDs.TMDB = r.opts.ResolveNFO(ctx, p.Candidates[0].IDs, string(p.Kind))
		}
		proposal := identifyProposalToLocal(p)
		if ok && !f.partContext {
			r.reviewShortMatch(ctx, root, File{ID: f.id, Probe: f.probe}, &proposal)
		}
		local = append(local, proposal)
	}
	for lo := 0; lo < len(local); lo += identifyBatch {
		hi := min(lo+identifyBatch, len(local))
		if err := r.svc.ApplyProposals(ctx, root.ID, local[lo:hi]); err != nil {
			return err
		}
	}
	materializer.add(local)
	return nil
}

// reviewShortMatch runs before publishing an automatic match. Disc features
// and stacked files need a whole-feature duration rather than a part's probe.
func (r *Runner) reviewShortMatch(ctx context.Context, root Root, f File, p *Proposal) {
	if r.opts.ExpectedRuntime == nil || f.Manual || f.Unreadable || p.NeedsLook || p.Source == "arr" ||
		len(p.Candidates) == 0 || p.Confidence < MatchThreshold || len(p.Parts) > 1 ||
		(p.Kind != "movie" && p.Kind != "episode") {
		return
	}
	probe, ok := ParseProbe(f.Probe)
	if !ok && r.opts.ProbeFile != nil {
		// Identification carries only review facts. Resolve the complete
		// file for the probe target and callback when a new probe is needed.
		if f.RootID == 0 {
			full, err := r.svc.GetFile(ctx, f.ID)
			if err != nil {
				return
			}
			f = full
		}
		stored, err := r.probeOne(ctx, root, f)
		if err == nil && stored {
			probe, ok, _ = r.svc.FileProbe(ctx, f.ID)
		}
	}
	actual := probe.Info.Duration
	if !ok || probe.Info.Estimated || probe.Info.DurationEstimated || actual <= 0 {
		return
	}
	expected := r.opts.ExpectedRuntime(ctx, *p)
	p.runtimeReviewed = expected > 0
	p.NeedsLook = muchShorterThanTitle(actual, expected)
	if p.NeedsLook {
		r.log.Info("local file is much shorter than the matched title", "file_id", f.ID,
			"file_duration", actual, "title_duration", expected)
	}
}

// boundedSearchCache shares one search de-duplication across identify
// windows (22 episodes of one show in different season folders still
// cost one search) without growing with the library: the cache is
// dropped whole when it fills. The identifier copies the candidates
// it scores, so sharing the slices is safe.
type boundedSearchCache struct {
	inner identify.Searcher
	mu    sync.Mutex
	cache map[searchCacheKey][]identify.Candidate
}

type searchCacheKey struct {
	query string
	year  int
	kind  string
}

const searchCacheLimit = 4096

func (c *boundedSearchCache) Search(ctx context.Context, query string, year int, kind string) ([]identify.Candidate, error) {
	key := searchCacheKey{query: query, year: year, kind: kind}
	c.mu.Lock()
	if hit, ok := c.cache[key]; ok {
		c.mu.Unlock()
		return hit, nil
	}
	c.mu.Unlock()
	out, err := c.inner.Search(ctx, query, year, kind)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if len(c.cache) >= searchCacheLimit {
		c.cache = map[searchCacheKey][]identify.Candidate{}
	}
	c.cache[key] = out
	c.mu.Unlock()
	return out, nil
}

// materializeAcc accumulates matched titles across identify windows,
// de-duplicated within a bounded window.
type materializeAcc struct {
	seen   map[MatchedTitle]bool
	titles []MatchedTitle
}

func (a *materializeAcc) add(props []Proposal) {
	for _, p := range props {
		if p.NeedsLook || len(p.Candidates) == 0 || (p.Kind != "movie" && p.Kind != "episode") {
			continue
		}
		if p.Source != "arr" && p.Confidence < MatchThreshold {
			continue
		}
		tmdb := p.Candidates[0].TMDB
		if tmdb <= 0 {
			continue
		}
		season := -1
		if p.Kind == "episode" {
			season = p.Season
		}
		t := MatchedTitle{TMDB: tmdb, Kind: p.Kind, Season: season}
		if !a.seen[t] {
			a.seen[t] = true
			a.titles = append(a.titles, t)
		}
	}
}

func (a *materializeAcc) flush(ctx context.Context, r *Runner, last bool) error {
	if r.opts.Materialize == nil || len(a.titles) == 0 {
		return nil
	}
	if !last && len(a.seen) < materializeWindow {
		return nil
	}
	r.opts.Materialize(ctx, a.titles)
	a.titles = nil
	a.seen = map[MatchedTitle]bool{}
	return nil
}

// identifyOptions builds the identifier callbacks for one root: the
// injected searcher and checker, Arr identities when an Arr is
// configured, and a bounded NFO reader that stays inside the root.
func (r *Runner) identifyOptions(ctx context.Context, root Root) identify.Options {
	opts := identify.Options{
		Searcher: r.opts.Searcher, EpisodeChecker: r.opts.EpisodeChecker,
		AbsoluteMapper: r.opts.AbsoluteMapper,
	}
	if r.opts.ArrForRoot != nil {
		if arr, err := r.opts.ArrForRoot(ctx, root); err == nil {
			opts.Arr = arr
		} else if ctx.Err() == nil {
			r.log.Debug("Arr identities unavailable; matching without them", "root", root.ID, "err", err)
		}
	}
	if root.ID > 0 {
		opts.ReadNFO = boundedNFO(root.Path, r.diskRelLookup(ctx, root.ID))
	} else {
		opts.ReadNFO = boundedNFO(root.Path, nil)
	}
	return opts
}

// diskRelLookup maps a normalised relpath to its on-disk form for the
// one directory being read from; it queries per directory, so nothing
// loads a whole tree.
func (r *Runner) diskRelLookup(ctx context.Context, rootID int64) func(string) (string, bool) {
	return func(rel string) (string, bool) {
		files, err := r.svc.ListFilesInDir(ctx, rootID, dirOf(rel))
		if err != nil {
			return "", false
		}
		for _, f := range files {
			if f.RelPath == rel && f.DiskRelPath != "" {
				return f.DiskRelPath, true
			}
		}
		return "", false
	}
}

// boundedNFO reads an .nfo file from inside the root only, capped at
// maxNFOBytes. Symlinks out of the root are refused (os.Root).
func boundedNFO(rootPath string, disk func(string) (string, bool)) func(string) ([]byte, error) {
	return func(rel string) ([]byte, error) {
		onDisk := rel
		if disk != nil {
			if d, ok := disk(rel); ok {
				onDisk = d
			}
		}
		osRel := filepath.FromSlash(strings.ReplaceAll(onDisk, "\\", "/"))
		if !filepath.IsLocal(osRel) {
			return nil, fmt.Errorf("%w: nfo path escapes the root", ErrInvalid)
		}
		root, err := os.OpenRoot(rootPath)
		if err != nil {
			return nil, err
		}
		defer func() { _ = root.Close() }()
		f, err := root.Open(osRel)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		data, err := io.ReadAll(io.LimitReader(f, maxNFOBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxNFOBytes {
			return nil, errors.New("nfo file is too large")
		}
		return data, nil
	}
}

// --- import probe ---

const probeBatch = 500

// deviceSemaphore returns the probe bound for one device. The
// limit comes from the first root seen on the device.
func (r *Runner) deviceSemaphore(root Root) chan struct{} {
	dev := root.DeviceID
	if dev == "" {
		dev = root.Path
	}
	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	if r.probeCh == nil {
		r.probeCh = map[string]chan struct{}{}
	}
	if ch, ok := r.probeCh[dev]; ok {
		return ch
	}
	limit := 2
	if root.Network {
		limit = 1
	}
	if r.opts.ProbeLimit != nil {
		if n := r.opts.ProbeLimit(root); n > 0 {
			limit = n
		}
	}
	ch := make(chan struct{}, limit)
	r.probeCh[dev] = ch
	return ch
}

// probeChanged probes every file of the root that has no usable
// probe, in batches, bounded per device and behind the playback
// gate. Unchanged probed files are never re-probed. Scan job only.
func (r *Runner) probeChanged(ctx context.Context, root Root) error {
	if r.opts.ProbeFile == nil {
		return nil
	}
	for {
		files, err := r.svc.FilesNeedingProbe(ctx, root.ID, probeBatch)
		if err != nil {
			return err
		}
		if len(files) == 0 {
			return nil
		}
		probed := 0
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return err
			}
			ok, err := r.probeOne(ctx, root, f)
			if err != nil {
				r.log.Debug("local file probe failed", "file", f.RelPath, "err", err)
				continue
			}
			if ok {
				probed++
			}
		}
		if probed == 0 {
			return nil // every candidate failed; do not spin
		}
	}
}

// NotifyPlayed is the lazy-analysis trigger for a played local
// file (spec item 6): it fills in any missing probe for the played
// file and prepares the next episode (probe only)
// while this one plays and runs the app's OnPlayed hook. It is
// fire-and-forget off the Runner's own lifetime; nothing runs for
// a title nobody plays, and nothing sweeps the library.
func (r *Runner) NotifyPlayed(fileID int64) {
	ctx := r.baseCtx
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		if err := r.EnsureProbed(ctx, fileID); err != nil && ctx.Err() == nil {
			r.log.Debug("played file probe failed", "file", fileID, "err", err)
		}
		f, err := r.svc.GetFile(ctx, fileID)
		if err != nil {
			return
		}
		if r.opts.OnPlayed != nil {
			r.opts.OnPlayed(ctx, f)
		}
		if next, ok, err := r.svc.NextEpisodeFile(ctx, fileID); err == nil && ok {
			if err := r.EnsureProbed(ctx, next.ID); err != nil && ctx.Err() == nil {
				r.log.Debug("next episode probe failed", "file", next.RelPath, "err", err)
			}
		}
	}()
}

// EnsureProbed probes one file now if it has no usable probe. It is
// the lazy playback preparation entry point for the played file and
// the next episode.
func (r *Runner) EnsureProbed(ctx context.Context, fileID int64) error {
	if r.opts.ProbeFile == nil {
		return nil
	}
	f, err := r.svc.GetFile(ctx, fileID)
	if err != nil {
		return err
	}
	if _, ok := ParseProbe(f.Probe); ok {
		return nil
	}
	root, err := r.svc.GetRoot(ctx, f.RootID)
	if err != nil {
		return err
	}
	_, err = r.probeOne(ctx, root, f)
	return err
}

func (r *Runner) probeOne(ctx context.Context, root Root, f File) (bool, error) {
	if !probeKindEligible(f.Kind) || !f.MissingSince.IsZero() || f.Unreadable {
		return false, nil
	}
	// Disc folders probe at their main feature's first file; the
	// stored size then describes the whole feature.
	target, featureSize, ok := probeTarget(root, f)
	if !ok {
		return false, nil
	}
	sem := r.deviceSemaphore(root)
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case sem <- struct{}{}:
	}
	defer func() { <-sem }()
	if r.opts.Gate != nil {
		for r.opts.Gate.Busy(root.DeviceID) {
			t := time.NewTimer(250 * time.Millisecond)
			select {
			case <-ctx.Done():
				t.Stop()
				return false, ctx.Err()
			case <-t.C:
			}
		}
	}
	probe, err := r.opts.ProbeFile(ctx, target)
	if err != nil {
		return false, err
	}
	if featureSize > 0 {
		probe.Info.Size = featureSize
	}
	raw, err := probe.Marshal()
	if err != nil {
		return false, err
	}
	if err := r.svc.SetProbe(ctx, f.ID, raw); err != nil {
		return false, err
	}
	if r.opts.AfterProbe != nil {
		r.opts.AfterProbe(ctx, root, f, probe)
	}
	return true, nil
}

// probeTarget resolves the path to hand the prober. For stacked
// parts the file itself is probed (each part is its own row).
func probeTarget(root Root, f File) (string, int64, bool) {
	onDisk := f.DiskRelPath
	if onDisk == "" {
		onDisk = f.RelPath
	}
	full := filepath.Join(root.Path, filepath.FromSlash(onDisk))
	if f.Kind == KindDisc && strings.EqualFold(filepath.Ext(full), ".iso") {
		// ffprobe cannot read an ISO filesystem; the disc engine
		// probes the feature at play time. Do not retry forever.
		return "", 0, false
	}
	if f.Kind == KindDisc && IsDiscFolderPath(full) {
		files, _, err := DiscFeatureFiles(full)
		if err != nil || len(files) == 0 {
			return "", 0, false
		}
		var total int64
		for _, p := range files {
			if fi, err := os.Stat(p); err == nil {
				total += fi.Size()
			}
		}
		return files[0], total, true
	}
	return full, 0, true
}

// Propose is the Identifier the folder preview uses: a pure matching
// pass over one directory's entries, with no store writes.
func (r *Runner) Propose(ctx context.Context, rootPath, _ string, entries []Entry) ([]Proposal, error) {
	asIdentify := make([]identify.Entry, len(entries))
	disk := map[string]string{}
	for i, e := range entries {
		asIdentify[i] = localEntryToIdentify(e)
		if e.DiskRelPath != "" {
			disk[e.RelPath] = e.DiskRelPath
		}
	}
	opts := identify.Options{
		Searcher: r.opts.Searcher, EpisodeChecker: r.opts.EpisodeChecker,
		AbsoluteMapper: r.opts.AbsoluteMapper,
		ReadNFO: boundedNFO(rootPath, func(rel string) (string, bool) {
			d, ok := disk[rel]
			return d, ok
		}),
	}
	if r.opts.ArrForRoot != nil {
		if arr, err := r.opts.ArrForRoot(ctx, Root{Path: rootPath}); err == nil {
			opts.Arr = arr
		}
	}
	props, err := identify.Identify(ctx, asIdentify, opts)
	if err != nil {
		return nil, err
	}
	out := make([]Proposal, len(props))
	for i, p := range props {
		out[i] = identifyProposalToLocal(p)
	}
	return out, nil
}

// --- lifecycle: watcher, poll loop, startup catch-up ---

// Start registers every stored root, starts filesystem watching on
// local disks, polls the rest, and runs one catch-up scan per root for
// changes made while Ether was down. It returns at once; work runs in
// the background until Close or ctx ends.
func (r *Runner) Start(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.baseCtx, r.cancel, r.started = ctx, cancel, true
	r.mu.Unlock()

	roots, err := r.svc.ListRoots(ctx, 0)
	if err != nil {
		cancel()
		return err
	}
	for _, root := range roots {
		r.register(RootRef{ID: strconv.FormatInt(root.ID, 10), Path: root.Path})
	}
	r.restartWatcher()

	r.wg.Add(2)
	go func() {
		defer r.wg.Done()
		r.pollLoop(ctx)
	}()
	go func() {
		defer r.wg.Done()
		for _, root := range roots {
			if ctx.Err() != nil {
				return
			}
			id := strconv.FormatInt(root.ID, 10)
			if _, err := r.ScanRoot(ctx, id); err != nil && ctx.Err() == nil {
				r.log.Warn("local folders startup scan failed", "root", id, "err", err)
			}
		}
	}()
	return nil
}

// Close stops watching and polling and waits for in-flight scans the
// runner itself started. Safe without Start.
func (r *Runner) Close() {
	r.mu.Lock()
	watcher, cancel := r.watcher, r.cancel
	r.started = false
	r.mu.Unlock()
	if watcher != nil {
		watcher.Close()
	}
	if cancel != nil {
		cancel()
	}
	r.wg.Wait()
}

// restartWatcher (re)builds the filesystem watcher over the current
// root set. The watcher has no add-root call, so a root added, moved
// or removed means a fresh watcher; offline and network roots report
// Polling and the poll loop drives them.
func (r *Runner) restartWatcher() {
	r.mu.Lock()
	if !r.started {
		r.mu.Unlock()
		return
	}
	old, ctx := r.watcher, r.baseCtx
	r.watcher = nil
	r.mu.Unlock()
	if old != nil {
		old.Close()
	}
	if ctx.Err() != nil {
		return
	}
	w := r.scanner.NewWatcher(scan.WatchOptions{
		Rescan: func(ctx context.Context, rootID, dirRel string) error {
			r.wg.Add(1)
			go func() {
				defer r.wg.Done()
				if _, err := r.Rescan(ctx, rootID, dirRel); err != nil && ctx.Err() == nil {
					r.log.Debug("watch rescan failed", "root", rootID, "dir", dirRel, "err", err)
				}
			}()
			return nil
		},
	})
	if err := w.Start(ctx); err != nil {
		r.log.Warn("local folders watching could not start; folders will be checked on the poll timer", "err", err)
		w.Close()
		return
	}
	r.mu.Lock()
	r.watcher = w
	r.mu.Unlock()
}

// pollLoop drives every root the watcher is not watching: network
// shares (events cannot see other machines' writes), watch-limit
// fallbacks, and roots that were offline when watching started. One
// PollOnce is stat-only and incremental, so an unchanged root costs a
// few directory timestamps.
func (r *Runner) pollLoop(ctx context.Context) {
	interval := r.opts.PollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.pollOnceAll(ctx)
		}
	}
}

func (r *Runner) pollOnceAll(ctx context.Context) {
	roots, err := r.svc.ListRoots(ctx, 0)
	if err != nil {
		if ctx.Err() == nil {
			r.log.Debug("local folders poll could not list roots", "err", err)
		}
		return
	}
	changed := false
	for _, root := range roots {
		if r.register(RootRef{ID: strconv.FormatInt(root.ID, 10), Path: root.Path}) {
			changed = true
		}
	}
	if changed {
		r.restartWatcher()
	}
	r.mu.Lock()
	watcher := r.watcher
	r.mu.Unlock()
	for _, root := range roots {
		if ctx.Err() != nil {
			return
		}
		id := strconv.FormatInt(root.ID, 10)
		if watcher != nil && watcher.Status(id).Watching {
			continue
		}
		if _, err := r.PollOnce(ctx, id); err != nil && ctx.Err() == nil {
			r.log.Debug("local folders poll failed", "root", id, "err", err)
		}
	}
}
