package livetv

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/favorites"
)

// Ether tests channels itself: only those somebody tried to watch in the past
// week and those somebody has as a favourite, with their backups. It never goes
// through a list. It reads a few seconds on a line that is free (borrowLine,
// which gives it back the moment a viewer or a recording wants it), one at a
// time, and nothing while somebody waits.
const (
	checkEvery = 5 * time.Minute // at most one check in this time, on the whole server
	// checkBudget is what a start may take anyway: slow is not dead.
	checkBudget    = iptvProbeBudget + iptvStartMax
	checkAnswered  = 24 * time.Hour // an input that works is looked at again
	checkRetryMost = 6 * time.Hour
	// checkRest follows an answer that says nothing about the channel.
	checkRest     = time.Hour
	checkEnough   = 32 << 10 // of an endless stream
	checkDocument = 2 << 20
)

// errCheckSaysNothing ends a check that tells nothing about the channel.
var errCheckSaysNothing = errors.New("live check tells nothing")

type dueInput struct {
	channel Channel
	source  StreamSource
	key     string
	account string
	at      time.Time
}

// checkAfter is when an input is due: now if nobody ever opened it, a day
// after it last worked, and after a failure with growing rests, so that a dead
// input is asked less and less and still often enough to see a day of it.
func checkAfter(h SourceHistory) time.Time {
	if !h.DownSince.IsZero() {
		return h.DownAt.Add(min(max(h.DownAt.Sub(h.DownSince), deadApart), checkRetryMost))
	}
	worked := h.Answered
	if h.LastPlayed.After(worked) {
		worked = h.LastPlayed
	}
	if worked.IsZero() {
		return time.Time{}
	}
	return worked.Add(checkAnswered)
}

// noteTried keeps that a viewer asked for this channel.
func (s *Service) noteTried(c Channel) {
	if c.Kind != "iptv" || normalizeStreamSources(&c) != nil || len(c.StreamSources) == 0 {
		return
	}
	now := s.clockNow()
	s.history.update(c.ID, c.StreamSources[0], func(h *SourceHistory) { h.Tried = now })
}

// checkedChannels are the channels Ether may test.
func (s *Service) checkedChannels(ctx context.Context, now time.Time) ([]Channel, error) {
	list, _, err := s.channelSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	s.history.entries.Range(func(_, v any) bool {
		h := v.(*SourceHistory)
		if now.Sub(h.Tried) <= watchedFor || now.Sub(h.LastPlayed) <= watchedFor {
			want[h.ChannelID] = true
		}
		return true
	})
	for i := range list {
		if list[i].Favorite { // the owner's, for whoever hasn't chosen their own
			want[list[i].ID] = true
		}
	}
	starred, err := favorites.EveryChannel(ctx, s.o.DB) // one query, however many viewers
	if err != nil {
		return nil, err
	}
	for _, id := range starred {
		want[id] = true
	}
	var out []Channel
	for _, c := range list {
		if want[c.ID] && c.Kind == "iptv" && c.Enabled && c.MergedInto == "" {
			out = append(out, c)
		}
	}
	return out, nil
}

// dueInputs is the one place that decides what is tested next.
func (s *Service) dueInputs(ctx context.Context, now time.Time, rest map[string]time.Time) []dueInput {
	channels, err := s.checkedChannels(ctx, now)
	if err != nil {
		return nil
	}
	if _, err := s.channelSummaries(ctx); err != nil { // reads the event labels
		return nil
	}
	var due []dueInput
	for _, c := range channels {
		if s.silentSlot(c, now) || s.sourcePaused(ctx, c) || normalizeStreamSources(&c) != nil {
			continue
		}
		for _, src := range c.StreamSources {
			if !src.Enabled || !s.autoDonorActive(src.AutoFrom) {
				continue
			}
			key, account := sourceHealthKey(c.ID, src), providerSourceID(c, src)
			if now.Before(rest[key]) || now.Before(rest[accountRest(account)]) {
				continue
			}
			h, _ := s.sourceHistory(c.ID, src)
			if at := checkAfter(h); !at.After(now) {
				due = append(due, dueInput{c, src, key, account, at})
			}
		}
	}
	slices.SortFunc(due, func(a, b dueInput) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.key, b.key)) })
	return due
}

func accountRest(account string) string { return "account\x00" + account }

// mayCheck reports that nobody waits for anything, and that no other server
// uses the same lines unseen.
func (s *Service) mayCheck() bool {
	if s.o.Busy == nil || s.o.Busy() || s.o.Alone != nil && !s.o.Alone() {
		return false
	}
	if s.o.Settled != nil {
		select {
		case <-s.o.Settled:
		default:
			return false
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.deviceSwitches) == 0
}

func (s *Service) checkLoop() {
	defer s.wg.Done()
	ctx := s.serviceContext()
	tick := s.newTicker(checkEvery)
	defer tick.Stop()
	rest := map[string]time.Time{}
	for {
		s.refreshMarks(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		s.checkNext(ctx, rest)
	}
}

// checkNext tests the input that has been due longest and has a free line.
func (s *Service) checkNext(ctx context.Context, rest map[string]time.Time) {
	if !s.mayCheck() {
		return
	}
	now := s.clockNow()
	for key, until := range rest {
		if !now.Before(until) {
			delete(rest, key)
		}
	}
	for _, in := range s.dueInputs(ctx, now, rest) {
		if s.checkInput(ctx, in, rest) || ctx.Err() != nil {
			return
		}
	}
}

// checkInput reports whether it asked anything of the input; false means that
// its login has no line to spare just now.
func (s *Service) checkInput(ctx context.Context, in dueInput, rest map[string]time.Time) bool {
	life, cancel := context.WithTimeout(ctx, checkBudget)
	defer cancel()
	read := &lineRead{cancel: cancel}
	raw, headers, done, err := s.borrowLine(life, in.channel, in.source, read.stop)
	if err != nil {
		if errors.Is(err, ErrProviderBusy) || read.lost() {
			rest[in.key] = s.clockNow().Add(checkEvery)
			return false
		}
		rest[in.key] = s.clockNow().Add(checkRest)
		return true
	}
	if !read.begin() {
		done()
		return true
	}
	err = s.readStream(life, in.channel, in.source, raw, headers)
	read.end() // the connection is closed: a viewer may have the line
	done()
	switch failure := historyErrorClass(err); {
	case read.lost() || ctx.Err() != nil:
	case errors.Is(err, errCheckSaysNothing) || errors.Is(err, errStreamDestination):
		rest[in.key] = s.clockNow().Add(checkRest)
	case err != nil && (failure == "auth" || failure == "refused" || failure == "rate_limited"):
		// The login's answer, not the channel's: none of its inputs is asked for a while.
		rest[in.key] = s.clockNow().Add(checkRest)
		if in.account != "" {
			rest[accountRest(in.account)] = rest[in.key]
		}
	default:
		s.noteChecked(in.channel.ID, in.source, err)
	}
	return true
}

// lineRead is the read on a borrowed line, for whoever wants the line back.
type lineRead struct {
	cancel context.CancelFunc
	mu     sync.Mutex
	taken  bool
	closed chan struct{} // set once a read runs
}

// stop ends the read and returns once its connection is closed. Before the read
// has begun there is nothing to wait for, and it won't begin.
func (r *lineRead) stop() {
	r.mu.Lock()
	r.taken = true
	closed := r.closed
	r.mu.Unlock()
	r.cancel()
	if closed != nil {
		<-closed
	}
}

// begin reports false if the line has been taken back already.
func (r *lineRead) begin() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.taken {
		r.closed = make(chan struct{})
	}
	return !r.taken
}

func (r *lineRead) end() { close(r.closed) }

func (r *lineRead) lost() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.taken
}

// readStream reads the beginning of a stream the way a viewer's start would be
// asked for it. Its error never carries the provider's address.
func (s *Service) readStream(ctx context.Context, c Channel, src StreamSource, raw string, headers http.Header) error {
	start, err := url.Parse(raw)
	if err != nil || !validHTTP(raw) {
		return errCheckSaysNothing
	}
	policy, err := s.streamPolicy(ctx, c, src)
	if err == nil {
		err = policy.bindStart(ctx, raw)
	}
	if err != nil {
		return errCheckSaysNothing
	}
	media := redirectMediaHeaders(src.Headers)
	client := *s.o.HTTPClient
	client.Timeout = 0
	origin := relayOrigin(start)
	scopeInputRedirects(&client, origin, headers, defaultUserAgent(), media)
	s.applyStreamURLPolicy(&client, policy, false, nil, media)
	get := func(address, byteRange string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return nil, errCheckSaysNothing
		}
		policy.requestHeaders(req, origin, headers, media)
		if req.Header.Get("User-Agent") == "" {
			req.Header.Set("User-Agent", defaultUserAgent())
		}
		if byteRange != "" {
			req.Header.Set("Range", byteRange)
		}
		req.Close = true // an open connection would still count at the provider
		res, err := client.Do(req)
		if err == nil {
			if err = policy.checkMedia(res); err != nil {
				res.Body.Close() // before the line is handed back
			}
		}
		if err != nil {
			return nil, checkFailure(ctx, policy.requestError(err))
		}
		if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusPartialContent {
			res.Body.Close()
			return nil, providerResponseError(res.StatusCode)
		}
		return res, nil
	}
	res, err := get(raw, "")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	head := make([]byte, 512)
	n, err := io.ReadAtLeast(res.Body, head, 7)
	if err != nil {
		return checkFailure(ctx, err)
	}
	head = head[:n]
	switch text := bytes.TrimSpace(trimManifestHead(head)); {
	case bytes.HasPrefix(text, []byte("#EXTM3U")):
		return s.readPlaylist(ctx, get, res, head)
	case bytes.HasPrefix(text, []byte("<?xml")) || bytes.HasPrefix(text, []byte("<MPD")):
		return nil // a DASH manifest that answers
	case errorPage(text):
		return core.ErrNotAvailable
	}
	if _, err := io.CopyN(io.Discard, res.Body, int64(checkEnough-len(head))); err != nil {
		return checkFailure(ctx, err)
	}
	return nil
}

// errorPage reports text where media was asked for. Encrypted media may begin
// with any byte, so a page is more than its first one.
func errorPage(b []byte) bool {
	if len(b) == 0 || b[0] != '<' && b[0] != '{' {
		return false
	}
	return !slices.ContainsFunc(b[:min(len(b), 16)], func(c byte) bool {
		return c < ' ' && c != '\t' && c != '\r' && c != '\n' || c > '~'
	})
}

// readPlaylist follows an HLS address to one segment. A live list that has none
// yet is asked for again while the start may still take.
func (s *Service) readPlaylist(ctx context.Context, get func(string, string) (*http.Response, error), res *http.Response, head []byte) error {
	rest, err := io.ReadAll(io.LimitReader(res.Body, checkDocument))
	if err != nil {
		return checkFailure(ctx, err)
	}
	res.Body.Close() // one connection at a time: the line that was lent is one
	body, base := append(head, rest...), res.Request.URL
	read := func(address string) ([]byte, *url.URL, error) {
		res, err := get(address, "")
		if err != nil {
			return nil, nil, err
		}
		defer res.Body.Close()
		b, err := io.ReadAll(io.LimitReader(res.Body, checkDocument))
		if err != nil {
			return nil, nil, checkFailure(ctx, err)
		}
		return b, res.Request.URL, nil
	}
	media := func(body []byte, base *url.URL) error {
		for {
			list, ok := parseMediaPlaylist(body, base)
			if !ok {
				return core.ErrNotAvailable
			}
			if n := len(list.segments); n > 0 {
				segment := list.segments[n-1]
				byteRange := ""
				if segment.rangeLen > 0 {
					byteRange = "bytes=" + strconv.FormatInt(segment.rangeOff, 10) + "-" + strconv.FormatInt(segment.rangeOff+segment.rangeLen-1, 10)
				}
				res, err := get(segment.uri, byteRange)
				if err != nil {
					return err
				}
				defer res.Body.Close()
				first := make([]byte, tsPacket)
				if _, err := io.ReadFull(res.Body, first); err != nil {
					return checkFailure(ctx, err)
				}
				if errorPage(first) {
					return core.ErrNotAvailable
				}
				return nil
			}
			if list.ended {
				return core.ErrNotAvailable
			}
			again := time.NewTimer(min(max(list.target, 2*time.Second), 6*time.Second))
			select {
			case <-ctx.Done():
				again.Stop()
				return checkFailure(ctx, ctx.Err())
			case <-again.C:
			}
			if body, base, err = read(base.String()); err != nil {
				return err
			}
		}
	}
	if !isMasterPlaylist(body) {
		return media(body, base)
	}
	// A player has other variants to go to when one is broken.
	variants := parseMasterPlaylist(body, base).variants
	err = core.ErrNotAvailable
	for _, v := range variants[:min(len(variants), 3)] {
		list, at, failed := read(v.uri)
		if failed == nil {
			failed = media(list, at)
		}
		err = failed
		if class := historyErrorClass(err); err == nil || ctx.Err() != nil || class == "auth" || class == "refused" || class == "rate_limited" {
			break
		}
	}
	return err
}

// checkFailure keeps of an error only what may be kept.
func checkFailure(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, errStreamDestination):
		return errStreamDestination
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	}
	return core.ErrNotAvailable
}
