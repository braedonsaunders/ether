package match

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Finder looks on the accounts for the copies that an import knows of. It adds nothing
// and searches for nothing. It is of one term of the leader, and used by one goroutine.
type Finder struct {
	Sources
	// Known gives a torrent the target of a title: resolver.KnownForKeep.
	Known func(context.Context, *core.Title, core.Release) (core.Release, bool)
	// Names lists what the accounts call their torrents: debrid.Service.KeepAccountNames.
	Names func(context.Context) []debrid.KeepNames

	names  []debrid.KeepNames
	called map[string]string // a torrent's name, by its hash
	at     time.Time
}

const (
	// namesLife is how long a reading of the names serves.
	namesLife = time.Hour
	// namesRetry is how soon another is made after one that failed.
	namesRetry = 10 * time.Minute
	// maxNamed is how many torrents are looked into for one file by its names.
	maxNamed = 8
)

// Forget lets go of the names, once there is no import any more.
func (f *Finder) Forget() { f.names, f.called, f.at = nil, nil, time.Time{} }

// Prepare reads what the accounts list, if that is not known: a person sees then which
// of them do not say all they have (debrid.Service.KeepCutLists).
func (f *Finder) Prepare(ctx context.Context) {
	if f.Names != nil {
		f.readNames(core.WithKeptBackground(ctx))
	}
}

func (f *Finder) readNames(ctx context.Context) {
	life := namesLife
	if slices.ContainsFunc(f.names, func(n debrid.KeepNames) bool { return n.Err != nil }) {
		life = namesRetry
	}
	if !f.at.IsZero() && time.Since(f.at) < life {
		return
	}
	f.names, f.called, f.at = f.Names(ctx), map[string]string{}, time.Now()
	for _, n := range f.names {
		maps.Copy(f.called, n.Listed)
	}
}

// Find looks for the copy of each title. A nil error says that every one that is not
// among the found ones is on no account, as far as those can say: an account that cannot
// be read now is an error, until nobody waits for it any more (debrid.KeepInventory.Left).
func (f *Finder) Find(ctx context.Context, wants []keep.ImportWant) (keep.ImportFound, error) {
	out := &foundCopies{pass: f.newPass(), copies: map[core.RatingKey]decision{}}
	p := out.pass
	p.imports, p.wrong, p.unlisted = true, map[string]bool{}, map[keep.OpenContent]bool{}
	if p.invalid || f.Known == nil || f.Names == nil {
		return nil, errors.New("keep: incomplete matcher sources")
	}
	if core.ExplicitPlay(ctx) {
		return nil, core.ErrSourceUnavailable
	}
	ctx = core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)
	now, err := p.Store.DatabaseTime(ctx)
	if err == nil {
		err = p.load(ctx, now)
	}
	if err != nil {
		return nil, err
	}
	p.read(ctx, func() (decision, bool) { return decision{}, false })
	f.readNames(ctx)
	for _, w := range wants {
		t, untitled := p.title(ctx, w.Title)
		if err := cmp.Or(ctx.Err(), untitled.Err); err != nil {
			out.Close()
			return nil, err
		}
		if t == nil || t.IsFutureRelease(now) {
			continue
		}
		if err := f.findCopy(ctx, out, t, w.Copy, now); err != nil {
			out.Close()
			if len(p.unread) > 0 {
				slices.Sort(p.unread)
				err = &keep.AccountsUnread{Providers: slices.Compact(p.unread), Err: err}
			}
			return nil, err
		}
	}
	return out, ctx.Err()
}

// findCopy goes the ways there are to a file, the surest first: its torrent's hash, the
// paths that name it in its torrent's folder, and the name of its release. A name only
// says where to look, so the file has to have the very size. If two torrents fit, neither
// is taken.
func (f *Finder) findCopy(ctx context.Context, out *foundCopies, t *core.Title, c keep.ImportCopy, now time.Time) error {
	var names []string
	for _, p := range c.From {
		names = append(names, pathNames(p)...)
	}
	ways := [][]string{nil, f.named(names...), f.named(c.Name)}
	if torrentHash(c.Hash) {
		ways[0] = []string{c.Hash}
	}
	for i, hashes := range ways {
		size := int64(0)
		if i > 0 {
			size = c.Size
			if size <= 0 {
				continue
			}
		}
		var fits []decision
		for _, hash := range hashes {
			d, ok, err := f.fits(ctx, out, t, hash, c.Name, size, now)
			if err != nil {
				return err
			}
			if ok {
				fits = append(fits, d)
			}
		}
		if len(fits) > 0 {
			if len(fits) == 1 {
				out.copies[t.Key] = fits[0]
			}
			return nil
		}
	}
	if c.Size > 0 && (c.Name != "" || len(names) > 0) {
		return f.unread(out.pass) // it can be there under such a name
	}
	return nil
}

// unread is why the names of an account are not known that somebody waits for.
func (f *Finder) unread(p *pass) (err error) {
	for _, n := range f.names {
		if n.Err == nil {
			continue
		}
		if slices.ContainsFunc(p.accounts, func(a debrid.KeepInventory) bool { return a.ProviderID == n.ProviderID && !a.Left && !a.NoAdds }) {
			err = errors.Join(err, n.Err)
			p.unread = append(p.unread, n.ProviderID)
		}
	}
	return err
}

// named are the torrents that an account lists under one of these names; none if they
// are too many to be told apart.
func (f *Finder) named(names ...string) (out []string) {
	for _, name := range names {
		for _, n := range f.names {
			for _, hash := range n.Hashes[debrid.KeepNameKey(name)] {
				if !slices.Contains(out, hash) {
					out = append(out, hash)
				}
			}
		}
	}
	if len(out) > maxNamed {
		return nil
	}
	return out
}

// pathNames are what a torrent can be called whose file is at p: the file itself, or any
// folder above it.
func pathNames(p string) (out []string) {
	for _, name := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if name = strings.TrimSpace(name); name != "" && !strings.HasSuffix(name, ":") {
			out = append(out, name)
		}
	}
	slices.Reverse(out)
	return out
}

// fits looks whether the torrent hash has t's file on an account, with size of that very
// size, by the proof a season's torrent is bound by.
func (f *Finder) fits(ctx context.Context, out *foundCopies, t *core.Title, hash, name string, size int64, now time.Time) (decision, bool, error) {
	p := out.pass
	r := core.Release{ID: "arr-torrent-" + hash, Protocol: core.ProtocolTorrent, InfoHash: hash, MagnetURL: newznab.BareMagnet(hash), Name: cmp.Or(f.called[hash], name, hash)}
	switch e, err := p.Vault.Entry(ctx, vault.TorrentKey(hash)); {
	case err == nil && e.Health == vault.HealthDead:
		return decision{}, false, nil
	case err == nil:
		r = vault.ReleaseFor(e)
		r.Private = e.Private
	case !errors.Is(err, vault.ErrNotFound):
		return decision{}, false, err
	}
	r, ok := f.Known(ctx, t, r)
	if !ok {
		return decision{}, false, nil
	}
	p.size, p.unread = size, nil
	b := probes{prefix: sha256.New()}
	b.candidate(r, p)
	out.hold(p.Vault, hash)
	d, why, err := p.torrent(ctx, t, r, &b, now)
	if err != nil {
		return decision{}, false, err
	}
	d.binding.ReleaseID = r.ID
	return d, why == "matched", nil
}

// foundCopies is what a Finder found, for as long as it is not closed.
type foundCopies struct {
	pass   *pass
	copies map[core.RatingKey]decision
	held   map[string]bool
	leave  []func()
}

// hold keeps the record of a torrent from being cleaned up before a title is bound to it.
func (f *foundCopies) hold(v vault.Store, hash string) {
	if f.held[hash] {
		return
	}
	if f.held == nil {
		f.held = map[string]bool{}
	}
	f.held[hash] = true
	f.leave = append(f.leave, vault.Hold(v, string(vault.TorrentKey(hash))))
}

func (f *foundCopies) Close() {
	for _, leave := range f.leave {
		leave()
	}
	f.leave = nil
}

func (f *foundCopies) Has(title core.RatingKey) bool { return len(f.copies[title].routes) > 0 }

// Bindings are the copies of these titles, a torrent at a time and keep.BindMost titles
// at most.
func (f *foundCopies) Bindings(ctx context.Context, titles []core.RatingKey) ([]keep.ImportBinding, error) {
	p := f.pass
	by := map[string][]core.RatingKey{}
	var order []string
	for _, title := range titles {
		if !f.Has(title) {
			continue
		}
		hash := f.copies[title].hold.ContentKey
		if by[hash] == nil {
			order = append(order, hash)
		}
		by[hash] = append(by[hash], title)
	}
	var out []keep.ImportBinding
	for _, hash := range order {
		for part := range slices.Chunk(by[hash], keep.BindMost) {
			first := f.copies[part[0]]
			var routes []keep.Route
			gone := map[string]bool{} // or about to be, by its provider and id
			for _, title := range part {
				for _, r := range f.copies[title].routes {
					at := r.ProviderID + " " + r.ItemID
					if _, asked := gone[at]; asked {
						continue
					}
					started, err := p.RemovalStarted(ctx, credential(p.accounts, r.ProviderID), r.ItemID, hash)
					if err != nil {
						return nil, err
					}
					if gone[at] = started; !started {
						routes = append(routes, r)
					}
				}
			}
			fills := make([]keep.Fill, len(part))
			files := make([]*keep.Binding, len(part))
			for i, title := range part {
				d := f.copies[title]
				on := slices.IndexFunc(d.routes, func(r keep.Route) bool { return !gone[r.ProviderID+" "+r.ItemID] })
				if on < 0 {
					return nil, keep.ErrStale
				}
				row := core.Release{ID: d.binding.ReleaseID, Name: d.hold.Name, InfoHash: hash, Protocol: core.ProtocolTorrent}
				fills[i] = keep.Fill{Vacancy: keep.Vacancy{TitleKey: title}, Binding: d.binding, Route: d.routes[on], Allowed: func() bool { return p.Bars == nil || !p.Bars(title, row) }}
				files[i] = &fills[i].Binding
			}
			if !keep.Verify(ctx, p.Vault, vault.TorrentKey(hash), files...) || !p.privacyHolds(ctx, first) {
				return nil, keep.ErrStale
			}
			out = append(out, keep.ImportBinding{Hold: first.hold, Routes: routes, Fills: fills, Check: first.publicationCheck(p.accounts)})
		}
	}
	return out, nil
}

func credential(accounts []debrid.KeepInventory, provider string) string {
	for _, a := range accounts {
		if a.ProviderID == provider {
			return a.CredentialFP
		}
	}
	return ""
}
