package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// The reads of one Keep add: the item it made or found, the item's files, and
// the account again after a duplicate. Play's readers take the first row, skip
// what they cannot read, and call an answer without the item gone. For Keep an
// answer that cannot be read whole decides nothing: the add stays open. These
// functions give Play its own reader and an admitted Keep add (keepSent) the
// strict one.

var (
	// errKeepItemGone is the provider's own answer that it holds no such item
	// (keepNoSuchItem). It is the only ErrGone that decides a Keep add.
	errKeepItemGone = errors.New("debrid: the provider holds no such item")
	// errKeepItemFailed is an item in a state the provider calls failed.
	errKeepItemFailed = errors.New("debrid: the provider reports the item as failed")
	// errKeepLinkRefused is a finished item whose file got no link. The item
	// is there: neither gone nor failed.
	errKeepLinkRefused = errors.New("debrid: the provider gave no link for the file")
)

// keepAdded is one read of an add's item. What an answer in part says is not
// known, and gone is only the provider's own answer.
func keepAdded(ctx context.Context, p Provider, read func(context.Context, *apiReply) error) error {
	ctx, whole := withKeepWhole(ctx)
	var reply apiReply
	err := read(ctx, &reply)
	switch {
	case err != nil && !keepDefinite(err):
		return err
	case !whole.complete():
		return ErrListIncomplete
	}
	return keepGoneBy(p, &reply, err)
}

// keepGoneBy marks err as proven gone when reply is p's own no-such-item
// answer, and passes it through keepGoneProved otherwise.
func keepGoneBy(p Provider, reply *apiReply, err error) error {
	if errors.Is(err, ErrGone) && keepNoSuchItem(p, reply, err) {
		return fmt.Errorf("%w: %w", errKeepItemGone, err)
	}
	return keepGoneProved(err)
}

// keepGoneProved is the one gate for "gone" on a Keep add's path, whatever
// adapter answered: without the provider's own proof it is an answer that
// does not name the item, so nothing is closed and nothing added again.
func keepGoneProved(err error) error {
	if errors.Is(err, ErrGone) && !errors.Is(err, errKeepItemGone) {
		return fmt.Errorf("%w (%v)", errKeepLookupAnswer, err)
	}
	return err
}

// keepLinked is the same gate for the link of a Keep add's file: the item was
// read as finished before, so no answer about the link says that it is gone.
func keepLinked(ctx context.Context, err error) error {
	if keepSent(ctx) && errors.Is(err, ErrGone) {
		return fmt.Errorf("%w (%v)", errKeepLinkRefused, err)
	}
	return err
}

// keepUndecided reports a Keep add's failure that says nothing about its
// item, which then stays on the account.
func keepUndecided(ctx context.Context, err error) bool {
	return keepSent(ctx) && !keepDefinite(err)
}

// addedInfo reads the torrent an acquisition works on, with the files to
// choose from while it waits for a selection, and its files and links once it
// is finished.
func (p *realDebrid) addedInfo(ctx context.Context, id, hash string) (info *rdInfo, err error) {
	if !keepSent(ctx) {
		return p.info(ctx, id)
	}
	err = keepAdded(ctx, p, func(ctx context.Context, reply *apiReply) error {
		r, err := p.keepInfo(ctx, id, reply)
		if err != nil {
			return err
		}
		if r.State == ObservedUnknown || !strings.EqualFold(r.Row.Hash, hash) {
			return errKeepLookupAnswer
		}
		info = &rdInfo{ID: r.Row.ID, Hash: r.Row.Hash, Status: r.Row.Status}
		switch r.State {
		case ObservedAwaitSelection:
			info.Files, err = keepRDFileRows(r.Row.Files)
		case ObservedFinished:
			info.Files, info.Links, err = keepRDLinked(r.Row.Files, r.Row.Links)
		}
		return err
	})
	if err != nil {
		if errors.Is(err, ErrGone) {
			p.list.forget(id)
		}
		return nil, err
	}
	return info, nil
}

// addedStatus reads the magnet an acquisition works on.
func (p *allDebrid) addedStatus(ctx context.Context, id, hash string) (st *adMagnet, err error) {
	if !keepSent(ctx) {
		return p.status(ctx, id)
	}
	err = keepAdded(ctx, p, func(ctx context.Context, reply *apiReply) error {
		r, err := p.keepMagnet(ctx, id, reply)
		if err != nil {
			return err
		}
		if r.State == ObservedUnknown || !strings.EqualFold(r.Row.Hash, hash) {
			return errKeepLookupAnswer
		}
		st = &adMagnet{ID: r.Row.ID, Hash: r.Row.Hash, StatusCode: *r.Row.StatusCode}
		return nil
	})
	return st, err
}

// addedFiles lists that magnet's files, in the form of files.
func (p *allDebrid) addedFiles(ctx context.Context, id, hash string) (files []File, err error) {
	if !keepSent(ctx) {
		return p.files(ctx, id)
	}
	err = keepAdded(ctx, p, func(ctx context.Context, reply *apiReply) error {
		list, err := p.keepMagnetFiles(ctx, id, hash, reply)
		files = keepLinkedFiles(list)
		return err
	})
	return files, err
}

// keepLinkedFiles is the part of a whole list that Play's files lists.
func keepLinkedFiles(list []File) (files []File) {
	for _, f := range list {
		if f.Link != "" {
			f.selected = false // files does not say
			files = append(files, f)
		}
	}
	return files
}

// addedTorrent reads the torrent an acquisition works on. For a Keep add a
// torrent still moving reads as neither present nor finished, and failed
// reports a state TorBox calls failed, which Play has no use for.
func (p *torBox) addedTorrent(ctx context.Context, id, hash string) (t *tbTorrent, failed bool, err error) {
	if !keepSent(ctx) {
		t, err = p.torrent(ctx, id)
		return t, false, err
	}
	err = keepAdded(ctx, p, func(ctx context.Context, reply *apiReply) error {
		r, err := p.keepTorrent(ctx, id, reply)
		if err != nil {
			return err
		}
		if r.State == ObservedUnknown || !strings.EqualFold(r.Row.Hash, hash) {
			return errKeepLookupAnswer
		}
		row := r.Row.tbTorrent
		row.DownloadPresent, row.DownloadFinished = r.State == ObservedFinished, r.State == ObservedFinished
		if r.State == ObservedFinished {
			if row.Files, err = keepTBFiles(r.Row.Files); err != nil {
				return err
			}
		}
		t, failed = &row, r.State == ObservedFailed
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return t, failed, nil
}

// keepDuplicate finds the torrent TorBox called a duplicate of the add. A
// failed one is the answer only from the whole list: the live one may be in
// the part that could not be read.
func (p *torBox) keepDuplicate(ctx context.Context, hash string) (string, int, error) {
	at := p.opts.Now()
	rows, err := p.keepTorrents(ctx)
	if err != nil && !errors.Is(err, ErrListIncomplete) {
		return "", 0, err
	}
	held := make([]string, 0, len(rows))
	found, rank, active := "", 0, 0
	for _, r := range rows {
		held = append(held, r.Row.Hash)
		if r.Row.Active {
			active++
		}
		id := keepTBID(r.Row.ID)
		if id == "" || !strings.EqualFold(r.Row.Hash, hash) {
			continue
		}
		n := 2
		switch r.State {
		case ObservedFinished:
			n = 1
		case ObservedFailed:
			if n = 3; err != nil {
				continue
			}
		}
		if found == "" || n < rank {
			found, rank = id, n
		}
	}
	if err == nil {
		p.list.noteListing(at, held)
	}
	if found != "" {
		return found, active, nil
	}
	return "", active, err
}

// keepQueuedDuplicate finds the duplicate in TorBox's queue.
func (p *torBox) keepQueuedDuplicate(ctx context.Context, hash string) (string, bool, error) {
	rows, err := p.keepQueue(ctx, apiRequest{method: http.MethodGet})
	for _, r := range rows {
		if id := keepTBID(r.Row.ID); id != "" && keepQueuedTorrent(&r.Row) && strings.EqualFold(r.Row.Hash, hash) {
			return id, true, nil
		}
	}
	return "", false, err
}

// addedStatus reads the state of the cloud download an acquisition works on,
// as status words it.
func (p *offcloud) addedStatus(ctx context.Context, id string) (state string, err error) {
	if !keepSent(ctx) {
		return p.status(ctx, id)
	}
	err = keepAdded(ctx, p, func(ctx context.Context, reply *apiReply) error {
		status, err := p.keepStatus(ctx, id, reply)
		if err != nil {
			return err
		}
		switch classifyKeepRow(keepCloudRow{Status: status}) {
		case ObservedUnknown:
			return errKeepLookupAnswer
		case ObservedFinished:
			state = "downloaded"
		case ObservedFailed:
			state = "error"
		default:
			state = "downloading"
		}
		return nil
	})
	return state, err
}

// addedFiles lists the files of a finished cloud download, in the form of
// files.
func (p *offcloud) addedFiles(ctx context.Context, id string) (files []File, err error) {
	if !keepSent(ctx) {
		return p.files(ctx, id)
	}
	err = keepAdded(ctx, p, func(ctx context.Context, _ *apiReply) error {
		// Its status said the item is there: no answer about its files
		// proves it gone.
		list, err := p.keepExplore(ctx, id, nil)
		files = keepLinkedFiles(list)
		for i := range files {
			if files[i].ID == "" {
				files[i].ID = files[i].Path
			}
		}
		return err
	})
	return files, err
}

// keepUploaded checks AllDebrid's answer to a Keep add's upload: one magnet,
// this release's, or the provider's refusal of it. Anything else does not say
// what the upload made.
func keepUploaded(ctx context.Context, ms []adMagnet, err error) error {
	if err != nil || len(ms) != 1 || ms[0].Error == nil && ms[0].Hash != "" && !strings.EqualFold(ms[0].Hash, keepTicketOf(ctx).hash) {
		return fmt.Errorf("alldebrid: unreadable upload answer: %w", ErrTransport)
	}
	return nil
}

// keepCloudState is an Offcloud status in the words of its adapter: "error"
// for a final failure and "" for one to be read again.
func keepCloudState(status string) string {
	switch classifyKeepRow(keepCloudRow{Status: status}) {
	case ObservedFinished:
		return "downloaded"
	case ObservedFailed:
		return "error"
	}
	return ""
}
