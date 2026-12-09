package scan

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func readDirOS(abs string) ([]os.DirEntry, error) {
	f, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	var raw []os.DirEntry
	for {
		chunk, rerr := f.ReadDir(1000)
		raw = append(raw, chunk...)
		if rerr != nil {
			_ = f.Close()
			if errors.Is(rerr, io.EOF) {
				return raw, nil
			}
			return nil, rerr
		}
	}
}

// listAndDiff reads one directory, diffs it, records its fingerprint, and
// returns its subdirectories.
func (run *scanRun) listAndDiff(ctx context.Context, rel, diskRel, abs string, dirInfo os.FileInfo, priorFP DirFingerprint, haveFP bool, knownSubs []string, childAncestors []FileKey) ([]subDir, error) {
	s := run.s
	run.pendingInDir = 0
	release := s.acquire(run.device, run.class)
	readFn := readDirOS
	if s.readDirFn != nil {
		readFn = s.readDirFn
	}
	raw, err := readFn(abs)
	release()
	if err != nil {
		if !errors.Is(err, fs.ErrPermission) {
			if offline, oerr := run.checkOffline(); oerr != nil || offline {
				return nil, oerr
			}
		}
		return nil, nil // unreadable or interrupted read: skip, lose nothing
	}
	sort.Slice(raw, func(i, j int) bool { return raw[i].Name() < raw[j].Name() })

	// A full walk that finds differences under an unmoved fingerprint
	// proves directory times unreliable on this root.
	fingerprintMoved := !haveFP || !priorFP.ModTime.Equal(dirInfo.ModTime()) || priorFP.EntryCount != len(raw)

	ign := run.ignoresFor(rel, diskRel)

	prior, err := s.State.Files(run.root.ID, rel)
	if err != nil {
		return nil, err
	}
	priorByKey := make(map[string]Entry, len(prior))
	for _, p := range prior {
		priorByKey[p.RelPath] = p
	}
	seen := make(map[string]bool, len(prior))
	presentSubs := make(map[string]bool)
	var subs []subDir
	var addedHere []Entry
	dirChanged := false
	dirIncomplete := false

	currentFiles := 0
	for _, de := range raw {
		name := de.Name()
		if isClutter(name) || isPartialName(name) {
			continue
		}
		childRel := joinRel(rel, normName(name))
		childDiskRel := joinRel(diskRel, name)
		childAbs := filepath.Join(abs, name)
		isDir := de.IsDir()
		var linkTarget string
		if de.Type()&fs.ModeSymlink != 0 {
			resolved, ok := run.resolveLink(childAbs)
			if !ok {
				run.sum.SkippedLinks = append(run.sum.SkippedLinks, childRel)
				continue
			}
			linkTarget = resolved
			if st, serr := os.Stat(resolved); serr == nil && st.IsDir() {
				isDir = true
			}
		}
		if ign.ignored(childRel, isDir) {
			continue
		}
		if isDir {
			statAbs := childAbs
			if linkTarget != "" {
				statAbs = linkTarget
			}
			isDisc, discUnreadable := discDirStatus(statAbs)
			if isDisc {
				e, serr := run.entryFor(childRel, childDiskRel, statAbs, Disc)
				if serr != nil {
					if !errors.Is(serr, fs.ErrNotExist) {
						seen[childRel] = true
						dirIncomplete = true
					}
					continue
				}
				run.noteSeen(e, priorByKey, seen, &dirChanged, &addedHere, ctx)
				if run.emitErr != nil {
					return nil, run.emitErr
				}
				currentFiles++
				continue
			}
			if discUnreadable {
				if p, ok := priorByKey[childRel]; ok && p.Kind == Disc {
					seen[childRel] = true
					dirIncomplete = true
					continue
				}
			}
			// Loop detection: a directory whose key is already an ancestor.
			if st, serr := os.Stat(statAbs); serr == nil {
				k := fileKeyOf(statAbs, st)
				if !k.IsZero() && keyIn(k, childAncestors) {
					run.sum.SkippedLinks = append(run.sum.SkippedLinks, childRel)
					continue
				}
			}
			presentSubs[childRel] = true
			subs = append(subs, subDir{rel: childRel, diskRel: childDiskRel, abs: statAbs, ancestors: childAncestors})
			continue
		}
		kind := kindOf(name)
		if kind == Other {
			continue
		}
		e, serr := run.entryFor(childRel, childDiskRel, childAbs, kind)
		if serr != nil {
			if !errors.Is(serr, fs.ErrNotExist) {
				seen[childRel] = true
				dirIncomplete = true
				if !errors.Is(serr, fs.ErrPermission) {
					if offline, oerr := run.checkOffline(); oerr != nil || offline {
						return nil, oerr
					}
				}
			}
			continue
		}
		currentFiles++
		run.noteSeen(e, priorByKey, seen, &dirChanged, &addedHere, ctx)
		if run.emitErr != nil {
			return nil, run.emitErr
		}
	}

	// Missing: recorded here, not seen. Pair with adds from this directory
	// first (the common rename), then the bounded cross-directory window.
	var missingHere []Entry
	for _, p := range prior {
		if !seen[p.RelPath] {
			missingHere = append(missingHere, p)
		}
	}
	var vanishedSubs []string
	for _, ks := range knownSubs {
		if !presentSubs[ks] {
			vanishedSubs = append(vanishedSubs, ks)
		}
	}
	if len(missingHere) > 0 || len(vanishedSubs) > 0 {
		if offline, oerr := run.checkOffline(); oerr != nil || offline {
			return nil, oerr
		}
	}
	if len(missingHere) > 0 {
		dirChanged = true
	}
	addedHere, missingHere = pairMoves(addedHere, missingHere, func(c Change) {
		if run.emitErr == nil {
			run.emitErr = run.emit(ctx, c)
		}
	})
	if run.emitErr != nil {
		return nil, run.emitErr
	}
	for _, e := range addedHere {
		for _, c := range run.moves.addAdded(e) {
			if err := run.emit(ctx, c); err != nil {
				return nil, err
			}
		}
	}
	for _, e := range missingHere {
		if err := run.movesMissing(ctx, e); err != nil {
			return nil, err
		}
	}
	// Vanished subdirectories: their recorded files go Missing.
	for _, ks := range vanishedSubs {
		dirChanged = true
		if err := run.emitMissingTree(ctx, ks); err != nil {
			return nil, err
		}
	}
	if dirChanged && haveFP && !fingerprintMoved {
		run.sum.Status.DirTimesUnreliable = true
		run.force = true
	}
	run.sum.FilesSeen += int64(currentFiles)
	// While anything here is still settling or unreadable, keep the old
	// fingerprint so the next scan lists this directory again.
	if run.pendingInDir == 0 && !dirIncomplete {
		fp := DirFingerprint{ModTime: dirInfo.ModTime(), EntryCount: len(raw)}
		if diskRel != rel {
			fp.DiskRel = diskRel
		}
		if err := s.Sink.DirSeen(run.root.ID, rel, fp); err != nil {
			return nil, err
		}
	}
	return subs, nil
}

// noteSeen compares a current entry with its prior record.
func (run *scanRun) noteSeen(e Entry, priorByKey map[string]Entry, seen map[string]bool, dirChanged *bool, addedHere *[]Entry, ctx context.Context) {
	seen[e.RelPath] = true
	p, ok := priorByKey[e.RelPath]
	if !ok {
		*dirChanged = true
		if run.settled(e) {
			*addedHere = append(*addedHere, e)
		} else {
			run.pendingInDir++
			run.sum.Pending = append(run.sum.Pending, e)
		}
		return
	}
	if p.Size != e.Size || !p.ModTime.Equal(e.ModTime) {
		*dirChanged = true
		if run.settled(e) {
			if run.emitErr == nil {
				run.emitErr = run.emit(ctx, Change{Op: Modified, Entry: e})
			}
		} else {
			run.pendingInDir++
			run.sum.Pending = append(run.sum.Pending, e)
		}
	}
}

// settled reports whether a file stopped changing long enough ago and is no
// longer growing since the previous observation.
func (run *scanRun) settled(e Entry) bool {
	s := run.s
	key := e.RootID + "\x00" + e.RelPath
	ageOK := !e.ModTime.After(run.now.Add(-s.settleAge()))

	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if prev, wasPending := s.pending[key]; wasPending {
		if prev.size != e.Size || !prev.mod.Equal(e.ModTime) {
			// Still growing or changing: hold pending even if the copy tool
			// preserved an older mtime or the NAS clock lags behind.
			s.pending[key] = pendingSample{size: e.Size, mod: e.ModTime}
			return false
		}
		if ageOK {
			delete(s.pending, key)
			return true
		}
		return false
	}
	if !ageOK {
		if s.pending == nil {
			s.pending = make(map[string]pendingSample)
		}
		s.pending[key] = pendingSample{size: e.Size, mod: e.ModTime}
		return false
	}
	return true
}

func (run *scanRun) entryFor(rel, diskRel, abs string, kind Kind) (Entry, error) {
	release := run.s.acquire(run.device, run.class)
	st, err := os.Stat(abs)
	if err != nil {
		release()
		return Entry{}, err
	}
	key := fileKeyOf(abs, st)
	release()
	size := st.Size()
	mod := st.ModTime()
	if st.IsDir() {
		size = 0
		if kind == Disc {
			mod = discModTime(abs, mod)
		}
	}
	return Entry{
		RootID: run.root.ID, RelPath: rel, DiskRelPath: diskRel,
		Size: size, ModTime: mod, Kind: kind,
		Key: key,
	}, nil
}

// discModTime returns the newest mtime among the disc root and its BDMV/VIDEO_TS
// subfolders so an in-progress rip into BDMV/STREAM isn't emitted early.
func discModTime(abs string, base time.Time) time.Time {
	latest := base
	for _, sub := range []string{"BDMV", filepath.Join("BDMV", "STREAM"), "VIDEO_TS"} {
		if st, err := os.Stat(filepath.Join(abs, sub)); err == nil && st.ModTime().After(latest) {
			latest = st.ModTime()
		}
	}
	return latest
}

// resolveLink follows a symlink only when the target stays inside one of
// the registered roots or AllowedSymlinkRoots.
func (run *scanRun) resolveLink(abs string) (string, bool) {
	target, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	target = filepath.Clean(target)
	for _, r := range run.s.roots {
		rootAbs, err := filepath.EvalSymlinks(r.Path)
		if err != nil {
			rootAbs = r.Path
		}
		if pathInside(filepath.Clean(rootAbs), target) {
			return target, true
		}
	}
	for _, base := range run.s.AllowedSymlinkRoots {
		if base == "" {
			continue
		}
		baseAbs, err := filepath.EvalSymlinks(base)
		if err != nil {
			baseAbs = base
		}
		if pathInside(filepath.Clean(baseAbs), target) {
			return target, true
		}
	}
	return "", false
}

func pathInside(root, target string) bool {
	r := fold(root)
	t := fold(target)
	if r == t {
		return true
	}
	rel, err := filepath.Rel(r, t)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func keyIn(k FileKey, list []FileKey) bool {
	for _, x := range list {
		if x == k {
			return true
		}
	}
	return false
}

func discDirStatus(abs string) (isDisc bool, unreadable bool) {
	for _, name := range []string{"BDMV", "VIDEO_TS"} {
		st, err := os.Stat(filepath.Join(abs, name))
		if err == nil && st.IsDir() {
			return true, false
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			unreadable = true
		}
	}
	return false, unreadable
}

func isDiscDir(abs string) bool {
	isDisc, _ := discDirStatus(abs)
	return isDisc
}
