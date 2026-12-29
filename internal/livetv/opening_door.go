package livetv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// An input is opened at its provider at most once in openingGap, and once
// openingBurst openings in a row have brought no picture at most once in
// openingRest. A provider that answered "too many connections" with status 200
// was opened a thousand times a second: ffmpeg asks again as soon as an answer
// ends. Accounts are locked for that. So this counts every opening, whoever
// asks for it and whatever comes back, at the one place they all pass. It
// holds over the end of a channel: players open it again by themselves.
const (
	openingGap   = 2 * time.Second
	openingRest  = 15 * time.Second
	openingBurst = 5
	// openingWait is how long an early request is held; one that would wait
	// longer is refused here and the provider does not hear of it.
	openingWait = openingGap
	// openingPlays is how long a stream delivers before its openings count
	// from the start again.
	openingPlays = 4 * time.Second
	// openingForget is how long without an opening makes an input as new.
	openingForget = time.Minute
)

// openingDoor counts the openings of each input that brought no picture.
type openingDoor struct {
	mu     sync.Mutex
	inputs map[string]*openings
	// waits has the channels with a start that waits for an input (startWhenOpen).
	waits map[string]chan struct{}
}

type openings struct {
	failed int       // openings in a row that have not brought a picture
	last   time.Time // the last one, or when it was due if a start had it earlier
	opened time.Time // the last one
	ahead  bool      // a start has the next one now
	why    error     // what the provider answered last
	said   time.Time // when it did
}

// earlyOpeningError refuses an opening that would come too soon.
type earlyOpeningError struct {
	until time.Time
	why   error
}

func (e *earlyOpeningError) Error() string {
	return "live input opened too often without a picture: " + e.why.Error()
}

// Unwrap is what the provider answered last, with the time left to wait.
func (e *earlyOpeningError) Unwrap() error {
	last := *Diagnose("upstream_headers", e.why)
	last.RetryAfter, last.early, last.askAt = max(time.Until(e.until), time.Second), true, e.until
	return &last
}

// enter waits until key may be opened and counts the opening. Whoever has no time left for
// it gets what the provider answered last.
func (d *openingDoor) enter(ctx context.Context, key string) error {
	now := time.Now()
	d.mu.Lock()
	for k, o := range d.inputs {
		if now.Sub(o.last) > openingForget {
			delete(d.inputs, k)
		}
	}
	o := d.inputs[key]
	if o == nil {
		o = &openings{why: core.ErrNotAvailable}
		if d.inputs == nil {
			d.inputs = map[string]*openings{}
		}
		d.inputs[key] = o
	}
	at := later(o.next(), now)
	wait := at.Sub(now)
	if deadline, ok := ctx.Deadline(); wait > openingWait || wait > 0 && ok && !at.Before(deadline) {
		err := &earlyOpeningError{until: at, why: o.why}
		d.mu.Unlock()
		return err
	}
	previous := *o
	o.failed++
	o.opened = now.Add(max(wait, 0))
	o.last = o.opened
	if rested := previous.last.Add(openingRest); previous.ahead && o.opened.Before(rested) {
		o.last = rested // it is had once: the one after it stays when it was
	}
	o.ahead = false
	mine := o.last
	d.mu.Unlock()
	if wait > 0 && !sleepCtx(ctx, wait) {
		d.mu.Lock()
		if o.failed--; o.last.Equal(mine) {
			o.last, o.opened, o.ahead = previous.last, previous.opened, previous.ahead
		}
		why := o.why
		d.mu.Unlock()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return &earlyOpeningError{until: at, why: why}
		}
		return ctx.Err()
	}
	return nil
}

// next is when an input may be opened again.
func (o *openings) next() time.Time {
	switch {
	case o.failed == 0:
		return time.Time{}
	case o.ahead:
		return o.opened.Add(openingGap)
	case o.failed < openingBurst:
		return o.last.Add(openingGap)
	}
	return o.last.Add(openingRest)
}

// openingLong is how many openings without a picture show that the first ones,
// which come fast, are more than a minute old.
const openingLong = openingBurst + 4

// press gives a new start of channel the next opening of its inputs at once: the
// provider may be well again, and somebody waits. No opening is added, the next
// one only comes earlier. Without one to give it returns when there will be.
func (d *openingDoor) press(channel string) (at time.Time) {
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	for key, o := range d.inputs {
		if !strings.HasPrefix(key, channel+"\x00") || o.failed < openingLong || o.ahead {
			continue
		}
		due := o.last
		if gap := o.opened.Add(openingGap); gap.After(due) {
			due = gap
		}
		if o.ahead = !due.After(now); !o.ahead && (at.IsZero() || due.Before(at)) {
			at = due
		}
	}
	return at
}

// earlyForDoor refuses an opening the door would refuse once the login's queue
// has let it through. Nothing is counted or booked.
func (s *Service) earlyForDoor(g *inputGrant) error {
	g.mu.Lock()
	raw := g.resources["0"].url
	g.mu.Unlock()
	if !g.opens(raw) {
		return nil
	}
	now := time.Now()
	queue := s.inputRelay.taps.queued(g.source, now)
	d := &s.inputRelay.door
	d.mu.Lock()
	defer d.mu.Unlock()
	o := d.inputs[g.openingKey(raw)]
	if o == nil || !o.next().After(now.Add(queue+openingWait)) {
		return nil
	}
	return &earlyOpeningError{until: o.next().Add(-queue), why: o.why}
}

// due is when a channel's source may be opened again; zero for at once.
func (d *openingDoor) due(channel, source string) (at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	first := true
	for key, o := range d.inputs {
		if key != openingKey(channel, source) && !strings.HasPrefix(key, openingKey(channel, source)+"\x00") {
			continue
		}
		if next := o.next(); first || next.Before(at) {
			at, first = next, false
		}
	}
	return at
}

func openingKey(channel, source string) string { return channel + "\x00" + source }

// failed notes what the provider answered instead of a picture.
func (d *openingDoor) failed(key string, why error) {
	d.mu.Lock()
	if o := d.inputs[key]; o != nil && why != nil {
		o.why, o.said = why, time.Now()
	}
	d.mu.Unlock()
}

// besideOnly lets a source be asked anew: it was asked while another input held
// the login's place, which has been given up for it.
func (d *openingDoor) besideOnly(channel, source string) {
	d.mu.Lock()
	for key, o := range d.inputs {
		if key == openingKey(channel, source) || strings.HasPrefix(key, openingKey(channel, source)+"\x00") {
			o.failed, o.last, o.ahead = min(o.failed, 1), o.opened, false
		}
	}
	d.mu.Unlock()
}

// full reports whether the provider refused a channel's source in a way that can
// mean its login has no place free, at since or later, and has sent no picture.
func (d *openingDoor) full(channel, source string, since time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for key, o := range d.inputs {
		if (key == openingKey(channel, source) || strings.HasPrefix(key, openingKey(channel, source)+"\x00")) && noPlace(o.why) && !o.said.Before(since) {
			return true
		}
	}
	return false
}

// noPlace reports an answer that can mean a login's places are taken. A missing
// stream or a dead address is none: closing another input does not help it.
func noPlace(why error) bool {
	if refusedInText(why) {
		return true
	}
	var tune *TuneError
	if !errors.As(why, &tune) {
		return false
	}
	switch tune.UpstreamStatus {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, 458, 469, http.StatusServiceUnavailable, 509:
		return true
	}
	return false
}

// again takes the last opening back: it went to a remembered address that no
// longer holds, and the provider itself is asked now.
func (d *openingDoor) again(key string) {
	d.mu.Lock()
	if o := d.inputs[key]; o != nil && o.failed > 0 {
		o.failed--
		o.last = time.Time{}
	}
	d.mu.Unlock()
}

// plays lets the next opening of key come at once.
func (d *openingDoor) plays(key string) {
	d.mu.Lock()
	delete(d.inputs, key)
	d.mu.Unlock()
}

// opens reports whether raw is the input itself. The playlists, keys and
// pieces an input names are read again and again and are no openings.
func (g *inputGrant) opens(raw string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	root := g.resources["0"]
	return !g.finite && (len(g.resources) < 2 || root != nil && root.url == raw)
}

// openingKey names the input a request opens: the channel's input on one
// login, or one playlist of it.
func (g *inputGrant) openingKey(raw string) string {
	key := openingKey(g.histChannel, g.histSrc.ID)
	if g.login != nil {
		key += "\x00" + g.login.accountID
	}
	if h := g.hlsIfAny(); h != nil || g.histSrc.ID == "" {
		key += "\x00" + raw
	}
	return key
}

// openingBody watches what an opening brings. The connection may be closed
// while it is read.
type openingBody struct {
	io.ReadCloser
	door   *openingDoor
	key    string
	input  string // its address
	opened time.Time

	mu    sync.Mutex
	head  []byte    // what came first, until it is known what it is
	media bool      // it is no text and no blanks
	data  time.Time // when something last came
	over  bool      // nothing more can be learned: it plays, ended or refused
}

func (b *openingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.over {
		return n, err
	}
	now := time.Now()
	if n > 0 {
		b.data = now
		if !b.media {
			b.head = append(b.head, p[:min(n, openingHead-len(b.head))]...)
			b.look()
		}
	}
	if b.media && n > 0 && now.Sub(b.opened) >= openingPlays {
		b.plays()
	}
	b.over = b.over || err != nil
	return n, err
}

// look decides what the first bytes are.
func (b *openingBody) look() {
	head := trimManifestHead(b.head)
	switch {
	case len(head) < 8:
		// Blanks, or too little to tell.
	case bytes.HasPrefix(head, []byte("#EXTM3U")), bytes.HasPrefix(head, []byte("<MPD")), bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		b.plays() // a list is read again all the time
	case bytes.HasPrefix(head, []byte("<?xml")):
		if bytes.Contains(head, []byte("<MPD")) {
			b.plays()
		}
	default:
		if why := textAnswer(b.head, b.input); why != nil {
			b.door.failed(b.key, why)
			b.over = true
			return
		}
		b.media = true
	}
}

func (b *openingBody) plays() {
	b.over = true
	b.head = nil
	b.door.plays(b.key)
}

// Close by a reader that has had enough says nothing against an input whose
// media flows. Where nothing had come yet the opening counts.
func (b *openingBody) Close() error {
	b.mu.Lock()
	if !b.over && b.media && time.Since(b.data) < time.Second {
		b.plays()
	}
	b.over = true
	b.mu.Unlock()
	return b.ReadCloser.Close()
}

// openingHead is how much of an answer is looked at.
const openingHead = 1024

// textAnswer is the refusal in an answer of plain text or a web page where a
// stream or a playlist was asked for; nil for anything else. The first bytes
// of a stream may look like text, so a very short head proves nothing, nor
// does one that begins like a transport stream or is no valid text.
func textAnswer(head []byte, input string) error {
	trimmed := trimManifestHead(head)
	if len(trimmed) < 8 || head[0] == 0x47 && len(head) <= tsPacket ||
		bytes.HasPrefix(trimmed, []byte("#EXTM3U")) || bytes.HasPrefix(trimmed, []byte("<?xml")) || bytes.HasPrefix(trimmed, []byte("<MPD")) ||
		!utf8.Valid(head) && !utf8.Valid(head[:len(head)-1]) && !utf8.Valid(head[:len(head)-2]) && !utf8.Valid(head[:len(head)-3]) ||
		!strings.HasPrefix(http.DetectContentType(head), "text/") {
		return nil
	}
	return &TuneError{Code: "provider_rate_limited", Stage: "upstream_headers", UpstreamStatus: http.StatusOK, cause: core.ErrNotAvailable,
		ownerCause: fmt.Errorf("the provider answered with text instead of a stream: %q", providerWords(head, input))}
}

// providerWords is what a provider wrote, for the log. Reports carry logs, so
// what names the account or an address is left out: every word that has a part of
// the input's own address in it, and every word with a digit, an @ or an address in it.
func providerWords(text []byte, input string) string {
	var secret []string
	if u, err := url.Parse(input); err == nil {
		parts := strings.Split(u.Path, "/")
		for _, values := range u.Query() {
			parts = append(parts, values...)
		}
		if password, ok := u.User.Password(); ok {
			parts = append(parts, password)
		}
		for _, part := range append(parts, u.User.Username()) {
			if part != "" {
				secret = append(secret, strings.ToLower(part))
			}
		}
	}
	words := strings.Fields(strings.ToValidUTF8(logredact.String(string(text[:min(len(text), 160)])), ""))
	for i, word := range words {
		bare := strings.ToLower(strings.TrimFunc(word, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }))
		if slices.ContainsFunc(secret, func(part string) bool {
			return bare == part || len(part) >= 3 && strings.Contains(strings.ToLower(word), part)
		}) || strings.ContainsAny(word, "0123456789@") || strings.Contains(word, "://") {
			words[i] = "…"
		}
	}
	return strings.Join(words, " ")
}

// refusedInText reports whether a start failed on such an answer.
func refusedInText(err error) bool {
	var tune *TuneError
	return errors.As(err, &tune) && tune.Code == "provider_rate_limited" && tune.UpstreamStatus == http.StatusOK && !tune.early
}

// waitForOpening holds a caller until its input may be opened again.
func waitForOpening(ctx context.Context, err error) bool {
	var early *earlyOpeningError
	return errors.As(err, &early) && sleepCtx(ctx, time.Until(early.until))
}

// startWhenOpen runs a start of a channel. A person presses once: where Ether
// did not ask an input because it had asked a moment ago, the start waits until
// it may and runs again. Of several starts of a channel one waits and asks, the
// others join it.
func (s *Service) startWhenOpen(ctx context.Context, ss *session, start func() error) error {
	until := ss.tuneStartedAt.Add(openingRest)
	if opensByLink(ss.caps) {
		until = ss.tuneStartedAt.Add(linkWaits)
	}
	done := func() {}
	for {
		sooner := s.inputRelay.door.press(ss.info.Channel.ID)
		err := func() error {
			defer done()
			return start()
		}()
		at := askAgainAt(err)
		if at.IsZero() || ctx.Err() != nil {
			return err
		}
		if !sooner.IsZero() && sooner.Before(at) {
			at = sooner
		}
		if done = s.inputRelay.door.wait(ctx, ss.info.Channel.ID, at, until); done == nil {
			return err
		}
	}
}

// linkWaits is how long an app that opens a channel by its link is left without
// an answer; many give up after eight seconds.
const linkWaits = 6 * time.Second

// opensByLink reports such an app: the start is one silent answer in its player.
func opensByLink(caps core.ClientCaps) bool {
	switch caps.Protocol {
	case "m3u", "xtream", "stremio":
		return true
	}
	return false
}

// askAgainAt is when the first of the inputs that were not asked may be; zero
// without one.
func askAgainAt(err error) (at time.Time) {
	var tune *TuneError
	if !errors.As(err, &tune) {
		return at
	}
	at = tune.askAt
	for _, input := range tune.Inputs {
		if !input.askAt.IsZero() && (at.IsZero() || input.askAt.Before(at)) {
			at = input.askAt
		}
	}
	return at
}

// wait holds a start of channel until at, or until the start that already
// waits has gone through. It returns what to call after the start; nil when
// that would be later than until.
func (d *openingDoor) wait(ctx context.Context, channel string, at, until time.Time) func() {
	d.mu.Lock()
	first := d.waits[channel]
	if first == nil {
		if at.After(until) {
			d.mu.Unlock()
			return nil
		}
		first = make(chan struct{})
		if d.waits == nil {
			d.waits = map[string]chan struct{}{}
		}
		d.waits[channel] = first
		d.mu.Unlock()
		done := func() {
			d.mu.Lock()
			delete(d.waits, channel)
			d.mu.Unlock()
			close(first)
		}
		if !sleepCtx(ctx, time.Until(at)) {
			done()
			return nil
		}
		return done
	}
	d.mu.Unlock()
	timeout := time.NewTimer(time.Until(until))
	defer timeout.Stop()
	select {
	case <-first:
		return func() {}
	case <-timeout.C:
	case <-ctx.Done():
	}
	return nil
}
