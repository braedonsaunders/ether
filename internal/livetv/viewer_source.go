package livetv

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

// A viewer's own source: one M3U playlist (and optional XMLTV guide) a viewer
// adds on their viewer page when the owner allows it. Its channels are Private
// and carry the viewer's id, so channelPermitted shows them to that viewer
// alone in every app. Everything it fetches goes through the public-only guard.

// MaxViewerSourceChannels caps the channels one viewer source keeps; the
// rest of a longer playlist is left out and counted in CappedChannels.
const MaxViewerSourceChannels = 500

const (
	// minViewerRefreshHours is the shortest time between automatic refreshes
	// of a viewer source.
	minViewerRefreshHours = 6
	// viewerRefreshGap is the shortest time between a viewer's own refreshes.
	viewerRefreshGap = 10 * time.Minute
	// maxViewerSourceTries is how many new addresses or sign-ins a viewer may
	// save within viewerTryWindow. A save that changes neither waits for
	// viewerRefreshGap, like a refresh.
	maxViewerSourceTries = 5
	viewerTryWindow      = time.Hour
	// viewerRefreshBudget bounds one read of a viewer source; the owner's
	// large playlists have refreshBudget.
	viewerRefreshBudget = 2 * time.Minute
	// Document caps for viewer sources, well below the owner's.
	maxViewerPlaylistBytes = 20 << 20
	maxViewerGuideBytes    = 50 << 20
)

// ViewerSourceError is a viewer request that breaks a rule; its text is shown
// to the viewer.
type ViewerSourceError string

func (e ViewerSourceError) Error() string { return string(e) }

// ViewerSourceInput is what a viewer may set on their own source. An empty
// Password keeps the saved one; an empty Username removes the sign-in.
type ViewerSourceInput struct {
	Name        string `json:"name"`
	PlaylistURL string `json:"playlistUrl"`
	GuideURL    string `json:"guideUrl,omitempty"`
	Username    string `json:"username,omitempty"`
	Password    string `json:"password,omitempty"`
}

// ViewerSourceView is a viewer source as its viewer sees it: no password.
type ViewerSourceView struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	PlaylistURL    string     `json:"playlistUrl"`
	GuideURL       string     `json:"guideUrl,omitempty"`
	Username       string     `json:"username,omitempty"`
	HasPassword    bool       `json:"hasPassword,omitempty"`
	Paused         bool       `json:"paused,omitempty"` // the owner paused it
	ChannelCount   int        `json:"channelCount"`
	CappedChannels int        `json:"cappedChannels,omitempty"`
	MaxChannels    int        `json:"maxChannels"`
	UpdatedAt      *time.Time `json:"updatedAt,omitempty"`
	NextRefresh    *time.Time `json:"nextRefresh,omitempty"`
	LastError      string     `json:"lastError,omitempty"`
	LastErrorAt    *time.Time `json:"lastErrorAt,omitempty"`
}

// ViewerSourcesAllowed reports whether the owner lets viewers add their own
// source. While it is off, viewer sources neither refresh nor show channels.
func (s *Service) ViewerSourcesAllowed() bool {
	return s.o.ViewerSources != nil && s.o.ViewerSources()
}

// viewerSourceRuns reports whether this viewer's source may load now: the
// owner allows viewer sources and the viewer is not a Kids account.
func (s *Service) viewerSourceRuns(viewerID int64) bool {
	return s.ViewerSourcesAllowed() && !s.kidViewer(viewerID)
}

func (s *Service) kidViewer(viewerID int64) bool {
	return viewerID > 0 && s.o.KidViewer != nil && s.o.KidViewer(viewerID)
}

var errKidViewerSource = ViewerSourceError("A Kids account can't have its own Live TV source.")

// limitViewerSource keeps a viewer source to what a viewer may use: an M3U
// playlist URL, an optional guide URL and an optional basic sign-in. It
// never supplies VOD, plugin streams or owner-only settings.
func limitViewerSource(src *Source) error {
	if src.Kind != "" {
		return ViewerSourceError("Your own source must be an M3U playlist.")
	}
	if !validHTTP(src.PlaylistURL) {
		return ViewerSourceError("Enter the playlist's web address.")
	}
	if src.GuideURL != "" && !validHTTP(src.GuideURL) {
		return ViewerSourceError("Enter the guide's web address, or leave it empty.")
	}
	if src.Auth != nil {
		if src.Auth.Type != "" && src.Auth.Type != "basic" {
			return ViewerSourceError("Your own source can only use a username and password.")
		}
		src.Auth.Token, src.Auth.Headers, src.Auth.Server, src.Auth.Output = "", nil, "", ""
	}
	src.Playlist, src.Guide = "", ""
	src.VOD, src.LiveTV, src.VODStatus = false, nil, nil
	src.LoginPool, src.Logins = false, nil
	src.PlaybackCDNDomains = nil
	src.ActivityRefreshMinutes = 0
	src.AutoAddGuideTabs = false
	if src.RefreshHours != 0 && src.RefreshHours < minViewerRefreshHours {
		src.RefreshHours = minViewerRefreshHours
	}
	return nil
}

// capViewerChannels keeps the first MaxViewerSourceChannels channels with an
// HTTP(S) stream and drops every other input (plugin:// and the like): a
// viewer's playlist cannot open the owner's plugins. It returns how many
// playable channels it left out.
func capViewerChannels(cs []Channel) ([]Channel, int) {
	out := make([]Channel, 0, min(len(cs), MaxViewerSourceChannels))
	capped := 0
	for _, c := range cs {
		c.StreamSources = slices.DeleteFunc(slices.Clone(c.StreamSources), func(in StreamSource) bool { return !validHTTP(in.URL) })
		if c.StreamURL != "" && !validHTTP(c.StreamURL) {
			c.StreamURL = ""
		}
		if len(c.StreamSources) == 0 && c.StreamURL == "" {
			continue
		}
		if len(out) == MaxViewerSourceChannels {
			capped++
			continue
		}
		out = append(out, c)
	}
	return out, capped
}

// redactViewerSource hides a viewer's playlist and guide addresses, which
// often carry their provider login, from the owner's source list.
func redactViewerSource(src *Source) {
	if src.Viewer == 0 {
		return
	}
	src.PlaylistURL = urlOrigin(src.PlaylistURL)
	src.GuideURL = urlOrigin(src.GuideURL)
}

var errViewerSourceOwnerEdit = errors.New("this is a viewer's own source: you can pause, refresh or remove it, and only they can change it")

// viewerStoredSource is the viewer's own source, secrets open.
func (s *Service) viewerStoredSource(ctx context.Context, viewerID int64) (Source, error) {
	d := store.DialectOf(s.o.DB)
	var b []byte
	err := s.o.DB.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE `+store.JSONInt(d, "data", "viewer")+`=? ORDER BY id LIMIT 1`, viewerID).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return Source{}, core.ErrNotFound
	}
	if err != nil {
		return Source{}, err
	}
	src, _, err := s.decodeSource(b)
	return src, err
}

func (s *Service) viewerSourceView(ctx context.Context, src Source) ViewerSourceView {
	one := []Source{src}
	if err := s.fillSourceStats(ctx, one); err == nil {
		src = one[0]
	}
	v := ViewerSourceView{
		ID: src.ID, Name: src.Name, PlaylistURL: src.PlaylistURL, GuideURL: src.GuideURL,
		Paused: src.Disabled, ChannelCount: src.ChannelCount, CappedChannels: src.CappedChannels,
		MaxChannels: MaxViewerSourceChannels, NextRefresh: src.NextRefresh,
		LastError: src.LastError, LastErrorAt: src.LastErrorAt,
	}
	if !src.UpdatedAt.IsZero() {
		at := src.UpdatedAt
		v.UpdatedAt = &at
	}
	if src.Auth != nil {
		v.Username, v.HasPassword = src.Auth.Username, src.Auth.Password != ""
	}
	return v
}

// viewerSourceState is what one viewer's saves share on this node.
type viewerSourceState struct {
	mu    sync.Mutex
	tries []time.Time // saves that fetched, within viewerTryWindow
}

func (s *Service) viewerSourceState(viewerID int64) *viewerSourceState {
	v, _ := s.viewerSourceLocks.LoadOrStore(viewerID, &viewerSourceState{})
	return v.(*viewerSourceState)
}

// viewerSourceLock serializes one viewer's saves, so a viewer never ends up
// with two sources.
func (s *Service) viewerSourceLock(viewerID int64) func() {
	st := s.viewerSourceState(viewerID)
	st.mu.Lock()
	return st.mu.Unlock
}

// admitViewerSave limits how often a viewer's save fetches their provider,
// and counts this one. Its caller holds viewerSourceLock. old is the saved
// source, or a zero Source.
func (s *Service) admitViewerSave(viewerID int64, old, src Source) error {
	st, now := s.viewerSourceState(viewerID), s.o.Now()
	st.tries = slices.DeleteFunc(st.tries, func(at time.Time) bool { return now.Sub(at) >= viewerTryWindow })
	if sameViewerProvider(old, src) {
		last := viewerSourceLoaded(old)
		if n := len(st.tries); n > 0 && st.tries[n-1].After(last) {
			last = st.tries[n-1]
		}
		if now.Sub(last) < viewerRefreshGap {
			return errViewerSourceRecent
		}
	} else if len(st.tries) >= maxViewerSourceTries {
		return ViewerSourceError("You have tried several addresses in the last hour. Try again later.")
	}
	st.tries = append(st.tries, now)
	return nil
}

var errViewerSourceRecent = ViewerSourceError("Your source was loaded a few minutes ago. Try again later.")

// sameViewerProvider reports whether src reads the saved source's addresses
// with the saved sign-in.
func sameViewerProvider(old, src Source) bool {
	if old.ID == "" || old.PlaylistURL != src.PlaylistURL || old.GuideURL != src.GuideURL {
		return false
	}
	var a, b SourceAuth
	if old.Auth != nil {
		a = *old.Auth
	}
	if src.Auth != nil {
		b = *src.Auth
	}
	return a.Username == b.Username && (b.Password == redactedSecret || a.Password == b.Password)
}

// viewerSourceLoaded is when the source was last read, whether or not that
// worked.
func viewerSourceLoaded(src Source) time.Time {
	if src.LastErrorAt != nil && src.LastErrorAt.After(src.UpdatedAt) {
		return *src.LastErrorAt
	}
	return src.UpdatedAt
}

// viewerImportError is what a viewer is told when reading their source fails.
// ctx is the request's own context: running out of viewerRefreshBudget is the
// provider's doing, a cancelled request is not.
func viewerImportError(ctx context.Context, err error) error {
	var invalid ViewerSourceError
	switch {
	case errors.As(err, &invalid), ctx.Err() != nil, errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, context.DeadlineExceeded):
		return ViewerSourceError("Your provider took too long to answer. Try again later.")
	}
	return ViewerSourceError(viewerErrorText(err.Error()))
}

// ViewerSource is the viewer's own source, or core.ErrNotFound.
func (s *Service) ViewerSource(ctx context.Context, viewerID int64) (ViewerSourceView, error) {
	if viewerID <= 0 {
		return ViewerSourceView{}, core.ErrNotFound
	}
	src, err := s.viewerStoredSource(ctx, viewerID)
	if err != nil {
		return ViewerSourceView{}, err
	}
	return s.viewerSourceView(ctx, src), nil
}

// SaveViewerSource adds or changes the viewer's one source and imports it.
// The caller has checked that this viewer may use Live TV.
func (s *Service) SaveViewerSource(ctx context.Context, viewerID int64, in ViewerSourceInput) (ViewerSourceView, error) {
	if viewerID <= 0 {
		return ViewerSourceView{}, core.ErrNotFound
	}
	if !s.ViewerSourcesAllowed() {
		return ViewerSourceView{}, ViewerSourceError("The server owner has not turned on your own Live TV source.")
	}
	if s.kidViewer(viewerID) {
		return ViewerSourceView{}, errKidViewerSource
	}
	in.Name = strings.TrimSpace(in.Name)
	in.PlaylistURL = strings.TrimSpace(in.PlaylistURL)
	in.GuideURL = strings.TrimSpace(in.GuideURL)
	in.Username = strings.TrimSpace(in.Username)
	switch {
	case in.Name == "" || len(in.Name) > 100:
		return ViewerSourceView{}, ViewerSourceError("Give your source a name of up to 100 characters.")
	case len(in.PlaylistURL) > 4096 || len(in.GuideURL) > 4096:
		return ViewerSourceView{}, ViewerSourceError("That web address is too long.")
	case len(in.Username) > 256 || len(in.Password) > 1024:
		return ViewerSourceView{}, ViewerSourceError("That username or password is too long.")
	case !validHTTP(in.PlaylistURL):
		return ViewerSourceView{}, ViewerSourceError("Enter the playlist's web address.")
	case in.GuideURL != "" && !validHTTP(in.GuideURL):
		return ViewerSourceView{}, ViewerSourceError("Enter the guide's web address, or leave it empty.")
	}
	// The fetch itself is guarded too; this check gives a clear answer early.
	for _, raw := range []string{in.PlaylistURL, in.GuideURL} {
		if raw == "" {
			continue
		}
		if err := safefetch.ValidatePublicURL(ctx, raw); err != nil {
			if errors.Is(err, safefetch.ErrBlocked) {
				return ViewerSourceView{}, ViewerSourceError("Use a public web address. Addresses on the server's own network are not allowed.")
			}
			return ViewerSourceView{}, ViewerSourceError("That web address could not be found.")
		}
	}
	unlock := s.viewerSourceLock(viewerID)
	defer unlock()
	if s.o.ViewerExists != nil {
		// The viewer may have been removed while this save waited its turn.
		if ok, err := s.o.ViewerExists(ctx, viewerID); err != nil {
			return ViewerSourceView{}, err
		} else if !ok {
			return ViewerSourceView{}, core.ErrNotFound
		}
	}
	src := Source{Name: in.Name, PlaylistURL: in.PlaylistURL, GuideURL: in.GuideURL, Viewer: viewerID}
	old, err := s.viewerStoredSource(ctx, viewerID)
	switch {
	case err == nil:
		if old.Disabled {
			return ViewerSourceView{}, ViewerSourceError("The server owner paused your source.")
		}
		src.ID = old.ID
	case errors.Is(err, core.ErrNotFound):
		src.ID = randomID()
	default:
		return ViewerSourceView{}, err
	}
	if in.Username != "" {
		src.Auth = &SourceAuth{Type: "basic", Username: in.Username, Password: in.Password}
		if in.Password == "" && old.Auth != nil && old.Auth.Password != "" {
			src.Auth.Password = redactedSecret // keep the saved password
		}
	}
	if err := s.admitViewerSave(viewerID, old, src); err != nil {
		return ViewerSourceView{}, err
	}
	saved, err := s.ImportSource(ctx, src)
	if err != nil {
		if errors.Is(err, errSourceSecretMoved) {
			return ViewerSourceView{}, ViewerSourceError("Enter the password again for the new address.")
		}
		return ViewerSourceView{}, viewerImportError(ctx, err)
	}
	return s.viewerSourceView(ctx, saved), nil
}

// RefreshViewerSource reloads the viewer's source now.
func (s *Service) RefreshViewerSource(ctx context.Context, viewerID int64) (ViewerSourceView, error) {
	if viewerID <= 0 {
		return ViewerSourceView{}, core.ErrNotFound
	}
	if !s.ViewerSourcesAllowed() {
		return ViewerSourceView{}, ViewerSourceError("The server owner has not turned on your own Live TV source.")
	}
	if s.kidViewer(viewerID) {
		return ViewerSourceView{}, errKidViewerSource
	}
	src, err := s.viewerStoredSource(ctx, viewerID)
	if err != nil {
		return ViewerSourceView{}, err
	}
	if src.Disabled {
		return ViewerSourceView{}, ViewerSourceError("The server owner paused your source.")
	}
	if s.o.Now().Sub(viewerSourceLoaded(src)) < viewerRefreshGap {
		return ViewerSourceView{}, errViewerSourceRecent
	}
	refreshed, err := s.RefreshSource(ctx, src.ID)
	if err != nil {
		return ViewerSourceView{}, viewerImportError(ctx, err)
	}
	return s.viewerSourceView(ctx, refreshed), nil
}

// DeleteViewerSource removes the viewer's source and its channels.
func (s *Service) DeleteViewerSource(ctx context.Context, viewerID int64) error {
	if viewerID <= 0 {
		return core.ErrNotFound
	}
	unlock := s.viewerSourceLock(viewerID)
	defer unlock()
	src, err := s.viewerStoredSource(ctx, viewerID)
	if err != nil {
		return err
	}
	return s.DeleteSource(ctx, src.ID)
}

func viewerErrorText(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	r[0] = []rune(strings.ToUpper(string(r[0])))[0]
	return string(r)
}
