// Package match implements a read-only Keep pass. Its only writes are local.
package match

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Sources supplies the catalogue, resolver.SearchForKeep and debrid.KeepInventories.
// MemberHealth reads existing evidence for one exact member, never samples articles.
type Sources struct {
	Store             *keep.Store
	Vault             vault.Store
	Title             func(context.Context, core.RatingKey) (*core.Title, error)
	Search            func(context.Context, *core.Title, string) ([]core.Release, error)
	Inventories       func(context.Context) []debrid.KeepInventory
	UsenetFingerprint string
	MemberHealth      func(context.Context, vault.Key, vault.Member) (vault.Health, time.Time)
}

// NewPass returns one sequential step for the runner's five-minute window.
func (s Sources) NewPass() runner.Step {
	return &pass{Sources: s, results: make(map[request]decision), details: make(map[itemKey][]debrid.KeepFile)}
}

type request struct {
	title           core.RatingKey
	profile, choice string
	picked          bool
}
type pass struct {
	Sources
	loaded                   bool
	loadedAt                 time.Time
	accounts                 []debrid.KeepInventory
	results                  map[request]decision
	details                  map[itemKey][]debrid.KeepFile
	detailBytes, resultBytes int
}

// Resume carries source identity across a wait. Next advances through the
// ordered detail probes when a large account needs multiple bounded reads.
type Resume struct {
	Version    int    `json:"v"`
	Source     string `json:"source"`
	Release    string `json:"release"`
	Next       int    `json:"next,omitempty"`
	Offset     int    `json:"offset,omitempty"`
	Prefix     string `json:"prefix,omitempty"`
	Uncertain  bool   `json:"uncertain,omitempty"`
	CacheSince int64  `json:"cacheSince,omitempty"` // oldest cache-only evidence, database milliseconds
}

func (r Resume) encode() string {
	if r.Release == "" {
		return ""
	}
	b, _ := json.Marshal(r)
	return string(b)
}

type decision struct {
	result  runner.Result
	hold    keep.Hold
	binding keep.Binding
	routes  []keep.Route
}

func (d decision) publish(ctx context.Context, tx *keep.Store, j keep.Job) error {
	if err := tx.Publish(ctx, j, d.hold, d.routes[0], d.binding); err != nil {
		return err
	}
	if len(d.routes) == 1 {
		return nil
	}
	h, err := tx.PutHold(ctx, d.hold)
	if err != nil {
		return err
	}
	for _, r := range d.routes[1:] {
		r.HoldID = h.ID
		if err := tx.PutRoute(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

func (p *pass) current() bool {
	for _, a := range p.accounts {
		if a.Current != nil && !a.Current() {
			return false
		}
	}
	return true
}

func (p *pass) Run(ctx context.Context, j keep.Job) runner.Result {
	if core.ExplicitPlay(ctx) {
		return runner.Result{Err: core.ErrSourceUnavailable}
	}
	ctx, stop := context.WithTimeout(core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep), 90*time.Second)
	defer stop()
	k, err := p.Store.Get(ctx, j.KeepID)
	if err != nil {
		return runner.Result{Err: err}
	}
	key := request{title: j.TitleKey, profile: k.Profile}
	var prior Resume
	picked := j.Reason == keep.ReasonPicked
	key.picked = picked
	if j.ResumeRelease != "" {
		if json.Unmarshal([]byte(j.ResumeRelease), &prior) != nil {
			prior = Resume{}
		}
	}
	if picked && (prior.Version != 1 || prior.Release == "" || prior.Source == "") {
		return runner.Result{Err: core.ErrSourceUnavailable}
	}
	if picked || prior.Prefix != "" {
		key.choice = j.ResumeRelease
	}
	if !p.current() {
		return runner.Result{Verdict: runner.AccountUnreadable}
	}
	now, err := p.Store.DatabaseTime(ctx)
	if err != nil {
		return runner.Result{Err: err}
	}
	d, ok := p.results[key]
	if ok && d.hold.Protocol == core.ProtocolUsenet && len(d.routes) > 0 && now.Sub(d.hold.VerifiedAt) >= memberFreshness {
		ok = false
	}
	if !ok {
		t, err := p.Title(ctx, j.TitleKey)
		if err != nil {
			return runner.Result{Err: err}
		}
		if t == nil || t.Key != j.TitleKey {
			return runner.Result{Err: core.ErrNotFound}
		}
		if t.IsFutureRelease(now) {
			return runner.Result{Verdict: runner.Unreleased, ReleaseDate: t.Released}
		}
		d = p.match(ctx, t, k.Profile, prior, picked, now)
		if ctx.Err() != nil {
			return runner.Result{Err: ctx.Err()}
		}
		if !p.current() {
			return runner.Result{Verdict: runner.AccountUnreadable}
		}
		// Cache decisions, never raw search responses, account links or payloads.
		// Do not extend a previous pass's negative cache window by caching
		// a resumed miss for the lifetime of this pass.
		resumedMiss := prior.CacheSince != 0 && d.result.Verdict == runner.AwaitingAdd
		if len(p.results) < 512 && d.result.Err == nil && !resumedMiss {
			cost := len(key.profile) + len(key.choice) + len(d.result.ResumeRelease) + len(d.hold.Name) + len(d.hold.ReleaseID)
			for _, r := range d.routes {
				for _, path := range r.Selection.Paths {
					cost += len(path) + 16
				}
			}
			for _, a := range d.result.Attempts {
				cost += len(a.ReleaseID) + 64
			}
			if cost+p.resultBytes <= 8<<20 {
				p.results[key] = d
				p.resultBytes += cost
			}
		}
	}
	r := d.result
	if len(d.routes) > 0 {
		// Bridge the gap between verification and the durable binding. A cached
		// decision can outlive its first binding, for example after Unkeep.
		r.Release = vault.Hold(p.Vault, d.hold.VaultKey)
		rec, err := p.Vault.Get(ctx, vault.Key(d.hold.VaultKey))
		if err != nil || rec.Key != vault.Key(d.hold.VaultKey) || d.hold.Protocol == core.ProtocolTorrent && !covers(rec, rec.Key, d.binding) {
			r.Release()
			delete(p.results, key)
			return runner.Result{Err: vault.ErrPayloadMissing}
		}
		r.Publish = func(ctx context.Context, tx *keep.Store, j keep.Job) error {
			if !p.current() {
				return keep.ErrStale
			}
			return d.publish(ctx, tx, j)
		}
	}
	return r
}

const (
	maxCandidates = 128
	maxDetails    = 16
)

func (p *pass) match(ctx context.Context, t *core.Title, profile string, prior Resume, picked bool, now time.Time) decision {
	rows, searchErr := p.Search(ctx, t, profile)
	if picked {
		rows = slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool {
			return prior.Version != 1 || r.ID != prior.Release || r.IndexerID != prior.Source
		})
	}
	rows = slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool {
		return r.ID == "" || r.Private || r.Protocol != core.ProtocolTorrent && r.Protocol != core.ProtocolUsenet
	})
	var best Resume
	if len(rows) != 0 {
		best = Resume{Version: 1, Source: rows[0].IndexerID, Release: rows[0].ID}
	}
	var attempts []keep.Attempt
	var issue error
	var pending, missing bool
	budget := probes{left: maxDetails, prefix: sha256.New()}
	// A cursor is a performance hint, never authority to reuse a match.
	// Reject it if the ordered candidates or account items have changed.
	start := 0
	if prior.Version == 1 && prior.Prefix != "" && prior.Offset >= 0 && prior.Offset < len(rows) && prior.Next >= 0 {
		start = prior.Offset
		budget.skip = prior.Next
		budget.want = prior.Prefix
		missing = prior.Uncertain
	}
	for i, r := range rows {
		if r.Protocol == core.ProtocolTorrent && !p.loaded {
			if p.Inventories != nil {
				p.accounts = p.Inventories(ctx)
			}
			p.loaded = true
			p.loadedAt = now
		}
		budget.candidate(r, p.accounts)
		if i < start || budget.skip > 0 {
			budget.skippedCache = budget.cacheOnly
		}
		if i < start {
			continue
		}
		if i == start && budget.skip == 0 && budget.want != "" && budget.digest() != budget.want {
			return decision{result: runner.Result{Verdict: runner.Retry, ResumeRelease: best.encode()}}
		}
		if i >= start+maxCandidates {
			best.Offset, best.Prefix = i, budget.digest()
			budget.exhausted = true
			break
		}
		if ctx.Err() != nil {
			return decision{result: runner.Result{Err: ctx.Err()}}
		}
		var d decision
		var outcome string
		var err error
		switch r.Protocol {
		case core.ProtocolTorrent:
			d, outcome, err = p.torrent(ctx, t, r, &budget, now)
		case core.ProtocolUsenet:
			d, outcome, err = p.usenet(ctx, t, r, now)
		default:
			continue
		}
		attempts = append(attempts, keep.Attempt{ReleaseID: r.ID, Outcome: outcome})
		if outcome == "matched" {
			if picked {
				d.binding.BoundBy = keep.BoundByPick
			}
			d.result = runner.Result{Verdict: runner.Matched, Attempts: attempts}
			return d
		}
		if outcome == "pending" {
			pending = true
		}
		if outcome == "missing" || outcome == "health-unverified" {
			missing = true
		}
		if err != nil && issue == nil {
			issue = err
		}
		if budget.invalid || budget.skip > 0 {
			return decision{result: runner.Result{Verdict: runner.Retry, ResumeRelease: best.encode()}}
		}
		if budget.exhausted {
			best.Offset, best.Next, best.Prefix = i, budget.position, budget.digest()
			break
		}
	}
	result := runner.Result{Attempts: attempts}
	// Cache-only accounts have no list to invalidate a skipped miss.
	// Carry the original observation window across continuations. Finish
	// scanning for positives, but retry from the top after it expires.
	if budget.cacheOnly {
		since := p.loadedAt
		if budget.skippedCache {
			since = time.UnixMilli(prior.CacheSince)
			if prior.CacheSince == 0 || since.After(now) || now.Sub(since) >= 5*time.Minute {
				missing = true
			}
		}
		if budget.exhausted {
			best.CacheSince = since.UnixMilli()
		}
	}
	if budget.exhausted {
		best.Uncertain = missing || pending || issue != nil || searchErr != nil
	}
	if budget.exhausted || prior.Prefix != "" {
		result.ResumeRelease = best.encode()
	}
	switch {
	case errors.Is(issue, core.ErrWaitingForSlot):
		result.Verdict, result.Err = runner.Retry, issue
	case issue != nil:
		result.Verdict, result.Err = runner.AccountUnreadable, issue
	case budget.exhausted:
		result.Verdict = runner.Retry
	case pending:
		result.Verdict = runner.Downloading
	case missing || searchErr != nil:
		result.Verdict, result.Err = runner.Retry, searchErr
	default:
		result.Verdict = runner.AwaitingAdd
		result.ResumeRelease = best.encode()
	}
	return decision{result: result}
}

type itemKey struct{ provider, fp, hash, id string }
type probes struct {
	left, skip, position    int
	exhausted, invalid      bool
	cacheOnly, skippedCache bool
	prefix, items           hash.Hash
	want                    string
}

func (b *probes) candidate(r core.Release, accounts []debrid.KeepInventory) {
	b.position = 0
	// Bind even a skipped release to all relevant inventory rows. Include
	// empty lists, pending downloads and partial reads, not just detail hits.
	b.items = sha256.New()
	enc := json.NewEncoder(b.prefix)
	hash := r.TorrentInfoHash()
	_ = enc.Encode([]string{r.IndexerID, r.ID, r.Protocol, hash, r.ContentID})
	if r.Protocol == core.ProtocolTorrent {
		for _, a := range accounts {
			b.cacheOnly = b.cacheOnly || a.CacheOnly
			_ = enc.Encode([]string{a.ProviderID, a.Fingerprint})
			_ = enc.Encode([2]bool{a.CacheOnly, a.Err != nil})
			_ = enc.Encode(a.Items[hash])
		}
	}
}

func (b *probes) note(k itemKey) {
	_ = json.NewEncoder(b.items).Encode([]string{k.provider, k.fp, k.hash, k.id})
}
func (b *probes) digest() string {
	data := b.prefix.Sum(nil)
	if b.position > 0 {
		data = b.items.Sum(data)
	}
	return hex.EncodeToString(data)
}

func (p *pass) files(ctx context.Context, a debrid.KeepInventory, hash, id string, b *probes) ([]debrid.KeepFile, error) {
	key := itemKey{a.ProviderID, a.Fingerprint, hash, id}
	if b.skip > 0 {
		b.skip--
		b.position++
		b.note(key)
		if b.skip == 0 && b.digest() != b.want {
			b.invalid = true
		}
		return nil, nil
	}
	if f, ok := p.details[key]; ok {
		b.note(key)
		b.position++
		return f, nil
	}
	if b.left == 0 {
		b.exhausted = true
		return nil, nil
	}
	b.note(key)
	b.position++
	b.left--
	f, err := a.Files(ctx, hash, id)
	if err == nil && len(p.details) < 1024 {
		size := 0
		for _, file := range f {
			size += len(file.Path) + 32
		}
		if size+p.detailBytes <= 8<<20 {
			p.details[key] = f
			p.detailBytes += size
		}
	}
	return f, err
}

func (p *pass) torrent(ctx context.Context, t *core.Title, r core.Release, b *probes, now time.Time) (decision, string, error) {
	hash := r.TorrentInfoHash()
	if len(hash) != 40 || core.PrivateHashSeen(hash) {
		return decision{}, "no-hash", nil
	}
	if _, err := hex.DecodeString(hash); err != nil {
		return decision{}, "no-hash", nil
	}
	var issue error
	var pending bool
	var d decision
	var payload []debrid.KeepFile
	for _, a := range p.accounts {
		if a.Err != nil {
			issue = a.Err
		}
		if a.Fingerprint == "" || a.ProviderID == "" {
			if issue == nil {
				issue = debrid.ErrListIncomplete
			}
			continue
		}
		items := a.Items[hash]
		if a.CacheOnly {
			items = []debrid.KeepItem{{}}
		}
		for _, it := range items {
			if ctx.Err() != nil {
				return decision{}, "unreadable", ctx.Err()
			}
			if it.Pending {
				pending = true
				continue
			}
			files, err := p.files(ctx, a, hash, it.ID, b)
			if b.exhausted || b.invalid {
				break
			}
			if err != nil {
				issue = err
				continue
			}
			if len(files) == 0 {
				continue
			}
			choice, selection, ok := choose(t, r, files)
			if !ok {
				continue
			}
			if len(d.routes) == 0 {
				d.binding = keep.Binding{FilePath: choice.Path, FileSize: choice.Size, BoundBy: keep.BoundByMatch}
				payload = files
			}
			if choice.Path != d.binding.FilePath || choice.Size != d.binding.FileSize {
				continue
			}
			route := keep.Route{ProviderID: a.ProviderID, AccountFP: a.Fingerprint, ItemID: it.ID, Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: selection, SeenAt: now}
			if a.CacheOnly {
				route.Origin, route.Status = keep.OriginServed, keep.RouteCached
			}
			d.routes = append(d.routes, route)
		}
		if b.exhausted || b.invalid {
			break
		}
	}
	if len(d.routes) > 0 {
		r.InfoHash = hash
		key, err := p.descriptor(ctx, r, payload, d.binding)
		if err != nil {
			return decision{}, "missing", nil
		}
		d.hold = keep.Hold{ReleaseID: r.ID, Protocol: core.ProtocolTorrent, ContentKey: hash, Name: r.Name, Size: r.Size, VaultKey: string(key), VerifiedAt: now}
		return d, "matched", nil
	}
	if pending {
		return decision{}, "pending", issue
	}
	if issue != nil {
		return decision{}, "unreadable", issue
	}
	return decision{}, "not-held", nil
}
