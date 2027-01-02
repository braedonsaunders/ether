package plex

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/go-chi/chi/v5"
)

const (
	upcomingEventsPath      = "/library/events"
	upcomingEventArtPrefix  = upcomingEventsPath + "/art/"
	upcomingEventsPageLimit = 100
	// upcomingEventsRetry is how soon Home looks again while the schedule is
	// still being read for the first time.
	upcomingEventsRetry = 5 * time.Second
)

// upcomingEventArtRe matches the poster route upcomingEventMetadata hands out.
var upcomingEventArtRe = regexp.MustCompile(`^` + upcomingEventArtPrefix + `([^/]+)/[^/]+$`)

func (s *Server) liveEventSchedule() (frontend.LiveEventSchedule, bool) {
	schedule, ok := s.getHost().LiveEvents.(frontend.LiveEventSchedule)
	return schedule, ok
}

// upcomingEvents reads the row's events. The row is optional, so it is empty
// unless the owner's Home design has it.
func (s *Server) upcomingEvents(r *http.Request, limit int) ([]frontend.LiveEvent, error) {
	schedule, ok := s.liveEventSchedule()
	if !ok {
		return nil, nil
	}
	layout, ok := s.recommender().(frontend.HomeRowOptionsReader)
	if !ok {
		return nil, nil
	}
	pr := FromContext(r.Context())
	options, ok := layout.HomeRowOptions(withStoredPolicy(r.Context()), pr.User, s.hubContext(pr, 0), frontend.UpcomingEvents)
	if !ok {
		return nil, nil
	}
	now := s.now()
	events, pending, err := schedule.UpcomingEvents(r.Context(), pr.User, frontend.NewUpcomingEventsQuery(options, now, limit))
	if err != nil {
		return nil, err
	}
	if pending {
		responseexpiry.Note(r.Context(), now.Add(upcomingEventsRetry))
	}
	if len(events) > 0 {
		// The first card leaves the row when its event starts.
		responseexpiry.Note(r.Context(), s.eventText(r, events[0]).Start)
	}
	return events, nil
}

func (s *Server) upcomingEventsHub(r *http.Request, limit int) *model.Hub {
	events, err := s.upcomingEvents(r, min(max(limit, 1), 24))
	if err != nil {
		// An optional row must not cost the viewer the rest of Home.
		s.log.Warn("upcoming events row unavailable", "err", err)
		return nil
	}
	if len(events) == 0 {
		return nil
	}
	const title = "Upcoming events"
	return &model.Hub{HubIdentifier: frontend.UpcomingEvents, Key: upcomingEventsPath,
		Title: rowtext.Label(title).Render(FromContext(r.Context()).RowLocale, title), Type: "movie",
		Context: "hub." + frontend.UpcomingEvents, Size: len(events), Style: "shelf", Promoted: model.Ptr(true),
		Metadata: s.upcomingEventCards(r, events)}
}

func (s *Server) upcomingEventCards(r *http.Request, events []frontend.LiveEvent) []model.Metadata {
	cards := make([]model.Metadata, 0, len(events))
	for _, event := range events {
		md := s.upcomingEventMetadata(r, event)
		// Lead with the time: apps cut long titles on narrow cards.
		md.Title = md.Tagline + " · " + md.Title
		cards = append(cards, md)
	}
	return cards
}

func (s *Server) handleUpcomingEvents(w http.ResponseWriter, r *http.Request) {
	events, err := s.upcomingEvents(r, upcomingEventsPageLimit)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	pr := FromContext(r.Context())
	total, lo := len(events), 0
	if pr.HasPage {
		var hi int
		lo, hi = pr.window(total)
		events = events[lo:hi]
	}
	mc := libraryContainer()
	mc.Metadata = s.upcomingEventCards(r, events)
	mc.Size = len(mc.Metadata)
	if pr.HasPage {
		mc.SetPage(lo, total)
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	s.write(w, r, mc)
}

func (s *Server) upcomingEventDetail(w http.ResponseWriter, r *http.Request, id string) {
	event, err := s.upcomingEvent(r, id)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	mc := libraryContainer()
	mc.Size, mc.Metadata = 1, []model.Metadata{s.upcomingEventMetadata(r, *event)}
	w.Header().Set("Cache-Control", "private, no-cache")
	s.write(w, r, mc)
}

func (s *Server) upcomingEvent(r *http.Request, id string) (*frontend.LiveEvent, error) {
	schedule, ok := s.liveEventSchedule()
	if !ok {
		return nil, frontend.ErrNotFound
	}
	return schedule.UpcomingEvent(r.Context(), FromContext(r.Context()).User, id)
}

// eventStillUpcoming reports whether a card on a stored Home may stay: the viewer
// may see its event, and the event has not started. Somebody waits for Home, so only
// the stored schedule is asked. An event it doesn't list goes, and comes back with the
// next Home when it is still to come.
func (s *Server) eventStillUpcoming(ctx context.Context, viewer *frontend.User, card string) bool {
	schedule, ok := s.liveEventSchedule()
	id, named := frontend.UpcomingEventID(card)
	if !ok || !named {
		return false
	}
	event, listed := schedule.StoredEvent(ctx, viewer, id)
	if !listed {
		return false
	}
	start := frontend.DescribeEvent(*event, s.now().Local(), "").Start
	return start.IsZero() || start.After(s.now())
}

// upcomingEventMetadata presents an event the way unreleased movies are: a
// details page with no Media, which leaves apps nothing to play.
func (s *Server) upcomingEventMetadata(r *http.Request, event frontend.LiveEvent) model.Metadata {
	text := s.eventText(r, event)
	key := frontend.UpcomingEventKey(event.ID)
	md := model.Metadata{
		RatingKey: key, Key: "/library/metadata/" + key, GUID: "ether://event/" + url.PathEscape(event.ID),
		Type: "movie", Title: text.Title, Studio: event.League.Name, Tagline: text.When, Summary: text.Summary,
		Thumb: upcomingEventArtPrefix + key + "/" + s.upcomingEventPoster(r, event).Stamp(),
	}
	if !text.Start.IsZero() {
		md.OriginallyAvailableAt = text.Start.Format(time.DateOnly)
	}
	if text.Start.After(s.now()) {
		md.Summary = rowtext.Phrase("Not available yet", rowtext.Locale(FromContext(r.Context()).RowLocale)) + "\n" + md.Summary
	}
	return md
}

func (s *Server) eventText(r *http.Request, event frontend.LiveEvent) frontend.EventText {
	return frontend.DescribeEvent(event, s.now().Local(), FromContext(r.Context()).RowLocale)
}

func (s *Server) upcomingEventPoster(r *http.Request, event frontend.LiveEvent) frontend.TitlePoster {
	text := s.eventText(r, event)
	// Events of one league share a colour.
	return frontend.TitlePoster{Key: event.League.ID, Title: text.Title, Kind: "EVENT", Subtitle: text.PosterLabel}
}

func (s *Server) handleUpcomingEventArt(w http.ResponseWriter, r *http.Request) {
	s.serveUpcomingEventArt(w, r, chi.URLParam(r, "key"))
}

func (s *Server) serveUpcomingEventArt(w http.ResponseWriter, r *http.Request, key string) {
	id, ok := frontend.UpcomingEventID(key)
	renderer := s.svc().generatedPosters
	if !ok || renderer == nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	schedule, ok := s.liveEventSchedule()
	if !ok {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	// A row asks for a picture of each card: none of them waits for the plugin.
	event, _ := schedule.StoredEvent(r.Context(), FromContext(r.Context()).User, id)
	if event == nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	width := photoCanvasWidth(r, false)
	if width == 0 {
		width = unsizedImageWidth(r, "thumb", 0)
	}
	poster := s.upcomingEventPoster(r, *event)
	poster.Width = kitimages.PosterWidthBucket(width)
	data, contentType, err := renderer.Title(r.Context(), poster)
	if err == nil {
		data, contentType, err = s.transformPhoto(r, data, contentType)
	}
	if err != nil {
		writeHTTPError(w, http.StatusBadGateway)
		return
	}
	w.Header().Add("Vary", "X-Plex-Product")
	w.Header().Add("Vary", "X-Plex-Token")
	writeArtworkBytes(w, r, data, contentType, kitimages.Revalidate)
}
