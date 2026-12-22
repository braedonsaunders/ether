package match

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Choose from the actual list before testing selection. Filtering first
// could turn a pack into a misleading single-file match or shift an index.
func choose(t *core.Title, r core.Release, files []debrid.KeepFile) (debrid.File, keep.Selection, bool) {
	list, selection, ok := fileList(files)
	if !ok {
		return debrid.File{}, selection, false
	}
	// Keep's one file rule, the one a kept Play checks the binding by.
	chosen, err := debrid.KeepChoose(list, releaseTarget(r), r, t)
	if err != nil || !selection.Covers(chosen.Path) {
		return chosen, selection, false
	}
	return chosen, selection, true
}

// unusable reports a finished item whose non-empty file list Keep cannot
// bind for the title: the file choice takes nothing, the chosen file is
// not selected, or the list is malformed. Reconciliation asks to adopt
// exactly such a list, so this is the one decision that ends what adoption
// can never take.
func unusable(t *core.Title, r core.Release, files []debrid.KeepFile) bool {
	_, _, ok := choose(t, r, files)
	return len(files) > 0 && !ok
}

func releaseTarget(r core.Release) core.ReleaseTarget {
	if r.Target != nil {
		return *r.Target
	}
	return core.ReleaseTarget{}
}

// fileList is an item's files as Keep's file choice reads them, and the
// selection on it; false for a list with an empty, link-like or repeated
// path.
func fileList(files []debrid.KeepFile) ([]debrid.File, keep.Selection, bool) {
	var selection keep.Selection
	var list []debrid.File
	seen := map[string]bool{}
	for _, f := range files {
		if f.Path == "" || strings.Contains(f.Path, "://") || seen[f.Path] {
			return nil, selection, false
		}
		seen[f.Path] = true
		list = append(list, debrid.File{Path: f.Path, Size: f.Size})
		if f.Selected {
			selection.Paths = append(selection.Paths, f.Path)
		}
	}
	return list, selection, true
}

// Content reads what the vault says of torrent content hash now. Dead
// content is never bound, so nothing of it is added or selected, its item
// is no progress, and an add already open for it ends as unusable.
func Content(v vault.Store) func(ctx context.Context, hash string) (debrid.KeepContent, error) {
	return func(ctx context.Context, hash string) (debrid.KeepContent, error) {
		entry, err := alive(ctx, v, hash)
		dead := errors.Is(err, vault.ErrDead)
		if dead {
			err = nil
		}
		return debrid.KeepContent{Private: entry.Private, Dead: dead}, err
	}
}

// alive returns the vault entry of torrent content hash, empty when there is
// none, and vault.ErrDead when it is dead.
func alive(ctx context.Context, v vault.Store, hash string) (vault.Entry, error) {
	entry, err := v.Entry(ctx, vault.TorrentKey(hash))
	switch {
	case errors.Is(err, vault.ErrNotFound):
		return vault.Entry{}, nil
	case err == nil && entry.Health == vault.HealthDead:
		return entry, vault.ErrDead
	}
	return entry, err
}

// A missing payload is recoverable from the item itself. Preserve richer
// metadata whenever the existing record already describes the chosen file.
// The vault entry is read first: a dead copy is never bound or revived. The
// record is private when the release, the entry or the hash record says so,
// one step stricter than Play's per-copy rule, because an unattended job
// must not bind a public twin of a private torrent as public. A private
// record is written with a bare hash; tracker data is never carried over.
func (p *pass) descriptor(ctx context.Context, r core.Release, files []debrid.KeepFile, b keep.Binding, bound string) (vault.Key, bool, error) {
	key := vault.TorrentKey(r.InfoHash)
	entry, err := alive(ctx, p.Vault, r.InfoHash)
	if err != nil {
		return "", false, err
	}
	private := r.Private || entry.Private || core.PrivateHashSeen(r.InfoHash)
	old, err := p.Vault.Get(ctx, key)
	// A pick of the copy the title is bound to (bound, pass.bound) keeps
	// the record as it is when it covers the file: a privacy-only rewrite
	// would change the record under the published binding before the pick
	// publishes. The pick itself stays private, and one published through
	// its own private add rewrites the record then (decision.seal).
	if err == nil && b.CoveredBy(old, key) && (!private || entry.Private || bound != "" && string(key) == bound) {
		return key, private, nil
	}
	if err != nil && !errors.Is(err, vault.ErrNotFound) && !errors.Is(err, vault.ErrPayloadMissing) {
		return "", false, err
	}
	var vs []vault.TorrentFile
	known := map[string]int{}
	if old != nil && old.Torrent != nil {
		if old.Torrent.InfoHash != r.InfoHash {
			return "", false, vault.ErrPayloadMissing
		}
		vs = slices.Clone(old.Torrent.Files)
		for i, f := range vs {
			known[f.Path] = i
		}
	}
	for _, f := range files {
		if i, ok := known[f.Path]; ok {
			if vs[i].Size > 0 && vs[i].Size != f.Size {
				return "", false, vault.ErrPayloadMissing
			}
			vs[i].Size = f.Size
			continue
		}
		vs = append(vs, vault.TorrentFile{Path: f.Path, Size: f.Size})
	}
	r.Private = private
	r.SetTorrentSource("", nil)
	r.MagnetURL = ""
	req := vault.TorrentRecord(r, vs, nil)
	if !private && old != nil && old.Torrent != nil {
		req.Torrent.Magnet = old.Torrent.Magnet
	}
	stored, err := p.rewrite(ctx, key, req)
	if err != nil {
		return "", false, err
	}
	rec, err := p.Vault.Get(ctx, key)
	if err != nil || stored != key || !b.CoveredBy(rec, key) {
		return "", false, vault.ErrPayloadMissing
	}
	return key, private, nil
}

// rewrite is the one way Keep writes a torrent record. Other titles can be
// bound to files of the same record: the proofs the former record gave them
// are carried over to the new one, whatever becomes of this job (a cancel,
// a settlement that fails).
func (p *pass) rewrite(ctx context.Context, key vault.Key, req vault.PutRequest) (vault.Key, error) {
	_, former, formerErr := vault.ReadTorrentFrame(ctx, p.Vault, key)
	stored, err := p.Vault.Put(ctx, req)
	if formerErr != nil {
		return stored, err // no record, so no proof by it
	}
	// Also after an error: the write can have committed.
	carry, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := p.Store.CarryProofs(carry, p.Vault, key, former); err != nil {
		slog.Warn("keep: titles on a rewritten record are no longer proven", "error", err)
	}
	return stored, err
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
			return decision{}, "missing", err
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
	if err == nil && (entry.Private || entry.Health == vault.HealthDead) {
		return decision{}, "not-held", nil
	}
	if err != nil || entry.Kind != vault.KindUsenet {
		return decision{}, "missing", err
	}
	rec, err := p.Vault.Get(ctx, key)
	if err != nil || rec == nil || rec.NZB == nil || vault.ContentKey(rec.NZB) != key || rec.Layout == nil {
		return decision{}, "missing", err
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
	// The layout records the first number parsed from the filename. The
	// chooser has already resolved the catalogue numbering and aliases.
	member := rec.Layout.Members[idx]
	if p.MemberHealth == nil || p.UsenetFingerprint == "" {
		return decision{}, "health-unverified", nil
	}
	health, at := p.MemberHealth(ctx, key, member)
	if health != vault.HealthOK || at.After(now) || now.Sub(at) >= memberFreshness {
		return decision{}, "health-unverified", nil
	}
	// A served pack has no provider item ID. Use a stable per-member
	// identity so another episode cannot overwrite this route's coverage.
	itemID := fmt.Sprintf("member:%x", sha256.Sum256([]byte(member.Name)))
	return decision{
		hold:    keep.Hold{ReleaseID: r.ID, Protocol: core.ProtocolUsenet, ContentKey: string(key), VaultKey: string(key), Name: r.Name, Size: r.Size, VerifiedAt: at},
		binding: keep.Binding{FilePath: f.Path, FileSize: f.Size, BoundBy: keep.BoundByMatch},
		routes:  []keep.Route{{ProviderID: "usenet", ItemID: itemID, AccountFP: p.UsenetFingerprint, Origin: keep.OriginServed, Status: keep.RoutePresent, Selection: keep.Selection{Paths: []string{f.Path}}, SeenAt: at}},
	}, "matched", nil
}
