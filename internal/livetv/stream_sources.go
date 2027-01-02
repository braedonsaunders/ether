package livetv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// StreamSource is one independently replaceable input to a channel. EPG,
// numbering, favourites and viewer policy belong to Channel, never to an input.
type StreamSource struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Enabled     bool   `json:"enabled"`
	Priority    int    `json:"priority"` // smaller first; equal priorities retain list order
	ArchiveDays int    `json:"archiveDays,omitempty"`
	archive     *streamArchive
	// AuthSourceID names the source whose provider credentials this input
	// uses; empty means the channel's own source.
	AuthSourceID string `json:"authSourceId,omitempty"`
	// MergedFrom names the imported channel ID whose stream was attached by
	// channel input merge rules; empty on the channel's own or manual inputs.
	MergedFrom string `json:"mergedFrom,omitempty"`
	// MergedName is the owner's name for an attached input, when set.
	MergedName string `json:"mergedName,omitempty"`
	// AutoFrom names the duplicate channel ID whose primary stream was
	// attached automatically as a backup; AutoNumber records its channel number.
	AutoFrom   string `json:"autoFrom,omitempty"`
	AutoNumber string `json:"autoNumber,omitempty"`
	// Headers are request headers this input needs (a Stremio stream's
	// proxy headers), sent after the source's own.
	Headers map[string]string `json:"headers,omitempty"`
	// PlaylistHeaderOverrides records which playlist headers the owner set or removed.
	PlaylistHeaderOverrides []string `json:"playlistHeaderOverrides,omitempty"`

	// The policy carries the resolved input's owner into playback. Its
	// authorizer still checks current grants for each URL.
	resolvedPolicy *streamURLPolicy
	streamOpenURL  string    // original plugin reference, even after URL is replaced
	streamRenewAt  time.Time // re-open while the current session is still valid
}

// OpenedStream is a plugin's playable URL and its optional expiry.
type OpenedStream struct {
	URL       string
	Headers   http.Header
	ExpiresAt time.Time
}

const streamRenewRetry = 5 * time.Second

func (src StreamSource) streamRenewalDue(now time.Time) bool {
	return !src.streamRenewAt.IsZero() && !now.Before(src.streamRenewAt)
}

// MaxChannelInputs bounds one channel's stream inputs.
const MaxChannelInputs = 16

// maxInputHeaders bounds one input's request headers.
const maxInputHeaders = 16

// CleanInputHeaders keeps the request headers an input may carry, with
// canonical names: no headers the HTTP stack or the proxy manages, no line
// breaks, at most 16. It returns nil when none remain.
func CleanInputHeaders(in map[string]string) map[string]string {
	var out map[string]string
	for k, v := range in {
		name := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if !validInputHeader(name, v) || len(out) == maxInputHeaders {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[name] = v
	}
	return out
}

func validInputHeader(name, value string) bool {
	return name != "" && len(name) <= 128 && len(value) <= 4096 &&
		!strings.ContainsAny(name, " :\r\n") && !strings.ContainsAny(value, "\r\n") && !forbiddenHeaders[name]
}

type StreamSourceStatus struct {
	Sample      *playedMedia `json:"sample,omitempty"`
	First       bool         `json:"first,omitempty"`
	ID          string       `json:"id"`
	State       string       `json:"state"`
	Failures    int          `json:"failures"`
	LastChecked time.Time    `json:"lastChecked,omitempty"`
	LastPlayed  time.Time    `json:"lastPlayed,omitempty"`
	RetryAfter  time.Time    `json:"retryAfter,omitempty"`
	LastError   string       `json:"lastError,omitempty"`
	// Learned is what the source's history says about its media.
	Learned *LearnedSourceHealth `json:"learned,omitempty"`
}

type streamSourceHealth struct {
	StreamSourceStatus
	unclassified bool // a stored failure from before plugin denials were separated
	gone         bool // the provider's last answer (streamGone)
	// An input that stopped while it played (noteStop): since when it had played, and when
	// it stopped.
	playingSince time.Time
	stopped      time.Time
}

func validStreamURL(raw string) bool {
	if validHTTP(raw) || isLiveTVRefStreamURL(raw) {
		return true
	}
	u, e := url.Parse(raw)
	return e == nil && u.Scheme == "plugin" && u.Host != "" && strings.Trim(u.Path, "/") != ""
}

func normalizeStreamSources(c *Channel) error {
	if len(c.StreamSources) == 0 {
		if !validStreamURL(c.StreamURL) {
			return fmt.Errorf("IPTV needs an HTTP(S) stream source")
		}
		id := stableID(c.ID, "primary")
		if c.SourceID != "" {
			id = stableID(c.ID, "playlist")
		}
		c.StreamSources = []StreamSource{{ID: id, Name: "Primary stream", URL: c.StreamURL, Enabled: true}}
	}
	if len(c.StreamSources) > MaxChannelInputs {
		return fmt.Errorf("a channel supports at most %d stream sources", MaxChannelInputs)
	}
	c.StreamSources = append([]StreamSource(nil), c.StreamSources...)
	ids, urls := map[string]bool{}, map[string]bool{}
	for i := range c.StreamSources {
		src := &c.StreamSources[i]
		src.URL = strings.TrimSpace(src.URL)
		src.Name = strings.TrimSpace(src.Name)
		if !validStreamURL(src.URL) {
			return fmt.Errorf("stream source %d must use HTTP(S)", i+1)
		}
		if src.ID == "" {
			src.ID = stableID(c.ID, src.URL)
		}
		if len(src.ID) > 200 || len(src.Name) > 200 || src.Priority < 0 || ids[src.ID] || urls[src.URL] {
			return fmt.Errorf("stream sources need unique IDs and URLs, valid names and nonnegative priorities")
		}
		if src.Name == "" {
			src.Name = fmt.Sprintf("Stream %d", i+1)
		}
		if len(src.Headers) > maxInputHeaders {
			return fmt.Errorf("stream source %d has more than %d headers", i+1, maxInputHeaders)
		}
		for k, v := range src.Headers {
			if !validInputHeader(http.CanonicalHeaderKey(strings.TrimSpace(k)), v) {
				return fmt.Errorf("stream source %d: header %q can't be set", i+1, k)
			}
		}
		ids[src.ID], urls[src.URL] = true, true
	}
	sort.SliceStable(c.StreamSources, func(i, j int) bool { return c.StreamSources[i].Priority < c.StreamSources[j].Priority })
	c.StreamURL = ""
	for i := range c.StreamSources {
		c.StreamSources[i].Priority = i
		if c.StreamURL == "" && c.StreamSources[i].Enabled {
			c.StreamURL = c.StreamSources[i].URL
		}
	}
	if c.Enabled && c.StreamURL == "" {
		return fmt.Errorf("an enabled IPTV channel needs an enabled stream source")
	}
	return nil
}

// importedInput is one input a source supplied at an import. URL is a
// fingerprint of the address, never the address: it can carry credentials.
type importedInput struct {
	ID   string `json:"id"`
	URL  string `json:"url"`
	Name string `json:"name,omitempty"`
}

func importedURLKey(raw string) string { return stableID("input-url", strings.TrimSpace(raw)) }

// recordImportedInputs is what c's import supplied, kept for the next
// refresh. A lone playlist entry needs no record: its stable ID says it all.
func recordImportedInputs(c Channel) []importedInput {
	if len(c.StreamSources) == 0 || len(c.StreamSources) == 1 && c.StreamSources[0].ID == stableID(c.ID, "playlist") {
		return nil
	}
	out := make([]importedInput, len(c.StreamSources))
	for i, src := range c.StreamSources {
		out[i] = importedInput{ID: src.ID, URL: importedURLKey(src.URL), Name: strings.TrimSpace(src.Name)}
	}
	return out
}

// importedInputKind says how a source names its inputs, which is how inputs
// stored before ImportedInputs was recorded are recognised as the source's.
type importedInputKind int

const (
	// importedPlaylist sources (M3U, Xtream) supply one playlist entry.
	importedPlaylist importedInputKind = iota
	// importedPluginStreams sources (native plugins) supply a playlist entry
	// and backups whose IDs come from their addresses.
	importedPluginStreams
	// importedAddonInputs sources (add-ons) supply AddonInputPrefix inputs.
	importedAddonInputs
)

// defaultInputName reports a name Ether gave an input, not one the owner chose.
func defaultInputName(name string) bool {
	name = strings.TrimSpace(name)
	if n, ok := strings.CutPrefix(name, "Stream "); ok {
		_, err := strconv.Atoi(n)
		return err == nil
	}
	return name == "" || name == "Imported stream" || name == "Primary stream"
}

// mergeImportedInputs refreshes the inputs a source supplies to one channel
// and keeps the owner's state:
//
//   - the source's inputs follow the import: new ones are added, the rest take
//     the new address, headers and name, and ones it stopped listing go;
//   - the owner's enabled flags, names and order of those inputs stay, and
//     an input the owner removed stays removed while the source lists it;
//   - inputs the owner added, automatic backups and merged inputs stay where
//     they are. When the source now lists an address the owner added, the
//     owner's input is kept and the source's copy is left out.
//
// An input is followed by its address, so its state moves with it when the
// source moves it to another slot; one whose address changed (a rotated
// token) is followed by its ID.
func mergeImportedInputs(imported, previous Channel, kind importedInputKind) []StreamSource {
	fresh := imported.StreamSources
	if len(fresh) == 0 && strings.TrimSpace(imported.StreamURL) != "" {
		fresh = []StreamSource{{ID: stableID(imported.ID, "playlist"), Name: "Imported stream", URL: imported.StreamURL, Enabled: true}}
	}
	if len(previous.StreamSources) == 0 {
		return slices.Clone(fresh)
	}
	address := func(src StreamSource) string { return strings.TrimSpace(src.URL) }
	prevPlaylist, freshPlaylist := stableID(previous.ID, "playlist"), stableID(imported.ID, "playlist")
	record := previous.ImportedInputs
	recorded := make(map[string]importedInput, len(record)+2)
	recordedURL := make(map[string]string, len(record))
	recordPos := make(map[string]int, len(record))
	for i, in := range record {
		recorded[in.ID], recordedURL[in.URL], recordPos[in.ID] = in, in.ID, i
	}
	freshIDs := make(map[string]bool, len(fresh))
	for _, f := range fresh {
		freshIDs[f.ID] = true
	}
	if record == nil {
		// Without a record only the playlist entry is known to be the
		// source's own; removing it is an explicit owner override.
		recorded[prevPlaylist] = importedInput{ID: prevPlaylist}
		recorded[freshPlaylist] = importedInput{ID: freshPlaylist}
	}
	owned := func(p StreamSource) bool {
		if p.AutoFrom != "" || p.MergedFrom != "" {
			return false
		}
		if record != nil {
			_, ok := recorded[p.ID]
			return ok
		}
		switch {
		case p.ID == prevPlaylist || freshIDs[p.ID]:
			return true
		case kind == importedAddonInputs:
			return isAddonInput(p.ID)
		case kind == importedPluginStreams:
			return p.ID == stableID(previous.ID, address(p))
		}
		return false
	}

	prev := previous.StreamSources
	storedOwned := make(map[string]bool, len(prev))
	for _, p := range prev {
		if owned(p) {
			storedOwned[p.ID] = true
		}
	}
	// The owner removed an input the source supplied last time when no stored
	// input carries the ID it had then.
	removed := func(f StreamSource) bool {
		if _, ok := recorded[f.ID]; ok && !storedOwned[f.ID] {
			return true
		}
		id, ok := recordedURL[importedURLKey(f.URL)]
		return ok && !storedOwned[id]
	}
	matched := make([]int, len(fresh))
	used := make([]bool, len(prev))
	for i := range matched {
		matched[i] = -1
	}
	for i, f := range fresh {
		for j, p := range prev {
			if !used[j] && owned(p) && address(p) == address(f) {
				matched[i], used[j] = j, true
				break
			}
		}
	}
	for i, f := range fresh {
		if matched[i] >= 0 {
			continue
		}
		for j, p := range prev {
			if !used[j] && owned(p) && (p.ID == f.ID || p.ID == prevPlaylist && f.ID == freshPlaylist) {
				matched[i], used[j] = j, true
				break
			}
		}
	}

	// The owner reordered the source's inputs when they are stored out of
	// the order the source last gave them.
	reordered, last := false, -1
	for _, p := range prev {
		if pos, ok := recordPos[p.ID]; ok && owned(p) {
			reordered = reordered || pos < last
			last = pos
		}
	}

	ownerURL, keptID := map[string]bool{}, map[string]bool{}
	for _, p := range prev {
		if owned(p) || p.AutoFrom != "" {
			continue
		}
		keptID[p.ID] = true
		if p.MergedFrom == "" {
			ownerURL[address(p)] = true
		}
	}
	type entry struct {
		src  StreamSource
		from int // stored position; -1 when new
	}
	var seq []entry
	outURL, outID := map[string]bool{}, map[string]bool{}
	for i, f := range fresh {
		u := address(f)
		if u == "" || ownerURL[u] || keptID[f.ID] || outURL[u] || outID[f.ID] {
			continue
		}
		var e StreamSource
		if j := matched[i]; j >= 0 {
			p := prev[j]
			e = p
			e.ID, e.URL = f.ID, u
			e.setArchive(f.archive)
			if e.AuthSourceID == "" {
				e.AuthSourceID = f.AuthSourceID
			}
			if imported.PlaylistIdentity != nil {
				e.Headers = refreshPlaylistHeaders(p, f.Headers)
			} else {
				e.Headers = CleanInputHeaders(f.Headers)
			}
			renamed := !defaultInputName(p.Name) && kind != importedAddonInputs
			if rec, ok := recorded[p.ID]; ok && record != nil {
				renamed = strings.TrimSpace(p.Name) != rec.Name
			}
			if !renamed {
				e.Name = f.Name
			}
		} else if removed(f) {
			continue
		} else {
			e = f
			e.URL, e.Headers = u, CleanInputHeaders(f.Headers)
		}
		outURL[u], outID[e.ID] = true, true
		seq = append(seq, entry{src: e, from: matched[i]})
	}
	if reordered {
		// Keep the owner's order; the source's new inputs follow it.
		sort.SliceStable(seq, func(a, b int) bool {
			if (seq[a].from < 0) != (seq[b].from < 0) {
				return seq[b].from < 0
			}
			return seq[a].from < seq[b].from
		})
	}

	// The source's inputs fill the slots its inputs held, so the owner's
	// inputs keep their places; extra ones go after the last such slot.
	out := make([]StreamSource, 0, len(prev)+len(seq))
	next, after := 0, -1
	for _, p := range prev {
		if owned(p) {
			if next < len(seq) {
				out = append(out, seq[next].src)
				next++
			}
			after = len(out)
			continue
		}
		if p.AutoFrom != "" && outURL[address(p)] {
			continue // the source lists this backup's stream itself now
		}
		out = append(out, p)
	}
	if next < len(seq) {
		if after < 0 {
			after = len(out)
		}
		rest := make([]StreamSource, 0, len(seq)-next)
		for _, e := range seq[next:] {
			rest = append(rest, e.src)
		}
		out = slices.Insert(out, after, rest...)
	}
	for i := range out {
		out[i].Priority = i
	}
	return out
}

func sourceHealthKey(channelID string, src StreamSource) string {
	// A replacement URL starts with fresh health even when its entry ID survives. The
	// address a plugin opens for an entry differs each time and is no other input.
	if src.streamOpenURL != "" {
		return stableID(channelID, src.ID, src.streamOpenURL)
	}
	return stableID(channelID, src.ID, src.URL)
}

func (src StreamSource) liveTVRef() bool {
	if src.streamOpenURL != "" {
		return isLiveTVRefStreamURL(src.streamOpenURL)
	}
	return isLiveTVRefStreamURL(src.URL)
}

func (h streamSourceHealth) forInput(src StreamSource) streamSourceHealth {
	if h.unclassified && src.liveTVRef() {
		return streamSourceHealth{StreamSourceStatus: StreamSourceStatus{LastPlayed: h.LastPlayed}}
	}
	return h
}

func (s *Service) sourceStatus(channelID string, src StreamSource) StreamSourceStatus {
	s.sourceMu.Lock()
	h := s.sourceHealth[sourceHealthKey(channelID, src)]
	s.sourceMu.Unlock()
	h = h.forInput(src)
	h.ID = src.ID
	switch {
	case !src.Enabled:
		h.State = "disabled"
	case h.RetryAfter.After(s.o.Now()):
		h.State = "cooling_down"
	case h.LastChecked.IsZero():
		h.State = "unchecked"
	case h.LastError != "":
		h.State = "retry_ready"
	default:
		h.State = "available"
	}
	return h.StreamSourceStatus
}

func (s *Service) autoDonorActive(donorID string) bool {
	if donorID == "" || s == nil {
		return true
	}
	if donor, ok := s.cachedChannelByID(donorID); ok {
		return donor.Enabled && donor.MergedInto == ""
	}
	return true
}

// sourceFailureCounts is how long a failure holds an input back from the place
// the owner gave it. Nothing checks the inputs of a provider with a stream limit
// in the background, so without an end the input would never get its turn again.
const sourceFailureCounts = 10 * time.Minute

// sourceStopRecovers is how long it has to play on until its stop no longer counts.
const sourceStopRecovers = 2 * time.Minute

// noteStop notes that an input which was playing has stopped. It may open well at every
// check and stop again after twenty seconds with every viewer, so a check that opens it
// doesn't give its place back: it goes last for sourceFailureCounts. What it does meanwhile
// adds nothing: in one outage every input fails many times.
func (h *streamSourceHealth) noteStop(now time.Time, err error, played bool) {
	switch {
	case played:
		if h.playingSince.IsZero() {
			h.playingSince = now
		}
		if now.Sub(h.playingSince) >= sourceStopRecovers {
			h.stopped = time.Time{} // it stumbled, and plays on
		}
	case err != nil && !h.playingSince.IsZero():
		h.playingSince = time.Time{}
		if !h.heldBack(now) {
			h.stopped = now
		}
	}
}

func (h *streamSourceHealth) heldBack(now time.Time) bool {
	return !h.stopped.IsZero() && now.Sub(h.stopped) < sourceFailureCounts
}

// sourceStopped reports whether an input is held back because it stopped (noteStop).
func (s *Service) sourceStopped(channelID string, src StreamSource) bool {
	s.sourceMu.Lock()
	h := s.sourceHealth[sourceHealthKey(channelID, src)]
	s.sourceMu.Unlock()
	return h.heldBack(s.o.Now())
}

// orderedSourceCandidates lists a channel's enabled inputs, best first. Health
// only orders them: a cooling-down source still appears, after every source
// that is not, so recovery never waits out a cooldown while any input remains.
// An order the owner gave counts: only an input that is failing now, or that stopped
// while it played (noteStop), steps back from its place. With recent playback evidence, compare health and measured
// quality. Otherwise keep the existing fallback order. Exclude skips source IDs.
func (s *Service) orderedSourceCandidates(c Channel, exclude ...string) []StreamSource {
	return s.rankInputs(c, s.orders.Load().preference(c), false, append(s.closedInputs(c), exclude...)...)
}

// pressCandidates is the order for a new press.
func (s *Service) pressCandidates(c Channel) []StreamSource {
	return s.rankInputs(c, s.orders.Load().preference(c), true, s.closedInputs(c)...)
}

func (s *Service) rankInputs(c Channel, pref string, press bool, exclude ...string) []StreamSource {
	manual := c.OwnerStreamSources || len(c.OwnerInputOrder) > 0
	now := s.clockNow()
	motion := pref == "motion" || (!manual && len(c.StreamSources) > 1 && pref != "resolution" && readChannelLabel(c.sourceName(), now, time.UTC).EventTitle != "")
	if err := normalizeStreamSources(&c); err != nil {
		return nil
	}
	type ranked struct {
		src     StreamSource
		band    int
		retry   time.Time
		played  time.Time
		history SourceHistory
		quality inputQuality
	}
	var out []ranked
	primary, _ := s.sourceHistory(c.ID, c.StreamSources[0])
	measured := !manual && len(c.StreamSources) > 1 && measuredInput(primary, now).height > 0
	for _, src := range c.StreamSources {
		if !src.Enabled || slices.Contains(exclude, src.ID) || !s.autoDonorActive(src.AutoFrom) {
			continue
		}
		st := s.sourceStatus(c.ID, src)
		band := 1
		switch st.State {
		case "available":
			band = 0
			if !manual && src.AutoFrom != "" {
				band = 2
			}
		case "unchecked":
			band = 1
			if !manual && src.AutoFrom != "" {
				band = 2
			}
		case "retry_ready":
			// At a new press, an unmeasured primary gets the first turn again after its
			// rest. A rescue asks a healthy backup first.
			if press && !measured && !manual && src.ID == c.StreamSources[0].ID && src.AutoFrom == "" && !s.sourceStopped(c.ID, src) {
				band = 1
				break
			}
			band = 3
			if !manual && s.o.Now().Sub(st.LastChecked) > sourceOpenMemory && !s.sourceStopped(c.ID, src) {
				band = 1
				if src.AutoFrom != "" {
					band = 2
				}
			}
		case "cooling_down":
			band = 4
		}
		if manual && (band < 3 || band == 3 && s.o.Now().Sub(st.LastChecked) >= sourceFailureCounts) {
			band = 0
			if s.sourceStopped(c.ID, src) {
				band = 3
			}
		}
		var h SourceHistory
		var q inputQuality
		if measured && band < 3 {
			h = s.autoBackupHistory(c.ID, src)
			q = measuredInput(h, now)
			if src.AutoFrom != "" && h.RetryAfter.After(now) {
				band = 4
				st.RetryAfter = h.RetryAfter
			} else if src.AutoFrom != "" && h.Failures > 0 {
				band = 3
			}
		}
		out = append(out, ranked{history: h, quality: q, src: src, band: band, retry: st.RetryAfter, played: st.LastPlayed})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if measured && a.band < 3 && b.band < 3 {
			// A missing measurement (for example HLS) says nothing about health.
			silentA, silentB := a.quality.height > 0 && a.quality.channels == 0, b.quality.height > 0 && b.quality.channels == 0
			if silentA != silentB {
				return !silentA
			}
			if d := compareAutoBackupHealth(a.history, b.history); d != 0 {
				return d < 0
			}
			if (a.quality.height > 0) != (b.quality.height > 0) {
				return a.quality.height > 0
			}
			if a.quality.height > 0 {
				return a.quality.compare(b.quality, motion) < 0
			}
		}
		if a.band != b.band {
			return a.band < b.band
		}
		if !manual && out[i].band == 3 && (out[i].src.AutoFrom == "") != (out[j].src.AutoFrom == "") {
			return out[i].src.AutoFrom == ""
		}
		if !manual && out[i].band < 4 && out[i].src.AutoFrom != "" && out[j].src.AutoFrom != "" {
			if cmp := s.compareRuntimeAutoBackups(c, out[i].src, out[j].src); cmp != 0 {
				return cmp < 0
			}
		}
		if !manual && out[i].band == 0 && !out[i].played.Equal(out[j].played) {
			return out[i].played.After(out[j].played)
		}
		return out[i].band == 4 && out[i].retry.Before(out[j].retry)
	})
	list := make([]StreamSource, len(out))
	for i, r := range out {
		list[i] = r.src
	}
	return list
}

// StreamSourceStatuses is owner-only health, without source URLs or upstream
// errors that might contain credentials. Transient failures never ban a source.
func (s *Service) StreamSourceStatuses(ctx context.Context, channelID string) ([]StreamSourceStatus, error) {
	c, err := s.Channel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if c.Kind != "iptv" {
		return []StreamSourceStatus{}, nil
	}
	if err := normalizeStreamSources(&c); err != nil {
		return nil, err
	}
	order := s.pressCandidates(c)
	out := make([]StreamSourceStatus, 0, len(c.StreamSources))
	for _, src := range c.StreamSources {
		st := s.sourceStatus(c.ID, src)
		st.First = len(order) > 0 && order[0].ID == src.ID
		st.Learned = s.learnedHealth(c.ID, src)
		h, _ := s.sourceHistory(c.ID, src)
		st.Sample = h.Played
		out = append(out, st)
	}
	return out, nil
}

func (s *Service) recordSourceHealth(channelID string, src StreamSource, err error, played bool) {
	var executable *exec.Error
	if src.ID == "" || strings.HasPrefix(channelID, directChannelPrefix) || errors.Is(err, context.Canceled) || tooManyRequests(err) ||
		errors.Is(err, core.ErrStreamLimit) || errors.Is(err, transcode.ErrTooManyTranscodes) ||
		errors.Is(err, ErrProviderPaced) || errors.Is(err, ErrProviderAccountInactive) || errors.Is(err, errStreamDestination) ||
		errors.Is(err, errPluginLiveAccess) ||
		errors.Is(err, core.ErrVideoTranscodingDisabled) || errors.Is(err, transcode.ErrEncoderCapacity) ||
		errors.Is(err, transcode.ErrNoChannelCapacity) || errors.Is(err, transcode.ErrStartupOutput) ||
		errors.As(err, &executable) || errors.Is(err, syscall.ENOSPC) {
		return
	}
	if tune := (*TuneError)(nil); errors.As(err, &tune) && (tune.early || tune.Code == "live_tv_worker_unavailable") {
		return // the failure says nothing about the provider
	}
	s.sourceMu.Lock()
	if s.sourceHealth == nil {
		s.sourceHealth = map[string]streamSourceHealth{}
	}
	key := sourceHealthKey(channelID, src)
	h := s.sourceHealth[key].forInput(src)
	h.ID, h.LastChecked = src.ID, s.o.Now()
	h.gone = streamGone(err)
	h.noteStop(s.o.Now(), err, played)
	if err != nil {
		h.Failures++
		cooldown := 15 * time.Second
		for i := 1; i < h.Failures && cooldown < 2*time.Minute; i++ {
			cooldown *= 2
		}
		if cooldown > 2*time.Minute {
			cooldown = 2 * time.Minute
		}
		h.RetryAfter = s.o.Now().Add(cooldown)
		h.LastError = "source unavailable"
		if errors.Is(err, context.DeadlineExceeded) {
			h.LastError = "source timed out"
		}
	} else {
		h.Failures, h.LastError, h.RetryAfter = 0, "", time.Time{}
		if played {
			h.LastPlayed = s.o.Now()
		}
	}
	if len(s.sourceHealth) >= 4096 {
		// Bound stale entries left by edited/deleted channel URLs.
		for k, v := range s.sourceHealth {
			if v.LastChecked.Before(s.o.Now().Add(-10 * time.Minute)) {
				delete(s.sourceHealth, k)
			}
		}
		if len(s.sourceHealth) >= 4096 {
			var oldest string
			var at time.Time
			for k, v := range s.sourceHealth {
				if oldest == "" || v.LastChecked.Before(at) {
					oldest, at = k, v.LastChecked
				}
			}
			delete(s.sourceHealth, oldest)
		}
	}
	s.sourceHealth[key] = h
	s.noteSourceOpen(channelID, src, err, played, h.RetryAfter)
	failures, retryAfter, checkedAt := h.Failures, h.RetryAfter, h.LastChecked
	s.sourceMu.Unlock()
	s.bumpHealthRevision()
	s.noteChannelHealth(channelID, err)
	s.noteChannelFailing(channelID, err)
	if err != nil {
		expiry := retryAfter
		if failures >= watchConsecutiveOpenFailures {
			if winEnd := checkedAt.Add(watchRecentFailureWindow); winEnd.After(expiry) {
				expiry = winEnd
			}
		}
		s.noteHealthExpiry(expiry)
		s.emitSourceCooldown(channelID, src.ID, failures, historyErrorClass(err), retryAfter)
	}
}

func isPluginStreamURL(raw string) bool {
	return strings.HasPrefix(strings.TrimSpace(raw), "plugin://")
}

// expandChannelForTune expands any lazy multi-candidate plugin:// inputs
// (such as event-based add-on channels) into ordered HTTP(S) StreamSources
// on this tune's local Channel copy, leaving the stored channel untouched.
func (s *Service) expandChannelForTune(ctx context.Context, c Channel) (Channel, *Programme, map[string]Programme, error) {
	r := s.kindRegistry()
	r.mu.RLock()
	expander := r.streamExpander
	r.mu.RUnlock()
	if expander == nil {
		return c, nil, nil, nil
	}
	if err := normalizeStreamSources(&c); err != nil {
		return c, nil, nil, nil
	}
	hasPlugin := false
	for _, src := range c.StreamSources {
		if src.Enabled && isPluginStreamURL(src.URL) {
			hasPlugin = true
			break
		}
	}
	if !hasPlugin {
		return c, nil, nil, nil
	}
	expanded := make([]StreamSource, 0, len(c.StreamSources))
	seenURL := map[string]bool{}
	var progByInput map[string]Programme
	var activeProg *Programme
	var lastErr error
	anyExpanded := false
	for _, src := range c.StreamSources {
		if !src.Enabled {
			expanded = append(expanded, src)
			continue
		}
		if !isPluginStreamURL(src.URL) {
			if !seenURL[src.URL] {
				seenURL[src.URL] = true
				expanded = append(expanded, src)
			}
			continue
		}
		subs, byID, prog, handled, err := expander(ctx, s, c, src)
		if !handled {
			expanded = append(expanded, src)
			continue
		}
		anyExpanded = true
		if err != nil {
			lastErr = err
			continue
		}
		if activeProg == nil && prog != nil {
			activeProg = prog
		}
		for _, sub := range subs {
			if len(expanded) >= MaxChannelInputs {
				break
			}
			if !sub.Enabled || sub.URL == "" || seenURL[sub.URL] {
				continue
			}
			seenURL[sub.URL] = true
			sub.AutoFrom = src.AutoFrom
			sub.Priority = len(expanded)
			expanded = append(expanded, sub)
			if byID != nil {
				if p, ok := byID[sub.ID]; ok {
					if progByInput == nil {
						progByInput = map[string]Programme{}
					}
					progByInput[sub.ID] = p
				}
			}
		}
	}
	if !anyExpanded {
		return c, nil, nil, nil
	}
	firstURL := ""
	for _, src := range expanded {
		if src.Enabled {
			firstURL = src.URL
			break
		}
	}
	if firstURL == "" {
		if lastErr != nil {
			return c, nil, nil, lastErr
		}
		return c, nil, nil, core.ErrNotAvailable
	}
	c.StreamSources, c.tuneInputs = expanded, true
	c.StreamURL = firstURL
	return c, activeProg, progByInput, nil
}

// ResolveStreamSource resolves a channel's stream input at tune time. HTTP(S)
// URLs return directly; plugin:// inputs delegate to the installed stream
// opener under its Open deadline.
func (s *Service) ResolveStreamSource(ctx context.Context, c Channel, src StreamSource) (string, http.Header, error) {
	return s.resolveStreamSource(ctx, c, &src)
}

func (s *Service) resolveStreamSource(ctx context.Context, c Channel, src *StreamSource) (string, http.Header, error) {
	request := *src
	if src.streamOpenURL != "" {
		request.URL = src.streamOpenURL
	}
	if targetSourceID, entryID, ok := ParseLiveTVRefURL(request.URL); ok {
		resolvedURL, refHeaders, authSourceID, rawHeaders, err := s.resolveLiveTVRef(ctx, c, targetSourceID, entryID)
		if err != nil {
			return "", nil, err
		}
		src.streamOpenURL = request.URL
		src.AuthSourceID = authSourceID
		src.Headers = rawHeaders
		src.resolvedPolicy = &streamURLPolicy{}
		return resolvedURL, refHeaders, nil
	}
	// Check availability and identify the owner from the same source row.
	policy, err := s.loadStreamPolicy(ctx, c, request, true)
	if err != nil {
		return "", nil, err
	}
	headers, err := s.upstreamHeaders(ctx, c, *src)
	if err != nil {
		return "", nil, err
	}
	if !isPluginStreamURL(request.URL) {
		if err := policy.bindStart(ctx, src.URL); err != nil {
			return "", nil, err
		}
		src.resolvedPolicy = &policy
		return src.URL, headers, nil
	}
	r := s.kindRegistry()
	r.mu.RLock()
	opener := r.streamOpener
	r.mu.RUnlock()
	if opener == nil {
		return "", nil, core.ErrNotAvailable
	}
	// The same provider session can feed several output paths. A concurrent
	// open for the same channel input can invalidate the first replacement.
	key := c.ID + "\x00" + providerSourceID(c, request) + "\x00" + request.ID + "\x00" + request.URL
	value, err, _ := s.pluginStreamOpen.Do(key, func() (any, error) {
		return opener(ctx, c, request)
	})
	if err != nil {
		return "", nil, err
	}
	opened := value.(OpenedStream)
	if !validHTTP(opened.URL) {
		return "", nil, core.ErrNotAvailable
	}
	if err := policy.bindStart(ctx, opened.URL); err != nil {
		return "", nil, err
	}
	var renewAt time.Time
	if !opened.ExpiresAt.IsZero() {
		remaining := opened.ExpiresAt.Sub(s.clockNow())
		if remaining <= 0 {
			return "", nil, core.ErrNotAvailable
		}
		// Allow ordinary long sessions time to open the replacement while
		// leaving most of a short-lived URL's useful time for playback.
		renewAt = opened.ExpiresAt.Add(-min(30*time.Second, remaining/5))
	}
	for k, vals := range opened.Headers {
		for _, v := range vals {
			headers.Add(k, v)
		}
	}
	src.resolvedPolicy = &policy
	src.streamOpenURL, src.streamRenewAt = request.URL, renewAt
	return opened.URL, headers, nil
}

var errStreamDestination = fmt.Errorf("%w: stream destination is outside the plugin's network grants", core.ErrNotAvailable)

// streamURLPolicy is carried into playback so redirects and playlist
// resources use the same plugin identity as the initial stream URL.
type streamURLAuthorizer func(context.Context, string, *url.URL, *url.URL, func(string) bool) (ctx context.Context, guarded, ownerApproved bool, err error)

type streamURLPolicy struct {
	pluginID      string
	sourceID      string
	authorize     streamURLAuthorizer
	source        func(context.Context) (Source, error)
	sourceCDN     bool
	start         *url.URL
	ownerApproved bool
}

func (p streamURLPolicy) authorizeURL(ctx context.Context, u *url.URL, followed bool) (context.Context, bool, bool, error) {
	if p.pluginID == "" {
		return ctx, false, false, nil
	}
	if p.authorize == nil || u == nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ctx, false, false, errStreamDestination
	}
	var allowCDN func(string) bool
	if p.source != nil {
		src, err := p.source(ctx)
		if err != nil || src.Disabled {
			if ctx.Err() != nil {
				return ctx, false, false, ctx.Err()
			}
			return ctx, false, false, errStreamDestination
		}
		if p.sourceCDN && sourcePluginID(src) == p.pluginID {
			allowCDN = func(host string) bool { return sourceAllowsPlaybackHost(src, host) }
		}
	}
	var start *url.URL
	if p.ownerApproved && (followed || p.start.String() == u.String()) {
		start = p.start
	}
	authorized, guarded, ownerApproved, err := p.authorize(ctx, p.pluginID, u, start, allowCDN)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return ctx, false, false, context.Canceled
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return ctx, false, false, context.DeadlineExceeded
		}
		var blocked interface{ BlockedHost() string }
		var grantable interface{ PlaybackCDNGrantable() bool }
		detail := Diagnose("stream_destination", errStreamDestination)
		if errors.As(err, &blocked) {
			detail.BlockedHost = blocked.BlockedHost()
		}
		detail.PlaybackCDN = errors.As(err, &grantable) && grantable.PlaybackCDNGrantable()
		return ctx, false, false, detail
	}
	return authorized, guarded, ownerApproved, nil
}

func (p *streamURLPolicy) bindStart(ctx context.Context, raw string) error {
	if p.pluginID == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errStreamDestination
	}
	_, _, approved, err := p.authorizeURL(ctx, u, false)
	if err == nil && (p.start == nil || p.start.String() != u.String()) {
		p.start, p.ownerApproved = u, approved
	}
	return err
}

func (p streamURLPolicy) checkRaw(ctx context.Context, raw string, followed bool) error {
	u, _ := url.Parse(raw)
	_, _, _, err := p.authorizeURL(ctx, u, followed)
	return err
}

type streamURLTransport struct {
	policy        streamURLPolicy
	base, guarded http.RoundTripper
	resource      bool
}

type streamAnonymousKey struct{}
type streamLocalParentKey struct{}

func (t streamURLTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if depth, _ := req.Context().Value(streamPlaylistDepthKey{}).(int); depth > maxStreamPlaylistDepth {
		return nil, errStreamDestination
	}
	ctx, guarded, approved, err := t.policy.authorizeURL(req.Context(), req.URL, t.resource || req.Response != nil)
	if err != nil {
		return nil, err
	}
	if guarded {
		approvedStart := approved && t.policy.ownerApproved && relayOrigin(req.URL) == relayOrigin(t.policy.start)
		localParent := safefetch.LocalPlaybackResponse(req.Response)
		if req.Response == nil && t.resource {
			localParent = req.Context().Value(streamLocalParentKey{}) == true
		}
		if (t.resource || req.Response != nil || streamAnonymous(req)) && !(t.policy.ownerApproved && localParent) {
			// A public hop cannot regain access to a trusted local origin.
			ctx = safefetch.WithTrustedHosts(ctx, nil)
			ctx = safefetch.WithTrustedOriginFor(ctx, "", "")
			ctx = safefetch.WithoutMediaURLPolicy(ctx)
		}
		if streamAnonymous(req) {
			approvedStart = false
		}
		ctx = safefetch.WithPlaybackProxyDNS(ctx, approvedStart)
		res, err := t.guarded.RoundTrip(req.WithContext(ctx))
		if errors.Is(err, safefetch.ErrBlocked) {
			detail := Diagnose("stream_destination", errStreamDestination)
			detail.BlockedHost = req.URL.Hostname()
			return res, detail
		}
		return res, err
	}
	return t.base.RoundTrip(req)
}

func streamAnonymous(req *http.Request) bool {
	return req.Context().Value(streamAnonymousKey{}) == true
}

func markStreamAnonymous(req *http.Request) {
	*req = *req.WithContext(context.WithValue(req.Context(), streamAnonymousKey{}, true))
}

func (s *Service) applyStreamURLPolicy(client *http.Client, policy streamURLPolicy, resource bool, forward, media http.Header) {
	if policy.pluginID != "" {
		client.Transport = streamURLTransport{policy: policy, resource: resource, base: client.Transport, guarded: sourceUserAgentTransport{base: s.pluginStreamClient.Transport}}
		client.Jar = nil
		check := client.CheckRedirect
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errStreamDestination
			}
			for _, prev := range via {
				if prev.URL.String() == req.URL.String() {
					return errStreamDestination
				}
			}
			if check != nil {
				if err := check(req, via); err != nil {
					return err
				}
			}
			origin := relayOrigin(via[0].URL)
			crossed := streamAnonymous(via[0]) || relayOrigin(req.URL) != origin
			for _, prev := range via[1:] {
				crossed = crossed || relayOrigin(prev.URL) != origin
			}
			req.Header.Del("Referer")
			if crossed {
				ua := via[0].Header.Get("User-Agent")
				if req.Header = forward.Clone(); req.Header == nil { // nothing to forward
					req.Header = make(http.Header)
				}
				req.Header.Set("User-Agent", ua)
				applyMediaHeaders(req, media)
				req.URL.User = nil
				req.Host = ""
				markStreamAnonymous(req)
			} else if ref := via[0].Header.Get("Referer"); ref != "" {
				req.Header.Set("Referer", ref)
			}
			return nil
		}
	}
}

func relayRequestHeaders(in *http.Request, names ...string) http.Header {
	out := make(http.Header)
	for _, name := range names {
		if v := in.Header.Get(name); v != "" {
			out.Set(name, v)
		}
	}
	return out
}

func (p streamURLPolicy) requestHeaders(req *http.Request, origin string, headers, media http.Header) {
	sameOrigin := relayOrigin(req.URL) == origin
	var anonymous bool
	if p.pluginID != "" {
		depth, stripped, local, tagged := playlistScope(req.URL)
		if tagged {
			req.URL.Fragment, req.URL.RawFragment = "", ""
			if local {
				*req = *req.WithContext(context.WithValue(req.Context(), streamLocalParentKey{}, true))
			}
		}
		anonymous = stripped || !sameOrigin
		*req = *req.WithContext(context.WithValue(req.Context(), streamPlaylistDepthKey{}, depth))
	}
	if anonymous {
		req.URL.User = nil
		markStreamAnonymous(req)
	} else if sameOrigin {
		req.Header = headers.Clone()
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	applyMediaHeaders(req, media)
}

func (p streamURLPolicy) requestError(err error) error {
	if err == nil || p.pluginID == "" {
		return err
	}
	// http.Client adds the full URL to errors, including parse failures.
	detail := *Diagnose("upstream_headers", err)
	switch {
	case errors.Is(err, context.Canceled):
		detail.cause = context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		detail.cause = context.DeadlineExceeded
	case errors.Is(err, errStreamDestination):
		detail.cause = errStreamDestination
	default:
		detail.cause = core.ErrNotAvailable
	}
	return &detail
}

func (p streamURLPolicy) openingAddress(raw string) string {
	if p.pluginID != "" {
		return ""
	}
	return raw
}

func livePluginID(raw string) string {
	if path, ok := strings.CutPrefix(strings.TrimSpace(raw), "plugin:"); ok {
		id, _, _ := strings.Cut(strings.TrimPrefix(path, "//"), "/")
		return id
	}
	return ""
}

func streamSourceOwner(c Channel, input StreamSource) string {
	if input.AuthSourceID != "" {
		return input.AuthSourceID
	}
	return c.SourceID
}

func (s *Service) streamPolicy(ctx context.Context, c Channel, input StreamSource) (streamURLPolicy, error) {
	if input.resolvedPolicy != nil {
		return *input.resolvedPolicy, nil
	}
	return s.loadStreamPolicy(ctx, c, input, false)
}

func (s *Service) loadStreamPolicy(ctx context.Context, c Channel, input StreamSource, requireOwner bool) (streamURLPolicy, error) {
	var pluginID string
	var source func(context.Context) (Source, error)
	var sourceCDN bool
	sourceID := streamSourceOwner(c, input)
	if sourceID != "" {
		src, err := s.storedSourceByID(ctx, sourceID)
		if err != nil {
			if requireOwner {
				return streamURLPolicy{}, core.ErrNotAvailable
			}
			if !errors.Is(err, core.ErrNotFound) {
				return streamURLPolicy{}, err
			}
		}
		if src.Disabled {
			return streamURLPolicy{}, core.ErrNotAvailable
		}
		pluginID = sourcePluginID(src)
		inputPlugin := livePluginID(input.URL)
		if pluginID != "" && inputPlugin != "" && inputPlugin != pluginID {
			return streamURLPolicy{}, errStreamDestination
		}
		sourceCDN = pluginID != ""
		sourcePlugin := pluginID
		source = runningPlaybackSource(func(ctx context.Context) (Source, error) {
			current, err := s.storedSourceByID(ctx, sourceID)
			if err == nil && sourcePluginID(current) != sourcePlugin {
				return Source{}, errStreamDestination
			}
			return current, err
		})
	}
	if pluginID == "" {
		pluginID = livePluginID(input.URL)
		for _, original := range c.StreamSources {
			if pluginID == "" && original.ID == input.ID {
				pluginID = livePluginID(original.URL)
			}
		}
	}
	if pluginID == "" {
		return streamURLPolicy{}, nil
	}
	r := s.kindRegistry()
	r.mu.RLock()
	authorize := r.streamAuthorize
	r.mu.RUnlock()
	return streamURLPolicy{pluginID: pluginID, sourceID: sourceID, authorize: authorize, source: source, sourceCDN: sourceCDN}, nil
}

var errSilentInput = errors.New("live input has no audio")

func liveInputHasAudio(info *core.MediaInfo) bool {
	if info != nil {
		for _, st := range info.Streams {
			if st.Type == "audio" {
				return true
			}
		}
	}
	return false
}

// startIPTV selects one input per viewing session. Probing stays bounded so a
// dead primary fails fast enough to leave budget for backups; once an input
// answers its probe, post-probe stream startup receives its own bounded
// budget. It never substitutes another provider's bytes, keys or media
// sequence into the active HLS resource map.
func (s *Service) startIPTV(ctx context.Context, ss *session, relaySeed *steadyLink) error {
	ctx = withStartRefusals(ctx)
	c := ss.info.Channel
	inputs := c.StreamSources
	if !ss.ephemeral {
		inputs = s.pressCandidates(c)
	}
	// An input that failed a moment ago is asked after all others, but it is
	// asked: the provider may be well again.
	var candidates, resting []StreamSource
	value, _ := s.inputRelay.door.retries.Load(ss.info.ID)
	retry, _ := value.(openingRetry)
	for _, src := range inputs {
		if retry.after > 0 && !slices.Contains(retry.inputs, src.ID) {
			continue
		}
		if !src.Enabled || !s.autoDonorActive(src.AutoFrom) {
			continue
		}
		if s.sourceStatus(c.ID, src).RetryAfter.After(s.o.Now()) {
			resting = append(resting, src)
			continue
		}
		candidates = append(candidates, src)
	}
	var last error = core.ErrNotAvailable
	var firstOpeningError error
	// The first input that was opened and did not start. When the retry then
	// finds no free connection, that is our own first one still closing.
	var opened *TuneError
	var failures []TuneInputFailure
	var used openingTurn
	if len(candidates) == 0 {
		candidates, resting = resting, nil
	}
	remaining := iptvProbeBudget
	if deadline, ok := ctx.Deadline(); ok {
		remaining = min(remaining, max(time.Until(deadline), 0))
	}
	candidates = s.runningFirst(ctx, c, candidates)
	only, primaryCount := len(candidates) == 1, len(candidates)
	soleInput := len(candidates)+len(resting) == 1
	// Every input is asked for a place before the viewer waits for one.
	type fullInput struct {
		candidate, src, grant StreamSource
		headers               http.Header
	}
	var full []fullInput
	var admitted *fullInput
	waited := false
	// An input that sent without a keyframe Ether can see and left the turn to others.
	var unseen *StreamSource
	lastTried := false
	noWait := context.WithValue(ctx, providerWaitKey{}, time.Time{})
	asks := &lineAsks{}
	refused := 0    // openings that were refused before the last one, and count at the door
	turned := false // a line has closed since the last refusal
	turnCtx := ctx  // marks the opening of that turn
	defer func() { turnOf(turnCtx).done() }()
	// askAgain gives a refused input another turn while the line it needs is closing.
	// Others go first, unless the provider was asked too early to say anything.
	askAgain := func(index int, src StreamSource, err error) bool {
		turnOf(turnCtx).end(fullFor(err))
		again, soon := s.askLineAgain(ctx, asks, c, src, err)
		if !again {
			return false
		}
		if !soon && !errors.Is(err, ErrProviderBusy) {
			refused++
		}
		at := primaryCount
		if index >= primaryCount || soon {
			at = index + 1
		}
		if index < primaryCount {
			primaryCount++
		}
		candidates = slices.Insert(candidates, at, candidates[index])
		s.sessionLog(ss).Info("live source refused while a line is closing; asking again", append(Diagnose("source_start", err).LogAttrs(), "input", src.ID, "in", time.Until(asks.next[providerSourceID(c, src)].at))...)
		return true
	}
	grantInput := func(ctx context.Context, in fullInput) error {
		if ask := turnOf(turnCtx); turned && ask != nil {
			ctx = context.WithValue(ctx, lineTurnKey{}, ask)
		}
		ss.inputURL, ss.inputSource = in.grant.URL, in.grant
		ss.inputHeaders = in.headers.Clone()
		ss.setSniffedManifest(nil)
		if err := s.grantInputForContext(ctx, ss, in.grant, in.headers, true, s.latencyPolicy().TargetLatency()); err != nil {
			return err
		}
		s.markStart(ctx, ss, len(asks.next) > 0)
		return nil
	}
	for index := 0; ; index++ {
		if index == primaryCount && len(full) > 0 && !waited {
			waited = true
			busy := make([]StreamSource, len(full))
			for i := range full {
				busy[i] = full[i].src
			}
			started := time.Now()
			free, err := s.awaitFreeSource(ctx, c, busy, func(ctx context.Context, i int) error { return grantInput(ctx, full[i]) })
			if err != nil && (free < 0 || ctx.Err() != nil) {
				last = Diagnose("source_start", err)
				if ctx.Err() == nil {
					for _, src := range busy {
						failures = append(failures, inputFailure(src.ID, last))
						if retry.after == 0 {
							s.recordSourceHealth(c.ID, src, err, false)
						}
					}
				}
				s.sessionLog(ss).Warn("live sources all in use", append(Diagnose("source_start", err).LogAttrs(), "elapsed", time.Since(started), "sources", len(busy))...)
			} else {
				if err == nil {
					admitted = &full[free]
				}
				again := []StreamSource{full[free].candidate}
				for i := range full {
					if i != free {
						again = append(again, full[i].candidate)
					}
				}
				candidates = slices.Insert(candidates, index, again...)
				primaryCount += len(again)
			}
		}
		if index >= len(candidates) {
			switch {
			case unseen != nil && !lastTried && ctx.Err() == nil:
				// The inputs behind it don't work, so it is the last one after all.
				// It gets this one turn more, however that ends, and before the
				// inputs that rest: it sends.
				turn := *unseen
				unseen, lastTried = nil, true
				candidates = append(candidates, turn)
				failures = slices.DeleteFunc(failures, func(f TuneInputFailure) bool { return f.Input == turn.ID })
				remaining = iptvProbeBudget
			case len(resting) > 0 && remaining > openingGap && ctx.Err() == nil:
				candidates, resting = append(candidates, resting...), nil
				primaryCount = len(candidates) // a full one of them is waited for, too
			}
		}
		if index >= len(candidates) {
			break
		}
		src := candidates[index]
		turnOf(turnCtx).done()
		turned, turnCtx = false, ctx
		if account := providerSourceID(c, src); admitted != nil {
		} else if asks.skips(account, src.ID) {
			failures = append(failures, inputFailure(src.ID, last)) // it waits for the same line
			continue
		} else if turn, waits := asks.turn(account, src.ID); waits {
			var refusal error
			if turnCtx, refusal = s.awaitTurn(ctx, c, src, turn); ctx.Err() != nil {
				return ctx.Err()
			}
			turned = refusal == nil
			if !turned && !errors.Is(refusal, ErrProviderBusy) {
				if askAgain(index, src, refusal) {
					continue
				}
				err := s.lineInUse(ctx, c, src, refusal)
				last = Diagnose("source_start", err)
				failures = append(failures, inputFailure(src.ID, last))
				s.recordSourceHealth(c.ID, src, err, false)
				s.sessionLog(ss).Warn("live source attempt failed", append(Diagnose("source_start", err).LogAttrs(), "input", src.ID)...)
				continue
			}
		}
		if relaySeed != nil && (index > 0 || src.ID != relaySeed.src.ID) {
			// Give different candidates the full provider capacity.
			relaySeed.close(s)
			relaySeed = nil
		}
		started := time.Now()
		log := s.sessionLog(ss).With("input", src.ID, "attempt", index+1, "candidates", len(candidates))
		log.Debug("live source attempt started")
		if err := ctx.Err(); err != nil {
			return err
		}
		// Share the remaining connect/sniff budget among untried inputs. Fast
		// failures leave their unused time for the next candidate.
		connectBudget := remaining / time.Duration(len(candidates)-index)
		resolveCtx, stopResolve := context.WithTimeout(ctx, connectBudget)
		resolveStarted := time.Now()
		var resolvedURL string
		var resolvedRawHdrs map[string]string
		var headers http.Header
		var err error
		if admitted != nil {
			resolvedURL, resolvedRawHdrs, headers, src = admitted.grant.URL, admitted.grant.Headers, admitted.headers, admitted.src
		} else {
			// Asking an add-on for the address of an input that rests is paced
			// like an opening.
			if isPluginStreamURL(src.URL) && s.sourceStatus(c.ID, src).RetryAfter.After(s.o.Now()) {
				err = s.inputRelay.door.enterMarked(resolveCtx, openingKey(c.ID, src.ID)+"\x00address", 0, &used)
			}
			if err == nil {
				if !ss.ephemeral {
					src = s.runningInput(c, src)
				}
				resolvedURL, resolvedRawHdrs, headers, err = s.resolveSessionSource(resolveCtx, ss, c, &src)
			}
		}
		resolveElapsed := time.Since(resolveStarted)
		stopResolve()
		if err != nil {
			remaining = max(remaining-min(resolveElapsed, connectBudget), 0)
			last = Diagnose("source_resolve", err)
			failures = append(failures, inputFailure(src.ID, last))
			log.Warn("live source resolve failed", append(Diagnose("source_resolve", err).LogAttrs(), "elapsed", time.Since(started))...)
			if !errors.Is(ctx.Err(), context.Canceled) {
				if retry.after == 0 {
					s.recordSourceHealth(c.ID, src, err, false)
				}
			}
			continue
		}
		sniffBudget := max(connectBudget-resolveElapsed, 0)
		probeBudget := max(remaining-resolveElapsed, 0)
		if !only {
			probeBudget = min(max(sniffBudget, steadyProbeBudget-resolveElapsed), max(iptvProbeBudget-resolveElapsed, 0))
			if deadline, ok := ctx.Deadline(); ok {
				probeBudget = min(probeBudget, max(time.Until(deadline), 0))
			}
		}
		grantSrc := src
		grantSrc.URL = resolvedURL
		grantSrc.Headers = resolvedRawHdrs
		if relaySeed != nil && (relaySeed.ss.inputURL != resolvedURL || !reflect.DeepEqual(relaySeed.ss.inputHeaders, headers)) {
			relaySeed.close(s)
			relaySeed = nil
		}
		ss.info.MediaInfo, ss.relayInfo = nil, nil
		ss.startDeadline = time.Time{}
		if soleInput && index == 0 && relaySeed == nil && ctx.Value(dvrTuneKey{}) == nil && ctx.Err() == nil && s.joinRecoveringRelay(ss, grantSrc, headers) {
			// The producer retains its own input and reports its own recovery.
			ss.startDeadline = time.Now().Add(iptvSourceStartBudget(0))
			if err := s.awaitOwnedStart(ctx, ss); err != nil {
				ss.owned.close()
				ss.owned = nil
				return err
			}
			return nil
		}
		// ffmpeg and ffprobe read this input through a loopback grant, never
		// with the provider URL or headers on their command line.
		var spent, openingWait time.Duration
		admissionStarted := time.Now()
		priorStatus := retry.previousStatus(src.ID)
		if (priorStatus == http.StatusOK || priorStatus == 509) && s.inputRelay.taps.inUse(providerSourceID(c, src)) > 0 {
			// A line taken during the wait says nothing about other inputs.
			if len(candidates) > 1 || len(resting) > 0 {
				if len(failures) == 0 {
					last = retry.why
				}
				continue
			}
			return retry.why
		}
		if retry.after > 0 && (admissionStarted.After(retry.until) || s.lineWaits(ctx, providerSourceID(c, src), admissionStarted)) {
			return retry.why
		}
		if admitted != nil {
			admitted = nil
		} else {
			in := fullInput{candidate: candidates[index], src: src, grant: grantSrc, headers: headers}
			err = s.withProviderCapacity(noWait, c, src, func(admitCtx context.Context) error { return grantInput(admitCtx, in) })
			if retry.after > 0 && errors.Is(err, ErrProviderBusy) {
				return retry.why
			}
			if errors.Is(err, ErrProviderBusy) && !waited && ctx.Err() == nil {
				relaySeed.close(s)
				relaySeed = nil
				remaining = max(remaining-min(resolveElapsed, connectBudget), 0)
				if unseen == nil && askAgain(index, src, err) {
					continue
				}
				full = append(full, in)
				log.Debug("live source has no free connection", "next_candidate", index+1 < primaryCount)
				continue
			}
		}
		// Provider pacing and slot contention have their own budgets.
		var openingGrant *inputGrant
		if err == nil {
			openingGrant = s.sessionGrant(ss)
			if openingGrant != nil && soleInput && ctx.Value(dvrTuneKey{}) == nil {
				openingGrant.firstStart.Store(true)
			}
			if retry.after > 0 && openingGrant != nil {
				openingGrant.retryAfter.Store(int32(retry.after))
			}
			_, err = s.paceSessionInput(ctx, ss)
			if retry.after > 0 && errors.Is(err, ErrProviderPaced) {
				return retry.why
			}
		}
		admissionElapsed := time.Since(admissionStarted)
		if err == nil {
			probeStarted := time.Now()
			err = s.startIPTVSource(ctx, ss, sniffBudget, probeBudget, !only && index < primaryCount, only, func() bool {
				if index == len(candidates)-1 && (waited || len(full) == 0) {
					lastTried = true
				} else if unseen == nil {
					unseen = &candidates[index]
				}
				return lastTried
			})
			// A successful start may already have transferred the grant to the relay.
			if openingGrant != nil {
				openingGrant.retryAfter.Store(0)
			}
			spent = time.Since(probeStarted)
			if err == nil {
				openingStarted := time.Now()
				err = s.awaitOwnedStart(ctx, ss)
				openingWait = time.Since(openingStarted)
			}
		}
		relaySeed.close(s)
		relaySeed = nil
		remaining = max(remaining-min(resolveElapsed+spent, connectBudget), 0)
		if err == nil {
			if ss.owned != nil && ss.owned.relay == nil {
				// The passthrough producer owns the input now. A viewer's
				// original probe must not pin it after producer failover.
				s.revokeInput(ss)
			}
			ss.info.ActiveSourceID = src.ID
			if serving := ss.servingProviderLocked(); serving != nil && serving.active.sourceID != "" {
				ss.info.ActiveSourceID = serving.active.sourceID
			}
			if ss.info.ActiveSourceID == src.ID {
				s.recordSourceHealth(c.ID, src, nil, false)
				s.rememberTuneFacts(ss)
			}
			readyAttrs := []any{"elapsed", time.Since(started), "resolve", resolveElapsed, "admission_and_pacing", admissionElapsed, "prepare_input_and_output", spent, "opening_window_wait", openingWait}
			if candidates[0].ID != src.ID {
				readyAttrs = append(readyAttrs, "from", candidates[0].ID, "to", src.ID)
				readyAttrs = append(readyAttrs, s.duplicateFailoverLogAttrs(c, candidates[0], src)...)
			}
			log.Info("live source ready", readyAttrs...)
			return nil
		}
		if openingGrant != nil {
			used.inherit(&openingGrant.early)
		}
		h, known := s.inputHealth(ss)
		ss.owned.close()
		ss.owned = nil
		s.revokeInput(ss)
		if errors.Is(err, errSilentInput) {
			// Retry silent inputs only after every original candidate. No health
			// penalty: they remain usable when all audible inputs are down.
			candidates = append(candidates, src)
			log.Info("live silent source deferred", "reason", "trying other candidates before silent fallback")
			continue
		}
		if retry.after == 0 && unseen == nil {
			if askAgain(index, src, err) {
				continue
			}
		}
		// Keep the provider answer before lineInUse translates it for the viewer.
		reply := Diagnose("source_start", err)
		err = s.lineInUse(ctx, c, src, err)
		attempt := Diagnose("source_start", err)
		if opened == nil && !attempt.early && !errors.Is(err, ErrProviderBusy) {
			opened = attempt
		}
		ours := known && h.sending() && endedByOurLimit(attempt, only)
		if firstOpeningError == nil {
			firstOpeningError = attempt.ownerCause
		}
		last = attempt
		failure := inputFailure(src.ID, last)
		if openingGrant != nil {
			openingGrant.early.record(&failure, attempt)
		}
		// The provider can still be counting a line held outside Ether.
		// Never add to a turn given by the core or ask on a held account.
		account := providerSourceID(c, src)
		_, hadTurn := asks.next[account]
		// A 509 after a dropped opening ends that retry as before.
		repeated := retry.after == 0 || priorStatus == reply.UpstreamStatus
		fullReply := refusedInText(reply) || reply.UpstreamStatus == 509 && retry.after < 2
		if fullReply && repeated && !reply.early && !hadTurn && unseen == nil && s.inputRelay.taps.inUse(account) == 0 {
			failure = inputFailure(src.ID, reply)
			failure.retryAfter = retry.after + 1
		}
		if retry.after < 3 && !attempt.early && connectionLost(attempt) {
			id := providerSourceID(c, src)
			entry, lookup := s.sourceEntry(ctx, id)
			if lookup == nil && entry.limit > 0 && entry.perHour == 0 && entry.gap <= openingGap {
				failure.retryAfter = retry.after + 1
				// A text reply can already have used a turn before the final 503.
				if only {
					failure.retryAfter += refused
				}
			}
		}
		failures = append(failures, failure)
		if !ours && !errors.Is(ctx.Err(), context.Canceled) {
			if retry.after == 0 {
				s.recordSourceHealth(c.ID, src, err, false)
			}
		}
		health := s.sourceStatus(c.ID, src)
		attrs := append(Diagnose("source_start", err).LogAttrs(), "elapsed", time.Since(started), "next_candidate", index+1 < len(candidates), "cooldown_until", health.RetryAfter)
		if errors.Is(err, context.Canceled) {
			log.Debug("live source attempt cancelled", attrs...)
		} else {
			log.Warn("live source attempt failed", attrs...)
		}
	}
	if opened != nil && errors.Is(last, ErrProviderBusy) {
		last = opened
	}
	detail := *Diagnose("source_start", last)
	if firstOpeningError != nil {
		detail.ownerCause = firstOpeningError
	}
	detail.Inputs = failures
	return used.failure(&detail)
}

// endedByOurLimit reports a failed start that says nothing against an input
// which still sends, so that the next press may use it at once. Where FFmpeg
// found fault with it, another input goes first if there is one.
func endedByOurLimit(attempt *TuneError, only bool) bool {
	return attempt.Code == "timeout" && (only || attempt.ownerCause == nil)
}

func (s *Service) channelSourceEnabled(ctx context.Context, id string) bool {
	if id == "" {
		return true
	}
	if sources, ok := ctx.Value(exportSourcesKey{}).(map[string]authEntry); ok {
		entry, exists := sources[id]
		return exists && !entry.disabled && entry.unreadable == nil
	}
	src, err := s.storedSourceByID(ctx, id)
	return err == nil && !src.Disabled
}
