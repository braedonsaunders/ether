package debrid

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// KeepInventory is positive evidence only. Even an incomplete list can
// supply a match. An error prevents treating a miss as permission to add.
type KeepInventory struct {
	ProviderID, Fingerprint string
	// CredentialFP is the account's credential fingerprint, as a Keep
	// add's receipt names it (not Keep's user fingerprint).
	CredentialFP string
	Items        map[string][]KeepItem
	Err          error
	Current      func() bool
	Files        func(context.Context, string, string) ([]KeepFile, error)
}

type KeepItem struct {
	ID      string
	Pending bool
}

// KeepFile deliberately omits provider links and transient file IDs.
type KeepFile struct {
	Path     string
	Size     int64
	Selected bool
}

// KeepInventories takes one snapshot per configured account. Match hashes
// before requesting details. Hot reload replaces an entry on identity edits.
func (s *Service) KeepInventories(ctx context.Context) []KeepInventory {
	var out []KeepInventory
	for _, e := range s.active() {
		// Only adapters with a library listing can prove account holdings.
		// Skip the others before spending an account slot or making a read.
		switch e.p.(type) {
		case *realDebrid, *allDebrid, *torBox, *debridLink, *offcloud, *torrin:
		default:
			continue
		}
		if len(out) >= 16 || ctx.Err() != nil {
			return append(out, KeepInventory{Err: ErrListIncomplete})
		}
		cfg := e.config()
		inv := KeepInventory{ProviderID: cfg.ID, CredentialFP: e.accountFP(), Items: make(map[string][]KeepItem)}
		current := func() bool { return s.entryByID(cfg.ID) == e }
		inv.Current = current
		read := func(ctx context.Context, fn func(context.Context) error) error {
			if !current() || core.ExplicitPlay(ctx) {
				return ErrListIncomplete
			}
			ctx, cancel := context.WithTimeout(core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep), 20*time.Second)
			defer cancel()
			if err := e.blocked(s.now()); err != nil {
				return err
			}
			if err := e.acquire(ctx); err != nil {
				return err
			}
			defer e.release()
			return e.withCooldown(fn(ctx))
		}
		inv.Err = read(ctx, func(ctx context.Context) error {
			account, err := e.p.Account(ctx)
			if err != nil {
				return err
			}
			inv.Fingerprint = account.KeepFingerprint(cfg, nil)
			if inv.Fingerprint == "" {
				return ErrListIncomplete
			}
			return inv.list(ctx, e.p)
		})
		inv.Files = func(ctx context.Context, hash, id string) (files []KeepFile, err error) {
			err = read(ctx, func(ctx context.Context) error {
				var err error
				files, err = keepFiles(ctx, e.p, hash, id)
				return err
			})
			return
		}
		out = append(out, inv)
	}
	return out
}

type keepState int

const (
	keepUnknown keepState = iota
	keepHeld
	keepPending
	keepFailed
)

type keepCloudRow struct{ RequestID, Status, OriginalLink string }

// A detail read must still be held by the same rule as the listing.
// Only known activity can keep a match pending.
func classifyKeepRow(row any) keepState {
	switch r := row.(type) {
	case rdListItem:
		switch r.Status {
		case "downloaded":
			return keepHeld
		case "magnet_conversion", "waiting_files_selection", "queued", "downloading", "compressing", "uploading":
			return keepPending
		case "error", "magnet_error", "virus", "dead":
			return keepFailed
		}
	case adListed:
		if r.StatusCode == nil || *r.StatusCode < 0 {
			return keepUnknown
		}
		if *r.StatusCode == adStatusReady {
			return keepHeld
		}
		if *r.StatusCode < adStatusReady {
			return keepPending
		}
		return keepFailed
	case tbTorrent:
		return keepTorBoxState(r)
	case tbQueued:
		return keepPending
	case dlTorrent:
		if r.SrvMaint || r.Status < 0 {
			return keepUnknown
		}
		if dlComplete(&r) {
			return keepHeld
		}
		if r.DownloadPercent > 0 {
			return keepPending
		}
	case keepCloudRow:
		switch strings.ToLower(r.Status) {
		case "downloaded":
			return keepHeld
		case "created", "queued", "downloading":
			return keepPending
		case "error", "failed", "canceled", "cancelled", "stalled":
			return keepFailed
		}
	case torrinJob:
		if r.ready() {
			return keepHeld
		}
		switch r.Status {
		case "pending", "queued", "downloading", "processing", "publishing":
			return keepPending
		case "failed", "evicted":
			return keepFailed
		}
	}
	return keepUnknown
}

func (inv *KeepInventory) list(ctx context.Context, p Provider) error {
	seen := map[string]bool{}
	var partial error
	add := func(hash, id string, state keepState) {
		if state == keepFailed {
			return
		}
		if len(hash) == 64 {
			if _, err := hex.DecodeString(hash); err == nil {
				return
			}
		}
		if state == keepUnknown {
			partial = ErrListIncomplete
			return
		}
		hash = strings.ToLower(hash)
		if !reInfoHash.MatchString(hash) || id == "" || len(id) > 256 || seen[id] || len(seen) >= rdListMaxRows {
			partial = ErrListIncomplete
			return
		}
		seen[id] = true
		inv.Items[hash] = append(inv.Items[hash], KeepItem{id, state == keepPending})
	}
	get := apiRequest{method: http.MethodGet}
	switch p := p.(type) {
	case *realDebrid:
		rows, _, err := p.listPages(ctx, true)
		for _, r := range rows {
			add(r.Hash, r.ID, classifyKeepRow(r))
		}
		if err != nil {
			return err
		}
	case *allDebrid:
		get.path = "/v4.1/magnet/status"
		raw, err := p.do(ctx, get)
		if err != nil {
			return err
		}
		rows, err := decodeADMagnetList(raw, true)
		if err != nil {
			return err
		}
		for _, r := range rows {
			add(r.Hash, r.ID.String(), classifyKeepRow(r))
		}
	case *torBox:
		rows, err := p.keepTorrents(ctx)
		for _, r := range rows {
			add(r.Hash, tbID(r.ID), classifyKeepRow(r))
		}
		if err != nil {
			// A failed read ends the listing so its retry time survives.
			if !errors.Is(err, ErrListIncomplete) {
				return err
			}
			partial = err
		}
		// A queued transfer can exist only in getqueued. Its ID is in a
		// separate namespace from the promoted torrent ID.
		get.path = "/queued/getqueued"
		get.query = url.Values{"type": {"torrent"}, "bypass_cache": {"true"}}
		data, err := p.do(ctx, get)
		if err != nil {
			return err
		}
		queued, err := keepTorBoxQueue(data)
		if err != nil {
			return err
		}
		for _, q := range queued {
			if q.Type != "" && q.Type != "torrent" {
				continue
			}
			id := tbID(q.ID)
			if id != "" {
				id = "queued:" + id
			}
			add(q.Hash, id, classifyKeepRow(q))
		}
	case *debridLink:
		get.path = "/seedbox/list"
		get.query = url.Values{"perPage": {"100"}}
		data, err := p.do(ctx, get)
		if err != nil {
			return err
		}
		var rows []dlTorrent
		if json.Unmarshal(data, &rows) != nil || rows == nil {
			return ErrListIncomplete
		}
		for _, r := range rows {
			add(r.HashString, r.ID, classifyKeepRow(r))
		}
		if len(rows) >= 100 {
			return ErrListIncomplete
		}
	case *offcloud:
		get.path = "/cloud/history"
		data, err := p.do(ctx, get, nil)
		if err != nil {
			return err
		}
		var rows []keepCloudRow
		if json.Unmarshal(data, &rows) != nil || rows == nil {
			return ErrListIncomplete
		}
		for _, r := range rows {
			u, err := url.Parse(r.OriginalLink)
			if err != nil {
				partial = ErrListIncomplete
				continue
			}
			if u.Scheme == "http" || u.Scheme == "https" {
				continue
			}
			var hash string
			for _, xt := range u.Query()["xt"] {
				xt = strings.ToLower(xt)
				if strings.HasPrefix(xt, "urn:btih:") {
					hash = strings.TrimPrefix(xt, "urn:btih:")
					break
				}
				if strings.HasPrefix(xt, "urn:btmh:1220") && len(xt) == len("urn:btmh:1220")+64 {
					hash = strings.TrimPrefix(xt, "urn:btmh:1220")
				}
			}
			add(hash, r.RequestID, classifyKeepRow(r))
		}
	case *torrin:
		get.path = torrinJobsPath
		get.query = url.Values{"limit": {"50"}}
		for page := 0; page < 16; page++ {
			var rows []torrinJob
			if _, err := p.do(ctx, get, &rows); err != nil {
				return err
			}
			for _, r := range rows {
				add(r.InfoHash, r.ID, classifyKeepRow(r))
			}
			if len(rows) < 50 {
				return partial
			}
			last := rows[len(rows)-1]
			if last.CreatedAt.IsZero() || last.ID == "" || get.query.Get("before_id") == last.ID {
				return ErrListIncomplete
			}
			get.query.Set("before", last.CreatedAt.Format(time.RFC3339Nano))
			get.query.Set("before_id", last.ID)
		}
		return ErrListIncomplete
	default:
		return ErrUnsupported
	}
	return partial
}

func keepFiles(ctx context.Context, p Provider, hash, id string) ([]KeepFile, error) {
	var files []File
	var err error
	selected := false
	switch p := p.(type) {
	case *realDebrid:
		r, err := p.info(ctx, id)
		if err != nil {
			return nil, err
		}
		if r.ID != id || !strings.EqualFold(r.Hash, hash) || classifyKeepRow(rdListItem{Status: r.Status}) != keepHeld {
			return nil, ErrListIncomplete
		}
		files, selected = rdFiles(r), true
	case *allDebrid:
		r, statusErr := p.status(ctx, id)
		if statusErr != nil {
			return nil, statusErr
		}
		if r.ID.String() != id || !strings.EqualFold(r.Hash, hash) || classifyKeepRow(adListed{StatusCode: &r.StatusCode}) != keepHeld {
			return nil, ErrListIncomplete
		}
		files, err = p.magnetFiles(ctx, id, hash)
	case *offcloud:
		status, statusErr := p.status(ctx, id)
		if statusErr != nil {
			return nil, statusErr
		}
		if classifyKeepRow(keepCloudRow{Status: status}) != keepHeld {
			return nil, ErrListIncomplete
		}
		files, err = p.files(ctx, id)
	case *torBox:
		r, err := p.torrent(ctx, id)
		if err != nil {
			return nil, err
		}
		if tbID(r.ID) != id || !strings.EqualFold(r.Hash, hash) || classifyKeepRow(*r) != keepHeld {
			return nil, ErrListIncomplete
		}
		for _, f := range r.Files {
			if f.Zipped {
				return nil, ErrListIncomplete
			}
			files = append(files, File{Path: f.Name, Size: f.Size})
		}
	case *debridLink:
		r, err := p.torrent(ctx, id)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(r.HashString, hash) || r.IsZip || classifyKeepRow(*r) != keepHeld {
			return nil, ErrListIncomplete
		}
		files = dlFiles(r)
	case *torrin:
		r, err := p.job(ctx, id)
		if err != nil {
			return nil, err
		}
		if r.ID != id || !strings.EqualFold(r.InfoHash, hash) || classifyKeepRow(r) != keepHeld {
			return nil, ErrListIncomplete
		}
		for _, f := range r.Streams {
			files = append(files, File{Path: f.Name, Size: f.Size})
		}
	default:
		return nil, ErrUnsupported
	}
	if err != nil {
		return nil, err
	}
	if len(files) == 0 || len(files) > 4096 {
		return nil, ErrListIncomplete
	}
	out := make([]KeepFile, 0, len(files))
	for _, f := range files {
		path := keepPath(f.Path)
		if path == "" || len(path) > 1024 || strings.Contains(path, "://") {
			return nil, ErrListIncomplete
		}
		out = append(out, KeepFile{path, f.Size, !selected || f.selected})
	}
	return out, nil
}

// keepPath is a file path as Keep's inventory normalizes it.
func keepPath(p string) string {
	return strings.TrimLeft(strings.ReplaceAll(p, "\\", "/"), "/")
}

// ChooseKeepFile follows ChooseFile's numbering rules. Without a playback
// check Keep cannot take the final unnumbered single-video fallback.
func ChooseKeepFile(files []File, target *core.ReleaseTarget) (File, error) {
	return chooseFile(files, target, false)
}
