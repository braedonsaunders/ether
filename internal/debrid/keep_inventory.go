package debrid

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// KeepInventory is positive evidence only. Even an incomplete list can
// supply a match. An error prevents treating a miss as permission to add.
type KeepInventory struct {
	// Refresh repeats just this listing on the original provider entry.
	Refresh                 func(context.Context) KeepInventory
	Kind                    string
	ProviderID, Fingerprint string
	// CredentialFP is the account's credential fingerprint, as a Keep
	// add's receipt names it (not Keep's user fingerprint).
	CredentialFP string
	Items        map[string][]KeepItem
	// Uncertain are the hashes with an item in a state Ether does not know:
	// that release is neither held nor absent. Err is about the account.
	Uncertain map[string]bool
	Err       error
	Current   func() bool
	Files     func(context.Context, string, string) ([]KeepFile, error)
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

// KeepInventories takes one snapshot per configured account with a library
// listing: the matcher's view of ObserveKeepAccounts. Match hashes before
// requesting details. Hot reload replaces an entry on identity edits.
func (s *Service) KeepInventories(ctx context.Context) []KeepInventory {
	var out []KeepInventory
	for _, o := range s.ObserveKeepAccounts(ctx, nil) {
		// Only adapters with a library listing can prove account holdings.
		if o.Coverage == CoverageUnsupported {
			continue
		}
		out = append(out, o.inventory())
	}
	return out
}

type keepCloudRow struct {
	displayFields
	RequestID, Status, OriginalLink string
}

// A detail read must still be held by the same rule as the listing.
// Only known activity can keep a match pending.
func classifyKeepRow(row any) ObservedState {
	switch r := row.(type) {
	case keepRDInfo:
		return classifyKeepRow(r.rdListItem)
	case rdListItem:
		if r.odd {
			return ObservedUnknown
		}
		switch r.Status {
		case "downloaded":
			return ObservedFinished
		case "waiting_files_selection":
			return ObservedAwaitSelection
		case "magnet_conversion", "queued", "downloading", "compressing", "uploading":
			return ObservedTransfer
		case "error", "magnet_error", "virus", "dead":
			return ObservedFailed
		}
	case adListed:
		if r.StatusCode == nil || *r.StatusCode < 0 {
			return ObservedUnknown
		}
		if *r.StatusCode == adStatusReady {
			return ObservedFinished
		}
		if *r.StatusCode < adStatusReady {
			return ObservedTransfer
		}
		// 5-15 are AllDebrid's documented errors; a later code is Unknown.
		if *r.StatusCode <= adStatusLastError {
			return ObservedFailed
		}
	case keepTBTorrent:
		return keepTorBoxState(r.tbTorrent)
	case tbQueued:
		return ObservedTransfer
	case keepDLRow:
		return keepDLState(r.SrvMaint, r.Status, r.DownloadPercent)
	case keepCloudRow:
		switch strings.ToLower(r.Status) {
		case "downloaded":
			return ObservedFinished
		case "created", "queued", "downloading", "stalled": // no end is documented for a stall
			return ObservedTransfer
		case "error", "failed", "canceled", "cancelled":
			return ObservedFailed
		}
	case torrinJob:
		if r.ready() {
			return ObservedFinished
		}
		switch r.Status {
		case "pending", "queued", "downloading", "processing", "publishing":
			return ObservedTransfer
		case "failed", "evicted":
			return ObservedFailed
		}
	}
	return ObservedUnknown
}

type keepRowKey struct {
	kind ItemKind
	id   string
}

// list reads p's library into o.Rows (rules on Observation and below).
func (o *Observation) list(ctx context.Context, p Provider) error {
	err := o.walk(ctx, p)
	o.Rows = slices.DeleteFunc(o.Rows, func(r ObservedItem) bool { return r.Kind == 0 })
	return err
}

// keepListRows reads a page of the account's list for Keep. A row it cannot
// read keeps its place, so the pages still add up.
func (p *realDebrid) keepListRows(ctx context.Context, r apiRequest) ([]rdListItem, error) {
	var body json.RawMessage
	r.strict = true
	if err := p.do(ctx, r, &body); err != nil {
		return nil, err
	}
	rows, _ := keepListedRows(body, func(r *rdListItem) bool { return r.Hash != "" })
	if rows == nil && len(body) != 0 { // a 204 has no body
		return nil, ErrListIncomplete
	}
	page := make([]rdListItem, len(rows))
	for i, l := range rows {
		page[i] = l.Row
		page[i].unread = strings.TrimSpace(l.Row.ID) == ""
		page[i].odd = l.State == ObservedUnknown
	}
	if details, ok := ctx.Value(displayKey{}).(map[string]ObservedDisplay); ok {
		displays := displayRows(body)
		for i, r := range page {
			details[r.ID] = displayAt(displays, i)
		}
	}
	return page, nil
}

func (o *Observation) walk(ctx context.Context, p Provider) error {
	seen := map[keepRowKey]int{} // index+1 in o.Rows
	var partial error
	_, isOffcloud := p.(*offcloud)
	add := func(kind ItemKind, hash, id string, state ObservedState, display ObservedDisplay) {
		if len(hash) == 64 {
			if _, err := hex.DecodeString(hash); err == nil {
				o.omitted = true
				return
			}
		}
		limit := 256
		if kind == ObservedQueue {
			limit -= len(keepQueuedPrefix)
		}
		hash = strings.ToLower(hash)
		key := keepRowKey{kind, id}
		if !reInfoHash.MatchString(hash) || id == "" || !keepAddressable(p, id) || len(id) > limit {
			partial = ErrListIncomplete
			return
		}
		usableState := func(s ObservedState) bool { return s != ObservedFailed && s != ObservedUnknown }
		i := seen[key]
		if i == 0 && len(seen) >= rdListMaxRows {
			// The row bound counts distinct ids: an id already read never
			// meets it.
			partial = ErrListIncomplete
			return
		}
		if i > 0 {
			// An id seen twice leaves the reading incomplete. A failed or
			// unknown row never took an id from the matcher before, so a
			// usable row after one replaces it, in its own place.
			partial = ErrListIncomplete
			prev := &o.Rows[i-1]
			if prev.Kind == 0 {
				return // this id already named conflicting hashes
			}
			if (kind == ObservedQueue || isOffcloud) && prev.Hash != hash {
				delete(o.Display, *prev)
				prev.Kind = 0
				return
			}
			if usableState(prev.State) || !usableState(state) {
				return
			}
			delete(o.Display, *prev)
			prev.Kind = 0 // dropped by list
		}
		item := ObservedItem{kind, id, hash, state}
		o.Rows = append(o.Rows, item)
		if o.Display == nil {
			o.Display = make(map[ObservedItem]ObservedDisplay)
		}
		if state != ObservedFinished {
			display.Selected = nil
		}
		o.Display[item] = display
		seen[key] = len(o.Rows)
	}
	get := apiRequest{method: http.MethodGet, strict: true}
	switch p := p.(type) {
	case *realDebrid:
		details := make(map[string]ObservedDisplay)
		rows, _, err := p.listPages(context.WithValue(ctx, displayKey{}, details), true, p.keepListRows)
		for _, r := range rows {
			add(ObservedTorrent, r.Hash, r.ID, classifyKeepRow(r), details[r.ID]) // one it could not read has neither
		}
		if IsListBudgetStop(err) && (partial != nil || len(rows) == 0) {
			// A skipped row, or no validated page: not a clean newest-first prefix.
			return ErrListIncomplete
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
		rows, one, err := keepADRows(raw)
		var wrap struct{ Magnets json.RawMessage }
		_ = json.Unmarshal(raw, &wrap)
		displays := displayRows(wrap.Magnets)
		for i, r := range rows {
			id := r.Row.ID.String()
			if !reKeepNumericID.MatchString(id) {
				id = "" // not an exact id: the row cannot be identified
			}
			add(ObservedTorrent, r.Row.Hash, id, r.State, displayAt(displays, i))
		}
		if err != nil || one {
			return ErrListIncomplete
		}
		if len(rows) > adListAlone {
			o.Absence, o.byID = false, true
		}
	case *torBox:
		// The queue is read before the list, so an item promoted from one to
		// the other between the reads is in at least one. Its rows are
		// admitted after the list's, so the order and the row bound are the
		// list's first. A queued transfer exists only in getqueued; its id
		// is a namespace of its own. A real error on either read ends the
		// listing so its retry time survives. A full queue page keeps its
		// rows but is not the whole queue: QueueRead stays false.
		details := make(map[keepRowKey]ObservedDisplay)
		ctx = context.WithValue(ctx, displayKey{}, details)
		queued, queueErr := p.keepQueue(ctx, get)
		if queueErr != nil && !errors.Is(queueErr, ErrListIncomplete) {
			return queueErr
		}
		rows, err := p.keepTorrents(ctx)
		for _, r := range rows {
			id := keepTBID(r.Row.ID)
			add(ObservedTorrent, r.Row.Hash, id, r.State, details[keepRowKey{ObservedTorrent, id}])
		}
		listed := partial
		partial = queueErr
		for _, q := range queued {
			if !keepQueuedTorrent(&q.Row) {
				o.omitted = true
				continue
			}
			id := keepTBID(q.Row.ID)
			add(ObservedQueue, q.Row.Hash, id, q.State, details[keepRowKey{ObservedQueue, id}])
		}
		o.QueueRead = partial == nil
		if partial == nil {
			partial = listed
		}
		if err != nil {
			if !errors.Is(err, ErrListIncomplete) {
				return err
			}
			partial = err
		}
	case *debridLink:
		get.path = "/seedbox/list"
		get.query = url.Values{"perPage": {"100"}}
		data, err := p.do(ctx, get)
		if err != nil {
			return err
		}
		rows, err := keepListedRows(data, keepDLNamed)
		for _, r := range rows {
			d := r.Row.display()
			if !r.Row.IsZip && r.State == ObservedFinished {
				if files, err := keepRows(r.Row.Files, func(f *keepDLFile) bool { return f.Name != "" }); err == nil {
					d.Selected = displayFiles(files, func(f keepDLFile) (string, int64) { return f.Name, f.Size })
				}
			}
			add(ObservedTorrent, r.Row.HashString, r.Row.ID, r.State, d)
		}
		if err != nil || len(rows) >= 100 {
			return ErrListIncomplete
		}
	case *offcloud:
		get.path = "/cloud/history"
		data, err := p.do(ctx, get, nil)
		if err != nil {
			return err
		}
		rows, err := keepListedRows(data, keepCloudNamed)
		for _, r := range rows {
			hash, skip := keepCloudHash(r.Row.OriginalLink)
			if skip {
				o.omitted = true
				continue
			}
			add(ObservedTorrent, hash, r.Row.RequestID, r.State, r.Row.display())
		}
		if err != nil {
			return err
		}
	case *torrin:
		get.path = torrinJobsPath
		get.query = url.Values{"limit": {"50"}}
		// Newest first, keyset by (created_at, id). The walk ends only on a
		// short page that kept to the cursor: after the first page every row,
		// read or skipped, must have a time not after the cursor's and must
		// not be the cursor's own row (equal times move on by id). A null
		// page, a page that breaks this and the page budget leave the
		// reading incomplete: never the list's end.
		var before time.Time
		for page := 0; page < 16; page++ {
			var raw json.RawMessage
			if _, err := p.do(ctx, get, &raw); err != nil {
				return err
			}
			rows, err := keepListedRows(raw, func(j *torrinJob) bool { return j.ID != "" && j.InfoHash != "" })
			if rows == nil {
				return err
			}
			kept := true
			displays := displayRows(raw)
			for i, l := range rows {
				r := l.Row
				d := displayAt(displays, i)
				d.Added = r.CreatedAt
				d.Selected = displayFiles(r.Streams, func(f torrinStream) (string, int64) { return f.Name, f.Size })
				add(ObservedTorrent, r.InfoHash, r.ID, l.State, d)
				if page > 0 && (r.CreatedAt.IsZero() || r.CreatedAt.After(before) || r.ID == get.query.Get("before_id")) {
					kept = false
				}
			}
			if !kept {
				return ErrListIncomplete
			}
			if len(rows) < 50 {
				return partial
			}
			last := rows[len(rows)-1].Row
			if last.CreatedAt.IsZero() || last.ID == "" {
				return ErrListIncomplete
			}
			before = last.CreatedAt
			get.query.Set("before", last.CreatedAt.Format(time.RFC3339Nano))
			get.query.Set("before_id", last.ID)
		}
		return ErrListIncomplete
	default:
		return ErrUnsupported
	}
	return partial
}

// keepAddressable reports an id the provider's own detail read can
// address: never blank; not "." or ".." where it is a path segment
// (Real-Debrid, Offcloud, Torrin); no comma in Debrid-Link's ids= list,
// where an id it does not know returns the whole account. AllDebrid and
// TorBox ids are checked as exact integers before they get here.
func keepAddressable(p Provider, id string) bool {
	if strings.TrimSpace(id) == "" {
		return false
	}
	switch p.(type) {
	case *torrin:
		return torrinJobPath(id) != ""
	case *realDebrid, *offcloud:
		return strings.TrimSpace(id) != "." && strings.TrimSpace(id) != ".."
	case *debridLink:
		return !strings.Contains(id, ",")
	}
	return true
}

// keepFiles is the one read of an item's files for Keep: the whole list, or
// an error. A caller picks a file by its place among the others, so a list
// with a part missing could name the wrong one, or say a file is not there
// that is. A file the item lists without a link is in it, not selected.
func keepFiles(ctx context.Context, p Provider, hash, id string) ([]KeepFile, error) {
	ctx, whole := withKeepWhole(ctx)
	files, err := keepFileList(ctx, p, hash, id)
	if err == nil && !whole.complete() {
		return nil, ErrListIncomplete
	}
	return files, err
}

func keepFileList(ctx context.Context, p Provider, hash, id string) ([]KeepFile, error) {
	var files []File
	var err error
	selected := false
	switch p := p.(type) {
	case *realDebrid:
		r, readErr := p.keepInfo(ctx, id, nil)
		if readErr != nil {
			return nil, readErr
		}
		if !strings.EqualFold(r.Row.Hash, hash) || r.State != ObservedFinished {
			return nil, ErrListIncomplete
		}
		files, err = keepRDFiles(r.Row.Files, r.Row.Links)
		selected = true
	case *allDebrid:
		r, statusErr := p.keepMagnet(ctx, id, nil)
		if statusErr != nil {
			return nil, statusErr
		}
		if !strings.EqualFold(r.Row.Hash, hash) || r.State != ObservedFinished {
			return nil, ErrListIncomplete
		}
		files, err = p.keepMagnetFiles(ctx, id, hash, nil)
		selected = true
	case *offcloud:
		status, statusErr := p.keepStatus(ctx, id, nil)
		if statusErr != nil {
			return nil, statusErr
		}
		if classifyKeepRow(keepCloudRow{Status: status}) != ObservedFinished {
			return nil, ErrListIncomplete
		}
		files, err = p.keepExplore(ctx, id, nil)
		selected = true
	case *torBox:
		r, err := p.keepTorrent(ctx, id, nil)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(r.Row.Hash, hash) || r.State != ObservedFinished {
			return nil, ErrListIncomplete
		}
		rows, err := keepTBFiles(r.Row.Files)
		if err != nil {
			return nil, err
		}
		for _, f := range rows {
			files = append(files, File{Path: f.Name, Size: f.Size, selected: !f.Zipped}) // Keep binds no archive
		}
		selected = true
	case *debridLink:
		r, err := p.keepTorrent(ctx, id)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(r.Row.HashString, hash) || r.Row.IsZip || r.State != ObservedFinished {
			return nil, ErrListIncomplete
		}
		rows, err := keepRows(r.Row.Files, func(f *keepDLFile) bool { return f.Name != "" })
		if err != nil {
			return nil, err
		}
		for _, f := range rows {
			files = append(files, File{ID: f.ID, Path: f.Name, Size: f.Size, Link: f.DownloadURL})
		}
	case *torrin:
		var reply apiReply
		r, readErr := p.keepJob(ctx, id, &reply)
		if readErr != nil {
			return nil, readErr
		}
		if !strings.EqualFold(r.Row.InfoHash, hash) || r.State != ObservedFinished {
			return nil, ErrListIncomplete
		}
		files, err = keepTorrinFiles(reply.body)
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

// errKeepNotChosen: Keep's chooser does not take the file for the title.
var errKeepNotChosen = errors.New("debrid: Keep's chooser does not take the file for this title")

// KeepChoose is Keep's file choice on an item's complete file list: the
// one rule Keep binds a file with and a kept Play checks the binding by.
// ChooseKeepFile's numbering rules (no unnumbered single-video fallback)
// under target, filled from an episode title when it names no episode;
// the chosen file has a size; for an episode, an unqualified episode
// number in a multi-season pack counts only in the requested season, and,
// without an explicit file, no second copy may be chosen as well. rel is
// the release, for the season of an unqualified number; t may be nil.
func KeepChoose(files []File, target core.ReleaseTarget, rel core.Release, t *core.Title) (File, error) {
	episode := t != nil && t.Type == core.TypeEpisode
	if episode && target.Episode == 0 {
		target.Season, target.Episode = t.Season, t.Episode
		target.AbsoluteEpisode = t.AbsoluteEpisode
	}
	chosen, err := ChooseKeepFile(files, &target)
	if err != nil {
		return chosen, err
	}
	if chosen.Size <= 0 {
		return chosen, errKeepNotChosen
	}
	if !episode {
		return chosen, nil
	}
	// A ranked target identifies the requested season, not the season
	// of an unqualified E02 inside a multi-season pack.
	if t.Season > 0 {
		normalized := strings.ReplaceAll(chosen.Path, "\\", "/")
		info := releaseparse.Parse(path.Base(normalized))
		if len(info.Episodes) > 0 && len(info.Seasons) == 0 {
			seasons := releaseparse.FolderSeasons(normalized)
			if len(seasons) == 0 {
				seasons = rel.Info.Seasons
			}
			if len(seasons) == 0 {
				seasons = releaseparse.Parse(rel.Name).Seasons
			}
			if len(seasons) != 1 || seasons[0] != target.Season {
				return chosen, errKeepNotChosen
			}
		}
	}
	// A second independently resolvable copy is ambiguous. Keep all the
	// other files together so the chooser retains pack context.
	if target.ExactFile == "" && target.FileIndex == nil && target.FileSelector == nil {
		rest := slices.DeleteFunc(slices.Clone(files), func(f File) bool { return f.Path == chosen.Path })
		if _, err := ChooseKeepFile(rest, &target); err == nil {
			return chosen, errKeepNotChosen
		}
	}
	return chosen, nil
}
